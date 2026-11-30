package webapi

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"

	provider "github.com/chainreactors/cyber/agent/provider"
	aop "github.com/chainreactors/cyber/aop"
	types "github.com/chainreactors/cyber/core/types"
	"github.com/uptrace/bun"
)

// 上下文压缩调用的用量（B-R4，契约见 native/USAGE.md「上下文压缩」）。
//
// 上游 agent/compact.go summarizeConversation 直接调 Provider.ChatCompletion 生成摘要，响应 usage 被丢弃，
// 也不发 Usage 事件（三条路径：自动压缩 runAutoCompaction、Goal 评估后的 Agent.Compact、/compact 命令）。
// 与评估调用同一处理：在正式模型节点的 Provider 包装里识别压缩请求并登记到 webapi_compact_usage。
//   - 识别（上游请求特征，见 summarizeConversation）：无工具；恰两条消息 system + user；user 文本以
//     "<conversation>\n" 开头且含 "</conversation>\n\n"（上游把待压缩对话序列化进该标签，再接压缩请求提示词）。
//     system 提示词可被扩展改写，不作判据。
//   - 归属：三条路径都在调用前后经会话事件流同步发 Status compact_start / compact_end|compact_error（带 SessionId）；
//     本能力观察这两个事件维护“正在压缩的会话”。请求到达时恰有一个会话在压缩才归属它（及其任务），
//     零个或多个时仍登记、session/task 为空（只计全局），不猜归属。
//   - 不重复：上游压缩调用不产生 Usage 事件，chat_aop_events 里没有这部分 token；评估登记只认 verdict 工具请求。
const usageRoleCompactor = "compactor"

// compactUsageModel 是压缩调用的用量登记（表 webapi_compact_usage，列同 webapi_eval_usage）。
type compactUsageModel struct {
	bun.BaseModel `bun:"table:webapi_compact_usage,alias:webapi_compact_usage"`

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

// compactionTracker 记录正在压缩的会话（compact_start 到 compact_end/compact_error）。
// 带开始时间：异常路径漏了结束事件时，超过 compactionTTL 的条目不再参与归属。
type compactionTracker struct {
	now    func() time.Time
	mu     sync.Mutex
	active map[string]time.Time
}

const compactionTTL = 30 * time.Minute

func newCompactionTracker() *compactionTracker {
	return &compactionTracker{now: time.Now, active: map[string]time.Time{}}
}

func (t *compactionTracker) observe(event *aop.Event) {
	if t == nil || event == nil || event.SessionId == "" {
		return
	}
	status := event.GetStatus()
	if status == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	switch status.GetState() {
	case types.CompactStateStart:
		t.active[event.SessionId] = t.now()
	case types.CompactStateEnd, types.CompactStateError:
		delete(t.active, event.SessionId)
	}
}

// only 返回唯一正在压缩的会话；零个或多个返回 false。keep 非空时只考虑它接受的会话（本节点所有者的会话）。
func (t *compactionTracker) only(keep func(sessionID string) bool) (string, bool) {
	if t == nil {
		return "", false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	found := ""
	count := 0
	for sessionID, startedAt := range t.active {
		if now.Sub(startedAt) > compactionTTL {
			delete(t.active, sessionID)
			continue
		}
		if keep != nil && !keep(sessionID) {
			continue
		}
		found = sessionID
		count++
	}
	if count != 1 {
		if count > 1 {
			log.Printf("webapi 压缩用量：%d 个会话同时在压缩，本次只计全局", count)
		}
		return "", false
	}
	return found, true
}

// isCompactionRequest 识别上游 summarizeConversation 的请求（判据见文件头）。
func isCompactionRequest(request *provider.ChatCompletionRequest) bool {
	if request == nil || len(request.Tools) != 0 || len(request.Messages) != 2 {
		return false
	}
	if request.Messages[0].GetRole() != "system" || request.Messages[1].GetRole() != "user" {
		return false
	}
	text := provider.MessageText(request.Messages[1])
	return strings.HasPrefix(text, "<conversation>\n") && strings.Contains(text, "</conversation>\n\n")
}

// recordCompactionUsage 登记一次压缩调用的用量；写库失败只记日志，不影响压缩。
func (c *Capability) recordCompactionUsage(ctx context.Context, request *provider.ChatCompletionRequest, usage *aop.TokenUsage) {
	if usage == nil {
		return
	}
	var sessionID, taskID string
	if session, ok := c.compactions.only(c.ownedBy(ctx)); ok {
		sessionID = session
		lookup, cancel := context.WithTimeout(c.usageCtx(ctx, session), 5*time.Second)
		task, err := c.store.egressTaskForSession(lookup, session) // 研究/验证/复测/子 Agent/报告会话 → 所属任务
		cancel()
		if err == nil && task != nil {
			taskID = task.ID
		}
	}
	model := usage.GetModel()
	if model == "" {
		model = request.Model
	}
	total := usage.GetTotalTokens()
	if total == 0 {
		total = usage.GetInputTokens() + usage.GetOutputTokens()
	}
	row := &compactUsageModel{ID: "wsk_" + newSessionID() + newSessionID(), SessionID: sessionID, TaskID: taskID, Model: model,
		InputTokens: int64(usage.GetInputTokens()), OutputTokens: int64(usage.GetOutputTokens()), TotalTokens: int64(total),
		CacheReadTokens: int64(usage.GetDetail()["cache_read"]), CacheWriteTokens: int64(usage.GetDetail()["cache_write"]),
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	writeCtx, cancel := context.WithTimeout(c.usageCtx(ctx, sessionID), 5*time.Second)
	defer cancel()
	if err := c.store.write(writeCtx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewInsert().Model(row).Exec(ctx)
		return err
	}); err != nil {
		log.Printf("webapi 压缩用量登记失败（会话 %q）：%v", sessionID, err)
	}
}
