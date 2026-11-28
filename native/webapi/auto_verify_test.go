package webapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	aop "github.com/chainreactors/cyber/aop"
	"github.com/chainreactors/cyber/core/operation"
	"github.com/uptrace/bun"
)

// 候选自动验证（R-AV）测试：testdb + launcher 替身 + 合成候选/验证；不访问真实数据或网络。

type autoVerifyFixture struct{ *scheduleFixture }

func newAutoVerifyFixture(t *testing.T) *autoVerifyFixture {
	t.Helper()
	return &autoVerifyFixture{scheduleFixture: newScheduleFixture(t, "2026-11-27T00:00:00Z")}
}

// saveTask 建一个无资产任务（独立候选的漏洞键为 finding:<id>）。
func (f *autoVerifyFixture) saveTask(id string) *Task {
	f.t.Helper()
	outcome, err := f.capability.store.Save(f.t.Context(), id, "合成任务", "合成目标", []string{"https://api.example.test"})
	if err != nil {
		f.t.Fatal(err)
	}
	return outcome.Task
}

func (f *autoVerifyFixture) runs(taskID string) []autoVerifyRunModel {
	f.t.Helper()
	out := []autoVerifyRunModel{}
	if err := f.capability.store.sysORM(f.t).NewSelect().Model(&out).Where("task_id = ?", taskID).
		OrderExpr("started_at ASC, id ASC").Scan(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *autoVerifyFixture) verification(id string) *verificationModel {
	f.t.Helper()
	model, err := readOptional[verificationModel](f.t.Context(), f.capability.store, "id = ?", id)
	if err != nil {
		f.t.Fatal(err)
	}
	return model
}

// addSeverityResult 写一条带 AI 建议等级的 supported 判读。
func (f *autoVerifyFixture) addSeverityResult(verificationID, verdict, severity string) {
	f.t.Helper()
	payload, err := json.Marshal(storedVerificationResult{Canonical: verdict, Payload: verificationToolPayload{
		Verdict: verdict, Method: "演示", Summary: "演示判读", SuggestedSeverity: severity, SeverityReason: "演示理由"}})
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.capability.store.write(f.t.Context(), nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewInsert().Model(&verificationResultModel{VerificationID: verificationID, SessionID: "s", TurnID: "t",
			CallID: "c-" + verificationID, PayloadJSON: string(payload), CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}).Exec(ctx)
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *autoVerifyFixture) tick() {
	f.t.Helper()
	f.capability.processAutoVerify(f.t.Context())
}

func TestAutoVerifySwitchDefaultAndAudit(t *testing.T) {
	f := newAutoVerifyFixture(t)
	task := f.saveTask("t-switch")
	status, value, raw := f.do("GET", "/api/webapi/tasks/t-switch", "")
	if status != 200 || value["auto_verify"] != true {
		t.Fatalf("默认开关 = %d %s", status, raw)
	}
	status, value, raw = f.do("PUT", "/api/webapi/tasks/t-switch/auto-verify", `{"enabled":false}`)
	if status != 200 || value["auto_verify"] != false {
		t.Fatalf("关闭 = %d %s", status, raw)
	}
	if status, _, raw := f.do("PUT", "/api/webapi/tasks/t-switch/auto-verify", `{"enabled":false}`); status != 200 {
		t.Fatalf("重复关闭 = %d %s", status, raw)
	}
	// 请求体校验。
	for _, body := range []string{`{}`, `{"enabled":true,"extra":1}`, `{} {}`, `not-json`} {
		if status, _, _ := f.do("PUT", "/api/webapi/tasks/t-switch/auto-verify", body); status != 400 {
			t.Fatalf("body %s = %d", body, status)
		}
	}
	if status, _, _ := f.do("PUT", "/api/webapi/tasks/missing/auto-verify", `{"enabled":true}`); status != 404 {
		t.Fatalf("缺失任务 = %d", status)
	}
	status, _, _ = f.do("PUT", "/api/webapi/tasks/t-switch/auto-verify", `{"enabled":true}`)
	if status != 200 {
		t.Fatalf("重新开启 = %d", status)
	}
	// 审计：只登记实际变化（默认开→关、关→开各一条）。
	events := f.audits("task.autoverify")
	if len(events) != 2 || events[0]["action"] != "task.autoverify" || events[1]["action"] != "task.autoverify" {
		t.Fatalf("审计事件 %+v", events)
	}
	var reopening map[string]any
	for _, event := range events {
		if detail := event["detail"].(map[string]any); detail["to"] == true {
			reopening = detail
		}
	}
	if reopening == nil || reopening["from"] != false {
		t.Fatalf("重新开启审计 %+v", events)
	}
	// 关闭后研究结束不触发。
	f.addFinding(task.ID, "合成候选一", simpleContent(), nil)
	if status, _, _ := f.do("PUT", "/api/webapi/tasks/t-switch/auto-verify", `{"enabled":false}`); status != 200 {
		t.Fatal("关闭失败")
	}
	f.tick()
	if runs := f.runs(task.ID); len(runs) != 0 {
		t.Fatalf("关闭后仍发起：%+v", runs)
	}
}

func TestAutoVerifyQueueSerialOrderAndNoRepeat(t *testing.T) {
	f := newAutoVerifyFixture(t)
	task := f.saveTask("t-queue")
	firstID, firstRev := f.addFinding(task.ID, "候选一", simpleContent(), nil)
	secondID, secondRev := f.addFinding(task.ID, "候选二", simpleContent(), nil)
	thirdID, thirdRev := f.addFinding(task.ID, "候选三", simpleContent(), nil)

	f.tick()
	runs := f.runs(task.ID)
	if len(runs) != 1 || runs[0].FindingID != firstID || runs[0].FindingRevisionID != firstRev || runs[0].Status != autoVerifyStarted {
		t.Fatalf("第一轮 %+v", runs)
	}
	if runs[0].VerificationID != autoVerificationID(task.ID, firstID, firstRev) {
		t.Fatalf("确定性验证 ID = %q", runs[0].VerificationID)
	}
	verification := f.verification(runs[0].VerificationID)
	if verification == nil || verification.SessionID == "" {
		t.Fatalf("验证未建立：%+v", verification)
	}
	if turn, found, _ := f.launcher.UserTurn(f.t.Context(), verification.SessionID); !found || turn == "" {
		t.Fatal("验证会话未启动首条消息")
	}
	// 同一任务同时只有一个：先结束再下一个。
	f.tick()
	if len(f.runs(task.ID)) != 1 {
		t.Fatalf("未结束就发起下一个：%+v", f.runs(task.ID))
	}
	f.launcher.ended[verification.SessionID] = true
	f.addSeverityResult(runs[0].VerificationID, "supported", "high")
	f.tick()
	runs = f.runs(task.ID)
	if len(runs) != 2 || runs[0].Status != autoVerifyCompleted || runs[1].FindingID != secondID || runs[1].FindingRevisionID != secondRev {
		t.Fatalf("第二个候选 %+v", runs)
	}
	second := f.verification(runs[1].VerificationID)
	f.launcher.ended[second.SessionID] = true
	f.addSeverityResult(runs[1].VerificationID, "counterevidence", "")
	f.tick()
	runs = f.runs(task.ID)
	if len(runs) != 3 || runs[2].FindingID != thirdID || runs[2].FindingRevisionID != thirdRev || runs[1].Status != autoVerifyCompleted {
		t.Fatalf("第三个候选 %+v", runs)
	}
	third := f.verification(runs[2].VerificationID)
	f.launcher.ended[third.SessionID] = true
	f.addSeverityResult(runs[2].VerificationID, "inconclusive", "")
	f.tick()
	runs = f.runs(task.ID)
	if len(runs) != 3 || runs[2].Status != autoVerifyCompleted {
		t.Fatalf("全部完成后 %+v", runs)
	}
	// 同修订不重复：再检查不产生新尝试，也不产生新验证。
	f.tick()
	if len(f.runs(task.ID)) != 3 {
		t.Fatalf("重复推进：%+v", f.runs(task.ID))
	}
	var verifications int
	if err := f.capability.store.read(f.t.Context(), func(ctx context.Context, db bun.IDB) error {
		return db.NewRaw(`SELECT count(*) FROM webapi_verifications WHERE task_id = ?`, task.ID).Scan(ctx, &verifications)
	}); err != nil || verifications != 3 {
		t.Fatalf("验证数 = %d %v", verifications, err)
	}
}

func TestAutoVerifySkipsRunningAndManuallyVerified(t *testing.T) {
	f := newAutoVerifyFixture(t)
	task := f.saveTask("t-skip")
	manualID, manualRev := f.addFinding(task.ID, "已人工验证", simpleContent(), nil)
	f.addVerification(task.ID, manualID, manualRev, "supported")
	inProgressID, inProgressRev := f.addFinding(task.ID, "验证进行中", simpleContent(), nil)
	f.addVerification(task.ID, inProgressID, inProgressRev, "")
	f.tick()
	if runs := f.runs(task.ID); len(runs) != 0 {
		t.Fatalf("已有验证/进行中仍发起：%+v", runs)
	}
	// 进行中的验证出判读后也不重复。
	f.addVerificationResult(f.verificationsOf(task.ID, inProgressID)[0], "inconclusive")
	f.tick()
	if runs := f.runs(task.ID); len(runs) != 0 {
		t.Fatalf("出现判读后仍发起：%+v", runs)
	}
}

func (f *autoVerifyFixture) verificationsOf(taskID, findingID string) []string {
	f.t.Helper()
	out := []string{}
	if err := f.capability.store.read(f.t.Context(), func(ctx context.Context, db bun.IDB) error {
		return db.NewRaw(`SELECT id FROM webapi_verifications WHERE task_id = ? AND finding_id = ? ORDER BY created_at, id`, taskID, findingID).Scan(f.t.Context(), &out)
	}); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func TestAutoVerifySaveCandidateWhenResearchIdle(t *testing.T) {
	capability, httpTool, task, inv, _, _ := newHTTPToolFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("fixture"))
	}))
	launcher := newFakeLauncher(productAgent("node-a"))
	capability.launcher = launcher
	_, evidence := executeHTTP(t, httpTool, inv, "GET", task.Origins[0]+"/save", "", "")
	finding := &findingTool{store: capability.store, onSaved: func(context.Context, string) { capability.kickAutoVerify() }}
	created, message := executeFinding(t, finding, operation.Invocation{SessionID: inv.SessionID, TurnID: "turn-save", CallID: "call-save"},
		findingArguments(evidence.EvidenceID, "空闲保存候选"))
	if created == nil {
		t.Fatalf("候选未保存：%s", message)
	}
	// 研究仍在运行：保存候选不发起。
	launcher.running[task.InitialSessionID] = true
	capability.processAutoVerify(t.Context())
	countRuns := func() int {
		var count int
		if err := capability.store.read(t.Context(), func(ctx context.Context, db bun.IDB) error {
			return db.NewRaw(`SELECT count(*) FROM webapi_auto_verify_runs WHERE task_id = ?`, task.ID).Scan(ctx, &count)
		}); err != nil {
			t.Fatal(err)
		}
		return count
	}
	if countRuns() != 0 {
		t.Fatal("研究运行中发起了自动验证")
	}
	// 研究空闲后下一次检查发起。
	launcher.running[task.InitialSessionID] = false
	capability.processAutoVerify(t.Context())
	if countRuns() != 1 {
		t.Fatalf("研究空闲后未发起：%d", countRuns())
	}
}

func TestAutoVerifyFailureNotRetriedAndVisible(t *testing.T) {
	f := newAutoVerifyFixture(t)
	task := f.saveTask("t-fail")
	findingID, _ := f.addFinding(task.ID, "会失败的候选", simpleContent(), nil)
	f.launcher.runReject = &aop.Rejection{Code: "UNAVAILABLE", Message: "合成：节点拒绝"}
	f.tick()
	runs := f.runs(task.ID)
	if len(runs) != 1 || runs[0].Status != autoVerifyFailed || runs[0].ErrorKind != "run_turn" || runs[0].EndedAt == "" {
		t.Fatalf("失败尝试 %+v", runs)
	}
	f.tick()
	f.tick()
	if runs := f.runs(task.ID); len(runs) != 1 {
		t.Fatalf("失败后自动重试：%+v", runs)
	}
	// 候选视图可见失败状态；人工仍可发起验证。
	status, detail, raw := f.do("GET", "/api/webapi/tasks/"+task.ID+"/findings/"+findingID, "")
	if status != 200 {
		t.Fatalf("候选详情 = %d %s", status, raw)
	}
	state, _ := detail["auto_verify"].(map[string]any)
	if state == nil || state["state"] != autoVerifyFailed || state["error_kind"] != "run_turn" || state["enabled"] != true {
		t.Fatalf("候选视图 auto_verify = %+v", detail["auto_verify"])
	}
	// 会话结束无判读也记为失败，且不再重试。
	secondID, secondRev := f.addFinding(task.ID, "无判读候选", simpleContent(), nil)
	f.launcher.runReject = nil
	f.tick()
	runs = f.runs(task.ID)
	var started *autoVerifyRunModel
	for index := range runs {
		if runs[index].FindingID == secondID && runs[index].FindingRevisionID == secondRev && runs[index].Status == autoVerifyStarted {
			started = &runs[index]
		}
	}
	if started == nil {
		t.Fatalf("未发起第二个候选：%+v", runs)
	}
	verification := f.verification(started.VerificationID)
	f.launcher.ended[verification.SessionID] = true
	f.tick()
	runs = f.runs(task.ID)
	if runs[len(runs)-1].Status != autoVerifyFailed || runs[len(runs)-1].ErrorKind != "no_result" {
		t.Fatalf("结束无判读 = %+v", runs)
	}
	f.tick()
	if len(f.runs(task.ID)) != len(runs) {
		t.Fatalf("no_result 后重试：%+v", f.runs(task.ID))
	}
}

func TestAutoVerifyArchivedTaskAndDeleteCleanup(t *testing.T) {
	f := newAutoVerifyFixture(t)
	archived := f.saveTask("t-archived")
	if err := f.capability.store.write(f.t.Context(), nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO chat_sessions (id, node_id, status, archived, title, agent_name, session_json, created_at, updated_at)
VALUES (?, 'node-a', 'idle', true, '', '', '{}', '2026-11-27T00:00:00Z', '2026-11-27T00:00:00Z')`, archived.InitialSessionID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.addFinding(archived.ID, "归档任务候选", simpleContent(), nil)
	f.tick()
	if runs := f.runs(archived.ID); len(runs) != 0 {
		t.Fatalf("归档任务仍触发：%+v", runs)
	}

	deleted := f.saveTask("t-delete")
	f.addFinding(deleted.ID, "待删除候选", simpleContent(), nil)
	f.tick()
	if runs := f.runs(deleted.ID); len(runs) != 1 {
		t.Fatalf("删除前未发起：%+v", runs)
	}
	f.do("PUT", "/api/webapi/tasks/"+deleted.ID+"/auto-verify", `{"enabled":false}`)
	if status, _, raw := f.do("DELETE", "/api/webapi/tasks/"+deleted.ID, ""); status != 200 {
		t.Fatalf("删除任务 = %d %s", status, raw)
	}
	var runs, switches int
	if err := f.capability.store.read(f.t.Context(), func(ctx context.Context, db bun.IDB) error {
		if err := db.NewRaw(`SELECT count(*) FROM webapi_auto_verify_runs WHERE task_id = ?`, deleted.ID).Scan(ctx, &runs); err != nil {
			return err
		}
		return db.NewRaw(`SELECT count(*) FROM webapi_task_auto_verify WHERE task_id = ?`, deleted.ID).Scan(ctx, &switches)
	}); err != nil || runs != 0 || switches != 0 {
		t.Fatalf("删除后残留 runs=%d switches=%d err=%v", runs, switches, err)
	}
}

func TestEffectiveSeverityHumanOverAIFallbackAndFilter(t *testing.T) {
	f := newAutoVerifyFixture(t)
	task := f.saveTask("t-sev")
	findingID, revisionID := f.addFinding(task.ID, "订单越权", simpleContent(), nil)
	verificationID := f.addVerification(task.ID, findingID, revisionID, "")
	f.addSeverityResult(verificationID, "supported", "high")
	key := "finding:" + findingID

	list := func(query string) (map[string]any, map[string]any) {
		f.t.Helper()
		status, value, raw := f.do("GET", "/api/webapi/vulns?task_id=t-sev"+query, "")
		if status != 200 {
			f.t.Fatalf("GET /vulns = %d %s", status, raw)
		}
		items := value["items"].([]any)
		if len(items) != 1 {
			return value, nil
		}
		return value, items[0].(map[string]any)
	}
	total, item := list("")
	if item == nil || item["severity_effective"] != "high" || item["severity_source"] != "ai" || item["suggested_severity"] != "high" {
		t.Fatalf("AI 生效 = %+v", item)
	}
	if triage := item["triage"].(map[string]any); triage["severity"] != "" || triage["severity_effective"] != "high" || triage["severity_source"] != "ai" {
		t.Fatalf("triage 视图 = %+v", triage)
	}
	if counts := total["counts"].(map[string]any); counts["by_severity"].(map[string]any)["high"] != float64(1) {
		t.Fatalf("counts = %+v", total["counts"])
	}
	if _, item = list("&severity=high"); item == nil {
		t.Fatal("severity=high 未命中 AI 等级")
	}
	if _, item = list("&severity=critical"); item != nil {
		t.Fatal("severity=critical 命中了 AI 等级")
	}
	// 人工覆盖。
	status, value, raw := f.do("PUT", "/api/webapi/vulns/"+url.PathEscape(key)+"/triage", `{"severity":"critical"}`)
	if status != 200 || value["severity"] != "critical" || value["severity_effective"] != "critical" || value["severity_source"] != "human" {
		t.Fatalf("人工定级 = %d %s", status, raw)
	}
	_, item = list("")
	if item["severity_effective"] != "critical" || item["severity_source"] != "human" || item["suggested_severity"] != "high" {
		t.Fatalf("人工生效 = %+v", item)
	}
	if _, item = list("&severity=critical"); item == nil {
		t.Fatal("人工等级筛选未命中")
	}
	// 清空回落 AI，审计记来源变化。
	status, value, raw = f.do("PUT", "/api/webapi/vulns/"+url.PathEscape(key)+"/triage", `{"severity":""}`)
	if status != 200 || value["severity"] != "" || value["severity_effective"] != "high" || value["severity_source"] != "ai" {
		t.Fatalf("清除人工等级 = %d %s", status, raw)
	}
	_, item = list("")
	if item["severity_effective"] != "high" || item["severity_source"] != "ai" {
		t.Fatalf("回落 AI = %+v", item)
	}
	events := f.audits("vuln.triage")
	var clear map[string]any
	for _, event := range events {
		if summary, _ := event["summary"].(string); strings.Contains(summary, "→ 高危（AI 初判）") {
			clear = event
		}
	}
	if clear == nil {
		t.Fatalf("缺少清除降级审计：%+v", events)
	}
	changes := clear["detail"].(map[string]any)["changes"].(map[string]any)
	if severity := changes["severity_source"].(map[string]any); severity["from"] != SeveritySourceHuman || severity["to"] != SeveritySourceAI {
		t.Fatalf("审计来源变化 = %+v", changes)
	}
	// 漏洞卡与总览。
	status, card, raw := f.do("GET", "/api/webapi/vulns/"+url.PathEscape(key)+"/card", "")
	if status != 200 {
		t.Fatalf("漏洞卡 = %d %s", status, raw)
	}
	header := card["header"].(map[string]any)
	if header["severity_effective"] != "high" || header["severity_source"] != "ai" || header["severity"] != "" {
		t.Fatalf("漏洞卡 header = %+v", header)
	}
	status, overview, raw := f.do("GET", "/api/webapi/overview?days=30", "")
	if status != 200 {
		t.Fatalf("总览 = %d %s", status, raw)
	}
	vulns := overview["vulns"].(map[string]any)
	if vulns["open_by_severity"].(map[string]any)["high"] != float64(1) {
		t.Fatalf("总览 by severity = %+v", vulns["open_by_severity"])
	}
	if todo := overview["todo"].(map[string]any); todo["unrated"] != float64(0) {
		t.Fatalf("总览待定级 = %+v", todo)
	}
	// 候选视图也带生效等级与自动验证状态。
	status, detail, raw := f.do("GET", "/api/webapi/tasks/"+task.ID+"/findings/"+findingID, "")
	if status != 200 || detail["severity_effective"] != "high" || detail["severity_source"] != "ai" {
		t.Fatalf("候选视图 = %d %s", status, raw)
	}
}

func TestVulnsTaskIDFilterIntersects(t *testing.T) {
	f := newAutoVerifyFixture(t)
	first := f.saveTask("t-filter-a")
	second := f.saveTask("t-filter-b")
	firstFinding, _ := f.addFinding(first.ID, "任务一候选", simpleContent(), nil)
	f.addFinding(second.ID, "任务二候选", simpleContent(), nil)
	status, value, raw := f.do("GET", "/api/webapi/vulns?task_id=t-filter-a", "")
	if status != 200 {
		t.Fatalf("task 过滤 = %d %s", status, raw)
	}
	items := value["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["id"] != "finding:"+firstFinding {
		t.Fatalf("task 过滤结果 = %+v", items)
	}
	if counts := value["counts"].(map[string]any); counts["pending"] != float64(1) {
		t.Fatalf("task 过滤计数 = %+v", counts)
	}
	if status, value, _ := f.do("GET", "/api/webapi/vulns?task_id=t-filter-a&asset_id=a1", ""); status != 200 || len(value["items"].([]any)) != 0 {
		t.Fatalf("task 与 asset 交集 = %+v", value)
	}
	if status, _, _ := f.do("GET", "/api/webapi/vulns?task_id=bad%2Fid", ""); status != 400 {
		t.Fatalf("非法 task_id = %d", status)
	}
	// 不传 task_id 行为不变（两个任务的候选都在）。
	if status, value, _ := f.do("GET", "/api/webapi/vulns", ""); status != 200 || len(value["items"].([]any)) != 2 {
		t.Fatalf("全局列表 = %+v", value)
	}
}

func TestNotifyTitleUsesEffectiveSeverity(t *testing.T) {
	f := newNotifyFixture(t)
	f.createAsset("a1")
	f.launchManual("a1", "t1")
	f.enable(false, "")
	fid, frev := f.addFinding("t1", "订单接口越权读取", notifyContent(), nil)
	flow := notifyFlow("GET", "https://api.example.test/orders/1002", "", `{"order":"1002"}`)
	v := f.verify("t1", fid, frev, "supported", flow)
	f.setSuggestion(v.VerificationID, "high")
	item := f.notifications()[0]
	message, err := f.capability.buildNotifyMessage(f.t.Context(), item, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(message.markdown, "**【新确认漏洞】【AI 建议·高危】") {
		t.Fatalf("AI 标题 = %q", strings.SplitN(message.markdown, "\n", 2)[0])
	}
	// 人工等级覆盖后标题用人工等级（不带 AI 建议前缀）。
	key := vulnOf(f.vulns("a1", ""), fid).ID
	if status, _, raw := f.do("PUT", "/api/webapi/vulns/"+url.PathEscape(key)+"/triage", `{"severity":"critical"}`); status != 200 {
		t.Fatalf("人工定级 = %d %s", status, raw)
	}
	message, err = f.capability.buildNotifyMessage(f.t.Context(), item, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(message.markdown, "**【新确认漏洞】【严重】") {
		t.Fatalf("人工标题 = %q", strings.SplitN(message.markdown, "\n", 2)[0])
	}
}

// audits 经审计查询接口读取指定动作（倒序）。
// setSuggestion 在已保存的 supported 判读上补 AI 建议等级（不进 triage）。
func (f *notifyFixture) setSuggestion(verificationID, severity string) {
	f.t.Helper()
	ctx := f.t.Context()
	var raw string
	if err := f.capability.store.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewRaw(`SELECT payload_json FROM webapi_verification_results WHERE verification_id = ?`, verificationID).Scan(ctx, &raw)
	}); err != nil {
		f.t.Fatal(err)
	}
	var stored map[string]any
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		f.t.Fatal(err)
	}
	payload, _ := stored["payload"].(map[string]any)
	payload["suggested_severity"], payload["severity_reason"] = severity, "演示理由"
	updated, _ := json.Marshal(stored)
	if err := f.capability.store.write(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE webapi_verification_results SET payload_json = ? WHERE verification_id = ?`, string(updated), verificationID)
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *autoVerifyFixture) audits(action string) []map[string]any {
	f.t.Helper()
	status, value, raw := f.do("GET", "/api/webapi/audit?action="+url.QueryEscape(action)+"&limit=100", "")
	if status != 200 {
		f.t.Fatalf("audit = %d %s", status, raw)
	}
	out := []map[string]any{}
	for _, item := range value["items"].([]any) {
		out = append(out, item.(map[string]any))
	}
	return out
}
