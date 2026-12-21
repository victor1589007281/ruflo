package metrics

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
)

// JSONLScraper 按 scrape 节奏读取 JSONL 文件, 将新事件注入 Prometheus 注册表。
// 类似于 MySQL Exporter: 外部系统写 JSONL, 采集时读取最新数据。
// 通过 byte-offset 跟踪每个文件, 避免重复计数。
//
// 构造时把已存在文件的当前大小记为起始 offset: 首次 /metrics 只采集启动后
// 新追加的事件, 不重放历史 (历史累计由 RestorePromFromJSONL 有界回放)。
// 之后新建的文件从 0 开始读; 检测到截断或 inode 更换时也从头重读。
type JSONLScraper struct {
	mu          sync.Mutex
	jsonlDir    string
	fileOffsets map[string]int64       // module -> byte offset
	fileInfos   map[string]os.FileInfo // module -> 上次观察到的文件身份
}

// NewJSONLScraper 创建 scraper, 监控 stateDir/metrics/ 下的 JSONL 文件。
func NewJSONLScraper(stateDir string) *JSONLScraper {
	s := &JSONLScraper{
		jsonlDir:    filepath.Join(stateDir, "metrics"),
		fileOffsets: make(map[string]int64),
		fileInfos:   make(map[string]os.FileInfo),
	}
	entries, _ := filepath.Glob(filepath.Join(s.jsonlDir, "*.jsonl"))
	for _, path := range entries {
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		module := moduleFromPath(path)
		s.fileOffsets[module] = info.Size()
		s.fileInfos[module] = info
	}
	return s
}

// Scrape 读取所有 JSONL 文件的新行, 注入到当前进程的 Prometheus 注册表。
func (s *JSONLScraper) Scrape() {
	s.mu.Lock()
	defer s.mu.Unlock()

	entries, err := filepath.Glob(filepath.Join(s.jsonlDir, "*.jsonl"))
	if err != nil {
		return
	}

	total := 0
	for _, path := range entries {
		module := moduleFromPath(path)
		n, newOff, info, err := s.scrapeFile(path, module)
		if err != nil {
			continue
		}
		if info != nil {
			s.fileInfos[module] = info
		}
		if newOff != s.fileOffsets[module] {
			s.fileOffsets[module] = newOff
		}
		total += n
	}

	if total > 0 {
		log.Printf("[metrics] JSONLScraper 采集了 %d 条新指标", total)
	}
}

// scrapeFile 从已记录的 offset 开始读取 JSONL 文件, 回放完整的新行到 Prometheus。
// 只消费以换行结束的行, 正在追加的尾行留到下次 scrape, 避免跳过半行。
func (s *JSONLScraper) scrapeFile(path, module string) (int, int64, os.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, s.fileOffsets[module], nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, s.fileOffsets[module], nil, err
	}

	offset := s.fileOffsets[module]
	if saved := s.fileInfos[module]; saved != nil {
		// 换文件 (rename/rotate) 或截断: 从头读新文件。
		if !os.SameFile(saved, info) || info.Size() < offset {
			offset = 0
		}
	}

	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return 0, offset, info, err
	}

	type jsonlEvent struct {
		Timestamp string            `json:"ts"`
		Module    string            `json:"module"`
		Name      string            `json:"name"`
		Value     float64           `json:"value"`
		Labels    map[string]string `json:"labels"`
	}

	count := 0
	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		line, rerr := reader.ReadBytes('\n')
		if len(line) > 0 && line[len(line)-1] == '\n' {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var evt jsonlEvent
				if json.Unmarshal(trimmed, &evt) == nil {
					recordPromMetric(evt.Module, evt.Name, evt.Value, evt.Labels)
					count++
				}
			}
			offset += int64(len(line))
		}
		if rerr != nil {
			if rerr == io.EOF {
				break
			}
			return count, offset, info, rerr
		}
	}
	return count, offset, info, nil
}

// ScrapeAndServe 包装 http.Handler, 在请求处理前执行一次 Scrape。
// 用于包装 /metrics handler, 确保每次 Prometheus 采集都能拿到最新数据。
type ScrapeAndServe struct {
	scraper *JSONLScraper
	handler http.Handler
}

// ServeHTTP 在转发给内层 handler 之前先 Scrape 一次, 保证本次采集能拿到最新行。
func (s *ScrapeAndServe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.scraper.Scrape()
	s.handler.ServeHTTP(w, r)
}

// WrapWithScrape 用 JSONLScraper 包装 http.Handler, 每次请求前自动 scrape。
func WrapWithScrape(scraper *JSONLScraper, handler http.Handler) http.Handler {
	return &ScrapeAndServe{scraper: scraper, handler: handler}
}

// moduleFromPath 从 "<module>.jsonl" 文件名里取回 module 名 (去扩展名)。
func moduleFromPath(path string) string {
	base := filepath.Base(path)
	return base[:len(base)-len(".jsonl")]
}
