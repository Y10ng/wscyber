package webapi

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	aop "github.com/chainreactors/cyber/aop"
	operationpb "github.com/chainreactors/cyber/aop/operation"
	"github.com/chainreactors/cyber/core/events"
	"github.com/chainreactors/cyber/core/extension"
	corehooks "github.com/chainreactors/cyber/core/hooks"
	"github.com/chainreactors/cyber/core/operation"
	coretool "github.com/chainreactors/cyber/core/tool"
	toolhooks "github.com/chainreactors/cyber/core/tool/hooks"
	"github.com/chainreactors/cyber/exts/guardrail"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"wscyber/native/auth"
)

// ReviewTimeout 是危险操作等待人工审批的上限；超时＝拒绝。
const ReviewTimeout = 10 * time.Minute

// 被拒/超时/取消的 webapi_http 记为未发送时的状态。
const (
	requestReviewDenied   = "review_denied"
	requestReviewExpired  = "review_expired"
	requestReviewCanceled = "review_canceled"
)

// readOnlyMethods 在 approval=all 时免审批（仍受高危信号约束）。
var readOnlyMethods = map[string]bool{"GET": true, "HEAD": true, "OPTIONS": true}

// httpReviewReason 是无自定义规则、内置规则全部启用时 webapi_http 的判定（与统一判定同一函数）；空串表示无需审批。
func httpReviewReason(approval, method, rawURL string, headers map[string]string, body []byte) string {
	req, err := http.NewRequest(method, rawURL, nil)
	if err != nil {
		return ""
	}
	decision := (&gateRules{approval: approval, disabled: map[string]bool{}}).decide(gateInput{Tool: ruleToolHTTP, HTTP: newGateHTTP(req, headers, body)})
	if decision.Outcome == gateAllow {
		return ""
	}
	return decision.Reason
}

type pendingReview struct {
	review *guardrail.Review
	ctx    context.Context
	done   chan struct{}
	note   string     // 人工决定时填写的说明（拒绝说明回传给 Agent）
	actor  auth.Actor // 人工决定的操作者（HTTP resolve 带登录用户；控制通道转发时为空）
}

// approvalRuntime 持有待审批调用与已批准调用；按 session 精确隔离。
// 只有 Resolve（经原生鉴权的 Hub 控制通道转发）能改变审批状态。
type approvalRuntime struct {
	mu       sync.Mutex
	timeout  time.Duration
	pending  map[string]*pendingReview
	approved map[string]struct{}
}

func newApprovalRuntime() *approvalRuntime {
	return &approvalRuntime{timeout: ReviewTimeout, pending: map[string]*pendingReview{}, approved: map[string]struct{}{}}
}

func callKey(inv operation.Invocation) string {
	return inv.SessionID + "\x00" + inv.TurnID + "\x00" + inv.CallID
}

// isApproved 供工具与命令边界核对：本调用是否经人工批准。
func (r *approvalRuntime) isApproved(inv operation.Invocation) bool {
	if r == nil || inv.SessionID == "" || inv.CallID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.approved[callKey(inv)]
	return ok
}

// markApproved 把本调用记为已获批（审批判断模型放行，AP2）；与人工批准一样在 Completed 时清除。
func (r *approvalRuntime) markApproved(inv operation.Invocation) {
	if r == nil || inv.SessionID == "" || inv.CallID == "" {
		return
	}
	r.mu.Lock()
	r.approved[callKey(inv)] = struct{}{}
	r.mu.Unlock()
}

func (r *approvalRuntime) forget(inv operation.Invocation) {
	r.mu.Lock()
	delete(r.approved, callKey(inv))
	r.mu.Unlock()
}

// review 发 PENDING 事件并阻塞到批准/拒绝/超时/取消，再发终态事件。
// persist（可为 nil）在 PENDING 事件发出后同步调用以落审批记录（等待 webapi 全局写锁不阻塞 PENDING 事件）；
// 失败时在等待决定期间每秒重试。尝试上下文脱离调用的 deadline、随调用取消而取消，单次最长 approvalPersistWait。
// 返回终态与人工决定时填写的说明。
func (r *approvalRuntime) review(ctx, lifetime context.Context, stream *events.Stream, call *aop.ToolCall, ref *operationpb.Ref, reason string, persist func(context.Context, *guardrail.Review) error) (guardrail.ReviewState, reviewOutcome) {
	inv := operation.InvocationFromContext(ctx)
	id := ref.GetOperationId()
	if id == "" || call == nil || inv.SessionID == "" {
		return guardrail.ReviewState_REVIEW_STATE_CANCELED, reviewOutcome{}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(lifetime, cancel)
	defer stop()
	p := &pendingReview{ctx: ctx, done: make(chan struct{}), review: &guardrail.Review{
		Call: guardrail.SanitizeCall(call), Operation: proto.Clone(ref).(*operationpb.Ref), SessionId: inv.SessionID,
		Decision: &guardrail.Decision{Action: guardrail.Action_ACTION_REVIEW, Reason: guardrail.RedactText(reason)},
		State:    guardrail.ReviewState_REVIEW_STATE_PENDING, ExpiresAt: timestamppb.New(time.Now().Add(r.timeout)),
	}}
	r.mu.Lock()
	if ctx.Err() != nil || r.pending[id] != nil {
		r.mu.Unlock()
		return guardrail.ReviewState_REVIEW_STATE_CANCELED, reviewOutcome{}
	}
	r.pending[id] = p
	snapshot := proto.Clone(p.review).(*guardrail.Review)
	r.mu.Unlock()
	emitReview(stream, inv, snapshot)
	persisted := persist == nil
	tryPersist := func() {
		if persisted {
			return
		}
		attempt, cancelAttempt := context.WithTimeout(context.WithoutCancel(ctx), approvalPersistWait)
		stopAttempt := context.AfterFunc(ctx, cancelAttempt)
		persisted = persist(attempt, proto.Clone(snapshot).(*guardrail.Review)) == nil
		stopAttempt()
		cancelAttempt()
	}
	tryPersist()
	timer := time.NewTimer(time.Until(p.review.ExpiresAt.AsTime()))
	defer timer.Stop()
	retry := time.NewTicker(approvalPersistRetry)
	defer retry.Stop()
wait:
	for {
		select {
		case <-p.done:
			break wait
		case <-ctx.Done():
			r.finish(p, guardrail.ReviewState_REVIEW_STATE_CANCELED)
			break wait
		case <-timer.C:
			r.finish(p, guardrail.ReviewState_REVIEW_STATE_EXPIRED)
			break wait
		case <-retry.C:
			tryPersist()
		}
	}
	r.mu.Lock()
	state := p.review.State
	if state == guardrail.ReviewState_REVIEW_STATE_APPROVED && ctx.Err() != nil {
		state = guardrail.ReviewState_REVIEW_STATE_CANCELED
		p.review.State = state
	}
	if state == guardrail.ReviewState_REVIEW_STATE_APPROVED {
		r.approved[callKey(inv)] = struct{}{}
	}
	snapshot = proto.Clone(p.review).(*guardrail.Review)
	note, actor := p.note, p.actor
	r.mu.Unlock()
	emitReview(stream, inv, snapshot)
	return state, reviewOutcome{note: note, actor: actor}
}

// reviewOutcome 是人工决定附带的说明与操作者。
type reviewOutcome struct {
	note  string
	actor auth.Actor
}

// finishLocked 是唯一状态迁移；解决时同样核对取消与过期，迟到的批准不能放行。
func (r *approvalRuntime) finishLocked(p *pendingReview, state guardrail.ReviewState) bool {
	if p.review.State != guardrail.ReviewState_REVIEW_STATE_PENDING {
		return false
	}
	if p.ctx.Err() != nil {
		state = guardrail.ReviewState_REVIEW_STATE_CANCELED
	} else if !time.Now().Before(p.review.ExpiresAt.AsTime()) {
		state = guardrail.ReviewState_REVIEW_STATE_EXPIRED
	}
	p.review.State = state
	delete(r.pending, p.review.Operation.GetOperationId())
	close(p.done)
	return true
}

func (r *approvalRuntime) finish(p *pendingReview, state guardrail.ReviewState) {
	r.mu.Lock()
	r.finishLocked(p, state)
	r.mu.Unlock()
}

// Pending 列出某 session 当前待审批调用。
func (r *approvalRuntime) Pending(sessionID string) []*guardrail.Review {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*guardrail.Review, 0)
	for _, p := range r.pending {
		if p.review.SessionId == sessionID && p.ctx.Err() == nil && time.Now().Before(p.review.ExpiresAt.AsTime()) {
			out = append(out, proto.Clone(p.review).(*guardrail.Review))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Operation.GetOperationId() < out[j].Operation.GetOperationId() })
	return out
}

// sessionOf 返回挂起审批所属会话；不存在为空串。
func (r *approvalRuntime) sessionOf(operationID string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p := r.pending[operationID]; p != nil {
		return p.review.SessionId
	}
	return ""
}

// Resolve 只按 session+operation 精确匹配；source 记入终态事件。
func (r *approvalRuntime) Resolve(sessionID, operationID string, approve bool, source string) error {
	return r.ResolveNote(sessionID, operationID, approve, source, "", auth.Actor{})
}

// ResolveNote 同 Resolve，另带人工说明（≤500 字，由调用方校验）与操作者（审计 actor，TENANCY §8）。
func (r *approvalRuntime) ResolveNote(sessionID, operationID string, approve bool, source, note string, actor auth.Actor) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.pending[operationID]
	if p == nil || p.review.SessionId != sessionID {
		return errors.New("pending review not found in this session")
	}
	state := guardrail.ReviewState_REVIEW_STATE_REJECTED
	if approve {
		state = guardrail.ReviewState_REVIEW_STATE_APPROVED
	}
	r.finishLocked(p, state)
	if p.review.State != state {
		return errors.New("review is no longer pending")
	}
	p.review.ResolutionSource = source
	p.note, p.actor = note, actor
	return nil
}

func emitReview(stream *events.Stream, inv operation.Invocation, review *guardrail.Review) {
	if stream == nil {
		return
	}
	payload, err := anypb.New(review)
	if err != nil {
		return
	}
	event := &aop.Event{SessionId: inv.SessionID, TurnId: inv.TurnID, Emitter: "guardrail", Payload: &aop.Event_Extension{Extension: payload}}
	if review.Operation != nil {
		if ref, err := anypb.New(review.Operation); err == nil {
			event.Extensions = append(event.Extensions, ref)
		}
	}
	stream.Publish(event)
}

func reviewDenied(state guardrail.ReviewState, reason, note string) toolhooks.Admission {
	if note != "" {
		reason += "\n审批说明：" + note
	}
	return toolhooks.Admission{Deny: fmt.Errorf("%w: 人工审批结果 %s，未执行。%s", operation.ErrDenied, reviewStateText(state), reason)}
}

func reviewStateText(state guardrail.ReviewState) string {
	switch state {
	case guardrail.ReviewState_REVIEW_STATE_REJECTED:
		return "已拒绝"
	case guardrail.ReviewState_REVIEW_STATE_EXPIRED:
		return "超时（视为拒绝）"
	default:
		return "已取消"
	}
}

func unsentStatus(state guardrail.ReviewState) string {
	switch state {
	case guardrail.ReviewState_REVIEW_STATE_REJECTED:
		return requestReviewDenied
	case guardrail.ReviewState_REVIEW_STATE_EXPIRED:
		return requestReviewExpired
	default:
		return requestReviewCanceled
	}
}

// ApprovalExtension 在原生 tool.before / command.before 上按会话所属任务的测试策略
// 判定是否需人工审批；需审批时以 guardrail.Review 事件挂起，等人经 Hub 批准/拒绝。
// 只读工具与平台结果工具不审批。审批在工具执行前完成，不计入终端命令超时。
func (c *Capability) ApprovalExtension() extension.Extension {
	var subscriptions []*corehooks.Subscription
	var usageObserver, compactObserver interface{ Cancel() }
	return extension.Func{
		LoadFunc: func(scope *extension.Scope) error {
			registry, err := extension.Use[*corehooks.Registry](scope)
			if err != nil {
				return err
			}
			stream, err := extension.Use[*events.Stream](scope)
			if err != nil {
				return err
			}
			lifetime := scope.Lifetime()
			// 子 Agent 准入、预占清理与子会话 SessionStart/SessionEnd 归属（M5a，见 subagent.go）。
			subscriptions = append(subscriptions, c.subagentSubscriptions(registry)...)
			if observer := stream.Observe(c.observeSubsessionUsage); observer != nil {
				usageObserver = observer
			}
			// 压缩调用用量归属（B-R4，见 compact_usage.go）：观察 compact_start/compact_end 状态事件。
			if observer := stream.Observe(c.compactions.observe); observer != nil {
				compactObserver = observer
			}
			subscriptions = append(subscriptions,
				toolhooks.Before.On(registry, "wscyber-webapi-approval", func(ctx context.Context, event toolhooks.CallEvent) (toolhooks.Admission, error) {
					return c.admitTool(ctx, lifetime, stream, event)
				}),
				toolhooks.BeforeCommand.On(registry, "wscyber-webapi-command-approval", c.admitCommand),
				toolhooks.Completed.On(registry, "wscyber-webapi-approval-release", func(ctx context.Context, _ toolhooks.Completion) (struct{}, error) {
					c.approvals.forget(operation.InvocationFromContext(ctx))
					return struct{}{}, nil
				}),
			)
			return nil
		},
		CloseFunc: func(ctx context.Context) error {
			var result error
			if usageObserver != nil {
				usageObserver.Cancel()
			}
			if compactObserver != nil {
				compactObserver.Cancel()
			}
			for _, subscription := range subscriptions {
				result = errors.Join(result, subscription.Close(ctx))
			}
			return result
		},
	}
}

// admitTool 按统一判定（范围 → 规则层 → 人工，见 native/APPROVAL_RULES.md §1）处理 webapi_http / bash / write：
// 放行直接执行；规则拒绝不执行；需人工时有人值守挂起等待、无人值守任务直接拒绝并记录。
// webapi_http 不执行时按 recordUnsent 记未发送（规则拒绝 denied；人工被拒/超时/取消与无人值守 review_*）。
func (c *Capability) admitTool(ctx, lifetime context.Context, stream *events.Stream, event toolhooks.CallEvent) (toolhooks.Admission, error) {
	inv := operation.InvocationFromContext(ctx)
	name := event.Call.GetName()
	if name != "webapi_http" && name != "bash" && name != "write" {
		return toolhooks.Admission{}, nil
	}
	policy, task, err := c.store.policyForSession(ctx, inv.SessionID)
	if err != nil {
		return toolhooks.Admission{Deny: errors.New("无法读取任务测试策略，未执行")}, nil
	}
	arguments := string(event.Call.GetArguments().GetData())
	var input gateInput
	var pendingHTTP *httpPlan
	switch name {
	case "webapi_http":
		plan := planHTTP(ctx, c.store, c.secrets, inv, arguments)
		if plan == nil || plan.task == nil || plan.outOfScope {
			return toolhooks.Admission{}, nil // 工具自身按现有规则拒绝并如实记录（范围越界不经规则层，规则不能推翻）。
		}
		input = gateInput{Tool: ruleToolHTTP, HTTP: newGateHTTP(plan.req, plan.headers, plan.body)}
		pendingHTTP = plan
	case "bash":
		args, parseErr := coretool.ParseArgs[struct {
			Command string `json:"command"`
		}](arguments)
		if parseErr != nil {
			return toolhooks.Admission{}, nil // 原生工具自身报参数错误。
		}
		input = gateInput{Tool: ruleToolCommand, Command: args.Command}
	case "write":
		// 参数错误由原生工具自身报告；路径解析不出时只按档位与无路径条件的规则判。
		args, _ := coretool.ParseArgs[struct {
			Path string `json:"path"`
		}](arguments)
		input = gateInput{Tool: ruleToolWrite, Path: args.Path}
	}
	taskID := ""
	if task != nil {
		taskID = task.ID
	}
	decision := c.store.gateDecideJudge(ctx, taskID, policy.Approval, input, func() bool { return c.judgeActive(ctx) })
	var sub *taskSubsessionModel
	parent := ""
	if task != nil {
		if sub, _ = c.store.subsessionFor(ctx, inv.SessionID); sub != nil {
			parent = sub.ParentSessionID
		}
	}
	// 模型判断（AP2）：规则层结果为 judge 时调用判断模型，结论映射为 放行 / 拒绝 / 转人工。
	var judged *judgeResult
	if decision.Outcome == gateJudge {
		unattended, err := c.store.taskUnattended(ctx, taskID)
		if err != nil {
			log.Printf("webapi 审批判断：核对任务 %s 是否无人值守失败，按有人值守判断：%v", taskID, err)
		}
		result := c.judgeCall(ctx, c.judgeInputFor(ctx, task, policy, inv.SessionID, name, arguments, decision, unattended))
		judged = &result
		modelDecision := decision
		modelDecision.Reason = decision.Reason + "；" + result.text()
		switch result.Decision {
		case gateAllow:
			record := c.newGateRecord(ctx, inv, task, parent, name, arguments, modelDecision, gateAllow, gateDecidedModel)
			record.ModelJSON = result.modelJSON()
			c.recordGate(ctx, record)
			// 模型放行等同本调用获批：发送前复核与 command.before 兜底不再要求人工（Completed 时清除）。
			c.approvals.markApproved(inv)
			return toolhooks.Admission{}, nil
		case gateDeny:
			record := c.newGateRecord(ctx, inv, task, parent, name, arguments, modelDecision, gateDeny, gateDecidedModel)
			record.ModelJSON = result.modelJSON()
			c.recordGate(ctx, record)
			text := "审批判断模型拒绝，未执行。" + result.text() + "（触发：" + decision.Reason + "）"
			if pendingHTTP != nil {
				text = c.recordUnsentHTTP(ctx, inv, pendingHTTP, "denied", "审批判断模型拒绝："+result.Reason+"（触发："+decision.Reason+"）")
				return toolhooks.Admission{Deny: fmt.Errorf("%w: 审批判断模型拒绝，未执行。%s", operation.ErrDenied, text)}, nil
			}
			return toolhooks.Admission{Deny: fmt.Errorf("%w: %s", operation.ErrDenied, text)}, nil
		}
		decision = modelDecision // 转人工：审批原因带“模型：<理由>”
	}
	switch decision.Outcome {
	case gateAllow:
		if decision.WouldBe != nil { // 自定义放行覆盖了内置/档位：记下本来会怎样
			c.recordGate(ctx, c.newGateRecord(ctx, inv, task, parent, name, arguments, decision, gateAllow, gateDecidedUserRule))
		}
		return toolhooks.Admission{}, nil
	case gateDeny:
		c.recordGate(ctx, c.newGateRecord(ctx, inv, task, parent, name, arguments, decision, gateDeny, gateDecidedBy(decision.Source)))
		if pendingHTTP != nil {
			text := c.recordUnsentHTTP(ctx, inv, pendingHTTP, "denied", "审批规则拒绝："+decision.Reason)
			return toolhooks.Admission{Deny: fmt.Errorf("%w: 按审批规则拒绝，未执行。%s", operation.ErrDenied, text)}, nil
		}
		return toolhooks.Admission{Deny: fmt.Errorf("%w: 按审批规则拒绝，未执行。%s", operation.ErrDenied, decision.Reason)}, nil
	}
	// 需人工（含模型转人工、模型不可用按 on_error=review）。
	reason := decision.Reason
	if task != nil {
		reason += fmt.Sprintf("（任务 %s 测试策略 approval=%s）", task.ID, policy.Approval)
		if sub != nil {
			reason += "（子 Agent oracle_explorer 会话 " + inv.SessionID + "）"
		}
	}
	unattended, err := c.store.taskUnattended(ctx, taskID)
	if err != nil {
		// 读不到时按有人值守挂起（不执行、等人决定），不静默放行。
		log.Printf("webapi 审批：核对任务 %s 是否无人值守失败，按有人值守挂起：%v", taskID, err)
	}
	if unattended {
		rejected := decision
		rejected.Reason = reason
		if judged != nil {
			rejected.Outcome = gateReview // 模型转人工 → 无人值守自动拒绝（would_be=review）
		}
		record := c.newGateRecord(ctx, inv, task, parent, name, arguments, rejected, gateDeny, gateDecidedUnattended)
		if judged != nil {
			record.ModelJSON = judged.modelJSON()
		}
		c.recordAutoReject(ctx, record)
		text := unattendedDenyText + "原因：" + reason
		if pendingHTTP != nil {
			text = c.recordUnsentHTTP(ctx, inv, pendingHTTP, requestReviewDenied, "无人值守自动拒绝（需人工审批）："+reason) + "\n" + unattendedDenyText
		}
		return toolhooks.Admission{Deny: fmt.Errorf("%w: %s", operation.ErrDenied, text)}, nil
	}
	// 审批记录（R2）：挂起落 pending 行（同事务登记待发的 approval_pending 通知与拦截记录），终态同事务写审计、说明并撤销未发出的通知。
	draft := c.prepareApproval(ctx, inv, task, sub, name, arguments, reason)
	draft.gate = &gateDecisionModel{ID: newGateDecisionID(), TaskID: draft.record.TaskID, SessionID: inv.SessionID, ParentSessionID: parent, TurnID: inv.TurnID, CallID: inv.CallID,
		Tool: name, Summary: draft.record.Summary, Outcome: gateReview, DecidedBy: gateDecidedBy(decision.Source), RuleID: decision.RuleID, RuleName: decision.RuleName,
		Reason: draft.record.Reason, ApprovalID: draft.record.ID, CreatedAt: notifyTime(time.Now())}
	if judged != nil {
		draft.gate.DecidedBy, draft.gate.ModelJSON = gateDecidedModel, judged.modelJSON()
	}
	state, outcome := c.approvals.review(ctx, lifetime, stream, event.Call, event.Operation, reason, func(attempt context.Context, review *guardrail.Review) error {
		return c.persistApproval(attempt, draft, review)
	})
	note := outcome.note
	draft.note, draft.actor = note, outcome.actor
	c.finishApprovalRecord(ctx, draft, state)
	if state == guardrail.ReviewState_REVIEW_STATE_APPROVED {
		return toolhooks.Admission{}, nil
	}
	if pendingHTTP != nil {
		text := c.recordUnsentHTTP(ctx, inv, pendingHTTP, unsentStatus(state), "人工审批"+reviewStateText(state)+"："+reason)
		return reviewDenied(state, text, note), nil
	}
	return reviewDenied(state, reason, note), nil
}

// recordUnsentHTTP 记一条未发送的 webapi_http 证据并返回工具结果文案（不随调用取消丢失，最长 5s）。
func (c *Capability) recordUnsentHTTP(ctx context.Context, inv operation.Invocation, plan *httpPlan, status, reason string) string {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	result, _ := (&httpTool{store: c.store}).recordUnsent(cleanup, inv, plan.task.ID, plan.req, plan.body, status, reason)
	return coretool.ResultText(result)
}

// admitCommand 是 shell 展开后 command.before 的兜底（同样走规则层，不在此等待——此处已在终端超时计时内）：
// 自定义规则拒绝直接拒绝（即使本调用已获批）；自定义放行放行；命中内置规则且本调用未经人工批准时拒绝。
// 档位默认不在此再判（整条命令已在 tool.before 按档位判过）。本固定上游版本只有注册命令（如 tmux）经过 command.before，
// 外部程序不经过，所以动态展开由执行前的静态判定（内置规则 cmd.dynamic）保守要求审批。
func (c *Capability) admitCommand(ctx context.Context, event toolhooks.CommandEvent) (toolhooks.Admission, error) {
	inv := operation.InvocationFromContext(ctx)
	policy, task, err := c.store.policyForSession(ctx, inv.SessionID)
	if err != nil {
		return toolhooks.Admission{Deny: errors.New("无法读取任务测试策略，未执行")}, nil
	}
	words := append([]string{event.Name}, event.Args...)
	var invocations []cmdInvocation
	wordInvocations(words, "", 0, nil, &invocations)
	taskID := ""
	if task != nil {
		taskID = task.ID
	}
	decision := c.store.gateDecide(ctx, taskID, policy.Approval, gateInput{Tool: ruleToolCommand, Command: strings.Join(words, " "), Invocations: invocations, NoLevel: true})
	switch {
	case decision.Outcome == gateDeny:
		return toolhooks.Admission{Deny: fmt.Errorf("按审批规则拒绝，未执行：%s", decision.Reason)}, nil
	case decision.Outcome == gateAllow || c.approvals.isApproved(inv):
		return toolhooks.Admission{}, nil
	}
	return toolhooks.Admission{Deny: fmt.Errorf("%s，未经人工审批，未执行；请把命令写成字面形式以便发起审批", decision.Reason)}, nil
}

// ApprovalBinding 是本节点 guardrail 命名空间（Pending/Resolve）的处理；
// Hub 经上游 forwardGuardrail 转发。不绑定上游 guardrail.NewProtocol。
func (c *Capability) ApprovalBinding() aop.Binding {
	return aop.Shared(&guardrail.ProtocolMessage{}, c.handleApprovalProtocol)
}

func (c *Capability) handleApprovalProtocol(ctx context.Context, envelope *aop.Envelope, message proto.Message, send aop.SendFunc) error {
	value, ok := message.(*guardrail.ProtocolMessage)
	if !ok {
		return fmt.Errorf("unexpected guardrail namespace message")
	}
	reply := func(payload proto.Message) error { return send(aop.Reply(envelope.GetId(), payload)) }
	bound := operation.InvocationFromContext(ctx).SessionID
	if pending := value.GetPending(); pending != nil {
		if pending.SessionId == "" || bound != "" && bound != pending.SessionId {
			return reply(aop.NewProtocolError("GUARDRAIL_DENIED", "session scope mismatch"))
		}
		ctx = c.store.withSessionTenant(ctx, pending.SessionId) // 节点侧无 Hub 身份：按会话推断租户（TENANCY §3.6）
		reviews := c.approvals.Pending(pending.SessionId)
		// 子 Agent 会话没有 Hub 会话行，其待审批经父会话（研究会话）的 Pending 一并列出（Review.session_id 仍为子会话）。
		children, err := c.store.runningSubsessionsOf(ctx, pending.SessionId)
		if err != nil {
			return reply(aop.NewProtocolError("UNAVAILABLE", "无法读取子 Agent 会话"))
		}
		for _, child := range children {
			reviews = append(reviews, c.approvals.Pending(child)...)
		}
		return reply(&guardrail.ProtocolMessage{Message: &guardrail.ProtocolMessage_PendingResult{PendingResult: &guardrail.PendingResponse{Reviews: reviews}}})
	}
	if resolve := value.GetResolve(); resolve != nil {
		if resolve.OperationId == "" || resolve.SessionId == "" {
			return reply(aop.NewProtocolError("INVALID_ARGUMENT", "session_id and operation_id are required"))
		}
		if bound != "" && bound != resolve.SessionId {
			return reply(aop.NewProtocolError("GUARDRAIL_DENIED", "session scope mismatch"))
		}
		ctx = c.store.withSessionTenant(ctx, resolve.SessionId)
		target := resolve.SessionId
		// 经父会话处理子 Agent 的审批：只认该父会话下运行中的子会话。
		if owner := c.approvals.sessionOf(resolve.OperationId); owner != "" && owner != target {
			if sub, err := c.store.subsessionFor(ctx, owner); err == nil && sub != nil && sub.ParentSessionID == target && sub.Status == subsessionRunning {
				target = owner
			}
		}
		if err := c.approvals.Resolve(target, resolve.OperationId, resolve.Approve, "control"); err != nil {
			return reply(aop.NewProtocolError("GUARDRAIL_DENIED", err.Error()))
		}
		return reply(&guardrail.ProtocolMessage{Message: &guardrail.ProtocolMessage_Resolved{Resolved: &guardrail.ResolveResponse{}}})
	}
	return reply(aop.NewProtocolError("INVALID_ARGUMENT", "pending or resolve request required"))
}

// httpPlan 是 webapi_http 参数在发送前的同一构造结果（工具与审批共用）。
type httpPlan struct {
	task       *Task
	policy     TaskPolicy
	req        *http.Request
	headers    map[string]string
	body       []byte
	outOfScope bool
}

func planHTTP(ctx context.Context, store *taskStore, secrets *secretBox, inv operation.Invocation, arguments string) *httpPlan {
	args, err := coretool.ParseArgs[httpToolArguments](arguments)
	if err != nil {
		return nil
	}
	task, err := store.taskForSession(ctx, inv.SessionID)
	if err != nil || task == nil {
		return nil
	}
	resolver, err := loadCredentialResolver(ctx, store, secrets, task.ID)
	if err != nil {
		return nil
	}
	args, err = resolver.resolveHTTPArguments(args)
	if err != nil {
		return nil
	}
	policy, err := store.policyForTask(ctx, task.ID)
	if err != nil {
		return nil
	}
	body := []byte(args.Body)
	req, err := buildHTTPRequest(args.Method, args.URL, args.Headers, body)
	if err != nil {
		return nil
	}
	return &httpPlan{task: task, policy: policy, req: req, headers: args.Headers, body: body,
		outOfScope: policy.Scope != ScopeUnrestricted && !originAllowed(req.URL.String(), task.Origins)}
}
