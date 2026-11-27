package webapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/chainreactors/cyber/core/operation"
)

// R-RP 人工 Repeater 测试：全部为临时库合成数据（httptest / 127.0.0.1 本地目标、虚构订单接口、example.test 域名）。

func rawB64(raw string) string { return base64.StdEncoding.EncodeToString([]byte(raw)) }

func repeaterBody(target, raw, tab string, mask bool) string {
	body := map[string]any{"raw_base64": rawB64(raw), "tab": tab, "mask": mask}
	if target != "" {
		body["target"] = map[string]any{"url": target}
	}
	encoded, _ := json.Marshal(body)
	return string(encoded)
}

func (f *notifyFixture) repeater(taskID, body string) (int, map[string]any, string) {
	f.t.Helper()
	return f.do("POST", "/api/webapi/tasks/"+taskID+"/repeater/send", body)
}

func repeaterAudits(t *testing.T, f *notifyFixture) []auditEventModel {
	return auditByAction(auditRows(t, f.capability), "repeater.send")
}

func repeaterCode(err error) int {
	if problem, ok := err.(*repeaterError); ok {
		return problem.code
	}
	return 0
}

func TestRepeaterParseRawRequest(t *testing.T) {
	const target = "https://api.example.test"
	// CRLF 与 LF（及混用）解析结果一致；请求行前空行忽略；正文原样。
	crlf := "\r\nPOST /orders/1002?expand=1 HTTP/1.1\r\nHost: api.example.test\r\nX-Multi: a\r\nContent-Type: application/json\r\nX-Multi: b\r\n\r\n{\"order\":\"1002\"}\r\n"
	lf := "POST /orders/1002?expand=1 HTTP/1.1\nHost: api.example.test\nX-Multi: a\r\nContent-Type: application/json\nX-Multi: b\n\n{\"order\":\"1002\"}\r\n"
	for name, raw := range map[string]string{"crlf": crlf, "lf": lf} {
		parsed, err := parseRepeaterRequest([]byte(raw), target)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		req := parsed.req
		if req.Method != "POST" || req.URL.String() != "https://api.example.test/orders/1002?expand=1" || req.Host != "api.example.test" ||
			strings.Join(req.Header.Values("X-Multi"), ",") != "a,b" || parsed.reviewHeaders["X-Multi"] != "a, b" || string(parsed.body) != "{\"order\":\"1002\"}\r\n" ||
			parsed.contentLengthRecomputed || req.Header.Get("User-Agent") != "wscyber-webapi/1" || req.Header.Get("Accept-Encoding") != "identity" {
			t.Fatalf("%s parsed = %+v %+v body=%q", name, req, parsed.reviewHeaders, parsed.body)
		}
	}
	// 绝对 URL：以请求行为准；target 同 origin（含默认端口写法）可同时给出；没有空行时正文为空；伪头跳过；HTTP/2 版本只解析不强制。
	parsed, err := parseRepeaterRequest([]byte("GET https://API.example.test:443/a HTTP/2\n:authority: api.example.test\nHost: api.example.test:443\nUser-Agent: fixture/1"), "https://api.example.test/")
	if err != nil || parsed.req.URL.String() != "https://api.example.test/a" || len(parsed.body) != 0 || parsed.req.Header.Get("User-Agent") != "fixture/1" || parsed.req.Header.Get(":authority") != "" {
		t.Fatalf("absolute = %+v %v", parsed, err)
	}
	if parsed, err := parseRepeaterRequest([]byte("GET http://127.0.0.1:18080/x\n\n"), ""); err != nil || parsed.req.URL.String() != "http://127.0.0.1:18080/x" {
		t.Fatalf("absolute without target/version = %+v %v", parsed, err)
	}
	// Content-Length 忽略并重算；非 UTF-8 正文逐字节保留。
	binary := "POST /upload HTTP/1.1\r\nContent-Length: 999\r\nContent-Type: application/octet-stream\r\n\r\n\xff\xfe\x00\x80bin\r\n\r\ntail"
	parsed, err = parseRepeaterRequest([]byte(binary), target)
	if err != nil || !parsed.contentLengthRecomputed || !bytes.Equal(parsed.body, []byte("\xff\xfe\x00\x80bin\r\n\r\ntail")) || parsed.req.Header.Get("Content-Length") != "" {
		t.Fatalf("binary = %+v %v", parsed, err)
	}
	for name, tc := range map[string]struct {
		raw, target string
		code        int
	}{
		"empty":                {"\r\n\r\n", target, 422},
		"origin-form 无 target": {"GET /a HTTP/1.1\r\n\r\n", "", 422},
		"origin 冲突":            {"GET https://other.example.test/a HTTP/1.1\r\n\r\n", target, 422},
		"scheme 冲突":            {"GET http://api.example.test/a HTTP/1.1\r\n\r\n", target, 422},
		"Host 不一致":             {"GET /a HTTP/1.1\r\nHost: other.example.test\r\n\r\n", target, 422},
		"Transfer-Encoding":    {"POST /a HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\n", target, 422},
		"Connection":           {"GET /a HTTP/1.1\r\nConnection: close\r\n\r\n", target, 422},
		"Proxy-Authorization":  {"GET /a HTTP/1.1\r\nProxy-Authorization: Basic eA==\r\n\r\n", target, 422},
		"非法头名":                 {"GET /a HTTP/1.1\r\nBad Name: x\r\n\r\n", target, 422},
		"无冒号":                  {"GET /a HTTP/1.1\r\nnot-a-header\r\n\r\n", target, 422},
		"折行":                   {"GET /a HTTP/1.1\r\nX-A: 1\r\n  continued\r\n\r\n", target, 422},
		"asterisk-form":        {"OPTIONS * HTTP/1.1\r\n\r\n", target, 422},
		"authority-form":       {"CONNECT api.example.test:443 HTTP/1.1\r\n\r\n", target, 422},
		"非法方法":                 {"G(T /a HTTP/1.1\r\n\r\n", target, 422},
		"target 带路径":           {"GET /a HTTP/1.1\r\n\r\n", "https://api.example.test/base", 422},
		"target 非 http":        {"GET /a HTTP/1.1\r\n\r\n", "ftp://api.example.test", 422},
		"userinfo":             {"GET https://user:pw\x40api.example.test/a HTTP/1.1\r\n\r\n", "", 422},
		"超过 1MiB":              {"POST /a HTTP/1.1\r\n\r\n" + strings.Repeat("x", repeaterMaxRaw), target, 413},
	} {
		if _, err := parseRepeaterRequest([]byte(tc.raw), tc.target); repeaterCode(err) != tc.code {
			t.Fatalf("%s: err=%v code=%d want %d", name, err, repeaterCode(err), tc.code)
		}
	}
	// 恰好 1MiB 可以。
	exact := "POST /a HTTP/1.1\r\n\r\n"
	if _, err := parseRepeaterRequest([]byte(exact+strings.Repeat("x", repeaterMaxRaw-len(exact))), target); err != nil {
		t.Fatalf("exact 1MiB: %v", err)
	}
}

func TestRepeaterSendHTTPEvidenceAuditAndFinding(t *testing.T) {
	target := newReplayTarget(t)
	f := replayFixture(t, target.URL)
	host := target.host()
	raw := "POST /orders/1002?expand=1 HTTP/1.1\r\nHost: " + host + "\r\nCookie: sid=fixture-session-abcdef\r\nContent-Type: application/octet-stream\r\nContent-Length: 999\r\nX-Multi: first\r\nX-Multi: second\r\n\r\n\xff\x00order-1002\x80"
	status, value, body := f.repeater("t1", repeaterBody(target.URL, raw, "tab-1", false))
	if status != 200 {
		t.Fatalf("send = %d %s", status, body)
	}
	hit := target.last()
	if target.count() != 1 || hit.method != "POST" || hit.path != "/orders/1002?expand=1" || hit.body != "\xff\x00order-1002\x80" ||
		hit.header.Get("Content-Length") != "13" || hit.header.Get("Cookie") != "sid=fixture-session-abcdef" || strings.Join(hit.header.Values("X-Multi"), ",") != "first,second" {
		t.Fatalf("target got %+v", hit)
	}
	responseBody, _ := base64.StdEncoding.DecodeString(fmt.Sprint(value["body_base64"]))
	if value["status"] != requestCompleted || value["sent"] != true || value["http_status"] != float64(200) || value["destructive"] != false ||
		value["content_length_recomputed"] != true || value["request_bytes"] != float64(len(raw)) || value["request_body_bytes"] != float64(13) ||
		value["response_bytes"] != float64(len(`{"owner":"user-42","order":"1002"}`)) || value["capture_truncated"] != false ||
		value["tls_warning"] != nil || value["egress_proxy"] != nil || string(responseBody) != `{"owner":"user-42","order":"1002"}` ||
		value["source"] != "repeater" || value["tab"] != "tab-1" || !strings.HasPrefix(fmt.Sprint(value["turn_id"]), "rp_") {
		t.Fatalf("response = %s", body)
	}
	if _, ok := value["elapsed_ms"].(float64); !ok {
		t.Fatalf("elapsed_ms = %v", value["elapsed_ms"])
	}
	headers := fmt.Sprint(value["response_headers"])
	if !strings.Contains(headers, "name:Content-Type value:application/json") {
		t.Fatalf("response headers = %s", headers)
	}
	evidenceID := value["evidence_id"].(string)

	// 证据：source=repeater、合成 session、turn=rp_、call=tab；原件正文逐字节。
	status, detail, raw2 := f.do("GET", "/api/webapi/tasks/t1/evidence/"+evidenceID, "")
	metadata, _ := detail["metadata"].(map[string]any)
	if status != 200 || metadata["source"] != "repeater" || metadata["session_id"] != repeaterSessionID || metadata["turn_id"] != value["turn_id"] ||
		metadata["call_id"] != "tab-1" || metadata["status"] != requestCompleted {
		t.Fatalf("evidence = %d %s", status, raw2)
	}
	model, err := f.capability.store.evidenceByID(t.Context(), "t1", evidenceID)
	if err != nil || model == nil {
		t.Fatal(err)
	}
	flow, err := decodeEvidenceFlow(model)
	if err != nil || !bytes.Equal(flow.GetRequest().GetBody(), []byte("\xff\x00order-1002\x80")) {
		t.Fatalf("flow body = %q %v", flow.GetRequest().GetBody(), err)
	}

	// 审计：一条 repeater.send，只记方法、host:port、状态、耗时、破坏性；不含头/正文/口令。
	audits := repeaterAudits(t, f)
	if len(audits) != 1 {
		t.Fatalf("audits = %d", len(audits))
	}
	var auditDetail map[string]any
	_ = json.Unmarshal([]byte(audits[0].DetailJSON), &auditDetail)
	if audits[0].Actor != auditActorUser || audits[0].TaskID != "t1" || audits[0].AssetID != "a1" || audits[0].TargetKind != "evidence" || audits[0].TargetID != evidenceID ||
		auditDetail["method"] != "POST" || auditDetail["host_port"] != host || auditDetail["status"] != requestCompleted || auditDetail["destructive"] != false ||
		auditDetail["http_status"] != float64(200) || auditDetail["tab"] != "tab-1" {
		t.Fatalf("audit = %+v %s", audits[0], audits[0].DetailJSON)
	}
	if _, ok := auditDetail["elapsed_ms"].(float64); !ok {
		t.Fatalf("audit elapsed = %s", audits[0].DetailJSON)
	}
	if leak := audits[0].DetailJSON + audits[0].Summary; strings.Contains(leak, "fixture-session") || strings.Contains(leak, "order-1002") || strings.Contains(leak, "/orders") || strings.Contains(leak, "user-42") {
		t.Fatalf("audit leaks content: %s / %s", audits[0].Summary, audits[0].DetailJSON)
	}

	// 候选与黑板事实可引用 Repeater 证据（与 webapi_http 证据同规则：同任务、已发送）。
	task, err := f.capability.store.Get(t.Context(), "t1")
	if err != nil || task == nil {
		t.Fatal(err)
	}
	created, message := executeFinding(t, &findingTool{store: f.capability.store}, operation.Invocation{SessionID: task.InitialSessionID, TurnID: "finding-turn", CallID: "finding-call"}, findingArguments(evidenceID, "Repeater 验证的越权读取"))
	if created == nil || len(created.Evidence) != 1 || created.Evidence[0].EvidenceID != evidenceID || created.Evidence[0].SessionID != repeaterSessionID ||
		created.Evidence[0].Status != requestCompleted || created.Evidence[0].SourceKind != evidenceSourceRequest {
		t.Fatalf("finding with repeater evidence = %+v %s", created, message)
	}
	if err := f.capability.store.boardCheckEvidence(t.Context(), "t1", "evidence_ids", []string{evidenceID}); err != nil {
		t.Fatalf("board fact evidence: %v", err)
	}

	// 响应体超过 64KiB：截断标记，正文只返回前 64KiB。
	target.set(200, strings.Repeat("A", maxCaptureBytes+100))
	status, value, body = f.repeater("t1", repeaterBody(target.URL, "GET /big HTTP/1.1\r\n\r\n", "tab-1", false))
	if status != 200 || value["capture_truncated"] != true || value["response_bytes"] != float64(maxCaptureBytes) ||
		len(fmt.Sprint(value["body_base64"])) != base64.StdEncoding.EncodedLen(maxCaptureBytes) {
		t.Fatalf("truncated = %d capture=%v bytes=%v", status, value["capture_truncated"], value["response_bytes"])
	}

	// 请求体错误：400/404/413/422 不发送、不审计。
	before := target.count()
	longTab := strings.Repeat("t", repeaterMaxTab+1)
	for name, tc := range map[string]struct {
		task, body string
		code       int
	}{
		"tab 过长":          {"t1", repeaterBody(target.URL, "GET / HTTP/1.1\r\n\r\n", longTab, false), 400},
		"tab 控制字符":        {"t1", repeaterBody(target.URL, "GET / HTTP/1.1\r\n\r\n", "a\nb", false), 400},
		"base64 非法":       {"t1", `{"raw_base64":"%%%","tab":"x"}`, 400},
		"未知字段":            {"t1", `{"raw_base64":"","tab":"x","extra":1}`, 400},
		"非 JSON":          {"t1", `not json`, 400},
		"任务不存在":           {"no-such", repeaterBody(target.URL, "GET / HTTP/1.1\r\n\r\n", "x", false), 404},
		"Host 不一致":        {"t1", repeaterBody(target.URL, "GET / HTTP/1.1\r\nHost: other.example.test\r\n\r\n", "x", false), 422},
		"超过 1MiB":         {"t1", repeaterBody(target.URL, "POST / HTTP/1.1\r\n\r\n"+strings.Repeat("x", repeaterMaxRaw), "x", false), 413},
		"JSON 超过上限":       {"t1", `{"raw_base64":"` + strings.Repeat("A", repeaterMaxJSON) + `"}`, 413},
		"origin-form 无目标": {"t1", repeaterBody("", "GET / HTTP/1.1\r\n\r\n", "x", false), 422},
	} {
		if status, value, body := f.repeater(tc.task, tc.body); status != tc.code || value["error"] == nil {
			t.Fatalf("%s = %d %s", name, status, body)
		}
	}
	// 恰好 64 字节的 tab 可以；tab 为空用 default。
	if status, value, body := f.repeater("t1", repeaterBody(target.URL, "GET /tab HTTP/1.1\r\n\r\n", strings.Repeat("t", repeaterMaxTab), false)); status != 200 || value["tab"] != strings.Repeat("t", repeaterMaxTab) {
		t.Fatalf("64-byte tab = %d %s", status, body)
	}
	if status, value, body := f.repeater("t1", repeaterBody(target.URL, "GET /tab2 HTTP/1.1\r\n\r\n", "", false)); status != 200 || value["tab"] != repeaterDefaultTab {
		t.Fatalf("empty tab = %d %s", status, body)
	}
	if target.count() != before+2 || len(repeaterAudits(t, f)) != 4 {
		t.Fatalf("validation errors must not send/audit: hits=%d audits=%d", target.count()-before, len(repeaterAudits(t, f)))
	}
}

func TestRepeaterDestructiveScopeArchivedAndUnresolved(t *testing.T) {
	target, outsider := newReplayTarget(t), newReplayTarget(t)
	f := replayFixture(t, target.URL)

	// DELETE 与破坏性路径在 approval=high_risk / all 下都照发（人工动作不审批），标 destructive。
	for _, approval := range []string{ApprovalHighRisk, ApprovalAll} {
		if status, _, raw := f.do("PUT", "/api/webapi/tasks/t1/policy", `{"scope":"origins","approval":"`+approval+`"}`); status != 200 {
			t.Fatalf("policy = %d %s", status, raw)
		}
		before := target.count()
		status, value, body := f.repeater("t1", repeaterBody(target.URL, "DELETE /items/7?approval="+approval+" HTTP/1.1\r\n\r\n", "del", false))
		if status != 200 || value["destructive"] != true || !strings.Contains(fmt.Sprint(value["destructive_reason"]), "DELETE") || target.count() != before+1 || target.last().method != "DELETE" {
			t.Fatalf("DELETE under %s = %d %s", approval, status, body)
		}
	}
	audits := repeaterAudits(t, f)
	if len(audits) != 2 || !strings.Contains(audits[0].DetailJSON, `"destructive":true`) || !strings.Contains(audits[0].Summary, "破坏性") {
		t.Fatalf("destructive audit = %+v", audits)
	}

	// scope=origins 越界：403 + denied 证据（source=repeater），不连目标，审计记 denied。
	status, value, body := f.repeater("t1", repeaterBody(outsider.URL, "GET /profile HTTP/1.1\r\n\r\n", "out", false))
	if status != 403 || value["status"] != "denied" || value["evidence_id"] == nil || outsider.count() != 0 {
		t.Fatalf("denied = %d %s", status, body)
	}
	denied, err := f.capability.store.evidenceByID(t.Context(), "t1", value["evidence_id"].(string))
	if err != nil || denied == nil || denied.Status != "denied" || !denied.Sent.Valid || denied.Sent.Bool || denied.SessionID != repeaterSessionID || denied.CallID != "out" {
		t.Fatalf("denied record = %+v %v", denied, err)
	}
	if audits := repeaterAudits(t, f); len(audits) != 3 || !strings.Contains(audits[2].DetailJSON, `"status":"denied"`) {
		t.Fatalf("denied audit = %+v", audits)
	}
	// 策略逐次现读：改为不限制后同一请求即发送。
	if status, _, raw := f.do("PUT", "/api/webapi/tasks/t1/policy", `{"scope":"unrestricted","approval":"high_risk"}`); status != 200 {
		t.Fatalf("policy = %d %s", status, raw)
	}
	if status, _, body := f.repeater("t1", repeaterBody(outsider.URL, "GET /profile HTTP/1.1\r\n\r\n", "out", false)); status != 200 || outsider.count() != 1 {
		t.Fatalf("unrestricted = %d %s", status, body)
	}

	// 目标断开 → 502 unknown；同指纹再发 → 409 unresolved（不发送）；与模型 webapi_http 共享保护。
	target.mu.Lock()
	target.hangup = true
	target.mu.Unlock()
	before := target.count()
	unknownRaw := "GET /orders/2001 HTTP/1.1\r\nHost: " + target.host() + "\r\n\r\n"
	status, value, body = f.repeater("t1", repeaterBody(target.URL, unknownRaw, "u", false))
	if status != 502 || value["status"] != requestUnknown || value["error"] == nil || value["sent"] != nil || target.count() != before+1 {
		t.Fatalf("hangup = %d %s", status, body)
	}
	unknownID := value["evidence_id"].(string)
	target.mu.Lock()
	target.hangup = false
	target.mu.Unlock()
	status, value, body = f.repeater("t1", repeaterBody(target.URL, unknownRaw, "u2", false))
	if status != 409 || value["status"] != "unresolved" || value["evidence_id"] != unknownID || target.count() != before+1 {
		t.Fatalf("unresolved = %d %s", status, body)
	}
	task, _ := f.capability.store.Get(t.Context(), "t1")
	_, item := executeHTTP(t, &httpTool{store: f.capability.store, secrets: f.capability.secrets}, operation.Invocation{SessionID: task.InitialSessionID, TurnID: "turn-x", CallID: "call-x"}, "GET", target.URL+"/orders/2001", "", "")
	if item.EvidenceID != unknownID || target.count() != before+1 {
		t.Fatalf("webapi_http must share unresolved guard: %+v hits=%d", item, target.count()-before)
	}
	if audits := repeaterAudits(t, f); !strings.Contains(audits[len(audits)-1].DetailJSON, `"status":"unknown"`) {
		t.Fatalf("unknown audit = %s", audits[len(audits)-1].DetailJSON)
	}

	// 资产归档 → 409 archived，不发送。
	archived, _ := json.Marshal(map[string]any{"name": "演示订单系统", "known_info": "演示订单 API", "objective": "检查越权", "origins": []string{target.URL}, "archived": true})
	if status, _, raw := f.do("PUT", "/api/webapi/assets/a1", string(archived)); status != 200 {
		t.Fatalf("archive = %d %s", status, raw)
	}
	hits := target.count()
	if status, value, body := f.repeater("t1", repeaterBody(target.URL, "GET /x HTTP/1.1\r\n\r\n", "a", false)); status != 409 || value["status"] != "archived" || target.count() != hits {
		t.Fatalf("archived = %d %s", status, body)
	}
}

func TestRepeaterMaskResponse(t *testing.T) {
	target := newReplayTarget(t)
	f := replayFixture(t, target.URL)
	if status, _, raw := f.do("PUT", "/api/webapi/assets/a1/credentials/c1", `{"label":"测试账号","username":"tester","secret":"fixture-secret-9f3a"}`); status != 200 && status != 201 {
		t.Fatalf("credential = %d %s", status, raw)
	}
	target.set(200, `{"echo":"fixture-secret-9f3a"}`)
	status, value, body := f.repeater("t1", repeaterBody(target.URL, "GET /echo HTTP/1.1\r\n\r\n", "m", true))
	decoded, _ := base64.StdEncoding.DecodeString(fmt.Sprint(value["body_base64"]))
	if status != 200 || strings.Contains(string(decoded), "fixture-secret-9f3a") || !strings.Contains(string(decoded), "{{cred:c1.secret}}") || value["masked_secrets"] != float64(1) {
		t.Fatalf("masked = %d %s / %q", status, body, decoded)
	}
	// 遮盖只影响返回：证据原件不变。
	model, _ := f.capability.store.evidenceByID(t.Context(), "t1", value["evidence_id"].(string))
	flow, _ := decodeEvidenceFlow(model)
	if !strings.Contains(string(flow.GetResponse().GetBody()), "fixture-secret-9f3a") {
		t.Fatal("evidence must keep original bytes")
	}
	status, value, _ = f.repeater("t1", repeaterBody(target.URL, "GET /echo2 HTTP/1.1\r\n\r\n", "m", false))
	decoded, _ = base64.StdEncoding.DecodeString(fmt.Sprint(value["body_base64"]))
	if status != 200 || !strings.Contains(string(decoded), "fixture-secret-9f3a") || value["masked_secrets"] != nil {
		t.Fatalf("unmasked = %d %q", status, decoded)
	}
}

func TestRepeaterHTTPSWarningAndTrustedRoot(t *testing.T) {
	f := replayFixture(t, "https://127.0.0.1:1") // 占位，下面按实际端口改资产 origins
	leaf := selfSignedLeaf(t, proxyTestDomain, []net.IP{net.ParseIP("127.0.0.1")}, nil, false)
	selfSigned := startLeafOnlyServer(t, leaf.key, leaf.cert)
	chain := newSynthChain(t)
	trustedLeaf := chain.leaf(t, leafOptions{ip: []net.IP{net.ParseIP("127.0.0.1")}, aia: []string{}})
	trusted := startLeafOnlyServer(t, trustedLeaf.key, trustedLeaf.cert, chain.inter2.cert, chain.inter1.cert)
	if status, _, raw := f.do("PUT", "/api/webapi/tasks/t1/policy", `{"scope":"unrestricted","approval":"high_risk"}`); status != 200 {
		t.Fatalf("policy = %d %s", status, raw)
	}
	// 自签目标照发并标 tls_warning。
	status, value, body := f.repeater("t1", repeaterBody("https://"+selfSigned, "GET /api/health HTTP/1.1\r\n\r\n", "tls", false))
	warning, _ := value["tls_warning"].(map[string]any)
	decoded, _ := base64.StdEncoding.DecodeString(fmt.Sprint(value["body_base64"]))
	if status != 200 || value["status"] != requestCompleted || warning["category"] != tlsWarnUnknownAuthority || string(decoded) != "ok" {
		t.Fatalf("self-signed = %d %s", status, body)
	}
	warnings, err := f.capability.store.recordTLSWarnings(t.Context(), []string{value["evidence_id"].(string)})
	if err != nil || warnings[value["evidence_id"].(string)] == nil {
		t.Fatalf("evidence tls warning = %v %v", warnings, err)
	}
	// 注入合成根后无标注。
	swapDirectTLS(t, chain.roots, nil, 0, 0)
	status, value, body = f.repeater("t1", repeaterBody("", "GET https://"+trusted+"/ok HTTP/1.1\r\n\r\n", "tls", false))
	if status != 200 || value["status"] != requestCompleted || value["tls_warning"] != nil {
		t.Fatalf("trusted = %d %s", status, body)
	}
}

func TestRepeaterViaProxyAndProxyDown(t *testing.T) {
	f := newProxyFixture(t)
	stand := startStandInProxy(t, "socks5", "", "", proxyMapping(f.target.port()))
	id := f.proxyFor(t, "socks5", "127.0.0.1", portOf(t, stand.address()), "", "")
	if status, _ := f.taskSetting(t, egressModeProxy, id); status != http.StatusOK {
		t.Fatal("任务设代理")
	}
	origin := "http://" + net.JoinHostPort(proxyTestDomain, f.target.port())
	send := func(path string) (int, map[string]any) {
		return f.request(t, http.MethodPost, "/api/webapi/tasks/"+f.task.ID+"/repeater/send", map[string]any{
			"target": map[string]any{"url": origin}, "raw_base64": rawB64("GET " + path + " HTTP/1.1\r\nHost: " + net.JoinHostPort(proxyTestDomain, f.target.port()) + "\r\n\r\n"), "tab": "px"})
	}
	status, value := send("/via")
	mark, _ := value["egress_proxy"].(map[string]any)
	decoded, _ := base64.StdEncoding.DecodeString(fmt.Sprint(value["body_base64"]))
	if status != 200 || value["status"] != requestCompleted || mark["id"] != id || mark["type"] != "socks5" || string(decoded) != "proxied ok" || f.target.hits.Load() != 1 || stand.relayed.Load() == 0 {
		t.Fatalf("via proxy = %d %v", status, value)
	}
	// 代理宕机：proxy_failed、sent=false，绝不直连；不触发未决保护（再发同请求仍按代理状态处理）。
	stand.stop()
	status, value = send("/down")
	if status != http.StatusBadGateway || value["status"] != requestProxyFailed || value["sent"] != false || f.target.hits.Load() != 1 ||
		!strings.Contains(fmt.Sprint(value["error"]), proxyConnectFailed) {
		t.Fatalf("proxy down = %d %v", status, value)
	}
	status, value = send("/down")
	if status != http.StatusBadGateway || value["status"] != requestProxyFailed {
		t.Fatalf("proxy down again (not unresolved) = %d %v", status, value)
	}
	rows := auditByAction(auditRows(t, f.capability), "repeater.send")
	if len(rows) != 3 || !strings.Contains(rows[1].DetailJSON, `"status":"proxy_failed"`) || !strings.Contains(rows[0].DetailJSON, `"host_port":"`+net.JoinHostPort(proxyTestDomain, f.target.port())+`"`) {
		t.Fatalf("proxy audits = %+v", rows)
	}
}
