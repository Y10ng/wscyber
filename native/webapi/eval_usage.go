package webapi

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"

	agentprompt "github.com/chainreactors/cyber/agent/prompt"
	provider "github.com/chainreactors/cyber/agent/provider"
	aop "github.com/chainreactors/cyber/aop"
	"github.com/uptrace/bun"
)

// 持续探索评估调用的用量（契约见 native/USAGE.md「评估调用」）。
//
// 上游 Goal 模式（agent/evaluator）每轮由 Evaluator.call 直接调 Provider.ChatCompletion 判定，不发 Usage 事件，
// RunWithEval 只累计 Agent 轮。上游没有暴露评估 usage 的钩子/事件，唯一能看到响应 Usage 的位置是 Provider 本身，
// 因此模型节点把 Provider 包一层（只拦 ChatCompletion，流式与其它可选接口原样转发）：
//   - 识别评估调用：请求工具恰为上游 verdict 定义（唯一工具，名 verdict、描述 "Submit evaluation verdict"）。
//   - 归属：评估请求提示词由 Prompts.Build 构建时，本能力的 EvaluatorRequest Contribution 已认领唯一研究会话
//     （exploreTracker.claim）并追加平台黑板段；认领成功时登记 evalClaim（目标、完成标准、执行轨迹、黑板段原文）。
//     包装层在评估请求的用户提示词里核对这些原文，恰好一条登记全部命中才归属该研究会话与任务；
//     零条或多条命中时仍登记用量，但 session/task 为空（只计全局），绝不猜归属。
//   - 同一次 Evaluate 的重试（上游最多 3 次，提示词相同）各自计一次；登记按会话覆盖，下一轮认领替换上一轮。

const (
	// evalClaimTTL 覆盖一次 Evaluate 的全部重试（每次模型调用可能较久）；只限制内存，不影响归属正确性：
	// 过期登记不会被新的评估命中，因为新评估的提示词只有在本会话重新认领后才含黑板段。
	evalClaimTTL = 30 * time.Minute

	usageRoleEvaluator = "evaluator"

	upstreamVerdictTool        = "verdict"
	upstreamVerdictDescription = "Submit evaluation verdict"
)

// evalUsageModel 是评估调用的用量登记（表 webapi_eval_usage，列同 webapi_subsession_usage）。
type evalUsageModel struct {
	bun.BaseModel `bun:"table:webapi_eval_usage,alias:webapi_eval_usage"`

	ID               string `bun:"id,pk"`
	SessionID        string `bun:"session_id,notnull"`
	TaskID           string `bun:"task_id,notnull"`
	Model            string `bun:"model,notnull"`
	InputTokens      int64  `bun:"input_tokens,notnull"`
	OutputTokens     int64  `bun:"output_tokens,notnull"`
	TotalTokens      int64  `bun:"total_tokens,notnull"`
	CacheReadTokens  int64  `bun:"cache_read_tokens,notnull"`
	CacheWriteTokens int64  `bun:"cache_write_tokens,notnull"`
	CreatedAt        string `bun:"created_at,notnull"`
}

// evalClaim 是一次成功认领的评估：用于在评估请求原文里核对归属。
type evalClaim struct {
	sessionID string
	taskID    string
	fragments []string // 均须出现在评估请求用户提示词中
	at        time.Time
}

// evalClaimRegistry 是 Capability 级登记（同一 Hub 的所有模型节点 Profile 共用）：Contribution 写，Provider 包装层读。
type evalClaimRegistry struct {
	now    func() time.Time
	mu     sync.Mutex
	claims map[string]evalClaim // 研究会话 → 最近一次认领
}

func newEvalClaimRegistry() *evalClaimRegistry {
	return &evalClaimRegistry{now: time.Now, claims: map[string]evalClaim{}}
}

// record 登记认领成功的评估；section 为本能力追加的黑板段原文。
func (r *evalClaimRegistry) record(sessionID, taskID string, evaluation agentprompt.EvaluationContext, section string) {
	if r == nil || sessionID == "" {
		return
	}
	fragments := []string{}
	for _, text := range []string{evaluation.Goal, evaluation.Criteria, evaluation.Trace, section} {
		if text = strings.TrimSpace(text); text != "" {
			fragments = append(fragments, text)
		}
	}
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(now)
	r.claims[sessionID] = evalClaim{sessionID: sessionID, taskID: taskID, fragments: fragments, at: now}
}

func (r *evalClaimRegistry) pruneLocked(now time.Time) {
	for sessionID, claim := range r.claims {
		if now.Sub(claim.at) > evalClaimTTL {
			delete(r.claims, sessionID)
		}
	}
}

// match 返回评估请求唯一对应的认领；零条或多条命中返回 false。keep 非空时只考虑它接受的会话（P6c：只看本节点
// 所有者的会话——评估调用发生在哪个节点就是谁的模型，他人节点上的会话不可能是本次评估的来源）。
func (r *evalClaimRegistry) match(prompt string, keep func(sessionID string) bool) (evalClaim, bool) {
	if r == nil || prompt == "" {
		return evalClaim{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(r.now())
	var found []evalClaim
	for _, claim := range r.claims {
		if keep != nil && !keep(claim.sessionID) {
			continue
		}
		hit := len(claim.fragments) > 0
		for _, fragment := range claim.fragments {
			if !strings.Contains(prompt, fragment) {
				hit = false
				break
			}
		}
		if hit {
			found = append(found, claim)
		}
	}
	if len(found) != 1 {
		if len(found) > 1 {
			log.Printf("webapi 评估用量：%d 个研究会话同时匹配本次评估请求，只计全局", len(found))
		}
		return evalClaim{}, false
	}
	return found[0], true
}

// isEvaluatorRequest：请求工具恰为上游 verdict 定义（唯一工具）。
func isEvaluatorRequest(request *provider.ChatCompletionRequest) bool {
	if request == nil || len(request.Tools) != 1 {
		return false
	}
	tool := request.Tools[0]
	return tool.GetName() == upstreamVerdictTool && tool.GetDescription() == upstreamVerdictDescription
}

// evaluatorPrompt 取评估请求的用户提示词（上游为 system + user 两条，取最后一条 user）。
func evaluatorPrompt(request *provider.ChatCompletionRequest) string {
	for index := len(request.Messages) - 1; index >= 0; index-- {
		if message := request.Messages[index]; message.GetRole() == "user" {
			return provider.MessageText(message)
		}
	}
	return ""
}

// recordEvaluatorUsage 登记一次评估调用的用量；归属见 evalClaimRegistry.match。写库失败只记日志，不影响评估。
func (c *Capability) recordEvaluatorUsage(ctx context.Context, request *provider.ChatCompletionRequest, usage *aop.TokenUsage) {
	if usage == nil {
		return
	}
	var sessionID, taskID string
	if claim, ok := c.evalClaims.match(evaluatorPrompt(request), c.ownedBy(ctx)); ok {
		sessionID, taskID = claim.sessionID, claim.taskID
	}
	model := usage.GetModel()
	if model == "" {
		model = request.Model
	}
	total := usage.GetTotalTokens()
	if total == 0 {
		total = usage.GetInputTokens() + usage.GetOutputTokens()
	}
	row := &evalUsageModel{ID: "wse_" + newSessionID() + newSessionID(), SessionID: sessionID, TaskID: taskID, Model: model,
		InputTokens: int64(usage.GetInputTokens()), OutputTokens: int64(usage.GetOutputTokens()), TotalTokens: int64(total),
		CacheReadTokens: int64(usage.GetDetail()["cache_read"]), CacheWriteTokens: int64(usage.GetDetail()["cache_write"]),
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	writeCtx, cancel := context.WithTimeout(c.usageCtx(ctx, sessionID), 5*time.Second)
	defer cancel()
	if err := c.store.write(writeCtx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewInsert().Model(row).Exec(ctx)
		return err
	}); err != nil {
		log.Printf("webapi 评估用量登记失败（会话 %q）：%v", sessionID, err)
	}
}

// EvaluatorUsageProvider 包装模型节点的 Provider：评估调用的响应 usage 登记到 webapi_eval_usage，
// 上下文压缩调用登记到 webapi_compact_usage（B-R4），其余调用与响应原样透传。nil 原样返回。
func (c *Capability) EvaluatorUsageProvider(inner provider.Provider) provider.Provider {
	if inner == nil {
		return nil
	}
	return c.OwnedUsageProvider(inner, "")
}

// OwnedUsageProvider 同 EvaluatorUsageProvider，并标明节点所有者（P6c，TENANCY §13.6）：评估/压缩调用发生在
// 哪个用户的模型节点就记在谁名下——归属会话只在该所有者的会话里找；找不到会话时记在所有者的工作区（带所有者）。
// ownerUserID 为空＝不按所有者（外部节点/旧行为）。
func (c *Capability) OwnedUsageProvider(inner provider.Provider, ownerUserID string) provider.Provider {
	if inner == nil {
		return nil
	}
	record, compact := c.recordEvaluatorUsage, c.recordCompactionUsage
	if ownerUserID != "" {
		record = func(ctx context.Context, request *provider.ChatCompletionRequest, usage *aop.TokenUsage) {
			c.recordEvaluatorUsage(withNodeOwner(ctx, ownerUserID), request, usage)
		}
		compact = func(ctx context.Context, request *provider.ChatCompletionRequest, usage *aop.TokenUsage) {
			c.recordCompactionUsage(withNodeOwner(ctx, ownerUserID), request, usage)
		}
	}
	base := &evalUsageProvider{inner: inner, record: record, compact: compact}
	if streaming, ok := inner.(provider.StreamingProvider); ok {
		return &evalUsageStreamingProvider{evalUsageProvider: base, streaming: streaming}
	}
	return base
}

type evalUsageProvider struct {
	inner  provider.Provider
	record func(context.Context, *provider.ChatCompletionRequest, *aop.TokenUsage)
	// compact 登记上游上下文压缩调用（B-R4，见 compact_usage.go）；为空不登记。
	compact func(context.Context, *provider.ChatCompletionRequest, *aop.TokenUsage)
}

func (p *evalUsageProvider) Name() string { return p.inner.Name() }

func (p *evalUsageProvider) ChatCompletion(ctx context.Context, request *provider.ChatCompletionRequest) (*provider.ChatCompletionResponse, error) {
	response, err := p.inner.ChatCompletion(ctx, request)
	// 调用失败但带回响应 usage（如模型未调用 verdict 的那次）同样计入：token 已消耗。
	if response != nil && response.Usage != nil {
		switch {
		case isEvaluatorRequest(request):
			p.record(ctx, request, response.Usage)
		case p.compact != nil && isCompactionRequest(request):
			p.compact(ctx, request, response.Usage)
		}
	}
	return response, err
}

// 上游按类型断言使用的可选接口：原样转发。
func (p *evalUsageProvider) CloseIdleConnections() {
	if closer, ok := p.inner.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func (p *evalUsageProvider) DisableImages() {
	if disabler, ok := p.inner.(interface{ DisableImages() }); ok {
		disabler.DisableImages()
	}
}

type evalUsageStreamingProvider struct {
	*evalUsageProvider
	streaming provider.StreamingProvider
}

func (p *evalUsageStreamingProvider) ChatCompletionStream(ctx context.Context, request *provider.ChatCompletionRequest) (<-chan provider.ChatCompletionStreamEvent, error) {
	return p.streaming.ChatCompletionStream(ctx, request)
}
