package webapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/chainreactors/cyber/core/egress"
	"github.com/chainreactors/cyber/core/extension"
	corehooks "github.com/chainreactors/cyber/core/hooks"
	"github.com/chainreactors/cyber/core/operation"
	coretool "github.com/chainreactors/cyber/core/tool"
	terminaltool "github.com/chainreactors/cyber/tools/terminal"
)

// P8 节点工具进程隔离：root 运行时以现成的非特权用户 nobody 验证终端/PTY/重定向/浏览器换身份、
// 平台密钥与连接串文件不可读、环境白名单；非 root 跳过。两种切换方式都测：credential（Hub 为 root 的正式方式）
// 与 sudo（Hub 非 root 的正式方式；root 调 sudo 无需 sudoers，kill 权限与非 root 不同，见 result.md）。

const nodeTestSecret = "synthetic-p8-secret-value"

// nodeTestIdentity 设定节点身份（nobody）并返回节点工作根（Hub:nogroup 2770，同正式部署形态）。
func nodeTestIdentity(t *testing.T, sudo bool) (*coretool.NodeIdentity, string) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("需要 root 运行（以 nobody 验证 OS 用户切换）")
	}
	account, err := user.Lookup("nobody")
	if err != nil {
		t.Skip("无 nobody 用户")
	}
	uid, _ := strconv.ParseUint(account.Uid, 10, 32)
	gid, _ := strconv.ParseUint(account.Gid, 10, 32)
	identity := &coretool.NodeIdentity{User: "nobody", UID: uint32(uid), GID: uint32(gid), Groups: []uint32{uint32(gid)}, Shell: "/bin/sh"}
	if sudo {
		if identity.Sudo, err = exec.LookPath("sudo"); err != nil {
			t.Skip("无 sudo")
		}
		identity.Env, _ = exec.LookPath("env")
	} else if identity.Setpriv, err = exec.LookPath("setpriv"); err != nil {
		t.Skip("无 setpriv")
	}
	root, err := os.MkdirTemp("", "wscyber-p8-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(root, -1, int(gid)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o770|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	coretool.SetNodeIdentity(identity)
	previous := syscall.Umask(0o007)
	t.Cleanup(func() {
		coretool.SetNodeIdentity(nil)
		syscall.Umask(previous)
		_ = os.RemoveAll(root)
	})
	return identity, root
}

// nodeTestState 是 0700 的合成 state-dir：webapi-secrets.key 与连接串文件均 0600（中性测试数据）。
func nodeTestState(t *testing.T) (string, string, string) {
	t.Helper()
	state := t.TempDir()
	secret := filepath.Join(state, secretKeyFileName)
	dbURL := filepath.Join(state, "database-url")
	for path, content := range map[string]string{secret: nodeTestSecret, dbURL: "postgres://synthetic:" + nodeTestSecret + "@db.example.test/x"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return state, secret, dbURL
}

func nodeTestWorkDir(t *testing.T, root string) string {
	t.Helper()
	dir, err := os.MkdirTemp(root, "model-node-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o770|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	return dir
}

func nodeTestBash(t *testing.T, workDir string) *terminaltool.BashTool {
	t.Helper()
	bash := terminaltool.NewBashTool(workDir, 20, nil)
	t.Cleanup(bash.Close)
	// 与产品装配相同：命令注册表经扩展激活，tmux 为上游伪命令（不是系统 tmux）。
	registry := coretool.NewCommandRegistry()
	set, err := extension.New(extension.Provided[*corehooks.Registry](corehooks.New()), registry,
		extension.Func{LoadFunc: func(scope *extension.Scope) error { return extension.Add(scope, terminaltool.NewTmuxCommand(bash)) }})
	if err != nil {
		t.Fatal(err)
	}
	if err := set.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = set.Close(context.Background()) })
	bash.SetCommandRegistry(registry)
	return bash
}

func nodeTestRun(t *testing.T, bash *terminaltool.BashTool, command string, timeout int) string {
	t.Helper()
	arguments, _ := json.Marshal(map[string]any{"command": command, "timeout": timeout})
	ctx := operation.ContextWithInvocation(t.Context(), operation.Invocation{SessionID: "sess-p8", TurnID: "turn-p8", CallID: "call-p8"})
	result, err := bash.Execute(ctx, string(arguments))
	if err != nil {
		t.Fatal(err)
	}
	return coretool.ResultText(result)
}

func fileOwner(t *testing.T, path string) uint32 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Sys().(*syscall.Stat_t).Uid
}

// 验收 1：终端 id -u＝节点用户；cat / 重定向读平台密钥与连接串文件失败；env 无 DATABASE_URL/WSCYBER_；
// 写文件属节点用户；前台超时能结束节点进程。
func TestNodeIsolationTerminal(t *testing.T) {
	for _, mode := range []string{"credential", "sudo"} {
		t.Run(mode, func(t *testing.T) {
			identity, root := nodeTestIdentity(t, mode == "sudo")
			t.Setenv("DATABASE_URL", "postgres://synthetic:"+nodeTestSecret+"@db.example.test/x")
			t.Setenv("WSCYBER_SYNTHETIC_TOKEN", nodeTestSecret)
			_, secret, dbURL := nodeTestState(t)
			workDir := nodeTestWorkDir(t, root)
			bash := nodeTestBash(t, workDir)
			uid := strconv.FormatUint(uint64(identity.UID), 10)

			text := nodeTestRun(t, bash, strings.Join([]string{
				"id -u",
				"cat " + secret + `; echo "rc1=$?"`,
				"cat < " + secret + `; echo "rc2=$?"`,
				"cat " + dbURL + `; echo "rc3=$?"`,
				`echo "v=$(< ` + secret + `)"`,
				"env",
				"echo written > made.txt", "cat made.txt", "echo appended >> made.txt", "cat < made.txt",
				`echo "home=$HOME user=$USER"`,
			}, "\n"), 20)
			if strings.Contains(text, nodeTestSecret) {
				t.Fatalf("终端读到了平台密钥：%q", text)
			}
			for _, want := range []string{uid + "\n", "rc1=1", "rc2=1", "rc3=1", "open " + secret + ": permission denied", "written\nappended", "home=" + workDir + " user=nobody", "PATH="} {
				if !strings.Contains(text, want) {
					t.Fatalf("终端输出缺 %q：%q", want, text)
				}
			}
			for _, leaked := range []string{"DATABASE_URL", "WSCYBER_"} {
				if strings.Contains(text, leaked) {
					t.Fatalf("终端环境含 %s：%q", leaked, text)
				}
			}
			if owner := fileOwner(t, filepath.Join(workDir, "made.txt")); owner != identity.UID {
				t.Fatalf("重定向写出的文件属主 %d", owner)
			}
			started := time.Now()
			text = nodeTestRun(t, bash, "sleep 30", 1)
			if time.Since(started) > 15*time.Second {
				t.Fatalf("超时未结束节点进程（%s）：%q", time.Since(started), text)
			}
		})
	}
}

// 验收 2：tmux 会话（解释器分支与 PTY 分支）以节点用户运行；ls/capture/kill 正常。
func TestNodeIsolationTmux(t *testing.T) {
	for _, mode := range []string{"credential", "sudo"} {
		t.Run(mode, func(t *testing.T) {
			identity, root := nodeTestIdentity(t, mode == "sudo")
			t.Setenv("DATABASE_URL", "postgres://synthetic:"+nodeTestSecret+"@db.example.test/x")
			workDir := nodeTestWorkDir(t, root)
			bash := nodeTestBash(t, workDir)
			uid := strconv.FormatUint(uint64(identity.UID), 10)

			nodeTestRun(t, bash, `tmux new-session -d -s p8file 'id -u > tmux-uid.txt'`, 20)
			path := filepath.Join(workDir, "tmux-uid.txt")
			waitFor(t, func() bool {
				data, err := os.ReadFile(path)
				return err == nil && strings.TrimSpace(string(data)) == uid
			}, "tmux 解释器分支写出的 uid")
			if owner := fileOwner(t, path); owner != identity.UID {
				t.Fatalf("tmux 写出的文件属主 %d", owner)
			}
			// 单个字面外部命令走 PTY 分支（setpriv / sudo）。
			nodeTestRun(t, bash, `tmux new-session -d -s p8pty id -u`, 20)
			waitFor(t, func() bool {
				return strings.Contains(nodeTestRun(t, bash, "tmux capture-pane -t p8pty", 20), uid)
			}, "PTY 分支的 id -u 输出")
			nodeTestRun(t, bash, `tmux new-session -d -s p8env env`, 20)
			var envText string
			waitFor(t, func() bool {
				envText = nodeTestRun(t, bash, "tmux capture-pane -t p8env", 20)
				return strings.Contains(envText, "PATH=")
			}, "PTY 分支的 env 输出："+envText)
			if strings.Contains(envText, "DATABASE_URL") || !strings.Contains(envText, "USER=nobody") {
				t.Fatalf("PTY 环境：%q", envText)
			}
			nodeTestRun(t, bash, `tmux new-session -d -s p8sleep sleep 60`, 20)
			if text := nodeTestRun(t, bash, "tmux ls", 20); !strings.Contains(text, "p8sleep") {
				t.Fatalf("tmux ls：%q", text)
			}
			nodeTestRun(t, bash, "tmux kill-session -t p8sleep", 20)
			waitFor(t, func() bool {
				out, _ := exec.Command("pgrep", "-u", uid, "-f", "^sleep 60$").Output()
				return strings.TrimSpace(string(out)) == ""
			}, "kill-session 结束节点用户的 sleep")
		})
	}
}

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("等待超时：%s", what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// 验收 4（关闭时）：未配置节点用户时终端仍以 Hub 用户运行，但环境同样不含 DATABASE_URL/WSCYBER_*（PTY 分支同）。
func TestTerminalEnvironmentWhitelistWithoutIsolation(t *testing.T) {
	coretool.SetNodeIdentity(nil)
	t.Setenv("DATABASE_URL", "postgres://synthetic:"+nodeTestSecret+"@db.example.test/x")
	t.Setenv("WSCYBER_SYNTHETIC_TOKEN", nodeTestSecret)
	t.Setenv("LC_SYNTHETIC", "kept")
	workDir := t.TempDir()
	bash := nodeTestBash(t, workDir)
	text := nodeTestRun(t, bash, `id -u; env; echo "db=$DATABASE_URL"; echo hi > f.txt; cat < f.txt`, 20)
	if strings.Contains(text, nodeTestSecret) || strings.Contains(text, "WSCYBER_") {
		t.Fatalf("关闭隔离时终端环境泄漏：%q", text)
	}
	for _, want := range []string{strconv.Itoa(os.Getuid()) + "\n", "PATH=", "LC_SYNTHETIC=kept", "HOME=" + os.Getenv("HOME"), "db=\n", "hi"} {
		if !strings.Contains(text, want) {
			t.Fatalf("终端输出缺 %q：%q", want, text)
		}
	}
	nodeTestRun(t, bash, `tmux new-session -d -s offenv env`, 20)
	var envText string
	waitFor(t, func() bool {
		envText = nodeTestRun(t, bash, "tmux capture-pane -t offenv", 20)
		return strings.Contains(envText, "PATH=")
	}, "PTY 分支 env")
	if strings.Contains(envText, nodeTestSecret) {
		t.Fatalf("PTY 环境泄漏：%q", envText)
	}
}

// newIsolatedToolsFixture 同 newToolsFixture，但在装配出口扩展前 SetNodeWorkRoot（隔离形态）。
func newIsolatedToolsFixture(t *testing.T, root string) *toolsFixture {
	t.Helper()
	database := newTestHub(t)
	capability, err := NewCapability(database.URL, database.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = capability.Close(context.Background()) })
	capability.SetNodeWorkRoot(root)
	var endpoint egress.Endpoint
	set, err := extension.New(
		extension.Provided[*corehooks.Registry](corehooks.New()),
		capability.EgressExtension(),
		extension.Func{LoadFunc: func(scope *extension.Scope) error {
			var useErr error
			endpoint, useErr = extension.Use[egress.Endpoint](scope)
			return useErr
		}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := set.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = set.Close(context.Background()) })
	mux := http.NewServeMux()
	for _, route := range capability.Routes(nil) {
		mux.Handle(route.Pattern, route.Handler)
	}
	bash := terminaltool.NewBashTool(nodeTestWorkDir(t, root), 20, nil).WithEgressProxy(endpoint.ProxyURL()).WithEgressProxyCA(endpoint.CAPath())
	bash.SetEgressResolver(endpoint.Egress)
	t.Cleanup(bash.Close)
	return &toolsFixture{capability: capability, endpoint: endpoint, mux: mux, stateDir: database.StateDir, bash: bash}
}

// 验收 5：隔离开启时出口链路仍走 ProxyHub：proxychains 配置与 CA 副本节点用户可读，原始 TCP 与 curl 都经
// SOCKS5 替身到达目标并记录；配置目录 0750+setgid、文件 0640；CA 副本不含私钥；state-dir 仍 0700。
// sudo 形态验证 sudo 重置环境后 LD_PRELOAD/PROXYCHAINS_CONF_FILE 经 env 显式传入仍生效。
func TestNodeIsolationEgressViaProxychains(t *testing.T) {
	for _, mode := range []string{"credential", "sudo"} {
		t.Run(mode, func(t *testing.T) { testNodeIsolationEgress(t, mode == "sudo") })
	}
}

func testNodeIsolationEgress(t *testing.T, sudo bool) {
	requireToolWrapper(t)
	identity, root := nodeTestIdentity(t, sudo)
	f := newIsolatedToolsFixture(t, root)
	raw := newRawTarget(t)
	web := newStandInTarget(t, "inventory ok")
	rawHost := "raw." + proxyTestDomain
	stand := startStandInProxy(t, "socks5", "", "", map[string]string{proxyTestDomain: net.JoinHostPort("127.0.0.1", web.port()), rawHost: net.JoinHostPort("127.0.0.1", raw.port())})
	f.proxy(t, "px-p8", stand)
	webOrigin := "http://" + net.JoinHostPort(proxyTestDomain, web.port())
	task := f.task(t, "task-p8", []string{webOrigin, "http://" + net.JoinHostPort(rawHost, raw.port())}, "px-p8")
	inv := operation.Invocation{SessionID: task.InitialSessionID, TurnID: "turn-p8", CallID: "bash-p8"}

	command := strings.Join([]string{
		"id -u",
		`test -r "$PROXYCHAINS_CONF_FILE" && echo CONF_READABLE`,
		`test -r "$SSL_CERT_FILE" && echo CA_READABLE`,
		`echo "ca=$SSL_CERT_FILE"`,
		`stat -c 'conf=%a' "$PROXYCHAINS_CONF_FILE"`,
		pythonRaw(rawHost, raw.port(), "PING-P8"),
		fmt.Sprintf(`curl -sS -w '|%%{http_code}\n' %s/curl`, webOrigin),
	}, "; ")
	text := f.run(t, inv, command)
	uid := strconv.FormatUint(uint64(identity.UID), 10)
	for _, want := range []string{uid + "\n", "CONF_READABLE", "CA_READABLE", "ca=" + filepath.Join(root, "egress-ca.pem"), "conf=640", "RAW:PONG PING-P8", "inventory ok|200"} {
		if !strings.Contains(text, want) {
			t.Fatalf("终端输出缺 %q：%q", want, text)
		}
	}
	if raw.conns.Load() != 1 || web.hits.Load() != 1 || stand.requests.Load() != 2 {
		t.Fatalf("目标/替身连接 raw=%d web=%d socks=%d：%q", raw.conns.Load(), web.hits.Load(), stand.requests.Load(), text)
	}
	f.waitRows(t, task.ID, func(rows []egressFlowModel) bool {
		tunnels := tunnelRows(rows)
		return len(rows) == 2 && len(tunnels) == 1 && tunnels[0].CompletedAt.Valid
	})
	if info, err := os.Stat(filepath.Join(root, egressToolDirName)); err != nil || info.Mode().Perm() != 0o750 || info.Mode()&os.ModeSetgid == 0 {
		t.Fatalf("隔离形态配置目录权限 %v %v", info, err)
	}
	ca, err := os.ReadFile(filepath.Join(root, "egress-ca.pem"))
	if err != nil || !strings.Contains(string(ca), "CERTIFICATE") || strings.Contains(string(ca), "PRIVATE KEY") {
		t.Fatalf("CA 副本内容不对：%v", err)
	}
	// 节点用户读不到 state-dir 里的出口 CA 私钥目录。
	if text := f.run(t, inv, "ls "+filepath.Join(f.stateDir, egressCADirName)+`; echo "rc=$?"`); !strings.Contains(text, "rc=2") {
		t.Fatalf("节点用户能列出 state-dir：%q", text)
	}
}

// 验收 3 的进程侧：隔离时 Chromium 以节点用户运行，数据目录在节点工作根下，关闭后删除。
func TestNodeIsolationChromium(t *testing.T) {
	if _, err := chromiumPath(); err != nil {
		t.Skip("无 Chromium")
	}
	identity, root := nodeTestIdentity(t, false)
	chrome, err := launchChromium(unreachableURL, root)
	if err != nil {
		t.Fatal(err)
	}
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", chrome.cmd.Process.Pid))
	if err != nil {
		chrome.close()
		t.Fatal(err)
	}
	want := fmt.Sprintf("Uid:\t%d\t%d", identity.UID, identity.UID)
	if !strings.Contains(string(status), want) || !strings.HasPrefix(chrome.dataDir, root+string(os.PathSeparator)) || !chrome.alive() {
		chrome.close()
		t.Fatalf("Chromium 身份/数据目录/存活：%q %s %v", firstStatusLines(string(status)), chrome.dataDir, chrome.alive())
	}
	dataDir := chrome.dataDir
	chrome.close()
	if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
		t.Fatalf("关闭后数据目录仍在：%v", err)
	}
}

func firstStatusLines(status string) string {
	for _, line := range strings.Split(status, "\n") {
		if strings.HasPrefix(line, "Uid:") {
			return line
		}
	}
	return ""
}

// katana 在 Hub 进程内运行：隔离时拒绝文件类参数与指向已存在本机路径的参数值。
func TestKatanaLocalFileDenied(t *testing.T) {
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "targets.txt"), []byte("http://a.example.test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"-u", "/etc/hostname"}, {"-list", "targets.txt"}, {"-u", "http://a.example.test", "-H", "/etc/hostname"},
		{"-u", "http://a.example.test", "-o", "out.txt"}, {"-u", "http://a.example.test", "--store-response-dir=r"}, {"-u", "http://a.example.test", "-resume", "x.cfg"},
		{"-u", "http://a.example.test,/etc/hostname"},
	} {
		if katanaLocalFileDenied(args, workDir) == "" {
			t.Errorf("katana 本机文件参数未拒绝：%v", args)
		}
	}
	for _, args := range [][]string{
		{"-u", "http://a.example.test", "-d", "2", "-jc"}, {"-u", "a.example.test:8080/x", "-H", "Cookie: a=b"}, {"-list", "https://a.example.test,https://b.example.test", "-f", "qurl"},
	} {
		if reason := katanaLocalFileDenied(args, workDir); reason != "" {
			t.Errorf("katana 参数被误拒 %v：%s", args, reason)
		}
	}
}
