package webapi

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	agentprompt "github.com/chainreactors/cyber/agent/prompt"
	provider "github.com/chainreactors/cyber/agent/provider"
	agentsession "github.com/chainreactors/cyber/agent/session"
	aop "github.com/chainreactors/cyber/aop"
	types "github.com/chainreactors/cyber/core/types"
	webservice "github.com/chainreactors/cyber/pkg/web/service"
)

// 全部为合成数据：临时库、example.test 演示目标、替身 Provider（带 usage 的 Agent 轮与 verdict 评估调用）。

var (
	agentRoundUsage = aop.TokenUsage{Model: "explore-fixture", InputTokens: 100, OutputTokens: 10, TotalTokens: 110}
	evalRoundUsage  = aop.TokenUsage{Model: "explore-fixture", InputTokens: 40, OutputTokens: 5, TotalTokens: 45}
)

// usageLoopProvider：Agent 轮返回文本；评估调用按提示词里出现的完成标准分别计数，第 1 次 continue、第 2 次 pass。
// 两类响应都带 usage。
type usageLoopProvider struct {
	mu       sync.Mutex
	criteria []string
	evals    map[string]int
	agent    int
}

func (p *usageLoopProvider) Name() string { return "usage-fixture" }

func (p *usageLoopProvider) ChatCompletion(_ context.Context, request *provider.ChatCompletionRequest) (*provider.ChatCompletionResponse, error) {
	evaluation := false
	for _, tool := range request.Tools {
		evaluation = evaluation || tool.GetName() == "verdict"
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !evaluation {
		p.agent++
		usage := agentRoundUsage
		return &provider.ChatCompletionResponse{Usage: &usage, Choices: []provider.Choice{{Message: provider.TextMessage("assistant", "本轮已整理接口与结论。"), FinishReason: "stop"}}}, nil
	}
	prompt := provider.MessageText(request.Messages[len(request.Messages)-1])
	key := ""
	for _, criteria := range p.criteria {
		if strings.Contains(prompt, "## Acceptance Criteria\n"+criteria+"\n") {
			key = criteria
		}
	}
	p.evals[key]++
	verdict := map[string]any{"pass": false, "continue": true, "reason": "仍有 Oracle 未结论", "feedback": "继续处理 O-001。", "inherit_context": true}
	if p.evals[key] >= 2 {
		verdict = map[string]any{"pass": true, "continue": false, "reason": "完成标准已满足", "feedback": "", "inherit_context": true}
	}
	arguments, _ := aop.JSONValue(verdict)
	message := &aop.Message{Role: "assistant", Content: []*aop.Content{{Value: &aop.Content_ToolCall{ToolCall: &aop.ToolCall{Id: fmt.Sprintf("verdict-%d", p.evals[key]), Name: "verdict", Arguments: arguments}}}}}
	usage := evalRoundUsage
	return &provider.ChatCompletionResponse{Usage: &usage, Choices: []provider.Choice{{Message: message, FinishReason: "tool_calls"}}}, nil
}

func startExploreTurn(t *testing.T, runtime *agentsession.Runtime, sessionID, text string, options *types.AgentRunOptions) {
	t.Helper()
	if response := runtime.OpenAOPSession(&aop.OpenSessionRequest{SessionId: sessionID, NodeId: "node-a"}); response.GetAccepted() == nil {
		t.Fatalf("open = %+v", response)
	}
	extensions, err := packRunOptions(options)
	if err != nil {
		t.Fatal(err)
	}
	if response := runtime.RunAOPTurn(t.Context(), &aop.RunTurnRequest{SessionId: sessionID, TurnId: "turn-" + sessionID, Extensions: extensions,
		Input: &aop.Message{Id: "msg-" + sessionID, Role: "user", Content: []*aop.Content{{Value: &aop.Content_Text{Text: &aop.TextContent{Text: text}}}}}}); response.GetAccepted() == nil {
		t.Fatalf("run = %+v", response)
	}
}

func waitExploreEnded(t *testing.T, events *exploreEvents, sessionIDs ...string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		done := true
		for _, sessionID := range sessionIDs {
			if open, ended := events.state(sessionID); open || !ended {
				done = false
			}
		}
		if done {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("turns did not end: %v", sessionIDs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// persistUsageEvents 模拟 Hub 把节点 Usage 事件写入 chat_aop_events（Hub 实际经原生事件流落库）。
func persistUsageEvents(t *testing.T, f *assetFixture, events *exploreEvents, sessionIDs ...string) {
	t.Helper()
	store, err := webservice.NewSQLiteStore(f.database.DSN(), SchemaModule())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, sessionID := range sessionIDs {
		if err := store.CreateSession(webservice.WithSystem(t.Context(), identityDefaultTenant), &types.SessionRecord{Session: &aop.Session{Id: sessionID, NodeId: "node-a", State: "open"}}); err != nil {
			t.Fatal(err)
		}
	}
	events.mu.Lock()
	usage := append([]*aop.Event(nil), events.usage...)
	events.mu.Unlock()
	for _, event := range usage {
		if _, _, err := store.AppendAOPEvent(t.Context(), event.GetSessionId(), event); err != nil {
			t.Fatal(err)
		}
	}
}

func usageReport(t *testing.T, f *assetFixture, taskID string) *UsageReport {
	t.Helper()
	report, err := f.capability.store.Usage(t.Context(), taskID, time.Time{}, time.Time{})
	if err != nil || report == nil {
		t.Fatalf("usage %q = %+v %v", taskID, report, err)
	}
	return report
}

func sessionRow(report *UsageReport, sessionID, role string) *UsageSession {
	for index := range *report.BySession {
		if row := &(*report.BySession)[index]; row.SessionID == sessionID && row.Role == role {
			return row
		}
	}
	return nil
}

func TestEvalUsageGoalLoopCountsEvaluatorCalls(t *testing.T) {
	f := newAssetFixture(t)
	criteria := map[string]string{"t1": "合成完成标准一：O-001 有结论。", "t2": "合成完成标准二：地图端点全部覆盖。"}
	for _, id := range []string{"t1", "t2"} {
		if status, _, raw := f.do("PUT", "/api/webapi/tasks/"+id, scenarioTaskJSON("")); status != 201 {
			t.Fatalf("create %s = %d %s", id, status, raw)
		}
		f.do("PUT", "/api/webapi/tasks/"+id+"/scenario", fmt.Sprintf(`{"max_rounds":3,"done_criteria":%q}`, criteria[id]))
	}
	llm := &usageLoopProvider{criteria: []string{criteria["t1"], criteria["t2"]}, evals: map[string]int{}}
	runtime, events := exploreHarness(t, f, f.capability.EvaluatorUsageProvider(llm))

	// 两个任务的研究会话并发跑两轮 Goal 循环，各自评估两次。
	sessions := map[string]string{}
	for _, id := range []string{"t1", "t2"} {
		task, _ := f.capability.store.Get(t.Context(), id)
		sessions[id] = task.InitialSessionID
		options, err := f.capability.store.researchRunOptions(t.Context(), id)
		if err != nil || options.EvalCriteria != criteria[id] {
			t.Fatalf("options %s = %+v %v", id, options, err)
		}
		startExploreTurn(t, runtime, task.InitialSessionID, strings.Join(webAPIFirstMessage(task), "\n"), options)
	}
	waitExploreEnded(t, events, sessions["t1"], sessions["t2"])
	// 认领失败：非研究会话开 Goal 模式（tracker 不认领）→ 评估仍登记，task 为空。
	llm.mu.Lock()
	llm.criteria = append(llm.criteria, "合成完成标准三")
	llm.mu.Unlock()
	startExploreTurn(t, runtime, "plain-session", "整理一份接口清单。", &types.AgentRunOptions{EvalCriteria: "合成完成标准三", EvalRounds: "3"})
	waitExploreEnded(t, events, "plain-session")

	llm.mu.Lock()
	if llm.agent != 6 || llm.evals[criteria["t1"]] != 2 || llm.evals[criteria["t2"]] != 2 || llm.evals["合成完成标准三"] != 2 {
		t.Fatalf("calls agent=%d evals=%v", llm.agent, llm.evals)
	}
	llm.mu.Unlock()
	// 上游评估调用仍不发 Usage 事件：每个会话只有两条（Agent 轮）。
	for _, sessionID := range []string{sessions["t1"], sessions["t2"], "plain-session"} {
		if got := events.count(sessionID, "usage"); got != 2 {
			t.Fatalf("usage events %s = %d", sessionID, got)
		}
	}
	persistUsageEvents(t, f, events, sessions["t1"], sessions["t2"], "plain-session")

	var rows []evalUsageModel
	if err := f.capability.store.sysORM(t).NewSelect().Model(&rows).Order("task_id", "created_at").Scan(t.Context()); err != nil || len(rows) != 6 {
		t.Fatalf("eval usage rows = %+v %v", rows, err)
	}
	for index, row := range rows {
		want := []string{"", "", "t1", "t1", "t2", "t2"}[index]
		wantSession := map[string]string{"": "", "t1": sessions["t1"], "t2": sessions["t2"]}[want]
		if row.TaskID != want || row.SessionID != wantSession || row.Model != "explore-fixture" || row.TotalTokens != 45 || row.InputTokens != 40 || row.OutputTokens != 5 {
			t.Fatalf("eval row %d = %+v", index, row)
		}
	}

	// 任务用量 = 两次 Agent 轮 + 两次评估；按会话：研究一行 + 评估一行（role=evaluator，session 为研究会话）。
	for _, id := range []string{"t1", "t2"} {
		report := usageReport(t, f, id)
		if report.Totals.TotalTokens != 2*110+2*45 || report.Totals.InputTokens != 2*100+2*40 || report.Totals.Calls != 4 {
			t.Fatalf("task %s totals = %+v", id, report.Totals)
		}
		research, evaluator := sessionRow(report, sessions[id], "research"), sessionRow(report, sessions[id], usageRoleEvaluator)
		if len(*report.BySession) != 2 || research == nil || evaluator == nil || research.TotalTokens != 220 || research.Calls != 2 || evaluator.TotalTokens != 90 || evaluator.Calls != 2 {
			t.Fatalf("task %s by_session = %+v", id, *report.BySession)
		}
	}
	// P5b（TENANCY §2.2）：认领不到会话的评估用量是平台级（tenant_id NULL）——default 租户视图看不到，
	// 只有未选租户的 system("")/admin("") 视图含它。
	tenantView := usageReport(t, f, "")
	if tenantView.Totals.TotalTokens != 6*110+4*45 || tenantView.Totals.Calls != 10 {
		t.Fatalf("default tenant totals = %+v", tenantView.Totals)
	}
	var nullRows int
	if err := f.capability.store.sysORM(t).NewRaw(`SELECT count(*) FROM webapi_eval_usage WHERE tenant_id IS NULL`).Scan(t.Context(), &nullRows); err != nil || nullRows != 2 {
		t.Fatalf("platform-level eval rows = %d %v", nullRows, err)
	}
	// 全部租户视图：三个会话 Agent 轮 6 次 + 评估 6 次；未归属的评估与非任务会话一起归 task_id=""。
	global, err := f.capability.store.Usage(webservice.WithSystem(t.Context(), ""), "", time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if global.Totals.TotalTokens != 6*110+6*45 || global.Totals.Calls != 12 {
		t.Fatalf("global totals = %+v", global.Totals)
	}
	byTask := map[string]UsageTotals{}
	for _, row := range *global.ByTask {
		byTask[row.TaskID] = row.UsageTotals
	}
	if byTask["t1"].TotalTokens != 310 || byTask["t2"].TotalTokens != 310 || byTask[""].TotalTokens != 310 {
		t.Fatalf("global by_task = %+v", *global.ByTask)
	}
	// 任务列表的 token 同口径。
	_, _, raw := f.do("GET", "/api/webapi/task-list", "")
	if strings.Count(raw, `"total_tokens":310`) != 2 {
		t.Fatalf("task list tokens: %s", raw)
	}
}

func TestEvalUsageAttributionAmbiguousOrUnclaimed(t *testing.T) {
	registry := newEvalClaimRegistry()
	evaluation := agentprompt.EvaluationContext{Goal: "开始探索。", Criteria: "相同标准", Trace: "Turns: 1 | Messages: 3 | Context tokens: 1/2"}
	prompt := "## Goal\n开始探索。\n\n## Acceptance Criteria\n相同标准\n\n## Execution Trace\nTurns: 1 | Messages: 3 | Context tokens: 1/2\n\n## 平台黑板\n\n同一黑板"
	if _, ok := registry.match(prompt, nil); ok {
		t.Fatal("matched without claim")
	}
	registry.record("s-a", "ta", evaluation, "## 平台黑板\n\n同一黑板")
	if claim, ok := registry.match(prompt, nil); !ok || claim.taskID != "ta" || claim.sessionID != "s-a" {
		t.Fatalf("unique claim = %+v %v", claim, ok)
	}
	// 黑板段不同：不命中。
	if _, ok := registry.match(strings.Replace(prompt, "同一黑板", "别的黑板", 1), nil); ok {
		t.Fatal("matched different board section")
	}
	// 两个会话的认领原文完全相同：不唯一 → 不归属。
	registry.record("s-b", "tb", evaluation, "## 平台黑板\n\n同一黑板")
	if claim, ok := registry.match(prompt, nil); ok {
		t.Fatalf("ambiguous claim attributed: %+v", claim)
	}
	// 过期登记被清理。
	registry.now = func() time.Time { return time.Now().Add(evalClaimTTL + time.Minute) }
	if _, ok := registry.match(prompt, nil); ok || len(registry.claims) != 0 {
		t.Fatalf("expired claims kept: %d", len(registry.claims))
	}

	// 非评估调用（多工具、同名不同描述、无工具）不识别为评估。
	verdict := &aop.ToolDefinition{Type: "function", Name: "verdict", Description: "Submit evaluation verdict"}
	for _, request := range []*provider.ChatCompletionRequest{
		{Tools: nil},
		{Tools: []*aop.ToolDefinition{verdict, {Name: "webapi_http"}}},
		{Tools: []*aop.ToolDefinition{{Name: "verdict", Description: "模型自定义同名工具"}}},
	} {
		if isEvaluatorRequest(request) {
			t.Fatalf("misidentified evaluator request: %+v", request.Tools)
		}
	}
	if !isEvaluatorRequest(&provider.ChatCompletionRequest{Tools: []*aop.ToolDefinition{verdict}}) {
		t.Fatal("upstream verdict request not identified")
	}
}
