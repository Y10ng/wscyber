package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	coretool "github.com/chainreactors/cyber/core/tool"
)

// 节点工具进程隔离（P8，native/TENANCY.md §10、native/DEPLOY.md）：配置节点用户后，Agent 的终端外部命令、
// PTY（tmux 会话/窗格）、浏览器以该 OS 用户运行，读不到 state-dir 里的平台密钥与连接串文件。
// 未配置＝关闭，行为与原来一致；配置了但切换不可用时只告警、状态 unavailable，平台照常工作。

const (
	envNodeUser     = "WSCYBER_NODE_USER"
	envNodeWorkRoot = "WSCYBER_NODE_WORK_ROOT"
	// defaultNodeWorkRootName 是未指定 --node-work-root 时在 state-dir 父目录下使用的节点工作根。
	defaultNodeWorkRootName = "wscyber-node-work"
)

// addNodeIsolationFlags 登记 --node-user / --node-work-root（旧旗标形式与 serve 共用）。
func addNodeIsolationFlags(flags *flag.FlagSet, nodeUser, workRoot *string) {
	flags.StringVar(nodeUser, "node-user", "", "节点工具进程隔离：终端/浏览器子进程以该 OS 用户运行；默认 $"+envNodeUser+"，空＝关闭")
	flags.StringVar(workRoot, "node-work-root", "", "节点工作根（节点用户可写，2770）；默认 $"+envNodeWorkRoot+" 或 <state-dir 父目录>/"+defaultNodeWorkRootName)
}

// nodeIsolationStatus 进入 ready 事件（node_isolation），不含任何密钥。
type nodeIsolationStatus struct {
	Enabled   bool   `json:"enabled"`
	Available bool   `json:"available"`
	User      string `json:"user,omitempty"`
	Mechanism string `json:"mechanism,omitempty"` // credential（Hub 为 root）| sudo
	WorkRoot  string `json:"work_root,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// nodeIsolation 是启动时解析出的隔离配置；identity 非 nil 才表示已生效。
type nodeIsolation struct {
	status   nodeIsolationStatus
	identity *coretool.NodeIdentity
}

// setupNodeIsolation 解析节点用户、准备节点工作根并以同一机制自检（id -u、工作根可写）。
// 用户为空（旗标与环境变量都未给）＝关闭；任何一步失败＝启用但不可用（不返回错误，不阻止 Hub 启动）。
func setupNodeIsolation(nodeUser, workRoot, stateDir string) nodeIsolation {
	if nodeUser == "" {
		nodeUser = strings.TrimSpace(os.Getenv(envNodeUser))
	}
	if workRoot == "" {
		workRoot = strings.TrimSpace(os.Getenv(envNodeWorkRoot))
	}
	if nodeUser == "" {
		return nodeIsolation{}
	}
	result := nodeIsolation{status: nodeIsolationStatus{Enabled: true, User: nodeUser}}
	fail := func(format string, args ...any) nodeIsolation {
		result.status.Reason = fmt.Sprintf(format, args...)
		result.identity = nil
		return result
	}
	identity, err := lookupNodeIdentity(nodeUser)
	if err != nil {
		return fail("%v", err)
	}
	if identity.UID == 0 {
		return fail("节点用户不能是 root")
	}
	if int(identity.UID) == os.Geteuid() {
		return fail("节点用户与 Hub 运行用户相同，起不到隔离作用")
	}
	if os.Geteuid() == 0 {
		result.status.Mechanism = "credential"
		if identity.Setpriv, err = exec.LookPath("setpriv"); err != nil {
			return fail("未找到 setpriv（util-linux），终端伪终端无法切换用户")
		}
	} else {
		result.status.Mechanism = "sudo"
		if identity.Sudo, err = exec.LookPath("sudo"); err != nil {
			return fail("Hub 非 root 运行且未找到 sudo")
		}
		if identity.Env, err = exec.LookPath("env"); err != nil {
			return fail("未找到 env 程序")
		}
	}
	if workRoot == "" {
		workRoot = filepath.Join(filepath.Dir(stateDir), defaultNodeWorkRootName)
	}
	if workRoot, err = filepath.Abs(workRoot); err != nil {
		return fail("节点工作根路径无效：%v", err)
	}
	result.status.WorkRoot = workRoot
	if err := prepareNodeWorkRoot(workRoot, identity.GID); err != nil {
		return fail("%v", err)
	}
	if err := selfTestNodeIdentity(identity, workRoot); err != nil {
		return fail("%v", err)
	}
	result.status.Available = true
	result.identity = identity
	return result
}

// lookupNodeIdentity 读系统用户：uid/gid/补充组与登录 shell（nologin/false 时用 /bin/sh，终端里 $SHELL 仍可用）。
func lookupNodeIdentity(name string) (*coretool.NodeIdentity, error) {
	account, err := user.Lookup(name)
	if err != nil {
		return nil, fmt.Errorf("找不到节点用户 %q", name)
	}
	uid, err := strconv.ParseUint(account.Uid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("节点用户 uid 无效")
	}
	gid, err := strconv.ParseUint(account.Gid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("节点用户 gid 无效")
	}
	identity := &coretool.NodeIdentity{User: account.Username, UID: uint32(uid), GID: uint32(gid), Shell: loginShell(account.Username)}
	groups, err := account.GroupIds()
	if err != nil {
		return nil, fmt.Errorf("读取节点用户所属组失败")
	}
	for _, group := range groups {
		if id, err := strconv.ParseUint(group, 10, 32); err == nil {
			identity.Groups = append(identity.Groups, uint32(id))
		}
	}
	return identity, nil
}

func loginShell(name string) string {
	shell := ""
	if file, err := os.Open("/etc/passwd"); err == nil {
		scanner := bufio.NewScanner(file)
		for scanner.Scan() {
			fields := strings.Split(scanner.Text(), ":")
			if len(fields) >= 7 && fields[0] == name {
				shell = fields[6]
				break
			}
		}
		_ = file.Close()
	}
	if shell == "" || strings.HasSuffix(shell, "/nologin") || strings.HasSuffix(shell, "/false") {
		return "/bin/sh"
	}
	return shell
}

// prepareNodeWorkRoot：节点工作根存在即用；不存在则创建为 Hub 用户:节点用户组 2770（创建失败＝不可用）。
func prepareNodeWorkRoot(root string, gid uint32) error {
	info, err := os.Stat(root)
	if err == nil {
		if !info.IsDir() {
			return fmt.Errorf("节点工作根 %s 不是目录", root)
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("检查节点工作根失败：%v", err)
	}
	if err := os.Mkdir(root, 0o700); err != nil {
		return fmt.Errorf("创建节点工作根 %s 失败：%v", root, err)
	}
	if err := errors.Join(os.Chown(root, -1, int(gid)), os.Chmod(root, 0o770|os.ModeSetgid)); err != nil {
		_ = os.Remove(root)
		return fmt.Errorf("设置节点工作根属组/权限失败（Hub 用户须属于节点用户组）：%v", err)
	}
	return nil
}

// selfTestNodeIdentity 用与终端相同的两种启动方式（exec.Cmd；PTY 用的 setpriv/sudo argv）各跑一次 id -u，
// 并确认节点用户能进入、写入节点工作根。
func selfTestNodeIdentity(identity *coretool.NodeIdentity, root string) error {
	want := strconv.FormatUint(uint64(identity.UID), 10)
	run := func(cmd *exec.Cmd) (string, error) {
		cmd.Dir = root
		output, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(output)), err
	}
	cmd := exec.Command("/bin/sh", "-c", `id -u && test -w "$1" && test -x "$1"`, "sh", root)
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	identity.Prepare(cmd)
	out, err := run(cmd)
	if err != nil || out != want {
		if err == nil && out != want {
			return fmt.Errorf("自检：子进程 uid 为 %q，期望 %s", firstLine(out), want)
		}
		return fmt.Errorf("自检失败（以节点用户运行 id -u 或访问节点工作根 %s）：%s", root, firstLine(out))
	}
	argv := identity.TTYArgv("id", []string{"-u"})
	tty := exec.Command(argv[0], argv[1:]...)
	tty.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin"}
	if identity.Sudo != "" {
		tty.Env = []string{}
		tty.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}
	if out, err := run(tty); err != nil || out != want {
		return fmt.Errorf("自检失败（伪终端启动方式 %s）：%s", filepath.Base(argv[0]), firstLine(out))
	}
	return nil
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	if len(line) > 200 {
		line = line[:200]
	}
	return line
}

// activate 使隔离生效（进程级）：登记节点身份，umask 改为 0007（节点工作根内 Hub 与节点用户互相可读写，
// 其它用户无权限）。返回的函数恢复原状（Hub 停止时调用；测试在同一进程里多次启动 Hub）。
func (n nodeIsolation) activate() func() {
	if n.identity == nil {
		return func() {}
	}
	coretool.SetNodeIdentity(n.identity)
	previous := syscall.Umask(0o007)
	return func() {
		coretool.SetNodeIdentity(nil)
		syscall.Umask(previous)
	}
}

// nodeWorkspace 创建一个节点工作区：隔离生效时在节点工作根下（2770，组继承节点用户组），否则沿用原来的
// os.MkdirTemp(stateDir, pattern)。
func nodeWorkspace(stateDir, workRoot, pattern string) (string, error) {
	if workRoot == "" {
		return os.MkdirTemp(stateDir, pattern)
	}
	directory, err := os.MkdirTemp(workRoot, pattern)
	if err != nil {
		return "", err
	}
	if err := os.Chmod(directory, 0o770|os.ModeSetgid); err != nil {
		_ = os.RemoveAll(directory)
		return "", err
	}
	return directory, nil
}
