package agentproto

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// cgroupMemoryEventsPath 是 cgroup v2 memory.events 路径（包内变量便于单测注入临时文件）。
var cgroupMemoryEventsPath = "/sys/fs/cgroup/memory.events"

// parseOOMKillCount 解析 cgroup v2 memory.events 文本中的 oom_kill 计数。
// 文件不存在或缺少该字段时返回 ok=false，调用方回退原有退出码归因，不阻塞执行。
func parseOOMKillCount(content string) (uint64, bool) {
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "oom_kill" {
			v, err := strconv.ParseUint(fields[1], 10, 64)
			if err == nil {
				return v, true
			}
		}
	}
	return 0, false
}

func readCgroupOOMKillCount() (uint64, bool) {
	b, err := os.ReadFile(cgroupMemoryEventsPath)
	if err != nil {
		return 0, false
	}
	return parseOOMKillCount(string(b))
}

var (
	childOOMAdjOnce sync.Once
	childOOMAdjOK   bool
)

// protectChildOOMScoreAdj 把用户命令子进程的 oom_score_adj 预置为 1000 后 exec 原命令：
//  1. 非特权容器（drop ALL、/sys/fs/cgroup 只读）无法为子进程建独立内存子 cgroup，用户命令与 supervisor(PID 1)
//     同处一个容器内存 cgroup；OOM killer 若连坐杀掉 PID 1，会导致整容器 OOMKilled 重启、exec 断流丢 exit 帧。
//  2. 调低 supervisor 自身 oom_score_adj 需要 CAP_SYS_RESOURCE（且调高后再写回也违规），而子进程在 fork 后
//     把自己的 oom_score_adj 调高（>=当前值，如 1000）不需要任何特权。OOM 时内核必优先杀该子进程。
//  3. 用 exec "$@" 替换 shell 映像，保持原 PID、pgid（Setpgid 已生效）与真实退出码不变，超时/输出上限杀进程组不受影响。
func protectChildOOMScoreAdj(args []string) []string {
	if len(args) == 0 || !childOOMScoreAdjSupported() {
		return args
	}
	return append([]string{
		"/bin/sh", "-c",
		"echo 1000 2>/dev/null > /proc/self/oom_score_adj || true; exec \"$@\"",
		"sbx-exec",
	}, args...)
}

func childOOMScoreAdjSupported() bool {
	childOOMAdjOnce.Do(func() {
		if runtime.GOOS != "linux" {
			return
		}
		if _, err := os.Stat("/bin/sh"); err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		childOOMAdjOK = exec.CommandContext(ctx, "/bin/sh", "-c", "echo 1000 > /proc/self/oom_score_adj").Run() == nil
	})
	return childOOMAdjOK
}
