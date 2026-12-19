package memsync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Options 控制一次同步。
type Options struct {
	// Patterns 是记忆文件 glob，可多个；空则用 DefaultPattern。
	Patterns []string
	// Owner 写入 memd 的 owner_id。
	Owner string
	// Actor 写入 provenance.actor。
	Actor string
	// Limit > 0 时只处理前 Limit 个文件（排序后）。
	Limit int
	// DryRun 只统计与取样，绝不联网。
	DryRun bool
	// Client 为空时按 MEMD_URL 构造。
	Client *Client
}

// Skip 记录被跳过的文件，Reason 不含密钥内容。
type Skip struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Failure 记录写入失败的文件。
type Failure struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

// Sample 是 dry-run 的写入样本，不包含正文，避免二次泄漏。
type Sample struct {
	Path            string  `json:"path"`
	ID              string  `json:"id"`
	WriteID         string  `json:"write_id"`
	Name            string  `json:"name,omitempty"`
	Kind            string  `json:"kind"`
	Layer           string  `json:"layer"`
	Scope           []Scope `json:"scope"`
	ScopeConfidence float64 `json:"scope_confidence"`
	Trust           string  `json:"trust"`
	ContentChars    int     `json:"content_chars"`
	Cues            []Cue   `json:"cues,omitempty"`
	AllowUnknown    bool    `json:"allow_unknown_scope,omitempty"`
	Type            string  `json:"metadata_type,omitempty"`
}

// Result 是一次同步的报告。
type Result struct {
	DryRun         bool      `json:"dry_run"`
	Scanned        int       `json:"scanned"`
	Eligible       int       `json:"eligible"`
	Written        int       `json:"written"`
	WouldWrite     int       `json:"would_write"`
	SkippedSecrets int       `json:"skipped_secrets"`
	Skipped        []Skip    `json:"skipped,omitempty"`
	Failed         []Failure `json:"failed,omitempty"`
	Samples        []Sample  `json:"samples,omitempty"`
}

// DefaultActor 与 DefaultOwner 提供本地默认值；cmd 可覆盖。
func DefaultActor() string {
	if v := strings.TrimSpace(os.Getenv("MEMD_ACTOR")); v != "" {
		return v
	}
	return "memd-sync"
}

func DefaultOwner() string {
	if v := strings.TrimSpace(os.Getenv("MEMD_OWNER")); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("USER")); v != "" {
		return v
	}
	return "unknown"
}

// BuildWriteRequest 把一条记忆映射为 memd write 请求。
// 同步器 trust 一律 observed，绝不自封 authoritative/verified（§10.1/§15.5）。
func BuildWriteRequest(mf *MemoryFile, owner, actor string) (WriteRequest, error) {
	content := mf.Body
	if content == "" {
		content = strings.TrimSpace(mf.Description)
	}
	if content == "" {
		return WriteRequest{}, fmt.Errorf("empty content")
	}
	kind := ClassifyKind(mf.Type, content)
	scope, confidence, unknown := InferScope(mf.Name, mf.Description)
	allowUnknown := unknown
	if len(scope) == 0 {
		scope = []Scope{UnknownScope}
		confidence = 0.2
		allowUnknown = true
	}
	if actor == "" {
		actor = DefaultActor()
	}
	if owner == "" {
		owner = DefaultOwner()
	}
	rec := Record{
		Content:         content,
		Kind:            kind,
		Layer:           LayerForKind(kind),
		Scope:           scope,
		ScopeConfidence: confidence,
		Trust:           TrustObserved,
		Provenance: Provenance{
			Source: "file-sync",
			Ref:    "file:" + mf.Path,
			Actor:  actor,
		},
		Anchors:  []any{},
		Cues:     ScopeCues(scope),
		AntiCues: []any{},
	}
	return WriteRequest{
		WriteID:           mf.WriteID(),
		Lane:              "hot",
		Actor:             actor,
		OwnerID:           owner,
		Record:            rec,
		AllowUnknownScope: allowUnknown,
	}, nil
}

// Run 执行一次同步。Discover 失败才返回 error；单文件错误进 Result.Failed。
func Run(ctx context.Context, opts Options) (Result, error) {
	res := Result{DryRun: opts.DryRun}
	paths, err := Discover(opts.Patterns)
	if err != nil {
		return res, err
	}
	if opts.Limit > 0 && len(paths) > opts.Limit {
		paths = paths[:opts.Limit]
	}
	res.Scanned = len(paths)
	if len(paths) == 0 {
		return res, nil
	}

	owner := opts.Owner
	if owner == "" {
		owner = DefaultOwner()
	}
	actor := opts.Actor
	if actor == "" {
		actor = DefaultActor()
	}
	client := opts.Client
	if client == nil && !opts.DryRun {
		client = NewClientFromEnv()
	}
	if client != nil && client.CredentialErr != nil && !opts.DryRun {
		return res, client.CredentialErr
	}

	for _, path := range paths {
		mf, err := Load(path)
		if err != nil {
			// 未闭合 frontmatter 是坏文件（正文被文件头污染），需要人工修；
			// 其余才是 YAML 语法解析失败。两者分开报，运维才分得清。
			reason := "parse: "
			if errors.Is(err, ErrUnterminatedFrontMatter) {
				reason = "unterminated-frontmatter: "
			}
			res.Skipped = append(res.Skipped, Skip{Path: path, Reason: reason + oneLine(err.Error())})
			continue
		}
		// 先脱敏再导入：命中即隔离，只留路径与模式名。
		if hits := ScanSecrets(mf.Raw); len(hits) > 0 {
			res.SkippedSecrets++
			res.Skipped = append(res.Skipped, Skip{Path: path, Reason: "secret: " + strings.Join(hits, ",")})
			continue
		}
		req, err := BuildWriteRequest(mf, owner, actor)
		if err != nil {
			res.Skipped = append(res.Skipped, Skip{Path: path, Reason: err.Error()})
			continue
		}
		res.Eligible++

		if opts.DryRun {
			res.WouldWrite++
			if len(res.Samples) < 5 {
				res.Samples = append(res.Samples, Sample{
					Path:            path,
					ID:              mf.ID(),
					WriteID:         req.WriteID,
					Name:            mf.Name,
					Kind:            req.Record.Kind,
					Layer:           req.Record.Layer,
					Scope:           req.Record.Scope,
					ScopeConfidence: req.Record.ScopeConfidence,
					Trust:           req.Record.Trust,
					ContentChars:    len(req.Record.Content),
					Cues:            req.Record.Cues,
					AllowUnknown:    req.AllowUnknownScope,
					Type:            mf.Type,
				})
			}
			continue
		}

		if _, err := client.Write(ctx, req); err != nil {
			res.Failed = append(res.Failed, Failure{Path: path, Error: oneLine(err.Error())})
			continue
		}
		res.Written++
	}
	return res, nil
}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	// 按 rune 截断：错误信息里常带中文路径/字段名，按字节切会把最后一个
	// 字符劈成无效 UTF-8，写进 JSON 报告后前端显示为乱码。
	r := []rune(s)
	if len(r) > 240 {
		return string(r[:240]) + "..."
	}
	return s
}
