//go:build linux

// Command guest-init 是 microVM 内的 PID 1（同时充当 exec 资源限额 wrapper 与 supervisor launcher）。
// 由驱动以 //go:embed 嵌入并在宿主机静态编译后放入 initramfs。
package main

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// sysFinitModule 是 linux/amd64 的 finit_module(2) 系统调用号（syscall 包未导出该常量）。
const sysFinitModule = 313

func logCon(msg string) {
	if f, err := os.OpenFile("/dev/console", os.O_WRONLY, 0); err == nil {
		fmt.Fprintln(f, "[sbx-init] "+msg)
		_ = f.Close()
	}
}

func writeFile(p, val string) error { return os.WriteFile(p, []byte(val), 0o644) }

func mountAll() {
	for _, d := range []string{"/dev", "/proc", "/sys", "/sys/fs/cgroup", "/run/sbx", "/tmp"} {
		_ = os.MkdirAll(d, 0o755)
	}
	_ = os.Chmod("/tmp", 0o1777)
	_ = syscall.Mount("devtmpfs", "/dev", "devtmpfs", 0, "")
	_ = syscall.Mount("proc", "/proc", "proc", syscall.MS_NOSUID|syscall.MS_NODEV, "")
	_ = syscall.Mount("sysfs", "/sys", "sysfs", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, "")
	if err := syscall.Mount("none", "/sys/fs/cgroup", "cgroup2", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, ""); err != nil {
		logCon("mount cgroup2: " + err.Error())
	}
}

func loadModules() {
	b, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return
	}
	base := "/lib/modules/" + strings.TrimSpace(string(b)) + "/kernel/"
	mods := []string{
		"net/core/failover.ko",
		"drivers/net/net_failover.ko",
		"drivers/net/virtio_net.ko",
		"drivers/block/virtio_blk.ko",
	}
	for _, m := range mods {
		fd, err := syscall.Open(base+m, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
		if err != nil {
			continue
		}
		params := []byte{0}
		_, _, errno := syscall.Syscall(sysFinitModule, uintptr(fd), uintptr(unsafe.Pointer(&params[0])), 0)
		_ = syscall.Close(fd)
		if errno != 0 && errno != syscall.EEXIST {
			logCon(fmt.Sprintf("finit_module %s: %v", m, errno))
		}
	}
}

func nlAttr(typ uint16, data []byte) []byte {
	l := 4 + len(data)
	buf := make([]byte, (l+3)&^3)
	binary.LittleEndian.PutUint16(buf[0:2], uint16(l))
	binary.LittleEndian.PutUint16(buf[2:4], typ)
	copy(buf[4:], data)
	return buf
}

func netlinkReq(msgType uint16, flags uint16, seq uint32, body []byte) error {
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, syscall.NETLINK_ROUTE)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	h := make([]byte, 16)
	l := 16 + len(body)
	binary.LittleEndian.PutUint32(h[0:4], uint32(l))
	binary.LittleEndian.PutUint16(h[4:6], msgType)
	binary.LittleEndian.PutUint16(h[6:8], syscall.NLM_F_REQUEST|syscall.NLM_F_ACK|flags)
	binary.LittleEndian.PutUint32(h[8:12], seq)
	binary.LittleEndian.PutUint32(h[12:16], uint32(os.Getpid()))
	req := append(h, body...)
	sa := &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}
	if err := syscall.Sendto(fd, req, 0, sa); err != nil {
		return err
	}
	buf := make([]byte, 4096)
	n, _, err := syscall.Recvfrom(fd, buf, 0)
	if err != nil {
		return err
	}
	if n >= 20 && binary.LittleEndian.Uint16(buf[4:6]) == syscall.NLMSG_ERROR {
		code := int32(binary.LittleEndian.Uint32(buf[16:20]))
		if code != 0 && code != -int32(syscall.EEXIST) {
			return fmt.Errorf("netlink errno %d", code)
		}
	}
	return nil
}

func linkUp(name string) error {
	ifi, err := net.InterfaceByName(name)
	if err != nil {
		return err
	}
	body := make([]byte, 16)
	binary.LittleEndian.PutUint32(body[4:8], uint32(ifi.Index))
	binary.LittleEndian.PutUint32(body[8:12], 1) // IFF_UP
	binary.LittleEndian.PutUint32(body[12:16], 1)
	return netlinkReq(16, 0, 1, body) // RTM_NEWLINK
}

func addAddr(name, ipStr string, prefix uint8) error {
	ifi, err := net.InterfaceByName(name)
	if err != nil {
		return err
	}
	ip := net.ParseIP(ipStr).To4()
	attrs := append(nlAttr(2, ip), nlAttr(1, ip)...) // IFA_LOCAL, IFA_ADDRESS
	body := make([]byte, 8)
	body[0] = syscall.AF_INET
	body[1] = prefix
	binary.LittleEndian.PutUint32(body[4:8], uint32(ifi.Index))
	return netlinkReq(20, 0x400|0x200, 2, append(body, attrs...)) // RTM_NEWADDR
}

func addDefaultRoute(name, gwStr string) error {
	ifi, err := net.InterfaceByName(name)
	if err != nil {
		return err
	}
	gw := net.ParseIP(gwStr).To4()
	oif := make([]byte, 4)
	binary.LittleEndian.PutUint32(oif, uint32(ifi.Index))
	attrs := append(nlAttr(5, gw), nlAttr(4, oif)...) // RTA_GATEWAY, RTA_OIF
	body := make([]byte, 12)
	body[0] = syscall.AF_INET
	body[4] = 254 // RT_TABLE_MAIN
	body[5] = 3   // RTPROT_BOOT
	body[7] = 1   // RTN_UNICAST
	return netlinkReq(24, 0x400|0x200, 3, append(body, attrs...)) // RTM_NEWROUTE
}

func setupNetwork() {
	_ = linkUp("lo")
	for i := 0; i < 25; i++ {
		if _, err := net.InterfaceByName("eth0"); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := addAddr("eth0", "10.0.2.15", 24); err != nil {
		logCon("eth0 addr: " + err.Error())
	}
	if err := linkUp("eth0"); err != nil {
		logCon("eth0 up: " + err.Error())
	}
	if err := addDefaultRoute("eth0", "10.0.2.2"); err != nil {
		logCon("default route: " + err.Error())
	}
}

func setupSupervisorCgroups() {
	_ = writeFile("/sys/fs/cgroup/cgroup.subtree_control", "+memory +cpu +pids")
	_ = os.MkdirAll("/sys/fs/cgroup/sbx", 0o755)
	if err := writeFile("/sys/fs/cgroup/sbx/cgroup.subtree_control", "+memory +cpu +pids"); err != nil {
		logCon("sbx subtree_control: " + err.Error())
	}
	_ = os.MkdirAll("/sys/fs/cgroup/sbx/supervisor", 0o755)
	ents, _ := os.ReadDir("/sys/fs/cgroup/sbx")
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "ex-") {
			_ = writeFile("/sys/fs/cgroup/sbx/"+e.Name()+"/cgroup.kill", "1")
			_ = os.Remove("/sys/fs/cgroup/sbx/" + e.Name())
		}
	}
}

func filterEnv(keys ...string) []string {
	out := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		skip := false
		for _, k := range keys {
			if strings.HasPrefix(kv, k+"=") {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, kv)
		}
	}
	return out
}

func startSupervisor(token string) (*exec.Cmd, error) {
	cmd := exec.Command("/proc/self/exe", "--sbx-supervisor-launcher")
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWNS, Setpgid: true}
	env := filterEnv("SBX_TOKEN", "PATH")
	cmd.Env = append(env, "SBX_TOKEN="+token, "PATH=/usr/local/bin:/usr/bin:/bin:/sbin")
	if f, err := os.OpenFile("/dev/console", os.O_WRONLY, 0); err == nil {
		cmd.Stdout = f
		cmd.Stderr = f
		defer f.Close()
	}
	err := cmd.Start()
	return cmd, err
}

func supervisorLauncher() {
	_ = syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, "")
	if err := syscall.Mount("/sys/fs/cgroup/sbx", "/sys/fs/cgroup", "", syscall.MS_BIND, ""); err != nil {
		logCon("bind cgroup sbx: " + err.Error())
		os.Exit(1)
	}
	if err := writeFile("/sys/fs/cgroup/supervisor/cgroup.procs", strconv.Itoa(os.Getpid())); err != nil {
		logCon("move supervisor cgroup: " + err.Error())
		os.Exit(1)
	}
	_ = writeFile("/proc/self/oom_score_adj", "-800")
	tok := os.Getenv("SBX_TOKEN")
	if tok == "" {
		logCon("missing SBX_TOKEN")
		os.Exit(1)
	}
	env := filterEnv("SBX_TOKEN", "PATH")
	env = append(env, "SBX_TOKEN="+tok, "PATH=/usr/local/bin:/usr/bin:/bin:/sbin")
	err := syscall.Exec("/usr/local/bin/sandbox-supervisor", []string{
		"sandbox-supervisor", "--mode=supervisor", "--listen=0.0.0.0:17643",
	}, env)
	if err != nil {
		logCon("exec supervisor: " + err.Error())
		os.Exit(1)
	}
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--sbx-supervisor-launcher":
			supervisorLauncher()
			return
		case "--exec":
			execWrapper(os.Args[2:])
			return
		case "--exec-gate":
			execGate(os.Args[2:])
			return
		}
	}

	mountAll()
	t0 := time.Now()
	token := readToken()
	_ = os.Remove("/run/sbx/token") // 从 guest rootfs 删除明文 token 文件，只保留在 PID1/子进程内存 env
	setupSupervisorCgroups()
	loadModules()
	setupNetwork()
	logCon(fmt.Sprintf("init ready in %v", time.Since(t0)))

	var supPID int
	sigs := make(chan os.Signal, 32)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sigs
		if supPID > 0 {
			_ = syscall.Kill(-supPID, syscall.SIGTERM)
		}
		os.Exit(0)
	}()
	for {
		sup, err := startSupervisor(token)
		if err != nil || sup == nil {
			time.Sleep(200 * time.Millisecond)
			continue
		}
		supPID = sup.Process.Pid
		_ = sup.Process.Release() // 不保留 *os.Process 句柄，统一由下方 Wait4(-1) 回收
		for {
			var st syscall.WaitStatus
			pid, werr := syscall.Wait4(-1, &st, 0, nil)
			if werr == syscall.EINTR {
				continue
			}
			if werr != nil {
				time.Sleep(100 * time.Millisecond)
				break
			}
			if pid == supPID {
				break
			}
		}
		logCon("supervisor exited, restarting")
		time.Sleep(100 * time.Millisecond)
	}
}

func readToken() string {
	// 优先读 QEMU fw_cfg（不落盘、不进 argv/cmdline）；不可用时回退 initramfs 0600 文件。
	for i := 0; i < 5; i++ {
		b, err := os.ReadFile("/sys/firmware/qemu_fw_cfg/by_name/opt/sbx/token/raw")
		if err == nil && len(strings.TrimSpace(string(b))) > 0 {
			return strings.TrimSpace(string(b))
		}
		time.Sleep(10 * time.Millisecond)
	}
	b, _ := os.ReadFile("/run/sbx/token")
	return strings.TrimSpace(string(b))
}

func execGate(args []string) {
	i := 0
	for i < len(args) && args[i] != "--" {
		i++
	}
	if i >= len(args) || len(args[i+1:]) == 0 {
		os.Exit(2)
	}
	argv := args[i+1:]
	r := os.NewFile(3, "sbx-gate")
	if r != nil {
		one := make([]byte, 1)
		_, _ = r.Read(one)
		_ = r.Close()
	}
	path, err := exec.LookPath(argv[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "command not found:", argv[0])
		os.Exit(127)
	}
	if err := syscall.Exec(path, argv, os.Environ()); err != nil {
		fmt.Fprintln(os.Stderr, "exec failed:", err)
		os.Exit(127)
	}
}

// execWrapper 在独立子 cgroup 中运行命令，施加 memory.max / pids.max / cpu.max，
// 并用 fd3 管道门闩保证子进程先被移入目标 cgroup 再 exec（防止 fork 竞争逃逸限额）。
func execWrapper(args []string) {
	if len(args) < 4 {
		os.Exit(2)
	}
	memBytes, _ := strconv.ParseInt(args[0], 10, 64)
	pidsMax, _ := strconv.Atoi(args[1])
	cpuPct, _ := strconv.Atoi(args[2])
	rest := args[3:]
	if len(rest) == 0 || rest[0] != "--" {
		os.Exit(2)
	}
	argv := rest[1:]
	if len(argv) == 0 {
		os.Exit(2)
	}

	// 清理上次 wrapper 被超时 SIGKILL 后遗留的空 ex-* cgroup 目录（防止会话内长期累积）。
	if ents, rerr := os.ReadDir("/sys/fs/cgroup"); rerr == nil {
		for _, e := range ents {
			if e.IsDir() && strings.HasPrefix(e.Name(), "ex-") {
				sub := "/sys/fs/cgroup/" + e.Name()
				if b, err := os.ReadFile(sub + "/cgroup.procs"); err == nil && len(strings.TrimSpace(string(b))) == 0 {
					_ = writeFile(sub+"/cgroup.kill", "1")
					_ = os.Remove(sub)
				}
			}
		}
	}
	cgDir := fmt.Sprintf("/sys/fs/cgroup/ex-%d-%d", os.Getpid(), time.Now().UnixNano()%1000000)
	cleanup := func() {
		_ = writeFile(cgDir+"/cgroup.kill", "1")
		_ = os.Remove(cgDir)
	}
	if err := os.Mkdir(cgDir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "sbx-exec: mkdir cgroup failed:", err)
		os.Exit(125)
	}
	defer cleanup()

	if memBytes > 0 {
		if err := writeFile(cgDir+"/memory.max", strconv.FormatInt(memBytes, 10)); err != nil {
			fmt.Fprintln(os.Stderr, "sbx-exec: write memory.max failed:", err)
			cleanup()
			os.Exit(125)
		}
		// 不开启 memory.oom.group：只杀超限子进程（wrapper 自身 oom_score_adj 更低或默认），保留 exit 帧回传。
		_ = writeFile(cgDir+"/memory.oom.group", "0")
	}
	if pidsMax > 0 {
		_ = writeFile(cgDir+"/pids.max", strconv.Itoa(pidsMax))
	}
	if cpuPct > 0 {
		periodUS := 100000
		quotaUS := cpuPct * periodUS / 100
		if quotaUS < 1000 {
			quotaUS = 1000
		}
		_ = writeFile(cgDir+"/cpu.max", fmt.Sprintf("%d %d", quotaUS, periodUS))
	}

	rp, wp, err := os.Pipe()
	if err != nil {
		cleanup()
		os.Exit(125)
	}
	defer rp.Close()
	defer wp.Close()

	gateArgs := append([]string{"--exec-gate", cgDir, "--"}, argv...)
	cmd := exec.Command("/proc/self/exe", gateArgs...)
	cmd.ExtraFiles = []*os.File{rp}
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()
	if err := cmd.Start(); err != nil {
		cleanup()
		fmt.Fprintln(os.Stderr, "sbx-exec: start failed:", err)
		os.Exit(127)
	}
	_ = rp.Close()
	if err := writeFile(cgDir+"/cgroup.procs", strconv.Itoa(cmd.Process.Pid)); err != nil {
		_ = wp.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		cleanup()
		os.Exit(125)
	}
	_ = writeFile(fmt.Sprintf("/proc/%d/oom_score_adj", cmd.Process.Pid), "1000")
	_, _ = wp.Write([]byte{1})
	_ = wp.Close()

	_ = cmd.Wait()
	cleanup()

	if ps := cmd.ProcessState; ps != nil {
		if ws, ok := ps.Sys().(syscall.WaitStatus); ok {
			if ws.Signaled() {
				os.Exit(128 + int(ws.Signal()))
			}
		}
		if code := ps.ExitCode(); code >= 0 {
			os.Exit(code)
		}
	}
	os.Exit(1)
}
