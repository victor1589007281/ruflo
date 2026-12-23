package main

import (
	"os"

	"github.com/anthropic/claude-go/pkg/remotecontrol"
	"github.com/spf13/cobra"
)

// rcMCPServerCmd 暴露 WP4 的会话内 MCP 桥服务 (rc-mcp-server)，由 Claude CLI 按需 spawn。
// 参数原样透传给 RunMCPServerCLI，禁用 cobra flag 解析以免吞掉 --session / --bridge-url 等。
func rcMCPServerCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "rc-mcp-server",
		Short:              "Remote Control session MCP bridge server (internal)",
		SilenceUsage:       true,
		SilenceErrors:      true,
		DisableFlagParsing: true,
		Run: func(cmd *cobra.Command, args []string) {
			os.Exit(remotecontrol.RunMCPServerCLI(args))
		},
	}
}

// rcSupervisorCmd 暴露 WP6 的脱离会话常驻 supervisor (rc-supervisor)，供 detached runner spawn。
func rcSupervisorCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "rc-supervisor",
		Short:              "Remote Control detached turn supervisor (internal)",
		SilenceUsage:       true,
		SilenceErrors:      true,
		DisableFlagParsing: true,
		Run: func(cmd *cobra.Command, args []string) {
			os.Exit(remotecontrol.RunSupervisorCLI(args))
		},
	}
}
