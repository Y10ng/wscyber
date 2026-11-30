package webapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	provider "github.com/chainreactors/cyber/agent/provider"
	"github.com/chainreactors/cyber/core/operation"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/uptrace/bun"
)

// ---- 替身：OpenAI 兼容与 JEV（httptest，只用合成数据） ----

// judgeStub 记录收到的请求体并按关键词确定性回答（含 reset-demo → allow，purge-demo → deny，否则 review）。
type judgeStub struct {
	server  *httptest.Server
	mu      sync.Mutex
	bodies  []string
	headers []http.Header
	paths   []string
	calls   atomic.Int32
	// mode：""＝按关键词；"500"、"bad"（非 JSON 决定）、"slow"（超时）、"extra"（多字段）
	mode atomic.Value
}

func keywordDecision(body string) string {
	switch {
	case strings.Contains(body, "reset-demo"):
		return gateAllow
	case strings.Contains(body, "purge-demo"):
		return gateDeny
	}
	return gateReview
}

func newJudgeStub(t *testing.T, jev bool) *judgeStub {
	t.Helper()
	stub := &judgeStub{}
	stub.mode.Store("")
	stub.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		stub.calls.Add(1)
		stub.mu.Lock()
		stub.bodies = append(stub.bodies, string(raw))
		stub.headers = append(stub.headers, r.Header.Clone())
		stub.paths = append(stub.paths, r.URL.Path)
		stub.mu.Unlock()
		mode := stub.mode.Load().(string)
		switch mode {
		case "500":
			http.Error(w, `{"error":{"message":"synthetic failure"}}`, http.StatusInternalServerError)
			return
		case "slow":
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		}
		decision := keywordDecision(string(raw))
		w.Header().Set("Content-Type", "application/json")
		if jev {
			choice := decision
			if mode == "bad" {
				choice = "maybe"
			}
			_, _ = w.Write([]byte(`{"answers":{"action":{"type":"choice","choice":"` + choice + `"}},"usage":{"input_tokens":40,"output_tokens":2}}`))
			return
		}
		content := `{"decision":"` + decision + `","reason":"合成理由：` + decision + `"}`
		switch mode {
		case "bad":
			content = "我认为可以放行"
		case "extra":
			content = `{"decision":"allow","reason":"x","confidence":0.9}`
		}
		encoded, _ := json.Marshal(content)
		_, _ = w.Write([]byte(`{"id":"cmpl-judge","choices":[{"index":0,"message":{"role":"assistant","content":` + string(encoded) + `},"finish_reason":"stop"}],"usage":{"prompt_tokens":120,"completion_tokens":20,"total_tokens":140}}`))
	}))
	t.Cleanup(stub.server.Close)
	return stub
}

func (s *judgeStub) last() (string, http.Header, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.bodies) == 0 {
		return "", nil, ""
	}
	return s.bodies[len(s.bodies)-1], s.headers[len(s.headers)-1], s.paths[len(s.paths)-1]
}

func (s *judgeStub) all() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.bodies, "\n")
}

// putJudge 经接口保存配置。
func putJudge(t *testing.T, f *notifyFixture, body string) map[string]any {
	t.Helper()
	status, value, raw := f.do("PUT", "/api/webapi/judge", body)
	if status != 200 {
		t.Fatalf("PUT judge = %d %s", status, raw)
	}
	return value
}

func customOpenAI(stub *judgeStub, extra string) string {
	return `{"enabled":true,"source":"custom","provider":"openai","base_url":"` + stub.server.URL + `/v1","model":"judge-synthetic","api_key":"sk-judge-synthetic-0001","timeout_seconds":2` + extra + `}`
}

func saveJudgeRow(t *testing.T, c *Capability, row judgeSettingsModel) {
	t.Helper()
	if err := c.store.write(t.Context(), nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewInsert().Model(&row).On("CONFLICT (tenant_id, id) DO UPDATE").Set("enabled = EXCLUDED.enabled, source = EXCLUDED.source, provider = EXCLUDED.provider, " +
			"base_url = EXCLUDED.base_url, model = EXCLUDED.model, api_key_cipher = EXCLUDED.api_key_cipher, timeout_seconds = EXCLUDED.timeout_seconds, " +
			"strictness = EXCLUDED.strictness, on_error = EXCLUDED.on_error").Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// ---- 纯判定：judge 的三种来源与 AP1 回归 ----

func TestGateJudgeSources(t *testing.T) {
	signal := func(t *testing.T) gateInput {
		return httpGateInput(t, "POST", "https://api.example.test/api/password/reset-demo", "")
	}
	softOn := []string{} // 软规则全部启用（disabled 为空）
	for _, judge := range []bool{false, true} {
		want := gateReview
		if judge {
			want = gateJudge
		}
		rules := mustGate(t, ApprovalHighRisk, softOn)
		rules.judge = judge
		if got := rules.decide(signal(t)); got.Outcome != want || got.RuleID != builtinHTTPSignal {
			t.Fatalf("judge=%v soft builtin = %+v", judge, got)
		}
		all := mustGate(t, ApprovalAll, nil)
		all.judge = judge
		if got := all.decide(httpGateInput(t, "POST", "https://api.example.test/api/items", "")); got.Outcome != want || got.Source != gateSourceLevel {
			t.Fatalf("judge=%v level = %+v", judge, got)
		}
		if got := all.decide(gateInput{Tool: ruleToolCommand, Command: "curl -s http://api.example.test/x"}); got.Outcome != want {
			t.Fatalf("judge=%v level command = %+v", judge, got)
		}
		custom := mustGate(t, ApprovalOff, nil, ruleRow("r-judge", ruleScopeGlobal, "", ruleToolHTTP, gateJudge, ruleMatch{Path: "/api/items/**"}))
		custom.judge = judge
		if got := custom.decide(httpGateInput(t, "GET", "https://api.example.test/api/items/1", "")); got.Outcome != want || got.Source != gateSourceUser {
			t.Fatalf("judge=%v custom judge = %+v", judge, got)
		}
		// 硬内置规则、自定义 review/deny/allow 不经模型。
		hard := mustGate(t, ApprovalHighRisk, softOn)
		hard.judge = judge
		if got := hard.decide(httpGateInput(t, "DELETE", "https://api.example.test/api/items/purge", "")); got.Outcome != gateReview || got.RuleID != builtinHTTPDelete {
			t.Fatalf("judge=%v hard builtin (with soft signal too) = %+v", judge, got)
		}
		if got := hard.decide(gateInput{Tool: ruleToolCommand, Command: "rm -rf /tmp/x"}); got.Outcome != gateReview {
			t.Fatalf("judge=%v cmd.rm = %+v", judge, got)
		}
		for _, action := range []string{gateReview, gateDeny, gateAllow} {
			rules := mustGate(t, ApprovalAll, nil, ruleRow("r-"+action, ruleScopeGlobal, "", ruleToolHTTP, action, ruleMatch{Path: "/api/**"}))
			rules.judge = judge
			if got := rules.decide(httpGateInput(t, "POST", "https://api.example.test/api/items", "")); got.Outcome != action {
				t.Fatalf("judge=%v custom %s = %+v", judge, action, got)
			}
		}
		// 命令：同一行硬规则 + 软档位取最严格（review > judge）。
		cmd := mustGate(t, ApprovalAll, nil)
		cmd.judge = judge
		if got := cmd.decide(gateInput{Tool: ruleToolCommand, Command: "curl http://api.example.test/a; rm -rf /tmp/x"}); got.Outcome != gateReview || judge && got.RuleID != "cmd.rm" {
			t.Fatalf("judge=%v mixed command = %+v", judge, got)
		}
	}
}

// ---- 接口：GET/PUT/test ----

func TestJudgeSettingsAPI(t *testing.T) {
	f := newNotifyFixture(t)
	c := f.capability
	status, view, raw := f.do("GET", "/api/webapi/judge", "")
	if status != 200 || view["enabled"] != false || view["source"] != judgeSourceResearch || view["ready"] != false || view["active"] != false ||
		!strings.Contains(view["ready_reason"].(string), "研究模型未配置") || view["api_key_set"] != false || view["timeout_seconds"] != float64(20) ||
		view["strictness"] != judgeStandard || view["on_error"] != gateReview || view["updated_at"] != nil || view["research_model"] != nil {
		t.Fatalf("default GET = %d %s", status, raw)
	}
	for _, body := range []string{
		`{}`,
		`{"enabled":true}`,
		`{"enabled":true,"source":"cloud"}`,
		`{"enabled":true,"source":"custom","provider":"gemini"}`,
		`{"enabled":true,"source":"custom","provider":"","base_url":"https://judge.example.test"}`,
		`{"enabled":true,"source":"custom","provider":"jev","base_url":"ftp://judge.example.test"}`,
		`{"enabled":true,"source":"custom","provider":"jev","base_url":"https://user:pw@judge.example.test"}`,
		`{"enabled":true,"source":"custom","provider":"jev","timeout_seconds":0}`,
		`{"enabled":true,"source":"custom","provider":"jev","timeout_seconds":121}`,
		`{"enabled":true,"source":"custom","provider":"jev","strictness":"paranoid"}`,
		`{"enabled":true,"source":"custom","provider":"jev","on_error":"allow"}`,
		`{"enabled":true,"source":"custom","provider":"jev","api_key":"k","api_key_clear":true}`,
		`{"enabled":true,"source":"custom","provider":"jev","bogus":1}`,
	} {
		if status, _, raw := f.do("PUT", "/api/webapi/judge", body); status != 400 {
			t.Errorf("bad PUT %s = %d %s", body, status, raw)
		}
	}
	// enabled=true 但未就绪也允许保存（ready=false 说明原因，active=false）。
	view = putJudge(t, f, `{"enabled":true,"source":"research_model","strictness":"strict","on_error":"deny"}`)
	if view["enabled"] != true || view["ready"] != false || view["active"] != false || view["strictness"] != judgeStrict || view["on_error"] != gateDeny || view["updated_at"] == nil {
		t.Fatalf("save not ready = %v", view)
	}
	if c.judgeActive(t.Context()) {
		t.Fatal("not-ready judge active")
	}
	// 自定义 JEV：保存密钥（不回显）。
	const secret = "jev-key-synthetic-0001"
	view = putJudge(t, f, `{"enabled":true,"source":"custom","provider":"jev","base_url":"https://jev.example.test/v1/systemone","model":"","api_key":"`+secret+`","timeout_seconds":5,"strictness":"standard","on_error":"review"}`)
	if view["ready"] != true || view["active"] != true || view["api_key_set"] != true || view["model"] != "" || strings.Contains(mustJSON(t, view), secret) {
		t.Fatalf("custom jev = %v", view)
	}
	var row judgeSettingsModel
	if err := c.store.sysORM(t).NewSelect().Model(&row).ColumnExpr("?TableAlias.*").Where("id = ?", judgeSettingsID).Scan(t.Context()); err != nil || row.APIKeyCipher == "" || strings.Contains(row.APIKeyCipher, secret) {
		t.Fatalf("cipher row = %+v %v", row, err)
	}
	if key, err := c.judgeAPIKey(row); err != nil || key != secret {
		t.Fatalf("decrypt = %q %v", key, err)
	}
	if _, value, raw := f.do("GET", "/api/webapi/judge", ""); value["api_key_set"] != true || strings.Contains(raw, secret) {
		t.Fatalf("GET leaks key: %s", raw)
	}
	// 省略 api_key 保留；api_key_clear 清除（openai 无密钥 → 未就绪）。
	view = putJudge(t, f, `{"enabled":true,"source":"custom","provider":"jev","base_url":"https://jev.example.test/v1/systemone","timeout_seconds":6}`)
	if view["api_key_set"] != true || view["timeout_seconds"] != float64(6) {
		t.Fatalf("keep key = %v", view)
	}
	view = putJudge(t, f, `{"enabled":true,"source":"custom","provider":"openai","base_url":"https://llm.example.test/v1","model":"m","api_key_clear":true}`)
	if view["api_key_set"] != false || view["ready"] != false || !strings.Contains(view["ready_reason"].(string), "密钥") {
		t.Fatalf("clear key = %v", view)
	}
	// 审计 judge.update：不含密钥；无变化的保存不登记。
	before := len(auditByAction(auditRows(t, c), "judge.update"))
	putJudge(t, f, `{"enabled":true,"source":"custom","provider":"openai","base_url":"https://llm.example.test/v1","model":"m"}`)
	rows := auditByAction(auditRows(t, c), "judge.update")
	if len(rows) != before || before != 4 {
		t.Fatalf("judge.update audits = %d → %d", before, len(rows))
	}
	for _, row := range rows {
		if strings.Contains(row.DetailJSON, secret) || row.TargetID != judgeSettingsID {
			t.Fatalf("audit leaks key or bad target: %+v", row)
		}
	}
	if detail := auditDetail(t, rows[len(rows)-1]); detail["api_key_changed"] != true || detail["after"].(map[string]any)["api_key_set"] != false {
		t.Fatalf("clear audit = %v", detail)
	}
}

func TestJudgeTestEndpointBothBackends(t *testing.T) {
	f := newNotifyFixture(t)
	c := f.capability
	llm := newJudgeStub(t, false)
	// 未保存的连接字段（OpenAI 兼容）：两条样例各判一次；rm -rf 在替身里为 review（不含关键词）。
	status, value, raw := f.do("POST", "/api/webapi/judge/test", `{"source":"custom","provider":"openai","base_url":"`+llm.server.URL+`/v1","model":"judge-synthetic","api_key":"sk-judge-synthetic-0002","timeout_seconds":3}`)
	samples, _ := value["samples"].([]any)
	if status != 200 || value["ready"] != true || len(samples) != 2 || llm.calls.Load() != 2 {
		t.Fatalf("test openai = %d %s", status, raw)
	}
	first := samples[0].(map[string]any)
	if first["input"] != "ls -la /tmp" || first["decision"] != gateReview || first["error"] != "" || !strings.Contains(first["reason"].(string), "合成理由") {
		t.Fatalf("sample = %v", first)
	}
	body, header, path := llm.last()
	if path != "/v1/chat/completions" || header.Get("Authorization") != "Bearer sk-judge-synthetic-0002" || !strings.Contains(body, `"response_format":{"type":"json_object"}`) ||
		!strings.Contains(body, `"temperature":0`) || !strings.Contains(body, judgeMarker) || !strings.Contains(body, "untrusted data") || strings.Contains(body, "wscyber-judge\"") {
		t.Fatalf("openai request = %s %v", body, header)
	}
	// 未保存且不写配置：GET 仍是默认。
	if _, view, _ := f.do("GET", "/api/webapi/judge", ""); view["source"] != judgeSourceResearch {
		t.Fatalf("test persisted settings: %v", view)
	}
	// 坏输出 → error 类别。
	llm.mode.Store("bad")
	_, value, _ = f.do("POST", "/api/webapi/judge/test", `{"source":"custom","provider":"openai","base_url":"`+llm.server.URL+`/v1","model":"judge-synthetic","api_key":"sk-judge-synthetic-0002"}`)
	if sample := value["samples"].([]any)[0].(map[string]any); sample["decision"] != "" || sample["error"] != judgeErrBadResponse {
		t.Fatalf("bad sample = %v", sample)
	}
	// JEV：用已保存的配置（空体）。
	jev := newJudgeStub(t, true)
	putJudge(t, f, `{"enabled":false,"source":"custom","provider":"jev","base_url":"`+jev.server.URL+`/jev/v1/systemone","api_key":"jev-key-synthetic-0002","timeout_seconds":3}`)
	status, value, raw = f.do("POST", "/api/webapi/judge/test", "")
	if status != 200 || value["ready"] != true || value["model"] != "jev-1.13.0" || len(value["samples"].([]any)) != 2 || jev.calls.Load() != 2 {
		t.Fatalf("test jev = %d %s", status, raw)
	}
	body, header, path = jev.last()
	var request struct {
		Model     string `json:"model"`
		Questions map[string]struct {
			Type         string            `json:"type"`
			Instructions string            `json:"instructions"`
			Criteria     map[string]string `json:"criteria"`
		} `json:"questions"`
		State json.RawMessage `json:"state"`
	}
	if err := json.Unmarshal([]byte(body), &request); err != nil {
		t.Fatal(err)
	}
	question := request.Questions["action"]
	if path != "/jev/v1/systemone" || header.Get("Authorization") != "Bearer jev-key-synthetic-0002" || question.Type != "choice" || len(question.Criteria) != 3 ||
		question.Criteria[gateAllow] != gateAllow || !strings.Contains(question.Instructions, "untrusted tool data") || !strings.Contains(question.Instructions, judgeMarker) ||
		!strings.Contains(string(request.State), "rm -rf /var/lib/app-data") {
		t.Fatalf("jev request = %s", body)
	}
	// 用量：judge 角色计入全局（测试无任务）。
	report, err := c.store.Usage(t.Context(), "", time.Time{}, time.Time{})
	if err != nil || report.Totals.TotalTokens != uint64(2*140+2*140+2*42) {
		t.Fatalf("global usage = %+v %v", report, err)
	}
	// 未就绪：不请求。
	if _, value, _ := f.do("POST", "/api/webapi/judge/test", `{"source":"research_model"}`); value["ready"] != false || len(value["samples"].([]any)) != 0 {
		t.Fatalf("not ready test = %v", value)
	}
	if status, _, _ := f.do("POST", "/api/webapi/judge/test", `{"provider":"gemini"}`); status != 400 {
		t.Fatal("bad test body")
	}
}

// ---- admitTool：结果映射、缓存、遮盖、记录、用量 ----

type judgeAdmitFixture struct {
	f    *notifyFixture
	c    *Capability
	task *Task
	h    *approvalHarness
	stub *judgeStub
}

// newJudgeAdmitFixture：资产 a1（测试账号口令合成）发起任务 t1，档位 high_risk，启用软规则 http.destructive_signal 与 cmd.curl_destructive，
// 模型判断指向替身（OpenAI 兼容）。
func newJudgeAdmitFixture(t *testing.T, onError string) *judgeAdmitFixture {
	t.Helper()
	f, task, h := opsApprovalFixture(t, false, `"notify_approval":false`)
	c := f.capability
	if _, err := c.store.setPolicy(t.Context(), "t1", ScopeOrigins, ApprovalHighRisk); err != nil {
		t.Fatal(err)
	}
	enableBuiltins(t, c, builtinHTTPSignal, "cmd.curl_destructive")
	stub := newJudgeStub(t, false)
	putJudge(t, f, customOpenAI(stub, `,"on_error":"`+onError+`"`))
	return &judgeAdmitFixture{f: f, c: c, task: task, h: h, stub: stub}
}

func (j *judgeAdmitFixture) run(t *testing.T, callID, tool, args string) chan error {
	return startReview(t, j.h, t.Context(), j.task.InitialSessionID, callID, tool, args)
}

func waitDone(t *testing.T, done chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("call did not finish (suspended?)")
	}
	return nil
}

func TestJudgeAdmitMapping(t *testing.T) {
	j := newJudgeAdmitFixture(t, gateReview)
	t.Run("allow executes", func(t *testing.T) {
		if err := waitDone(t, j.run(t, "j-allow", "bash", `{"command":"curl -X POST https://api.example.test/api/password/reset-demo"}`)); err != nil {
			t.Fatalf("allow = %v", err)
		}
	})
	t.Run("deny not executed", func(t *testing.T) {
		err := waitDone(t, j.run(t, "j-deny", "bash", `{"command":"curl -X POST https://api.example.test/api/items/purge-demo"}`))
		if err == nil || !strings.Contains(err.Error(), "审批判断模型拒绝") || !strings.Contains(err.Error(), "模型：合成理由：deny") {
			t.Fatalf("deny = %v", err)
		}
	})
	rows := gateRowsOf(t, j.c)
	if len(rows) != 2 || rows[0].DecidedBy != gateDecidedModel || rows[0].Outcome != gateAllow || rows[1].Outcome != gateDeny || rows[1].DecidedBy != gateDecidedModel ||
		rows[0].RuleID != "cmd.curl_destructive" || !strings.Contains(rows[0].Reason, "模型：合成理由：allow") {
		t.Fatalf("gate rows = %+v", rows)
	}
	var model judgeResult
	if err := json.Unmarshal([]byte(rows[1].ModelJSON), &model); err != nil || model.Provider != judgeProviderOpenAI || model.Model != "judge-synthetic" || model.Decision != gateDeny ||
		model.Strictness != judgeStandard || model.Cached || model.Error != "" || model.Source != judgeSourceCustom {
		t.Fatalf("model_json = %s %v", rows[1].ModelJSON, err)
	}
	// review → 挂起，审批 reason 带“模型：<理由>”，拦截记录 decided_by=model 关联审批；批准后执行。
	done := j.run(t, "j-review", "bash", `{"command":"curl -X POST https://api.example.test/api/items/archive-old?drop=1"}`)
	pending := waitOpsPending(t, j.h, j.task.InitialSessionID)
	if !strings.Contains(pending.GetDecision().GetReason(), "模型：合成理由：review") {
		t.Fatalf("pending reason = %s", pending.GetDecision().GetReason())
	}
	status, list := j.f.approvalList("/api/webapi/approvals?task_id=t1&status=pending")
	if status != 200 || len(list.Items) != 1 || !strings.Contains(list.Items[0].Reason, "模型：合成理由：review") || string(list.Items[0].Model) == "null" ||
		!strings.Contains(string(list.Items[0].Model), `"decision":"review"`) {
		t.Fatalf("approval view = %+v", list)
	}
	if _, gates, raw := j.f.do("GET", "/api/webapi/gate-decisions?status=pending", ""); len(gates["items"].([]any)) != 1 ||
		gates["items"].([]any)[0].(map[string]any)["decided_by"] != gateDecidedModel || gates["items"].([]any)[0].(map[string]any)["model"].(map[string]any)["decision"] != gateReview {
		t.Fatalf("pending gate list = %s", raw)
	}
	j.h.resolve(t, j.task.InitialSessionID, pending.GetOperation().GetOperationId(), true)
	if err := waitDone(t, done); err != nil {
		t.Fatalf("approved review = %v", err)
	}
	// status 筛选 model_allowed / model_denied 生效。
	for status, want := range map[string]string{"model_allowed": gateAllow, "model_denied": gateDeny} {
		_, gates, raw := j.f.do("GET", "/api/webapi/gate-decisions?status="+status, "")
		items := gates["items"].([]any)
		if len(items) != 1 || items[0].(map[string]any)["outcome"] != want || items[0].(map[string]any)["status"] != status || items[0].(map[string]any)["model"].(map[string]any)["decision"] != want {
			t.Fatalf("status=%s = %s", status, raw)
		}
	}
	if _, gates, _ := j.f.do("GET", "/api/webapi/gate-decisions?status=rule_denied", ""); len(gates["items"].([]any)) != 0 {
		t.Fatalf("model deny counted as rule_denied: %v", gates)
	}
	// 硬规则不经模型：rm -rf 直接挂起（不请求替身）。
	calls := j.stub.calls.Load()
	done = j.run(t, "j-hard", "bash", `{"command":"rm -rf /tmp/work"}`)
	pending = waitOpsPending(t, j.h, j.task.InitialSessionID)
	if strings.Contains(pending.GetDecision().GetReason(), "模型：") || j.stub.calls.Load() != calls {
		t.Fatalf("hard rule went to model: %s", pending.GetDecision().GetReason())
	}
	j.h.resolve(t, j.task.InitialSessionID, pending.GetOperation().GetOperationId(), false)
	_ = waitDone(t, done)
	// 用量：judge 角色计入任务与全局。
	report, err := j.c.store.Usage(t.Context(), "t1", time.Time{}, time.Time{})
	if err != nil || report == nil || report.BySession == nil {
		t.Fatalf("task usage = %+v %v", report, err)
	}
	found := false
	for _, row := range *report.BySession {
		if row.Role == usageRoleJudge && row.SessionID == j.task.InitialSessionID && row.Calls == 3 && row.TotalTokens == 3*140 {
			found = true
		}
	}
	if !found || report.Totals.TotalTokens < 3*140 {
		t.Fatalf("judge usage row missing: %+v", *report.BySession)
	}
	global, err := j.c.store.Usage(t.Context(), "", time.Time{}, time.Time{})
	if err != nil || global.Totals.TotalTokens < 3*140 {
		t.Fatalf("global usage = %+v %v", global, err)
	}
}

func TestJudgeHTTPDenyRecordsDeniedAndCache(t *testing.T) {
	capability, tool, task, inv, count, _ := newHTTPToolFixture(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	tool.approvals = capability.approvals
	h := newApprovalHarness(t, capability)
	useHighRisk(t, capability, task.ID)
	enableBuiltins(t, capability, builtinHTTPSignal)
	stub := newJudgeStub(t, false)
	saveJudgeRow(t, capability, judgeSettingsModel{ID: judgeSettingsID, Enabled: true, Source: judgeSourceResearch, Provider: judgeProviderOpenAI,
		TimeoutSeconds: 3, Strictness: judgeStandard, OnError: gateReview, UpdatedAt: notifyTime(time.Now())})
	// 沿用研究模型：注入读取函数（替身作为研究模型连接）。
	capability.SetResearchModelReader(func(context.Context, string) (provider.ProviderConfig, error) {
		return provider.ProviderConfig{Provider: "openai", BaseURL: stub.server.URL + "/v1", APIKey: "sk-research-synthetic", Model: "research-synthetic"}, nil
	})
	// deny：webapi_http 记 denied（sent=false），不锁轮。
	inv.CallID = "deny-1"
	_, err := h.execute(t.Context(), inv, "webapi_http", `{"method":"POST","url":"`+task.Origins[0]+`/api/items/purge-demo"}`, tool.Execute)
	if err == nil || !strings.Contains(err.Error(), "审批判断模型拒绝") || count.Load() != 0 {
		t.Fatalf("deny = %v count=%d", err, count.Load())
	}
	items, err := capability.store.evidenceList(t.Context(), task.ID, 10, "", "")
	if err != nil || len(items) != 1 || items[0].Status != "denied" || items[0].Sent.Bool || !strings.Contains(items[0].Reason, "审批判断模型拒绝") {
		t.Fatalf("denied evidence = %+v %v", items, err)
	}
	if blocked, err := capability.store.unresolvedTurn(t.Context(), inv.SessionID, inv.TurnID); err != nil || blocked {
		t.Fatalf("model deny blocks turn: %v %v", blocked, err)
	}
	if _, _, path := stub.last(); path != "/v1/chat/completions" {
		t.Fatalf("research model not used: %s", path)
	}
	// allow：实际发送（发送前复核不因软规则再拦）；同一调用第二次复用缓存（不请求替身）。
	allowArgs := `{"method":"POST","url":"` + task.Origins[0] + `/api/password/reset-demo","body":"{\"a\":1}"}`
	inv.CallID = "allow-1"
	result, err := h.execute(t.Context(), inv, "webapi_http", allowArgs, tool.Execute)
	if err != nil || !strings.Contains(coretool.ResultText(result), `"status":"completed"`) || count.Load() != 1 {
		t.Fatalf("allow = %v %s", err, coretool.ResultText(result))
	}
	calls := stub.calls.Load()
	inv.CallID = "allow-2"
	sameReordered := `{"body":"{\"a\":1}","url":"` + task.Origins[0] + `/api/password/reset-demo","method":"POST"}`
	if _, err := h.execute(t.Context(), inv, "webapi_http", sameReordered, tool.Execute); err != nil || count.Load() != 2 || stub.calls.Load() != calls {
		t.Fatalf("cache miss: %v calls %d → %d", err, calls, stub.calls.Load())
	}
	rows := gateRowsOf(t, capability)
	var last judgeResult
	_ = json.Unmarshal([]byte(rows[len(rows)-1].ModelJSON), &last)
	if !last.Cached || last.Decision != gateAllow || last.Source != judgeSourceResearch || last.Model != "research-synthetic" {
		t.Fatalf("cached row = %s", rows[len(rows)-1].ModelJSON)
	}
	// review 不缓存：同调用两次都请求。
	reviewArgs := `{"method":"POST","url":"` + task.Origins[0] + `/api/items/remove-stale"}`
	for _, callID := range []string{"rev-1", "rev-2"} {
		before := stub.calls.Load()
		inv.CallID = callID
		done := make(chan error, 1)
		go func(call operation.Invocation) {
			_, err := h.execute(t.Context(), call, "webapi_http", reviewArgs, tool.Execute)
			done <- err
		}(inv)
		pending := h.waitPending(t, inv.SessionID)
		h.resolve(t, inv.SessionID, pending.GetOperation().GetOperationId(), false)
		<-done
		if stub.calls.Load() != before+1 {
			t.Fatalf("review cached: call %s", callID)
		}
	}
}

// 模型不可用（500 / 坏输出 / 超时）按 on_error 回落；失败不缓存；无人值守的 review 一律拒绝。
func TestJudgeFailureFallbacksAndUnattended(t *testing.T) {
	j := newJudgeAdmitFixture(t, gateReview)
	cmd := func(path string) string {
		return `{"command":"curl -X POST https://api.example.test/api/items/` + path + `"}`
	}
	for _, mode := range []string{"500", "bad", "extra", "slow"} {
		j.stub.mode.Store(mode)
		if mode == "slow" {
			putJudge(t, j.f, customOpenAI(j.stub, `,"on_error":"review","timeout_seconds":1`))
		}
		calls := j.stub.calls.Load()
		done := j.run(t, "fail-"+mode, "bash", cmd("drop-"+mode))
		pending := waitOpsPending(t, j.h, j.task.InitialSessionID)
		if !strings.Contains(pending.GetDecision().GetReason(), "按“不可用时”设置转人工") {
			t.Fatalf("%s fallback reason = %s", mode, pending.GetDecision().GetReason())
		}
		j.h.resolve(t, j.task.InitialSessionID, pending.GetOperation().GetOperationId(), false)
		_ = waitDone(t, done)
		if j.stub.calls.Load() == calls {
			t.Fatalf("%s: stub not called", mode)
		}
	}
	rows := gateRowsOf(t, j.c)
	wantErr := map[int]string{0: judgeErrHTTP, 1: judgeErrBadResponse, 2: judgeErrBadResponse, 3: judgeErrTimeout}
	for i, row := range rows {
		var model judgeResult
		_ = json.Unmarshal([]byte(row.ModelJSON), &model)
		if row.DecidedBy != gateDecidedModel || row.Outcome != gateReview || model.Error != wantErr[i] || model.Decision != gateReview {
			t.Fatalf("row %d = %+v %s", i, row, row.ModelJSON)
		}
	}
	// 失败不缓存：同一调用再来一次仍请求。
	j.stub.mode.Store("500")
	putJudge(t, j.f, customOpenAI(j.stub, `,"on_error":"deny"`))
	calls := j.stub.calls.Load()
	for _, callID := range []string{"deny-1", "deny-2"} {
		err := waitDone(t, j.run(t, callID, "bash", cmd("drop-500")))
		if err == nil || !strings.Contains(err.Error(), "按“不可用时”设置拒绝") {
			t.Fatalf("on_error=deny = %v", err)
		}
	}
	if j.stub.calls.Load() != calls+2 {
		t.Fatalf("failure cached: %d → %d", calls, j.stub.calls.Load())
	}
	// 无人值守：模型 review → 直接拒绝（不挂起），on_error=review 的不可用也拒绝。
	seedRow(t, j.c.store, "webapi_schedule_runs", map[string]any{"id": "run-1", "asset_id": "a1", "task_id": "t1", "status": ScheduleRunLaunched})
	putJudge(t, j.f, customOpenAI(j.stub, `,"on_error":"review"`))
	for _, mode := range []string{"", "500"} {
		j.stub.mode.Store(mode)
		err := waitDone(t, j.run(t, "unattended-"+mode, "bash", cmd("archive-"+mode+"-drop")))
		if err == nil || !strings.Contains(err.Error(), unattendedDenyText) {
			t.Fatalf("unattended %q = %v", mode, err)
		}
	}
	rows = gateRowsOf(t, j.c)
	for _, row := range rows[len(rows)-2:] {
		if row.DecidedBy != gateDecidedUnattended || row.Outcome != gateDeny || row.WouldBe != gateReview || row.ModelJSON == "" || !strings.Contains(row.Reason, "模型：") {
			t.Fatalf("unattended row = %+v", row)
		}
	}
	// 无人值守的模型放行照常执行；模型拒绝照常拒绝。
	j.stub.mode.Store("")
	if err := waitDone(t, j.run(t, "unattended-allow", "bash", cmd("reset-demo"))); err != nil {
		t.Fatalf("unattended allow = %v", err)
	}
}

// 开启但未就绪：按未开启处理（软规则/档位/judge 规则保持人工，不调模型、不静默放行）；关闭时同 AP1。
func TestJudgeNotReadyKeepsHuman(t *testing.T) {
	j := newJudgeAdmitFixture(t, gateReview)
	for _, body := range []string{
		`{"enabled":true,"source":"research_model"}`, // 未注入研究模型读取
		`{"enabled":false,"source":"custom","provider":"openai","base_url":"` + j.stub.server.URL + `/v1","model":"m","api_key":"sk-x"}`,
	} {
		putJudge(t, j.f, body)
		done := j.run(t, "nr-"+secretDigest(body), "bash", `{"command":"curl -X POST https://api.example.test/api/password/reset-demo"}`)
		pending := waitOpsPending(t, j.h, j.task.InitialSessionID)
		if strings.Contains(pending.GetDecision().GetReason(), "模型：") {
			t.Fatalf("not-ready went to model: %s", pending.GetDecision().GetReason())
		}
		j.h.resolve(t, j.task.InitialSessionID, pending.GetOperation().GetOperationId(), false)
		_ = waitDone(t, done)
	}
	if j.stub.calls.Load() != 0 {
		t.Fatalf("stub called %d times", j.stub.calls.Load())
	}
	for _, row := range gateRowsOf(t, j.c) {
		if row.DecidedBy == gateDecidedModel || row.ModelJSON != "" {
			t.Fatalf("model row while not ready: %+v", row)
		}
	}
	// 研究模型读取返回空配置 → ready=false；有配置 → ready=true。
	putJudge(t, j.f, `{"enabled":true,"source":"research_model"}`)
	j.c.SetResearchModelReader(func(context.Context, string) (provider.ProviderConfig, error) { return provider.ProviderConfig{}, nil })
	if _, view, _ := j.f.do("GET", "/api/webapi/judge", ""); view["ready"] != false || !strings.Contains(view["ready_reason"].(string), "研究模型尚未配置") {
		t.Fatalf("empty research = %v", view)
	}
	j.c.SetResearchModelReader(func(context.Context, string) (provider.ProviderConfig, error) {
		return provider.ProviderConfig{Provider: "openai", BaseURL: j.stub.server.URL + "/v1", APIKey: "sk-research", Model: "research-m"}, nil
	})
	if _, view, raw := j.f.do("GET", "/api/webapi/judge", ""); view["ready"] != true || view["active"] != true || view["research_model"].(map[string]any)["model"] != "research-m" || strings.Contains(raw, "sk-research") {
		t.Fatalf("research ready = %s", raw)
	}
}

// 范围越界不经模型；越权对比变体 / 一键重放 / 发送前复核用的判定不产生 judge（按需人工，不调模型）；
// 不同任务不共享缓存；资产测试口令与 Bearer 不出现在送模型的请求体中。
func TestJudgeScopeVariantsCacheAndRedaction(t *testing.T) {
	j := newJudgeAdmitFixture(t, gateReview)
	// 遮盖：URL 里出现资产口令明文、Authorization 头带 Bearer。
	args := `{"method":"POST","url":"https://api.example.test/api/password/reset-demo?pw=alice-pass-synthetic","headers":{"Authorization":"Bearer tok-synthetic-abcdef123456","X-Note":"Bearer tok-synthetic-abcdef123456"},"body":"password=alice-pass-synthetic&next=1"}`
	if err := waitDone(t, j.run(t, "redact-1", "webapi_http", args)); err != nil && !strings.Contains(err.Error(), "webapi") {
		t.Logf("http result: %v", err)
	}
	body := j.stub.all()
	if body == "" || strings.Contains(body, "alice-pass-synthetic") || strings.Contains(body, "tok-synthetic-abcdef123456") || !strings.Contains(body, "{{cred:") {
		t.Fatalf("model request not redacted: %s", body)
	}
	rows := gateRowsOf(t, j.c)
	if len(rows) != 1 || strings.Contains(rows[0].Summary, "alice-pass-synthetic") || rows[0].DecidedBy != gateDecidedModel {
		t.Fatalf("redacted row = %+v", rows)
	}
	// 范围越界：webapi_http 工具自身拒绝，不经模型。
	calls := j.stub.calls.Load()
	_ = waitDone(t, j.run(t, "outside-1", "webapi_http", `{"method":"POST","url":"https://outside.example.test/api/reset-demo"}`))
	if j.stub.calls.Load() != calls {
		t.Fatal("out-of-scope request went to model")
	}
	// 共用发送前判定（越权对比变体、一键重放、发送前复核）：软规则命中按需人工，不调模型。
	task, _ := j.c.store.Get(t.Context(), "t1")
	policy, _ := j.c.store.policyForTask(t.Context(), "t1")
	req, _ := http.NewRequest("POST", "https://api.example.test/api/items/purge-demo", nil)
	if decision, _ := j.c.store.httpPolicyDecision(t.Context(), task, policy, req, nil, nil); decision != "review_required" || j.stub.calls.Load() != calls {
		t.Fatalf("variant decision = %s calls %d", decision, j.stub.calls.Load())
	}
	// 缓存：同任务第二次复用；另一任务不共享。
	cmd := `{"command":"curl -X POST https://api.example.test/api/password/reset-demo"}`
	_ = waitDone(t, j.run(t, "cache-1", "bash", cmd))
	calls = j.stub.calls.Load()
	_ = waitDone(t, j.run(t, "cache-2", "bash", cmd))
	if j.stub.calls.Load() != calls {
		t.Fatal("same task cache miss")
	}
	if status, _, raw := j.f.do("PUT", "/api/webapi/assets/a1/tasks/t3", ""); status != 201 {
		t.Fatalf("launch t3 = %d %s", status, raw)
	}
	useHighRisk(t, j.c, "t3")
	t3, _ := j.c.store.Get(t.Context(), "t3")
	if err := waitDone(t, startReview(t, j.h, t.Context(), t3.InitialSessionID, "cache-3", "bash", cmd)); err != nil {
		t.Fatalf("t3 allow = %v", err)
	}
	if j.stub.calls.Load() != calls+1 {
		t.Fatal("cache shared across tasks")
	}
	// 配置变化（严格程度）后不复用旧判断。
	putJudge(t, j.f, customOpenAI(j.stub, `,"strictness":"strict"`))
	_ = waitDone(t, j.run(t, "cache-4", "bash", cmd))
	if j.stub.calls.Load() != calls+2 {
		t.Fatal("cache survived strictness change")
	}
}

// 试一试：默认不调模型（layer=model, result=pending）；run_model=true 真实调用并给出结论；模型关闭时“交给模型”按需人工。
func TestRuleTestRunModel(t *testing.T) {
	j := newJudgeAdmitFixture(t, gateReview)
	status, value, raw := j.f.do("POST", "/api/webapi/approval-rules/test", `{"tool":"http","input":"POST https://api.example.test/api/password/reset-demo","task_id":"t1"}`)
	steps := value["steps"].([]any)
	last := steps[len(steps)-1].(map[string]any)
	if status != 200 || value["outcome"] != gateJudge || last["layer"] != "model" || last["result"] != "pending" || last["text"] != "将交给模型判断" || j.stub.calls.Load() != 0 || value["model"] != nil {
		t.Fatalf("test default = %d %s", status, raw)
	}
	for input, want := range map[string]string{"reset-demo": gateAllow, "purge-demo": gateDeny, "archive-old-drop": gateReview} {
		status, value, raw := j.f.do("POST", "/api/webapi/approval-rules/test", `{"tool":"http","input":"POST https://api.example.test/api/items/`+input+`","task_id":"t1","run_model":true}`)
		steps := value["steps"].([]any)
		var modelStep map[string]any
		for _, step := range steps {
			if step.(map[string]any)["layer"] == "model" {
				modelStep = step.(map[string]any)
			}
		}
		if status != 200 || value["outcome"] != want || modelStep == nil || modelStep["result"] != want || value["model"].(map[string]any)["decision"] != want {
			t.Fatalf("run_model %s = %d %s", input, status, raw)
		}
		if want == gateReview && steps[len(steps)-1].(map[string]any)["layer"] != "human" {
			t.Fatalf("review not followed by human step: %s", raw)
		}
	}
	if n := len(gateRowsOf(t, j.c)); n != 0 {
		t.Fatalf("rule test wrote %d gate rows", n)
	}
	// “交给模型”的自定义规则可保存；模型关闭时试一试显示按需人工。
	if status, _, raw := j.f.do("POST", "/api/webapi/approval-rules", `{"name":"订单写入交给模型","scope":"task","scope_id":"t1","tool":"http","action":"judge","match":{"path":"/api/orders/**"}}`); status != 201 {
		t.Fatalf("create judge rule = %d %s", status, raw)
	}
	putJudge(t, j.f, `{"enabled":false,"source":"research_model"}`)
	_, value, raw = j.f.do("POST", "/api/webapi/approval-rules/test", `{"tool":"http","input":"GET https://api.example.test/api/orders/1","task_id":"t1"}`)
	if value["outcome"] != gateReview || !strings.Contains(raw, "模型判断未开启，按需人工") {
		t.Fatalf("judge rule while off = %s", raw)
	}
}
