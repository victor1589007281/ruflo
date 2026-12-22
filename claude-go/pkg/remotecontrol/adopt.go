package remotecontrol

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// adopt.go — detached runner 进程存活与代际判据（/proc/<pid>/stat starttime ticks）。

// adoptProcessStartTime 返回 /proc/<pid>/stat 第 22 字段（starttime，clock ticks）。
// comm（第 2 字段）可能包含空格与括号，因此从最后一个 ')' 之后切分：
// 剩余部分 fields[0] 对应第 3 字段 state，fields[19] 对应第 22 字段 starttime。
// 进程不存在、僵尸（Z/X）或字段不足时返回 (0, false)。
func adoptProcessStartTime(pid int) (int64, bool) {
	if pid <= 0 {
		return 0, false
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, false
	}
	idx := bytes.LastIndexByte(b, ')')
	if idx < 0 || idx+1 >= len(b) {
		return 0, false
	}
	fields := strings.Fields(string(b[idx+1:]))
	if len(fields) <= 19 {
		return 0, false
	}
	state := fields[0]
	if state == "Z" || state == "X" || state == "x" {
		return 0, false
	}
	ticks, err := strconv.ParseInt(fields[19], 10, 64)
	if err != nil || ticks < 0 {
		return 0, false
	}
	return ticks, true
}

// adoptProcessAlive 校验 pid 存活、非僵尸且 starttime ticks 与期望完全一致（防 PID 复用）。
func adoptProcessAlive(pid int, expectedStartTime int64) bool {
	if pid <= 0 || expectedStartTime <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil || p == nil {
		return false
	}
	ticks, ok := adoptProcessStartTime(pid)
	return ok && ticks == expectedStartTime
}
