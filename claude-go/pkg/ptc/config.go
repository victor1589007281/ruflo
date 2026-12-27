// Package ptc implements MiniMax-style Programmatic Tool Calling (run_code):
// the model writes a small JavaScript program that invokes host tools through a
// bridge, while every subcall still goes through pkg/tool.RunToolUse (owner,
// confirmation, hooks, permissions, approvals, result limits, read cache).
package ptc

import (
	"os"
	"strconv"
	"strings"
)

const (
	// EnabledEnv toggles the run_code tool. Default off.
	EnabledEnv = "CLAUDE_GO_PTC_ENABLED"
	// AltEnabledEnv is accepted as a shorter alias.
	AltEnabledEnv = "CLAUDE_GO_PTC"
)

// Config holds run_code runtime limits. All values are configurable via env
// (see ConfigFromEnv) and are embedded in the tool result stats for A/B.
type Config struct {
	Enabled                  bool
	DefaultWallMS            int
	MaxWallMS                int
	ShutdownGraceMS          int
	MaxToolCalls             int
	MaxParallel              int
	MaxBridgeMessageBytes    int
	MaxResultBytes           int
	MaxUnconsumedResultBytes int
	OuterResultBytes         int
	ConsoleBytes             int
	MaxCallStack             int
}

// DefaultConfig returns the baseline limits from the PTC design report.
func DefaultConfig() Config {
	return Config{
		DefaultWallMS:            120000,
		MaxWallMS:                3600000,
		ShutdownGraceMS:          5000,
		MaxToolCalls:             100,
		MaxParallel:              16,
		MaxBridgeMessageBytes:    16 << 20,
		MaxResultBytes:           16 << 20,
		MaxUnconsumedResultBytes: 32 << 20,
		OuterResultBytes:         64 << 10,
		ConsoleBytes:             16 << 10,
		MaxCallStack:             4096,
	}
}

// EnabledFromEnv interprets CLAUDE_GO_PTC_ENABLED / CLAUDE_GO_PTC.
// Unset defaults to false (off). Truthy: 1/true/on/yes; falsy: 0/false/off/no.
func EnabledFromEnv() bool {
	return parseEnabledEnv(os.Getenv)
}

func parseEnabledEnv(getenv func(string) string) bool {
	for _, key := range []string{EnabledEnv, AltEnabledEnv} {
		v := strings.ToLower(strings.TrimSpace(getenv(key)))
		if v == "" {
			continue
		}
		switch v {
		case "1", "true", "on", "yes", "enable", "enabled":
			return true
		case "0", "false", "off", "no", "disable", "disabled":
			return false
		}
	}
	return false
}

// ConfigFromEnv returns default limits overridden by PTC env knobs and sets
// Enabled from CLAUDE_GO_PTC_ENABLED. Invalid numbers are ignored (defaults
// kept) so a typo never weakens safety limits silently.
func ConfigFromEnv() Config {
	return configFromEnv(os.Getenv)
}

func configFromEnv(getenv func(string) string) Config {
	cfg := DefaultConfig()
	cfg.Enabled = parseEnabledEnv(getenv)
	overridePositiveInt(&cfg.DefaultWallMS, getenv, "CLAUDE_GO_PTC_DEFAULT_WALL_MS")
	overridePositiveInt(&cfg.MaxWallMS, getenv, "CLAUDE_GO_PTC_MAX_WALL_MS")
	overridePositiveInt(&cfg.ShutdownGraceMS, getenv, "CLAUDE_GO_PTC_SHUTDOWN_GRACE_MS")
	overridePositiveInt(&cfg.MaxToolCalls, getenv, "CLAUDE_GO_PTC_MAX_TOOL_CALLS")
	overridePositiveInt(&cfg.MaxParallel, getenv, "CLAUDE_GO_PTC_MAX_PARALLEL")
	overridePositiveInt(&cfg.MaxBridgeMessageBytes, getenv, "CLAUDE_GO_PTC_MAX_BRIDGE_MESSAGE_BYTES")
	overridePositiveInt(&cfg.MaxResultBytes, getenv, "CLAUDE_GO_PTC_MAX_RESULT_BYTES")
	overridePositiveInt(&cfg.MaxUnconsumedResultBytes, getenv, "CLAUDE_GO_PTC_MAX_UNCONSUMED_RESULT_BYTES")
	overridePositiveInt(&cfg.OuterResultBytes, getenv, "CLAUDE_GO_PTC_OUTER_RESULT_BYTES")
	overridePositiveInt(&cfg.ConsoleBytes, getenv, "CLAUDE_GO_PTC_CONSOLE_BYTES")
	overridePositiveInt(&cfg.MaxCallStack, getenv, "CLAUDE_GO_PTC_MAX_CALL_STACK")
	cfg.Normalize()
	return cfg
}

// Normalize fills non-positive fields with defaults and enforces MaxWall >= DefaultWall.
func (c *Config) Normalize() {
	d := DefaultConfig()
	if c.DefaultWallMS <= 0 {
		c.DefaultWallMS = d.DefaultWallMS
	}
	if c.MaxWallMS <= 0 {
		c.MaxWallMS = d.MaxWallMS
	}
	if c.MaxWallMS < c.DefaultWallMS {
		c.MaxWallMS = c.DefaultWallMS
	}
	if c.ShutdownGraceMS <= 0 {
		c.ShutdownGraceMS = d.ShutdownGraceMS
	}
	if c.MaxToolCalls <= 0 {
		c.MaxToolCalls = d.MaxToolCalls
	}
	if c.MaxParallel <= 0 {
		c.MaxParallel = d.MaxParallel
	}
	if c.MaxBridgeMessageBytes <= 0 {
		c.MaxBridgeMessageBytes = d.MaxBridgeMessageBytes
	}
	if c.MaxResultBytes <= 0 {
		c.MaxResultBytes = d.MaxResultBytes
	}
	if c.MaxUnconsumedResultBytes <= 0 {
		c.MaxUnconsumedResultBytes = d.MaxUnconsumedResultBytes
	}
	if c.OuterResultBytes <= 0 {
		c.OuterResultBytes = d.OuterResultBytes
	}
	if c.ConsoleBytes <= 0 {
		c.ConsoleBytes = d.ConsoleBytes
	}
	if c.MaxCallStack <= 0 {
		c.MaxCallStack = d.MaxCallStack
	}
}

func overridePositiveInt(dst *int, getenv func(string) string, keys ...string) {
	for _, key := range keys {
		raw := strings.TrimSpace(getenv(key))
		if raw == "" {
			continue
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			continue
		}
		*dst = n
		return
	}
}
