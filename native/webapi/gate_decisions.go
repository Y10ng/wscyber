package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/chainreactors/cyber/core/operation"
	"github.com/chainreactors/cyber/exts/guardrail"
	"github.com/uptrace/bun"
)

// 拦截记录与审批说明（AP1，契约 native/APPROVAL_RULES.md §2.3、§3、§4、§6）。
// 凡判定结果不是“无任何命中的放行”都记一行：规则拒绝、人工（关联审批记录）、无人值守拒绝、自定义放行覆盖内置/档位（记 would_be）。
// 写入失败只记日志、不改变判定；单次写入最长 approvalPersistWait（同审批落库上限）。

const (
	gateDecidedUserRule   = "user_rule"
	gateDecidedBuiltin    = "builtin"
	gateDecidedLevel      = "level"
	gateDecidedUnattended = "unattended"
	gateDecidedModel      = "model"

	// unattendedDenyText 是无人值守任务需人工时返回给 Agent 的文案（契约 §3）。
	unattendedDenyText = "无人值守任务中该操作需人工审批，已拒绝、未执行；请换不需要该操作的方式继续，无法绕开就在结论里说明需人工复核。"

	approvalNoteRunes = 500
)

var gateDecidedBys = map[string]bool{gateDecidedUserRule: true, gateDecidedBuiltin: true, gateDecidedLevel: true, gateDecidedUnattended: true, gateDecidedModel: true}

var gateStatuses = map[string]bool{approvalStatusPending: true, approvalStatusApproved: true, approvalStatusRejected: true, approvalStatusExpired: true, approvalStatusCanceled: true,
	"rule_allowed": true, "rule_denied": true, "auto_rejected": true, "model_allowed": true, "model_denied": true}

var gateTools = map[string]bool{"webapi_http": true, "bash": true, "write": true, "webapi_authz_compare": true}

// gateDecisionModel 是一条拦截记录（webapi_gate_decisions）。summary/reason 同审批记录的遮盖规则，不存请求头/正文。
type gateDecisionModel struct {
	bun.BaseModel `bun:"table:webapi_gate_decisions,alias:webapi_gate_decision"`

	ID              string `bun:"id,pk"`
	TaskID          string `bun:"task_id,notnull"`
	SessionID       string `bun:"session_id,notnull"`
	ParentSessionID string `bun:"parent_session_id,notnull"`
	TurnID          string `bun:"turn_id,notnull"`
	CallID          string `bun:"call_id,notnull"`
	Tool            string `bun:"tool,notnull"`
	Summary         string `bun:"summary,type:text,notnull"`
	Outcome         string `bun:"outcome,notnull"`
	DecidedBy       string `bun:"decided_by,notnull"`
	RuleID          string `bun:"rule_id,notnull"`
	RuleName        string `bun:"rule_name,notnull"`
	WouldBe         string `bun:"would_be,notnull"`
	Reason          string `bun:"reason,type:text,notnull"`
	ApprovalID      string `bun:"approval_id,notnull"`
	ModelJSON       string `bun:"model_json,type:text,notnull"`
	CreatedAt       string `bun:"created_at,notnull"`
}

// approvalNoteModel 是人工批准/拒绝时填写的说明（webapi_approval_notes）。
type approvalNoteModel struct {
	bun.BaseModel `bun:"table:webapi_approval_notes,alias:webapi_approval_note"`

	ApprovalID string `bun:"approval_id,pk"`
	Note       string `bun:"note,type:text,notnull"`
	CreatedAt  string `bun:"created_at,notnull"`
}

func newGateDecisionID() string { return "gd_" + newSessionID() + newSessionID() }

func gateDecidedBy(source string) string {
	switch source {
	case gateSourceUser:
		return gateDecidedUserRule
	case gateSourceLevel:
		return gateDecidedLevel
	}
	return gateDecidedBuiltin
}

// gateScrubber 返回审批记录同款遮盖（资产测试账号口令 → 占位符，再经 guardrail RedactText）；读不到资产密钥时 ok=false。
func (c *Capability) gateScrubber(ctx context.Context, task *Task) (func(string) string, bool) {
	var resolver *credentialResolver
	if task != nil {
		var err error
		if resolver, err = loadCredentialResolver(ctx, c.store, c.secrets, task.ID); err != nil {
			log.Printf("webapi 拦截记录：读取任务 %s 的资产测试账号失败，摘要不落库：%v", task.ID, err)
			return func(text string) string { return guardrail.RedactText(text) }, false
		}
	}
	return func(text string) string { return guardrail.RedactText(resolver.redact(text)) }, true
}

// newGateRecord 生成一条拦截记录（未落库）。outcome/decidedBy 由调用方按场景给出（无人值守为 deny/unattended）。
func (c *Capability) newGateRecord(ctx context.Context, inv operation.Invocation, task *Task, parentSessionID, tool, arguments string, decision gateDecision, outcome, decidedBy string) *gateDecisionModel {
	scrub, ok := c.gateScrubber(ctx, task)
	record := &gateDecisionModel{ID: newGateDecisionID(), SessionID: inv.SessionID, ParentSessionID: parentSessionID, TurnID: inv.TurnID, CallID: inv.CallID,
		Tool: tool, Outcome: outcome, DecidedBy: decidedBy, RuleID: decision.RuleID, RuleName: decision.RuleName, CreatedAt: notifyTime(time.Now())}
	if task != nil {
		record.TaskID = task.ID
	}
	reason := decision.Reason
	if decision.WouldBe != nil {
		record.WouldBe = decision.WouldBe.Outcome
		reason += "；本来：" + decision.WouldBe.Reason
	}
	if decidedBy == gateDecidedUnattended {
		record.WouldBe = decision.Outcome
		reason = "无人值守自动拒绝：" + reason
	}
	record.Reason = scrub(reason)
	if ok {
		record.Summary = approvalSummary(tool, arguments, scrub)
	} else {
		record.Summary = approvalUnscrubbed
	}
	return record
}

func insertGateDecisionTx(ctx context.Context, tx bun.Tx, record *gateDecisionModel) error {
	_, err := tx.NewInsert().Model(record).On("CONFLICT (id) DO NOTHING").Exec(ctx)
	return err
}

// recordGate 写一条拦截记录：失败只记日志，最长 approvalPersistWait，不随调用取消丢失。
func (c *Capability) recordGate(ctx context.Context, record *gateDecisionModel) {
	if record == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), approvalPersistWait)
	defer cancel()
	if err := c.store.write(ctx, nil, func(ctx context.Context, tx bun.Tx) error { return insertGateDecisionTx(ctx, tx, record) }); err != nil {
		log.Printf("webapi 拦截记录：%s（%s %s）落库失败：%v", record.ID, record.Tool, record.Outcome, err)
	}
}

// recordAutoReject：无人值守自动拒绝——同一事务写拦截记录、审计 approval.auto_reject（system），
// 摘要已安全遮盖时登记运营通知 approval_auto_rejected 的待登记（开关在登记时核对）。
func (c *Capability) recordAutoReject(ctx context.Context, record *gateDecisionModel) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), approvalPersistWait)
	defer cancel()
	assetID, _ := c.store.taskAssetID(ctx, record.TaskID)
	audit, err := newAuditModel(autoRejectAuditEntry(record, assetID), c.scheduleClock())
	if err != nil {
		log.Printf("webapi 审计：生成 approval.auto_reject 失败：%v", err)
	}
	var job *notifyRegistrationModel
	if record.Summary != approvalUnscrubbed {
		raw, _ := json.Marshal(autoRejectArgs{GateDecisionID: record.ID})
		job = &notifyRegistrationModel{Key: notifyKeyAutoReject + record.ID, Kind: NotifyKindApprovalAutoRejected, ArgsJSON: string(raw), NextAttemptAt: record.CreatedAt, CreatedAt: record.CreatedAt}
	}
	if err := c.store.write(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := insertGateDecisionTx(ctx, tx, record); err != nil {
			return err
		}
		if audit != nil {
			if err := insertAuditTx(ctx, tx, audit); err != nil {
				return err
			}
		}
		if job != nil {
			return enqueueRegistrationTx(ctx, tx, job)
		}
		return nil
	}); err != nil {
		log.Printf("webapi 拦截记录：无人值守自动拒绝 %s 落库失败：%v", record.ID, err)
		return
	}
	if job != nil {
		c.wakeOps()
	}
}

func (s *taskStore) gateDecision(ctx context.Context, id string) (*gateDecisionModel, error) {
	return readOptional[gateDecisionModel](ctx, s, "id = ?", id)
}

// ---- 审批记录的关联信息（ApprovalView 的 gate_decision_id、rule_name、note） ----

type approvalExtra struct {
	gateID, ruleName, note string
	model                  json.RawMessage
}

func (s *taskStore) approvalExtras(ctx context.Context, ids []string) (map[string]approvalExtra, error) {
	out := map[string]approvalExtra{}
	if len(ids) == 0 {
		return out, nil
	}
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		var gates []gateDecisionModel
		if err := db.NewSelect().Model(&gates).Column("id", "approval_id", "rule_name", "model_json").Where("approval_id IN (?)", bun.In(ids)).
			OrderExpr(`created_at COLLATE "C", id COLLATE "C"`).Scan(ctx); err != nil {
			return err
		}
		for _, gate := range gates {
			extra := out[gate.ApprovalID]
			if extra.gateID == "" {
				extra.gateID, extra.ruleName, extra.model = gate.ID, gate.RuleName, parsedModelJSON(gate.ModelJSON)
			}
			out[gate.ApprovalID] = extra
		}
		var notes []approvalNoteModel
		if err := db.NewSelect().Model(&notes).Where("approval_id IN (?)", bun.In(ids)).Scan(ctx); err != nil {
			return err
		}
		for _, note := range notes {
			extra := out[note.ApprovalID]
			extra.note = note.Note
			out[note.ApprovalID] = extra
		}
		return nil
	})
	return out, err
}

// approvalViews 生成带关联信息的审批视图。
func (c *Capability) approvalViews(ctx context.Context, rows []approvalModel) ([]ApprovalView, error) {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	extras, err := c.store.approvalExtras(ctx, ids)
	if err != nil {
		return nil, err
	}
	items := make([]ApprovalView, 0, len(rows))
	for _, row := range rows {
		view := c.approvalView(row)
		extra := extras[row.ID]
		view.GateDecisionID, view.RuleName, view.Note, view.Model = extra.gateID, extra.ruleName, extra.note, extra.model
		if view.Model == nil {
			view.Model = json.RawMessage("null")
		}
		items = append(items, view)
	}
	return items, nil
}

// ---- 列表 GET /api/webapi/gate-decisions ----

// GateDecisionView 是拦截记录接口的项。
type GateDecisionView struct {
	ID              string          `json:"id"`
	TaskID          string          `json:"task_id"`
	SessionID       string          `json:"session_id"`
	ParentSessionID string          `json:"parent_session_id"`
	TurnID          string          `json:"turn_id"`
	CallID          string          `json:"call_id"`
	Tool            string          `json:"tool"`
	Summary         string          `json:"summary"`
	Outcome         string          `json:"outcome"`
	DecidedBy       string          `json:"decided_by"`
	RuleID          string          `json:"rule_id"`
	RuleName        string          `json:"rule_name"`
	WouldBe         string          `json:"would_be"`
	Reason          string          `json:"reason"`
	ApprovalID      string          `json:"approval_id"`
	Model           json.RawMessage `json:"model"`
	CreatedAt       string          `json:"created_at"`
	// Status 是最终结果：pending|approved|rejected|expired|canceled（人工）、rule_allowed、rule_denied、auto_rejected、model_allowed、model_denied。
	Status   string        `json:"status"`
	Approval *ApprovalView `json:"approval"`
	Note     string        `json:"note"`
}

// parsedModelJSON：拦截记录 model_json（§8.2 对象）；空或非法为 nil。
func parsedModelJSON(raw string) json.RawMessage {
	if raw == "" || !json.Valid([]byte(raw)) {
		return nil
	}
	return json.RawMessage(raw)
}

func gateStatusOf(row gateDecisionModel, approvalStatus string) string {
	switch {
	case row.DecidedBy == gateDecidedUnattended:
		return "auto_rejected"
	case row.DecidedBy == gateDecidedModel && row.Outcome == gateAllow:
		return "model_allowed"
	case row.DecidedBy == gateDecidedModel && row.Outcome == gateDeny:
		return "model_denied"
	case row.Outcome == gateAllow:
		return "rule_allowed"
	case row.Outcome == gateDeny:
		return "rule_denied"
	case approvalStatus != "":
		return approvalStatus
	}
	return approvalStatusPending
}

type gateFilter struct {
	taskID, tool, outcome, decidedBy, status, needle string
	afterAt, afterID                                 string
	limit                                            int
}

func (s *taskStore) gateDecisions(ctx context.Context, filter gateFilter) ([]gateDecisionModel, error) {
	var rows []gateDecisionModel
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		query := db.NewSelect().Model(&rows).Join("LEFT JOIN webapi_approvals AS ap ON ap.id = webapi_gate_decision.approval_id AND webapi_gate_decision.approval_id <> ''")
		if filter.taskID != "" {
			query = query.Where("webapi_gate_decision.task_id = ?", filter.taskID)
		}
		if filter.tool != "" {
			query = query.Where("webapi_gate_decision.tool = ?", filter.tool)
		}
		if filter.outcome != "" {
			query = query.Where("webapi_gate_decision.outcome = ?", filter.outcome)
		}
		if filter.decidedBy != "" {
			query = query.Where("webapi_gate_decision.decided_by = ?", filter.decidedBy)
		}
		switch filter.status {
		case "":
		case "auto_rejected":
			query = query.Where("webapi_gate_decision.decided_by = ?", gateDecidedUnattended)
		case "model_allowed", "model_denied":
			query = query.Where("webapi_gate_decision.decided_by = ? AND webapi_gate_decision.outcome = ?", gateDecidedModel, map[string]string{"model_allowed": gateAllow, "model_denied": gateDeny}[filter.status])
		case "rule_allowed":
			query = query.Where("webapi_gate_decision.outcome = ? AND webapi_gate_decision.decided_by NOT IN (?)", gateAllow, bun.In([]string{gateDecidedModel, gateDecidedUnattended}))
		case "rule_denied":
			query = query.Where("webapi_gate_decision.outcome = ? AND webapi_gate_decision.decided_by NOT IN (?)", gateDeny, bun.In([]string{gateDecidedModel, gateDecidedUnattended}))
		case approvalStatusPending:
			// 人工行（含模型转人工 decided_by=model, outcome=review）：关联审批尚未落库或仍 pending。
			query = query.Where("webapi_gate_decision.outcome = ? AND webapi_gate_decision.decided_by <> ? AND (ap.status = ? OR ap.id IS NULL)", gateReview, gateDecidedUnattended, approvalStatusPending)
		default:
			query = query.Where("webapi_gate_decision.outcome = ? AND ap.status = ?", gateReview, filter.status)
		}
		if filter.needle != "" {
			query = query.Where("(strpos(lower(webapi_gate_decision.summary), ?) > 0 OR strpos(lower(webapi_gate_decision.rule_name), ?) > 0 OR strpos(lower(webapi_gate_decision.reason), ?) > 0)", filter.needle, filter.needle, filter.needle)
		}
		if filter.afterAt != "" {
			query = query.Where(`(webapi_gate_decision.created_at COLLATE "C" < ? OR webapi_gate_decision.created_at = ? AND webapi_gate_decision.id COLLATE "C" < ?)`, filter.afterAt, filter.afterAt, filter.afterID)
		}
		return query.OrderExpr(`webapi_gate_decision.created_at COLLATE "C" DESC, webapi_gate_decision.id COLLATE "C" DESC`).Limit(int64(filter.limit)).Scan(ctx)
	})
	return rows, err
}

func (s *taskStore) approvalsByID(ctx context.Context, ids []string) (map[string]approvalModel, error) {
	out := map[string]approvalModel{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []approvalModel
	if err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewSelect().Model(&rows).Where("id IN (?)", bun.In(ids)).Scan(ctx)
	}); err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.ID] = row
	}
	return out, nil
}

func (c *Capability) gateDecisionViews(ctx context.Context, rows []gateDecisionModel) ([]GateDecisionView, error) {
	ids := []string{}
	for _, row := range rows {
		if row.ApprovalID != "" {
			ids = append(ids, row.ApprovalID)
		}
	}
	approvals, err := c.store.approvalsByID(ctx, ids)
	if err != nil {
		return nil, err
	}
	approvalRows := make([]approvalModel, 0, len(approvals))
	for _, id := range ids {
		if row, ok := approvals[id]; ok {
			approvalRows = append(approvalRows, row)
		}
	}
	views, err := c.approvalViews(ctx, approvalRows)
	if err != nil {
		return nil, err
	}
	byID := map[string]ApprovalView{}
	for _, view := range views {
		byID[view.ID] = view
	}
	out := make([]GateDecisionView, 0, len(rows))
	for _, row := range rows {
		view := GateDecisionView{ID: row.ID, TaskID: row.TaskID, SessionID: row.SessionID, ParentSessionID: row.ParentSessionID, TurnID: row.TurnID, CallID: row.CallID,
			Tool: row.Tool, Summary: row.Summary, Outcome: row.Outcome, DecidedBy: row.DecidedBy, RuleID: row.RuleID, RuleName: row.RuleName, WouldBe: row.WouldBe,
			Reason: row.Reason, ApprovalID: row.ApprovalID, Model: json.RawMessage("null"), CreatedAt: row.CreatedAt}
		if model := parsedModelJSON(row.ModelJSON); model != nil {
			view.Model = model
		}
		status := ""
		if approval, ok := byID[row.ApprovalID]; ok {
			copied := approval
			view.Approval, view.Note, status = &copied, approval.Note, approval.Status
		}
		view.Status = gateStatusOf(row, status)
		out = append(out, view)
	}
	return out, nil
}

// handleGateDecisionList: GET /api/webapi/gate-decisions?task_id=&tool=&outcome=&decided_by=&status=&q=&limit=&cursor=
func (c *Capability) handleGateDecisionList(w http.ResponseWriter, r *http.Request) {
	limit, needle, _, err := listParams(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	query := r.URL.Query()
	filter := gateFilter{taskID: query.Get("task_id"), tool: query.Get("tool"), outcome: query.Get("outcome"), decidedBy: query.Get("decided_by"),
		status: query.Get("status"), needle: needle, limit: limit + 1}
	switch {
	case filter.taskID != "" && validPathID(filter.taskID) != nil:
		writeError(w, http.StatusBadRequest, "task_id 非法")
		return
	case filter.tool != "" && !gateTools[filter.tool]:
		writeError(w, http.StatusBadRequest, "tool 只能是 webapi_http、bash、write 或 webapi_authz_compare")
		return
	case filter.outcome != "" && filter.outcome != gateAllow && filter.outcome != gateReview && filter.outcome != gateDeny:
		writeError(w, http.StatusBadRequest, "outcome 只能是 allow、review 或 deny")
		return
	case filter.decidedBy != "" && !gateDecidedBys[filter.decidedBy]:
		writeError(w, http.StatusBadRequest, "decided_by 只能是 user_rule、builtin、level、unattended 或 model")
		return
	case filter.status != "" && !gateStatuses[filter.status]:
		writeError(w, http.StatusBadRequest, "status 只能是 pending/approved/rejected/expired/canceled/rule_allowed/rule_denied/auto_rejected/model_allowed/model_denied")
		return
	}
	afterAt, afterID, hasCursor, err := decodeKeyCursor(query.Get("cursor"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if hasCursor {
		filter.afterAt, filter.afterID = notifyTime(afterAt), afterID
	}
	rows, err := c.store.gateDecisions(r.Context(), filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取拦截记录失败")
		return
	}
	var next any
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		next = encodeKeyCursor(last.CreatedAt, last.ID)
	}
	items, err := c.gateDecisionViews(r.Context(), rows)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取拦截记录失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "has_more": hasMore, "next_cursor": next})
}

// ---- 人工决定 POST /api/webapi/approvals/{id}/resolve ----

// handleApprovalResolve：{approve, note?}；只对 actionable（pending 且仍在本进程挂起）的审批有效，否则 409。
// 按记录的会话精确 Resolve（子 Agent 的审批须其父研究会话下的子会话仍在运行，同 guardrail Resolve 协议规则）；
// 拒绝说明附在返回给 Agent 的拒绝文案里，说明与终态同一事务存档（审计 approval.approve/deny 的 detail 带 note）。
func (c *Capability) handleApprovalResolve(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id", "审批")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var body struct {
		Approve *bool  `json:"approve"`
		Note    string `json:"note"`
	}
	if err := decodeJSONBody(r, &body, true, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Approve == nil {
		writeError(w, http.StatusBadRequest, "approve 必填（true 批准 / false 拒绝）")
		return
	}
	note := strings.TrimSpace(body.Note)
	if len([]rune(note)) > approvalNoteRunes {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("note 不超过 %d 字", approvalNoteRunes))
		return
	}
	ctx := r.Context()
	record, err := c.store.approval(ctx, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取审批记录失败")
		return
	}
	if record == nil {
		writeError(w, http.StatusNotFound, "审批记录不存在")
		return
	}
	notActionable := func() {
		writeError(w, http.StatusConflict, "该审批已不可处理（已决定、超时、取消或不在本进程挂起）")
	}
	if record.Status != approvalStatusPending || !c.approvalStillPending(notifyKeyApproval+record.OperationID) {
		notActionable()
		return
	}
	if record.ParentSessionID != "" {
		sub, err := c.store.subsessionFor(ctx, record.SessionID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "读取子 Agent 会话失败")
			return
		}
		if sub == nil || sub.ParentSessionID != record.ParentSessionID || sub.Status != subsessionRunning {
			notActionable()
			return
		}
	}
	if err := c.approvals.ResolveNote(record.SessionID, record.OperationID, *body.Approve, "control", note, requestActor(ctx)); err != nil {
		notActionable()
		return
	}
	// 终态由工具边界写入（通常立即）；短暂等待以便直接返回最新记录。
	deadline := time.Now().Add(3 * time.Second)
	for {
		current, err := c.store.approval(context.WithoutCancel(ctx), id)
		if err == nil && current != nil {
			record = current
		}
		if record.Status != approvalStatusPending || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	views, err := c.approvalViews(ctx, []approvalModel{*record})
	if err != nil || len(views) == 0 {
		writeError(w, http.StatusInternalServerError, "读取审批记录失败")
		return
	}
	view := views[0]
	if view.Note == "" {
		view.Note = note
	}
	writeJSON(w, http.StatusOK, map[string]any{"approval": view, "approve": *body.Approve, "note": note})
}

// ---- 运营通知 approval_auto_rejected ----

type autoRejectArgs struct {
	GateDecisionID string `json:"gate_decision_id"`
}

// registerAutoRejected 按拦截记录登记“无人值守自动拒绝”通知（复用“审批通知”开关 notify_approval）。
func (c *Capability) registerAutoRejected(ctx context.Context, gateID string) error {
	ops, err := c.opsSettings(ctx)
	if err != nil || ops == nil || !ops.NotifyApproval {
		return err
	}
	record, err := c.store.gateDecision(ctx, gateID)
	if err != nil {
		return err
	}
	if record == nil {
		log.Printf("webapi 推送：拦截记录 %s 不存在，放弃待登记通知", gateID)
		return nil
	}
	key := notifyKeyAutoReject + record.ID
	if exists, err := c.store.notificationKeyExists(ctx, key); err != nil || exists {
		return err
	}
	assetID, title := "", "未关联任务"
	resolver := &credentialResolver{byID: map[string]resolvedCredential{}}
	if record.TaskID != "" {
		task, err := c.store.Get(ctx, record.TaskID)
		if err != nil {
			return err
		}
		if title = "任务 " + record.TaskID; task != nil {
			if t := usageTitle(task.Objective); t != "" {
				title = t
			}
		}
		if assetID, err = c.store.taskAssetID(ctx, record.TaskID); err != nil {
			return err
		}
		if resolver, err = loadCredentialResolver(ctx, c.store, c.secrets, record.TaskID); err != nil {
			return err
		}
	}
	scrub := func(text string) string { return guardrail.RedactText(resolver.redact(text)) }
	request := record.Summary
	if record.Tool == "bash" {
		request = capRunes(request, opsRequestRunes)
	}
	payload := opsPayload{TaskTitle: scrub(title), Tool: record.Tool, Request: request, Reason: record.Reason}
	_, err = c.registerOps(ctx, NotifyKindApprovalAutoRejected, key, record.TaskID, &notificationOpsModel{Title: payload.TaskTitle, AssetID: assetID}, payload)
	return err
}

func parseAutoRejectArgs(raw string) (autoRejectArgs, error) {
	var args autoRejectArgs
	if err := json.Unmarshal([]byte(raw), &args); err != nil || args.GateDecisionID == "" {
		return args, errors.Join(errors.New("待登记参数无法解析"), err)
	}
	return args, nil
}
