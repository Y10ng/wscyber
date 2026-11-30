package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chainreactors/cyber/agent/provider"
	aop "github.com/chainreactors/cyber/aop"
	"github.com/chainreactors/cyber/pkg/aopws"
	webpkg "github.com/chainreactors/cyber/pkg/web"
	"github.com/gorilla/websocket"

	"wscyber/native/auth"
)

// p6cModelServer 是本机受控模拟模型：按请求 model 名记录请求次数，回复里带上 model 名（核对“走了谁的模型”）。
type p6cModelServer struct {
	*httptest.Server
	mu     sync.Mutex
	counts map[string]int
}

func newP6CModelServer(t *testing.T) *p6cModelServer {
	s := &p6cModelServer{counts: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.mu.Lock()
		s.counts[body.Model]++
		s.mu.Unlock()
		text := "模拟模型 " + body.Model + " 的回复"
		usage := map[string]int{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}
		if !body.Stream {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "c", "object": "chat.completion", "model": body.Model,
				"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": text}, "finish_reason": "stop"}}, "usage": usage})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range []map[string]any{
			{"id": "c", "object": "chat.completion.chunk", "model": body.Model, "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": text}}}},
			{"id": "c", "object": "chat.completion.chunk", "model": body.Model, "choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}},
			{"id": "c", "object": "chat.completion.chunk", "model": body.Model, "choices": []any{}, "usage": usage},
		} {
			raw, _ := json.Marshal(chunk)
			fmt.Fprintf(w, "data: %s\n\n", raw)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *p6cModelServer) count(model string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts[model]
}

type p6cClient struct {
	t    *testing.T
	base string
	http *http.Client
	jar  *cookiejar.Jar
	key  string // 访问密钥（bearer）；空＝口令会话
}

func (c p6cClient) do(method, path, body string) (int, map[string]any) {
	c.t.Helper()
	req, _ := http.NewRequestWithContext(c.t.Context(), method, c.base+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	res, err := c.http.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var value map[string]any
	_ = json.Unmarshal(raw, &value)
	if value == nil {
		value = map[string]any{"raw": string(raw)}
	}
	return res.StatusCode, value
}

func (c p6cClient) dial(addr string) *tenantWire {
	c.t.Helper()
	header := http.Header{}
	u, _ := url.Parse(c.base)
	for _, cookie := range c.jar.Cookies(u) {
		header.Add("Cookie", cookie.String())
	}
	conn, response, err := (&websocket.Dialer{HandshakeTimeout: 3 * time.Second}).DialContext(c.t.Context(), "ws://"+addr+webpkg.ApplicationWebSocketPath, header)
	if response != nil {
		response.Body.Close()
	}
	if err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { conn.Close() })
	stream, err := aopws.New(c.t.Context(), conn, aopws.Options{})
	if err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { stream.Close() })
	// 请求账本 request_id 全局唯一（§14.4 #18）：每条连接的请求 ID 错开。
	p6cWireSeq += 10000
	return &tenantWire{t: c.t, stream: stream, seq: p6cWireSeq}
}

var p6cWireSeq = 100000

func p6cLogin(t *testing.T, base, user, pass string) p6cClient {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	c := p6cClient{t: t, base: base, http: &http.Client{Jar: jar, Transport: &http.Transport{Proxy: nil}, Timeout: 20 * time.Second}, jar: jar}
	if code, body := c.do("POST", "/api/auth/login", `{"username":"`+user+`","password":"`+pass+`"}`); code != 200 {
		t.Fatalf("login %s: %d %v", user, code, body)
	}
	return c
}

// p6cHub 起一个本机受控模型节点模式的 Hub（--model-node --model-endpoint），返回地址与停止函数。
func p6cHub(t *testing.T, opts options) (string, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	ready, done := make(chan string, 1), make(chan error, 1)
	go func() { done <- serveLocalHub(ctx, opts, func(addr string) { ready <- addr }) }()
	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		cancel()
		t.Fatal(err)
	case <-time.After(15 * time.Second):
		cancel()
		t.Fatal("hub startup timeout")
	}
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("hub stop: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Error("hub did not stop")
		}
	}
	t.Cleanup(stop)
	return addr, stop
}

// runTurn 在 wire 上 Open（若需要）+ Run 一轮并等到 TurnEnded；返回本轮的助手回复文本与 stop_reason。
func p6cRun(t *testing.T, wire *tenantWire, sessionID, nodeID, turnID string, open bool) (string, string) {
	t.Helper()
	if open {
		answer := wire.call(&aop.ProtocolMessage{Message: &aop.ProtocolMessage_OpenSessionRequest{OpenSessionRequest: &aop.OpenSessionRequest{SessionId: sessionID, NodeId: nodeID}}})
		if answer.GetOpenSessionResponse().GetAccepted() == nil {
			t.Fatalf("open %s on %s: %v", sessionID, nodeID, answer)
		}
	}
	run := wire.call(&aop.ProtocolMessage{Message: &aop.ProtocolMessage_RunTurnRequest{RunTurnRequest: &aop.RunTurnRequest{SessionId: sessionID, TurnId: turnID, MaxTurns: 1,
		Input: provider.TextMessage("user", "你好（合成消息）")}}}).GetRunTurnResponse()
	if run.GetAccepted() == nil {
		t.Fatalf("run %s: %v", turnID, run.GetRejected())
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		events := wire.call(&aop.ProtocolMessage{Message: &aop.ProtocolMessage_ListEventsRequest{ListEventsRequest: &aop.ListEventsRequest{SessionId: sessionID, Limit: 500}}}).GetListEventsResponse()
		text, reason, ended := "", "", false
		for _, delivery := range events.GetEvents() {
			event := delivery.GetEvent()
			if event.GetTurnId() != turnID {
				continue
			}
			if message := event.GetMessage(); message != nil && message.GetRole() == "assistant" {
				text += provider.MessageText(message)
			}
			if end := event.GetTurnEnded(); end != nil {
				reason, ended = end.GetStopReason(), true
			}
		}
		if ended {
			return text, reason
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("turn %s did not end", turnID)
	return "", ""
}

// P6c 用户链（native/TENANCY.md §13）：两个用户各配不同模型档 → 各自的普通对话/任务分别走自己的模型节点与模型；
// 切档只影响下一轮；他人节点 OpenSession 被拒；无可用模型明确提示；平台默认开关；用量按用户；Hub 重启后按需恢复节点。
func TestP6CUserModels(t *testing.T) {
	t.Cleanup(auth.SetHashParamsForTest(auth.Argon2Params{Memory: 64, Time: 1, Threads: 1}))
	model := newP6CModelServer(t)
	endpoint := model.URL + "/v1"
	opts, _ := testOptions(t)
	opts.modelNode, opts.modelEndpoint = true, endpoint
	opts.modelReport = &modelNodeReport{}
	dbFile := writeDatabaseURLFile(t, opts.database)
	cli := func(input string, args ...string) {
		t.Helper()
		cliStdin = strings.NewReader(input)
		defer func() { cliStdin = nil }()
		var out bytes.Buffer
		if err := run(t.Context(), append(args, "--database-url-file", dbFile), &out); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	cli("admin-pass-123\n", "user", "add", "--admin", "--username", "root", "--password-stdin")
	cli("alice-pass-123\n", "user", "add", "--username", "alice", "--password-stdin")
	cli("bob-pass-1234\n", "user", "add", "--username", "bob", "--password-stdin")
	cli("carol-pass-123\n", "user", "add", "--username", "carol", "--password-stdin")
	sysDB := openSystemDB(t, opts.database.DSN())
	if _, err := sysDB.ExecContext(t.Context(), `UPDATE users SET must_change_password = false`); err != nil {
		t.Fatal(err)
	}
	addr, stop := p6cHub(t, opts)
	base := "http://" + addr
	alice, bob, carol, root := p6cLogin(t, base, "alice", "alice-pass-123"), p6cLogin(t, base, "bob", "bob-pass-1234"), p6cLogin(t, base, "carol", "carol-pass-123"), p6cLogin(t, base, "root", "admin-pass-123")

	// 1. 没配模型：/me/model source=none 并提示；建档（密钥不回显）→ 自动成为当前档。
	if code, body := alice.do("GET", "/api/webapi/me/model", ""); code != 200 || body["source"] != "none" || body["message"] != "请先在「我的模型」里配置模型" {
		t.Fatalf("未配置 /me/model = %d %v", code, body)
	}
	profile := func(name, modelName string) string {
		return fmt.Sprintf(`{"name":%q,"provider":"openai","base_url":%q,"api_key":"synthetic-key-%s","model":%q,"timeout":5}`, name, endpoint, modelName, modelName)
	}
	code, created := alice.do("POST", "/api/webapi/me/models", profile("Alice 主力", "alice-model-a"))
	if code != 201 || created["api_key_set"] != true || created["active"] != true || created["api_key"] != nil {
		t.Fatalf("alice 建档 = %d %v", code, created)
	}
	aliceA := created["id"].(string)
	if code, body := alice.do("POST", "/api/webapi/me/models", profile("Alice 主力", "dup")); code != 409 || body["error"] != "name_taken" {
		t.Fatalf("同名档 = %d %v", code, body)
	}
	code, created = alice.do("POST", "/api/webapi/me/models", profile("Alice 备用", "alice-model-b"))
	if code != 201 || created["active"] != false {
		t.Fatalf("alice 第二档 = %d %v", code, created)
	}
	aliceB := created["id"].(string)
	if code, created = bob.do("POST", "/api/webapi/me/models", profile("Bob 的模型", "bob-model")); code != 201 {
		t.Fatalf("bob 建档 = %d %v", code, created)
	}
	// 模拟端点之外的连接在本机受控验收模式下保存即拒（不等节点应用失败）。
	if code, body := bob.do("POST", "/api/webapi/me/models", `{"name":"外部","provider":"openai","base_url":"https://api.example.test/v1","api_key":"k","model":"m"}`); code != 400 {
		t.Fatalf("非本机端点 = %d %v", code, body)
	}
	// 他人看不到、改不了我的档；GET /me/models 不含密钥。
	if code, _ := bob.do("PUT", "/api/webapi/me/models/"+aliceA, profile("偷改", "x")); code != 404 {
		t.Fatalf("bob 改 alice 的档 = %d", code)
	}
	code, list := alice.do("GET", "/api/webapi/me/models", "")
	if code != 200 || len(list["items"].([]any)) != 2 || list["active_profile_id"] != aliceA || list["source"] != "own" || strings.Contains(fmt.Sprint(list), "synthetic-key") {
		t.Fatalf("alice /me/models = %d %v", code, list)
	}
	// 改其它字段不需重填密钥：密钥保留（之后仍能走模型）。
	if code, body := alice.do("PUT", "/api/webapi/me/models/"+aliceA, `{"name":"Alice 主力","provider":"openai","base_url":"`+endpoint+`","model":"alice-model-a","timeout":7}`); code != 200 || body["api_key_set"] != true || body["timeout"] != float64(7) {
		t.Fatalf("改字段不填密钥 = %d %v", code, body)
	}

	// 2. 各自的节点：/me/model 返回本人节点（按需启动），在线且应用了本人当前档。
	nodeOf := func(c p6cClient, want string) string {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for {
			code, body := c.do("GET", "/api/webapi/me/model", "")
			node, _ := body["node"].(map[string]any)
			if code == 200 && node["online"] == true && node["model"] == want && node["ready"] == true {
				return node["node_id"].(string)
			}
			if time.Now().After(deadline) {
				t.Fatalf("/me/model 未就绪（期望模型 %s）: %d %v", want, code, body)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	aliceNode, bobNode := nodeOf(alice, "alice-model-a"), nodeOf(bob, "bob-model")
	if aliceNode == bobNode || !strings.HasPrefix(aliceNode, "wscyber-model-u-") {
		t.Fatalf("节点 alice=%s bob=%s", aliceNode, bobNode)
	}

	// 3. 普通对话各走各的模型；他人节点 OpenSession 被拒。
	aliceWire, bobWire := alice.dial(addr), bob.dial(addr)
	if text, reason := p6cRun(t, aliceWire, "p6c-alice-chat", aliceNode, "alice-t1", true); !strings.Contains(text, "alice-model-a") || reason == "" {
		t.Fatalf("alice 第 1 轮 = %q %s", text, reason)
	}
	if text, _ := p6cRun(t, bobWire, "p6c-bob-chat", bobNode, "bob-t1", true); !strings.Contains(text, "bob-model") {
		t.Fatalf("bob 第 1 轮 = %q", text)
	}
	if rejected := bobWire.call(&aop.ProtocolMessage{Message: &aop.ProtocolMessage_OpenSessionRequest{OpenSessionRequest: &aop.OpenSessionRequest{SessionId: "p6c-bob-on-alice", NodeId: aliceNode}}}).GetOpenSessionResponse().GetRejected(); rejected.GetCode() != "PERMISSION_DENIED" {
		t.Fatalf("bob 在 alice 节点 OpenSession = %v", rejected)
	}

	// 4. 切档只影响下一轮：alice 切到 B，同一会话下一轮走 B。
	if code, body := alice.do("PUT", "/api/webapi/me/model", `{"active_profile_id":"`+aliceB+`"}`); code != 200 || body["effective"].(map[string]any)["model"] != "alice-model-b" {
		t.Fatalf("切档 = %d %v", code, body)
	}
	nodeOf(alice, "alice-model-b")
	if text, _ := p6cRun(t, aliceWire, "p6c-alice-chat", aliceNode, "alice-t2", false); !strings.Contains(text, "alice-model-b") {
		t.Fatalf("切档后下一轮 = %q", text)
	}
	if model.count("alice-model-a") != 1 || model.count("alice-model-b") != 1 || model.count("bob-model") != 1 {
		t.Fatalf("模型请求计数 %v", model.counts)
	}

	// 5. 用量按用户：各自只看到自己的；管理员（全部用户视图）按用户分开。
	usageOf := func(c p6cClient) map[string]float64 {
		t.Helper()
		code, body := c.do("GET", "/api/webapi/usage", "")
		if code != 200 {
			t.Fatalf("usage = %d %v", code, body)
		}
		out := map[string]float64{}
		for _, item := range body["by_user"].([]any) {
			row := item.(map[string]any)
			out[fmt.Sprint(row["username"])] = row["total_tokens"].(float64)
		}
		return out
	}
	if got := usageOf(alice); len(got) != 1 || got["alice"] != 30 {
		t.Fatalf("alice 用量 %v", got)
	}
	if got := usageOf(bob); len(got) != 1 || got["bob"] != 15 {
		t.Fatalf("bob 用量 %v", got)
	}
	if code, _ := root.do("POST", "/api/auth/tenant", `{"tenant_id":""}`); code != 200 {
		t.Fatal("管理员切全部用户失败")
	}
	if got := usageOf(root); got["alice"] != 30 || got["bob"] != 15 {
		t.Fatalf("管理员按用户用量 %v", got)
	}

	// 6. 无可用模型：carol 没配档、平台默认未开 → 发起任务 409 no_model；建会话后 Run 被节点拒（提示同文）。
	assetBody := `{"name":"合成资产","origins":["https://app.example.test"],"authorization":{"confirmed":true}}`
	if code, body := carol.do("PUT", "/api/webapi/assets/p6c-carol-asset", assetBody); code != 200 && code != 201 {
		t.Fatalf("carol 建资产 = %d %v", code, body)
	}
	code, launched := carol.do("PUT", "/api/webapi/assets/p6c-carol-asset/tasks/p6c-carol-task", `{"objective":"合成目标：核对登录接口"}`)
	if code != 409 || launched["stage"] != "no_model" || !strings.Contains(fmt.Sprint(launched["error"]), "请先在「我的模型」里配置模型") {
		t.Fatalf("carol 无模型发起 = %d %v", code, launched)
	}
	carolNode := ""
	if code, body := carol.do("GET", "/api/webapi/me/model", ""); code == 200 {
		carolNode = body["node"].(map[string]any)["node_id"].(string)
	}
	carolWire := carol.dial(addr)
	opened := carolWire.call(&aop.ProtocolMessage{Message: &aop.ProtocolMessage_OpenSessionRequest{OpenSessionRequest: &aop.OpenSessionRequest{SessionId: "p6c-carol-chat", NodeId: carolNode}}}).GetOpenSessionResponse()
	if opened.GetAccepted() == nil {
		t.Fatalf("carol 在自己节点 Open = %v", opened.GetRejected())
	}
	before := model.count("")
	if text, reason := p6cRun(t, carolWire, "p6c-carol-chat", carolNode, "carol-t1", false); text != "" || model.count("") != before {
		t.Fatalf("carol 无模型的轮次不应发模型请求: %q %s", text, reason)
	} else {
		t.Logf("carol 无模型轮次结束原因：%s", reason)
	}

	// 7. 平台默认档：管理员经上游 ConfigService 保存（普通用户 403）；开关默认关闭 → carol 仍无模型；打开 → carol 走平台默认。
	platform := `{"config":{"llm":{"activeProfile":"p","providers":[{"id":"p","name":"平台默认","provider":"openai","baseUrl":"` + endpoint + `","apiKey":"synthetic-platform-key","model":"platform-model"}]}}}`
	if code, _ := carol.do("POST", "/cyber.rpc.config.ConfigService/UpdateConfig", platform); code != 403 {
		t.Fatalf("普通用户改平台默认 = %d", code)
	}
	if code, body := root.do("POST", "/cyber.rpc.config.ConfigService/UpdateConfig", platform); code != 200 || strings.Contains(fmt.Sprint(body), "synthetic-platform-key") {
		t.Fatalf("管理员保存平台默认 = %d %v", code, body)
	}
	if code, body := carol.do("GET", "/api/webapi/me/models", ""); code != 200 || body["source"] != "none" || body["platform"].(map[string]any)["usable"] != false {
		t.Fatalf("开关关闭时 carol = %v", body)
	}
	if code, _ := carol.do("PUT", "/api/webapi/admin/platform-model/policy", `{"allow_users":true}`); code != 403 {
		t.Fatalf("普通用户改开关 = %d", code)
	}
	if code, body := root.do("PUT", "/api/webapi/admin/platform-model/policy", `{"allow_users":true}`); code != 200 || body["platform"].(map[string]any)["allow_users"] != true {
		t.Fatalf("打开开关 = %d %v", code, body)
	}
	nodeOf(carol, "platform-model")
	if text, _ := p6cRun(t, carolWire, "p6c-carol-chat", carolNode, "carol-t2", false); !strings.Contains(text, "platform-model") {
		t.Fatalf("carol 用平台默认 = %q", text)
	}
	code, users := root.do("GET", "/api/webapi/admin/model-users", "")
	if code != 200 || strings.Contains(fmt.Sprint(users), "synthetic") {
		t.Fatalf("model-users = %d %v", code, users)
	}
	sources := map[string]string{}
	for _, item := range users["items"].([]any) {
		row := item.(map[string]any)
		sources[row["username"].(string)] = row["source"].(string)
	}
	if sources["alice"] != "own" || sources["bob"] != "own" || sources["carol"] != "platform" {
		t.Fatalf("各用户模型来源 %v", sources)
	}
	if code, _ := alice.do("GET", "/api/webapi/admin/model-users", ""); code != 403 {
		t.Fatalf("普通用户读 model-users = %d", code)
	}
	if _, err := sysDB.ExecContext(t.Context(), `SELECT 1`); err != nil {
		t.Fatal(err)
	}
	// 审计：个人档事件不含密钥。
	var leaked int
	if err := sysDB.NewRaw(`SELECT count(*) FROM webapi_audit_events WHERE action LIKE 'model.%' AND detail_json LIKE '%synthetic%'`).Scan(t.Context(), &leaked); err != nil || leaked != 0 {
		t.Fatalf("审计含密钥 %d %v", leaked, err)
	}
	// 库里只有密文。
	var plain int
	if err := sysDB.NewRaw(`SELECT count(*) FROM webapi_model_profiles WHERE api_key_cipher LIKE '%synthetic%' OR api_key_cipher = ''`).Scan(t.Context(), &plain); err != nil || plain != 0 {
		t.Fatalf("个人档密钥明文/空 %d %v", plain, err)
	}

	// 8. Hub 重启：alice 的旧会话在其节点按需恢复后继续走 alice 当前档。
	stop()
	// 重启用正式模式（--model-node，不带验收端点）重开同一 state-dir 与数据库：正式模式下个人档可指向任意地址，
	// 这里仍是本机模拟端点。验收模式每次启动要求新 state-dir，不适合测“重启恢复”。
	opts.modelEndpoint = ""
	addr, _ = p6cHub(t, opts)
	base = "http://" + addr
	alice = p6cLogin(t, base, "alice", "alice-pass-123")
	if got := nodeOf(alice, "alice-model-b"); got != aliceNode {
		t.Fatalf("重启后节点 %s，期望 %s", got, aliceNode)
	}
	aliceWire = alice.dial(addr)
	if text, _ := p6cRun(t, aliceWire, "p6c-alice-chat", aliceNode, "alice-t3", false); !strings.Contains(text, "alice-model-b") {
		t.Fatalf("重启后旧会话 = %q", text)
	}
}

// cyber.yaml 导入（§13.7）：旧单用户预览的全局模型配置导入为平台默认档（开关默认关闭）+ 首个管理员的个人档（当前档一致、
// 节点沿用旧 ID），原文件改名，再次启动不重复（幂等）；还没有管理员时推迟到首个管理员出现。
func TestP6CLegacyModelImport(t *testing.T) {
	t.Cleanup(auth.SetHashParamsForTest(auth.Argon2Params{Memory: 64, Time: 1, Threads: 1}))
	for _, withAdmin := range []bool{true, false} {
		t.Run(fmt.Sprintf("admin=%v", withAdmin), func(t *testing.T) {
			opts, _ := testOptions(t)
			opts.modelNode = true
			if err := os.MkdirAll(filepath.Join(opts.stateDir, "model-config"), 0700); err != nil {
				t.Fatal(err)
			}
			store := newModelConfigStore(opts.stateDir)
			prepared, err := store.PrepareDistributeConfig(t.Context(), modelTestConfig("http://127.0.0.1:1/not-running/v1", "legacy-synthetic-key"))
			if err != nil {
				t.Fatal(err)
			}
			if err := store.CommitDistributeConfig(t.Context(), prepared); err != nil {
				t.Fatal(err)
			}
			dbFile := writeDatabaseURLFile(t, opts.database)
			addAdmin := func() {
				cliStdin = strings.NewReader("admin-pass-123\n")
				defer func() { cliStdin = nil }()
				if err := run(t.Context(), []string{"user", "add", "--admin", "--username", "root", "--password-stdin", "--database-url-file", dbFile}, io.Discard); err != nil {
					t.Fatal(err)
				}
			}
			if withAdmin {
				addAdmin()
			}
			_, stop := p6cHub(t, opts)
			stop()
			legacy := filepath.Join(opts.stateDir, "model-config", "cyber.yaml")
			if _, err := os.Stat(legacy); !os.IsNotExist(err) {
				t.Fatal("旧 cyber.yaml 未改名")
			}
			if _, err := os.Stat(legacy + ".imported"); err != nil {
				t.Fatal(err)
			}
			if !withAdmin {
				addAdmin()
				_, stop = p6cHub(t, opts)
				stop()
			}
			sysDB := openSystemDB(t, opts.database.DSN())
			var platformAllow bool
			var llm string
			if err := sysDB.NewRaw(`SELECT allow_users, llm_json FROM webapi_platform_model`).Scan(t.Context(), &platformAllow, &llm); err != nil {
				t.Fatal(err)
			}
			if platformAllow || !strings.Contains(llm, "h4a-config-a") || strings.Contains(llm, "legacy-synthetic-key") {
				t.Fatalf("平台默认档 allow=%v llm=%s", platformAllow, llm)
			}
			var profiles int
			var activeModel, nodeID string
			if err := sysDB.NewRaw(`SELECT (SELECT count(*) FROM webapi_model_profiles), p.model, m.node_id FROM webapi_user_models m JOIN webapi_model_profiles p ON p.id = m.active_profile_id`).Scan(t.Context(), &profiles, &activeModel, &nodeID); err != nil {
				t.Fatal(err)
			}
			if profiles != 2 || activeModel != "h4a-config-a" || nodeID != "wscyber-model-node" {
				t.Fatalf("首个管理员个人档 %d 当前 %s 节点 %s", profiles, activeModel, nodeID)
			}
			// 幂等：再起一次不重复复制。
			_, stop = p6cHub(t, opts)
			stop()
			if err := sysDB.NewRaw(`SELECT count(*) FROM webapi_model_profiles`).Scan(t.Context(), &profiles); err != nil || profiles != 2 {
				t.Fatalf("再次启动后个人档 %d %v", profiles, err)
			}
		})
	}
}
