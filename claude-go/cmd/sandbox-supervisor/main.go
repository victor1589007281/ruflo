// sandbox-supervisor 是沙箱 supervisor / relay 的纯静态可执行入口。
//
// supervisor 模式（默认）：
//
//	sandbox-supervisor --mode=supervisor --listen=0.0.0.0:17643 --token=... [--ready-file=...] [--role=exec-agent]
//
// relay 模式（包装执行业务 argv，直接透传 stdio 与退出码，不经 shell）：
//
//	sandbox-supervisor --mode=relay [--timeout=秒数] [--cwd=目录] -- <user argv...>
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox/agentproto"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sandbox-supervisor", flag.ContinueOnError)
	fs.SetOutput(stderr)

	mode := fs.String("mode", "supervisor", "运行模式：supervisor（默认）或 relay")
	listenAddr := fs.String("listen", "0.0.0.0:17643", "supervisor 监听地址（host:port）")
	token := fs.String("token", os.Getenv("SBX_TOKEN"), "鉴权 token（默认读 SBX_TOKEN 环境变量）")
	readyFile := fs.String("ready-file", "", "可选：监听就绪后原子写入 ready 的文件路径")
	role := fs.String("role", "exec-agent", "握手 hello_ack 宣告的角色名")
	timeoutSec := fs.Int("timeout", 0, "relay 子进程超时秒数（0 表示不限制）")
	cwd := fs.String("cwd", "", "relay 子进程工作目录（缺省继承）")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	rest := fs.Args()
	if len(rest) > 0 && rest[0] == "--" {
		rest = rest[1:]
	}

	switch *mode {
	case "supervisor":
		return runSupervisor(*listenAddr, *token, *readyFile, *role, stdout, stderr)
	case "relay":
		return runRelay(rest, *timeoutSec, *cwd, stderr)
	default:
		fmt.Fprintf(stderr, "unknown mode %q (want supervisor or relay)\n", *mode)
		return 2
	}
}

func runSupervisor(listenAddr, token, readyFile, role string, stdout, stderr io.Writer) int {
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		fmt.Fprintf(stderr, "listen failed: %v\n", err)
		return 1
	}
	defer ln.Close()

	// 先落盘 ready 文件，再输出 listening 行：保证外部看到 listening 行时 ready 探测文件必然已可读。
	if readyFile != "" {
		if err := agentproto.WriteReadyFile(readyFile); err != nil {
			fmt.Fprintf(stderr, "write ready file failed: %v\n", err)
			return 1
		}
	}

	// 仅打印监听地址一行纯文本供就绪探测解析，绝不打印 token 或环境变量。
	fmt.Fprintf(stdout, "listening on %s\n", ln.Addr().String())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	err = agentproto.Serve(ctx, ln, agentproto.ServerConfig{
		Token:     token,
		Role:      role,
		ReadyFile: readyFile,
	})
	if err != nil {
		fmt.Fprintf(stderr, "serve error: %v\n", err)
		return 1
	}
	return 0
}

func runRelay(argv []string, timeoutSec int, cwd string, stderr io.Writer) int {
	if len(argv) == 0 || argv[0] == "" {
		fmt.Fprintln(stderr, "relay mode requires command arguments after --")
		return 2
	}
	ctx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stopSignals()
	if timeoutSec > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
		defer cancel()
	}

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Process.Kill()
		}
		return nil
	}
	cmd.WaitDelay = 2 * time.Second

	err := cmd.Run()
	if err == nil {
		return 0
	}
	if ps := cmd.ProcessState; ps != nil {
		if ws, ok := ps.Sys().(syscall.WaitStatus); ok {
			if ws.Signaled() {
				return 128 + int(ws.Signal())
			}
			if ws.Exited() {
				return ws.ExitStatus()
			}
		}
		if code := ps.ExitCode(); code >= 0 {
			return code
		}
	}
	// Start 失败（二进制不存在 / cwd 不存在等）：约定返回 127，与 shell 习惯对齐。
	fmt.Fprintf(stderr, "relay exec failed: %v\n", err)
	return 127
}
