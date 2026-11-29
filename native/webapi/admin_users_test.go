package webapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	webservice "github.com/chainreactors/cyber/pkg/web/service"

	"wscyber/native/auth"
)

// P7a 用户管理接口与个人工作区（TENANCY §16）。全部为合成数据（*.example.test、合成用户）。

func adminCall(mux *http.ServeMux, identity webservice.Identity, actor *auth.Actor, method, path, body string) (int, string, http.Header) {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	ctx := webservice.WithIdentity(request.Context(), identity)
	if actor != nil {
		ctx = auth.WithActor(ctx, *actor)
	}
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, request.WithContext(ctx))
	return recorder.Code, recorder.Body.String(), recorder.Header()
}

func decodeMap(t *testing.T, raw string) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		t.Fatalf("解码 %s: %v", raw, err)
	}
	return value
}

func TestAdminUsersAPI(t *testing.T) {
	f := newUsageFixture(t) // 时区 UTC+8；default 租户里有任务 T1/T2 与用量事件（11-16/17）
	f.seed()
	f.event("s-t2", "2026-10-31T10:00:00Z", usageEvent("model-a", 500, 500, 1000, 0, 0)) // 上月：不计入本月
	previous := adminClock
	adminClock = func() time.Time { return time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { adminClock = previous })
	t.Cleanup(auth.SetHashParamsForTest(auth.Argon2Params{Memory: 64, Time: 1, Threads: 1}))
	store := auth.NewStore(f.cap.store.orm)
	root, err := store.CreateUser(context.Background(), auth.NewUser{Username: "root", DisplayName: "合成管理员", Role: auth.RoleAdmin, Password: "root-pass-123"},
		auth.Actor{Kind: auth.ActorKindSystem, Name: auth.ActorNameCLI}, time.Now())
	if err != nil || root.TenantID != "default" || !root.DefaultClaimed {
		t.Fatalf("首个管理员 = %+v %v", root, err)
	}
	admin := webservice.Identity{Role: identityRoleAdmin, TenantID: "default", UserID: root.ID}
	adminActorValue := auth.Actor{Kind: auth.ActorKindUser, UserID: root.ID, Name: "合成管理员（root）"}
	call := func(method, path, body string) (int, map[string]any, string) {
		t.Helper()
		status, raw, _ := adminCall(f.mux, admin, &adminActorValue, method, path, body)
		var value map[string]any
		_ = json.Unmarshal([]byte(raw), &value)
		return status, value, raw
	}
	// 新建普通用户（未给口令 → 临时口令只回这一次）。
	status, value, raw := call("POST", "/api/webapi/admin/users", `{"username":"Dave","display_name":"戴夫","role":"user"}`)
	if status != 201 {
		t.Fatalf("新建 dave = %d %s", status, raw)
	}
	temp, _ := value["temporary_password"].(string)
	dave := value["user"].(map[string]any)
	daveID := dave["id"].(string)
	if len(temp) != auth.TempPasswordLength || dave["workspace_id"] != "ws-dave" || dave["workspace_name"] != "戴夫" || dave["own_workspace"] != true ||
		dave["must_change_password"] != true || dave["role"] != "user" || dave["last_login_at"] != nil || dave["is_self"] != false {
		t.Fatalf("dave = %s", raw)
	}
	// 新建管理员（给了口令 → 不回临时口令；仍须首次改口令）。
	status, value, raw = call("POST", "/api/webapi/admin/users", `{"username":"erin","display_name":"Erin","role":"admin","password":"erin-pass-123"}`)
	if status != 201 || value["temporary_password"] != nil || strings.Contains(raw, "erin-pass-123") || value["user"].(map[string]any)["workspace_id"] != "ws-erin" {
		t.Fatalf("新建 erin = %d %s", status, raw)
	}
	erinID := value["user"].(map[string]any)["id"].(string)
	for _, bad := range []struct {
		body, code string
		status     int
	}{
		{`{"username":"dave","role":"user"}`, "username_taken", 409},
		{`{"username":"frank","role":"owner"}`, "invalid_request", 400},
		{`{"username":"frank","role":"user","tenant_id":"default"}`, "invalid_request", 400}, // 不提供放进别人的工作区
		{`{"username":"x","role":"user"}`, "invalid_request", 400},
		{`{"username":"frank","role":"user","password":"short"}`, "password_rule", 400},
	} {
		if status, value, raw := call("POST", "/api/webapi/admin/users", bad.body); status != bad.status || value["error"] != bad.code {
			t.Errorf("POST %s = %d %s，期望 %d %s", bad.body, status, raw, bad.status, bad.code)
		}
	}
	// 列表：任务数与本月 token 按工作区汇总；临时口令不再出现。
	status, value, raw = call("GET", "/api/webapi/admin/users", "")
	if status != 200 || strings.Contains(raw, temp) || value["month"] != "2026-11" {
		t.Fatalf("列表 = %d %s", status, raw)
	}
	_, want, _ := usageFor(f.mux, "default", "/api/webapi/usage?from=2026-11-01")
	items := map[string]map[string]any{}
	for _, item := range value["items"].([]any) {
		entry := item.(map[string]any)
		items[entry["username"].(string)] = entry
	}
	if len(items) != 3 || items["root"]["task_count"] != float64(2) || items["root"]["month_tokens"] != want || want == float64(0) || items["root"]["is_self"] != true ||
		items["root"]["workspace_id"] != "default" || items["dave"]["task_count"] != float64(0) || items["dave"]["month_tokens"] != float64(0) {
		t.Fatalf("列表统计（本月 default %v）= %s", want, raw)
	}
	if status, value, _ := call("GET", "/api/webapi/admin/users/"+daveID, ""); status != 200 || value["username"] != "dave" || value["temporary_password"] != nil {
		t.Fatalf("详情 = %d %v", status, value)
	}
	if status, value, _ := call("GET", "/api/webapi/admin/users/u-nope", ""); status != 404 || value["error"] != "user_not_found" {
		t.Fatalf("详情不存在 = %d %v", status, value)
	}
	// 修改：显示名同步工作区名；不能停用/降级自己；最后一个启用的管理员保护（erin 停用后 root 是唯一的）。
	if status, value, raw := call("PUT", "/api/webapi/admin/users/"+daveID, `{"display_name":"戴夫二"}`); status != 200 || value["workspace_name"] != "戴夫二" {
		t.Fatalf("改显示名 = %d %s", status, raw)
	}
	if status, value, _ := call("PUT", "/api/webapi/admin/users/"+root.ID, `{"disabled":true}`); status != 409 || value["error"] != "cannot_disable_self" {
		t.Fatalf("停用自己 = %d %v", status, value)
	}
	if status, value, _ := call("PUT", "/api/webapi/admin/users/"+root.ID, `{"role":"user"}`); status != 409 || value["error"] != "cannot_demote_self" {
		t.Fatalf("降级自己 = %d %v", status, value)
	}
	if status, value, raw := call("PUT", "/api/webapi/admin/users/"+erinID, `{"disabled":true}`); status != 200 || value["disabled"] != true {
		t.Fatalf("停用 erin = %d %s", status, raw)
	}
	key := webservice.Identity{Role: identityRoleSystem}
	if status, raw, _ := adminCall(f.mux, key, nil, "PUT", "/api/webapi/admin/users/"+root.ID, `{"role":"user"}`); status != 409 || !strings.Contains(raw, "last_admin") {
		t.Fatalf("访问密钥降级最后一个管理员 = %d %s", status, raw)
	}
	if status, _, raw := call("PUT", "/api/webapi/admin/users/"+erinID, `{"disabled":false,"role":"user"}`); status != 200 || !strings.Contains(raw, `"role":"user"`) {
		t.Fatalf("启用并降级 erin = %d %s", status, raw)
	}
	if status, value, _ := call("PUT", "/api/webapi/admin/users/u-nope", `{"disabled":true}`); status != 404 || value["error"] != "user_not_found" {
		t.Fatalf("改不存在 = %d %v", status, value)
	}
	if status, value, _ := call("PUT", "/api/webapi/admin/users/"+daveID, `{"username":"dave2"}`); status != 400 || value["error"] != "invalid_request" {
		t.Fatalf("改用户名应拒绝 = %d %v", status, value)
	}
	// 重置口令：临时口令只回一次、须首次改口令。
	status, value, raw = call("POST", "/api/webapi/admin/users/"+daveID+"/password", "")
	reset, _ := value["temporary_password"].(string)
	if status != 200 || len(reset) != auth.TempPasswordLength || reset == temp || value["user"].(map[string]any)["must_change_password"] != true {
		t.Fatalf("重置 = %d %s", status, raw)
	}
	if _, _, raw := call("GET", "/api/webapi/admin/users/"+daveID, ""); strings.Contains(raw, reset) {
		t.Fatal("详情含临时口令")
	}
	// 普通用户（含其个人工作区里）一律 403。
	user := webservice.Identity{Role: identityRoleUser, TenantID: "ws-dave", UserID: daveID}
	for _, route := range [][2]string{{"GET", "/api/webapi/admin/users"}, {"POST", "/api/webapi/admin/users"}, {"GET", "/api/webapi/admin/users/" + daveID},
		{"PUT", "/api/webapi/admin/users/" + daveID}, {"POST", "/api/webapi/admin/users/" + daveID + "/password"}} {
		if status, raw, _ := adminCall(f.mux, user, nil, route[0], route[1], `{"username":"evil","role":"admin","display_name":"x"}`); status != 403 || strings.Contains(raw, "dave") {
			t.Errorf("普通用户 %s %s = %d %s", route[0], route[1], status, raw)
		}
	}
	// 审计：操作者是管理员本人，平台级（tenant NULL）。
	var audits []string
	if err := f.cap.store.sysORM(t).NewRaw(`SELECT action || '|' || actor_user_id || '|' || COALESCE(tenant_id, 'NULL') FROM webapi_audit_events WHERE action LIKE 'user.%' ORDER BY at, id`).Scan(t.Context(), &audits); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(audits, " ")
	for _, want := range []string{"user.create|" + root.ID + "|NULL", "user.update|" + root.ID + "|NULL", "user.disable|" + root.ID + "|NULL", "user.enable|" + root.ID + "|NULL", "user.reset_password|" + root.ID + "|NULL", "user.create||NULL"} {
		if !strings.Contains(joined, want) {
			t.Errorf("审计缺 %s：%s", want, joined)
		}
	}
	if strings.Contains(joined, "user.update||") {
		t.Errorf("被拒的修改不应留审计：%s", joined)
	}
}

func usageFor(mux *http.ServeMux, tenant, path string) (int, any, string) {
	status, raw, _ := adminCall(mux, webservice.Identity{Role: identityRoleSystem, TenantID: tenant}, nil, "GET", path, "")
	var value map[string]any
	_ = json.Unmarshal([]byte(raw), &value)
	totals, _ := value["totals"].(map[string]any)
	return status, totals["total_tokens"], raw
}

// 个人工作区：两个新用户各在自己的工作区建任务、改代理/审批规则/判断模型/企业微信/SLA——只影响自己，
// 互相看不到；管理员“全部用户”看得到两人的任务，在自己的工作区里看不到。
func TestWorkspaceIsolationBetweenUsers(t *testing.T) {
	f := newTenantFixture(t)
	strictIdentity(t)
	t.Cleanup(auth.SetHashParamsForTest(auth.Argon2Params{Memory: 64, Time: 1, Threads: 1}))
	svc := f.cap.authAdmin()
	cli := auth.Actor{Kind: auth.ActorKindSystem, Name: auth.ActorNameCLI}
	root, _, err := svc.AdminCreateUser(t.Context(), "root", "", auth.RoleAdmin, "root-pass-123", cli)
	if err != nil {
		t.Fatal(err)
	}
	users := map[string]auth.UserInfo{}
	for _, name := range []string{"dave", "erin"} {
		u, _, err := svc.AdminCreateUser(t.Context(), name, "", auth.RoleUser, "", cli)
		if err != nil || u.TenantID != "ws-"+name {
			t.Fatalf("建 %s = %+v %v", name, u, err)
		}
		users[name] = u
	}
	as := func(name string) func(method, path, body string) (int, string) {
		u := users[name]
		return func(method, path, body string) (int, string) {
			return f.call(asUser(u.TenantID, u.ID), method, path, body)
		}
	}
	dave, erin := as("dave"), as("erin")
	f.expect(201)(dave("PUT", "/api/webapi/tasks/T-dave", validBody("dave 已知", "dave 目标", `"https://dave.example.test"`)))
	f.expect(200)(dave("PUT", "/api/webapi/vuln-sla", `{"critical_days":2,"high_days":10,"medium_days":30,"low_days":90}`))
	f.expect(200)(dave("PUT", "/api/webapi/notify/wecom", `{"enabled":true,"webhook":"https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=dave"}`))
	f.expect(200)(dave("PUT", "/api/webapi/judge", `{"enabled":true,"source":"research_model"}`))
	f.expect(201)(dave("POST", "/api/webapi/proxies", `{"name":"dave 代理","type":"http","host":"proxy.dave.example.test","port":8080}`))
	f.expect(201)(dave("POST", "/api/webapi/approval-rules", `{"name":"dave 规则","scope":"global","tool":"command","action":"deny","match":{"programs":["dave-tool"]}}`))
	f.expect(200)(dave("PUT", "/api/webapi/approval-builtins/cmd.dynamic", `{"enabled":true}`))
	// erin 自己的工作区：全是默认值，看不到 dave 的任何东西。
	for path, check := range map[string]func(string) bool{
		"/api/webapi/task-list":    func(raw string) bool { return !strings.Contains(raw, "T-dave") },
		"/api/webapi/vuln-sla":     func(raw string) bool { return !strings.Contains(raw, `"critical_days":2,`) },
		"/api/webapi/notify/wecom": func(raw string) bool { return strings.Contains(raw, `"has_webhook":false`) },
		"/api/webapi/judge":        func(raw string) bool { return strings.Contains(raw, `"enabled":false`) },
		"/api/webapi/proxies":      func(raw string) bool { return !strings.Contains(raw, "dave") },
		"/api/webapi/approval-rules": func(raw string) bool {
			return !strings.Contains(raw, "dave 规则") && !strings.Contains(raw, `"id":"cmd.dynamic","enabled":true`)
		},
		"/api/webapi/tasks/T-dave": func(raw string) bool { return !strings.Contains(raw, "dave 目标") },
	} {
		if _, raw := erin("GET", path, ""); !check(raw) {
			t.Errorf("erin GET %s 看到了 dave 的数据/设置：%s", path, raw)
		}
	}
	if status, _ := erin("GET", "/api/webapi/tasks/T-dave", ""); status != 404 {
		t.Errorf("erin 读 dave 的任务 = %d", status)
	}
	if _, raw := dave("GET", "/api/webapi/vuln-sla", ""); !strings.Contains(raw, `"critical_days":2`) {
		t.Errorf("dave 自己的 SLA：%s", raw)
	}
	// 管理员：自己的工作区（default）看不到 dave 的任务；全部用户视图看得到；进入 dave 的工作区看得到其设置。
	if _, raw := f.call(asAdmin("default"), "GET", "/api/webapi/task-list", ""); strings.Contains(raw, "T-dave") {
		t.Errorf("管理员自己的工作区含 dave 的任务：%s", raw)
	}
	if _, raw := f.call(asAdmin(""), "GET", "/api/webapi/task-list", ""); !strings.Contains(raw, "T-dave") {
		t.Errorf("管理员全部用户视图缺 dave 的任务：%s", raw)
	}
	if _, raw := f.call(asAdmin("ws-dave"), "GET", "/api/webapi/notify/wecom", ""); !strings.Contains(raw, `"has_webhook":true`) {
		t.Errorf("管理员进入 dave 的工作区读企业微信：%s", raw)
	}
	if root.TenantID != "default" {
		t.Fatalf("首个管理员工作区 = %s", root.TenantID)
	}
}

// expect(want)(status, raw)：便于直接套在返回 (int, string) 的调用外面。
func (f *tenantFixture) expect(want int) func(int, string) {
	return func(status int, raw string) {
		f.t.Helper()
		f.must(status, raw, want)
	}
}
