package main

import (
	"testing"

	"github.com/anthropic/claude-go/pkg/tool"
)

func TestCLIDefaultToolsPoolEnabled(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		wl   bool
		want bool
	}{
		{"默认无白名单开启", nil, false, true},
		{"默认有白名单关闭保护白名单契约", nil, true, false},
		{"env显式on即使带白名单也开", map[string]string{tool.EnvToolsPool: "on"}, true, true},
		{"env显式off无白名单也关", map[string]string{tool.EnvToolsPool: "off"}, false, false},
		{"env 0 关", map[string]string{tool.EnvToolsPool: "0"}, false, false},
		{"env未识别值回退默认", map[string]string{tool.EnvToolsPool: "weird"}, false, true},
	}
	for _, tc := range cases {
		getenv := func(k string) string { return tc.env[k] }
		if got := cliDefaultToolsPoolEnabled(getenv, tc.wl); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}
