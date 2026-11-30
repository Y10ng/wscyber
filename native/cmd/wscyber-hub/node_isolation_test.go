package main

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	coretool "github.com/chainreactors/cyber/core/tool"
)

func requireRootNobody(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("需要 root 运行（以 nobody 验证节点隔离）")
	}
	if _, err := user.Lookup("nobody"); err != nil {
		t.Skip("无 nobody 用户")
	}
}

// 公共可达的节点工作根父目录（t.TempDir 的根是 0700，nobody 进不去）。
func reachableDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "wscyber-p8-hub-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestNodeIsolationSetup(t *testing.T) {
	t.Setenv(envNodeUser, "")
	t.Setenv(envNodeWorkRoot, "")
	if got := setupNodeIsolation("", "", t.TempDir()); got.status.Enabled || got.identity != nil {
		t.Fatalf("未配置应关闭：%+v", got.status)
	}
	if got := setupNodeIsolation("wscyber-no-such-user-p8", "", t.TempDir()); !got.status.Enabled || got.status.Available || got.identity != nil || got.status.Reason == "" {
		t.Fatalf("不存在的用户应为启用但不可用：%+v", got.status)
	}
	requireRootNobody(t)
	if got := setupNodeIsolation("root", "", t.TempDir()); got.status.Available || !strings.Contains(got.status.Reason, "root") {
		t.Fatalf("root 作节点用户应不可用：%+v", got.status)
	}
	// 默认工作根 = state-dir 父目录/wscyber-node-work；父目录 0700（nobody 进不去）→ 自检失败、不可用。
	state := filepath.Join(t.TempDir(), "state")
	if got := setupNodeIsolation("nobody", "", state); got.status.Available || got.status.WorkRoot != filepath.Join(filepath.Dir(state), defaultNodeWorkRootName) || !strings.Contains(got.status.Reason, "自检") {
		t.Fatalf("不可达工作根应不可用：%+v", got.status)
	}
	// 环境变量 + 可达工作根：可用，工作根 2770、组为 nobody 的主组。
	root := filepath.Join(reachableDir(t), "node-work")
	t.Setenv(envNodeUser, "nobody")
	t.Setenv(envNodeWorkRoot, root)
	got := setupNodeIsolation("", "", state)
	if !got.status.Enabled || !got.status.Available || got.status.Mechanism != "credential" || got.status.WorkRoot != root || got.identity == nil {
		t.Fatalf("应可用：%+v", got.status)
	}
	info, err := os.Stat(root)
	account, _ := user.Lookup("nobody")
	if err != nil || info.Mode().Perm() != 0o770 || info.Mode()&os.ModeSetgid == 0 || filepathGID(info) != account.Gid {
		t.Fatalf("工作根权限 %v %v", info, err)
	}
	restore := got.activate()
	if coretool.CurrentNodeIdentity() == nil {
		t.Fatal("activate 未登记节点身份")
	}
	workspace, err := nodeWorkspace(state, root, "model-node-x-")
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(workspace); err != nil || info.Mode().Perm() != 0o770 || info.Mode()&os.ModeSetgid == 0 || filepathGID(info) != account.Gid {
		t.Fatalf("节点工作区权限 %v %v", info, err)
	}
	restore()
	if coretool.CurrentNodeIdentity() != nil {
		t.Fatal("恢复后仍有节点身份")
	}
	old := syscall.Umask(0o022)
	syscall.Umask(old)
	if old != 0o022 && old != 0o002 {
		t.Fatalf("恢复后 umask=%o", old)
	}
}

func filepathGID(info os.FileInfo) string {
	return strconv.FormatUint(uint64(info.Sys().(*syscall.Stat_t).Gid), 10)
}

// ready 事件如实给出 node_isolation：已启用（可用）/ 启用但不可用（Hub 照常服务）。
func TestNodeIsolationReadyEvent(t *testing.T) {
	requireRootNobody(t)
	t.Setenv(envNodeUser, "")
	t.Setenv(envNodeWorkRoot, "")
	root := filepath.Join(reachableDir(t), "node-work")
	opts, key := testOptions(t)
	hub := startRun(t, "--local-hub", "--listen", "127.0.0.1:0", "--access-key-file", opts.keyFile, "--state-dir", opts.stateDir,
		"--database-url-file", writeDatabaseURLFile(t, opts.database), "--node-user", "nobody", "--node-work-root", root)
	ready := hub.next(t)
	isolation, _ := ready["node_isolation"].(map[string]any)
	if isolation["enabled"] != true || isolation["available"] != true || isolation["user"] != "nobody" || isolation["work_root"] != root || isolation["mechanism"] != "credential" {
		t.Fatalf("node_isolation：%v", ready["node_isolation"])
	}
	if status, _ := httpGet(t, "http://"+ready["address"].(string)+"/api/wscyber/version", key); status != 200 {
		t.Fatalf("版本 API %d", status)
	}
	hub.stop(t)
	if coretool.CurrentNodeIdentity() != nil {
		t.Fatal("Hub 停止后节点身份未清除")
	}

	opts, key = testOptions(t)
	hub = startRun(t, "--local-hub", "--listen", "127.0.0.1:0", "--access-key-file", opts.keyFile, "--state-dir", opts.stateDir,
		"--database-url-file", writeDatabaseURLFile(t, opts.database), "--node-user", "wscyber-no-such-user-p8")
	ready = hub.next(t)
	isolation, _ = ready["node_isolation"].(map[string]any)
	if isolation["enabled"] != true || isolation["available"] != false || isolation["reason"] == "" {
		t.Fatalf("node_isolation：%v", ready["node_isolation"])
	}
	if status, _ := httpGet(t, "http://"+ready["address"].(string)+"/api/wscyber/version", key); status != 200 {
		t.Fatalf("隔离不可用时 Hub 应照常服务：%d", status)
	}
	hub.stop(t)
}
