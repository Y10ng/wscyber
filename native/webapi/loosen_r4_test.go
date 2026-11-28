package webapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chainreactors/cyber/agent"
	agentprompt "github.com/chainreactors/cyber/agent/prompt"
	provider "github.com/chainreactors/cyber/agent/provider"
	aop "github.com/chainreactors/cyber/aop"
	"github.com/chainreactors/cyber/core/egress"
	"github.com/chainreactors/cyber/core/events"
	"github.com/chainreactors/cyber/core/extension"
	corehooks "github.com/chainreactors/cyber/core/hooks"
	"github.com/chainreactors/cyber/core/operation"
	coretool "github.com/chainreactors/cyber/core/tool"
	toolhooks "github.com/chainreactors/cyber/core/tool/hooks"
	"github.com/chainreactors/cyber/pkg/testutil/hosttest"
	terminaltool "github.com/chainreactors/cyber/tools/terminal"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
)

// B-R4 放宽与补信息的定向测试。全部为合成数据：临时库、127.0.0.1 替身目标、example.test 域名。

// ---- 1. 审批：动态展开 ----

func TestLoosenR4DynamicExpansionApproval(t *testing.T) {
	for _, command := range []string{
		`curl -s -H "Authorization: Bearer $TOKEN" "$BASE/api/items"`, `curl -X POST "$BASE/api/items" -d "$(cat body.json)"`,
		`wget -qO- "$URL"`, `psql "$DSN" -c 'select 1'`, `sqlite3 "$DB" ".tables"`, `redis-cli -h $H get k`,
		`playwright goto "$BASE/items"`, `katana -u $URL -d 2`,
	} {
		if reason := commandReviewReason(command); reason != "" {
			t.Errorf("常规程序动态展开仍要求审批 %q: %s", command, reason)
		}
	}
	for _, command := range []string{
		"rm $X", "rm -rf $DIR", `sh -c "$X"`, `bash -c "$(cat cmd.txt)"`, "eval $CMD", "find $DIR -delete", "dd if=$A of=$B",
		"$CMD -rf a", `tmux send-keys -t s "$X" Enter`, "systemctl $ACTION nginx",
		// 字面参数上的破坏性信号照常命中。
		"curl -X DELETE $URL", `curl "$BASE/api/items/1/remove"`, `psql "$DSN" -c 'DROP TABLE items'`,
	} {
		if commandReviewReason(command) == "" {
			t.Errorf("应审批的命令未命中：%s", command)
		}
	}
}

// ---- 2/3. 响应头与字符集 ----

func TestLoosenR4ResponseHeadersInModelResult(t *testing.T) {
	_, tool, task, inv, _, _ := newHTTPToolFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth":
			w.Header().Set("WWW-Authenticate", `Basic realm="example.test"`)
			w.Header().Add("Set-Cookie", "a=1; Path=/")
			w.Header().Add("Set-Cookie", "b=2; Path=/")
			w.Header().Set("Location", "/login")
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("need auth"))
		case "/huge":
			for i := range 40 {
				w.Header().Add("X-Fill", fmt.Sprintf("%02d-%s", i, strings.Repeat("h", 400)))
			}
			_, _ = w.Write([]byte(strings.Repeat("页", 20000)))
		}
	}))
	inv.CallID = "hdr-auth"
	result, _ := executeHTTP(t, tool, inv, "GET", task.Origins[0]+"/auth", "", "")
	var value map[string]any
	if err := json.Unmarshal([]byte(coretool.ResultText(result)), &value); err != nil {
		t.Fatal(err)
	}
	headers, _ := value["response_headers"].([]any)
	joined := fmt.Sprint(headers)
	for _, want := range []string{`Www-Authenticate: Basic realm="example.test"`, "Set-Cookie: a=1; Path=/", "Set-Cookie: b=2; Path=/", "Location: /login", "Content-Type: text/plain; charset=utf-8"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("response_headers 缺 %q: %v", want, headers)
		}
	}
	if strings.Index(joined, "Set-Cookie: a=1") > strings.Index(joined, "Set-Cookie: b=2") || value["response_headers_truncated"] != nil {
		t.Fatalf("同名多值顺序或截断标记不对: %v", value)
	}

	// 头部超过 8KiB：截断并标记；整体仍在模型预算内、preview 先被缩短。
	inv.CallID = "hdr-huge"
	result, _ = executeHTTP(t, tool, inv, "GET", task.Origins[0]+"/huge", "", "")
	text := coretool.ResultText(result)
	value = nil
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		t.Fatal(err)
	}
	size := 0
	for _, line := range value["response_headers"].([]any) {
		size += len(line.(string))
	}
	if value["response_headers_truncated"] != true || size > modelResponseHeadersBudget || size < modelResponseHeadersBudget-500 || len(text) > modelToolResultBudget || value["preview_truncated"] != true {
		t.Fatalf("headers size=%d truncated=%v total=%d preview_truncated=%v", size, value["response_headers_truncated"], len(text), value["preview_truncated"])
	}

	// 预算极紧（note 很大）时先把 preview 缩到空，再缩头部，整体不超预算。
	model := &requestModel{ID: "we_budget", Status: requestCompleted, Preview: []byte(strings.Repeat("p", 4000))}
	huge := formatEvidence(model, strings.Repeat("注", modelToolResultBudget/3-200))
	if len(huge) > modelToolResultBudget {
		t.Fatalf("formatEvidence 超预算 %d", len(huge))
	}
}

func TestLoosenR4ResponseHeadersRedactedAndAuthzBounded(t *testing.T) {
	f := newAuthzFixture(t)
	// 遮盖：响应头里回显的测试账号 secret 被回替为占位符。
	loginInv := f.inv
	loginInv.CallID = "login-headers"
	result, _, text := f.invokeHTTP(t, loginInv, "POST", f.target.server.URL+"/login/alice", "x=1", map[string]string{"X-Password": "{{cred:alice.secret}}"})
	if result.IsError || strings.Contains(text, authzAliceSecret) || !strings.Contains(text, "response_headers") {
		t.Fatalf("结果未遮盖或缺头：%s", text)
	}
	// 越权对比：每个变体附有界响应头。
	original := f.original(t)
	inv := f.inv
	inv.CallID = "cmp-headers"
	_, compare := f.invokeCompare(t, inv, original.EvidenceID, []authzCompareVariantInput{{Label: "匿名", Anonymous: true}})
	if !strings.Contains(compare, "匿名 响应头") || !strings.Contains(compare, "Content-Type: text/plain; charset=utf-8") {
		t.Fatalf("越权对比结果缺变体响应头：%s", compare)
	}
	lines, truncated := boundHeaderLines([]string{strings.Repeat("a", 1500), strings.Repeat("b", 1500), "c"}, authzVariantHeadersBudget)
	if !truncated || len(strings.Join(lines, "")) > authzVariantHeadersBudget || len(lines) != 2 {
		t.Fatalf("bound = %d lines truncated=%v", len(lines), truncated)
	}
}

func encodeWith(t *testing.T, encoder interface{ Bytes([]byte) ([]byte, error) }, text string) []byte {
	t.Helper()
	out, err := encoder.Bytes([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestLoosenR4CharsetPreview(t *testing.T) {
	gbkPage := encodeWith(t, simplifiedchinese.GBK.NewEncoder(), "<html><head><meta charset=\"gbk\"></head><body>演示页面：订单列表</body></html>")
	sjisPage := encodeWith(t, japanese.ShiftJIS.NewEncoder(), "注文一覧のデモページです")
	big5Page := encodeWith(t, traditionalchinese.Big5.NewEncoder(), "示範頁面：訂單列表")
	gbkPlain := encodeWith(t, simplifiedchinese.GBK.NewEncoder(), "无声明的演示文本，用于回退检测")
	binary := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d}
	pages := map[string]struct {
		body        []byte
		contentType string
	}{
		"/gbk-meta": {gbkPage, "text/html"},
		"/sjis":     {sjisPage, "text/plain; charset=Shift_JIS"},
		"/big5":     {big5Page, "text/html; charset=big5"},
		"/fallback": {gbkPlain, "text/plain"},
		"/png":      {binary, "image/png"},
	}
	capability, tool, task, inv, _, _ := newHTTPToolFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := pages[r.URL.Path]
		w.Header().Set("Content-Type", page.contentType)
		_, _ = w.Write(page.body)
	}))
	cases := []struct{ path, want, charset string }{
		{"/gbk-meta", "演示页面：订单列表", "gbk"},
		{"/sjis", "注文一覧のデモページです", "shift_jis"},
		{"/big5", "示範頁面：訂單列表", "big5"},
		{"/fallback", "无声明的演示文本，用于回退检测", "gbk"},
	}
	for index, c := range cases {
		inv.CallID = fmt.Sprintf("charset-%d", index)
		result, item := executeHTTP(t, tool, inv, "GET", task.Origins[0]+c.path, "", "")
		var value map[string]any
		_ = json.Unmarshal([]byte(coretool.ResultText(result)), &value)
		if !strings.Contains(item.Preview, c.want) || value["preview_charset"] != c.charset {
			t.Fatalf("%s preview=%q charset=%v", c.path, item.Preview, value["preview_charset"])
		}
		stored, err := capability.store.evidenceByID(t.Context(), task.ID, item.EvidenceID)
		if err != nil || stored == nil {
			t.Fatal(err)
		}
		decoded, _ := decodeEvidenceFlow(stored)
		if !bytes.Equal(decoded.GetResponse().GetBody(), pages[c.path].body) {
			t.Fatalf("%s 存证原始字节被改动", c.path)
		}
		// 证据详情 capture 同标记，Flow 原文不变。
		status, detail := evidenceDetail(t, capability, task.ID, item.EvidenceID)
		capture := detail["capture"].(map[string]any)
		if status != 200 || capture["preview_charset"] != c.charset || detail["preview"] != item.Preview {
			t.Fatalf("%s detail capture=%v", c.path, capture)
		}
	}
	inv.CallID = "charset-png"
	_, item := executeHTTP(t, tool, inv, "GET", task.Origins[0]+"/png", "", "")
	if item.Preview != "base64:"+base64.StdEncoding.EncodeToString(binary) {
		t.Fatalf("二进制预览 = %q", item.Preview)
	}
	// UTF-8 文本不加标记；截断在转码后 rune 边界，上限按转码后字节计。
	if preview, _, charset := responsePreviewCharset([]byte("普通文本"), "text/plain", false); string(preview) != "普通文本" || charset != "" {
		t.Fatalf("utf-8 = %q %q", preview, charset)
	}
	long := encodeWith(t, simplifiedchinese.GBK.NewEncoder(), strings.Repeat("演", maxCaptureBytes/2))[:maxCaptureBytes]
	long = long[:len(long)-1] // 截断点落在 GBK 双字节字符中间
	preview, truncated, charset := responsePreviewCharset(long, "text/plain; charset=gbk", true)
	if charset != "gbk" || !truncated || len(preview) > maxPreviewBytes || !strings.HasPrefix(string(preview), "演演") || strings.ContainsRune(string(preview), '�') {
		t.Fatalf("long gbk len=%d truncated=%v charset=%q", len(preview), truncated, charset)
	}
}

func evidenceDetail(t *testing.T, capability *Capability, taskID, evidenceID string) (int, map[string]any) {
	t.Helper()
	mux := http.NewServeMux()
	for _, route := range capability.Routes(nil) {
		mux.Handle(route.Pattern, route.Handler)
	}
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest("GET", "/api/webapi/tasks/"+taskID+"/evidence/"+evidenceID, nil))
	var value map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &value); err != nil {
		t.Fatalf("detail %d %s", recorder.Code, recorder.Body.String())
	}
	return recorder.Code, value
}

// ---- 5. 可修正的 0 发送错误不终止本轮 ----

func TestLoosenR4CorrectableErrorsDoNotTerminate(t *testing.T) {
	_, tool, task, _, count, _ := newHTTPToolFixture(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	calls := 0
	llm := providerFunc(func(_ context.Context, request *provider.ChatCompletionRequest) (*provider.ChatCompletionResponse, error) {
		calls++
		var arguments map[string]any
		switch calls {
		case 1: // 占位符无法解析（无资产任务）
			arguments = map[string]any{"method": "GET", "url": task.Origins[0] + "/a", "headers": map[string]string{"Authorization": "{{cred:alice.secret}}"}}
		case 2: // URL 构造失败
			arguments = map[string]any{"method": "GET", "url": "not a url"}
		case 3: // 超出授权 origins
			arguments = map[string]any{"method": "GET", "url": "http://other.example.test/x"}
		case 4: // 修正后成功
			arguments = map[string]any{"method": "GET", "url": task.Origins[0] + "/ok"}
		default:
			return &provider.ChatCompletionResponse{Choices: []provider.Choice{{Message: provider.TextMessage("assistant", "完成"), FinishReason: "stop"}}}, nil
		}
		encoded, _ := aop.JSONValue(arguments)
		return &provider.ChatCompletionResponse{Choices: []provider.Choice{{Message: &aop.Message{Role: "assistant", Content: []*aop.Content{{Value: &aop.Content_ToolCall{ToolCall: &aop.ToolCall{Id: fmt.Sprintf("fix-%d", calls), Name: "webapi_http", Arguments: encoded}}}}}, FinishReason: "tool_calls"}}}, nil
	})
	result, err := agent.NewAgent(agent.Config{Loop: agent.StandardLoop{}, Provider: llm, Tools: hosttest.Tools(t, tool), Model: "fixture", SessionID: task.InitialSessionID, MaxTurns: 8}).Run(t.Context(), agent.TextInput("纠错"))
	if err != nil || result.Stop == "terminated" || calls != 5 || count.Load() != 1 {
		t.Fatalf("stop=%s calls=%d target=%d err=%v", result.Stop, calls, count.Load(), err)
	}
	text := ""
	for _, message := range result.Messages {
		text += provider.MessageText(message)
		if r := provider.MessageToolResult(message); r != nil {
			text += coretool.ResultText(r)
		}
	}
	for _, want := range []string{"本任务没有关联资产测试账号，不能使用 {{cred:…}} 占位符；请直接使用任务里已有的认证材料", "请求构造失败", "请改用任务授权 origins 内的 URL", "0发送"} {
		if !strings.Contains(text, want) {
			t.Fatalf("结果缺 %q", want)
		}
	}
	// 需要人工核对的仍终止：缺可信上下文、session 无任务授权。
	for _, inv := range []operation.Invocation{{SessionID: task.InitialSessionID}, {SessionID: "unknown-session", TurnID: "t", CallID: "c"}} {
		result, _ := tool.Execute(operation.ContextWithInvocation(t.Context(), inv), `{"method":"GET","url":"`+task.Origins[0]+`"}`)
		if !result.Terminate {
			t.Fatalf("应终止：%+v %s", inv, coretool.ResultText(result))
		}
	}
}

// ---- 4. 出口记录作为证据 ----

func TestLoosenR4EgressRecordsAsEvidence(t *testing.T) {
	f := newEgressFixture(t)
	inv := operation.Invocation{SessionID: f.task.InitialSessionID, TurnID: "turn-ev", CallID: "bash-ev"}
	call := f.call(t, inv)
	if status, _ := call.get(t, f.inside.url("/orders?id=1")); status != 200 {
		t.Fatalf("authorized GET = %d", status)
	}
	if status, _ := call.get(t, f.outside.url("/secret")); status != http.StatusProxyAuthRequired {
		t.Fatalf("outside = %d", status)
	}
	call.done()
	rows := f.rows(t, "task_id = ?", f.task.ID)
	var allowed, denied string
	for _, row := range rows {
		if row.Decision == egressAllowed {
			allowed = row.ID
		} else {
			denied = row.ID
		}
	}
	if allowed == "" || denied == "" {
		t.Fatalf("rows = %+v", rows)
	}
	// bash 结果附出口记录行（tool.after 处理，按 session/turn/call 读本次记录）。
	line, err := f.capability.store.egressRecordsLine(t.Context(), inv)
	if err != nil || !strings.HasPrefix(line, "egress_records: ") || !strings.Contains(line, allowed+"(GET 200 "+f.inside.url("/orders?id=1")+")") || !strings.Contains(line, denied+"(") || !strings.Contains(line, "denied") {
		t.Fatalf("egress line = %q %v", line, err)
	}
	if line, _ := f.capability.store.egressRecordsLine(t.Context(), operation.Invocation{SessionID: inv.SessionID, TurnID: "turn-ev", CallID: "no-egress"}); line != "" {
		t.Fatalf("无出口记录的调用不应附行：%q", line)
	}

	// 事实：allowed+sent 可引用；denied、不存在、跨任务被拒。
	factTool := &boardFactTool{store: f.capability.store}
	factInv := operation.Invocation{SessionID: f.task.InitialSessionID, TurnID: "turn-ev", CallID: "fact-1"}
	fact := func(callID string, ids ...string) (*aop.ToolResult, string) {
		factInv.CallID = callID
		arguments, _ := json.Marshal(map[string]any{"add": []map[string]any{{"kind": "endpoint", "subject": "订单接口", "statement": "GET /orders 返回 200", "confidence": "confirmed", "evidence_ids": ids}}})
		result, err := factTool.Execute(operation.ContextWithInvocation(t.Context(), factInv), string(arguments))
		if err != nil {
			t.Fatal(err)
		}
		return result, coretool.ResultText(result)
	}
	if result, text := fact("fact-ok", allowed); result.IsError {
		t.Fatalf("出口记录作为事实证据被拒：%s", text)
	}
	if result, text := fact("fact-denied", denied); !result.IsError || !strings.Contains(text, "被拒绝的出口记录") {
		t.Fatalf("denied 记录应被拒：%s", text)
	}
	other, err := f.capability.store.Save(t.Context(), "task-other", "另一任务", "跨任务", []string{"http://other.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	factInv.SessionID = other.Task.InitialSessionID
	if result, text := fact("fact-cross", allowed); !result.IsError || !strings.Contains(text, "不是本任务") {
		t.Fatalf("跨任务引用应被拒：%s", text)
	}
	factInv.SessionID = f.task.InitialSessionID

	// 候选：引用出口记录，快照带 source_kind=egress、来源工具、预览与说明。
	finding := &findingTool{store: f.capability.store}
	findingInv := operation.Invocation{SessionID: f.task.InitialSessionID, TurnID: "turn-ev", CallID: "finding-egress"}
	result, err := finding.Execute(operation.ContextWithInvocation(t.Context(), findingInv), findingArguments(allowed, "终端观察到的候选"))
	if err != nil || result.IsError {
		t.Fatalf("候选引用出口记录失败：%s %v", coretool.ResultText(result), err)
	}
	var saved map[string]any
	_ = json.Unmarshal([]byte(coretool.ResultText(result)), &saved)
	snapshot := saved["evidence"].([]any)[0].(map[string]any)
	if snapshot["source_kind"] != "egress" || snapshot["egress_tool"] != "terminal" || snapshot["egress_preview"] != "inside ok" || snapshot["method"] != "GET" ||
		snapshot["http_status"] != float64(200) || !strings.Contains(snapshot["note"].(string), "4096") {
		t.Fatalf("候选快照 = %v", snapshot)
	}
	findingInv.CallID = "finding-denied"
	if result, _ := finding.Execute(operation.ContextWithInvocation(t.Context(), findingInv), findingArguments(denied, "拒绝记录")); !result.IsError {
		t.Fatal("denied 出口记录被候选接受")
	}
	// 旧/请求证据快照：source_kind=request。
	request := snapshotFindingEvidence(requestModel{ID: "we_x"}, "supporting")
	raw, _ := json.Marshal(request)
	if !strings.Contains(string(raw), `"source_kind":"request"`) {
		t.Fatalf("请求证据快照 = %s", raw)
	}
	legacy, _ := json.Marshal(FindingEvidenceSnapshot{EvidenceID: "we_old"})
	if !strings.Contains(string(legacy), `"source_kind":"request"`) {
		t.Fatalf("旧快照未补 source_kind：%s", legacy)
	}

	// 报告导出（Markdown 证据行）如实标来源与 4096 截断。
	line = evidenceLine(snapshotEgressEvidence(rows[indexOf(rows, allowed)], "supporting"))
	for _, want := range []string{allowed, "HTTP 200", "出口决策 allowed", "来源：出口记录（terminal 终端）", "正文只保存前 4096 字节", "已保存的响应预览：`inside ok`"} {
		if !strings.Contains(line, want) {
			t.Fatalf("报告证据行缺 %q：%s", want, line)
		}
	}
	// 漏洞卡证据汇总带 source_kind 与预览。
	set := &cardEvidenceSet{items: []VulnCardEvidence{}, seen: map[string]bool{}}
	set.add(f.task.ID, "candidate", snapshotEgressEvidence(rows[indexOf(rows, allowed)], "supporting"))
	set.add(f.task.ID, "candidate", FindingEvidenceSnapshot{EvidenceID: "we_legacy"})
	if set.items[0].SourceKind != "egress" || set.items[0].EgressTool != "terminal" || set.items[0].EgressPreview != "inside ok" || set.items[1].SourceKind != "request" {
		t.Fatalf("漏洞卡证据 = %+v", set.items)
	}
}

func indexOf(rows []egressFlowModel, id string) int {
	for index, row := range rows {
		if row.ID == id {
			return index
		}
	}
	return -1
}

// 验证/复测会话可引用所属任务的出口记录；无 HTTP 状态的只能作限制。
func TestLoosenR4ResultEvidenceAcceptsEgress(t *testing.T) {
	f := newEgressFixture(t)
	inv := operation.Invocation{SessionID: f.task.InitialSessionID, TurnID: "turn-r", CallID: "bash-r"}
	call := f.call(t, inv)
	call.get(t, f.inside.url("/r"))
	call.done()
	rows := f.rows(t, "task_id = ? AND decision = ?", f.task.ID, egressAllowed)
	if len(rows) != 1 {
		t.Fatalf("rows = %+v", rows)
	}
	evidence, qualifies, err := f.capability.store.sessionResultEvidence(t.Context(), f.task.ID, "verify-session", []verificationEvidenceInput{{EvidenceID: rows[0].ID, Relation: "supporting"}}, "验证")
	if err != nil || len(evidence) != 1 || !qualifies["supporting"] || evidence[0].egress == nil {
		t.Fatalf("验证引用出口记录：%v %v %v", evidence, qualifies, err)
	}
	snapshots := snapshotResultEvidence(evidence, []verificationEvidenceInput{{EvidenceID: rows[0].ID, Relation: "supporting"}})
	if snapshots[0].SourceKind != "egress" || snapshots[0].EgressPreview != "inside ok" {
		t.Fatalf("snapshot = %+v", snapshots[0])
	}
	if _, _, err := f.capability.store.sessionResultEvidence(t.Context(), "other-task", "verify-session", []verificationEvidenceInput{{EvidenceID: rows[0].ID, Relation: "supporting"}}, "验证"); err == nil {
		t.Fatal("跨任务出口记录被接受")
	}
}

// bash 工具结果经 tool.after 附 egress_records 行（真实上游 BashTool + 本扩展 ProxyHub，经 toolhooks.Execute 边界）。
func TestLoosenR4BashResultListsEgressRecords(t *testing.T) {
	requireToolWrapper(t)
	database := newTestHub(t)
	capability, err := NewCapability(database.URL, database.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = capability.Close(context.Background()) })
	registry := corehooks.New()
	var endpoint egress.Endpoint
	set, err := extension.New(extension.Provided[*corehooks.Registry](registry), capability.EgressExtension(),
		extension.Func{LoadFunc: func(scope *extension.Scope) error {
			var useErr error
			endpoint, useErr = extension.Use[egress.Endpoint](scope)
			return useErr
		}})
	if err != nil {
		t.Fatal(err)
	}
	if err := set.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = set.Close(context.Background()) })
	bash := terminaltool.NewBashTool(t.TempDir(), 20, nil).WithEgressProxy(endpoint.ProxyURL()).WithEgressProxyCA(endpoint.CAPath())
	bash.SetEgressResolver(endpoint.Egress)
	t.Cleanup(bash.Close)

	web := newStandInTarget(t, "inventory ok")
	origin := "http://" + web.addrPort
	outcome, err := capability.store.Save(t.Context(), "task-bash-records", "合成", "终端出口记录", []string{origin})
	if err != nil {
		t.Fatal(err)
	}
	inv := operation.Invocation{SessionID: outcome.Task.InitialSessionID, TurnID: "turn-b", CallID: "bash-b"}
	run := func(inv operation.Invocation, command string) string {
		arguments, _ := json.Marshal(map[string]string{"command": command})
		result, err := toolhooks.Execute(operation.ContextWithInvocation(t.Context(), inv), registry, "bash", string(arguments), bash.Execute)
		if err != nil {
			t.Fatal(err)
		}
		return coretool.ResultText(result)
	}
	text := run(inv, "curl -sS "+origin+"/stock; echo; curl -sS -o /dev/null http://outside.example.test/x; echo done")
	lines := strings.Split(strings.TrimSpace(text), "\n")
	last := lines[len(lines)-1]
	if !strings.Contains(text, "inventory ok") || !strings.HasPrefix(last, "egress_records: wx_") || !strings.Contains(last, "(GET 200 "+origin+"/stock)") || !strings.Contains(last, "denied") {
		t.Fatalf("bash 结果 = %q", text)
	}
	// 本次调用没有出口流量：不附行。
	inv.CallID = "bash-quiet"
	if text := run(inv, "echo quiet"); strings.Contains(text, "egress_records") {
		t.Fatalf("无出口记录却附行：%q", text)
	}
	result := coretool.TextResult("x")
	appendResultLine(result, "egress_records: wx_1(GET 200 u)")
	if got := coretool.ResultText(result); got != "x\negress_records: wx_1(GET 200 u)" {
		t.Fatalf("appended = %q", got)
	}
}

// ---- 6. 压缩调用计入用量 ----

type compactPrompts struct{}

func (compactPrompts) Build(_ context.Context, input agentprompt.Context) agentprompt.Result {
	if input.Target == agentprompt.CompactSystem {
		return agentprompt.Result{Prompt: "合成压缩系统提示"}
	}
	return agentprompt.Result{Prompt: "请按格式总结。"}
}

func TestLoosenR4CompactionUsageRecorded(t *testing.T) {
	f := newAssetFixture(t)
	if status, _, raw := f.do("PUT", "/api/webapi/tasks/tc", scenarioTaskJSON("")); status != 201 {
		t.Fatalf("create = %d %s", status, raw)
	}
	task, _ := f.capability.store.Get(t.Context(), "tc")
	compactUsage := aop.TokenUsage{Model: "compact-fixture", InputTokens: 300, OutputTokens: 30, TotalTokens: 330}
	var compactCalls, otherCalls atomic.Int32
	inner := providerFunc(func(_ context.Context, request *provider.ChatCompletionRequest) (*provider.ChatCompletionResponse, error) {
		if isCompactionRequest(request) {
			compactCalls.Add(1)
			usage := proto_clone(&compactUsage)
			return &provider.ChatCompletionResponse{Usage: usage, Choices: []provider.Choice{{Message: provider.TextMessage("assistant", "## Goal\n合成摘要"), FinishReason: "stop"}}}, nil
		}
		otherCalls.Add(1)
		return &provider.ChatCompletionResponse{Choices: []provider.Choice{{Message: provider.TextMessage("assistant", "ok"), FinishReason: "stop"}}}, nil
	})
	wrapped := f.capability.EvaluatorUsageProvider(inner)
	stream := events.New()
	observer := stream.Observe(f.capability.compactions.observe)
	t.Cleanup(observer.Cancel)
	var usageEvents atomic.Int32
	counter := stream.Observe(func(event *aop.Event) {
		if event.GetUsage() != nil {
			usageEvents.Add(1)
		}
	})
	t.Cleanup(counter.Cancel)

	messages := []*aop.Message{}
	for i := range 6 {
		messages = append(messages, provider.TextMessage("user", fmt.Sprintf("第 %d 轮：%s", i, strings.Repeat("合成上下文", 200))),
			provider.TextMessage("assistant", fmt.Sprintf("第 %d 轮回复：%s", i, strings.Repeat("整理结果", 200))))
	}
	ag := agent.NewAgent(agent.Config{Provider: wrapped, Model: "compact-fixture", SessionID: task.InitialSessionID, Bus: stream, PromptResolver: compactPrompts{}})
	ag.LoadMessages(messages)
	if _, err := ag.Compact(t.Context(), agent.CompactConfig{KeepRecentTokens: 200}); err != nil {
		t.Fatal(err)
	}
	if compactCalls.Load() == 0 || otherCalls.Load() != 0 || usageEvents.Load() != 0 {
		t.Fatalf("compact=%d other=%d usage events=%d", compactCalls.Load(), otherCalls.Load(), usageEvents.Load())
	}
	var rows []compactUsageModel
	if err := f.capability.store.sysORM(t).NewSelect().Model(&rows).Scan(t.Context()); err != nil || len(rows) != int(compactCalls.Load()) {
		t.Fatalf("compact rows = %+v %v", rows, err)
	}
	for _, row := range rows {
		if row.SessionID != task.InitialSessionID || row.TaskID != "tc" || row.TotalTokens != 330 || row.Model != "compact-fixture" {
			t.Fatalf("row = %+v", row)
		}
	}
	// 用量：任务里单独一行 role=compactor；不重复计入 Agent（无 Usage 事件、eval 表无行）。
	report, err := f.capability.store.Usage(t.Context(), "tc", time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	total := int64(330) * int64(compactCalls.Load())
	if report.Totals.TotalTokens != uint64(total) || len(*report.BySession) != 1 || (*report.BySession)[0].Role != usageRoleCompactor || (*report.BySession)[0].SessionID != task.InitialSessionID {
		t.Fatalf("usage = %+v by_session=%+v", report.Totals, *report.BySession)
	}
	var evalRows int
	if err := f.capability.store.sysORM(t).NewRaw(`SELECT count(*) FROM webapi_eval_usage`).Scan(t.Context(), &evalRows); err != nil || evalRows != 0 {
		t.Fatalf("压缩调用被计入评估表 %d %v", evalRows, err)
	}
	// 判定不到唯一会话（无 compact_start）：仍登记，只计全局。
	before := len(rows)
	request := &provider.ChatCompletionRequest{Model: "m", Messages: []*aop.Message{provider.TextMessage("system", "s"), provider.TextMessage("user", "<conversation>\n[User]: x\n\n</conversation>\n\n总结")}}
	if !isCompactionRequest(request) {
		t.Fatal("未识别压缩请求")
	}
	if _, err := wrapped.ChatCompletion(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	rows = nil
	_ = f.capability.store.sysORM(t).NewSelect().Model(&rows).Order("created_at").Scan(t.Context())
	if len(rows) != before+1 || rows[len(rows)-1].SessionID != "" || rows[len(rows)-1].TaskID != "" {
		t.Fatalf("未归属压缩行 = %+v", rows)
	}
	// 普通请求（有工具或非 <conversation>）不被识别。
	for _, other := range []*provider.ChatCompletionRequest{
		{Messages: []*aop.Message{provider.TextMessage("user", "<conversation>\nx</conversation>\n\n")}},
		{Messages: []*aop.Message{provider.TextMessage("system", "s"), provider.TextMessage("user", "普通问题")}},
		{Tools: []*aop.ToolDefinition{{Name: "bash"}}, Messages: request.Messages},
	} {
		if isCompactionRequest(other) {
			t.Fatalf("误识别：%+v", other)
		}
	}
}

func proto_clone(usage *aop.TokenUsage) *aop.TokenUsage {
	return &aop.TokenUsage{Model: usage.GetModel(), InputTokens: usage.GetInputTokens(), OutputTokens: usage.GetOutputTokens(), TotalTokens: usage.GetTotalTokens()}
}
