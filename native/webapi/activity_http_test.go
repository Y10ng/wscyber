package webapi

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	aop "github.com/chainreactors/cyber/aop"
	types "github.com/chainreactors/cyber/core/types"
)

// B-A1 任务活动流：全部为合成数据（example.test 演示目标、虚构接口与文字）。

type activityResponse struct {
	TaskID     string         `json:"task_id"`
	Items      []ActivityItem `json:"items"`
	HasMore    bool           `json:"has_more"`
	NextCursor *string        `json:"next_cursor"`
	Counts     ActivityCounts `json:"counts"`
}

func activityAt(raw string) time.Time {
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		panic(err)
	}
	return at
}

func assistantText(parts ...*aop.Content) *aop.Event {
	return &aop.Event{Payload: &aop.Event_Message{Message: &aop.Message{Role: "assistant", Content: parts}}}
}

func textPart(text string) *aop.Content {
	return &aop.Content{Value: &aop.Content_Text{Text: &aop.TextContent{Text: text}}}
}

func turnEnded(stop string) *aop.Event {
	return &aop.Event{Payload: &aop.Event_TurnEnded{TurnEnded: &aop.TurnEnded{StopReason: stop}}}
}

// activityOracle 提出一个 Oracle 并依次认领、结论；返回 Oracle id。
func activityOracle(t *testing.T, store *taskStore, taskID, question, category, close, summary, findingID string, base time.Time) string {
	t.Helper()
	ctx := context.Background()
	results, err := store.boardProposeOracles(ctx, taskID, "model", "s-"+strings.ToLower(taskID), []boardOracleProposal{{question: question, category: category, priority: "high"}}, base)
	if err != nil {
		t.Fatal(err)
	}
	number, _ := parseOracleNumber(results[0].Number)
	claim := boardOracleChange{actor: "model", sessionID: "s-" + strings.ToLower(taskID), apply: func(model *boardOracleModel) (string, error) {
		model.Status = oracleInProgress
		return "认领", nil
	}}
	if _, err := store.boardChangeOracle(ctx, taskID, number, claim, base.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if close == "" {
		return results[0].ID
	}
	done := boardOracleChange{actor: "model", sessionID: "s-" + strings.ToLower(taskID), apply: func(model *boardOracleModel) (string, error) {
		model.Status, model.ResultSummary, model.EvidenceIDsJSON, model.FindingID = close, summary, `["ev-o"]`, findingID
		return summary, nil
	}}
	if _, err := store.boardChangeOracle(ctx, taskID, number, done, base.Add(20*time.Minute)); err != nil {
		t.Fatal(err)
	}
	return results[0].ID
}

func seedActivity(t *testing.T, f *globalFixture) {
	t.Helper()
	ctx := context.Background()
	store := f.cap.store
	f.task("TA", "", "活动流演示任务", "演示", "https://shop.example.test", "s-ta", "2026-11-20T00:00:00Z")
	f.task("TB", "", "另一个任务", "演示", "https://other.example.test", "s-tb", "2026-11-20T00:00:00Z")

	// 候选 F1 + 验证（supported，建议等级 high）+ 复测 + 报告。
	payload, _ := json.Marshal(storedFindingPayload{Canonical: "{}", Content: findingContent{Title: "订单越权", Description: "可读取他人订单（演示）", Steps: []findingStepInput{}},
		Evidence: []FindingEvidenceSnapshot{{EvidenceID: "ev-f1", Relation: "supporting", Method: "GET", URL: "https://shop.example.test/api/orders/1"}}})
	f.exec(`INSERT INTO webapi_findings (id, task_id, number, status, current_revision, current_revision_id, created_at, updated_at) VALUES ('wf_F1', 'TA', 7, 'candidate', 1, 'wfr_F1', '2026-11-20T03:00:00Z', '2026-11-20T03:00:00Z')`)
	f.exec(`INSERT INTO webapi_finding_revisions (id, finding_id, task_id, number, revision, session_id, turn_id, call_id, payload_json, title, created_at) VALUES ('wfr_F1', 'wf_F1', 'TA', 7, 1, 's-ta', 'turn-1', 'c-f1', ?, '订单越权', '2026-11-20T03:00:00Z')`, string(payload))
	f.session("s-v1")
	f.exec(`INSERT INTO webapi_verifications (id, task_id, finding_id, source_revision_id, session_id, created_at) VALUES ('v1', 'TA', 'wf_F1', 'wfr_F1', 's-v1', '2026-11-20T03:10:00Z')`)
	result, _ := json.Marshal(storedVerificationResult{Canonical: "x", Payload: verificationToolPayload{Verdict: "supported", Method: "演示", Summary: "换用户 B 的令牌仍可读取（演示）", SuggestedSeverity: SeverityHigh},
		Evidence: []FindingEvidenceSnapshot{{EvidenceID: "ev-v1"}}})
	f.exec(`INSERT INTO webapi_verification_results (verification_id, session_id, turn_id, call_id, payload_json, created_at) VALUES ('v1', 's-v1', 'turn-v', 'c-v1', ?, '2026-11-20T03:20:00Z')`, string(result))
	f.event("s-v1", "2026-11-20T03:21:00Z", "turn-v", turnEnded("completed"))
	f.retest("r1", "TA", "F1", "s-r1", "reproducible", "2026-11-20T04:00:00Z")
	f.report("rep1", "TA", "s-rep1", "F1", "2026-11-20T05:00:00Z", "商城越权报告", "2026-11-20T05:10:00Z")

	// Oracle：O-001 authz 认领→成立（结论 900 字，超出 800 截断），O-002 injection 认领→不成立。
	activityOracle(t, store, "TA", "订单接口是否校验归属？", "authz", oracleHolds, strings.Repeat("证", 900), "wf_F1", activityAt("2026-11-20T01:00:00Z"))
	injection := activityOracle(t, store, "TA", "搜索参数是否拼接查询？", "injection", oracleRefuted, "参数被转义（演示）", "", activityAt("2026-11-20T01:05:00Z"))
	// 子 Agent 会话结束（lane = 其 Oracle 的 category）。
	f.exec(`INSERT INTO webapi_task_subsessions (session_id, task_id, parent_session_id, parent_call_id, oracle_id, agent_name, status, stop_reason, error, created_at, ended_at) VALUES ('s-sub', 'TA', 's-ta', 'call-sub', ?, 'oracle_explorer', 'ended', 'completed', '', '2026-11-20T01:06:00Z', '2026-11-20T01:26:00Z')`, injection)

	// 事实：两条，撤回一条。
	write, err := store.boardWriteFacts(ctx, "TA", "s-ta", "turn-1", "call-f", []boardFactInput{
		{Kind: "auth", Subject: "登录方式", Statement: "使用 Bearer 令牌（演示）", Confidence: factConfirmed, EvidenceIDs: []string{"ev-1"}},
		{Kind: "tech", Subject: "框架", Statement: "疑似某演示框架", Confidence: factInferred},
	}, nil, activityAt("2026-11-20T02:00:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.boardWriteFacts(ctx, "TA", "s-ta", "turn-1", "call-r", nil, []string{write.Added[1]}, activityAt("2026-11-20T02:30:00Z")); err != nil {
		t.Fatal(err)
	}

	// 研究会话事件。turn-1：一轮，含思维链（不得出现）；turn-2：Goal 两轮（eval_end 分轮），第二轮含工具调用（参数/结果不得出现），
	// 最终回复首行 200 字、正文 >800 字；turn-3：无 TurnEnded 但之后有 turn-4 → 中断；turn-4 进行中 → 无 reasoning 条目。
	f.event("s-ta", "2026-11-20T06:00:00Z", "turn-1", userMessage())
	f.event("s-ta", "2026-11-20T06:00:10Z", "turn-1", assistantText(
		&aop.Content{Value: &aop.Content_Reasoning{Reasoning: &aop.ReasoningContent{Text: "THINK-MARK 思维链原文"}}},
		textPart("第一轮：订单接口值得关注\n下一步对比两个用户。")))
	f.event("s-ta", "2026-11-20T06:00:20Z", "turn-1", turnEnded("completed"))
	f.event("s-ta", "2026-11-20T07:00:00Z", "turn-2", userMessage())
	f.event("s-ta", "2026-11-20T07:00:02Z", "turn-2", assistantText(textPart("第一小轮小结")))
	f.event("s-ta", "2026-11-20T07:00:03Z", "turn-2", &aop.Event{Payload: &aop.Event_Status{Status: &aop.Status{State: types.EvalStateEnd}}})
	f.event("s-ta", "2026-11-20T07:00:05Z", "turn-2", assistantText(textPart("先看一下"),
		&aop.Content{Value: &aop.Content_ToolCall{ToolCall: &aop.ToolCall{Id: "call-1", Name: "webapi_http", Arguments: &aop.EncodedValue{Data: []byte(`{"url":"https://shop.example.test/TOOL-ARG-MARK"}`), MediaType: "application/json"}}}}))
	f.event("s-ta", "2026-11-20T07:00:06Z", "turn-2", &aop.Event{Payload: &aop.Event_ToolResult{ToolResult: &aop.ToolResult{CallId: "call-1", Name: "webapi_http", Output: []*aop.Content{textPart("TOOL-RESULT-MARK")}}}})
	f.event("s-ta", "2026-11-20T07:00:10Z", "turn-2", assistantText(textPart(strings.Repeat("标", 200)+"\n"+strings.Repeat("文", 900))))
	f.event("s-ta", "2026-11-20T07:00:20Z", "turn-2", turnEnded("completed"))
	f.event("s-ta", "2026-11-20T08:00:00Z", "turn-3", userMessage())
	f.event("s-ta", "2026-11-20T08:00:05Z", "turn-3", assistantText(textPart("被打断前的回复")))
	f.event("s-ta", "2026-11-20T09:00:00Z", "turn-4", userMessage())
	f.event("s-ta", "2026-11-20T09:00:05Z", "turn-4", assistantText(textPart("进行中的回复")))

	// 他任务数据：不得混入。
	activityOracle(t, store, "TB", "他任务问题", "ssrf", "", "", "", activityAt("2026-11-20T01:00:00Z"))
	if _, err := store.boardWriteFacts(ctx, "TB", "s-tb", "turn-x", "call-x", []boardFactInput{{Kind: "other", Subject: "OTHER-TASK", Statement: "他任务事实", Confidence: factInferred}}, nil, activityAt("2026-11-20T02:00:00Z")); err != nil {
		t.Fatal(err)
	}
	f.finding("FB", "TB", "OTHER-TASK 候选", "GET", "https://other.example.test/x", "2026-11-20T03:00:00Z")
	f.event("s-tb", "2026-11-20T06:00:00Z", "turn-x", assistantText(textPart("OTHER-TASK 回复")))
	f.event("s-tb", "2026-11-20T06:00:01Z", "turn-x", turnEnded("completed"))
}

func TestActivityReasoningStatus(t *testing.T) {
	tests := []struct {
		stop string
		want string
	}{
		{stop: "completed", want: activityCompleted},
		{stop: "terminated", want: activityCompleted},
		{stop: "stopped", want: activityCompleted},
		{stop: "error", want: activityError},
		{stop: "budget", want: activityInterrupt},
		{stop: "canceled", want: activityInterrupt},
		{stop: "unknown", want: activityInterrupt},
	}
	for _, test := range tests {
		t.Run(test.stop, func(t *testing.T) {
			if got := reasoningStatus(test.stop); got != test.want {
				t.Fatalf("reasoningStatus(%q) = %q, want %q", test.stop, got, test.want)
			}
		})
	}
}

// 空任务：items 是空数组而不是 null（前端无需兜底）。
func TestActivityFeedEmptyItemsArray(t *testing.T) {
	f := newGlobalFixture(t)
	if _, err := f.cap.store.Save(t.Context(), "TE", "合成目标", "空活动", []string{"http://example.test"}); err != nil {
		t.Fatal(err)
	}
	status, raw := f.do("GET", "/api/webapi/tasks/TE/activity", "")
	if status != 200 || !strings.Contains(raw, `"items":[]`) {
		t.Fatalf("空任务活动 = %d %s", status, raw)
	}
}

func TestActivityFeed(t *testing.T) {
	f := newGlobalFixture(t)
	seedActivity(t, f)

	var all activityResponse
	f.getJSON("/api/webapi/tasks/TA/activity?limit=500", &all)
	if all.TaskID != "TA" || all.HasMore || all.NextCursor != nil {
		t.Fatalf("envelope = %+v", all)
	}
	const total = 21
	if len(all.Items) != total || all.Counts.Total != total {
		ids := []string{}
		for _, item := range all.Items {
			ids = append(ids, item.ID)
		}
		t.Fatalf("items = %d counts = %d: %v", len(all.Items), all.Counts.Total, ids)
	}
	wantKinds := map[string]int{"oracle": 6, "fact": 3, "finding": 1, "verification": 1, "retest": 1, "report": 1, "reasoning": 4, "session": 4}
	for kind, want := range wantKinds {
		if all.Counts.ByKind[kind] != want {
			t.Fatalf("by_kind = %v", all.Counts.ByKind)
		}
	}
	if all.Counts.ByLane["main"] != 14 || all.Counts.ByLane["authz"] != 3 || all.Counts.ByLane["injection"] != 4 || all.Counts.ByLane["ssrf"] != 0 {
		t.Fatalf("by_lane = %v", all.Counts.ByLane)
	}
	if sev := all.Counts.FindingsBySeverity; sev["high"] != 1 || sev["unrated"] != 0 || len(sev) != 6 {
		t.Fatalf("findings_by_severity = %v", sev)
	}

	// 排序：at 倒序、同时刻 id 倒序；他任务数据不混入。
	byID := map[string]ActivityItem{}
	for index, item := range all.Items {
		byID[item.ID] = item
		if index > 0 {
			prev := all.Items[index-1]
			prevAt, _ := time.Parse(time.RFC3339Nano, prev.At)
			at, _ := time.Parse(time.RFC3339Nano, item.At)
			if at.After(prevAt) || (at.Equal(prevAt) && item.ID > prev.ID) {
				t.Fatalf("order broken at %d: %s %s after %s %s", index, item.At, item.ID, prev.At, prev.ID)
			}
		}
		raw, _ := json.Marshal(item)
		for _, leak := range []string{"OTHER-TASK", "他任务", "THINK-MARK", "TOOL-ARG-MARK", "TOOL-RESULT-MARK", "进行中的回复"} {
			if strings.Contains(string(raw), leak) {
				t.Fatalf("item %s leaks %q: %s", item.ID, leak, raw)
			}
		}
		if utf8.RuneCountInString(item.Title) > 160 || utf8.RuneCountInString(item.Summary) > 800 || item.Refs.EvidenceIDs == nil {
			t.Fatalf("limits/refs = %s", raw)
		}
	}
	if all.Items[0].ID != "reasoning:s-ta:turn-3:1" || all.Items[0].Status != "interrupted" {
		t.Fatalf("newest = %+v", all.Items[0])
	}

	// Oracle：成立事件用完整 result_summary（截断标记），带结论证据与关联候选。
	var holds, claim ActivityItem
	for _, item := range all.Items {
		if item.Kind == "oracle" && item.Category == "authz" && item.Status == "holds" {
			holds = item
		}
		if item.Kind == "oracle" && item.Category == "authz" && item.Status == "in_progress" {
			claim = item
		}
	}
	if holds.OracleNumber != "O-001" || holds.Lane != "authz" || !holds.SummaryTruncated || utf8.RuneCountInString(holds.Summary) != 800 ||
		holds.Refs.FindingID != "wf_F1" || holds.Refs.FindingNumber != "WSC-000007" || len(holds.Refs.EvidenceIDs) != 1 || holds.Refs.OracleID == "" ||
		!strings.HasSuffix(holds.ID, ":3") || holds.Title != "订单接口是否校验归属？" {
		t.Fatalf("holds = %+v", holds)
	}
	if claim.Summary != "认领" || claim.SummaryTruncated || !strings.HasSuffix(claim.ID, ":2") || claim.Refs.FindingID != "" {
		t.Fatalf("claim = %+v", claim)
	}

	// 事实：创建 + 撤回各一条。
	retracted := 0
	for _, item := range all.Items {
		if item.Kind == "fact" && item.Status == "retracted" {
			retracted++
			if !strings.HasSuffix(item.ID, ":retracted") || item.At != "2026-11-20T02:30:00Z" || item.Title != "框架" {
				t.Fatalf("retracted = %+v", item)
			}
		}
	}
	if retracted != 1 {
		t.Fatalf("retracted facts = %d", retracted)
	}

	finding := byID["finding:wf_F1"]
	if finding.Status != "candidate" || finding.Severity != "high" || finding.Title != "订单越权" || finding.Refs.FindingNumber != "WSC-000007" || finding.Refs.EvidenceIDs[0] != "ev-f1" {
		t.Fatalf("finding = %+v", finding)
	}
	verification := byID["verification:v1"]
	if verification.Status != "supported" || verification.Severity != "high" || verification.At != "2026-11-20T03:10:00Z" || verification.EndedAt == nil ||
		*verification.EndedAt != "2026-11-20T03:20:00Z" || verification.Title != "订单越权" || verification.Refs.VerificationID != "v1" || verification.Refs.EvidenceIDs[0] != "ev-v1" {
		t.Fatalf("verification = %+v", verification)
	}
	if retest := byID["retest:r1"]; retest.Status != "reproducible" || retest.Refs.RetestID != "r1" || retest.EndedAt == nil {
		t.Fatalf("retest = %+v", retest)
	}
	if report := byID["report:rep1"]; report.Status != "drafted" || report.Title != "商城越权报告" || report.Summary != "演示" || report.EndedAt == nil || *report.EndedAt != "2026-11-20T05:10:00Z" {
		t.Fatalf("report = %+v", report)
	}

	// reasoning：只取最终文字（不含思维链/工具参数/结果），Goal 轮次以 eval_end 分开。
	first := byID["reasoning:s-ta:turn-1:1"]
	if first.Status != "completed" || first.Title != "第一轮：订单接口值得关注" || first.Summary != "第一轮：订单接口值得关注\n下一步对比两个用户。" || first.Lane != "main" || first.Refs.SessionID != "s-ta" {
		t.Fatalf("turn-1 reasoning = %+v", first)
	}
	if round := byID["reasoning:s-ta:turn-2:1"]; round.Summary != "第一小轮小结" || round.Status != "completed" {
		t.Fatalf("turn-2 round 1 = %+v", round)
	}
	long := byID["reasoning:s-ta:turn-2:2"]
	if utf8.RuneCountInString(long.Title) != 160 || !strings.HasSuffix(long.Title, "…") || !long.SummaryTruncated || strings.Contains(long.Summary, "先看一下") {
		t.Fatalf("turn-2 round 2 = %+v", long)
	}

	// session：研究会话每个 TurnEnded、验证会话、子 Agent（lane = Oracle category）。
	if s := byID["session:s-ta:turn-2"]; s.Status != "completed" || s.Title != "研究会话" {
		t.Fatalf("research session = %+v", s)
	}
	if s := byID["session:s-v1:turn-v"]; s.Title != "独立验证会话" || s.Refs.VerificationID != "v1" || s.Refs.FindingNumber != "WSC-000007" {
		t.Fatalf("verification session = %+v", s)
	}
	if s := byID["session:s-sub"]; s.Lane != "injection" || s.Category != "injection" || s.OracleNumber != "O-002" || s.Status != "completed" || s.At != "2026-11-20T01:26:00Z" {
		t.Fatalf("subagent session = %+v", s)
	}

	// 翻页：limit=3 翻完无重无漏、顺序一致。
	seen := []string{}
	cursor := ""
	for page := 0; page < 20; page++ {
		path := "/api/webapi/tasks/TA/activity?limit=3"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		var resp activityResponse
		f.getJSON(path, &resp)
		if resp.Counts.Total != total {
			t.Fatalf("page counts = %+v", resp.Counts)
		}
		for _, item := range resp.Items {
			seen = append(seen, item.ID)
		}
		if !resp.HasMore {
			if resp.NextCursor != nil {
				t.Fatalf("last page cursor = %v", *resp.NextCursor)
			}
			break
		}
		if len(resp.Items) != 3 || resp.NextCursor == nil {
			t.Fatalf("page = %+v", resp)
		}
		cursor = *resp.NextCursor
	}
	if len(seen) != total {
		t.Fatalf("paged %d items: %v", len(seen), seen)
	}
	for index, id := range seen {
		if all.Items[index].ID != id {
			t.Fatalf("paged order differs at %d: %s vs %s", index, id, all.Items[index].ID)
		}
	}

	// 默认 limit、错误参数、任务不存在。
	var defaults activityResponse
	f.getJSON("/api/webapi/tasks/TA/activity", &defaults)
	if len(defaults.Items) != total || defaults.HasMore {
		t.Fatalf("default page = %d %v", len(defaults.Items), defaults.HasMore)
	}
	for path, want := range map[string]int{
		"/api/webapi/tasks/NOPE/activity":          404,
		"/api/webapi/tasks/TA/activity?limit=501":  400,
		"/api/webapi/tasks/TA/activity?limit=0":    400,
		"/api/webapi/tasks/TA/activity?cursor=bad": 400,
	} {
		if status, raw := f.do("GET", path, ""); status != want {
			t.Fatalf("%s = %d %s", path, status, raw)
		}
	}

	// 他任务自身的活动只含自己的数据。
	var other activityResponse
	f.getJSON("/api/webapi/tasks/TB/activity", &other)
	if other.Counts.Total != 6 || other.Counts.ByLane["ssrf"] != 2 || other.Counts.FindingsBySeverity["unrated"] != 1 {
		t.Fatalf("TB counts = %+v", other.Counts)
	}
}
