// memd-sync 把 Claude Code 的记忆文件单向同步进 memd。
//
// 用法：
//
//	memd-sync [--dir "glob[,glob...]"] [--dry-run] [--limit N] [--owner id]
//
// 默认扫描 ~/.claude/projects/*/memory/*.md。--dry-run 不联网，只输出统计与
// 样本。密钥命中会跳过，报告里只列路径，不打印密钥内容。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/anthropic/claude-go/pkg/memsync"
)

func main() {
	defaultDir := memsync.DefaultPattern
	if v := strings.TrimSpace(os.Getenv("MEMD_SYNC_DIR")); v != "" {
		defaultDir = v
	}
	var (
		dir     = flag.String("dir", defaultDir, "记忆目录 glob，逗号分隔可多个")
		dryRun  = flag.Bool("dry-run", false, "只统计与取样，不联网写入")
		limit   = flag.Int("limit", 0, "最多处理多少个文件（0=不限）")
		owner   = flag.String("owner", "", "memd owner_id（默认 MEMD_OWNER 或当前用户）")
		actor   = flag.String("actor", "", "provenance.actor（默认 MEMD_ACTOR 或 memd-sync）")
		baseURL = flag.String("url", "", "memd 地址（默认 MEMD_URL 或 http://127.0.0.1:8080）")
	)
	flag.Parse()

	patterns := splitPatterns(*dir)
	client := memsync.NewClientFromEnv()
	if client.CredentialErr != nil {
		fmt.Fprintf(os.Stderr, "memd-sync: %v\n", client.CredentialErr)
		os.Exit(1)
	}
	if *baseURL != "" {
		// --url only overrides the endpoint; preserve the token-aware client.
		client.BaseURL = strings.TrimRight(strings.TrimSpace(*baseURL), "/")
	}
	opts := memsync.Options{
		Patterns: patterns,
		Owner:    *owner,
		Actor:    *actor,
		Limit:    *limit,
		DryRun:   *dryRun,
		Client:   client,
	}
	if *baseURL == "" && os.Getenv("MEMD_URL") == "" && !*dryRun {
		fmt.Fprintln(os.Stderr, "memd-sync: MEMD_URL not set, using http://127.0.0.1:8080")
	}

	res, err := memsync.Run(context.Background(), opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "memd-sync: %v\n", err)
		os.Exit(1)
	}

	out := json.NewEncoder(os.Stdout)
	out.SetIndent("", "  ")
	if err := out.Encode(res); err != nil {
		fmt.Fprintf(os.Stderr, "memd-sync: encode report: %v\n", err)
		os.Exit(1)
	}

	if res.DryRun {
		fmt.Fprintf(os.Stderr, "memd-sync: dry-run scanned=%d eligible=%d would_write=%d secrets=%d\n",
			res.Scanned, res.Eligible, res.WouldWrite, res.SkippedSecrets)
	} else {
		fmt.Fprintf(os.Stderr, "memd-sync: scanned=%d eligible=%d written=%d failed=%d secrets=%d\n",
			res.Scanned, res.Eligible, res.Written, len(res.Failed), res.SkippedSecrets)
	}
	if len(res.Failed) > 0 {
		os.Exit(1)
	}
}

func splitPatterns(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
