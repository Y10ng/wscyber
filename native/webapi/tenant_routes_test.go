package webapi

import (
	"context"
	"crypto/cipher"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	aop "github.com/chainreactors/cyber/aop"
	"github.com/chainreactors/cyber/core/operation"
	types "github.com/chainreactors/cyber/core/types"
	webservice "github.com/chainreactors/cyber/pkg/web/service"
)

// P5b 两租户入口测试（native/TENANCY.md §4.2、§7.2、§2.4）。全部为中性合成数据（example.test）。
//
// 租户 A（default）里经 HTTP 建出每类路由要用的对象；租户 B（t-beta）的身份以 A 的路径 ID 访问
// 每一条 webapi 路由（从 Capability.Routes 枚举）：要么 404（与不存在相同），要么是不带路径 ID
// 的列表/设置/静态路由、响应里不含 A 的任何标识。新加路由忘了登记租户分类或泄露数据都会失败。

const tenantBeta = "t-beta"

// strictIdentity 关掉测试回退身份：本测试里每个请求必须带显式身份（与生产一致）。
func strictIdentity(t *testing.T) {
	t.Helper()
	previous := testFallbackIdentity
	testFallbackIdentity = nil
	t.Cleanup(func() { testFallbackIdentity = previous })
}

// addTenantRow 以 system("") 插一个租户（P7 之前没有管理接口）。
func addTenantRow(t *testing.T, store *taskStore, id string) {
	t.Helper()
	if _, err := store.sysORM(t).NewRaw(`INSERT INTO tenants (id, name, created_at) VALUES (?, ?, '2026-11-28T00:00:00Z') ON CONFLICT DO NOTHING`, id, "租户 "+id).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
}

type tenantFixture struct {
	*globalFixture
}

// newTenantFixture：种子数据由测试直接写库（fixture 的 exec/session 助手按 default 租户）；
// 走 HTTP 的请求一律带显式身份，处理器内无身份即报错（strictIdentity 在 seed 之后打开）。
func newTenantFixture(t *testing.T) *tenantFixture {
	f := newGlobalFixture(t)
	addTenantRow(t, f.cap.store, tenantBeta)
	return &tenantFixture{f}
}

func asTenant(ctx context.Context, tenant string) context.Context {
	return webservice.WithSystem(ctx, tenant)
}

func asAllTenants(ctx context.Context) context.Context {
	return webservice.WithIdentity(ctx, webservice.Identity{Role: identityRoleAdmin})
}

// call 以给定身份 ctx 访问一条路由。
func (f *tenantFixture) call(identity func(context.Context) context.Context, method, path, body string) (int, string) {
	f.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request = request.WithContext(identity(request.Context()))
	recorder := httptest.NewRecorder()
	f.mux.ServeHTTP(recorder, request)
	return recorder.Code, recorder.Body.String()
}

func (f *tenantFixture) asA(method, path, body string) (int, string) {
	return f.call(func(ctx context.Context) context.Context { return asTenant(ctx, identityDefaultTenant) }, method, path, body)
}

func (f *tenantFixture) asB(method, path, body string) (int, string) {
	return f.call(func(ctx context.Context) context.Context { return asTenant(ctx, tenantBeta) }, method, path, body)
}

func (f *tenantFixture) asAll(method, path, body string) (int, string) {
	return f.call(asAllTenants, method, path, body)
}

func (f *tenantFixture) must(status int, raw string, want ...int) {
	f.t.Helper()
	if !slices.Contains(want, status) {
		f.t.Fatalf("status = %d want %v: %s", status, want, raw)
	}
}

// seedTenantA 在 A 里建出全部路由要用的对象，返回路径参数值。
func (f *tenantFixture) seedTenantA() map[string]string {
	f.t.Helper()
	return f.seedAs(func(ctx context.Context) context.Context { return asTenant(ctx, identityDefaultTenant) })
}

// seedAs 以给定身份（default 租户内）建出全部路由要用的对象：根对象（资产、任务、会话、代理档、规则）经 HTTP/存储
// 以该身份写入，子表行直接写库、随父行继承租户与所有者（P6a2 同租户两用户测试复用）。
func (f *tenantFixture) seedAs(identity func(context.Context) context.Context) map[string]string {
	f.t.Helper()
	ctxA := identity(context.Background())
	asA := func(method, path, body string) (int, string) { return f.call(identity, method, path, body) }
	status, raw := asA("PUT", "/api/webapi/assets/A-ASSET", `{"name":"甲方资产","origins":["https://alpha.example.test"]}`)
	f.must(status, raw, 201)
	status, raw = asA("PUT", "/api/webapi/assets/A-ASSET/credentials/A-CRED", `{"label":"演示账号","username":"alpha-user","secret":"alpha-Secret-1"}`)
	f.must(status, raw, 200)
	status, raw = asA("PUT", "/api/webapi/assets/A-ASSET/schedule", `{"cron":"0 3 * * *"}`)
	f.must(status, raw, 201)
	status, raw = asA("PUT", "/api/webapi/tasks/A-TASK", validBody("甲方已知信息", "甲方目标", `"https://alpha.example.test"`))
	f.must(status, raw, 201)
	var created SaveResult
	_ = json.Unmarshal([]byte(raw), &created)
	session := created.Task.InitialSessionID
	if err := f.native.CreateSession(ctxA, sessionRecordFor(session)); err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT INTO webapi_asset_tasks (task_id, asset_id, created_at) VALUES ('A-TASK', 'A-ASSET', '2026-11-20T00:00:00Z')`)
	f.finding("AF", "A-TASK", "甲方候选", "GET", "https://alpha.example.test/api/orders/1", "2026-11-20T01:00:00Z")
	f.verify("A-VER", "A-TASK", "AF", "s-a-ver", "supported", "2026-11-20T02:00:00Z")
	f.retest("A-RET", "A-TASK", "AF", "s-a-ret", "reproducible", "2026-11-20T03:00:00Z")
	f.report("A-REP", "A-TASK", "s-a-rep", "AF", "2026-11-20T04:00:00Z", "甲方报告", "2026-11-20T04:10:00Z")
	f.exec(`INSERT INTO webapi_requests (id, task_id, session_id, turn_id, call_id, fingerprint, method, url, status, reason, preview, preview_truncated, capture_truncated, flow_pb, created_at)
		VALUES ('A-EVID', 'A-TASK', ?, 't', 'c', 'fp-a', 'GET', 'https://alpha.example.test/', 'completed', '', ''::bytea, false, false, ''::bytea, '2026-11-20T00:10:00Z')`, session)
	f.exec(`INSERT INTO webapi_egress_flows (id, task_id, session_id, turn_id, call_id, tool, method, url, host, decision, error, flow_pb, request_bytes, response_bytes, preview_truncated, created_at)
		VALUES ('A-FLOW', 'A-TASK', ?, 't', 'c', 'bash', 'GET', 'https://alpha.example.test/', 'alpha.example.test', 'allowed', '', ''::bytea, 0, 0, false, '2026-11-20T00:11:00Z')`, session)
	if _, err := f.cap.store.boardProposeOracles(ctxA, "A-TASK", "model", session, []boardOracleProposal{{question: "甲方问题", category: "authz", priority: "high"}}, activityAt("2026-11-20T00:20:00Z")); err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT INTO webapi_notifications (id, dedupe_key, kind, task_id, finding_id, verification_id, vuln_id, status, attempts, last_error, created_at)
		VALUES ('A-NOTE', 'finding:wf_AF', 'new', 'A-TASK', 'wf_AF', 'A-VER', '', 'pending_confirm', 0, '', '2026-11-20T05:00:00Z')`)
	f.exec(`INSERT INTO webapi_approvals (id, operation_id, task_id, session_id, parent_session_id, turn_id, call_id, tool, summary, reason, status, decided_by, status_reason, hub_instance, created_at, expires_at)
		VALUES ('A-APPR', 'op-a', 'A-TASK', ?, '', 't', 'c', 'bash', '甲方命令', '演示', 'pending', '', '', 'hub-x', '2026-11-20T06:00:00Z', '2099-01-01T00:00:00Z')`, session)
	f.exec(`INSERT INTO webapi_gate_decisions (id, task_id, session_id, parent_session_id, turn_id, call_id, tool, summary, outcome, decided_by, rule_id, rule_name, would_be, reason, approval_id, model_json, created_at)
		VALUES ('A-GATE', 'A-TASK', ?, '', 't', 'c', 'bash', '甲方命令', 'deny', 'builtin', '', '', '', '演示', '', '', '2026-11-20T06:10:00Z')`, session)
	status, raw = asA("POST", "/api/webapi/proxies", `{"name":"甲方代理","type":"http","host":"proxy.alpha.example.test","port":8080}`)
	f.must(status, raw, 201)
	var proxy ProxyView
	_ = json.Unmarshal([]byte(raw), &proxy)
	status, raw = asA("POST", "/api/webapi/approval-rules", `{"name":"甲方规则","scope":"global","tool":"command","action":"deny","match":{"programs":["alpha-tool"]}}`)
	f.must(status, raw, 201)
	var rule struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal([]byte(raw), &rule)
	vulnID := ""
	status, raw = asA("GET", "/api/webapi/assets/A-ASSET/vulns", "")
	f.must(status, raw, 200)
	var assetVulns struct {
		Vulns []struct {
			ID string `json:"id"`
		} `json:"vulns"`
	}
	_ = json.Unmarshal([]byte(raw), &assetVulns)
	if len(assetVulns.Vulns) > 0 {
		vulnID = assetVulns.Vulns[0].ID
	}
	if vulnID == "" || proxy.ID == "" || rule.ID == "" {
		f.t.Fatalf("seed ids: vuln=%q proxy=%q rule=%q", vulnID, proxy.ID, rule.ID)
	}
	return map[string]string{
		"task": "A-TASK", "asset": "A-ASSET", "session": session, "finding": "wf_AF", "revision": "wfr_AF",
		"verification": "A-VER", "retest": "A-RET", "report": "A-REP", "evidence": "A-EVID", "flow": "A-FLOW",
		"cid": "A-CRED", "vuln": vulnID, "proxy": proxy.ID, "rule": rule.ID, "notification": "A-NOTE",
		"approval": "A-APPR", "gate": "A-GATE", "run": "run-none", "number": "O-001",
	}
}

// routePath 把路由 Pattern 填成 A 的对象路径。
func routePath(pattern string, ids map[string]string) (method, path string) {
	method, path, _ = strings.Cut(pattern, " ")
	first := strings.HasPrefix(path, "/api/webapi/assets/") || strings.HasPrefix(path, "/api/webapi/vulns/") || strings.HasPrefix(path, "/api/webapi/proxies/") ||
		strings.HasPrefix(path, "/api/webapi/notifications/") || strings.HasPrefix(path, "/api/webapi/approvals/") || strings.HasPrefix(path, "/api/webapi/approval-rules/") ||
		strings.HasPrefix(path, "/api/webapi/gate-decisions/")
	idFor := ids["task"]
	switch {
	case strings.HasPrefix(path, "/api/webapi/assets/"):
		idFor = ids["asset"]
	case strings.HasPrefix(path, "/api/webapi/proxies/"):
		idFor = ids["proxy"]
	case strings.HasPrefix(path, "/api/webapi/notifications/"):
		idFor = ids["notification"]
	case strings.HasPrefix(path, "/api/webapi/approvals/"):
		idFor = ids["approval"]
	case strings.HasPrefix(path, "/api/webapi/approval-rules/"):
		idFor = ids["rule"]
	case strings.HasPrefix(path, "/api/webapi/gate-decisions/"):
		idFor = ids["gate"]
	}
	_ = first
	replacements := map[string]string{
		"{id}": idFor, "{finding_id}": ids["finding"], "{revision_id}": ids["revision"], "{verification_id}": ids["verification"],
		"{retest_id}": ids["retest"], "{report_id}": ids["report"], "{evidence_id}": ids["evidence"], "{flow_id}": ids["flow"],
		"{cid}": ids["cid"], "{vid}": ids["vuln"], "{key}": ids["vuln"], "{number}": "1", "{task_id}": "A-TASK-LAUNCH",
		"{rule_id}": "cmd.dynamic", "{run_id}": ids["run"],
	}
	for key, value := range replacements {
		path = strings.ReplaceAll(path, key, value)
	}
	return method, path
}

// 不带 A 的路径 ID、需要特别带查询参数的读路由。
var tenantRouteQuery = map[string]string{
	"GET /api/webapi/tasks/{id}/reports/{report_id}/export": "?format=markdown",
	"GET /api/webapi/vulns/{key}/card/export":               "?format=markdown",
	"GET /api/webapi/tasks":                                 "?session_id=%s",
	"GET /api/webapi/verifications":                         "?session_id=s-a-ver",
	"GET /api/webapi/retests":                               "?session_id=s-a-ret",
	"GET /api/webapi/reports":                               "?session_id=s-a-rep",
}

// 合法请求体（处理器先校验请求体时，校验失败的 400 会掩盖租户检查，这里给出能走到读记录的最小体）。
var tenantRouteBody = map[string]string{
	"PUT /api/webapi/tasks/{id}":                                                       validBody("乙方信息", "乙方目标", `"https://beta.example.test"`),
	"PUT /api/webapi/tasks/{id}/policy":                                                `{"scope":"origins","approval":"off"}`,
	"PUT /api/webapi/tasks/{id}/auto-verify":                                           `{"enabled":false}`,
	"PUT /api/webapi/tasks/{id}/scenario":                                              `{"scenario":"webapi_pentest"}`,
	"PUT /api/webapi/tasks/{id}/egress":                                                `{"mode":"direct"}`,
	"POST /api/webapi/tasks/{id}/repeater/send":                                        `{"target":{"url":"https://alpha.example.test/"},"raw_base64":"R0VUIC8gSFRUUC8xLjENCkhvc3Q6IGFscGhhLmV4YW1wbGUudGVzdA0KDQo="}`,
	"POST /api/webapi/tasks/{id}/board/oracles":                                        `{"question":"乙方问题","category":"authz","priority":"high"}`,
	"PUT /api/webapi/tasks/{id}/board/oracles/{number}":                                `{"status":"open"}`,
	"PUT /api/webapi/tasks/{id}/findings/{finding_id}/verifications/{verification_id}": `{"source_revision_id":"wfr_AF"}`,
	"PUT /api/webapi/tasks/{id}/findings/{finding_id}/retests/{retest_id}":             `{"source_revision_id":"wfr_AF"}`,
	"PUT /api/webapi/tasks/{id}/reports/{report_id}":                                   `{"items":[{"finding_id":"wf_AF","revision_id":"wfr_AF","verification_ids":[]}]}`,
	"POST /api/webapi/session-kinds":                                                   `{"session_ids":["%s"]}`,
	"PUT /api/webapi/vulns/{key}/triage":                                               `{"severity":"high"}`,
	"POST /api/webapi/vulns/export":                                                    `{"keys":["%v"],"format":"markdown"}`,
	"PUT /api/webapi/assets/{id}":                                                      `{"name":"乙方改名","origins":["https://beta.example.test"]}`,
	"PUT /api/webapi/assets/{id}/credentials/{cid}":                                    `{"label":"乙方","username":"beta","secret":"beta-Secret-1"}`,
	"PUT /api/webapi/assets/{id}/tasks/{task_id}":                                      `{"objective":"乙方目标"}`,
	"PUT /api/webapi/assets/{id}/schedule":                                             `{"cron":"0 4 * * *"}`,
	"PUT /api/webapi/assets/{id}/vulns/{vid}":                                          `{"title":"乙方标题"}`,
	"PUT /api/webapi/assets/{id}/vulns/{vid}/members/{finding_id}":                     `{}`,
	"POST /api/webapi/assets/{id}/vulns/{vid}/merge":                                   `{"from":"x"}`,
	"POST /api/webapi/proxies/{id}/test":                                               `{"url":"https://alpha.example.test/"}`,
	"PUT /api/webapi/proxies/{id}":                                                     `{"name":"乙方","type":"http","host":"proxy.beta.example.test","port":8080}`,
	"POST /api/webapi/approvals/{id}/resolve":                                          `{"approve":false}`,
	"PUT /api/webapi/approval-rules/{id}":                                              `{"name":"乙方","scope":"global","tool":"command","action":"deny","match":{"programs":["beta-tool"]}}`,
}

// 租户 B 访问时可以是 2xx 的路由：没有 A 的路径 ID（列表/汇总/租户设置/静态/B 自己的新建）。
// 这些路由的响应体不得含 A 的任何标识。
var tenantRouteNoPathID = map[string]bool{
	"GET /api/webapi/tasks": true, "GET /api/webapi/scenarios": true, "GET /api/webapi/verifications": true,
	"GET /api/webapi/retests": true, "GET /api/webapi/reports": true, "POST /api/webapi/session-kinds": true,
	"GET /api/webapi/usage": true, "GET /api/webapi/task-list": true, "GET /api/webapi/vulns": true,
	"POST /api/webapi/vulns/export": true, "GET /api/webapi/vuln-sla": true, "PUT /api/webapi/vuln-sla": true,
	"GET /api/webapi/report-list": true, "GET /api/webapi/overview": true, "GET /api/webapi/assets": true,
	"GET /api/webapi/schedules": true, "GET /api/webapi/proxies": true, "POST /api/webapi/proxies": true,
	"GET /api/webapi/settings/egress": true, "PUT /api/webapi/settings/egress": true, "GET /api/webapi/notify/wecom": true,
	"PUT /api/webapi/notify/wecom": true, "POST /api/webapi/notify/wecom/test": true, "GET /api/webapi/notifications": true,
	"GET /api/webapi/audit": true, "GET /api/webapi/approvals": true, "GET /api/webapi/approval-rules": true,
	"POST /api/webapi/approval-rules": true, "POST /api/webapi/approval-rules/test": true, "PUT /api/webapi/approval-builtins/{rule_id}": true,
	"GET /api/webapi/gate-decisions": true, "GET /api/webapi/judge": true, "PUT /api/webapi/judge": true, "POST /api/webapi/judge/test": true,
	"GET /api/webapi/schedule-runs/{run_id}/followups": true,
}

// 客户端指定 ID 的新建路由：B 用 A 已占用的 ID → 409 id_taken（TENANCY §2.4）。
var tenantRouteIDTaken = map[string]bool{
	"PUT /api/webapi/tasks/{id}":  true,
	"PUT /api/webapi/assets/{id}": true,
	"PUT /api/webapi/tasks/{id}/findings/{finding_id}/verifications/{verification_id}": false, // 任务先 404
}

func TestTenantRoutesCrossTenantNotFound(t *testing.T) {
	f := newTenantFixture(t)
	ids := f.seedTenantA()
	strictIdentity(t)
	marks := regexp.MustCompile(`A-TASK|A-ASSET|A-CRED|wf_AF|A-VER|A-RET|A-REP|A-EVID|A-FLOW|A-NOTE|A-APPR|A-GATE|甲方|alpha|` + regexp.QuoteMeta(ids["session"]) + `|` + regexp.QuoteMeta(ids["proxy"]) + `|` + regexp.QuoteMeta(ids["rule"]))
	routes := f.cap.Routes(nil)
	if len(routes) != len(routeTenancies) {
		t.Fatalf("routes = %d, routeTenancies = %d：每条路由必须登记租户分类", len(routes), len(routeTenancies))
	}
	for _, route := range routes {
		if _, ok := routeTenancies[route.Pattern]; !ok {
			t.Errorf("路由 %s 未登记租户分类（route_tenancy.go）", route.Pattern)
		}
		if platformRoute(route.Pattern) {
			continue // 平台管理（用户管理）另见 admin_users_test.go
		}
		method, path := routePath(route.Pattern, ids)
		if query, ok := tenantRouteQuery[route.Pattern]; ok {
			if strings.Contains(query, "%s") {
				query = fmt.Sprintf(query, ids["session"])
			}
			path += query
		}
		body := tenantRouteBody[route.Pattern]
		if strings.Contains(body, "%s") {
			body = fmt.Sprintf(body, ids["session"])
		}
		if strings.Contains(body, "%v") {
			body = fmt.Sprintf(body, ids["vuln"])
		}
		t.Run(route.Pattern, func(t *testing.T) {
			status, raw := f.asB(method, path, body)
			switch {
			case tenantRouteIDTaken[route.Pattern]:
				if status != http.StatusConflict || !strings.Contains(raw, `"id_taken"`) {
					t.Fatalf("B 用 A 的 ID 新建 = %d %s, want 409 id_taken", status, raw)
				}
			case tenantRouteNoPathID[route.Pattern]:
				if status >= 500 {
					t.Fatalf("B = %d %s", status, raw)
				}
			default:
				if status != http.StatusNotFound {
					t.Fatalf("B 访问 A 的对象 = %d %s, want 404", status, raw)
				}
			}
			if marks.MatchString(raw) {
				t.Fatalf("B 的响应含 A 的数据：%s", raw)
			}
		})
	}
	// 同一组带路径 ID 的读路由，A 自己读是 2xx：B 的 404 来自租户隔离，而不是路径或种子错。
	for _, route := range routes {
		method, _, _ := strings.Cut(route.Pattern, " ")
		if method != "GET" || tenantRouteNoPathID[route.Pattern] || route.Pattern == "GET /api/webapi/scenarios" || platformRoute(route.Pattern) {
			continue
		}
		_, path := routePath(route.Pattern, ids)
		if query, ok := tenantRouteQuery[route.Pattern]; ok {
			if strings.Contains(query, "%s") {
				query = fmt.Sprintf(query, ids["session"])
			}
			path += query
		}
		if strings.HasSuffix(path, "/image.png") || strings.Contains(path, "/card/curl") || strings.Contains(path, "/notify/preview") || strings.Contains(path, "/egress/A-FLOW") || strings.Contains(path, "/evidence/A-EVID") || strings.Contains(path, "/rule-draft") || strings.Contains(path, "/board/oracles") {
			continue // 种子是最小行（无 Flow 内容、无 Webhook、非 http 工具），这些详情另有专门测试
		}
		if status, raw := f.asA("GET", path, ""); status != http.StatusOK {
			t.Errorf("A GET %s（%s）= %d %s", path, route.Pattern, status, raw)
		}
	}
	// A 自己仍能读（证明 404 不是因为路径错）。
	for _, path := range []string{"/api/webapi/tasks/A-TASK", "/api/webapi/assets/A-ASSET", "/api/webapi/tasks/A-TASK/evidence/A-EVID",
		"/api/webapi/tasks/A-TASK/findings/wf_AF", "/api/webapi/proxies/" + ids["proxy"], "/api/webapi/vulns/" + ids["vuln"] + "/card"} {
		if status, raw := f.asA("GET", path, ""); status != 200 {
			t.Errorf("A GET %s = %d %s", path, status, raw)
		}
	}
}

// 全部租户视图（admin 未选租户）：R 汇总见两租户；T 先选租户 409；A 按记录租户执行（TENANCY §7.2）。
func TestTenantAllTenantsView(t *testing.T) {
	f := newTenantFixture(t)
	strictIdentity(t)
	for tenant, origin := range map[string]string{identityDefaultTenant: "https://alpha.example.test", tenantBeta: "https://beta.example.test"} {
		identity := func(ctx context.Context) context.Context { return asTenant(ctx, tenant) }
		status, raw := f.call(identity, "PUT", "/api/webapi/tasks/T-"+tenant, validBody("已知 "+tenant, "目标 "+tenant, `"`+origin+`"`))
		f.must(status, raw, 201)
		status, raw = f.call(identity, "PUT", "/api/webapi/assets/AS-"+tenant, `{"name":"资产 `+tenant+`","origins":["`+origin+`"]}`)
		f.must(status, raw, 201)
	}
	// R：列表两条。
	var list taskListResponse
	status, raw := f.asAll("GET", "/api/webapi/task-list", "")
	f.must(status, raw, 200)
	_ = json.Unmarshal([]byte(raw), &list)
	if got := taskIDs(list.Items); !strings.Contains(got, "T-default") || !strings.Contains(got, "T-t-beta") {
		t.Fatalf("全部租户视图任务列表 = %s", got)
	}
	// 各租户自己只见自己的一条。
	status, raw = f.asB("GET", "/api/webapi/task-list", "")
	f.must(status, raw, 200)
	if strings.Contains(raw, "T-default") || !strings.Contains(raw, "T-t-beta") {
		t.Fatalf("B 任务列表 = %s", raw)
	}
	// T：新建与租户设置先选租户。
	for _, call := range []struct{ method, path, body string }{
		{"PUT", "/api/webapi/tasks/T-new", validBody("x", "y", `"https://new.example.test"`)},
		{"PUT", "/api/webapi/assets/AS-new", `{"name":"新资产","origins":["https://new.example.test"]}`},
		{"PUT", "/api/webapi/vuln-sla", `{"critical_days":1,"high_days":2,"medium_days":3,"low_days":4}`},
		{"GET", "/api/webapi/vuln-sla", ""},
		{"POST", "/api/webapi/proxies", `{"name":"代理","type":"http","host":"proxy.example.test","port":8080}`},
		{"PUT", "/api/webapi/notify/wecom", `{"enabled":false}`},
		{"PUT", "/api/webapi/judge", `{"enabled":false,"source":"research_model"}`},
		{"POST", "/api/webapi/approval-rules", `{"name":"规则","scope":"global","tool":"command","action":"deny","match":{"programs":["x"]}}`},
		{"PUT", "/api/webapi/approval-builtins/cmd.dynamic", `{"enabled":true}`},
	} {
		if status, raw := f.asAll(call.method, call.path, call.body); status != http.StatusConflict || !strings.Contains(raw, "tenant_required") {
			t.Errorf("全部租户视图 %s %s = %d %s, want 409 tenant_required", call.method, call.path, status, raw)
		}
	}
	// A：对既有记录操作按记录租户执行——改 B 的资产、改 B 任务的策略，落 B 租户。
	status, raw = f.asAll("PUT", "/api/webapi/assets/AS-t-beta", `{"name":"资产 t-beta 改名","origins":["https://beta.example.test"]}`)
	f.must(status, raw, 200)
	status, raw = f.asAll("PUT", "/api/webapi/tasks/T-t-beta/policy", `{"scope":"unrestricted","approval":"off"}`)
	f.must(status, raw, 200)
	var policyTenant, auditTenant string
	db := f.cap.store.sysORM(t)
	if err := db.NewRaw(`SELECT tenant_id FROM webapi_task_policies WHERE task_id = 'T-t-beta'`).Scan(t.Context(), &policyTenant); err != nil || policyTenant != tenantBeta {
		t.Fatalf("policy tenant = %q %v", policyTenant, err)
	}
	if err := db.NewRaw(`SELECT tenant_id FROM webapi_audit_events WHERE asset_id = 'AS-t-beta' AND action LIKE 'asset.%' ORDER BY at DESC LIMIT 1`).Scan(t.Context(), &auditTenant); err != nil || auditTenant != tenantBeta {
		t.Fatalf("audit tenant = %q %v", auditTenant, err)
	}
	// 已存在任务的幂等 PUT（A 类）：按记录租户回放。
	status, raw = f.asAll("PUT", "/api/webapi/tasks/T-t-beta", validBody("已知 t-beta", "目标 t-beta", `"https://beta.example.test"`))
	f.must(status, raw, 200)
	// 访问密钥不带租户头（system("")）对既有记录同样按记录租户执行。
	sysAll := func(ctx context.Context) context.Context { return webservice.WithSystem(ctx, "") }
	status, raw = f.call(sysAll, "PUT", "/api/webapi/tasks/T-t-beta/auto-verify", `{"enabled":false}`)
	f.must(status, raw, 200)
	var autoTenant string
	if err := db.NewRaw(`SELECT tenant_id FROM webapi_task_auto_verify WHERE task_id = 'T-t-beta'`).Scan(t.Context(), &autoTenant); err != nil || autoTenant != tenantBeta {
		t.Fatalf("auto-verify tenant = %q %v", autoTenant, err)
	}
	// 访问密钥不带租户头（system("")）与全部租户视图同样处理。
	noTenant := func(ctx context.Context) context.Context { return webservice.WithSystem(ctx, "") }
	if status, raw := f.call(noTenant, "PUT", "/api/webapi/tasks/T-sys", validBody("x", "y", `"https://sys.example.test"`)); status != http.StatusConflict || !strings.Contains(raw, "tenant_required") {
		t.Fatalf("system(\"\") 新建任务 = %d %s", status, raw)
	}
}

// 客户端指定 ID 撞库（TENANCY §2.4）：他租户已占用 → 409 id_taken；同租户沿用原有幂等/冲突语义。
func TestTenantClientIDTaken(t *testing.T) {
	f := newTenantFixture(t)
	ids := f.seedTenantA()
	strictIdentity(t)
	for _, call := range []struct{ name, path, body string }{
		{"task", "/api/webapi/tasks/A-TASK", validBody("乙方信息", "乙方目标", `"https://beta.example.test"`)},
		{"asset", "/api/webapi/assets/A-ASSET", `{"name":"乙方资产","origins":["https://beta.example.test"]}`},
	} {
		if status, raw := f.asB("PUT", call.path, call.body); status != http.StatusConflict || !strings.Contains(raw, `"id_taken"`) {
			t.Errorf("%s: B 用 A 的 ID = %d %s", call.name, status, raw)
		}
	}
	// B 自己的资产下用 A 的凭据 ID、A 的任务 ID 发起。
	status, raw := f.asB("PUT", "/api/webapi/assets/B-ASSET", `{"name":"乙方资产","origins":["https://beta.example.test"]}`)
	f.must(status, raw, 201)
	if status, raw := f.asB("PUT", "/api/webapi/assets/B-ASSET/credentials/"+ids["cid"], `{"label":"乙方","username":"beta","secret":"beta-Secret-1"}`); status != http.StatusConflict || !strings.Contains(raw, `"id_taken"`) {
		t.Errorf("credential: %d %s", status, raw)
	}
	if status, raw := f.asB("PUT", "/api/webapi/assets/B-ASSET/tasks/A-TASK", `{"objective":"乙方目标"}`); status != http.StatusConflict || !strings.Contains(raw, `id_taken`) {
		t.Errorf("asset launch task id: %d %s", status, raw)
	}
	// B 自己任务下用 A 的验证/复测/报告 ID。
	status, raw = f.asB("PUT", "/api/webapi/tasks/B-TASK", validBody("乙方信息", "乙方目标", `"https://beta.example.test"`))
	f.must(status, raw, 201)
	f.findingIn(tenantBeta, "BF", "B-TASK")
	for _, call := range []struct{ name, path, body string }{
		{"verification", "/api/webapi/tasks/B-TASK/findings/wf_BF/verifications/" + ids["verification"], `{"source_revision_id":"wfr_BF"}`},
		{"retest", "/api/webapi/tasks/B-TASK/findings/wf_BF/retests/" + ids["retest"], `{"source_revision_id":"wfr_BF"}`},
		{"report", "/api/webapi/tasks/B-TASK/reports/" + ids["report"], `{"items":[{"finding_id":"wf_BF","revision_id":"wfr_BF","verification_ids":[]}]}`},
	} {
		if status, raw := f.asB("PUT", call.path, call.body); status != http.StatusConflict || !strings.Contains(raw, `"id_taken"`) {
			t.Errorf("%s: %d %s", call.name, status, raw)
		}
	}
	// A 自己的数据没被动过。
	var name string
	if err := f.cap.store.sysORM(t).NewRaw(`SELECT name FROM webapi_assets WHERE id = 'A-ASSET'`).Scan(t.Context(), &name); err != nil || name != "甲方资产" {
		t.Fatalf("A 资产 = %q %v", name, err)
	}
}

// findingIn 以指定租户身份写一个候选（含当前修订）。
func (f *tenantFixture) findingIn(tenant, name, taskID string) {
	f.t.Helper()
	ctx := asTenant(context.Background(), tenant)
	payload := `{"canonical":"{}","content":{"title":"乙方候选","description":"演示","steps":[]},"evidence":[]}`
	if _, err := f.cap.store.db().ExecContext(ctx, `INSERT INTO webapi_findings (id, task_id, number, status, current_revision, current_revision_id, created_at, updated_at) VALUES (?, ?, 1, 'candidate', 1, ?, '2026-11-20T00:00:00Z', '2026-11-20T00:00:00Z')`,
		"wf_"+name, taskID, "wfr_"+name); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.cap.store.db().ExecContext(ctx, `INSERT INTO webapi_finding_revisions (id, finding_id, task_id, number, revision, session_id, turn_id, call_id, payload_json, title, created_at) VALUES (?, ?, ?, 1, 1, 's', 't', 'c', ?, '乙方候选', '2026-11-20T00:00:00Z')`,
		"wfr_"+name, "wf_"+name, taskID, payload); err != nil {
		f.t.Fatal(err)
	}
}

// 单行设置与密文 AAD（TENANCY §2.4、§3.4）：两租户各一行，互不可见；Webhook 密文挪到他租户行无法解密；
// default 租户的旧常量 AAD 密文仍可读。
func TestTenantSettingsAndSecretAAD(t *testing.T) {
	f := newTenantFixture(t)
	strictIdentity(t)
	for tenant, days := range map[string]int{identityDefaultTenant: 3, tenantBeta: 9} {
		identity := func(ctx context.Context) context.Context { return asTenant(ctx, tenant) }
		body := fmt.Sprintf(`{"critical_days":%d,"high_days":10,"medium_days":30,"low_days":90}`, days)
		status, raw := f.call(identity, "PUT", "/api/webapi/vuln-sla", body)
		f.must(status, raw, 200)
		status, raw = f.call(identity, "PUT", "/api/webapi/notify/wecom", `{"enabled":true,"webhook":"https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=`+tenant+`"}`)
		f.must(status, raw, 200)
	}
	for tenant, days := range map[string]float64{identityDefaultTenant: 3, tenantBeta: 9} {
		identity := func(ctx context.Context) context.Context { return asTenant(ctx, tenant) }
		_, raw := f.call(identity, "GET", "/api/webapi/vuln-sla", "")
		var sla map[string]any
		_ = json.Unmarshal([]byte(raw), &sla)
		if sla["critical_days"] != days {
			t.Fatalf("%s SLA = %s", tenant, raw)
		}
		_, raw = f.call(identity, "GET", "/api/webapi/notify/wecom", "")
		if strings.Contains(raw, "无法解密") || !strings.Contains(raw, `"has_webhook":true`) {
			t.Fatalf("%s webhook view = %s", tenant, raw)
		}
	}
	// 把 B 的密文挪到 A 的行：AAD 绑定租户，A 解不开。
	db := f.cap.store.sysORM(t)
	if _, err := db.NewRaw(`UPDATE webapi_notify_settings SET webhook_cipher = (SELECT webhook_cipher FROM webapi_notify_settings WHERE tenant_id = ?) WHERE tenant_id = ?`, tenantBeta, identityDefaultTenant).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, raw := f.asA("GET", "/api/webapi/notify/wecom", ""); !strings.Contains(raw, "无法解密") {
		t.Fatalf("挪过去的密文不应可解：%s", raw)
	}
	// default 的旧常量 AAD 密文（P5b 前写入）仍可读。
	aead, err := f.cap.secrets.load(false)
	if err != nil {
		t.Fatal(err)
	}
	legacy := legacyWebhookCipher(t, aead, "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=legacy")
	if _, err := db.NewRaw(`UPDATE webapi_notify_settings SET webhook_cipher = ? WHERE tenant_id = ?`, legacy, identityDefaultTenant).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
	if plain, err := openWebhook(aead, identityDefaultTenant, legacy); err != nil || !strings.Contains(plain, "key=legacy") {
		t.Fatalf("legacy default webhook = %q %v", plain, err)
	}
	if _, err := openWebhook(aead, tenantBeta, legacy); err == nil {
		t.Fatal("旧常量 AAD 只对 default 租户回退")
	}
	// 判断模型密钥同理。
	sealed, err := sealWithAAD(aead, judgeKeyAAD(tenantBeta), "judge-key-beta")
	if err != nil {
		t.Fatal(err)
	}
	if key, err := f.cap.judgeAPIKey(judgeSettingsModel{APIKeyCipher: sealed, TenantID: tenantBeta}); err != nil || key != "judge-key-beta" {
		t.Fatalf("judge key beta = %q %v", key, err)
	}
	if _, err := f.cap.judgeAPIKey(judgeSettingsModel{APIKeyCipher: sealed, TenantID: identityDefaultTenant}); err == nil {
		t.Fatal("判断密钥挪到他租户不应可解")
	}
}

// 无身份收紧（TENANCY §3.7）：既无显式身份也无调用上下文 → errNoIdentity；调用上下文按会话推断租户；
// 中间件之外直接调处理器 → 401。
func TestTenantStoreIdentityRules(t *testing.T) {
	f := newTenantFixture(t)
	strictIdentity(t)
	if _, err := f.cap.store.Get(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "无身份") {
		t.Fatalf("无身份读取 = %v", err)
	}
	if status, raw := f.do("GET", "/api/webapi/task-list", ""); status != http.StatusInternalServerError && status != http.StatusUnauthorized {
		t.Fatalf("无身份请求 = %d %s", status, raw)
	}
	// B 建任务 + 会话；节点调用上下文（只有 session_id）推断出 B。
	status, raw := f.asB("PUT", "/api/webapi/tasks/B-TASK", validBody("乙方", "乙方", `"https://beta.example.test"`))
	f.must(status, raw, 201)
	var created SaveResult
	_ = json.Unmarshal([]byte(raw), &created)
	if err := f.native.CreateSession(asTenant(context.Background(), tenantBeta), sessionRecordFor(created.Task.InitialSessionID)); err != nil {
		t.Fatal(err)
	}
	f.cap.store.sessionTenants.Clear()
	ctx := invocationCtx(created.Task.InitialSessionID)
	identity, err := f.cap.store.identityFor(ctx)
	if err != nil || identity.TenantID != tenantBeta || identity.Role != identityRoleSystem {
		t.Fatalf("会话推断 = %+v %v", identity, err)
	}
	task, err := f.cap.store.taskForSession(ctx, created.Task.InitialSessionID)
	if err != nil || task == nil || task.ID != "B-TASK" {
		t.Fatalf("推断身份读任务 = %+v %v", task, err)
	}
	// 子 Agent 会话（Hub 无会话行）经 webapi_task_subsessions 推断。
	if _, err := f.cap.store.db().ExecContext(asTenant(context.Background(), tenantBeta), `INSERT INTO webapi_task_subsessions (session_id, task_id, parent_session_id, parent_call_id, oracle_id, agent_name, status, stop_reason, error, created_at) VALUES ('b-sub', 'B-TASK', ?, 'c', '', 'oracle_explorer', 'running', '', '', '2026-11-20T00:00:00Z')`, created.Task.InitialSessionID); err != nil {
		t.Fatal(err)
	}
	if tenant, err := f.cap.store.sessionTenant(context.Background(), "b-sub"); err != nil || tenant != tenantBeta {
		t.Fatalf("子会话推断 = %q %v", tenant, err)
	}
	// 未知会话：system("")，按会话精确查询查不到（非任务会话）。
	if identity, err := f.cap.store.identityFor(invocationCtx("no-such-session")); err != nil || identity.TenantID != "" {
		t.Fatalf("未知会话 = %+v %v", identity, err)
	}
}

func sessionRecordFor(id string) *types.SessionRecord {
	return &types.SessionRecord{Session: &aop.Session{Id: id, NodeId: "node-a", State: "open"}}
}

func invocationCtx(sessionID string) context.Context {
	return operation.ContextWithInvocation(context.Background(), operation.Invocation{SessionID: sessionID, TurnID: "t", CallID: "c"})
}

// legacyWebhookCipher 用 P5b 前的常量 AAD 加密（模拟已有预览数据）。
func legacyWebhookCipher(t *testing.T, aead cipher.AEAD, plain string) string {
	t.Helper()
	sealed, err := sealWithAAD(aead, []byte(notifyWebhookAAD), plain)
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}
