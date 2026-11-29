package webapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/chainreactors/cyber/agent/provider"
	"github.com/chainreactors/cyber/core/operation"
	"github.com/uptrace/bun"
)

// P5c 后台任务与进程内状态按租户（native/TENANCY.md §4.3、§5）。全部为中性合成数据（example.test、
// httptest 模拟企业微信与判断模型），后台入口一律在 strictIdentity 下调用：生产 goroutine 不得依赖测试回退身份。

const tenantArchived = "t-archived"

type tenantBackgroundFixture struct {
	*notifyFixture
	wecomB *fakeWeCom
}

func newTenantBackgroundFixture(t *testing.T) *tenantBackgroundFixture {
	t.Helper()
	f := &tenantBackgroundFixture{notifyFixture: newNotifyFixture(t), wecomB: newFakeWeCom(t)}
	f.capability.scheduleLoc = time.UTC
	addTenantRow(t, f.capability.store, tenantBeta)
	addTenantRow(t, f.capability.store, tenantArchived)
	strictIdentity(t)
	return f
}

// doAs 以 system(tenant) 访问一条路由（访问密钥 + X-WSCyber-Tenant 的等价身份）。
func (f *tenantBackgroundFixture) doAs(tenant, method, path, body string) (int, map[string]any, string) {
	f.t.Helper()
	tf := &tenantFixture{&globalFixture{t: f.t, mux: f.mux}}
	status, raw := tf.call(func(ctx context.Context) context.Context { return asTenant(ctx, tenant) }, method, path, body)
	var value map[string]any
	_ = json.Unmarshal([]byte(raw), &value)
	return status, value, raw
}

func (f *tenantBackgroundFixture) mustAs(tenant, method, path, body string, want ...int) map[string]any {
	f.t.Helper()
	status, value, raw := f.doAs(tenant, method, path, body)
	for _, code := range want {
		if status == code {
			return value
		}
	}
	f.t.Fatalf("%s %s %s = %d %s", tenant, method, path, status, raw)
	return nil
}

func (f *tenantBackgroundFixture) archive(tenant string) {
	f.t.Helper()
	if _, err := f.capability.store.sysORM(f.t).NewRaw(`UPDATE tenants SET archived = true WHERE id = ?`, tenant).Exec(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
}

// tenantOf 用 system("") 读一行的 tenant_id（NULL 为 ""，用 nullTenant 区分）。
func (f *tenantBackgroundFixture) tenantOf(table, where string, args ...any) []string {
	f.t.Helper()
	values := []string{}
	if err := f.capability.store.sysORM(f.t).NewRaw(`SELECT COALESCE(tenant_id, '<NULL>') FROM `+table+` WHERE `+where+` ORDER BY tenant_id`, args...).Scan(f.t.Context(), &values); err != nil {
		f.t.Fatal(err)
	}
	return values
}

func (f *tenantBackgroundFixture) addAsset(tenant, id string) {
	f.t.Helper()
	f.mustAs(tenant, "PUT", "/api/webapi/assets/"+id, assetBody, 201)
}

// addTenantFinding 在 tenant 的任务下直接写一条候选（同 scheduleFixture.addFinding，带租户身份）。
func (f *tenantBackgroundFixture) addTenantFinding(tenant, taskID, title string) (string, string) {
	f.t.Helper()
	followupNumber++
	findingID, revisionID := newFindingID(), newFindingRevisionID()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	content := simpleContent()
	content.Title = title
	payload, _ := json.Marshal(storedFindingPayload{Canonical: "{}", Content: content})
	if err := f.capability.store.write(asTenant(f.t.Context(), tenant), nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewInsert().Model(&findingModel{ID: findingID, TaskID: taskID, Number: followupNumber, Status: "candidate", CurrentRevision: 1, CurrentRevisionID: revisionID, CreatedAt: now, UpdatedAt: now}).Exec(ctx); err != nil {
			return err
		}
		_, err := tx.NewInsert().Model(&findingRevisionModel{ID: revisionID, FindingID: findingID, TaskID: taskID, Number: followupNumber, Revision: 1, SessionID: "s-research", TurnID: "turn", CallID: "call-" + findingID, PayloadJSON: string(payload), Title: title, CreatedAt: now}).Exec(ctx)
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return findingID, revisionID
}

func (f *tenantBackgroundFixture) taskOf(tenant, taskID string) *Task {
	f.t.Helper()
	task, err := f.capability.store.Get(asTenant(f.t.Context(), tenant), taskID)
	if err != nil || task == nil {
		f.t.Fatalf("task %s@%s = %v %v", taskID, tenant, task, err)
	}
	return task
}

// 计划调度 + 计划后续：两租户各自发起、记录落各自租户；到期计划按租户轮转出队（并发上限 2 时 A 积压不挤掉 B）；
// 归档租户的计划保持到期、不记运行。
func TestTenantBackgroundScheduleAndFollowups(t *testing.T) {
	f := newTenantBackgroundFixture(t)
	f.setNow("2026-11-18T09:30:00Z")
	for _, id := range []string{"a1", "a2", "a3"} {
		f.addAsset(identityDefaultTenant, id)
		f.mustAs(identityDefaultTenant, "PUT", "/api/webapi/assets/"+id+"/schedule", `{"cron":"0 * * * *"}`, 201)
	}
	f.addAsset(tenantBeta, "b1")
	f.mustAs(tenantBeta, "PUT", "/api/webapi/assets/b1/schedule", `{"cron":"0 * * * *"}`, 201)
	f.addAsset(tenantArchived, "c1")
	f.mustAs(tenantArchived, "PUT", "/api/webapi/assets/c1/schedule", `{"cron":"0 * * * *"}`, 201)
	f.archive(tenantArchived)

	f.setNow("2026-11-18T10:00:10Z")
	if err := f.capability.runDueSchedules(t.Context()); err != nil {
		t.Fatal(err)
	}
	// 并发上限 2：按租户轮转 → a1、b1 发起；a2、a3 保持到期。
	launched := map[string]string{}
	for _, row := range f.tenantRuns() {
		launched[row.AssetID] = row.TenantID
	}
	if len(launched) != 2 || launched["a1"] != identityDefaultTenant || launched["b1"] != tenantBeta {
		t.Fatalf("launched = %v", launched)
	}
	taskA, taskB := scheduleTaskID("a1", "2026-11-18T10:00:00Z"), scheduleTaskID("b1", "2026-11-18T10:00:00Z")
	if got := f.tenantOf("webapi_tasks", "id IN (?, ?)", taskA, taskB); strings.Join(got, ",") != "default,t-beta" {
		t.Fatalf("task tenants = %v", got)
	}
	if got := f.tenantOf("webapi_audit_events", "action = 'schedule.run'"); strings.Join(got, ",") != "default,t-beta" {
		t.Fatalf("schedule.run audit tenants = %v", got)
	}
	// 归档租户：保持到期（next_run_at 不推进）、不记运行、不建任务。
	var archivedNext string
	if err := f.capability.store.sysORM(t).NewRaw(`SELECT next_run_at FROM webapi_asset_schedules WHERE asset_id = 'c1'`).Scan(t.Context(), &archivedNext); err != nil {
		t.Fatal(err)
	}
	if archivedNext != "2026-11-18T10:00:00Z" || len(f.tenantOf("webapi_schedule_runs", "asset_id = 'c1'")) != 0 {
		t.Fatalf("archived schedule next=%s runs=%v", archivedNext, f.tenantOf("webapi_schedule_runs", "asset_id = 'c1'"))
	}

	// 计划后续：两个研究会话结束，各一个候选 → 各自租户下建验证并启动。
	for tenant, taskID := range map[string]string{identityDefaultTenant: taskA, tenantBeta: taskB} {
		task := f.taskOf(tenant, taskID)
		f.launcher.ended[task.InitialSessionID] = true
		f.addTenantFinding(tenant, taskID, "合成候选 "+tenant)
	}
	f.setNow("2026-11-18T10:01:00Z")
	if err := f.capability.runDueSchedules(t.Context()); err != nil {
		t.Fatal(err)
	}
	// 本轮 a2、a3（仍到期）先占满两个名额（研究优先），后续保持 pending；下一轮再发。
	if got := f.tenantOf("webapi_verifications", "true"); len(got) != 0 {
		t.Fatalf("followups launched before research: %v", got)
	}
	if err := f.capability.runDueSchedules(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := f.tenantOf("webapi_schedule_run_followups", "task_id IN (?, ?)", taskA, taskB); strings.Join(got, ",") != "default,t-beta" {
		t.Fatalf("followup markers = %v", got)
	}
	if got := f.tenantOf("webapi_verifications", "task_id IN (?, ?)", taskA, taskB); strings.Join(got, ",") != "default,t-beta" {
		t.Fatalf("followup verifications = %v", got)
	}
	// 交叉：A 身份看不到 B 的计划运行。
	if status, _, _ := f.doAs(identityDefaultTenant, "GET", "/api/webapi/assets/b1/schedule/runs", ""); status != 404 {
		t.Fatalf("A reads B runs = %d", status)
	}
}

type tenantRunRow struct {
	AssetID  string `bun:"asset_id"`
	TenantID string `bun:"tenant_id"`
}

func (f *tenantBackgroundFixture) tenantRuns() []tenantRunRow {
	f.t.Helper()
	var rows []tenantRunRow
	if err := f.capability.store.sysORM(f.t).NewRaw(`SELECT asset_id, tenant_id FROM webapi_schedule_runs WHERE status = 'launched' ORDER BY asset_id`).Scan(f.t.Context(), &rows); err != nil {
		f.t.Fatal(err)
	}
	return rows
}

func TestInterleaveByTenant(t *testing.T) {
	items := []string{"A1", "A2", "A3", "B1", "C1", "B2"}
	got := interleaveByTenant(items, func(item string) string { return item[:1] })
	if strings.Join(got, ",") != "A1,B1,C1,A2,B2,A3" {
		t.Fatalf("interleave = %v", got)
	}
}

// 自动验证队列：两租户各自的任务各发起一个自动验证，尝试与验证落各自租户；归档租户不发起。
func TestTenantBackgroundAutoVerify(t *testing.T) {
	f := newTenantBackgroundFixture(t)
	tasks := map[string]string{identityDefaultTenant: "av-a", tenantBeta: "av-b", tenantArchived: "av-c"}
	for tenant, id := range tasks {
		if _, err := f.capability.store.Save(asTenant(t.Context(), tenant), id, "合成任务", "合成目标", []string{"https://api.example.test"}); err != nil {
			t.Fatal(err)
		}
		f.addTenantFinding(tenant, id, "合成候选 "+tenant)
	}
	f.archive(tenantArchived)
	f.capability.processAutoVerify(t.Context())
	if got := f.tenantOf("webapi_auto_verify_runs", "true"); strings.Join(got, ",") != "default,t-beta" {
		t.Fatalf("auto verify runs = %v", got)
	}
	if got := f.tenantOf("webapi_verifications", "true"); strings.Join(got, ",") != "default,t-beta" {
		t.Fatalf("verifications = %v", got)
	}
	// 收尾也按记录租户：B 的验证会话结束无判读 → failed(no_result)，A 的仍 started。
	var verificationB string
	if err := f.capability.store.sysORM(t).NewRaw(`SELECT session_id FROM webapi_verifications WHERE task_id = 'av-b'`).Scan(t.Context(), &verificationB); err != nil {
		t.Fatal(err)
	}
	f.launcher.ended[verificationB] = true
	f.capability.processAutoVerify(t.Context())
	var states []string
	if err := f.capability.store.sysORM(t).NewRaw(`SELECT tenant_id || ':' || status || ':' || error_kind FROM webapi_auto_verify_runs ORDER BY tenant_id`).Scan(t.Context(), &states); err != nil {
		t.Fatal(err)
	}
	if strings.Join(states, ",") != "default:started:,t-beta:failed:no_result" {
		t.Fatalf("states = %v", states)
	}
}

// 推送投递、运营通知登记、周报逐租户：两租户各自 Webhook 各收各的；频率窗口按租户（A 用尽不影响 B）；
// 归档租户不登记周报、不投递。
func TestTenantBackgroundNotifyDigestAndRateWindow(t *testing.T) {
	f := newTenantBackgroundFixture(t)
	f.setNow("2026-11-19T04:00:00Z") // 周四
	extra := `"notify_weekly_digest":true,"notify_schedule_failed":true`
	f.mustAs(identityDefaultTenant, "PUT", "/api/webapi/notify/wecom", notifySettingsBody(f.wecom.webhook(), false, "https://hub-a.example.test", extra), 200)
	f.mustAs(tenantBeta, "PUT", "/api/webapi/notify/wecom", notifySettingsBody(f.wecomB.webhook(), false, "https://hub-b.example.test", extra), 200)
	wecomC := newFakeWeCom(t)
	f.mustAs(tenantArchived, "PUT", "/api/webapi/notify/wecom", notifySettingsBody(wecomC.webhook(), false, "", extra), 200)
	f.archive(tenantArchived)

	// 周一 09:00（UTC）：各租户各登记一份周报，去重键按租户区分。
	f.setNow("2026-11-23T09:00:30Z")
	f.capability.tickWeeklyDigest(t.Context())
	digests := opsNotifications(t, f.capability, NotifyKindWeeklyDigest)
	keys := []string{}
	for _, item := range digests {
		keys = append(keys, item.DedupeKey)
	}
	if strings.Join(keys, ",") != "digest:2026-W48,digest:2026-W48@t-beta" && strings.Join(keys, ",") != "digest:2026-W48@t-beta,digest:2026-W48" {
		t.Fatalf("digest keys = %v", keys)
	}
	if got := f.tenantOf("webapi_notifications", "kind = 'weekly_digest'"); strings.Join(got, ",") != "default,t-beta" {
		t.Fatalf("digest tenants = %v", got)
	}
	// 再 tick 不重复。
	f.capability.tickWeeklyDigest(t.Context())
	if again := opsNotifications(t, f.capability, NotifyKindWeeklyDigest); len(again) != 2 {
		t.Fatalf("digest repeated: %d", len(again))
	}

	// A 的频率窗口用尽：B 照常收到，A 本轮不发。
	if !f.capability.notify.reserve(identityDefaultTenant, f.now, notifyRateLimit) {
		t.Fatal("fill A window")
	}
	if !f.capability.notify.reserve(tenantBeta, f.now, 0) || f.capability.notify.reserve(identityDefaultTenant, f.now, 1) {
		t.Fatal("rate windows not per tenant")
	}
	if err := f.capability.deliverNotifications(t.Context()); err != nil {
		t.Fatal(err)
	}
	mdA, mdB := wecomMarkdowns(f.wecom), wecomMarkdowns(f.wecomB)
	if len(mdA) != 0 || len(mdB) != 1 || !strings.Contains(mdB[0], "【每周摘要】2026-W48") || !strings.Contains(mdB[0], "https://hub-b.example.test") {
		t.Fatalf("after A throttled: A=%v B=%v", mdA, mdB)
	}
	f.advance(notifyRateWindow + time.Second)
	if err := f.capability.deliverNotifications(t.Context()); err != nil {
		t.Fatal(err)
	}
	mdA = wecomMarkdowns(f.wecom)
	if len(mdA) != 1 || !strings.Contains(mdA[0], "https://hub-a.example.test") || strings.Contains(mdA[0], "hub-b") {
		t.Fatalf("A digest = %v", mdA)
	}
	if len(wecomC.received()) != 0 {
		t.Fatal("archived tenant received")
	}

	// 运营通知登记：B 的计划因无可用节点失败 → 待登记落 B，登记出的通知落 B、只发往 B 的 Webhook。
	f.launcher.agents = nil
	f.addAsset(tenantBeta, "b-fail")
	f.mustAs(tenantBeta, "PUT", "/api/webapi/assets/b-fail/schedule", `{"cron":"*/5 * * * *"}`, 201)
	f.advance(6 * time.Minute)
	if err := f.capability.runDueSchedules(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := f.tenantOf("webapi_notify_registrations", "kind = 'schedule_failed'"); strings.Join(got, ",") != tenantBeta {
		t.Fatalf("registration tenants = %v", got)
	}
	f.wecom.reset()
	f.wecomB.reset()
	f.capability.retryOpsRegistrations(t.Context())
	if err := f.capability.deliverNotifications(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := f.tenantOf("webapi_notifications", "kind = 'schedule_failed'"); strings.Join(got, ",") != tenantBeta {
		t.Fatalf("schedule_failed tenants = %v", got)
	}
	if mdA, mdB := wecomMarkdowns(f.wecom), wecomMarkdowns(f.wecomB); len(mdA) != 0 || len(mdB) != 1 || !strings.Contains(mdB[0], "计划运行失败") {
		t.Fatalf("schedule_failed delivery A=%v B=%v", mdA, mdB)
	}
	// 推送记录交叉不可见。
	if _, value, _ := f.doAs(identityDefaultTenant, "GET", "/api/webapi/notifications?limit=200", ""); strings.Contains(tenantJSON(t, value), "schedule_failed") {
		t.Fatalf("A sees B notifications: %v", value)
	}
}

func tenantJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// 启动恢复：遗留子会话与遗留待审批跨租户收尾，审计落记录租户（无任务的审批亦然）。
func TestTenantBackgroundStartupRecovery(t *testing.T) {
	f := newTenantBackgroundFixture(t)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, tenant := range []string{identityDefaultTenant, tenantBeta} {
		taskID := "rec-" + tenant
		ctx := asTenant(t.Context(), tenant)
		if _, err := f.capability.store.Save(ctx, taskID, "合成任务", "合成目标", []string{"https://api.example.test"}); err != nil {
			t.Fatal(err)
		}
		if err := f.capability.store.write(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			if _, err := tx.NewInsert().Model(&taskSubsessionModel{SessionID: "sub-" + tenant, TaskID: taskID, ParentSessionID: "p-" + tenant, ParentCallID: "c",
				AgentName: "oracle_explorer", Status: subsessionRunning, CreatedAt: now}).Exec(ctx); err != nil {
				return err
			}
			for _, task := range []string{taskID, ""} { // 有任务与无任务（普通对话）各一条
				if _, err := tx.NewInsert().Model(&approvalModel{ID: newApprovalID(), OperationID: "op-" + tenant + task, TaskID: task, SessionID: "s-" + tenant,
					Tool: "bash", Summary: "合成命令", Status: approvalStatusPending, HubInstance: "old-instance", CreatedAt: now, ExpiresAt: now}).Exec(ctx); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.capability.store.releaseOrphanSubsessions(scanCtx(t.Context()), time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := f.capability.recoverInterruptedApprovals(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := f.tenantOf("webapi_task_subsessions", "status = ?", subsessionEnded); strings.Join(got, ",") != "default,t-beta" {
		t.Fatalf("ended subsessions = %v", got)
	}
	if got := f.tenantOf("webapi_approvals", "status = ?", approvalStatusCanceled); strings.Join(got, ",") != "default,default,t-beta,t-beta" {
		t.Fatalf("canceled approvals = %v", got)
	}
	if got := f.tenantOf("webapi_audit_events", "action = 'approval.cancel'"); strings.Join(got, ",") != "default,default,t-beta,t-beta" {
		t.Fatalf("approval.cancel audit tenants = %v", got)
	}
}

// AIA 迟到审计：沿用发送时的身份（按会话推断的租户）；没有任何身份＝平台级 NULL。用量无归属＝平台级。
func TestTenantBackgroundAIAAndUsageAttribution(t *testing.T) {
	f := newTenantBackgroundFixture(t)
	store := f.capability.store
	if _, err := store.Save(asTenant(t.Context(), tenantBeta), "aia-b", "合成任务", "合成目标", []string{"https://api.example.test"}); err != nil {
		t.Fatal(err)
	}
	taskB := f.taskOf(tenantBeta, "aia-b")
	entry := func(host string) []aiaAuditItem {
		return []aiaAuditItem{{entry: auditEntry{Actor: auditActorSystem, Action: "tls.aia_fetch", TargetKind: "host", TargetID: host, Summary: "合成补链", Detail: map[string]any{}}, at: time.Now()}}
	}
	invocation := operation.ContextWithInvocation(context.Background(), operation.Invocation{SessionID: taskB.InitialSessionID, TurnID: "t", CallID: "c"})
	sinkB := &aiaAuditSink{store: store, base: store.detachedCtx(invocation)}
	sinkB.write(sinkB.base, entry("aia-b.example.test"))
	sinkNone := &aiaAuditSink{store: store, base: store.detachedCtx(context.Background())}
	sinkNone.write(sinkNone.base, entry("aia-none.example.test"))
	if got := f.tenantOf("webapi_audit_events", "action = 'tls.aia_fetch' AND target_id = 'aia-b.example.test'"); strings.Join(got, ",") != tenantBeta {
		t.Fatalf("aia B = %v", got)
	}
	if got := f.tenantOf("webapi_audit_events", "action = 'tls.aia_fetch' AND target_id = 'aia-none.example.test'"); strings.Join(got, ",") != "<NULL>" {
		t.Fatalf("aia none = %v", got)
	}
	// 用量身份：认领到会话 → 会话租户；认领不到 → system("")（行租户 NULL）。
	if tenant, _ := store.identityTenant(f.capability.usageCtx(context.Background(), taskB.InitialSessionID)); tenant != tenantBeta {
		t.Fatalf("usage ctx tenant = %q", tenant)
	}
	if tenant, _ := store.identityTenant(f.capability.usageCtx(context.Background(), "unknown-session")); tenant != "" {
		t.Fatalf("unattributed usage tenant = %q", tenant)
	}
}

// 判断缓存不跨租户；判断客户端按连接键 LRU（两租户不同连接交替使用不互相替换，超过 4 个淘汰最久未用）。
func TestTenantJudgeCacheAndClientLRU(t *testing.T) {
	f := newTenantBackgroundFixture(t)
	stub := newJudgeStub(t, false)
	settings := judgeSettingsModel{Enabled: true, Source: judgeSourceCustom, Provider: judgeProviderOpenAI, Strictness: "standard", OnError: gateReview}
	conn := judgeConn{Source: judgeSourceCustom, Provider: judgeProviderOpenAI, BaseURL: stub.server.URL + "/v1", Model: "judge-synthetic", APIKey: "sk-judge-synthetic-0001", Timeout: 2 * time.Second,
		llm: provider.ProviderConfig{Provider: judgeProviderOpenAI, BaseURL: stub.server.URL + "/v1", Model: "judge-synthetic", APIKey: "sk-judge-synthetic-0001", Timeout: 2}}
	input := judgeInput{Tool: "bash", Arguments: `{"command":"curl -X POST https://api.example.test/api/reset-demo"}`, UseCache: true}
	run := func(tenant string) judgeResult {
		return f.capability.runJudge(asTenant(t.Context(), tenant), settings, conn, input)
	}
	if first := run(identityDefaultTenant); first.Decision != gateAllow || first.Cached || stub.calls.Load() != 1 {
		t.Fatalf("A first = %+v calls=%d", first, stub.calls.Load())
	}
	if again := run(identityDefaultTenant); !again.Cached || stub.calls.Load() != 1 {
		t.Fatalf("A cached = %+v calls=%d", again, stub.calls.Load())
	}
	if other := run(tenantBeta); other.Cached || stub.calls.Load() != 2 {
		t.Fatalf("B shared A cache: %+v calls=%d", other, stub.calls.Load())
	}
	// 客户端 LRU。
	runtime := newJudgeRuntime()
	config := func(model string) provider.ProviderConfig {
		return provider.ProviderConfig{Provider: judgeProviderOpenAI, BaseURL: "https://judge.example.test/v1", Model: model, APIKey: "sk-synthetic-" + model}
	}
	clientA, err := runtime.llmProvider(config("a"))
	if err != nil {
		t.Fatal(err)
	}
	clientB, _ := runtime.llmProvider(config("b"))
	if again, _ := runtime.llmProvider(config("a")); again != clientA || clientA == clientB {
		t.Fatal("alternating tenants replaced client")
	}
	for _, model := range []string{"c", "d", "e"} {
		_, _ = runtime.llmProvider(config(model))
	}
	if runtime.llms.len() != judgeClientMax {
		t.Fatalf("lru size = %d", runtime.llms.len())
	}
	if again, _ := runtime.llmProvider(config("a")); again != clientA { // a 在 c/d/e 之前刚用过 → 淘汰的是 b
		t.Fatal("recently used client evicted")
	}
	if again, _ := runtime.llmProvider(config("b")); again == clientB {
		t.Fatal("least recently used client not evicted")
	}
	jevA := runtime.jevClient(judgeConn{BaseURL: "https://jev-a.example.test", APIKey: "k-a", Timeout: time.Second})
	runtime.jevClient(judgeConn{BaseURL: "https://jev-b.example.test", APIKey: "k-b", Timeout: time.Second})
	if runtime.jevClient(judgeConn{BaseURL: "https://jev-a.example.test", APIKey: "k-a", Timeout: time.Second}) != jevA {
		t.Fatal("jev client replaced")
	}
}

// 全部租户视图：SLA 按条目租户取（§14.1 #10）。
func TestTenantTriageSLAByItemTenant(t *testing.T) {
	f := newTenantBackgroundFixture(t)
	f.addAsset(tenantBeta, "sla-b")
	f.addAsset(identityDefaultTenant, "sla-a")
	f.mustAs(tenantBeta, "PUT", "/api/webapi/vuln-sla", `{"critical_days":2,"high_days":5,"medium_days":20,"low_days":60}`, 200)
	triage, err := f.capability.loadTriageContext(asAllTenants(t.Context()))
	if err != nil {
		t.Fatal(err)
	}
	if got := triage.slaFor("x", "sla-b"); got.CriticalDays != 2 || got.HighDays != 5 {
		t.Fatalf("B sla = %+v", got)
	}
	if got := triage.slaFor("x", "sla-a"); got.CriticalDays != defaultVulnSLA.CriticalDays {
		t.Fatalf("A sla = %+v", got)
	}
	single, err := f.capability.loadTriageContext(asTenant(t.Context(), tenantBeta))
	if err != nil {
		t.Fatal(err)
	}
	if got := single.slaFor("x", ""); got.CriticalDays != 2 {
		t.Fatalf("B single sla = %+v", got)
	}
}
