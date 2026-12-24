//go:build linux

package microvm

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
)

// newc (070701) cpio 纯标准库读写器：不依赖外部 cpio/gzip 命令。

type cpioEntry struct {
	Name  string // 规范化相对路径（不带前导 ./ 或 /）
	Mode  uint32 // 含 S_IFMT 类型位（如 0100755、0040755、0120777）
	Data  []byte // 文件内容；目录为 nil；符号链接为目标路径字节
	Nlink uint32
}

const (
	cpioModeDir  = 0o040000
	cpioModeReg  = 0o100000
	cpioModeLink = 0o120000
)

func cleanCpioName(name string) string {
	name = strings.TrimPrefix(name, "./")
	name = strings.TrimPrefix(name, "/")
	name = path.Clean(name)
	if name == "." || name == "/" {
		return ""
	}
	return name
}

func align4(n int) int {
	return (4 - (n % 4)) % 4
}

func parseHex8(b []byte) (uint32, error) {
	v, err := strconv.ParseUint(string(b), 16, 32)
	if err != nil {
		return 0, err
	}
	return uint32(v), nil
}

// readNewc 读取一段（或拼接的多个 segment）newc 归档，遇到 TRAILER!!! 跳过空洞后继续解析后续 segment。
func readNewc(r io.Reader) ([]cpioEntry, error) {
	var out []cpioEntry
	byName := map[string]int{}
	buf, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	pos := 0
	for pos+110 <= len(buf) {
		// 跳过全零对齐填充（段尾最多 512 字节块对齐零）
		if pos%4 == 0 {
			allZero := true
			lim := pos + 512
			if lim > len(buf) {
				lim = len(buf)
			}
			for i := pos; i < lim; i++ {
				if buf[i] != 0 {
					allZero = false
					break
				}
			}
			if allZero {
				break
			}
		}
		magic := string(buf[pos : pos+6])
		if magic != "070701" && magic != "070702" {
			return nil, fmt.Errorf("newc: bad magic %q at offset %d", magic, pos)
		}
		hdr := buf[pos : pos+110]
		pos += 110
		fields := make([]uint32, 13)
		for i := 0; i < 13; i++ {
			v, err := parseHex8(hdr[6+i*8 : 6+(i+1)*8])
			if err != nil {
				return nil, fmt.Errorf("newc: bad hex field %d: %w", i, err)
			}
			fields[i] = v
		}
		mode := fields[1]
		nlink := fields[5]
		fileSize := int(fields[6])
		nameSize := int(fields[11])
		if nameSize <= 0 || pos+nameSize > len(buf) {
			return nil, errors.New("newc: invalid namesize")
		}
		name := cleanCpioName(string(bytes.TrimRight(buf[pos:pos+nameSize], "\x00")))
		pos += nameSize
		pos += align4(pos)
		if pos+fileSize > len(buf) {
			return nil, errors.New("newc: truncated file data")
		}
		data := buf[pos : pos+fileSize]
		pos += fileSize
		pos += align4(pos)

		if name == "TRAILER!!!" {
			continue
		}
		if name == "" {
			continue
		}
		if nlink == 0 {
			nlink = 1
		}
		cp := append([]byte(nil), data...)
		if idx, ok := byName[name]; ok {
			out[idx] = cpioEntry{Name: name, Mode: mode, Data: cp, Nlink: nlink}
		} else {
			byName[name] = len(out)
			out = append(out, cpioEntry{Name: name, Mode: mode, Data: cp, Nlink: nlink})
		}
	}
	return out, nil
}

func writeOneNewc(w io.Writer, ino uint32, name string, mode uint32, nlink uint32, data []byte) error {
	if nlink == 0 {
		nlink = 1
	}
	nameSize := len(name) + 1
	hdr := fmt.Sprintf("070701%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x",
		ino, mode, 0, 0, nlink, 0, uint32(len(data)), 0, 0, 0, 0, uint32(nameSize), 0)
	if _, err := io.WriteString(w, hdr); err != nil {
		return err
	}
	if _, err := io.WriteString(w, name+"\x00"); err != nil {
		return err
	}
	var pad [4]byte
	if p := align4(110 + nameSize); p > 0 {
		if _, err := w.Write(pad[:p]); err != nil {
			return err
		}
	}
	if len(data) > 0 {
		if _, err := w.Write(data); err != nil {
			return err
		}
		if p := align4(len(data)); p > 0 {
			if _, err := w.Write(pad[:p]); err != nil {
				return err
			}
		}
	}
	return nil
}

// writeNewc 将条目按顺序写为单个 newc 归档并以 TRAILER!!! 结束。
func writeNewc(w io.Writer, entries []cpioEntry) error {
	// 去重（后写覆盖先写，保持先写位置顺序）
	dedup := make([]cpioEntry, 0, len(entries))
	idx := map[string]int{}
	for _, e := range entries {
		n := cleanCpioName(e.Name)
		if n == "" {
			continue
		}
		ce := cpioEntry{Name: n, Mode: e.Mode, Data: e.Data, Nlink: e.Nlink}
		if i, ok := idx[n]; ok {
			dedup[i] = ce
		} else {
			idx[n] = len(dedup)
			dedup = append(dedup, ce)
		}
	}
	var ino uint32 = 1
	for _, e := range dedup {
		if err := writeOneNewc(w, ino, e.Name, e.Mode, e.Nlink, e.Data); err != nil {
			return err
		}
		ino++
	}
	return writeOneNewc(w, ino, "TRAILER!!!", 0, 1, nil)
}

func decodeInitramfs(raw []byte) ([]cpioEntry, error) {
	r := bytes.NewReader(raw)
	var src io.Reader = r
	if len(raw) >= 2 && raw[0] == 0x1f && raw[1] == 0x8b {
		gz, err := gzip.NewReader(r)
		if err != nil {
			return nil, fmt.Errorf("open base initramfs gzip: %w", err)
		}
		defer gz.Close()
		src = gz
	}
	return readNewc(src)
}

// buildGuestInitramfs 以官方 Alpine initramfs（gzip 压缩或裸 cpio）为底座生成 microVM initramfs.gz：
// 注入静态 PID1 (/init)、sbx-guest-init 软链、sandbox-supervisor、0600 token 文件与常用 busybox 软链。
func buildGuestInitramfs(baseRaw, initBin, supBin []byte, token string) ([]byte, error) {
	base, err := decodeInitramfs(baseRaw)
	if err != nil {
		return nil, err
	}
	skip := map[string]bool{
		"init":                        true,
		"run/sbx/token":               true,
		"usr/local/bin/sbx-guest-init": true,
		"usr/local/bin/sandbox-supervisor": true,
		"tmp":                         true,
	}
	hasBinBusybox := false
	hasBinSh := false
	out := make([]cpioEntry, 0, len(base)+32)
	seen := map[string]bool{}
	for _, e := range base {
		if skip[e.Name] {
			continue
		}
		if e.Name == "bin/busybox" {
			hasBinBusybox = true
		}
		if e.Name == "bin/sh" {
			hasBinSh = true
		}
		seen[e.Name] = true
		out = append(out, e)
	}
	// 确保目录存在
	ensureDir := func(name string, mode uint32) {
		if seen[name] {
			return
		}
		seen[name] = true
		out = append(out, cpioEntry{Name: name, Mode: cpioModeDir | mode, Nlink: 2})
	}
	ensureDir("tmp", 0o1777)
	ensureDir("run", 0o755)
	ensureDir("run/sbx", 0o755)
	ensureDir("usr", 0o755)
	ensureDir("usr/local", 0o755)
	ensureDir("usr/local/bin", 0o755)
	ensureDir("bin", 0o755)

	// 常用 busybox applet 绝对路径软链（若底座未提供则补齐），确保 sh/awk/sleep/nc 等可直接调用。
	applets := []string{
		"awk", "cat", "sleep", "ls", "ip", "ifconfig", "mount", "umount", "uname",
		"mkdir", "rm", "cp", "mv", "ps", "kill", "env", "grep", "head", "tail", "wc",
		"find", "date", "id", "pwd", "chmod", "touch", "dd", "free", "hostname", "wget",
		"nc", "tr", "sed", "cut", "sort", "uniq", "expr", "printf", "basename", "dirname",
		"readlink", "ln", "stat", "tee", "du", "df", "sync", "echo", "true", "false", "test",
	}
	if hasBinBusybox {
		for _, app := range applets {
			p := "bin/" + app
			if !seen[p] {
				out = append(out, cpioEntry{Name: p, Mode: cpioModeLink | 0o777, Data: []byte("/bin/busybox"), Nlink: 1})
				seen[p] = true
			}
		}
	}
	if !hasBinSh {
		if hasBinBusybox {
			out = append(out, cpioEntry{Name: "bin/sh", Mode: cpioModeLink | 0o777, Data: []byte("/bin/busybox"), Nlink: 1})
		} else {
			return nil, errors.New("base initramfs lacks /bin/busybox and /bin/sh")
		}
	}

	out = append(out,
		cpioEntry{Name: "init", Mode: cpioModeReg | 0o755, Data: initBin, Nlink: 1},
		cpioEntry{Name: "usr/local/bin/sbx-guest-init", Mode: cpioModeLink | 0o777, Data: []byte("/init"), Nlink: 1},
		cpioEntry{Name: "usr/local/bin/sandbox-supervisor", Mode: cpioModeReg | 0o755, Data: supBin, Nlink: 1},
	)
	if token != "" {
		out = append(out, cpioEntry{Name: "run/sbx/token", Mode: cpioModeReg | 0o600, Data: []byte(token), Nlink: 1})
	}

	var rawBuf bytes.Buffer
	if err := writeNewc(&rawBuf, out); err != nil {
		return nil, err
	}
	var gzBuf bytes.Buffer
	gw, _ := gzip.NewWriterLevel(&gzBuf, gzip.BestSpeed)
	if _, err := gw.Write(rawBuf.Bytes()); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return gzBuf.Bytes(), nil
}
