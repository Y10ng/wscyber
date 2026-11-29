package webapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// P6a2 后台任务的所有者身份（native/TENANCY.md §5、§15.6）：计划以资产所有者运行、自动验证以任务所有者运行
// （任务/会话/运行记录/审计落所有者名下，会话以所有者身份开启＝用所有者的模型）；所有者停用时计划运行记失败并
// 登记 schedule_failed、自动验证记 failed(owner_unavailable)，不换用他人身份。全部为中性合成数据。

func (f *tenantBackgroundFixture) doAsUser(user, method, path, body string) (int, map[string]any, string) {
	f.t.Helper()
	tf := &tenantFixture{&globalFixture{t: f.t, mux: f.mux}}
	status, raw := tf.call(asUser(identityDefaultTenant, user), method, path, body)
	var value map[string]any
	_ = json.Unmarshal([]byte(raw), &value)
	return status, value, raw
}

func (f *tenantBackgroundFixture) mustAsUser(user, method, path, body string, want ...int) {
	f.t.Helper()
	status, _, raw := f.doAsUser(user, method, path, body)
	for _, code := range want {
		if status == code {
			return
		}
	}
	f.t.Fatalf("%s %s %s = %d %s", user, method, path, status, raw)
}

func (f *tenantBackgroundFixture) ownerOf(query string, args ...any) string {
	f.t.Helper()
	return ownerOfRow(f.t, f.capability.store, query, args...)
}

func TestOwnerBackgroundScheduleRunsAsAssetOwner(t *testing.T) {
	f := newTenantBackgroundFixture(t)
	addUserRows(t, f.capability.store)
	f.setNow("2026-11-18T09:30:00Z")
	f.mustAsUser(ownerAlice, "PUT", "/api/webapi/assets/al-asset", assetBody, 201)
	f.mustAsUser(ownerAlice, "PUT", "/api/webapi/assets/al-asset/schedule", `{"cron":"0 * * * *"}`, 201)
	f.mustAsUser(ownerCarol, "PUT", "/api/webapi/assets/ca-asset", assetBody, 201)
	f.mustAsUser(ownerCarol, "PUT", "/api/webapi/assets/ca-asset/schedule", `{"cron":"0 * * * *"}`, 201)
	// carol 被停用：她的计划本次失败、登记计划失败通知，不以他人身份发起。
	if _, err := f.capability.store.sysORM(t).NewRaw(`UPDATE users SET disabled = true WHERE id = ?`, ownerCarol).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.setNow("2026-11-18T10:00:10Z")
	if err := f.capability.runDueSchedules(t.Context()); err != nil {
		t.Fatal(err)
	}
	taskID := scheduleTaskID("al-asset", "2026-11-18T10:00:00Z")
	if got := f.ownerOf(`SELECT owner_user_id FROM webapi_tasks WHERE id = ?`, taskID); got != ownerAlice {
		t.Fatalf("计划任务所有者 %s", got)
	}
	task := f.taskOf(identityDefaultTenant, taskID)
	if got := f.launcher.openOwners[task.InitialSessionID]; got != ownerAlice {
		t.Fatalf("计划研究会话应以资产所有者 alice 开启，得 %q", got)
	}
	var auditOwner, auditName string
	if err := f.capability.store.sysORM(t).NewRaw(`SELECT owner_user_id, actor_name FROM webapi_audit_events WHERE action = 'schedule.run' AND asset_id = 'al-asset'`).Scan(t.Context(), &auditOwner, &auditName); err != nil {
		t.Fatal(err)
	}
	if auditOwner != ownerAlice || auditName != auditNameSchedule {
		t.Fatalf("计划审计 owner=%q actor=%q", auditOwner, auditName)
	}
	// alice 能看到计划任务，carol 看不到。
	if status, _, _ := f.doAsUser(ownerAlice, "GET", "/api/webapi/tasks/"+taskID, ""); status != 200 {
		t.Fatalf("alice 读计划任务 = %d", status)
	}
	if status, _, _ := f.doAsUser(ownerCarol, "GET", "/api/webapi/tasks/"+taskID, ""); status != 404 {
		t.Fatalf("carol 读 alice 的计划任务 = %d", status)
	}
	// carol 的计划：失败、不建任务；待登记的失败通知落在 carol 名下。
	var status, message string
	if err := f.capability.store.sysORM(t).NewRaw(`SELECT status, error FROM webapi_schedule_runs WHERE asset_id = 'ca-asset'`).Scan(t.Context(), &status, &message); err != nil {
		t.Fatal(err)
	}
	if status != ScheduleRunFailed || !strings.Contains(message, "所有者已停用") {
		t.Fatalf("停用所有者的计划运行 %s %s", status, message)
	}
	if got := f.ownerOf(`SELECT owner_user_id FROM webapi_notify_registrations WHERE kind = ? AND key LIKE '%ca-asset%'`, NotifyKindScheduleFailed); got != ownerCarol {
		t.Fatalf("计划失败待登记所有者 %s", got)
	}
	if got := f.tenantOf("webapi_tasks", "id = ?", scheduleTaskID("ca-asset", "2026-11-18T10:00:00Z")); len(got) != 0 {
		t.Fatalf("停用所有者不应建任务: %v", got)
	}

	// 计划后续：研究结束、有候选 → 验证会话同样以资产所有者开启。
	f.launcher.ended[task.InitialSessionID] = true
	f.addTenantFinding(identityDefaultTenant, taskID, "合成候选")
	f.setNow("2026-11-18T10:01:00Z")
	if err := f.capability.runDueSchedules(t.Context()); err != nil {
		t.Fatal(err)
	}
	var verificationSession string
	if err := f.capability.store.sysORM(t).NewRaw(`SELECT session_id FROM webapi_verifications WHERE task_id = ?`, taskID).Scan(t.Context(), &verificationSession); err != nil {
		t.Fatal(err)
	}
	if got := f.launcher.openOwners[verificationSession]; got != ownerAlice {
		t.Fatalf("计划后续验证会话应以 alice 开启，得 %q", got)
	}
}

func TestOwnerBackgroundAutoVerifyRunsAsTaskOwner(t *testing.T) {
	f := newTenantBackgroundFixture(t)
	addUserRows(t, f.capability.store)
	for user, id := range map[string]string{ownerAlice: "av-alice", ownerCarol: "av-carol"} {
		if _, err := f.capability.store.Save(asUser(identityDefaultTenant, user)(t.Context()), id, "合成任务", "合成目标", []string{"https://api.example.test"}); err != nil {
			t.Fatal(err)
		}
		f.addTenantFinding(identityDefaultTenant, id, "合成候选 "+user)
	}
	if _, err := f.capability.store.sysORM(t).NewRaw(`UPDATE users SET disabled = true WHERE id = ?`, ownerCarol).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.capability.processAutoVerify(t.Context())
	var verificationSession string
	if err := f.capability.store.sysORM(t).NewRaw(`SELECT session_id FROM webapi_verifications WHERE task_id = 'av-alice'`).Scan(t.Context(), &verificationSession); err != nil {
		t.Fatal(err)
	}
	if got := f.launcher.openOwners[verificationSession]; got != ownerAlice {
		t.Fatalf("自动验证会话应以任务所有者 alice 开启，得 %q", got)
	}
	if got := f.ownerOf(`SELECT owner_user_id FROM webapi_auto_verify_runs WHERE task_id = 'av-alice'`); got != ownerAlice {
		t.Fatalf("自动验证尝试所有者 %s", got)
	}
	var auditOwner, auditName string
	if err := f.capability.store.sysORM(t).NewRaw(`SELECT owner_user_id, actor_name FROM webapi_audit_events WHERE action = 'verification.start' AND task_id = 'av-alice'`).Scan(t.Context(), &auditOwner, &auditName); err != nil {
		t.Fatal(err)
	}
	if auditOwner != ownerAlice || auditName != auditNameAutoVerify {
		t.Fatalf("自动验证审计 owner=%q actor=%q", auditOwner, auditName)
	}
	var state string
	if err := f.capability.store.sysORM(t).NewRaw(`SELECT status || ':' || error_kind FROM webapi_auto_verify_runs WHERE task_id = 'av-carol'`).Scan(t.Context(), &state); err != nil {
		t.Fatal(err)
	}
	if state != "failed:owner_unavailable" {
		t.Fatalf("停用所有者的自动验证 %s", state)
	}
	if got := f.tenantOf("webapi_verifications", "task_id = 'av-carol'"); len(got) != 0 {
		t.Fatalf("停用所有者不应建验证: %v", got)
	}
	// 失败不重试（同修订已有 failed 尝试）。
	f.capability.processAutoVerify(context.Background())
	var attempts int
	if err := f.capability.store.sysORM(t).NewRaw(`SELECT count(*) FROM webapi_auto_verify_runs WHERE task_id = 'av-carol'`).Scan(t.Context(), &attempts); err != nil || attempts != 1 {
		t.Fatalf("attempts = %d %v", attempts, err)
	}
}
