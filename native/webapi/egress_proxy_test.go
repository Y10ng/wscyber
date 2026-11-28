package webapi

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/chainreactors/cyber/core/egress"
	"github.com/chainreactors/cyber/core/extension"
	corehooks "github.com/chainreactors/cyber/core/hooks"
	"github.com/chainreactors/cyber/core/operation"
	coretool "github.com/chainreactors/cyber/core/tool"
)

// 出口代理（PX1）测试：用例内起本机 SOCKS5（可选账号口令）与 HTTP CONNECT（Basic 认证）替身，
// 替身把虚构域名 inventory.lab.example 映射到本机目标端口（模拟“只有代理端能解析”）；本机直连该域名必失败。

const proxyTestDomain = "inventory.lab.example"

// standInProxy 是测试用的上游代理替身。
type standInProxy struct {
	kind     string // socks5 | http
	user     string
	pass     string
	mapping  map[string]string // 小写域名 → host:port
	listener net.Listener

	conns     atomic.Int32 // 收到的代理连接
	requests  atomic.Int32 // 收到的代理请求（SOCKS5 CONNECT 请求 / HTTP CONNECT）
	failAuth  atomic.Int32 // 认证失败的请求
	relayed   atomic.Int32 // 成功建立到目标的隧道
	closeOnce sync.Once
}

func startStandInProxy(t *testing.T, kind, user, pass string, mapping map[string]string) *standInProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxy := &standInProxy{kind: kind, user: user, pass: pass, mapping: mapping, listener: listener}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			proxy.conns.Add(1)
			go func() {
				defer conn.Close()
				if proxy.kind == "socks5" {
					proxy.serveSocks5(conn)
				} else {
					proxy.serveConnect(conn)
				}
			}()
		}
	}()
	t.Cleanup(proxy.stop)
	return proxy
}

func (p *standInProxy) stop() {
	p.closeOnce.Do(func() { _ = p.listener.Close() })
}

func (p *standInProxy) address() string { return p.listener.Addr().String() }

func (p *standInProxy) target(hostport string) (string, bool) {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		host, port = hostport, ""
	}
	target, ok := p.mapping[strings.ToLower(host)]
	if !ok {
		return "", false
	}
	if port == "" {
		return target, true
	}
	targetHost, targetPort, err := net.SplitHostPort(target)
	if err != nil || targetPort == port {
		return target, true
	}
	return net.JoinHostPort(targetHost, port), true
}

// respond 写完拒绝报文后半关闭，确保客户端先读到数据再收到 EOF（真实代理不会立刻 RST 掉待读数据）。
func respond(conn net.Conn, payload []byte) {
	_, _ = conn.Write(payload)
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.CloseWrite()
	}
	time.Sleep(50 * time.Millisecond)
}

func (p *standInProxy) serveSocks5(conn net.Conn) {
	reader := bufio.NewReader(conn)
	header := make([]byte, 2)
	if _, err := io.ReadFull(reader, header); err != nil || header[0] != 5 {
		return
	}
	methods := make([]byte, int(header[1]))
	if _, err := io.ReadFull(reader, methods); err != nil {
		return
	}
	requireAuth := p.user != ""
	if requireAuth {
		offered := false
		for _, method := range methods {
			if method == 0x02 {
				offered = true
			}
		}
		if !offered {
			_, _ = conn.Write([]byte{5, 0xff})
			return
		}
		if _, err := conn.Write([]byte{5, 0x02}); err != nil {
			return
		}
		if !p.socksAuth(conn, reader) {
			return
		}
	} else if _, err := conn.Write([]byte{5, 0x00}); err != nil {
		return
	}
	request := make([]byte, 4)
	if _, err := io.ReadFull(reader, request); err != nil || request[0] != 5 {
		return
	}
	p.requests.Add(1)
	if request[1] != 1 { // CONNECT
		_, _ = conn.Write([]byte{5, 0x07, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	var host string
	switch request[3] {
	case 1:
		raw := make([]byte, 4)
		if _, err := io.ReadFull(reader, raw); err != nil {
			return
		}
		host = net.IP(raw).String()
	case 3:
		length := make([]byte, 1)
		if _, err := io.ReadFull(reader, length); err != nil {
			return
		}
		raw := make([]byte, int(length[0]))
		if _, err := io.ReadFull(reader, raw); err != nil {
			return
		}
		host = string(raw)
	case 4:
		raw := make([]byte, 16)
		if _, err := io.ReadFull(reader, raw); err != nil {
			return
		}
		host = net.IP(raw).String()
	default:
		_, _ = conn.Write([]byte{5, 0x08, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	port := make([]byte, 2)
	if _, err := io.ReadFull(reader, port); err != nil {
		return
	}
	target, ok := p.target(net.JoinHostPort(host, strconv.Itoa(int(port[0])<<8|int(port[1]))))
	if !ok {
		respond(conn, []byte{5, 0x04, 0, 1, 0, 0, 0, 0, 0, 0}) // host unreachable
		return
	}
	upstream, err := net.DialTimeout("tcp", target, 5*time.Second)
	if err != nil {
		respond(conn, []byte{5, 0x05, 0, 1, 0, 0, 0, 0, 0, 0}) // connection refused
		return
	}
	defer upstream.Close()
	if _, err := conn.Write([]byte{5, 0x00, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
		return
	}
	p.relayed.Add(1)
	relay(conn, reader, upstream)
}

// socksAuth 读 RFC1929 用户名口令子协商，失败回 1,1。
func (p *standInProxy) socksAuth(conn net.Conn, reader *bufio.Reader) bool {
	version := make([]byte, 1)
	if _, err := io.ReadFull(reader, version); err != nil || version[0] != 1 {
		return false
	}
	ulen := make([]byte, 1)
	if _, err := io.ReadFull(reader, ulen); err != nil {
		return false
	}
	user := make([]byte, int(ulen[0]))
	if _, err := io.ReadFull(reader, user); err != nil {
		return false
	}
	plen := make([]byte, 1)
	if _, err := io.ReadFull(reader, plen); err != nil {
		return false
	}
	pass := make([]byte, int(plen[0]))
	if _, err := io.ReadFull(reader, pass); err != nil {
		return false
	}
	if string(user) != p.user || string(pass) != p.pass {
		p.failAuth.Add(1)
		respond(conn, []byte{1, 1})
		return false
	}
	_, err := conn.Write([]byte{1, 0})
	return err == nil
}

func (p *standInProxy) serveConnect(conn net.Conn) {
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil || req.Method != http.MethodConnect {
		_, _ = io.WriteString(conn, "HTTP/1.1 405 Method Not Allowed\r\nContent-Length: 0\r\n\r\n")
		return
	}
	p.requests.Add(1)
	if p.user != "" {
		want := "Basic " + base64.StdEncoding.EncodeToString([]byte(p.user+":"+p.pass))
		if req.Header.Get("Proxy-Authorization") != want {
			p.failAuth.Add(1)
			respond(conn, []byte("HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm=\"test\"\r\nContent-Length: 0\r\n\r\n"))
			return
		}
	}
	hostport := req.Host
	if hostport == "" && req.URL != nil {
		hostport = req.URL.Host
	}
	target, ok := p.target(hostport)
	if !ok {
		respond(conn, []byte("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n"))
		return
	}
	upstream, err := net.DialTimeout("tcp", target, 5*time.Second)
	if err != nil {
		respond(conn, []byte("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n"))
		return
	}
	defer upstream.Close()
	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	p.relayed.Add(1)
	relay(conn, reader, upstream)
}

// relay 双向转发；reader 的缓冲数据也转给 upstream。
func relay(client net.Conn, reader *bufio.Reader, upstream net.Conn) {
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upstream, reader)
		if tcp, ok := upstream.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, upstream)
		if tcp, ok := client.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
		done <- struct{}{}
	}()
	<-done
	<-done
}

// standInTarget 是被访问的目标：计数收到的请求。
type standInTarget struct {
	server   *httptest.Server
	hits     atomic.Int32
	addrPort string
}

func newStandInTarget(t *testing.T, body string) *standInTarget {
	t.Helper()
	target := &standInTarget{}
	target.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target.hits.Add(1)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(target.server.Close)
	parsed, err := url.Parse(target.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	target.addrPort = parsed.Host
	return target
}

func (target *standInTarget) port() string {
	_, port, _ := net.SplitHostPort(target.addrPort)
	return port
}

// proxyFixture 是一个经出口代理访问虚构域名的完整环境（任务 + 路由 mux）。
type proxyFixture struct {
	capability *Capability
	tool       *httpTool
	task       *Task
	inv        operation.Invocation
	database   testHub
	mux        *http.ServeMux
	target     *standInTarget
	chain      synthChain
}

func newProxyFixture(t *testing.T) *proxyFixture {
	t.Helper()
	database := newTestHub(t)
	capability, err := NewCapability(database.URL, database.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = capability.Close(context.Background()) })
	target := newStandInTarget(t, "proxied ok")
	outcome, err := capability.store.Save(t.Context(), "task-proxy", "合成目标经跳板代理", "验证经出口代理访问", []string{
		"http://" + net.JoinHostPort(proxyTestDomain, target.port()),
		"https://" + net.JoinHostPort(proxyTestDomain, "443"),
	})
	if err != nil {
		t.Fatal(err)
	}
	f := &proxyFixture{capability: capability, tool: &httpTool{store: capability.store, secrets: capability.secrets}, task: outcome.Task,
		inv: operation.Invocation{SessionID: outcome.Task.InitialSessionID, TurnID: "turn-1", CallID: "call-1"}, database: database, target: target}
	f.mux = http.NewServeMux()
	for _, route := range capability.Routes(nil) {
		f.mux.Handle(route.Pattern, route.Handler)
	}
	return f
}

// proxyFor 直接写一条代理档（等价 API 新建），返回视图 id。
func (f *proxyFixture) proxyFor(t *testing.T, kind, host string, port int, user, pass string) string {
	t.Helper()
	body := map[string]any{"name": "跳板-" + kind + "-" + newSessionID()[:6], "type": kind, "host": host, "port": port, "username": user}
	if pass != "" {
		body["password"] = pass
	}
	status, created := f.request(t, http.MethodPost, "/api/webapi/proxies", body)
	if status != http.StatusCreated {
		t.Fatalf("新建代理 %d %v", status, created)
	}
	return created["id"].(string)
}

func (f *proxyFixture) request(t *testing.T, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = strings.NewReader(string(raw))
	}
	recorder := httptest.NewRecorder()
	f.mux.ServeHTTP(recorder, httptest.NewRequest(method, path, reader))
	var value map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &value); err != nil {
		t.Fatalf("%s %s: %d %s", method, path, recorder.Code, recorder.Body.String())
	}
	return recorder.Code, value
}

func (f *proxyFixture) taskSetting(t *testing.T, mode, proxyID string) (int, map[string]any) {
	t.Helper()
	body := map[string]any{"mode": mode}
	if proxyID != "" {
		body["proxy_id"] = proxyID
	}
	return f.request(t, http.MethodPut, "/api/webapi/tasks/"+f.task.ID+"/egress", body)
}

func (f *proxyFixture) globalDefault(t *testing.T, proxyID any) (int, map[string]any) {
	t.Helper()
	return f.request(t, http.MethodPut, "/api/webapi/settings/egress", map[string]any{"default_proxy_id": proxyID})
}

// execute 调 webapi_http；返回文本结果与解码后的证据字段。
func (f *proxyFixture) execute(t *testing.T, inv operation.Invocation, method, rawURL string) (*aopToolResult, bool) {
	t.Helper()
	arguments := fmt.Sprintf(`{"method":%q,"url":%q}`, method, rawURL)
	result, err := f.tool.Execute(operation.ContextWithInvocation(t.Context(), inv), arguments)
	if err != nil {
		t.Fatal(err)
	}
	text := coretool.ResultText(result)
	var decoded toolEvidenceResult
	if body := stripTLSWarningNote(text); strings.HasPrefix(strings.TrimSpace(body), "{") {
		if err := json.Unmarshal([]byte(body), &decoded); err != nil {
			t.Fatalf("tool result %q: %v", text, err)
		}
	}
	return &aopToolResult{text: text, terminate: result.Terminate, evidence: decoded}, result.IsError
}

type aopToolResult struct {
	text      string
	terminate bool
	evidence  toolEvidenceResult
}

func (f *proxyFixture) evidenceRow(t *testing.T, id string) requestModel {
	t.Helper()
	var model requestModel
	if err := f.capability.store.sysORM(t).NewSelect().Model(&model).Where("id = ?", id).Scan(t.Context()); err != nil {
		t.Fatal(err)
	}
	return model
}

// socks5Mapping / httpMapping：虚构域名映射到本机目标的端口。
func proxyMapping(targetPort string) map[string]string {
	return map[string]string{proxyTestDomain: net.JoinHostPort("127.0.0.1", targetPort)}
}

// ---- 生效值 ----

func TestEgressEffectiveResolutionThreeLevels(t *testing.T) {
	f := newProxyFixture(t)
	store := f.capability.store
	ctx := t.Context()
	// 资产 + 从资产发起任务。
	assetID := "asset-egress"
	if _, err := store.putAsset(ctx, assetModel{ID: assetID, Name: "合成资产", OriginsJSON: `["http://` + net.JoinHostPort(proxyTestDomain, f.target.port()) + `"]`, Scope: ScopeOrigins, Approval: ApprovalHighRisk}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.createAssetTask(ctx, assetID, "task-from-asset", "合成", "目标", []string{"http://" + net.JoinHostPort(proxyTestDomain, f.target.port())}, ScopeOrigins, ApprovalHighRisk, nil, nil); err != nil {
		t.Fatal(err)
	}
	p1 := f.proxyFor(t, "socks5", "127.0.0.1", 1080, "", "")
	p2 := f.proxyFor(t, "http", "127.0.0.1", 8080, "", "")

	effective := func(taskID string) EgressEffective {
		t.Helper()
		_, eff, err := store.taskEgressView(ctx, taskID)
		if err != nil || eff == nil {
			t.Fatalf("生效值 %s: %v", taskID, err)
		}
		return *eff
	}
	// 全局默认是直连：资产/任务都 inherit → direct(global)。
	if eff := effective("task-from-asset"); eff.Mode != egressModeDirect || eff.Source != "global" || eff.Proxy != nil {
		t.Fatalf("初始生效值 %+v", eff)
	}
	// 全局默认 p1：任务 inherit、资产 inherit → p1(global)。
	if status, body := f.globalDefault(t, p1); status != http.StatusOK || body["mode"] != egressModeProxy {
		t.Fatalf("设置全局默认 %d %v", status, body)
	}
	if eff := effective("task-from-asset"); eff.Mode != egressModeProxy || eff.Source != "global" || eff.Proxy == nil || eff.Proxy.ID != p1 {
		t.Fatalf("全局默认生效 %+v", eff)
	}
	// 资产设置 p2：任务 inherit → p2(asset)。
	if err := store.write(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return putAssetEgressTx(ctx, tx, assetID, settingOf(egressModeProxy, p2))
	}); err != nil {
		t.Fatal(err)
	}
	if eff := effective("task-from-asset"); eff.Mode != egressModeProxy || eff.Source != "asset" || eff.Proxy.ID != p2 || eff.Proxy.Name == "" || eff.Proxy.Type != "http" {
		t.Fatalf("资产覆盖生效 %+v", eff)
	}
	// 任务 direct：覆盖资产。
	if status, body := f.taskSetting(t, egressModeDirect, ""); status != http.StatusOK {
		t.Fatalf("任务设置 direct %d %v", status, body)
	}
	if eff := effective(f.task.ID); eff.Mode != egressModeDirect || eff.Source != "task" {
		t.Fatalf("任务 direct 生效 %+v", eff)
	}
	if eff := effective("task-from-asset"); eff.Mode != egressModeProxy || eff.Source != "asset" {
		t.Fatalf("其它任务不受影响 %+v", eff)
	}
	// 任务 proxy p1；写入后立即生效（下次解析即见）。
	if status, body := f.taskSetting(t, egressModeProxy, p1); status != http.StatusOK || body["egress_proxy"].(map[string]any)["mode"] != egressModeProxy {
		t.Fatalf("任务设置 proxy %d %v", status, body)
	}
	decision, err := store.resolveEgress(ctx, f.capability.secrets, f.task.ID)
	if err != nil || decision.Proxy == nil || decision.Proxy.ID != p1 || decision.Source != "task" {
		t.Fatalf("resolveEgress 立即生效 %+v %v", decision, err)
	}
	// 任务 inherit：资产 p2；资产 inherit：全局 p1；全局直连：direct。
	if status, _ := f.taskSetting(t, egressModeInherit, ""); status != http.StatusOK {
		t.Fatal("任务 inherit")
	}
	if eff := effective(f.task.ID); eff.Source != "global" || eff.Proxy.ID != p1 {
		// f.task 不是从资产发起的任务，inherit 直接落到全局。
		t.Fatalf("非资产任务 inherit 到全局 %+v", eff)
	}
	if err := store.write(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return putAssetEgressTx(ctx, tx, assetID, inheritSetting())
	}); err != nil {
		t.Fatal(err)
	}
	if eff := effective("task-from-asset"); eff.Source != "global" || eff.Proxy == nil || eff.Proxy.ID != p1 {
		t.Fatalf("资产 inherit 回落全局 %+v", eff)
	}
	if status, body := f.globalDefault(t, nil); status != http.StatusOK || body["mode"] != egressModeDirect || body["default_proxy_id"] != nil {
		t.Fatalf("全局直连 %d %v", status, body)
	}
	if eff := effective("task-from-asset"); eff.Mode != egressModeDirect || eff.Source != "global" {
		t.Fatalf("全局直连生效 %+v", eff)
	}
	// 引用不存在的代理档：400，且不改已保存值。
	if status, body := f.taskSetting(t, egressModeProxy, "px-missing"); status != http.StatusBadRequest || !strings.Contains(fmt.Sprint(body["error"]), "不存在") {
		t.Fatalf("引用不存在的代理 %d %v", status, body)
	}
}

func TestEgressEffectiveRendersOnTaskAPI(t *testing.T) {
	f := newProxyFixture(t)
	p1 := f.proxyFor(t, "socks5", "127.0.0.1", 1080, "", "")
	if status, _ := f.globalDefault(t, p1); status != http.StatusOK {
		t.Fatal("global default")
	}
	status, task := f.request(t, http.MethodGet, "/api/webapi/tasks/"+f.task.ID, nil)
	if status != http.StatusOK {
		t.Fatalf("GET task %d", status)
	}
	egressSetting, _ := task["egress_proxy"].(map[string]any)
	effective, _ := task["egress_effective"].(map[string]any)
	proxyMark, _ := effective["proxy"].(map[string]any)
	if egressSetting["mode"] != egressModeInherit || egressSetting["proxy_id"] != nil ||
		effective["mode"] != egressModeProxy || effective["source"] != "global" || proxyMark["id"] != p1 || proxyMark["type"] != "socks5" {
		t.Fatalf("任务接口出口字段 %v / %v", egressSetting, effective)
	}
	if _, ok := proxyMark["password"]; ok {
		t.Fatal("生效值里不应出现口令字段")
	}
}

// ---- 代理档 CRUD / 默认 / 审计 ----

func TestProxyCRUDValidationAndAudit(t *testing.T) {
	f := newProxyFixture(t)
	ctx := t.Context()
	const password = "proxy-pw-9f3c"
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"缺 name", map[string]any{"type": "socks5", "host": "127.0.0.1", "port": 1080}},
		{"坏 type", map[string]any{"name": "x", "type": "ftp", "host": "127.0.0.1", "port": 1080}},
		{"坏端口", map[string]any{"name": "x", "type": "http", "host": "127.0.0.1", "port": 70000}},
		{"host 带 scheme", map[string]any{"name": "x", "type": "http", "host": "http://127.0.0.1", "port": 8080}},
		{"host 带端口", map[string]any{"name": "x", "type": "http", "host": "127.0.0.1:8080", "port": 8080}},
		{"socks4 带账号", map[string]any{"name": "x", "type": "socks4", "host": "127.0.0.1", "port": 1080, "username": "u"}},
	} {
		if status, body := f.request(t, http.MethodPost, "/api/webapi/proxies", tc.body); status != http.StatusBadRequest {
			t.Fatalf("%s 应 400：%d %v", tc.name, status, body)
		}
	}
	status, created := f.request(t, http.MethodPost, "/api/webapi/proxies", map[string]any{
		"name": "靶场跳板", "type": "socks5", "host": "Jump.Example.Test", "port": 1080, "username": "tester", "password": password, "note": "合成",
	})
	if status != http.StatusCreated || created["has_password"] != true || created["host"] != "jump.example.test" || created["username"] != "tester" {
		t.Fatalf("新建代理 %d %v", status, created)
	}
	for _, key := range []string{"password", "secret_cipher"} {
		if _, ok := created[key]; ok {
			t.Fatalf("响应不应含 %s", key)
		}
	}
	id := created["id"].(string)
	readBack, err := f.capability.store.proxyByID(ctx, id)
	if err != nil || readBack == nil || readBack.SecretCipher == "" {
		t.Fatalf("读回代理 %+v %v", readBack, err)
	}
	if resolved, err := resolveProxyModel(readBack, f.capability.secrets); err != nil || resolved.Password != password {
		t.Fatalf("口令解密 %+v %v", resolved, err)
	}
	// 同租户重名 409。
	if status, _ := f.request(t, http.MethodPost, "/api/webapi/proxies", map[string]any{"name": "靶场跳板", "type": "http", "host": "jump.example.test", "port": 8080}); status != http.StatusConflict {
		t.Fatalf("重名应 409：%d", status)
	}
	// 口令缺省＝不变；空串＝清除。
	if status, body := f.request(t, http.MethodPut, "/api/webapi/proxies/"+id, map[string]any{"name": "靶场跳板", "type": "socks5", "host": "jump.example.test", "port": 1080, "username": "tester"}); status != http.StatusOK || body["has_password"] != true {
		t.Fatalf("口令缺省应保留：%d %v", status, body)
	}
	if status, body := f.request(t, http.MethodPut, "/api/webapi/proxies/"+id, map[string]any{"name": "靶场跳板", "type": "socks5", "host": "jump.example.test", "port": 1081, "password": ""}); status != http.StatusOK || body["has_password"] != false || body["port"] != float64(1081) {
		t.Fatalf("空串应清除口令：%d %v", status, body)
	}
	// 列表与详情。
	status, list := f.request(t, http.MethodGet, "/api/webapi/proxies", nil)
	proxies, _ := list["proxies"].([]any)
	if status != http.StatusOK || len(proxies) != 1 || list["default_proxy_id"] != nil {
		t.Fatalf("列表 %d %v", status, list)
	}
	// 设为全局默认；被引用与默认时删除 409。
	if status, body := f.globalDefault(t, id); status != http.StatusOK || body["mode"] != egressModeProxy || body["default_proxy_id"] != id {
		t.Fatalf("全局默认 %d %v", status, body)
	}
	status, data := f.request(t, http.MethodDelete, "/api/webapi/proxies/"+id, nil)
	if status != http.StatusConflict || data["code"] != "in_use" || data["is_default"] != true {
		t.Fatalf("默认代理删除应 409：%d %v", status, data)
	}
	// 资产引用时删除 409 且给出引用数。
	if status, _ := f.globalDefault(t, nil); status != http.StatusOK {
		t.Fatal("清除默认")
	}
	if _, err := f.capability.store.putAsset(ctx, assetModel{ID: "asset-ref", Name: "合成资产", OriginsJSON: `["http://` + net.JoinHostPort(proxyTestDomain, f.target.port()) + `"]`, Scope: ScopeOrigins, Approval: ApprovalHighRisk}); err != nil {
		t.Fatal(err)
	}
	if err := f.capability.store.write(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return putAssetEgressTx(ctx, tx, "asset-ref", settingOf(egressModeProxy, id))
	}); err != nil {
		t.Fatal(err)
	}
	status, data = f.request(t, http.MethodDelete, "/api/webapi/proxies/"+id, nil)
	refs, _ := data["references"].(map[string]any)
	if status != http.StatusConflict || refs["assets"] != float64(1) {
		t.Fatalf("被资产引用删除应 409：%d %v", status, data)
	}
	// 审计：detail 只有 name/type/host_port/布尔，绝无口令（明文或密文）。
	status, audit := f.request(t, http.MethodGet, "/api/webapi/audit?action=proxy.&limit=50", nil)
	if status != http.StatusOK {
		t.Fatalf("审计列表 %d %v", status, audit)
	}
	items, _ := audit["items"].([]any)
	actions := map[string]bool{}
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		action, _ := item["action"].(string)
		actions[action] = true
		detail, _ := json.Marshal(item)
		if strings.Contains(string(detail), password) || strings.Contains(string(detail), "secret_cipher") {
			t.Fatalf("审计含口令：%s", detail)
		}
	}
	for _, action := range []string{"proxy.create", "proxy.update", "proxy.default"} {
		if !actions[action] {
			t.Fatalf("缺审计动作 %s：%v", action, actions)
		}
	}
	// 库内不出现明文口令。
	if found, err := databaseContains(ctx, f.capability.store, password); err != nil || found {
		t.Fatalf("库中出现明文口令：%v %v", found, err)
	}
}

func TestEgressSettingsValidation(t *testing.T) {
	f := newProxyFixture(t)
	if status, _ := f.request(t, http.MethodPut, "/api/webapi/settings/egress", map[string]any{"default_proxy_id": "px-missing"}); status != http.StatusBadRequest {
		t.Fatalf("未知代理应 400：%d", status)
	}
	if status, _ := f.request(t, http.MethodPut, "/api/webapi/settings/egress", map[string]any{"default_proxy_id": 3}); status != http.StatusBadRequest {
		t.Fatalf("类型错误应 400：%d", status)
	}
	if status, _ := f.request(t, http.MethodPut, "/api/webapi/settings/egress", map[string]any{"mode": "direct"}); status != http.StatusBadRequest {
		t.Fatalf("多余字段应 400：%d", status)
	}
	if status, _ := f.request(t, http.MethodPut, "/api/webapi/tasks/"+f.task.ID+"/egress", map[string]any{"mode": "bogus"}); status != http.StatusBadRequest {
		t.Fatalf("非法 mode 应 400：%d", status)
	}
	if status, _ := f.request(t, http.MethodPut, "/api/webapi/tasks/task-missing/egress", map[string]any{"mode": "direct"}); status != http.StatusNotFound {
		t.Fatalf("未知任务应 404：%d", status)
	}
}

// ---- 测试连通 ----

func TestProxyTestStages(t *testing.T) {
	f := newProxyFixture(t)
	mapping := proxyMapping(f.target.port())
	targetURL := "http://" + net.JoinHostPort(proxyTestDomain, f.target.port()) + "/ping"

	// 成功：socks5 + http CONNECT。
	for kindIndex, kind := range []string{"socks5", "http"} {
		_ = kindIndex
		stand := startStandInProxy(t, kind, "", "", mapping)
		id := f.proxyFor(t, kind, "127.0.0.1", portOf(t, stand.address()), "", "")
		status, body := f.request(t, http.MethodPost, "/api/webapi/proxies/"+id+"/test", map[string]any{"url": targetURL})
		stages, _ := body["stages"].([]any)
		if status != http.StatusOK || body["ok"] != true || body["status_code"] != float64(200) || len(stages) != 4 {
			t.Fatalf("%s 测试连通 %d %v", kind, status, body)
		}
		names := []string{}
		for _, raw := range stages {
			stage, _ := raw.(map[string]any)
			names = append(names, stage["stage"].(string))
			if stage["ok"] != true {
				t.Fatalf("%s 阶段失败 %v", kind, stage)
			}
		}
		if strings.Join(names, ",") != "proxy_connect,proxy_auth,target_connect,http" {
			t.Fatalf("%s 阶段序列 %v", kind, names)
		}
		if stand.relayed.Load() != 1 || f.target.hits.Load() != int32(kindIndex+1) {
			t.Fatalf("%s 目标访问 %d %d", kind, stand.relayed.Load(), f.target.hits.Load())
		}
	}

	// 认证失败。
	authStand := startStandInProxy(t, "socks5", "right-user", "right-pass", mapping)
	authID := f.proxyFor(t, "socks5", "127.0.0.1", portOf(t, authStand.address()), "right-user", "wrong-pass")
	status, body := f.request(t, http.MethodPost, "/api/webapi/proxies/"+authID+"/test", map[string]any{"url": targetURL})
	stages, _ := body["stages"].([]any)
	if status != http.StatusOK || body["ok"] != false || len(stages) != 2 {
		t.Fatalf("认证失败 %d %v", status, body)
	}
	last := stages[len(stages)-1].(map[string]any)
	if last["stage"] != "proxy_auth" || last["ok"] != false || !strings.HasPrefix(last["reason"].(string), proxyAuthFailed) {
		t.Fatalf("认证失败阶段 %v", last)
	}
	// 目标拒绝（代理不认这个域名）。
	refuseStand := startStandInProxy(t, "http", "", "", map[string]string{})
	refuseID := f.proxyFor(t, "http", "127.0.0.1", portOf(t, refuseStand.address()), "", "")
	status, body = f.request(t, http.MethodPost, "/api/webapi/proxies/"+refuseID+"/test", map[string]any{"url": targetURL})
	stages, _ = body["stages"].([]any)
	if status != http.StatusOK || body["ok"] != false || len(stages) != 3 {
		t.Fatalf("目标拒绝 %d %v", status, body)
	}
	last = stages[len(stages)-1].(map[string]any)
	if last["stage"] != "target_connect" || last["ok"] != false || !strings.HasPrefix(last["reason"].(string), proxyTargetRefused) {
		t.Fatalf("目标拒绝阶段 %v", last)
	}
	// 代理宕机：连不上代理。
	downID := f.proxyFor(t, "socks5", "127.0.0.1", closedPort(t), "", "")
	status, body = f.request(t, http.MethodPost, "/api/webapi/proxies/"+downID+"/test", map[string]any{"url": targetURL})
	stages, _ = body["stages"].([]any)
	if status != http.StatusOK || body["ok"] != false || len(stages) != 1 {
		t.Fatalf("代理宕机 %d %v", status, body)
	}
	last = stages[0].(map[string]any)
	if last["stage"] != "proxy_connect" || !strings.HasPrefix(last["reason"].(string), proxyConnectFailed) {
		t.Fatalf("代理宕机阶段 %v", last)
	}
	// URL 校验。
	if status, _ := f.request(t, http.MethodPost, "/api/webapi/proxies/"+authID+"/test", map[string]any{"url": "ftp://example.test/"}); status != http.StatusBadRequest {
		t.Fatal("非 http(s) 应 400")
	}
	if status, _ := f.request(t, http.MethodPost, "/api/webapi/proxies/"+authID+"/test", map[string]any{"url": "http://u:p@example.test/"}); status != http.StatusBadRequest {
		t.Fatal("带账号应 400")
	}
	// 审计 proxy.test 每次实际测试一条，detail 不含口令。
	_, audit := f.request(t, http.MethodGet, "/api/webapi/audit?action=proxy.test&limit=50", nil)
	items, _ := audit["items"].([]any)
	if len(items) != 5 { // 两种类型成功 + 认证失败 + 目标拒绝 + 代理宕机；URL 非法（400）不登记。
		t.Fatalf("proxy.test 审计 %d 条", len(items))
	}
	for _, raw := range items {
		detail, _ := json.Marshal(raw.(map[string]any)["detail"])
		if strings.Contains(string(detail), "right-pass") || strings.Contains(string(detail), "wrong-pass") {
			t.Fatalf("测试审计含口令：%s", detail)
		}
	}
}

func portOf(t *testing.T, address string) int {
	t.Helper()
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	value, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

// closedPort 返回本机一个刚释放、当前无人监听的端口。
func closedPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	return port
}

// ---- 路径 A：webapi_http 经代理 ----

func TestWebAPIHTTPViaProxy(t *testing.T) {
	// 本机直连虚构域名必失败（只有代理端能解析）。
	if conn, err := net.DialTimeout("tcp", net.JoinHostPort(proxyTestDomain, "80"), 2*time.Second); err == nil {
		_ = conn.Close()
		t.Fatalf("%s 在本机不应可直连", proxyTestDomain)
	}
	f := newProxyFixture(t)
	for _, tc := range []struct{ kind, user, pass string }{
		{"socks5", "", ""},
		{"socks5", "lab-user", "lab-pass"},
		{"http", "", ""},
		{"http", "lab-user", "lab-pass"},
	} {
		stand := startStandInProxy(t, tc.kind, tc.user, tc.pass, proxyMapping(f.target.port()))
		id := f.proxyFor(t, tc.kind, "127.0.0.1", portOf(t, stand.address()), tc.user, tc.pass)
		if status, body := f.globalDefault(t, id); status != http.StatusOK {
			t.Fatalf("%s 设默认 %d %v", tc.kind, status, body)
		}
		before := f.target.hits.Load()
		inv := f.inv
		inv.CallID = "call-" + tc.kind + "-" + tc.user
		result, isError := f.execute(t, inv, "GET", "http://"+net.JoinHostPort(proxyTestDomain, f.target.port())+"/first")
		if result.terminate || isError || result.evidence.Status != requestCompleted || result.evidence.Sent == nil || !*result.evidence.Sent ||
			result.evidence.HTTPStatus != 200 || result.evidence.Preview != "proxied ok" {
			t.Fatalf("%s 经代理请求失败：%+v / %s", tc.kind, result.evidence, result.text)
		}
		if f.target.hits.Load() != before+1 || stand.relayed.Load() == 0 {
			t.Fatalf("%s 目标未收到请求：hits=%d relayed=%d", tc.kind, f.target.hits.Load(), stand.relayed.Load())
		}
		// 证据标注：列表接口返回 {id,name,type}。
		status, list := f.request(t, http.MethodGet, "/api/webapi/tasks/"+f.task.ID+"/evidence?limit=100", nil)
		if status != http.StatusOK {
			t.Fatalf("证据列表 %d", status)
		}
		var mark map[string]any
		for _, raw := range list["items"].([]any) {
			item := raw.(map[string]any)
			if item["evidence_id"] == result.evidence.EvidenceID {
				mark, _ = item["egress_proxy"].(map[string]any)
			}
		}
		if mark == nil || mark["id"] != id || mark["type"] != tc.kind || mark["name"] == "" {
			t.Fatalf("%s 证据标注 %v", tc.kind, mark)
		}
		status, detail := f.request(t, http.MethodGet, "/api/webapi/tasks/"+f.task.ID+"/evidence/"+result.evidence.EvidenceID, nil)
		detailMark, _ := detail["egress_proxy"].(map[string]any)
		metadata, _ := detail["metadata"].(map[string]any)
		metadataMark, _ := metadata["egress_proxy"].(map[string]any)
		if status != http.StatusOK || detailMark["id"] != id || metadataMark["id"] != id {
			t.Fatalf("%s 证据详情标注 %v %v", tc.kind, detailMark, metadataMark)
		}
		// 切回全局直连，免得影响下一轮。
		if status, _ := f.globalDefault(t, nil); status != http.StatusOK {
			t.Fatal("清除默认")
		}
	}
}

func TestWebAPIHTTPViaProxyFailClosed(t *testing.T) {
	f := newProxyFixture(t)
	mapping := proxyMapping(f.target.port())
	ctx := t.Context()

	// 代理宕机：连不上代理 → proxy_connect_failed，未发送，不触发未决保护、绝不直连。
	stand := startStandInProxy(t, "socks5", "", "", mapping)
	id := f.proxyFor(t, "socks5", "127.0.0.1", portOf(t, stand.address()), "", "")
	if status, _ := f.taskSetting(t, egressModeProxy, id); status != http.StatusOK {
		t.Fatal("任务设代理")
	}
	stand.stop()
	result, isError := f.execute(t, f.inv, "GET", "http://"+net.JoinHostPort(proxyTestDomain, f.target.port())+"/never")
	if !isError || result.terminate || result.evidence.Status != requestProxyFailed || result.evidence.Sent == nil || *result.evidence.Sent {
		t.Fatalf("代理宕机结果 %+v / %s", result.evidence, result.text)
	}
	if !strings.Contains(result.text, proxyConnectFailed) || !strings.Contains(result.text, "未发送") {
		t.Fatalf("代理宕机文案 %s", result.text)
	}
	row := f.evidenceRow(t, result.evidence.EvidenceID)
	if row.Status != requestProxyFailed || !row.Sent.Valid || row.Sent.Bool || row.StatusCode.Valid || !row.CompletedAt.Valid || row.PreviewTruncated || row.CaptureTruncated {
		t.Fatalf("代理宕机记录 %+v", row)
	}
	if strings.Contains(row.Reason, "127.0.0.1") || strings.Contains(row.Reason, stand.address()) || strings.Contains(row.Reason, "connection refused") {
		t.Fatalf("失败原因含地址/底层错误：%s", row.Reason)
	}
	if blocked, err := f.capability.store.unresolvedTurn(ctx, f.inv.SessionID, f.inv.TurnID); err != nil || blocked {
		t.Fatalf("代理失败不应触发未决保护：%v %v", blocked, err)
	}
	if f.target.hits.Load() != 0 {
		t.Fatalf("代理失败却直连了目标：%d", f.target.hits.Load())
	}
	// 同 turn 下一次调用：改成直连后正常进行（未被未决保护卡住）。
	if status, _ := f.taskSetting(t, egressModeDirect, ""); status != http.StatusOK {
		t.Fatal("任务设直连")
	}
	directTask, err := f.capability.store.Save(ctx, "task-direct", "合成直连", "直连目标", []string{"http://" + f.target.addrPort})
	if err != nil {
		t.Fatal(err)
	}
	f.task = directTask.Task
	inv := f.inv
	inv.SessionID = directTask.Task.InitialSessionID
	inv.CallID = "call-after"
	second, secondErr := f.execute(t, inv, "GET", "http://"+f.target.addrPort+"/after")
	if secondErr || second.evidence.Status != requestCompleted || f.target.hits.Load() != 1 {
		t.Fatalf("代理失败后的下一次调用 %+v / %s", second.evidence, second.text)
	}
	if mark, _ := f.capability.store.recordEgressMarks(ctx, recordKindRequest, []string{second.evidence.EvidenceID}); mark[second.evidence.EvidenceID] != nil {
		t.Fatal("直连不应写代理标注")
	}

	// 认证失败。
	authStand := startStandInProxy(t, "socks5", "u", "right", mapping)
	authID := f.proxyFor(t, "socks5", "127.0.0.1", portOf(t, authStand.address()), "u", "wrong")
	if status, _ := f.globalDefault(t, authID); status != http.StatusOK {
		t.Fatal("全局设代理")
	}
	result, _ = f.execute(t, operation.Invocation{SessionID: directTask.Task.InitialSessionID, TurnID: "turn-2", CallID: "call-auth"}, "GET", "http://"+f.target.addrPort+"/auth")
	if result.evidence.Status != requestProxyFailed || !strings.Contains(result.text, proxyAuthFailed) || result.evidence.Sent == nil || *result.evidence.Sent {
		t.Fatalf("认证失败结果 %+v / %s", result.evidence, result.text)
	}
	if f.target.hits.Load() != 1 {
		t.Fatalf("认证失败却直连了目标：%d", f.target.hits.Load())
	}

	// 代理拒绝连目标。
	refuseStand := startStandInProxy(t, "http", "", "", map[string]string{})
	refuseID := f.proxyFor(t, "http", "127.0.0.1", portOf(t, refuseStand.address()), "", "")
	if status, _ := f.globalDefault(t, refuseID); status != http.StatusOK {
		t.Fatal("全局设代理")
	}
	result, _ = f.execute(t, operation.Invocation{SessionID: directTask.Task.InitialSessionID, TurnID: "turn-3", CallID: "call-refused"}, "GET", "http://"+f.target.addrPort+"/refused")
	if result.evidence.Status != requestProxyFailed || !strings.Contains(result.text, proxyTargetRefused) || result.evidence.Sent == nil || *result.evidence.Sent {
		t.Fatalf("目标拒绝结果 %+v / %s", result.evidence, result.text)
	}
	if f.target.hits.Load() != 1 {
		t.Fatalf("目标拒绝却直连了目标：%d", f.target.hits.Load())
	}
	// 四类失败记录都是“未发送”，与 denied 同语义。
	if blocked, err := f.capability.store.unresolvedTurn(ctx, directTask.Task.InitialSessionID, "turn-3"); err != nil || blocked {
		t.Fatalf("未决保护 %v %v", blocked, err)
	}
}

func TestWebAPIHTTPViaProxyTLSWarning(t *testing.T) {
	f := newProxyFixture(t)
	chain := newSynthChain(t)
	leaf := chain.leaf(t, leafOptions{dns: []string{proxyTestDomain}, aia: []string{}})
	addr := startLeafOnlyServer(t, leaf.key, leaf.cert, chain.inter2.cert, chain.inter1.cert)
	port := portOf(t, addr)
	stand := startStandInProxy(t, "socks5", "", "", map[string]string{proxyTestDomain: addr})
	id := f.proxyFor(t, "socks5", "127.0.0.1", portOf(t, stand.address()), "", "")
	if status, _ := f.globalDefault(t, id); status != http.StatusOK {
		t.Fatal("全局设代理")
	}
	task, err := f.capability.store.Save(t.Context(), "task-proxy-tls", "合成", "TLS 经代理", []string{"https://" + net.JoinHostPort(proxyTestDomain, strconv.Itoa(port))})
	if err != nil {
		t.Fatal(err)
	}
	inv := operation.Invocation{SessionID: task.Task.InitialSessionID, TurnID: "turn-tls", CallID: "call-tls-1"}
	// 不受信证书（PX1b）：照常经代理发送并完成，证据标注 tls_unknown_authority，工具结果首行固定提示。
	untrusted, untrustedErr := f.execute(t, inv, "GET", "https://"+net.JoinHostPort(proxyTestDomain, strconv.Itoa(port))+"/")
	if untrustedErr || untrusted.evidence.Status != requestCompleted || untrusted.evidence.Preview != "ok" ||
		!strings.HasPrefix(untrusted.text, tlsWarningNote(tlsWarnUnknownAuthority)+"\n") {
		t.Fatalf("不受信证书 %+v / %s", untrusted.evidence, untrusted.text)
	}
	warnings, err := f.capability.store.recordTLSWarnings(t.Context(), []string{untrusted.evidence.EvidenceID})
	if err != nil || warnings[untrusted.evidence.EvidenceID] == nil || warnings[untrusted.evidence.EvidenceID].Category != tlsWarnUnknownAuthority {
		t.Fatalf("经代理的证书标注 %v %v", warnings, err)
	}
	// 注入合成根后同一目标成功，标注正确。
	swapDirectTLS(t, chain.roots, nil, 0, 0)
	inv.CallID = "call-tls-2"
	trusted, trustedErr := f.execute(t, inv, "GET", "https://"+net.JoinHostPort(proxyTestDomain, strconv.Itoa(port))+"/ok")
	if trustedErr || trusted.evidence.Status != requestCompleted || trusted.evidence.Preview != "ok" {
		t.Fatalf("受信证书 %+v / %s", trusted.evidence, trusted.text)
	}
	marks, err := f.capability.store.recordEgressMarks(t.Context(), recordKindRequest, []string{trusted.evidence.EvidenceID})
	if err != nil || marks[trusted.evidence.EvidenceID] == nil || marks[trusted.evidence.EvidenceID].ID != id {
		t.Fatalf("TLS 经代理标注 %v %v", marks, err)
	}
	if strings.Contains(trusted.text, "注意：") {
		t.Fatalf("受信证书不应有提示：%s", trusted.text)
	}
	if warnings, err := f.capability.store.recordTLSWarnings(t.Context(), []string{trusted.evidence.EvidenceID}); err != nil || len(warnings) != 0 {
		t.Fatalf("受信证书不应标注 %v %v", warnings, err)
	}
}

func TestWebAPIHTTPProxyScopeCheckedBeforeDial(t *testing.T) {
	f := newProxyFixture(t)
	stand := startStandInProxy(t, "socks5", "", "", proxyMapping(f.target.port()))
	id := f.proxyFor(t, "socks5", "127.0.0.1", portOf(t, stand.address()), "", "")
	if status, _ := f.taskSetting(t, egressModeProxy, id); status != http.StatusOK {
		t.Fatal("任务设代理")
	}
	result, _ := f.execute(t, f.inv, "GET", "http://outside.example.test/secret")
	if result.evidence.Status != "denied" || result.evidence.Sent == nil || *result.evidence.Sent {
		t.Fatalf("origins 外应拒绝：%+v / %s", result.evidence, result.text)
	}
	if stand.conns.Load() != 0 || f.target.hits.Load() != 0 {
		t.Fatalf("拒绝早于连接代理：conns=%d hits=%d", stand.conns.Load(), f.target.hits.Load())
	}
}

// ---- 路径 B：全工具出口 ProxyHub 上游经代理 ----

func newProxyEgressEndpoint(t *testing.T) (*Capability, egress.Endpoint, *http.ServeMux, testHub) {
	t.Helper()
	database := newTestHub(t)
	capability, err := NewCapability(database.URL, database.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = capability.Close(context.Background()) })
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
	return capability, endpoint, mux, database
}

func terminalCall(t *testing.T, endpoint egress.Endpoint, inv operation.Invocation) (*http.Client, func()) {
	t.Helper()
	ctx, cancel := operation.Begin(operation.ContextWithInvocation(context.Background(), inv), "process", "fixture command")
	proxyURL, caPath, release := endpoint.Egress(ctx)
	if proxyURL == "" || caPath == "" {
		t.Fatalf("出口地址 %q ca=%q", proxyURL, caPath)
	}
	return egressClient(t, proxyURL, caPath, &atomic.Int32{}), func() { release(); cancel(nil) }
}

// waitEgressFlows 等上游 flow 完成回调写库（完成后才返回）。
func waitEgressFlows(t *testing.T, store *taskStore, taskID string, want int) []egressFlowModel {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var rows []egressFlowModel
		if err := store.sysORM(t).NewSelect().Model(&rows).Where("task_id = ?", taskID).Order("created_at ASC", "id ASC").Scan(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(rows) >= want || time.Now().After(deadline) {
			return rows
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestTerminalEgressViaProxyAndDirect(t *testing.T) {
	capability, endpoint, mux, _ := newProxyEgressEndpoint(t)
	target := newStandInTarget(t, "terminal ok")
	// 任务 A：虚构域名，经代理。
	proxied, err := capability.store.Save(t.Context(), "task-term-proxy", "合成", "终端经代理", []string{"http://" + net.JoinHostPort(proxyTestDomain, target.port())})
	if err != nil {
		t.Fatal(err)
	}
	stand := startStandInProxy(t, "socks5", "", "", proxyMapping(target.port()))
	if _, err := capability.store.saveProxy(t.Context(), proxyModel{ID: "px-term", Name: "终端跳板", Type: "socks5", Host: "127.0.0.1", Port: int64(portOf(t, stand.address()))}, true, nil); err != nil {
		t.Fatal(err)
	}
	if err := capability.store.write(t.Context(), nil, func(ctx context.Context, tx bun.Tx) error {
		return putTaskEgressTx(ctx, tx, proxied.Task.ID, settingOf(egressModeProxy, "px-term"))
	}); err != nil {
		t.Fatal(err)
	}
	client, done := terminalCall(t, endpoint, operation.Invocation{SessionID: proxied.Task.InitialSessionID, TurnID: "turn-term", CallID: "bash-1"})
	response, err := client.Get("http://" + net.JoinHostPort(proxyTestDomain, target.port()) + "/terminal")
	if err != nil {
		t.Fatalf("终端经代理 GET：%v", err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 || string(body) != "terminal ok" {
		t.Fatalf("终端经代理响应 %d %q", response.StatusCode, body)
	}
	done()
	if stand.relayed.Load() == 0 {
		t.Fatal("上游未经过代理")
	}
	rows := waitEgressFlows(t, capability.store, proxied.Task.ID, 1)
	if len(rows) != 1 || rows[0].HTTPStatus.Int64 != 200 || rows[0].Decision != egressAllowed {
		t.Fatalf("出口记录 %+v", rows)
	}
	marks, err := capability.store.recordEgressMarks(t.Context(), recordKindEgressFlow, []string{rows[0].ID})
	if err != nil || marks[rows[0].ID] == nil || marks[rows[0].ID].ID != "px-term" || marks[rows[0].ID].Type != "socks5" {
		t.Fatalf("出口记录代理标注 %v %v", marks, err)
	}
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/webapi/tasks/"+proxied.Task.ID+"/egress", nil))
	var list map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &list); err != nil || recorder.Code != 200 {
		t.Fatalf("出口列表 %d %s", recorder.Code, recorder.Body.String())
	}
	items, _ := list["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("出口列表项 %v", items)
	}
	itemMark, _ := items[0].(map[string]any)["egress_proxy"].(map[string]any)
	if itemMark == nil || itemMark["id"] != "px-term" || itemMark["name"] != "终端跳板" {
		t.Fatalf("出口列表标注 %v", items[0])
	}
	// 详情接口也带标注。
	recorder = httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/webapi/tasks/"+proxied.Task.ID+"/egress/"+rows[0].ID, nil))
	var detail map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &detail); err != nil || recorder.Code != 200 {
		t.Fatalf("出口详情 %d %s", recorder.Code, recorder.Body.String())
	}
	detailMark, _ := detail["egress_proxy"].(map[string]any)
	if detailMark["id"] != "px-term" {
		t.Fatalf("出口详情标注 %v", detail["egress_proxy"])
	}

	// 任务 B：未配代理 → 直连本机目标，不写标注。
	direct, err := capability.store.Save(t.Context(), "task-term-direct", "合成", "终端直连", []string{"http://" + target.addrPort})
	if err != nil {
		t.Fatal(err)
	}
	client, done = terminalCall(t, endpoint, operation.Invocation{SessionID: direct.Task.InitialSessionID, TurnID: "turn-direct", CallID: "bash-2"})
	response, err = client.Get("http://" + target.addrPort + "/direct")
	if err != nil {
		t.Fatalf("终端直连 GET：%v", err)
	}
	_, _ = io.ReadAll(response.Body)
	response.Body.Close()
	done()
	rows = waitEgressFlows(t, capability.store, direct.Task.ID, 1)
	if len(rows) != 1 || rows[0].HTTPStatus.Int64 != 200 {
		t.Fatalf("直连出口记录 %+v", rows)
	}
	marks, err = capability.store.recordEgressMarks(t.Context(), recordKindEgressFlow, []string{rows[0].ID})
	if err != nil || marks[rows[0].ID] != nil {
		t.Fatalf("直连不应写标注 %v %v", marks, err)
	}
}

// HTTPS 目标：测试连通分阶段包含 tls；不受信证书按 PX1b 继续（tls ok、reason 写类别“已继续”），注入合成根后无提示。
func TestProxyTestHTTPSStages(t *testing.T) {
	f := newProxyFixture(t)
	chain := newSynthChain(t)
	leaf := chain.leaf(t, leafOptions{dns: []string{proxyTestDomain}, aia: []string{}})
	addr := startLeafOnlyServer(t, leaf.key, leaf.cert, chain.inter2.cert, chain.inter1.cert)
	stand := startStandInProxy(t, "http", "", "", map[string]string{proxyTestDomain: addr})
	id := f.proxyFor(t, "http", "127.0.0.1", portOf(t, stand.address()), "", "")
	targetURL := "https://" + net.JoinHostPort(proxyTestDomain, strconv.Itoa(portOf(t, addr))) + "/"
	status, body := f.request(t, http.MethodPost, "/api/webapi/proxies/"+id+"/test", map[string]any{"url": targetURL})
	stages, _ := body["stages"].([]any)
	if status != http.StatusOK || body["ok"] != true || body["status_code"] != float64(200) || len(stages) != 5 {
		t.Fatalf("不受信证书 %d %v", status, body)
	}
	tlsStage := stages[3].(map[string]any)
	if tlsStage["stage"] != "tls" || tlsStage["ok"] != true || tlsStage["reason"] != tlsWarningStageReason(tlsWarnUnknownAuthority) {
		t.Fatalf("不受信证书阶段 %v", tlsStage)
	}
	saved := proxyTestRoots
	proxyTestRoots = chain.roots
	t.Cleanup(func() { proxyTestRoots = saved })
	status, body = f.request(t, http.MethodPost, "/api/webapi/proxies/"+id+"/test", map[string]any{"url": targetURL})
	stages, _ = body["stages"].([]any)
	if status != http.StatusOK || body["ok"] != true || body["status_code"] != float64(200) || len(stages) != 5 {
		t.Fatalf("受信证书 %d %v", status, body)
	}
	names := []string{}
	for _, raw := range stages {
		names = append(names, raw.(map[string]any)["stage"].(string))
	}
	if strings.Join(names, ",") != "proxy_connect,proxy_auth,target_connect,tls,http" {
		t.Fatalf("阶段序列 %v", names)
	}
	if reason := stages[3].(map[string]any)["reason"]; reason != "" {
		t.Fatalf("受信证书 tls 阶段不应有提示 %v", reason)
	}
}
