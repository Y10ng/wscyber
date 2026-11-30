package webapi

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/chainreactors/cyber/core/egress"
	"github.com/chainreactors/cyber/core/operation"
	coretool "github.com/chainreactors/cyber/core/tool"
	terminaltool "github.com/chainreactors/cyber/tools/terminal"
)

// PX1b：终端工具全部经 ProxyHub（proxychains 注入）。真实上游 BashTool + 本扩展 Egress；
// 目标是本机替身，虚构域名 inventory.lab.example 只有经 SOCKS5 替身才能到达。

// rawTarget 是一个非 HTTP 的 TCP 目标：读一行，回 "PONG <行>\n"；统计连接数。
type rawTarget struct {
	listener net.Listener
	conns    atomic.Int32
}

func newRawTarget(t *testing.T) *rawTarget {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	target := &rawTarget{listener: listener}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			target.conns.Add(1)
			go func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				line, _ := bufio.NewReader(conn).ReadString('\n')
				_, _ = fmt.Fprintf(conn, "PONG %s\n", strings.TrimSpace(line))
			}()
		}
	}()
	t.Cleanup(func() { _ = listener.Close() })
	return target
}

func (r *rawTarget) port() string {
	_, port, _ := net.SplitHostPort(r.listener.Addr().String())
	return port
}

func requireToolWrapper(t *testing.T) {
	t.Helper()
	if proxychainsLibrary() == "" {
		t.Skip("本机未安装 proxychains4（libproxychains）：跳过依赖 LD_PRELOAD 的终端用例")
	}
	for _, name := range []string{"bash", "python3", "curl"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skip("无 " + name)
		}
	}
}

// pythonRaw 是不读代理变量的原始 socket 客户端：连 host:port，发一行非 HTTP 字节，打印回包。
func pythonRaw(host, port, line string) string {
	script := fmt.Sprintf(`import socket,sys
try:
    s=socket.create_connection((%q,%s),timeout=10)
    s.sendall(b%q)
    print("RAW:"+s.recv(200).decode().strip())
except Exception as e:
    print("RAWERR:"+type(e).__name__)`, host, port, line+"\n")
	return "python3 -I -c " + shellQuote(script)
}

type toolsFixture struct {
	capability *Capability
	endpoint   egress.Endpoint
	mux        *http.ServeMux
	stateDir   string
	bash       *terminaltool.BashTool
}

func newToolsFixture(t *testing.T) *toolsFixture {
	t.Helper()
	capability, endpoint, mux, database := newProxyEgressEndpoint(t)
	bash := terminaltool.NewBashTool(t.TempDir(), 20, nil).WithEgressProxy(endpoint.ProxyURL()).WithEgressProxyCA(endpoint.CAPath())
	bash.SetEgressResolver(endpoint.Egress)
	t.Cleanup(bash.Close)
	return &toolsFixture{capability: capability, endpoint: endpoint, mux: mux, stateDir: database.StateDir, bash: bash}
}

func (f *toolsFixture) run(t *testing.T, inv operation.Invocation, command string) string {
	t.Helper()
	arguments, _ := json.Marshal(map[string]string{"command": command})
	result, err := f.bash.Execute(operation.ContextWithInvocation(t.Context(), inv), string(arguments))
	if err != nil {
		t.Fatal(err)
	}
	return coretool.ResultText(result)
}

func (f *toolsFixture) task(t *testing.T, id string, origins []string, proxyID string) *Task {
	t.Helper()
	outcome, err := f.capability.store.Save(t.Context(), id, "合成", "终端工具出口", origins)
	if err != nil {
		t.Fatal(err)
	}
	if proxyID != "" {
		if err := f.capability.store.write(t.Context(), nil, func(ctx context.Context, tx bun.Tx) error {
			return putTaskEgressTx(ctx, tx, outcome.Task.ID, settingOf(egressModeProxy, proxyID))
		}); err != nil {
			t.Fatal(err)
		}
	}
	return outcome.Task
}

func (f *toolsFixture) proxy(t *testing.T, id string, stand *standInProxy) {
	t.Helper()
	if _, err := f.capability.store.saveProxy(t.Context(), proxyModel{ID: id, Name: "终端跳板-" + id, Type: "socks5", Host: "127.0.0.1", Port: int64(portOf(t, stand.address()))}, true, nil); err != nil {
		t.Fatal(err)
	}
}

// waitRows 等到 cond 满足（隧道记录在连接关闭后异步补字节数）。
func (f *toolsFixture) waitRows(t *testing.T, taskID string, cond func([]egressFlowModel) bool) []egressFlowModel {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		var rows []egressFlowModel
		if err := f.capability.store.sysORM(t).NewSelect().Model(&rows).Where("task_id = ?", taskID).Order("created_at ASC", "id ASC").Scan(t.Context()); err != nil {
			t.Fatal(err)
		}
		if cond(rows) {
			return rows
		}
		if time.Now().After(deadline) {
			t.Fatalf("出口记录未满足条件：%+v", rows)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (f *toolsFixture) mark(t *testing.T, id string) *EgressProxyMark {
	t.Helper()
	marks, err := f.capability.store.recordEgressMarks(t.Context(), recordKindEgressFlow, []string{id})
	if err != nil {
		t.Fatal(err)
	}
	return marks[id]
}

func (f *toolsFixture) toolConfigs(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(egressToolDir(f.stateDir))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func tunnelRows(rows []egressFlowModel) []egressFlowModel {
	var out []egressFlowModel
	for _, row := range rows {
		if row.Method == egressTunnelMethod {
			out = append(out, row)
		}
	}
	return out
}

// ①②⑥：经代理的任务里，原始 socket（非 HTTP）与 bash /dev/tcp（明文 HTTP）都经 ProxyHub → SOCKS5 替身 → 本机目标；
// curl（读代理变量）同进程只产生一条正常记录、没有对 ProxyHub 端口的 CONNECT；令牌释放后配置文件删除。
func TestTerminalToolsViaProxychains(t *testing.T) {
	requireToolWrapper(t)
	f := newToolsFixture(t)
	raw := newRawTarget(t)
	web := newStandInTarget(t, "inventory ok")
	rawHost := "raw." + proxyTestDomain
	stand := startStandInProxy(t, "socks5", "", "", map[string]string{proxyTestDomain: net.JoinHostPort("127.0.0.1", web.port()), rawHost: net.JoinHostPort("127.0.0.1", raw.port())})
	f.proxy(t, "px-tools", stand)
	webOrigin := "http://" + net.JoinHostPort(proxyTestDomain, web.port())
	task := f.task(t, "task-tools", []string{webOrigin, "http://" + net.JoinHostPort(rawHost, raw.port())}, "px-tools")
	inv := operation.Invocation{SessionID: task.InitialSessionID, TurnID: "turn-tools", CallID: "bash-tools"}

	command := strings.Join([]string{
		`test -n "$LD_PRELOAD" && test -f "$PROXYCHAINS_CONF_FILE" && echo WRAPPED`,
		pythonRaw(rawHost, raw.port(), "PING-1"),
		"bash -c " + shellQuote(fmt.Sprintf(`exec 3<>/dev/tcp/%s/%s && printf 'GET /devtcp HTTP/1.0\r\nHost: %s\r\n\r\n' >&3 && cat <&3; echo`, proxyTestDomain, web.port(), proxyTestDomain)),
		fmt.Sprintf(`curl -sS -w '|%%{http_code}\n' %s/curl`, webOrigin),
	}, "; ")
	text := f.run(t, inv, command)
	for _, want := range []string{"WRAPPED", "RAW:PONG PING-1", "inventory ok", "inventory ok|200"} {
		if !strings.Contains(text, want) {
			t.Fatalf("终端输出缺 %q：%q", want, text)
		}
	}
	if raw.conns.Load() != 1 || web.hits.Load() != 2 {
		t.Fatalf("目标连接 raw=%d web=%d：%q", raw.conns.Load(), web.hits.Load(), text)
	}
	rows := f.waitRows(t, task.ID, func(rows []egressFlowModel) bool {
		tunnels := tunnelRows(rows)
		return len(rows) >= 3 && len(tunnels) == 1 && tunnels[0].CompletedAt.Valid
	})
	if len(rows) != 3 {
		t.Fatalf("出口记录应为 原始TCP 1 条 + /dev/tcp 内层 GET 1 条 + curl 1 条：%+v", rows)
	}
	hubPort := ""
	if u := f.endpoint.ProxyURL(); u != "" {
		_, hubPort, _ = net.SplitHostPort(strings.TrimPrefix(u, "http://"))
	}
	var gets int
	for _, row := range rows {
		if row.TaskID != task.ID || row.Tool != egressToolName || row.Decision != egressAllowed || row.CallID != "bash-tools" {
			t.Fatalf("记录归属 %+v", row)
		}
		if strings.Contains(row.URL, "127.0.0.1:"+hubPort) {
			t.Fatalf("出现对 ProxyHub 自身端口的记录（双重 CONNECT）：%+v", row)
		}
		if mark := f.mark(t, row.ID); mark == nil || mark.ID != "px-tools" {
			t.Fatalf("记录缺代理标注 %+v %v", row, mark)
		}
		switch row.Method {
		case egressTunnelMethod:
			if row.URL != "tcp://"+net.JoinHostPort(rawHost, raw.port()) || row.Host != rawHost || !row.Sent.Valid || !row.Sent.Bool {
				t.Fatalf("原始 TCP 记录 %+v", row)
			}
			if row.RequestBytes != int64(len("PING-1\n")) || row.ResponseBytes != int64(len("PONG PING-1\n")) {
				t.Fatalf("原始 TCP 字节数 %d/%d", row.RequestBytes, row.ResponseBytes)
			}
		case http.MethodGet:
			gets++
			if row.HTTPStatus.Int64 != 200 {
				t.Fatalf("GET 记录 %+v", row)
			}
		default:
			t.Fatalf("未预期记录 %+v", row)
		}
	}
	if gets != 2 {
		t.Fatalf("GET 记录数 %d", gets)
	}
	if stand.requests.Load() != 3 {
		t.Fatalf("SOCKS5 替身收到 %d 个 CONNECT，期望 3（原始 TCP、/dev/tcp、curl 各一）", stand.requests.Load())
	}
	// 出口 API 能看到原始 TCP 那条（带标注）。
	recorder := httptest.NewRecorder()
	f.mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/webapi/tasks/"+task.ID+"/egress", nil))
	if recorder.Code != 200 || !strings.Contains(recorder.Body.String(), `"method":"CONNECT"`) || !strings.Contains(recorder.Body.String(), `"url":"tcp://`+net.JoinHostPort(rawHost, raw.port())) {
		t.Fatalf("出口列表 %d %s", recorder.Code, recorder.Body.String())
	}
	// ⑥ 进程结束、令牌释放后配置文件被删除；目录 0700。
	deadline := time.Now().Add(5 * time.Second)
	for len(f.toolConfigs(t)) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("令牌释放后仍有配置文件 %v", f.toolConfigs(t))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if info, err := os.Stat(egressToolDir(f.stateDir)); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("配置目录权限 %v %v", info, err)
	}
}

// ③④⑤：origins 外的 host:port 原始 TCP 被拒绝并记录；无代理任务原始 TCP 经 ProxyHub 直连、无标注；
// 代理宕时原始 TCP 失败、不回落直连，记 sent=false 的 CONNECT。
func TestTerminalRawTCPScopeDirectAndFailClosed(t *testing.T) {
	requireToolWrapper(t)
	f := newToolsFixture(t)
	raw := newRawTarget(t)
	other := newRawTarget(t)

	// ③ origins 只有 http://127.0.0.1:<raw>，连 <other> 端口被拒（在连目标之前）。④ raw 本身直连放行。
	task := f.task(t, "task-raw-direct", []string{"http://" + net.JoinHostPort("127.0.0.1", raw.port())}, "")
	inv := operation.Invocation{SessionID: task.InitialSessionID, TurnID: "turn-raw", CallID: "bash-raw"}
	text := f.run(t, inv, pythonRaw("127.0.0.1", raw.port(), "DIRECT")+"; "+pythonRaw("127.0.0.1", other.port(), "OUTSIDE"))
	if !strings.Contains(text, "RAW:PONG DIRECT") || !strings.Contains(text, "RAWERR:") {
		t.Fatalf("终端输出 %q", text)
	}
	if other.conns.Load() != 0 {
		t.Fatal("origins 外的目标被连接")
	}
	rows := f.waitRows(t, task.ID, func(rows []egressFlowModel) bool {
		return len(rows) == 2 && len(tunnelRows(rows)) == 2 && rows[0].CompletedAt.Valid && rows[1].CompletedAt.Valid
	})
	var allowed, denied *egressFlowModel
	for i := range rows {
		if rows[i].Decision == egressDenied {
			denied = &rows[i]
		} else {
			allowed = &rows[i]
		}
	}
	if denied == nil || denied.URL != net.JoinHostPort("127.0.0.1", other.port()) || !strings.Contains(denied.Error, "不在任务授权 origins 内") || !denied.Sent.Valid || denied.Sent.Bool {
		t.Fatalf("越界原始 TCP 应 denied：%+v", rows)
	}
	if allowed == nil || allowed.URL != "tcp://"+net.JoinHostPort("127.0.0.1", raw.port()) || !allowed.Sent.Bool || f.mark(t, allowed.ID) != nil {
		t.Fatalf("直连原始 TCP 记录应无标注：%+v", allowed)
	}

	// ⑤ 任务走代理但代理宕：原始 TCP 失败，目标没有被直连。
	stand := startStandInProxy(t, "socks5", "", "", nil)
	f.proxy(t, "px-down", stand)
	stand.stop()
	downTask := f.task(t, "task-raw-down", []string{"http://" + net.JoinHostPort("127.0.0.1", raw.port())}, "px-down")
	before := raw.conns.Load()
	text = f.run(t, operation.Invocation{SessionID: downTask.InitialSessionID, TurnID: "turn-down", CallID: "bash-down"}, pythonRaw("127.0.0.1", raw.port(), "DOWN"))
	if !strings.Contains(text, "RAWERR:") || strings.Contains(text, "RAW:PONG") {
		t.Fatalf("代理宕时输出 %q", text)
	}
	if raw.conns.Load() != before {
		t.Fatal("代理宕时回落直连了目标")
	}
	rows = f.waitRows(t, downTask.ID, func(rows []egressFlowModel) bool { return len(rows) == 1 })
	row := rows[0]
	if row.Method != egressTunnelMethod || row.Decision != egressAllowed || !row.Sent.Valid || row.Sent.Bool || !strings.Contains(row.Error, proxyConnectFailed) {
		t.Fatalf("代理宕时隧道记录 %+v", row)
	}
	if mark := f.mark(t, row.ID); mark == nil || mark.ID != "px-down" {
		t.Fatalf("代理阶段失败的记录也标注代理 %v", mark)
	}
}

// 库缺失：只注入原有代理变量，settings/egress 报 tool_wrapper.available=false；启动告警一行（不校验日志文本）。
func TestTerminalToolWrapperMissingLibrary(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("无 bash")
	}
	saved := proxychainsLibrary
	proxychainsLibrary = func() string { return "" }
	t.Cleanup(func() { proxychainsLibrary = saved })
	f := newToolsFixture(t)
	task := f.task(t, "task-nolib", []string{"http://127.0.0.1:9"}, "")
	text := f.run(t, operation.Invocation{SessionID: task.InitialSessionID, TurnID: "turn-nolib", CallID: "bash-nolib"},
		`echo "proxy=${ALL_PROXY:+set} preload=${LD_PRELOAD:-none} conf=${PROXYCHAINS_CONF_FILE:-none}"`)
	if !strings.Contains(text, "proxy=set preload=none conf=none") {
		t.Fatalf("库缺失时环境 %q", text)
	}
	if names := f.toolConfigs(t); len(names) != 0 {
		t.Fatalf("库缺失时不应写配置 %v", names)
	}
	recorder := httptest.NewRecorder()
	f.mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/webapi/settings/egress", nil))
	var view map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &view); err != nil || recorder.Code != 200 {
		t.Fatalf("settings/egress %d %s", recorder.Code, recorder.Body.String())
	}
	wrapper, _ := view["tool_wrapper"].(map[string]any)
	if wrapper == nil || wrapper["available"] != false {
		t.Fatalf("tool_wrapper = %v", view["tool_wrapper"])
	}
	proxychainsLibrary = func() string { return "/usr/lib/x86_64-linux-gnu/libproxychains.so.4" }
	recorder = httptest.NewRecorder()
	f.mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/webapi/settings/egress", nil))
	if !strings.Contains(recorder.Body.String(), `"tool_wrapper":{"available":true}`) {
		t.Fatalf("库存在时 tool_wrapper %s", recorder.Body.String())
	}
}

// 配置内容：只排除 ProxyHub 自身端口；ProxyList 用户名＝令牌（无口令段）；浏览器/katana 令牌不追加变量。
func TestProxychainsConfigAndRegistry(t *testing.T) {
	config, err := proxychainsConfig("http://cyber-route-ABC@127.0.0.1:41234")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"strict_chain\n", "proxy_dns\n", "remote_dns_subnet 224\n", "localnet 127.0.0.1:41234/255.255.255.255\n", "[ProxyList]\nhttp 127.0.0.1 41234 cyber-route-ABC\n"} {
		if !strings.Contains(config, want) {
			t.Fatalf("配置缺 %q：\n%s", want, config)
		}
	}
	if strings.Count(config, "localnet") != 1 {
		t.Fatalf("localnet 只应排除 ProxyHub 端口：\n%s", config)
	}
	for _, bad := range []string{"http://127.0.0.1:41234", "http://tok@hub.example.test:1", "http://tok@127.0.0.1"} {
		if _, err := proxychainsConfig(bad); err == nil {
			t.Fatalf("%s 应被拒绝", bad)
		}
	}
	dir := t.TempDir() + "/tools"
	release := terminalWrapper(dir, "/lib/fake.so", "http://cyber-route-XYZ@127.0.0.1:41234", false)
	if release == nil {
		t.Fatal("应生成包装")
	}
	env := coretool.EgressEnvironment("http://cyber-route-XYZ@127.0.0.1:41234", "")
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "LD_PRELOAD=/lib/fake.so") || !strings.Contains(joined, "PROXYCHAINS_QUIET_MODE=1") || !strings.Contains(joined, "PROXYCHAINS_CONF_FILE="+dir+"/") {
		t.Fatalf("追加变量 %v", env)
	}
	if other := strings.Join(coretool.EgressEnvironment("http://cyber-route-OTHER@127.0.0.1:41234", ""), "\n"); strings.Contains(other, "LD_PRELOAD") {
		t.Fatalf("未登记的令牌不应追加 %v", other)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("配置文件 %v", entries)
	}
	info, _ := entries[0].Info()
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("配置文件权限 %v", info.Mode())
	}
	release()
	if entries, _ := os.ReadDir(dir); len(entries) != 0 || strings.Contains(strings.Join(coretool.EgressEnvironment("http://cyber-route-XYZ@127.0.0.1:41234", ""), "\n"), "LD_PRELOAD") {
		t.Fatalf("释放后应删除配置与登记 %v", entries)
	}
	// katana 换令牌时去掉终端的包装变量。
	stripped := withoutProxyEnv([]string{"LD_PRELOAD=/x.so", "PROXYCHAINS_CONF_FILE=/y", "PROXYCHAINS_QUIET_MODE=1", "HOME=/h"})
	if len(stripped) != 1 || stripped[0] != "HOME=/h" {
		t.Fatalf("withoutProxyEnv = %v", stripped)
	}
}

func TestClassifyTunnelWrite(t *testing.T) {
	for _, tc := range []struct {
		payload []byte
		want    tunnelKind
	}{
		{[]byte{0x16, 0x03, 0x01, 0x02, 0x00}, tunnelInner},
		{[]byte("GET / HTTP/1.1\r\n"), tunnelInner},
		{[]byte("OPTIONS * HTTP/1.1\r\n"), tunnelInner},
		{[]byte("PING\n"), tunnelRaw},
		{[]byte("SSH-2.0-x\r\n"), tunnelRaw},
		{[]byte("PROPFIND / HTTP/1.1\r\n"), tunnelRaw}, // 上游 IsHTTPRequest 不认，同样直通
	} {
		if got := classifyTunnelWrite(tc.payload); got != tc.want {
			t.Errorf("%q = %v, want %v", tc.payload, got, tc.want)
		}
	}
}
