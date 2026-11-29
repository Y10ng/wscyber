package webapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	webservice "github.com/chainreactors/cyber/pkg/web/service"
)

// P6a2 同租户两用户（native/TENANCY.md §15）：default 租户的普通用户 alice 建出全部路由要用的对象，同租户的 carol
// 以 alice 的路径 ID 访问每一条 webapi 路由（从 Capability.Routes 枚举）：业务数据 404 / id_taken / 列表不含；
// 租户共享设置（代理档、本租户范围规则、SLA、企业微信、默认出口、判断模型、内置开关）双方可改；管理员看全部、
// 按记录操作落记录所有者。全部为中性合成数据（example.test）。

const (
	ownerAlice = "u-alice"
	ownerCarol = "u-carol"
	ownerAdmin = "u-admin"
)

func asUser(tenant, user string) func(context.Context) context.Context {
	return func(ctx context.Context) context.Context {
		return webservice.WithIdentity(ctx, webservice.Identity{Role: identityRoleUser, TenantID: tenant, UserID: user})
	}
}

func asAdmin(tenant string) func(context.Context) context.Context {
	return func(ctx context.Context) context.Context {
		return webservice.WithIdentity(ctx, webservice.Identity{Role: identityRoleAdmin, TenantID: tenant, UserID: ownerAdmin})
	}
}

// addUserRows 写演示用户行（后台所有者可用性核对读 users 表；所有者列本身不引用 users）。
func addUserRows(t *testing.T, store *taskStore) {
	t.Helper()
	if _, err := store.sysORM(t).NewRaw(`INSERT INTO users (id, tenant_id, username, display_name, role, password_hash, created_at, updated_at) VALUES
(?, NULL, 'admin', '管理员', 'admin', 'x', '2026-11-28T00:00:00.000Z', 'x'),
(?, 'default', 'alice', 'Alice', 'user', 'x', '2026-11-28T00:00:01.000Z', 'x'),
(?, 'default', 'carol', 'Carol', 'user', 'x', '2026-11-28T00:00:02.000Z', 'x') ON CONFLICT DO NOTHING`, ownerAdmin, ownerAlice, ownerCarol).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// ownerOfRow 以 system("") 读一行的 owner_user_id（NULL 为 "<NULL>"）。
func ownerOfRow(t *testing.T, store *taskStore, query string, args ...any) string {
	t.Helper()
	var owner *string
	if err := store.sysORM(t).NewRaw(query, args...).Scan(t.Context(), &owner); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	if owner == nil {
		return "<NULL>"
	}
	return *owner
}

// 租户共享对象的路由：同租户他人能读写（另有 TestOwnerSharedSettingsBothUsers），不在 404 表驱动里。
func sharedObjectRoute(pattern string) bool {
	return strings.Contains(pattern, "/api/webapi/proxies/{id}") || strings.Contains(pattern, "/api/webapi/approval-rules/{id}")
}

func TestOwnerRoutesSameTenantNotFound(t *testing.T) {
	f := newTenantFixture(t)
	addUserRows(t, f.cap.store)
	ids := f.seedAs(asUser(identityDefaultTenant, ownerAlice))
	strictIdentity(t)
	if got := ownerOfRow(t, f.cap.store, `SELECT owner_user_id FROM webapi_tasks WHERE id = 'A-TASK'`); got != ownerAlice {
		t.Fatalf("种子任务所有者 %s", got)
	}
	if got := ownerOfRow(t, f.cap.store, `SELECT owner_user_id FROM chat_sessions WHERE id = ?`, ids["session"]); got != ownerAlice {
		t.Fatalf("种子会话所有者 %s", got)
	}
	carol := func(method, path, body string) (int, string) {
		return f.call(asUser(identityDefaultTenant, ownerCarol), method, path, body)
	}
	// alice 名下对象的标识（租户共享的代理档/规则不在内：同租户本就共用）。
	marks := regexp.MustCompile(`A-TASK|A-ASSET|A-CRED|wf_AF|A-VER|A-RET|A-REP|A-EVID|A-FLOW|A-NOTE|A-APPR|A-GATE|甲方资产|甲方候选|甲方报告|甲方目标|甲方已知|甲方命令|alpha-user|https://alpha\.example\.test|` + regexp.QuoteMeta(ids["session"]))
	routes := f.cap.Routes(nil)
	if len(routes) != len(routeTenancies) {
		t.Fatalf("routes = %d, routeTenancies = %d", len(routes), len(routeTenancies))
	}
	checked := 0
	for _, route := range routes {
		if sharedObjectRoute(route.Pattern) || platformRoute(route.Pattern) {
			continue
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
		checked++
		t.Run(route.Pattern, func(t *testing.T) {
			status, raw := carol(method, path, body)
			switch {
			case tenantRouteIDTaken[route.Pattern]:
				if status != http.StatusConflict || !strings.Contains(raw, `"id_taken"`) {
					t.Fatalf("carol 用 alice 的 ID 新建 = %d %s, want 409 id_taken", status, raw)
				}
			case tenantRouteNoPathID[route.Pattern]:
				if status >= 500 {
					t.Fatalf("carol = %d %s", status, raw)
				}
			default:
				if status != http.StatusNotFound {
					t.Fatalf("carol 访问 alice 的对象 = %d %s, want 404", status, raw)
				}
			}
			if marks.MatchString(raw) {
				t.Fatalf("carol 的响应含 alice 的数据：%s", raw)
			}
		})
	}
	if checked < 100 {
		t.Fatalf("只核对了 %d 条路由", checked)
	}
	// 对照：alice 与管理员读同一组带路径 ID 的读路由都是 2xx（carol 的 404 来自所有者隔离）。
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
			continue
		}
		for name, identity := range map[string]func(context.Context) context.Context{"alice": asUser(identityDefaultTenant, ownerAlice), "admin": asAdmin(identityDefaultTenant), "admin(全部租户)": asAdmin("")} {
			if status, raw := f.call(identity, "GET", path, ""); status != http.StatusOK {
				t.Errorf("%s GET %s（%s）= %d %s", name, path, route.Pattern, status, raw)
			}
		}
	}
	// 列表：carol 的任务/资产/漏洞/通知/审批/用量列表不含 alice 的；alice 与管理员的含。
	for _, path := range []string{"/api/webapi/task-list", "/api/webapi/assets", "/api/webapi/vulns", "/api/webapi/notifications", "/api/webapi/approvals", "/api/webapi/usage", "/api/webapi/gate-decisions", "/api/webapi/overview"} {
		_, raw := carol("GET", path, "")
		if marks.MatchString(raw) {
			t.Errorf("carol %s 含 alice 的数据：%s", path, raw)
		}
	}
	for _, path := range []string{"/api/webapi/task-list", "/api/webapi/assets", "/api/webapi/notifications", "/api/webapi/approvals"} {
		for name, identity := range map[string]func(context.Context) context.Context{"alice": asUser(identityDefaultTenant, ownerAlice), "admin": asAdmin(identityDefaultTenant)} {
			if _, raw := f.call(identity, "GET", path, ""); !marks.MatchString(raw) {
				t.Errorf("%s %s 应含 alice 的数据：%s", name, path, raw)
			}
		}
	}
	// 列表项带所有者（管理员界面按用户区分，P7b）。
	_, raw := f.call(asAdmin(identityDefaultTenant), "GET", "/api/webapi/task-list", "")
	if !strings.Contains(raw, `"owner_user_id":"`+ownerAlice+`"`) {
		t.Errorf("任务列表项应带 owner_user_id：%s", raw)
	}
	_, raw = f.call(asAdmin(identityDefaultTenant), "GET", "/api/webapi/assets/A-ASSET", "")
	if !strings.Contains(raw, `"owner_user_id":"`+ownerAlice+`"`) {
		t.Errorf("资产应带 owner_user_id：%s", raw)
	}
	// alice 的数据没被 carol 动过。
	var name string
	if err := f.cap.store.sysORM(t).NewRaw(`SELECT name FROM webapi_assets WHERE id = 'A-ASSET'`).Scan(t.Context(), &name); err != nil || name != "甲方资产" {
		t.Fatalf("alice 资产 = %q %v", name, err)
	}
	// 节点侧会话推断带所有者：alice 研究会话里的工具调用落在 alice 名下。
	f.cap.store.sessionTenants.Clear()
	identity, err := f.cap.store.identityFor(invocationCtx(ids["session"]))
	if err != nil || identity.TenantID != identityDefaultTenant || identity.OwnerID != ownerAlice || identity.Role != identityRoleSystem {
		t.Fatalf("会话推断 = %+v %v", identity, err)
	}
	// 普通用户不能代表他人落库（编程错误即拒绝）。
	if _, err := f.cap.store.Get(webservice.WithIdentity(t.Context(), webservice.Identity{Role: identityRoleUser, TenantID: identityDefaultTenant, UserID: ownerCarol, OwnerID: ownerAlice}), "A-TASK"); err == nil {
		t.Fatal("user 身份 OwnerID≠UserID 应报错")
	}
}

// 管理员按记录操作（TENANCY §15.5）：落记录所有者（新任务/会话在所有者名下、用所有者的模型），审计 actor 是管理员；
// 管理员在所选租户里新建＝自己的；全部租户视图同样按记录所有者。
func TestOwnerAdminActsAsRecordOwner(t *testing.T) {
	f := newTenantFixture(t)
	addUserRows(t, f.cap.store)
	ids := f.seedAs(asUser(identityDefaultTenant, ownerAlice))
	strictIdentity(t)
	admin := func(method, path, body string) (int, string) {
		return f.call(asAdmin(identityDefaultTenant), method, path, body)
	}
	status, raw := admin("PUT", "/api/webapi/tasks/A-TASK/policy", `{"scope":"unrestricted","approval":"off"}`)
	f.must(status, raw, 200)
	var actor, owner string
	if err := f.cap.store.sysORM(t).NewRaw(`SELECT actor_user_id, owner_user_id FROM webapi_audit_events WHERE action = 'task.policy' AND task_id = 'A-TASK' ORDER BY at DESC LIMIT 1`).Scan(t.Context(), &actor, &owner); err != nil {
		t.Fatal(err)
	}
	if actor != "" && actor != ownerAdmin || owner != ownerAlice {
		t.Fatalf("管理员改 alice 任务策略的审计 actor=%q owner=%q", actor, owner)
	}
	// 从 alice 的资产发起任务：新任务与会话归 alice。
	status, raw = admin("PUT", "/api/webapi/assets/A-ASSET/tasks/T-BY-ADMIN", `{"objective":"管理员代发起"}`)
	f.must(status, raw, 200, 201, 202)
	if got := ownerOfRow(t, f.cap.store, `SELECT owner_user_id FROM webapi_tasks WHERE id = 'T-BY-ADMIN'`); got != ownerAlice {
		t.Fatalf("管理员从 alice 资产发起的任务所有者 %s", got)
	}
	session := ""
	if err := f.cap.store.sysORM(t).NewRaw(`SELECT initial_session_id FROM webapi_tasks WHERE id = 'T-BY-ADMIN'`).Scan(t.Context(), &session); err != nil {
		t.Fatal(err)
	}
	if got := f.launcher.openOwners[session]; got != ownerAlice {
		t.Fatalf("会话应以 alice（所有者）身份开启，得 %q", got)
	}
	// 全部租户视图下对 alice 的候选发起验证：验证归 alice。
	status, raw = f.call(asAdmin(""), "PUT", "/api/webapi/tasks/A-TASK/findings/wf_AF/verifications/V-BY-ADMIN", `{"source_revision_id":"wfr_AF"}`)
	f.must(status, raw, 200, 201, 202)
	if got := ownerOfRow(t, f.cap.store, `SELECT owner_user_id FROM webapi_verifications WHERE id = 'V-BY-ADMIN'`); got != ownerAlice {
		t.Fatalf("验证所有者 %s", got)
	}
	// （验证接口只落库，会话由前端随后经 WS 以当前连接身份开启；管理员连接按会话/记录所有者落库见 cmd/wscyber-hub 测试。）
	// alice 看得到管理员代她发起的任务，carol 看不到。
	if status, _ := f.call(asUser(identityDefaultTenant, ownerAlice), "GET", "/api/webapi/tasks/T-BY-ADMIN", ""); status != 200 {
		t.Fatalf("alice 读管理员代发起的任务 = %d", status)
	}
	if status, _ := f.call(asUser(identityDefaultTenant, ownerCarol), "GET", "/api/webapi/tasks/T-BY-ADMIN", ""); status != 404 {
		t.Fatalf("carol 读 alice 的任务 = %d", status)
	}
	// 管理员在所选租户里新建任务：归管理员自己，普通用户都看不到。
	status, raw = admin("PUT", "/api/webapi/tasks/T-ADMIN-OWN", validBody("管理员", "管理员目标", `"https://admin.example.test"`))
	f.must(status, raw, 201)
	if got := ownerOfRow(t, f.cap.store, `SELECT owner_user_id FROM webapi_tasks WHERE id = 'T-ADMIN-OWN'`); got != ownerAdmin {
		t.Fatalf("管理员新建任务所有者 %s", got)
	}
	if status, _ := f.call(asUser(identityDefaultTenant, ownerAlice), "GET", "/api/webapi/tasks/T-ADMIN-OWN", ""); status != 404 {
		t.Fatalf("alice 读管理员的任务 = %d", status)
	}
	// 访问密钥（system + 租户头）建的任务无所有者：只有管理员/system 看得到。
	status, raw = f.call(func(ctx context.Context) context.Context { return asTenant(ctx, identityDefaultTenant) }, "PUT", "/api/webapi/tasks/T-BEARER", validBody("脚本", "脚本目标", `"https://script.example.test"`))
	f.must(status, raw, 201)
	if got := ownerOfRow(t, f.cap.store, `SELECT owner_user_id FROM webapi_tasks WHERE id = 'T-BEARER'`); got != "<NULL>" {
		t.Fatalf("访问密钥建的任务所有者 %s", got)
	}
	if status, _ := f.call(asUser(identityDefaultTenant, ownerAlice), "GET", "/api/webapi/tasks/T-BEARER", ""); status != 404 {
		t.Fatalf("alice 读无主任务 = %d", status)
	}
	if status, _ := admin("GET", "/api/webapi/tasks/T-BEARER", ""); status != 200 {
		t.Fatalf("管理员读无主任务 = %d", status)
	}
	// 访问密钥对 alice 的资产发起任务（按记录）：新任务归 alice。
	status, raw = f.call(func(ctx context.Context) context.Context { return asTenant(ctx, identityDefaultTenant) }, "PUT", "/api/webapi/assets/A-ASSET/tasks/T-BEARER-ASSET", `{"objective":"脚本代发起"}`)
	f.must(status, raw, 200, 201, 202)
	if got := ownerOfRow(t, f.cap.store, `SELECT owner_user_id FROM webapi_tasks WHERE id = 'T-BEARER-ASSET'`); got != ownerAlice {
		t.Fatalf("访问密钥从 alice 资产发起的任务所有者 %s", got)
	}
	_ = ids
}

// 租户共享设置（TENANCY §15.1）：alice 与 carol 都能读、都能改；代理档引用数与规则命中数按全租户统计（只回计数）；
// 共享设置的审计对本租户成员都可见，业务对象的审计只给所有者。
func TestOwnerSharedSettingsBothUsers(t *testing.T) {
	f := newTenantFixture(t)
	addUserRows(t, f.cap.store)
	strictIdentity(t)
	alice := func(method, path, body string) (int, string) {
		return f.call(asUser(identityDefaultTenant, ownerAlice), method, path, body)
	}
	carol := func(method, path, body string) (int, string) {
		return f.call(asUser(identityDefaultTenant, ownerCarol), method, path, body)
	}
	decode := func(raw string) map[string]any {
		var value map[string]any
		_ = json.Unmarshal([]byte(raw), &value)
		return value
	}
	// SLA：alice 改、carol 读到并再改、alice 读到。
	status, raw := alice("PUT", "/api/webapi/vuln-sla", `{"critical_days":2,"high_days":10,"medium_days":30,"low_days":90}`)
	f.must(status, raw, 200)
	if _, raw := carol("GET", "/api/webapi/vuln-sla", ""); decode(raw)["critical_days"] != float64(2) {
		t.Fatalf("carol 读 SLA：%s", raw)
	}
	status, raw = carol("PUT", "/api/webapi/vuln-sla", `{"critical_days":4,"high_days":10,"medium_days":30,"low_days":90}`)
	f.must(status, raw, 200)
	if _, raw := alice("GET", "/api/webapi/vuln-sla", ""); decode(raw)["critical_days"] != float64(4) {
		t.Fatalf("alice 读 carol 改的 SLA：%s", raw)
	}
	// 企业微信、判断模型、内置开关：双方都能改。
	status, raw = alice("PUT", "/api/webapi/notify/wecom", `{"enabled":true,"webhook":"https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=shared"}`)
	f.must(status, raw, 200)
	if _, raw := carol("GET", "/api/webapi/notify/wecom", ""); !strings.Contains(raw, `"has_webhook":true`) {
		t.Fatalf("carol 读企业微信：%s", raw)
	}
	status, raw = carol("PUT", "/api/webapi/notify/wecom", `{"enabled":false}`)
	f.must(status, raw, 200)
	status, raw = carol("PUT", "/api/webapi/judge", `{"enabled":false,"source":"research_model"}`)
	f.must(status, raw, 200)
	status, raw = alice("PUT", "/api/webapi/approval-builtins/cmd.dynamic", `{"enabled":true}`)
	f.must(status, raw, 200)
	_, raw = carol("GET", "/api/webapi/approval-rules", "")
	var builtins struct {
		Builtins []struct {
			ID      string `json:"id"`
			Enabled bool   `json:"enabled"`
		} `json:"builtins"`
	}
	_ = json.Unmarshal([]byte(raw), &builtins)
	for _, rule := range builtins.Builtins {
		if rule.ID == "cmd.dynamic" && !rule.Enabled {
			t.Fatalf("carol 应看到 alice 打开的内置开关：%s", raw)
		}
	}
	// 代理档：alice 建、carol 改名；默认出口 carol 设成 alice 建的代理档。
	status, raw = alice("POST", "/api/webapi/proxies", `{"name":"共享代理","type":"http","host":"proxy.shared.example.test","port":8080}`)
	f.must(status, raw, 201)
	proxyID, _ := decode(raw)["id"].(string)
	status, raw = carol("PUT", "/api/webapi/proxies/"+proxyID, `{"name":"共享代理（改）","type":"http","host":"proxy.shared.example.test","port":8080}`)
	f.must(status, raw, 200)
	status, raw = carol("PUT", "/api/webapi/settings/egress", `{"default_proxy_id":"`+proxyID+`"}`)
	f.must(status, raw, 200)
	status, raw = alice("PUT", "/api/webapi/settings/egress", `{"default_proxy_id":""}`)
	f.must(status, raw, 200)
	// 引用计数按全租户：alice 的资产引用该代理档 → carol 删不掉（409 in_use，只回计数）。
	status, raw = alice("PUT", "/api/webapi/assets/AL-ASSET", `{"name":"alice 资产","origins":["https://alice.example.test"],"egress_proxy":{"mode":"proxy","proxy_id":"`+proxyID+`"}}`)
	f.must(status, raw, 201)
	status, raw = carol("DELETE", "/api/webapi/proxies/"+proxyID, "")
	if status != http.StatusConflict || !strings.Contains(raw, `"in_use"`) || !strings.Contains(raw, `"assets":1`) || strings.Contains(raw, "AL-ASSET") {
		t.Fatalf("carol 删被 alice 引用的代理档 = %d %s", status, raw)
	}
	if _, raw := carol("GET", "/api/webapi/proxies/"+proxyID, ""); !strings.Contains(raw, `"assets":1`) {
		t.Fatalf("carol 看到的引用数应含 alice 的资产：%s", raw)
	}
	// 本租户范围规则：alice 建、carol 改；命中数按全租户。
	status, raw = alice("POST", "/api/webapi/approval-rules", `{"name":"共享规则","scope":"global","tool":"command","action":"deny","match":{"programs":["shared-tool"]}}`)
	f.must(status, raw, 201)
	ruleID, _ := decode(raw)["id"].(string)
	status, raw = carol("PUT", "/api/webapi/approval-rules/"+ruleID, `{"name":"共享规则（改）","scope":"global","tool":"command","action":"deny","match":{"programs":["shared-tool"]}}`)
	f.must(status, raw, 200)
	status, raw = alice("PUT", "/api/webapi/tasks/AL-TASK", validBody("alice", "alice 目标", `"https://alice.example.test"`))
	f.must(status, raw, 201)
	f.execAs(asTenant(context.Background(), identityDefaultTenant), `INSERT INTO webapi_gate_decisions (id, task_id, session_id, parent_session_id, turn_id, call_id, tool, summary, outcome, decided_by, rule_id, rule_name, would_be, reason, approval_id, model_json, created_at)
		VALUES ('G-ALICE', 'AL-TASK', 's-al', '', 't', 'c', 'command', 'shared-tool', 'deny', 'user_rule', ?, '共享规则', '', '演示', '', '', '2026-11-20T06:10:00Z')`, ruleID)
	_, raw = carol("GET", "/api/webapi/approval-rules", "")
	var rules struct {
		Items []struct {
			ID   string `json:"id"`
			Hits int    `json:"hits"`
		} `json:"items"`
	}
	_ = json.Unmarshal([]byte(raw), &rules)
	hits := -1
	for _, rule := range rules.Items {
		if rule.ID == ruleID {
			hits = rule.Hits
		}
	}
	if hits != 1 {
		t.Fatalf("carol 看到的共享规则命中数应含 alice 任务上的拦截（1），得 %d：%s", hits, raw)
	}
	if _, raw := carol("GET", "/api/webapi/gate-decisions", ""); strings.Contains(raw, "G-ALICE") {
		t.Fatalf("拦截记录本身属 alice：%s", raw)
	}
	// 审计：共享设置事件双方可见；alice 的资产/任务事件 carol 看不到。
	_, raw = carol("GET", "/api/webapi/audit?limit=200", "")
	for _, action := range []string{"vuln.sla", "proxy.create", "approval_rule.create", "approval_rule.builtin"} {
		if !strings.Contains(raw, `"action":"`+action+`"`) {
			t.Errorf("carol 应看到 alice 的共享设置事件 %s", action)
		}
	}
	if strings.Contains(raw, "AL-ASSET") || strings.Contains(raw, "AL-TASK") {
		t.Errorf("carol 不应看到 alice 对象上的审计：%s", raw)
	}
	_, raw = alice("GET", "/api/webapi/audit?limit=200", "")
	if !strings.Contains(raw, "AL-ASSET") || !strings.Contains(raw, `"action":"notify.settings"`) {
		t.Errorf("alice 应看到自己对象上的事件与 carol 的共享设置事件：%s", raw)
	}
}

// execAs 以给定身份直接写一行（strictIdentity 下测试构造数据用）。
func (f *tenantFixture) execAs(ctx context.Context, query string, args ...any) {
	f.t.Helper()
	if _, err := f.cap.store.db().ExecContext(ctx, query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}
