// wscyber 新增文件（上游不存在，native/patches/README.md，P8 节点隔离）：终端子进程的环境白名单与可选的
// OS 用户切换。由 run_command.go / run_command_unix.go / tools/terminal 的 overlay 调用，宿主（wscyber Hub）
// 启动时用 SetNodeIdentity 设定；未设定（nil）时只做环境白名单，其余与上游行为相同。仅支持 Unix（Hub 只发布 Linux）。
//
// 切换方式：Hub 为 root 时 exec.Cmd 用 SysProcAttr.Credential，PTY（无法注入 SysProcAttr）用 setpriv；
// Hub 非 root 时一律 `sudo -n -u <用户> -- env -i -- K=V... 程序 参数`（sudo 会重置环境，变量由 env 显式传）。

package tool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"mvdan.cc/sh/v3/interp"
)

// NodeIdentity 是终端/浏览器子进程要切换到的 OS 用户。
type NodeIdentity struct {
	User   string
	UID    uint32
	GID    uint32
	Groups []uint32
	Shell  string
	// Sudo 非空：Hub 非 root，经 sudo 切换（Env 为 env 程序的绝对路径）；为空：Hub 为 root，用 Credential / Setpriv。
	Sudo    string
	Env     string
	Setpriv string
}

var nodeIdentity atomic.Pointer[NodeIdentity]

// SetNodeIdentity 设定（nil 为清除）终端子进程的节点用户；宿主启动时调用一次。
func SetNodeIdentity(identity *NodeIdentity) { nodeIdentity.Store(identity) }

// CurrentNodeIdentity 返回当前节点用户；nil 表示未启用隔离。
func CurrentNodeIdentity() *NodeIdentity { return nodeIdentity.Load() }

// ChildEnvironment 是终端子进程的基础环境：只保留 PATH、LANG、LC_*、TZ、TERM 与 HOME/USER/SHELL，
// 不传 Hub 的其余环境（连接串、WSCYBER_* 等）。启用隔离时 HOME 为工作目录、USER/SHELL 为节点用户的值。
// 代理/CA/proxychains 等本次调用变量由调用方在其后追加。
func ChildEnvironment(dir string) []string {
	return CurrentNodeIdentity().environment(dir)
}

func (n *NodeIdentity) environment(dir string) []string {
	out := make([]string, 0, 12)
	for _, item := range os.Environ() {
		key, _, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		switch {
		case key == "PATH" || key == "LANG" || key == "TZ" || key == "TERM" || strings.HasPrefix(key, "LC_"):
			out = append(out, item)
		case (key == "HOME" || key == "USER" || key == "SHELL") && n == nil:
			out = append(out, item)
		}
	}
	if n != nil {
		if dir != "" {
			out = append(out, "HOME="+dir)
		}
		out = append(out, "USER="+n.User, "SHELL="+n.Shell)
	}
	return out
}

// PrepareNodeCommand 在启动前给 cmd 换成节点用户身份；未启用隔离时不做任何事。cmd.Env 为 nil 时按白名单补齐。
func PrepareNodeCommand(cmd *exec.Cmd) { CurrentNodeIdentity().Prepare(cmd) }

// Prepare 同 PrepareNodeCommand，但使用给定身份（宿主自检用）；n 为 nil 时不做任何事。
func (n *NodeIdentity) Prepare(cmd *exec.Cmd) {
	if n == nil {
		return
	}
	if cmd.Env == nil {
		cmd.Env = n.environment(cmd.Dir)
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	if n.Sudo == "" {
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: n.UID, Gid: n.GID, Groups: append([]uint32(nil), n.Groups...)}
		return
	}
	args := []string{}
	if len(cmd.Args) > 1 {
		args = cmd.Args[1:]
	}
	cmd.Args = n.sudoArgv(cmd.Path, args, cmd.Env)
	cmd.Path = n.Sudo
	cmd.Env = []string{}
	// 新会话、无控制终端：sudo 不另起伪终端（use_pty），节点进程与 sudo 同一进程组，可整组结束。
	cmd.SysProcAttr.Setpgid = false
	cmd.SysProcAttr.Setsid = true
}

func (n *NodeIdentity) sudoArgv(program string, args, env []string) []string {
	argv := make([]string, 0, len(env)+len(args)+10)
	argv = append(argv, n.Sudo, "-n", "-u", n.User, "--", n.Env, "-i", "--")
	for _, item := range env {
		if key, _, ok := strings.Cut(item, "="); ok && key != "" {
			argv = append(argv, item)
		}
	}
	argv = append(argv, program)
	return append(argv, args...)
}

// NodeTTYCommand 返回 PTY 实际启动的程序、参数与完整环境（调用方以 EnvReplace 传入）：环境为白名单加 env 覆盖；
// 启用隔离时 Hub 为 root 用 setpriv、非 root 用 sudo 换身份。
func NodeTTYCommand(binary string, args []string, dir string, env []string) (string, []string, []string) {
	n := CurrentNodeIdentity()
	full := mergeCommandEnvironment(n.environment(dir), env)
	if n == nil {
		return binary, args, full
	}
	if n.Sudo != "" {
		argv := n.sudoArgv(binary, args, full)
		return n.Sudo, argv[1:], []string{}
	}
	return n.Setpriv, append(n.setprivArgs(binary), args...), full
}

func (n *NodeIdentity) setprivArgs(binary string) []string {
	groups := "--clear-groups"
	if len(n.Groups) > 0 {
		ids := make([]string, len(n.Groups))
		for i, id := range n.Groups {
			ids[i] = strconv.FormatUint(uint64(id), 10)
		}
		groups = "--groups=" + strings.Join(ids, ",")
	}
	return []string{"--reuid=" + strconv.FormatUint(uint64(n.UID), 10), "--regid=" + strconv.FormatUint(uint64(n.GID), 10), groups, "--", binary}
}

// TTYArgv 返回给定身份下 PTY 启动的完整 argv（宿主自检用，不经 PTY 直接运行）。
func (n *NodeIdentity) TTYArgv(binary string, args []string) []string {
	if n.Sudo != "" {
		return n.sudoArgv(binary, args, n.environment(""))
	}
	return append([]string{n.Setpriv}, append(n.setprivArgs(binary), args...)...)
}

// KillNodeProcessGroup 以 SIGKILL 结束以 pid 为首的进程组；sudo 形态下 Hub 无权向 sudo/节点进程发信号，
// 另以节点用户身份执行 kill（结束组内节点用户进程，sudo 随之退出）。
func KillNodeProcessGroup(pid int) {
	if pid <= 0 {
		return
	}
	if n := CurrentNodeIdentity(); n != nil && n.Sudo != "" {
		// 先结束节点进程再结束 sudo：若先杀掉 sudo（SIGKILL 不转发），节点进程会脱离而继续运行。
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		cmd := exec.CommandContext(ctx, n.Sudo, "-n", "-u", n.User, "--", "kill", "-KILL", "--", "-"+strconv.Itoa(pid))
		cmd.Env = []string{}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		_ = cmd.Run()
		cancel()
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

// ShellOpenHandler 是终端解释器的重定向打开函数：未启用隔离时即上游默认；启用时由节点用户身份的
// /bin/sh 打开文件并经管道转接（Hub 进程自己不打开），`cat < 平台密钥` 等与 `cat 平台密钥` 一样被拒绝。
func ShellOpenHandler() interp.OpenHandlerFunc {
	fallback := interp.DefaultOpenHandler()
	return func(ctx context.Context, path string, flag int, perm os.FileMode) (io.ReadWriteCloser, error) {
		n := CurrentNodeIdentity()
		if n == nil || path == "/dev/null" {
			return fallback(ctx, path, flag, perm)
		}
		dir := interp.HandlerCtx(ctx).Dir
		if path != "" && !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		return n.open(dir, path, flag)
	}
}

// nodeFile 是经节点用户进程转接的已打开文件；Close 等待该进程退出（写入已落盘）。
type nodeFile struct {
	io.Reader
	io.Writer
	closer io.Closer
	cmd    *exec.Cmd
}

func (f *nodeFile) Read(p []byte) (int, error) {
	if f.Reader == nil {
		return 0, errors.New("文件以只写方式打开")
	}
	return f.Reader.Read(p)
}

func (f *nodeFile) Write(p []byte) (int, error) {
	if f.Writer == nil {
		return 0, errors.New("文件以只读方式打开")
	}
	return f.Writer.Write(p)
}

func (f *nodeFile) Close() error {
	err := f.closer.Close()
	if waitErr := f.cmd.Wait(); waitErr != nil && f.Writer != nil {
		err = errors.Join(err, waitErr)
	}
	return err
}

func (n *NodeIdentity) open(dir, path string, flag int) (io.ReadWriteCloser, error) {
	var script string
	switch flag & (os.O_RDONLY | os.O_WRONLY | os.O_RDWR) {
	case os.O_RDONLY:
		script = `exec 3<"$1" || exit 1; printf o; exec cat <&3`
	case os.O_WRONLY:
		redirect := ">"
		if flag&os.O_APPEND != 0 {
			redirect = ">>"
		}
		prefix := ""
		if flag&os.O_EXCL != 0 {
			prefix = "set -C; "
		}
		script = prefix + `exec 3` + redirect + `"$1" || exit 1; printf o; exec cat >&3`
	default:
		return nil, &os.PathError{Op: "open", Path: path, Err: errors.New("节点隔离已启用：不支持读写（<>）重定向")}
	}
	cmd := exec.Command("/bin/sh", "-c", script, "sh", path)
	cmd.Dir = dir
	cmd.Env = append(n.environment(dir), "LC_ALL=C") // 报错文本固定为英文，便于映射 errno
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stdin io.WriteCloser
	if flag&os.O_WRONLY != 0 {
		if stdin, err = cmd.StdinPipe(); err != nil {
			return nil, err
		}
	}
	n.Prepare(cmd)
	if err := cmd.Start(); err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	marker := make([]byte, 1)
	if _, err := io.ReadFull(stdout, marker); err != nil || marker[0] != 'o' {
		if stdin != nil {
			_ = stdin.Close()
		}
		_, _ = io.Copy(io.Discard, stdout)
		_ = cmd.Wait()
		return nil, &os.PathError{Op: "open", Path: path, Err: openFailure(stderr.String())}
	}
	if stdin != nil {
		return &nodeFile{Writer: stdin, closer: stdin, cmd: cmd}, nil
	}
	return &nodeFile{Reader: stdout, closer: stdout, cmd: cmd}, nil
}

// openFailure 把节点 shell 的打开失败映射为常见 errno（报错与直接打开时一致）；其它原因保留 shell 的一行说明。
func openFailure(message string) error {
	switch {
	case strings.Contains(message, "ermission denied"):
		return syscall.EACCES
	case strings.Contains(message, "o such file") || strings.Contains(message, "nonexistent"):
		return syscall.ENOENT
	case strings.Contains(message, "s a directory"):
		return syscall.EISDIR
	case strings.Contains(message, "file exists"):
		return syscall.EEXIST
	}
	if line := strings.TrimSpace(message); line != "" {
		if first, _, _ := strings.Cut(line, "\n"); first != "" {
			return errors.New(first)
		}
	}
	return fmt.Errorf("节点用户无法打开")
}
