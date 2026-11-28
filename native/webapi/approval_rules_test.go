package webapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	agenthooks "github.com/chainreactors/cyber/agent/hooks"
	aop "github.com/chainreactors/cyber/aop"
	"github.com/chainreactors/cyber/core/extension"
	corehooks "github.com/chainreactors/cyber/core/hooks"
	"github.com/chainreactors/cyber/core/operation"
	coretool "github.com/chainreactors/cyber/core/tool"
	toolhooks "github.com/chainreactors/cyber/core/tool/hooks"
	"github.com/uptrace/bun"
)

// ---- 纯判定 ----

func ruleRow(id, scope, scopeID, tool, action string, m ruleMatch) approvalRuleModel {
	raw, _ := json.Marshal(m)
	return approvalRuleModel{ID: id, Name: "规则 " + id, Enabled: true, Scope: scope, ScopeID: scopeID, Tool: tool, Action: action, MatchJSON: string(raw),
		Source: ruleSourceManual, CreatedAt: "2026-11-27T00:00:00.000Z", UpdatedAt: "2026-11-27T00:00:00.000Z"}
}

func mustGate(t *testing.T, approval string, disabled []string, rows ...approvalRuleModel) *gateRules {
	t.Helper()
	rules, err := newGateRules(approval, rows, disabled)
	if err != nil {
		t.Fatal(err)
	}
	return rules
}

func httpGateInput(t *testing.T, method, rawURL, body string) gateInput {
	t.Helper()
	req, err := http.NewRequest(method, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	return gateInput{Tool: ruleToolHTTP, HTTP: newGateHTTP(req, nil, []byte(body))}
}

func TestGateDecisionMatrix(t *testing.T) {
	itemRule := func(action string) approvalRuleModel {
		return ruleRow("r-"+action, ruleScopeGlobal, "", ruleToolHTTP, action, ruleMatch{Path: "/api/items/**"})
	}
	for _, approval := range []string{ApprovalOff, ApprovalHighRisk, ApprovalAll} {
		for _, custom := range []string{"", gateAllow, gateReview, gateDeny} {
			for _, req := range []struct {
				method  string
				builtin bool
			}{{"DELETE", true}, {"GET", false}} {
				var rows []approvalRuleModel
				if custom != "" {
					rows = append(rows, itemRule(custom))
				}
				got := mustGate(t, approval, nil, rows...).decide(httpGateInput(t, req.method, "https://api.example.test/api/items/1", ""))
				want := custom
				if want == "" {
					want = gateAllow
					if approval != ApprovalOff && req.builtin {
						want = gateReview
					}
				}
				if got.Outcome != want {
					t.Errorf("approval=%s custom=%q %s → %s，期望 %s（%s）", approval, custom, req.method, got.Outcome, want, got.Reason)
				}
				if custom != "" && (got.Source != gateSourceUser || got.RuleID != "r-"+custom || !strings.Contains(got.Reason, "自定义规则「规则 r-"+custom+"」（全局）")) {
					t.Errorf("custom source = %+v", got)
				}
				// 自定义放行覆盖内置/档位时记下本来的结果；off 下没有可覆盖的。
				if custom == gateAllow && (got.WouldBe != nil) != (approval != ApprovalOff && req.builtin) {
					t.Errorf("approval=%s %s would_be = %+v", approval, req.method, got.WouldBe)
				}
			}
		}
	}
	// 档位 all：非只读方法走档位默认；自定义放行覆盖它。
	if got := mustGate(t, ApprovalAll, nil).decide(httpGateInput(t, "POST", "https://api.example.test/api/items", `{"name":"新物品"}`)); got.Outcome != gateReview || got.Source != gateSourceLevel || got.RuleID != levelHTTPWrite || got.Reason != "全部人工审批：非只读方法 POST" {
		t.Fatalf("all POST = %+v", got)
	}
	allowPost := ruleRow("r-post", ruleScopeGlobal, "", ruleToolHTTP, gateAllow, ruleMatch{Methods: []string{"POST"}})
	if got := mustGate(t, ApprovalAll, nil, allowPost).decide(httpGateInput(t, "POST", "https://api.example.test/api/items", "")); got.Outcome != gateAllow || got.WouldBe == nil || got.WouldBe.Source != gateSourceLevel {
		t.Fatalf("allow overrides all = %+v", got)
	}
	// off 下自定义拒绝与人工仍生效。
	if got := mustGate(t, ApprovalOff, nil, itemRule(gateDeny)).decide(httpGateInput(t, "GET", "https://api.example.test/api/items/1", "")); got.Outcome != gateDeny {
		t.Fatalf("off deny = %+v", got)
	}
	// 同层多命中取最严格：拒绝 > 人工 > 放行。
	if got := mustGate(t, ApprovalHighRisk, nil, itemRule(gateAllow), itemRule(gateDeny), itemRule(gateReview)).decide(httpGateInput(t, "GET", "https://api.example.test/api/items/1", "")); got.Outcome != gateDeny || got.RuleID != "r-deny" {
		t.Fatalf("strictest = %+v", got)
	}
	if got := mustGate(t, ApprovalHighRisk, nil, itemRule(gateAllow), itemRule(gateReview)).decide(httpGateInput(t, "GET", "https://api.example.test/api/items/1", "")); got.Outcome != gateReview {
		t.Fatalf("review > allow = %+v", got)
	}
	// 内置停用后不命中；另一条内置（破坏性信号）照常。
	if got := mustGate(t, ApprovalHighRisk, []string{builtinHTTPDelete}).decide(httpGateInput(t, "DELETE", "https://api.example.test/api/items/1", "")); got.Outcome != gateAllow {
		t.Fatalf("disabled delete = %+v", got)
	}
	if got := mustGate(t, ApprovalHighRisk, []string{builtinHTTPDelete}).decide(httpGateInput(t, "DELETE", "https://api.example.test/api/items/1/remove", "")); got.Outcome != gateReview || got.RuleID != builtinHTTPSignal {
		t.Fatalf("signal still on = %+v", got)
	}
	// 命令/写入的档位默认与内置。
	if got := mustGate(t, ApprovalAll, nil).decide(gateInput{Tool: ruleToolWrite, Path: "/tmp/a.txt"}); got.Outcome != gateReview || got.Reason != "全部人工审批：文件写入" {
		t.Fatalf("all write = %+v", got)
	}
	if got := mustGate(t, ApprovalHighRisk, nil).decide(gateInput{Tool: ruleToolWrite, Path: "/tmp/a.txt"}); got.Outcome != gateAllow {
		t.Fatalf("high_risk write = %+v", got)
	}
	if got := mustGate(t, ApprovalHighRisk, []string{"cmd.rm"}).decide(gateInput{Tool: ruleToolCommand, Command: "rm -rf /tmp/x"}); got.Outcome != gateAllow {
		t.Fatalf("disabled cmd.rm = %+v", got)
	}
	writeRule := ruleRow("r-w", ruleScopeGlobal, "", ruleToolWrite, gateDeny, ruleMatch{Path: "/tmp/work/**"})
	if got := mustGate(t, ApprovalOff, nil, writeRule).decide(gateInput{Tool: ruleToolWrite, Path: "/tmp/work/a/b.txt"}); got.Outcome != gateDeny {
		t.Fatalf("write deny = %+v", got)
	}
	if got := mustGate(t, ApprovalOff, nil, writeRule).decide(gateInput{Tool: ruleToolWrite, Path: "/tmp/other.txt"}); got.Outcome != gateAllow {
		t.Fatalf("write other = %+v", got)
	}
}

func TestGateCommandInvocations(t *testing.T) {
	allowCurl := ruleRow("allow-curl", ruleScopeGlobal, "", ruleToolCommand, gateAllow, ruleMatch{Programs: []string{"curl"}})
	denyRM := ruleRow("deny-rm", ruleScopeGlobal, "", ruleToolCommand, gateDeny, ruleMatch{Programs: []string{"rm"}})
	cmd := func(rules *gateRules, command string) gateDecision {
		return rules.decide(gateInput{Tool: ruleToolCommand, Command: command})
	}
	// 放行 curl 不连带放行同一行里的 rm -rf（档位 all 下 curl 放行、rm 仍需人工）。
	got := cmd(mustGate(t, ApprovalAll, nil, allowCurl), "curl -s http://example.test/a ; rm -rf /tmp/x")
	if got.Outcome != gateReview || got.RuleID != "cmd.rm" || len(got.Invocations) != 2 || got.Invocations[0].Outcome != gateAllow || got.Invocations[1].Outcome != gateReview ||
		!strings.Contains(got.Reason, "（调用：rm -rf /tmp/x）") {
		t.Fatalf("curl;rm = %+v", got)
	}
	if got := cmd(mustGate(t, ApprovalAll, nil, allowCurl), "curl -s http://example.test/a"); got.Outcome != gateAllow || got.WouldBe == nil || got.RuleID != "allow-curl" {
		t.Fatalf("allow curl = %+v", got)
	}
	for _, command := range []string{"sudo rm -rf /tmp/x", `sh -c 'rm -rf x'`, `find . -name x -exec rm -rf {} \;`, "timeout 5 rm -f a", "xargs rm", "env FOO=1 /bin/rm x", `bash -c "echo hi; rm x"`} {
		if got := cmd(mustGate(t, ApprovalOff, nil, denyRM), command); got.Outcome != gateDeny || got.RuleID != "deny-rm" {
			t.Errorf("%s = %+v", command, got)
		}
	}
	if got := cmd(mustGate(t, ApprovalOff, nil, denyRM), "echo rm -rf"); got.Outcome != gateAllow {
		t.Fatalf("echo rm = %+v", got)
	}
	// 实际程序（去包装与路径）：timeout 的时长、sudo -u 的用户不是程序。
	for command, want := range map[string]string{"timeout 5 rm -f a": "rm", "sudo -u root /usr/bin/curl x": "curl", "nice -n 10 env A=1 python3 x.py": "python3", "xargs -I {} cp {} /tmp": "cp"} {
		if invs := commandInvocations(command); invs[0].Program != want {
			t.Errorf("%s program = %q，期望 %s", command, invs[0].Program, want)
		}
	}
	// 放行规则的正则须匹配整条命令；拒绝规则的正则为包含匹配。
	allowRegex := ruleRow("allow-re", ruleScopeGlobal, "", ruleToolCommand, gateAllow, ruleMatch{Regex: `curl -s http://example\.test/[a-z]+`})
	if got := cmd(mustGate(t, ApprovalAll, nil, allowRegex), "curl -s http://example.test/abc"); got.Outcome != gateAllow {
		t.Fatalf("anchored allow = %+v", got)
	}
	if got := cmd(mustGate(t, ApprovalAll, nil, allowRegex), "curl -s http://example.test/abc && ls"); got.Outcome != gateReview {
		t.Fatalf("partial allow regex must not match = %+v", got)
	}
	// 正则按每个调用自身的文本匹配：放行 `curl .*` 不连带放行同一行的 rm（rm 命中内置仍需人工）。
	allowCurlAny := ruleRow("allow-curl-any", ruleScopeGlobal, "", ruleToolCommand, gateAllow, ruleMatch{Regex: `curl .*`})
	if got := cmd(mustGate(t, ApprovalHighRisk, nil, allowCurlAny), "curl a; rm -rf /tmp/x"); got.Outcome != gateReview || got.RuleID != "cmd.rm" ||
		got.Invocations[0].Outcome != gateAllow || got.Invocations[1].Outcome != gateReview {
		t.Fatalf("allow regex per invocation = %+v", got)
	}
	if got := cmd(mustGate(t, ApprovalAll, nil, allowCurlAny), "curl a"); got.Outcome != gateAllow || got.RuleID != "allow-curl-any" {
		t.Fatalf("allow regex single curl = %+v", got)
	}
	denyRF := ruleRow("deny-rf", ruleScopeGlobal, "", ruleToolCommand, gateDeny, ruleMatch{Regex: `rm\s+-rf`})
	for _, command := range []string{`sh -c 'rm -rf x'`, "sudo rm -rf x", `find . -exec rm -rf {} \;`} {
		if got := cmd(mustGate(t, ApprovalOff, nil, denyRF), command); got.Outcome != gateDeny || got.RuleID != "deny-rf" {
			t.Errorf("deny regex %s = %+v", command, got)
		}
	}
	// 调用文本：简单命令取原文（含包装与引号），嵌套与 find -exec 的子调用为其自身文本。
	for command, want := range map[string][]string{
		"sudo rm -rf x":                   {"sudo rm -rf x"},
		`sh -c 'rm -rf x'`:                {`sh -c 'rm -rf x'`, "rm -rf x"},
		`find . -exec rm -rf {} \;`:       {`find . -exec rm -rf {} \;`, "rm -rf {}"},
		`curl -H "X-A: 1" a; FOO=1 ls -l`: {`curl -H "X-A: 1" a`, "FOO=1 ls -l"},
	} {
		invs := commandInvocations(command)
		var texts []string
		for _, inv := range invs {
			texts = append(texts, inv.Text)
		}
		if strings.Join(texts, "|") != strings.Join(want, "|") {
			t.Errorf("%s 调用文本 = %q，期望 %q", command, texts, want)
		}
	}
	denyRegex := ruleRow("deny-re", ruleScopeGlobal, "", ruleToolCommand, gateDeny, ruleMatch{Regex: `--drop-all`})
	if got := cmd(mustGate(t, ApprovalOff, nil, denyRegex), "tool reset --drop-all now"); got.Outcome != gateDeny {
		t.Fatalf("contains deny regex = %+v", got)
	}
	// args_contains：全部出现在该调用参数中。
	allowTmp := ruleRow("allow-tmp", ruleScopeGlobal, "", ruleToolCommand, gateAllow, ruleMatch{Programs: []string{"rm"}, ArgsContains: []string{"/tmp/work/"}})
	if got := cmd(mustGate(t, ApprovalHighRisk, nil, allowTmp), "rm -rf /tmp/work/build"); got.Outcome != gateAllow || got.WouldBe == nil {
		t.Fatalf("allow tmp work = %+v", got)
	}
	if got := cmd(mustGate(t, ApprovalHighRisk, nil, allowTmp), "rm -rf /srv/data"); got.Outcome != gateReview {
		t.Fatalf("rm elsewhere = %+v", got)
	}
	// 内置判定按所在调用计：重定向写块设备、动态展开、嵌套过深。
	nested := strings.Repeat("eval ", maxNestedShellDepth+2) + "ls"
	for command, id := range map[string]string{"echo x > /dev/sda": builtinRedirectBlockdev, "rm $FLAGS a": builtinDynamic, nested: builtinNestedDepth} {
		if got := cmd(mustGate(t, ApprovalHighRisk, nil), command); got.Outcome != gateReview || got.RuleID != id {
			t.Errorf("%s = %+v，期望 %s", command, got, id)
		}
	}
}

func TestGateHTTPMatching(t *testing.T) {
	match := func(m ruleMatch, method, rawURL, body string) bool {
		rules := mustGate(t, ApprovalOff, nil, ruleRow("r", ruleScopeGlobal, "", ruleToolHTTP, gateDeny, m))
		return rules.decide(httpGateInput(t, method, rawURL, body)).Outcome == gateDeny
	}
	cases := []struct {
		m                 ruleMatch
		method, url, body string
		want              bool
	}{
		{ruleMatch{Methods: []string{"DELETE", "PUT"}}, "PUT", "https://api.example.test/a", "", true},
		{ruleMatch{Methods: []string{"DELETE"}}, "GET", "https://api.example.test/a", "", false},
		{ruleMatch{Host: "*.example.test"}, "GET", "https://API.example.test/a", "", true},
		{ruleMatch{Host: "*.example.test"}, "GET", "https://example.org/a", "", false},
		{ruleMatch{Host: "api.example.test:8443"}, "GET", "https://api.example.test:8443/a", "", true},
		{ruleMatch{Host: "api.example.test:8443"}, "GET", "https://api.example.test/a", "", false},
		{ruleMatch{Host: "api.example.test:443"}, "GET", "https://api.example.test/a", "", true},
		{ruleMatch{Host: "api.example.test:*"}, "GET", "http://api.example.test:8080/a", "", true},
		{ruleMatch{Path: "/api/*/items"}, "GET", "https://api.example.test/api/v1/items?x=1", "", true},
		{ruleMatch{Path: "/api/*/items"}, "GET", "https://api.example.test/api/v1/x/items", "", false},
		{ruleMatch{Path: "/api/**"}, "GET", "https://api.example.test/api/v1/x/items", "", true},
		{ruleMatch{Path: "/api/订单/*"}, "GET", "https://api.example.test/api/%E8%AE%A2%E5%8D%95/7", "", true},
		{ruleMatch{Contains: []string{"CANCEL", "order"}}, "POST", "https://api.example.test/api/x?op=Cancel", `{"Order":1}`, true},
		{ruleMatch{Contains: []string{"cancel", "refund"}}, "POST", "https://api.example.test/api/x?op=cancel", `{}`, false},
		{ruleMatch{Contains: []string{"op=cancel all"}}, "GET", "https://api.example.test/x?op=cancel%20all", ``, true},
		{ruleMatch{Regex: `(?s)^POST https://api\.example\.test/api/users.*"role":"admin"`}, "POST", "https://api.example.test/api/users", `{"role":"admin"}`, true},
		{ruleMatch{Regex: `"role":"admin"`}, "POST", "https://api.example.test/api/users", `{"role":"user"}`, false},
		{ruleMatch{Methods: []string{"POST"}, Path: "/api/users"}, "POST", "https://api.example.test/api/orders", "", false},
	}
	for _, c := range cases {
		if got := match(c.m, c.method, c.url, c.body); got != c.want {
			t.Errorf("%+v %s %s %s = %v，期望 %v", c.m, c.method, c.url, c.body, got, c.want)
		}
	}
}

func TestRuleDraftGeneralization(t *testing.T) {
	draftMatch := func(tool, summary string) (map[string]any, map[string]any) {
		t.Helper()
		draft, err := ruleDraft(tool, summary, "t1", "ap_1", gateAllow)
		if err != nil {
			t.Fatalf("%s: %v", summary, err)
		}
		return draft, draft["match"].(map[string]any)
	}
	draft, m := draftMatch("webapi_http", "DELETE https://api.example.test:8443/api/cart/items/12345?force=1")
	if draft["name"] != "放行 DELETE /api/cart/items/*" || m["host"] != "api.example.test:8443" || m["path"] != "/api/cart/items/*" || m["methods"].([]string)[0] != "DELETE" ||
		draft["scope"] != ruleScopeTask || draft["scope_id"] != "t1" || draft["source"] != ruleSourceApproval || draft["source_approval_id"] != "ap_1" || draft["tool"] != ruleToolHTTP {
		t.Fatalf("http draft = %v", draft)
	}
	_, m = draftMatch("webapi_http", "PUT https://api.example.test/u/3f2b8c1e-1a2b-4c3d-9e8f-0123456789ab/k/deadbeefcafebabe1234/t/QWxhZGRpbjpvcGVuIHNlc2FtZTEyMw/v2")
	if m["path"] != "/u/*/k/*/t/*/v2" {
		t.Fatalf("segments = %v", m["path"])
	}
	draft, m = draftMatch("bash", "rm -rf /tmp/work/build")
	if draft["name"] != "放行 rm（/tmp/work/）" || m["programs"].([]string)[0] != "rm" || len(m["args_contains"].([]string)) != 1 || m["args_contains"].([]string)[0] != "/tmp/work/" || draft["tool"] != ruleToolCommand {
		t.Fatalf("command draft = %v", draft)
	}
	// 多调用时取命中内置规则的那个调用。
	_, m = draftMatch("bash", "cd /srv/app && sudo rm -f /srv/app/cache/x.tmp")
	if m["programs"].([]string)[0] != "rm" || m["args_contains"].([]string)[0] != "/srv/app/cache/" {
		t.Fatalf("multi command draft = %v", m)
	}
	draft, m = draftMatch("write", "/tmp/work/out/a.txt")
	if m["path"] != "/tmp/work/out/**" || draft["name"] != "放行写入 /tmp/work/out/**" {
		t.Fatalf("write draft = %v", draft)
	}
	if draft, _ := ruleDraft("bash", "rm -rf /tmp/x", "", "gd_1", gateDeny); draft["scope"] != ruleScopeGlobal || draft["scope_id"] != "" || draft["action"] != gateDeny || !strings.HasPrefix(draft["name"].(string), "拒绝 ") {
		t.Fatalf("global deny draft = %v", draft)
	}
	if _, err := ruleDraft("bash", approvalUnscrubbed, "t1", "ap_1", gateAllow); err == nil {
		t.Fatal("unscrubbed summary must fail")
	}
}

// ---- 接口 ----

func TestApprovalRulesAPI(t *testing.T) {
	f := newNotifyFixture(t)
	f.createAsset("a1")
	f.plainTask("t2")
	c := f.capability
	bad := []string{
		`{"scope":"global","tool":"command","action":"deny","match":{"programs":["rm"]}}`,
		`{"name":"x","scope":"global","tool":"ftp","action":"deny","match":{"programs":["rm"]}}`,
		`{"name":"x","scope":"global","tool":"command","action":"maybe","match":{"programs":["rm"]}}`,
		`{"name":"x","scope":"global","tool":"command","action":"deny","match":{}}`,
		`{"name":"x","scope":"global","tool":"command","action":"deny","match":{"host":"a.example.test"}}`,
		`{"name":"x","scope":"global","tool":"command","action":"deny","match":{"regex":"("}}`,
		`{"name":"x","scope":"global","tool":"command","action":"deny","match":{"programs":["a","b","c","d","e","f","g","h","i","j","k","l","m","n","o","p","q","r","s","t","u"]}}`,
		`{"name":"x","scope":"task","tool":"command","action":"deny","match":{"programs":["rm"]}}`,
		`{"name":"x","scope":"task","scope_id":"missing","tool":"command","action":"deny","match":{"programs":["rm"]}}`,
		`{"name":"x","scope":"global","scope_id":"t2","tool":"command","action":"deny","match":{"programs":["rm"]}}`,
		`{"name":"x","scope":"global","tool":"command","action":"deny","match":{"programs":["rm"],"extra":1}}`,
		`{"name":"x","scope":"global","tool":"http","action":"deny","match":{"path":"no-slash"}}`,
		`{"name":"x","scope":"global","tool":"http","action":"deny","match":{"methods":["GE T"]}}`,
		`{"name":"x","scope":"global","tool":"http","action":"deny","match":{"host":"https://a.example.test"}}`,
		`{"name":"x","scope":"global","tool":"command","action":"deny","match":{"programs":["rm"]},"unknown":true}`,
	}
	for _, body := range bad {
		if status, _, raw := f.do("POST", "/api/webapi/approval-rules", body); status != 400 {
			t.Errorf("bad body accepted %s: %d %s", body, status, raw)
		}
	}
	status, created, raw := f.do("POST", "/api/webapi/approval-rules", `{"name":"禁止删除","scope":"global","tool":"command","action":"deny","match":{"programs":["/bin/rm"," rm "]},"note":"合成"}`)
	if status != 201 || !strings.HasPrefix(created["id"].(string), "ar_") || created["enabled"] != true || created["scope_label"] != "全局" || created["hits"] != float64(0) || created["last_hit_at"] != nil ||
		created["source"] != ruleSourceManual || raw == "" {
		t.Fatalf("create = %d %s", status, raw)
	}
	if programs := created["match"].(map[string]any)["programs"].([]any); len(programs) != 1 || programs[0] != "rm" {
		t.Fatalf("programs normalized = %v", programs)
	}
	id := created["id"].(string)
	status, taskRule, raw := f.do("POST", "/api/webapi/approval-rules", `{"name":"放行订单删除","scope":"task","scope_id":"t2","tool":"http","action":"allow","match":{"methods":["delete"],"host":"api.example.test","path":"/api/orders/*"},"source":"approval","source_approval_id":"ap_x"}`)
	if status != 201 || taskRule["scope_label"] != "检查越权" || taskRule["source_approval_id"] != "ap_x" {
		t.Fatalf("task rule = %d %s", status, raw)
	}
	if m := taskRule["match"].(map[string]any); m["methods"].([]any)[0] != "DELETE" || m["regex"] != "" || len(m["contains"].([]any)) != 0 {
		t.Fatalf("http match view = %v", m)
	}
	status, list, raw := f.do("GET", "/api/webapi/approval-rules", "")
	if status != 200 || len(list["items"].([]any)) != 2 || len(list["builtins"].([]any)) != len(builtinRules) {
		t.Fatalf("list = %d %s", status, raw)
	}
	if status, list, _ := f.do("GET", "/api/webapi/approval-rules?scope=task&scope_id=t2&tool=http", ""); status != 200 || len(list["items"].([]any)) != 1 {
		t.Fatalf("filtered list = %d %v", status, list)
	}
	for _, query := range []string{"?scope=bogus", "?scope_id=t2", "?tool=ftp", "?scope=global&scope_id=x"} {
		if status, _, _ := f.do("GET", "/api/webapi/approval-rules"+query, ""); status != 400 {
			t.Errorf("list %s = %d", query, status)
		}
	}
	// 整份覆盖；未变化不审计；来源省略保留。
	status, updated, raw := f.do("PUT", "/api/webapi/approval-rules/"+id, `{"name":"禁止删除（需人工）","scope":"global","tool":"command","action":"review","match":{"programs":["rm"]}}`)
	if status != 200 || updated["action"] != gateReview || updated["note"] != "" {
		t.Fatalf("update = %d %s", status, raw)
	}
	if status, _, _ := f.do("PUT", "/api/webapi/approval-rules/"+id, `{"name":"禁止删除（需人工）","scope":"global","tool":"command","action":"review","match":{"programs":["rm"]}}`); status != 200 {
		t.Fatalf("noop update = %d", status)
	}
	if status, _, _ := f.do("PUT", "/api/webapi/approval-rules/ar_missing", `{"name":"x","scope":"global","tool":"command","action":"review","match":{"programs":["rm"]}}`); status != 404 {
		t.Fatalf("update missing = %d", status)
	}
	create := requireAudit(t, c, "approval_rule.create", 2)
	update := requireAudit(t, c, "approval_rule.update", 1)
	if detail := auditDetail(t, update); detail["before"].(map[string]any)["action"] != gateDeny || detail["after"].(map[string]any)["action"] != gateReview || update.TargetID != id || update.TargetKind != "approval_rule" {
		t.Fatalf("update audit = %+v %v", update, detail)
	}
	if create.TaskID != "t2" || !strings.Contains(create.Summary, "放行订单删除") {
		t.Fatalf("task rule audit = %+v", create)
	}
	// 内置开关。
	if status, view, raw := f.do("PUT", "/api/webapi/approval-builtins/cmd.rm", `{"enabled":false}`); status != 200 || view["enabled"] != false || view["class"] != ruleClassHard {
		t.Fatalf("disable builtin = %d %s", status, raw)
	}
	if status, _, _ := f.do("PUT", "/api/webapi/approval-builtins/cmd.rm", `{"enabled":false}`); status != 200 {
		t.Fatal("repeat disable")
	}
	if status, _, _ := f.do("PUT", "/api/webapi/approval-builtins/cmd.bogus", `{"enabled":false}`); status != 404 {
		t.Fatalf("unknown builtin = %d", status)
	}
	if status, _, _ := f.do("PUT", "/api/webapi/approval-builtins/"+levelCommand, `{"enabled":false}`); status != 400 {
		t.Fatalf("level builtin = %d", status)
	}
	if status, _, _ := f.do("PUT", "/api/webapi/approval-builtins/cmd.rm", `{}`); status != 400 {
		t.Fatalf("missing enabled = %d", status)
	}
	builtinAudit := requireAudit(t, c, "approval_rule.builtin", 1)
	if detail := auditDetail(t, builtinAudit); detail["from"] != true || detail["to"] != false || builtinAudit.TargetID != "cmd.rm" {
		t.Fatalf("builtin audit = %+v %v", builtinAudit, detail)
	}
	_, list, _ = f.do("GET", "/api/webapi/approval-rules?tool=command", "")
	for _, item := range list["builtins"].([]any) {
		builtin := item.(map[string]any)
		if builtin["tool"] != ruleToolCommand {
			t.Fatalf("builtin tool filter = %v", builtin)
		}
		if builtin["id"] == "cmd.rm" && builtin["enabled"] != false || builtin["id"] == "cmd.mkfs" && builtin["enabled"] != true {
			t.Fatalf("builtin state = %v", builtin)
		}
	}
	// 停用 cmd.rm 后（global 规则仍在：rm → 需人工，来自自定义规则而非内置）。
	if got := c.store.gateDecide(t.Context(), "", ApprovalHighRisk, gateInput{Tool: ruleToolCommand, Command: "rm -rf /tmp/x"}); got.Outcome != gateReview || got.Source != gateSourceUser {
		t.Fatalf("rule after builtin disabled = %+v", got)
	}
	// 删除。
	if status, body, _ := f.do("DELETE", "/api/webapi/approval-rules/"+id, ""); status != 200 || body["deleted"] != true {
		t.Fatalf("delete = %d %v", status, body)
	}
	if status, _, _ := f.do("DELETE", "/api/webapi/approval-rules/"+id, ""); status != 404 {
		t.Fatalf("delete again = %d", status)
	}
	requireAudit(t, c, "approval_rule.delete", 1)
	if got := c.store.gateDecide(t.Context(), "", ApprovalHighRisk, gateInput{Tool: ruleToolCommand, Command: "rm -rf /tmp/x"}); got.Outcome != gateAllow {
		t.Fatalf("after delete with cmd.rm disabled = %+v", got)
	}
}

func TestApprovalRuleScopesAndTaskDelete(t *testing.T) {
	f := newNotifyFixture(t)
	f.createAsset("a1")
	if status, _, raw := f.do("PUT", "/api/webapi/assets/a1/tasks/t1", ""); status != 201 {
		t.Fatalf("launch = %d %s", status, raw)
	}
	f.plainTask("t2")
	c := f.capability
	post := func(body string) string {
		t.Helper()
		status, value, raw := f.do("POST", "/api/webapi/approval-rules", body)
		if status != 201 {
			t.Fatalf("create rule = %d %s", status, raw)
		}
		return value["id"].(string)
	}
	post(`{"name":"资产禁止 rm","scope":"asset","scope_id":"a1","tool":"command","action":"deny","match":{"programs":["rm"]}}`)
	taskRule := post(`{"name":"t2 禁止 dd","scope":"task","scope_id":"t2","tool":"command","action":"deny","match":{"programs":["dd"]}}`)
	post(`{"name":"全局停用的规则","enabled":false,"scope":"global","tool":"command","action":"deny","match":{"programs":["ls"]}}`)
	decide := func(taskID, command string) string {
		return c.store.gateDecide(t.Context(), taskID, ApprovalOff, gateInput{Tool: ruleToolCommand, Command: command}).Outcome
	}
	if decide("t1", "rm x") != gateDeny || decide("t2", "rm x") != gateAllow || decide("", "rm x") != gateAllow {
		t.Fatal("asset rule must only apply to the asset's tasks")
	}
	if decide("t2", "dd if=a of=b") != gateDeny || decide("t1", "dd if=a of=b") != gateAllow {
		t.Fatal("task rule must only apply to its task")
	}
	if decide("t1", "ls") != gateAllow {
		t.Fatal("disabled rule applied")
	}
	// 任务视图：规则计数与无人值守。
	_, body, raw := f.do("GET", "/api/webapi/tasks/t1", "")
	counts := body["policy"].(map[string]any)["rule_counts"].(map[string]any)
	if counts["global"] != float64(0) || counts["asset"] != float64(1) || counts["task"] != float64(0) || body["unattended"] != false {
		t.Fatalf("task view = %s", raw)
	}
	_, body, _ = f.do("GET", "/api/webapi/tasks/t2", "")
	if counts := body["policy"].(map[string]any)["rule_counts"].(map[string]any); counts["asset"] != float64(0) || counts["task"] != float64(1) {
		t.Fatalf("t2 counts = %v", counts)
	}
	// 任务删除：删 scope=task 规则、拦截记录 task_id 置空。
	c.recordGate(t.Context(), &gateDecisionModel{ID: "gd_t2", TaskID: "t2", SessionID: "s", Tool: "bash", Summary: "dd", Outcome: gateDeny, DecidedBy: gateDecidedUserRule,
		RuleID: taskRule, RuleName: "t2 禁止 dd", CreatedAt: notifyTime(time.Now())})
	if status, _, raw := f.do("DELETE", "/api/webapi/tasks/t2", ""); status != 200 {
		t.Fatalf("delete task = %d %s", status, raw)
	}
	if status, _, _ := f.do("DELETE", "/api/webapi/approval-rules/"+taskRule, ""); status != 404 {
		t.Fatal("task rule survived task deletion")
	}
	if row, err := c.store.gateDecision(t.Context(), "gd_t2"); err != nil || row == nil || row.TaskID != "" {
		t.Fatalf("gate row after delete = %+v %v", row, err)
	}
	if decide("t1", "rm x") != gateDeny {
		t.Fatal("asset rule lost")
	}
}

// 试一试与真实判定同一函数：同一组输入得到相同结果；draft_rule 预览生效。
func TestRuleTestEndpointMatchesRealDecision(t *testing.T) {
	f, task, h := opsApprovalFixture(t, false, `"notify_approval":false`)
	for _, body := range []string{
		`{"name":"放行 curl","scope":"global","tool":"command","action":"allow","match":{"programs":["curl"]}}`,
		`{"name":"禁止 rm 临时目录","scope":"asset","scope_id":"a1","tool":"command","action":"deny","match":{"programs":["rm"],"args_contains":["/tmp/danger/"]}}`,
	} {
		if status, _, raw := f.do("POST", "/api/webapi/approval-rules", body); status != 201 {
			t.Fatalf("rule = %d %s", status, raw)
		}
	}
	try := func(body string) map[string]any {
		t.Helper()
		status, value, raw := f.do("POST", "/api/webapi/approval-rules/test", body)
		if status != 200 {
			t.Fatalf("test = %d %s", status, raw)
		}
		return value
	}
	real := func(callID, tool, args string) string {
		t.Helper()
		done := startReview(t, h, t.Context(), task.InitialSessionID, callID, tool, args)
		select {
		case err := <-done:
			if err != nil {
				if strings.Contains(err.Error(), "按审批规则拒绝") {
					return gateDeny
				}
				t.Fatalf("unexpected error %v", err)
			}
			return gateAllow
		case <-time.After(5 * time.Second):
			t.Fatal("real decision timeout")
		}
		return ""
	}
	realReview := func(callID, tool, args string) {
		t.Helper()
		done := startReview(t, h, t.Context(), task.InitialSessionID, callID, tool, args)
		pending := waitOpsPending(t, h, task.InitialSessionID)
		h.resolve(t, task.InitialSessionID, pending.GetOperation().GetOperationId(), false)
		<-done
	}
	for i, c := range []struct{ command, want string }{
		{"curl -s https://api.example.test/a", gateAllow},
		{"rm -rf /tmp/danger/x", gateDeny},
		{"curl -s https://api.example.test/a; ls", gateReview},
	} {
		got := try(mustToolArgumentsJSON(t, map[string]any{"tool": "command", "input": c.command, "task_id": "t1"}))
		if got["outcome"] != c.want || got["unattended"] != false || len(got["invocations"].([]any)) == 0 {
			t.Fatalf("%s test = %v", c.command, got)
		}
		args := mustToolArgumentsJSON(t, map[string]any{"command": c.command})
		if c.want == gateReview {
			realReview("cmp-"+string(rune('a'+i)), "bash", args)
		} else if outcome := real("cmp-"+string(rune('a'+i)), "bash", args); outcome != c.want {
			t.Fatalf("%s real = %s，试一试 = %s", c.command, outcome, c.want)
		}
	}
	// 正则按调用文本：草稿放行 `curl .*` 不放行同一行的 rm；草稿拒绝 `rm\s+-rf` 命中 sh -c 内层调用。
	got := try(mustToolArgumentsJSON(t, map[string]any{"tool": "command", "input": "curl -s https://api.example.test/a; rm -rf /tmp/x", "task_id": "t1",
		"draft_rule": map[string]any{"name": "放行任意 curl", "scope": "global", "tool": "command", "action": "allow", "match": map[string]any{"regex": "curl .*"}}}))
	if invs := got["invocations"].([]any); got["outcome"] != gateReview || invs[0].(map[string]any)["outcome"] != gateAllow || invs[1].(map[string]any)["outcome"] != gateReview {
		t.Fatalf("draft allow regex = %v", got)
	}
	got = try(mustToolArgumentsJSON(t, map[string]any{"tool": "command", "input": "sh -c 'rm -rf x'", "task_id": "t1",
		"draft_rule": map[string]any{"name": "禁止 rm -rf", "scope": "global", "tool": "command", "action": "deny", "match": map[string]any{"regex": `rm\s+-rf`}}}))
	if got["outcome"] != gateDeny {
		t.Fatalf("draft deny regex = %v", got)
	}
	// http：只写“方法 URL”；任务档位 all → 需人工；草稿放行规则预览为放行（未保存，不影响真实判定）。
	got = try(`{"tool":"http","input":"DELETE https://api.example.test/api/items/7","task_id":"t1"}`)
	steps := got["steps"].([]any)
	if got["outcome"] != gateReview || steps[0].(map[string]any)["layer"] != "scope" || steps[0].(map[string]any)["result"] != "pass" || steps[len(steps)-1].(map[string]any)["layer"] != "human" {
		t.Fatalf("http test = %v", got)
	}
	realReview("cmp-http", "webapi_http", `{"method":"DELETE","url":"https://api.example.test/api/items/7"}`)
	got = try(`{"tool":"http","input":"DELETE https://api.example.test/api/items/7","task_id":"t1","draft_rule":{"name":"草稿","scope":"task","scope_id":"t1","tool":"http","action":"allow","match":{"methods":["DELETE"],"path":"/api/items/*"}}}`)
	if got["outcome"] != gateAllow || !strings.Contains(got["final_text"].(string), "草稿") {
		t.Fatalf("draft preview = %v", got)
	}
	// 范围越界：规则不能推翻。
	got = try(`{"tool":"http","input":"GET https://elsewhere.example.test/","task_id":"t1"}`)
	if got["outcome"] != gateDeny || !strings.Contains(got["final_text"].(string), "范围") {
		t.Fatalf("scope test = %v", got)
	}
	// 不给任务：全局规则 + 给定档位（缺省 off）；带请求头与正文的原始请求。软规则（破坏性信号）默认停用：high_risk 下不拦；显式启用后命中。
	purge := map[string]any{"tool": "http", "input": "POST https://x.example.test/api/batch HTTP/1.1\nContent-Type: application/json\n\n{\"action\":\"purgeAll\"}"}
	if got = try(mustToolArgumentsJSON(t, purge)); got["outcome"] != gateAllow || !strings.Contains(got["final_text"].(string), "无规则要求审批") {
		t.Fatalf("no task default off = %v", got)
	}
	purge["approval"] = ApprovalHighRisk
	if got = try(mustToolArgumentsJSON(t, purge)); got["outcome"] != gateAllow {
		t.Fatalf("soft signal default off = %v", got)
	}
	if status, view, raw := f.do("PUT", "/api/webapi/approval-builtins/"+builtinHTTPSignal, `{"enabled":true}`); status != 200 || view["enabled"] != true || view["default_enabled"] != false {
		t.Fatalf("enable soft = %d %s", status, raw)
	}
	got = try(mustToolArgumentsJSON(t, purge))
	if got["outcome"] != gateReview || !strings.Contains(got["final_text"].(string), "破坏性操作信号") {
		t.Fatalf("no task http = %v", got)
	}
	got = try(`{"tool":"write","input":"/tmp/a.txt","approval":"all"}`)
	if got["outcome"] != gateReview {
		t.Fatalf("write all = %v", got)
	}
	for _, body := range []string{`{"tool":"ftp","input":"x"}`, `{"tool":"command","input":""}`, `{"tool":"http","input":"/relative"}`, `{"tool":"command","input":"ls","approval":"maybe"}`,
		`{"tool":"command","input":"ls","draft_rule":{"name":"","scope":"global","tool":"command","action":"deny","match":{"programs":["ls"]}}}`} {
		if status, _, raw := f.do("POST", "/api/webapi/approval-rules/test", body); status != 400 {
			t.Errorf("bad test body %s = %d %s", body, status, raw)
		}
	}
	if status, _, _ := f.do("POST", "/api/webapi/approval-rules/test", `{"tool":"command","input":"ls","task_id":"missing"}`); status != 404 {
		t.Fatal("missing task test")
	}
	// 试一试不写记录。
	var count int
	if err := f.capability.store.sysORM(t).NewRaw(`SELECT count(*) FROM webapi_gate_decisions WHERE call_id = ''`).Scan(t.Context(), &count); err != nil || count != 0 {
		t.Fatalf("test wrote records: %d %v", count, err)
	}
}

// useHighRisk 显式设任务档位 high_risk（AP 定调后默认 off）。
func useHighRisk(t *testing.T, c *Capability, taskID string) {
	t.Helper()
	if _, err := c.store.setPolicy(t.Context(), taskID, ScopeOrigins, ApprovalHighRisk); err != nil {
		t.Fatal(err)
	}
}

// enableBuiltins 显式启用内置规则（软规则默认停用）。
func enableBuiltins(t *testing.T, c *Capability, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := c.store.write(t.Context(), nil, func(ctx context.Context, tx bun.Tx) error {
			_, err := tx.NewInsert().Model(&approvalBuiltinStateModel{RuleID: id, Enabled: true, UpdatedAt: notifyTime(time.Now())}).
				On("CONFLICT (tenant_id, rule_id) DO UPDATE").Set("enabled = EXCLUDED.enabled").Exec(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func insertRule(t *testing.T, c *Capability, row approvalRuleModel) {
	t.Helper()
	if err := c.store.write(t.Context(), nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewInsert().Model(&row).Exec(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func gateRowsOf(t *testing.T, c *Capability) []gateDecisionModel {
	t.Helper()
	var rows []gateDecisionModel
	if err := c.store.sysORM(t).NewSelect().Model(&rows).OrderExpr("created_at ASC, id ASC").Scan(t.Context()); err != nil {
		t.Fatal(err)
	}
	return rows
}

// webapi_http 规则拒绝：工具不执行、记 denied（原因写规则名），不触发未决保护；自定义放行覆盖内置记 would_be。
func TestRuleDenyHTTPRecordsDenied(t *testing.T) {
	capability, tool, task, inv, count, _ := newHTTPToolFixture(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	tool.approvals = capability.approvals
	h := newApprovalHarness(t, capability)
	useHighRisk(t, capability, task.ID)
	insertRule(t, capability, ruleRow("ar_deny_orders", ruleScopeTask, task.ID, ruleToolHTTP, gateDeny, ruleMatch{Path: "/api/orders/**"}))
	insertRule(t, capability, ruleRow("ar_allow_items", ruleScopeGlobal, "", ruleToolHTTP, gateAllow, ruleMatch{Methods: []string{"DELETE"}, Path: "/api/items/*"}))
	inv.CallID = "deny-1"
	_, err := h.execute(t.Context(), inv, "webapi_http", `{"method":"GET","url":"`+task.Origins[0]+`/api/orders/1"}`, tool.Execute)
	if err == nil || !strings.Contains(err.Error(), "按审批规则拒绝") || !strings.Contains(err.Error(), "规则 ar_deny_orders") || count.Load() != 0 {
		t.Fatalf("deny = %v count=%d", err, count.Load())
	}
	items, err := capability.store.evidenceList(t.Context(), task.ID, 10, "", "")
	if err != nil || len(items) != 1 || items[0].Status != "denied" || !items[0].Sent.Valid || items[0].Sent.Bool || !strings.Contains(items[0].Reason, "规则 ar_deny_orders") {
		t.Fatalf("denied evidence = %+v %v", items, err)
	}
	if blocked, err := capability.store.unresolvedTurn(t.Context(), inv.SessionID, inv.TurnID); err != nil || blocked {
		t.Fatalf("rule deny blocks turn: %v %v", blocked, err)
	}
	// 放行覆盖内置 DELETE：直接发送，不挂起。
	inv.CallID = "allow-1"
	result, err := h.execute(t.Context(), inv, "webapi_http", `{"method":"DELETE","url":"`+task.Origins[0]+`/api/items/7"}`, tool.Execute)
	if err != nil || !strings.Contains(coretool.ResultText(result), `"status":"completed"`) || count.Load() != 1 {
		t.Fatalf("allow override = %v %v", err, coretool.ResultText(result))
	}
	rows := gateRowsOf(t, capability)
	if len(rows) != 2 || rows[0].Outcome != gateDeny || rows[0].DecidedBy != gateDecidedUserRule || rows[0].RuleID != "ar_deny_orders" || rows[0].CallID != "deny-1" || rows[0].TaskID != task.ID ||
		!strings.HasPrefix(rows[0].Summary, "GET ") || rows[1].Outcome != gateAllow || rows[1].WouldBe != gateReview || !strings.Contains(rows[1].Reason, "本来：危险请求：内置规则「DELETE 方法」") {
		t.Fatalf("gate rows = %+v", rows)
	}
	// 无规则命中的普通放行不记。
	inv.CallID = "plain-1"
	if _, err := h.execute(t.Context(), inv, "webapi_http", `{"method":"GET","url":"`+task.Origins[0]+`/api/items/7"}`, tool.Execute); err != nil {
		t.Fatal(err)
	}
	if n := len(gateRowsOf(t, capability)); n != 2 {
		t.Fatalf("plain allow recorded: %d", n)
	}
	// 范围越界不被放行规则推翻。
	insertRule(t, capability, ruleRow("ar_allow_all", ruleScopeGlobal, "", ruleToolHTTP, gateAllow, ruleMatch{Host: "*"}))
	inv.CallID = "outside-1"
	_, value := executeHTTP(t, tool, inv, "GET", "http://outside.example.test/x", "", "")
	if value.Status != "denied" || count.Load() != 2 {
		t.Fatalf("outside origin = %+v", value)
	}
	// command.before 兜底：自定义拒绝直接拒绝；自定义放行放行。
	insertRule(t, capability, ruleRow("ar_deny_tmux", ruleScopeGlobal, "", ruleToolCommand, gateDeny, ruleMatch{Programs: []string{"tmux"}}))
	ctx := operation.ContextWithInvocation(t.Context(), operation.Invocation{SessionID: inv.SessionID, TurnID: inv.TurnID, CallID: "cmd"})
	if admission, _ := capability.admitCommand(ctx, toolhooks.CommandEvent{Name: "tmux", Args: []string{"ls"}}); admission.Deny == nil || !strings.Contains(admission.Deny.Error(), "按审批规则拒绝") {
		t.Fatalf("tmux deny = %v", admission.Deny)
	}
	insertRule(t, capability, ruleRow("ar_allow_rm_tmp", ruleScopeGlobal, "", ruleToolCommand, gateAllow, ruleMatch{Programs: []string{"rm"}, ArgsContains: []string{"/tmp/"}}))
	if admission, _ := capability.admitCommand(ctx, toolhooks.CommandEvent{Name: "rm", Args: []string{"-rf", "/tmp/x"}}); admission.Deny != nil {
		t.Fatalf("allowed rm denied = %v", admission.Deny)
	}
	if admission, _ := capability.admitCommand(ctx, toolhooks.CommandEvent{Name: "rm", Args: []string{"-rf", "/srv/x"}}); admission.Deny == nil {
		t.Fatal("builtin rm admitted without approval")
	}
}

// resolve 接口：说明回传 Agent 并存档；ApprovalView 带拦截记录与规则名；拦截记录列表按最终结果筛选。
func TestApprovalResolveWithNote(t *testing.T) {
	f, task, h := opsApprovalFixture(t, false, `"notify_approval":false`)
	c := f.capability
	if _, err := c.store.setPolicy(t.Context(), "t1", ScopeOrigins, ApprovalHighRisk); err != nil {
		t.Fatal(err)
	}
	done := startReview(t, h, t.Context(), task.InitialSessionID, "note-1", "bash", `{"command":"rm -rf /tmp/work/build"}`)
	pending := waitOpsPending(t, h, task.InitialSessionID)
	row := approvalByOperation(t, c, pending.GetOperation().GetOperationId())
	status, list := f.approvalList("/api/webapi/approvals?task_id=t1&status=pending")
	if status != 200 || len(list.Items) != 1 || list.Items[0].GateDecisionID == "" || list.Items[0].RuleName != "递归/强制删除（rm -r / -f）" || list.Items[0].Note != "" {
		t.Fatalf("pending list = %d %+v", status, list)
	}
	gateID := list.Items[0].GateDecisionID
	for _, body := range []string{`{}`, `{"approve":"no"}`, `{"approve":false,"note":"` + strings.Repeat("长", 501) + `"}`, `{"approve":false,"x":1}`} {
		if status, _, raw := f.do("POST", "/api/webapi/approvals/"+row.ID+"/resolve", body); status != 400 {
			t.Fatalf("bad resolve %s = %d %s", body, status, raw)
		}
	}
	if status, _, _ := f.do("POST", "/api/webapi/approvals/ap_missing/resolve", `{"approve":true}`); status != 404 {
		t.Fatal("missing approval resolve")
	}
	status, resolved, raw := f.do("POST", "/api/webapi/approvals/"+row.ID+"/resolve", `{"approve":false,"note":"请改用只读接口核对"}`)
	if status != 200 || resolved["note"] != "请改用只读接口核对" || resolved["approval"].(map[string]any)["status"] != approvalStatusRejected ||
		resolved["approval"].(map[string]any)["note"] != "请改用只读接口核对" || resolved["approval"].(map[string]any)["gate_decision_id"] != gateID {
		t.Fatalf("resolve = %d %s", status, raw)
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), "已拒绝") || !strings.Contains(err.Error(), "审批说明：请改用只读接口核对") {
		t.Fatalf("agent text = %v", err)
	}
	if status, _, _ := f.do("POST", "/api/webapi/approvals/"+row.ID+"/resolve", `{"approve":true}`); status != 409 {
		t.Fatalf("second resolve = %d", status)
	}
	deny := requireAudit(t, c, "approval.deny", 1)
	if detail := auditDetail(t, deny); detail["note"] != "请改用只读接口核对" {
		t.Fatalf("deny audit = %v", detail)
	}
	status, gates, raw := f.do("GET", "/api/webapi/gate-decisions?task_id=t1&status=rejected", "")
	items := gates["items"].([]any)
	if status != 200 || len(items) != 1 {
		t.Fatalf("gate list = %d %s", status, raw)
	}
	item := items[0].(map[string]any)
	if item["id"] != gateID || item["status"] != approvalStatusRejected || item["note"] != "请改用只读接口核对" || item["decided_by"] != gateDecidedBuiltin || item["rule_id"] != "cmd.rm" ||
		item["approval"].(map[string]any)["id"] != row.ID || item["model"] != nil {
		t.Fatalf("gate item = %v", item)
	}
	for _, query := range []string{"?status=pending", "?status=rule_denied", "?outcome=allow", "?q=nothing-here"} {
		if _, gates, _ := f.do("GET", "/api/webapi/gate-decisions"+query, ""); len(gates["items"].([]any)) != 0 {
			t.Fatalf("filter %s = %v", query, gates)
		}
	}
	if _, gates, _ := f.do("GET", "/api/webapi/gate-decisions?q=TMP/WORK&tool=bash&decided_by=builtin&outcome=review", ""); len(gates["items"].([]any)) != 1 {
		t.Fatalf("combined filter = %v", gates)
	}
	for _, query := range []string{"?status=bogus", "?tool=ftp", "?outcome=judge", "?decided_by=x", "?cursor=zz", "?limit=0"} {
		if status, _, _ := f.do("GET", "/api/webapi/gate-decisions"+query, ""); status != 400 {
			t.Fatalf("bad filter %s = %d", query, status)
		}
	}
	// 规则草稿（审批与拦截记录）。
	if status, body, raw := f.do("GET", "/api/webapi/approvals/"+row.ID+"/rule-draft?action=deny", ""); status != 200 ||
		body["draft"].(map[string]any)["name"] != "拒绝 rm（/tmp/work/）" || body["draft"].(map[string]any)["scope_id"] != "t1" {
		t.Fatalf("approval draft = %d %s", status, raw)
	}
	if status, body, raw := f.do("GET", "/api/webapi/gate-decisions/"+gateID+"/rule-draft", ""); status != 200 || body["draft"].(map[string]any)["source_approval_id"] != row.ID ||
		body["draft"].(map[string]any)["action"] != gateAllow {
		t.Fatalf("gate draft = %d %s", status, raw)
	}
	if status, _, _ := f.do("GET", "/api/webapi/approvals/"+row.ID+"/rule-draft?action=judge", ""); status != 400 {
		t.Fatal("bad draft action")
	}
	if _, err := c.store.sysORM(t).NewUpdate().Table("webapi_approvals").Set("summary = ?", approvalUnscrubbed).Where("id = ?", row.ID).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := f.do("GET", "/api/webapi/approvals/"+row.ID+"/rule-draft", ""); status != 422 {
		t.Fatalf("unscrubbed draft = %d", status)
	}
	// 批准（带说明）：执行；说明存档，不进 Agent 结果。
	done = startReview(t, h, t.Context(), task.InitialSessionID, "note-2", "bash", `{"command":"rm -rf /tmp/work/build2"}`)
	pending = waitOpsPending(t, h, task.InitialSessionID)
	row = approvalByOperation(t, c, pending.GetOperation().GetOperationId())
	if status, resolved, raw := f.do("POST", "/api/webapi/approvals/"+row.ID+"/resolve", `{"approve":true,"note":"临时目录，可以删"}`); status != 200 || resolved["approval"].(map[string]any)["status"] != approvalStatusApproved {
		t.Fatalf("approve = %d %s", status, raw)
	}
	if err := <-done; err != nil {
		t.Fatalf("approved run = %v", err)
	}
	if detail := auditDetail(t, requireAudit(t, c, "approval.approve", 1)); detail["note"] != "临时目录，可以删" {
		t.Fatalf("approve audit = %v", detail)
	}
}

// 无人值守（计划任务）：需人工的调用立即拒绝、不挂起；记拦截记录、审计与通知（开关关时不登记）；非计划任务照常挂起。
func TestUnattendedAutoReject(t *testing.T) {
	f, task, h := opsApprovalFixture(t, false, `"notify_approval":true`)
	c := f.capability
	seedRow(t, c.store, "webapi_schedule_runs", map[string]any{"id": "run-1", "asset_id": "a1", "task_id": "t1", "status": ScheduleRunLaunched})
	if status, body, raw := f.do("GET", "/api/webapi/tasks/t1", ""); status != 200 || body["unattended"] != true {
		t.Fatalf("task view = %d %s", status, raw)
	}
	start := time.Now()
	done := startReview(t, h, t.Context(), task.InitialSessionID, "auto-1", "bash", `{"command":"rm -rf /tmp/x"}`)
	var err error
	select {
	case err = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("unattended call waited for approval")
	}
	if err == nil || !strings.Contains(err.Error(), unattendedDenyText) || time.Since(start) > 3*time.Second {
		t.Fatalf("unattended = %v", err)
	}
	if pending := h.capability.approvals.Pending(task.InitialSessionID); len(pending) != 0 {
		t.Fatalf("unattended suspended: %v", pending)
	}
	rows := gateRowsOf(t, c)
	if len(rows) != 1 || rows[0].Outcome != gateDeny || rows[0].DecidedBy != gateDecidedUnattended || rows[0].WouldBe != gateReview || rows[0].ApprovalID != "" ||
		!strings.HasPrefix(rows[0].Reason, "无人值守自动拒绝：") {
		t.Fatalf("gate rows = %+v", rows)
	}
	audit := requireAudit(t, c, "approval.auto_reject", 1)
	if audit.Actor != auditActorSystem || audit.TaskID != "t1" || audit.AssetID != "a1" || audit.TargetID != rows[0].ID {
		t.Fatalf("auto reject audit = %+v", audit)
	}
	items := opsNotifications(t, c, NotifyKindApprovalAutoRejected)
	if len(items) != 1 || items[0].DedupeKey != notifyKeyAutoReject+rows[0].ID || items[0].TaskID != "t1" || items[0].Status != NotifyQueued {
		t.Fatalf("notifications = %+v", items)
	}
	f.deliver()
	markdowns := wecomMarkdowns(f.wecom)
	if len(markdowns) != 1 || !strings.Contains(markdowns[0], "**【无人值守自动拒绝】") || !strings.Contains(markdowns[0], "> 命令：rm -rf /tmp/x") ||
		!strings.Contains(markdowns[0], "[查看审批记录](https://hub.example.test/?page=approvals&tab=log)") {
		t.Fatalf("markdown = %v", markdowns)
	}
	if _, gates, _ := f.do("GET", "/api/webapi/gate-decisions?status=auto_rejected", ""); len(gates["items"].([]any)) != 1 || gates["items"].([]any)[0].(map[string]any)["status"] != "auto_rejected" {
		t.Fatalf("auto rejected list = %v", gates)
	}
	// webapi_http：记未发送 review_denied。
	done = startReview(t, h, t.Context(), task.InitialSessionID, "auto-http", "webapi_http", `{"method":"POST","url":"https://api.example.test/api/items"}`)
	if err := <-done; err == nil || !strings.Contains(err.Error(), unattendedDenyText) {
		t.Fatalf("unattended http = %v", err)
	}
	if items := opsNotifications(t, c, NotifyKindApprovalAutoRejected); len(items) != 2 {
		t.Fatalf("http auto reject notification: %+v", items)
	}
	evidence, err := c.store.evidenceList(t.Context(), "t1", 10, "", "")
	if err != nil || len(evidence) != 1 || evidence[0].Status != requestReviewDenied || evidence[0].Sent.Bool || !strings.Contains(evidence[0].Reason, "无人值守") {
		t.Fatalf("unattended evidence = %+v %v", evidence, err)
	}
	// 无人值守拒绝不触发未决保护：同一轮后续模型调用照常。
	if blocked, err := c.store.unresolvedTurn(t.Context(), task.InitialSessionID, "ops-turn"); err != nil || blocked {
		t.Fatalf("unattended reject blocks turn: %v %v", blocked, err)
	}
	// 开关关闭：不登记通知（拦截记录与审计照常）。
	f.configure(notifySettingsBody(f.wecom.webhook(), false, "https://hub.example.test", `"notify_approval":false`))
	done = startReview(t, h, t.Context(), task.InitialSessionID, "auto-2", "write", `{"path":"/tmp/a.txt","content":"x"}`)
	if err := <-done; err == nil {
		t.Fatal("unattended write executed")
	}
	if items := opsNotifications(t, c, NotifyKindApprovalAutoRejected); len(items) != 2 {
		t.Fatalf("notify off registered: %+v", items)
	}
	requireAudit(t, c, "approval.auto_reject", 3)
	// 试一试显示无人值守。
	if status, value, raw := f.do("POST", "/api/webapi/approval-rules/test", `{"tool":"command","input":"rm -rf /tmp/x","task_id":"t1"}`); status != 200 || value["outcome"] != gateDeny || value["unattended"] != true {
		t.Fatalf("test unattended = %d %s", status, raw)
	}
	// 非计划任务照常挂起。
	if status, _, raw := f.do("PUT", "/api/webapi/assets/a1/tasks/t3", ""); status != 201 {
		t.Fatalf("launch t3 = %d %s", status, raw)
	}
	t3, _ := c.store.Get(t.Context(), "t3")
	useHighRisk(t, c, "t3")
	done = startReview(t, h, t.Context(), t3.InitialSessionID, "attended-1", "bash", `{"command":"rm -rf /tmp/x"}`)
	pending := waitOpsPending(t, h, t3.InitialSessionID)
	h.resolve(t, t3.InitialSessionID, pending.GetOperation().GetOperationId(), false)
	if err := <-done; err == nil || !strings.Contains(err.Error(), "已拒绝") {
		t.Fatalf("attended = %v", err)
	}
}

// AP 定调：审批默认不开；high_risk 只拦硬规则，软规则默认停用、显式启用后命中；无状态行＝按类别默认。
func TestApprovalDefaultsOffAndSoftBuiltinsDisabled(t *testing.T) {
	f := newNotifyFixture(t)
	f.plainTask("t1")
	c := f.capability
	if policy, err := c.store.policyForTask(t.Context(), "t1"); err != nil || policy.Approval != ApprovalOff || !policy.IsDefault {
		t.Fatalf("no-record policy = %+v %v", policy, err)
	}
	decide := func(approval, method, path string) gateDecision {
		return c.store.gateDecide(t.Context(), "t1", approval, httpGateInput(t, method, "https://api.example.test"+path, ""))
	}
	// 默认 off：DELETE 也不拦。
	if got := decide(ApprovalOff, "DELETE", "/api/items/1"); got.Outcome != gateAllow {
		t.Fatalf("off DELETE = %+v", got)
	}
	// high_risk：软规则（破坏性关键词）默认不拦；硬规则 DELETE 仍拦；普通 GET/POST、普通命令不进审批。
	if got := decide(ApprovalHighRisk, "POST", "/api/password/reset"); got.Outcome != gateAllow {
		t.Fatalf("high_risk password reset = %+v", got)
	}
	if got := decide(ApprovalHighRisk, "DELETE", "/api/items/1"); got.Outcome != gateReview || got.RuleID != builtinHTTPDelete {
		t.Fatalf("high_risk DELETE = %+v", got)
	}
	for _, path := range []string{"/api/items", "/api/orders?status=open"} {
		for _, method := range []string{"GET", "POST", "PUT"} {
			if got := decide(ApprovalHighRisk, method, path); got.Outcome != gateAllow {
				t.Fatalf("high_risk %s %s = %+v", method, path, got)
			}
		}
	}
	for _, command := range []string{"curl -s -X POST http://api.example.test/api/items -d '{\"a\":1}'", "curl http://api.example.test/api/items/1/remove", "nmap -sV -p 80,443 api.example.test",
		"python3 exploit_check.py --target http://api.example.test", "sqlmap -u 'http://api.example.test/item?id=1' --batch", `bash -c "echo $X"`, "playwright click s1 '#delete'", "katana -u http://api.example.test -aff"} {
		if got := c.store.gateDecide(t.Context(), "t1", ApprovalHighRisk, gateInput{Tool: ruleToolCommand, Command: command}); got.Outcome != gateAllow {
			t.Errorf("high_risk %s = %+v", command, got)
		}
	}
	if got := c.store.gateDecide(t.Context(), "t1", ApprovalHighRisk, gateInput{Tool: ruleToolCommand, Command: "rm -rf /tmp/x"}); got.Outcome != gateReview {
		t.Fatalf("high_risk rm = %+v", got)
	}
	// 列表：enabled/default_enabled 按类别。
	_, list, _ := f.do("GET", "/api/webapi/approval-rules", "")
	for _, item := range list["builtins"].([]any) {
		builtin := item.(map[string]any)
		hard := builtin["class"] == ruleClassHard
		if builtin["enabled"] != hard || builtin["default_enabled"] != hard {
			t.Fatalf("builtin default = %v", builtin)
		}
	}
	// 显式启用软规则后命中；显式停用硬规则后不命中；审计 from 取类别默认。
	if status, _, raw := f.do("PUT", "/api/webapi/approval-builtins/"+builtinHTTPSignal, `{"enabled":true}`); status != 200 {
		t.Fatalf("enable = %d %s", status, raw)
	}
	if detail := auditDetail(t, requireAudit(t, c, "approval_rule.builtin", 1)); detail["from"] != false || detail["to"] != true {
		t.Fatalf("builtin audit = %v", detail)
	}
	if got := decide(ApprovalHighRisk, "POST", "/api/password/reset"); got.Outcome != gateReview || got.RuleID != builtinHTTPSignal {
		t.Fatalf("enabled signal = %+v", got)
	}
	if status, _, _ := f.do("PUT", "/api/webapi/approval-builtins/"+builtinHTTPDelete, `{"enabled":false}`); status != 200 {
		t.Fatal("disable hard")
	}
	if got := decide(ApprovalHighRisk, "DELETE", "/api/items/1"); got.Outcome != gateAllow {
		t.Fatalf("disabled DELETE = %+v", got)
	}
	_, list, _ = f.do("GET", "/api/webapi/approval-rules?tool=http", "")
	for _, item := range list["builtins"].([]any) {
		builtin := item.(map[string]any)
		if builtin["id"] == builtinHTTPSignal && (builtin["enabled"] != true || builtin["default_enabled"] != false) ||
			builtin["id"] == builtinHTTPDelete && (builtin["enabled"] != false || builtin["default_enabled"] != true) {
			t.Fatalf("explicit state = %v", builtin)
		}
	}
	// 资产缺省档位 off。
	f.createAsset("a1")
	if _, asset, _ := f.do("GET", "/api/webapi/assets/a1", ""); asset["approval"] != ApprovalOff {
		t.Fatalf("asset default approval = %v", asset["approval"])
	}
}

// 纠正 3：tool.before 放行后、Execute 发送前复核时规则已变为“需人工”且本调用未获批 → 记不阻断的 denied（sent=false），
// 不进未决集合、同一轮后续模型调用照常；tool.before 已挂起并获批的照常发送。
func TestHTTPRecheckReviewRecordsNonBlockingDenied(t *testing.T) {
	capability, tool, task, inv, count, _ := newHTTPToolFixture(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	tool.approvals = capability.approvals
	h := newApprovalHarness(t, capability)
	// tool.before 判放行（默认 off、无规则）；在工具执行前（tool.before 之后）新增一条全局人工规则，模拟两次判定之间规则变更。
	inv.CallID = "recheck-1"
	result, err := h.execute(t.Context(), inv, "webapi_http", `{"method":"POST","url":"`+task.Origins[0]+`/api/items"}`, func(ctx context.Context, arguments string) (*aop.ToolResult, error) {
		insertRule(t, capability, ruleRow("ar_review_post", ruleScopeGlobal, "", ruleToolHTTP, gateReview, ruleMatch{Methods: []string{"POST"}}))
		return tool.Execute(ctx, arguments)
	})
	if err != nil || count.Load() != 0 || !strings.Contains(coretool.ResultText(result), `"status":"denied"`) || !strings.Contains(coretool.ResultText(result), reviewRecheckDenied) {
		t.Fatalf("recheck = %v %s count=%d", err, coretool.ResultText(result), count.Load())
	}
	items, err := capability.store.evidenceList(t.Context(), task.ID, 10, "", "")
	if err != nil || len(items) != 1 || items[0].Status != "denied" || !items[0].Sent.Valid || items[0].Sent.Bool || !strings.Contains(items[0].Reason, "规则 ar_review_post") {
		t.Fatalf("recheck evidence = %+v %v", items, err)
	}
	if blocked, err := capability.store.unresolvedTurn(t.Context(), inv.SessionID, inv.TurnID); err != nil || blocked {
		t.Fatalf("recheck blocks turn: %v %v", blocked, err)
	}
	// 同 turn 后续模型调用不被未决保护拒绝（直接调用该 ModelRequestPolicy 订阅）。
	registry := corehooks.New()
	set, err := extension.New(extension.Provided[*corehooks.Registry](registry), coretool.NewToolRegistry(), capability.ToolExtension())
	if err != nil {
		t.Fatal(err)
	}
	if err := set.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = set.Close(context.Background()) })
	policy, err := agenthooks.ModelRequestPolicy.Emit(t.Context(), registry, agenthooks.ModelRequestEvent{ContextEvent: agenthooks.ContextEvent{SessionID: inv.SessionID, TurnID: inv.TurnID}})
	if err != nil || policy.Deny != nil {
		t.Fatalf("model request after recheck denied: %+v %v", policy, err)
	}
	// 同一请求重新发起：tool.before 挂起，获批后发送。
	inv.CallID = "recheck-2"
	done := make(chan error, 1)
	go func() {
		_, err := h.execute(t.Context(), inv, "webapi_http", `{"method":"POST","url":"`+task.Origins[0]+`/api/items"}`, tool.Execute)
		done <- err
	}()
	pending := h.waitPending(t, task.InitialSessionID)
	h.resolve(t, task.InitialSessionID, pending.GetOperation().GetOperationId(), true)
	if err := <-done; err != nil || count.Load() != 1 {
		t.Fatalf("approved resend = %v count=%d", err, count.Load())
	}
}
