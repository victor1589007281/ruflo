//go:build linux

package microvm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

// qmpClient 极简 QMP 客户端（Unix socket + 行分隔 JSON），线程安全，每次请求带 context deadline。
type qmpClient struct {
	mu  sync.Mutex
	c   net.Conn
	br  *bufio.Reader
	err error
}

func dialQMP(ctx context.Context, socketPath string) (*qmpClient, error) {
	var lastErr error
	for {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("qmp dial %s: %w", socketPath, err)
		}
		d := net.Dialer{Timeout: 200 * time.Millisecond}
		c, err := d.DialContext(ctx, "unix", socketPath)
		if err == nil {
			q := &qmpClient{c: c, br: bufio.NewReader(c)}
			_ = c.SetDeadline(time.Now().Add(3 * time.Second))
			// 读 greeting
			line, err := q.br.ReadBytes('\n')
			if err != nil || !bytesContainsKey(line, `"QMP"`) {
				c.Close()
				return nil, errors.New("qmp: missing greeting")
			}
			if _, err := q.execLocked(ctx, "qmp_capabilities", nil); err != nil {
				c.Close()
				return nil, err
			}
			_ = c.SetDeadline(time.Time{})
			return q, nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("qmp dial %s: %w (last=%v)", socketPath, ctx.Err(), lastErr)
		case <-time.After(15 * time.Millisecond):
		}
	}
}

func bytesContainsKey(b []byte, sub string) bool {
	for i := 0; i+len(sub) <= len(b); i++ {
		if string(b[i:i+len(sub)]) == sub {
			return true
		}
	}
	return false
}

func (q *qmpClient) Exec(ctx context.Context, cmd string, args map[string]any) (json.RawMessage, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.err != nil {
		return nil, q.err
	}
	return q.execLocked(ctx, cmd, args)
}

func (q *qmpClient) execLocked(ctx context.Context, cmd string, args map[string]any) (json.RawMessage, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	dl := time.Now().Add(15 * time.Second)
	if ctx != nil {
		if cd, ok := ctx.Deadline(); ok && cd.Before(dl) {
			dl = cd
		}
	}
	_ = q.c.SetDeadline(dl)
	req := map[string]any{"execute": cmd}
	if args != nil {
		req["arguments"] = args
	}
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	b = append(b, '\n')
	if _, err := q.c.Write(b); err != nil {
		q.err = err
		return nil, err
	}
	for {
		line, err := q.br.ReadBytes('\n')
		if err != nil {
			q.err = err
			return nil, err
		}
		var resp struct {
			Return json.RawMessage `json:"return"`
			Error  *struct {
				Class string `json:"class"`
				Desc  string `json:"desc"`
			} `json:"error"`
			Event string `json:"event"`
		}
		if json.Unmarshal(line, &resp) != nil {
			continue
		}
		if resp.Event != "" {
			continue // 跳过异步事件通知
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("qmp %s error %s: %s", cmd, resp.Error.Class, resp.Error.Desc)
		}
		return resp.Return, nil
	}
}

func (q *qmpClient) Close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.c != nil {
		_ = q.c.Close()
	}
}

func (q *qmpClient) humanMon(ctx context.Context, commandLine string) error {
	_, err := q.Exec(ctx, "human-monitor-command", map[string]any{"command-line": commandLine})
	return err
}
