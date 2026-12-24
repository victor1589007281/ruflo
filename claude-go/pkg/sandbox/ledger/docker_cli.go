package ledger

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// NewCLIDockerLister 返回生产用 DockerLister：通过参数数组直接 exec `docker ps`（不经 shell），
// 仅查询带 label <labelKey>=true 的容器。labelKey 为空时使用 DefaultLabelKey。
//
// 注意：单测只使用注入的 fake DockerLister，绝不调用本函数连真实 docker daemon。
func NewCLIDockerLister(labelKey string) DockerLister {
	if labelKey == "" {
		labelKey = DefaultLabelKey
	}
	return func(ctx context.Context) ([]DockerContainer, error) {
		cmd := exec.CommandContext(ctx, "docker",
			"ps", "-a",
			"--filter", "label="+labelKey+"=true",
			"--format", "{{json .}}",
		)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("docker ps failed: %w: %s", err, strings.TrimSpace(stderr.String()))
		}
		var result []DockerContainer
		for _, line := range bytes.Split(out, []byte("\n")) {
			line = bytes.TrimSpace(line)
			if len(line) == 0 {
				continue
			}
			// docker ps --format '{{json .}}' 中 Names/Labels/CreatedAt 均为字符串字段
			var raw struct {
				ID        string `json:"ID"`
				Names     string `json:"Names"`
				Labels    string `json:"Labels"`
				State     string `json:"State"`
				CreatedAt string `json:"CreatedAt"`
			}
			if err := json.Unmarshal(line, &raw); err != nil {
				continue // 跳过异常行，不让单行格式差异中断清理
			}
			labels := parseDockerLabels(raw.Labels)
			// 二次确认标签，防 docker CLI 异常输出
			if labels[labelKey] != "true" {
				continue
			}
			var names []string
			if raw.Names != "" {
				for _, n := range strings.Split(raw.Names, ",") {
					if n = strings.TrimSpace(n); n != "" {
						names = append(names, n)
					}
				}
			}
			result = append(result, DockerContainer{
				ID:        raw.ID,
				Names:     names,
				Labels:    labels,
				State:     raw.State,
				CreatedAt: parseDockerCreatedAt(raw.CreatedAt),
			})
		}
		return result, nil
	}
}

// NewCLIDockerRemover 返回生产用 DockerRemover：参数数组 exec `docker rm -f <id>`（不经 shell）。
// 容器已不存在（输出含 "No such container"）时按幂等成功返回 nil。
func NewCLIDockerRemover() DockerRemover {
	return func(ctx context.Context, id string) error {
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("docker rm: empty container id")
		}
		cmd := exec.CommandContext(ctx, "docker", "rm", "-f", id)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			msg := stderr.String()
			if strings.Contains(msg, "No such container") {
				return nil
			}
			return fmt.Errorf("docker rm failed: %w: %s", err, strings.TrimSpace(msg))
		}
		return nil
	}
}

func parseDockerLabels(s string) map[string]string {
	out := make(map[string]string)
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if k, v, ok := strings.Cut(part, "="); ok {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out
}

func parseDockerCreatedAt(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05 -0700 MST",
		"2006-01-02 15:04:05 -0700",
		time.RFC3339Nano,
		time.RFC3339,
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}
