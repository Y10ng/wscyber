package webapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/uptrace/bun"
)

// 审批规则接口（AP1，契约 native/APPROVAL_RULES.md §4、§6；原生鉴权，错误体 {error}）。

// RuleView 是自定义规则接口的项；hits/last_hit_at 由拦截记录统计。
type RuleView struct {
	ID               string         `json:"id"`
	Name             string         `json:"name"`
	Enabled          bool           `json:"enabled"`
	Scope            string         `json:"scope"`
	ScopeID          string         `json:"scope_id"`
	ScopeLabel       string         `json:"scope_label"`
	Tool             string         `json:"tool"`
	Action           string         `json:"action"`
	Match            map[string]any `json:"match"`
	Note             string         `json:"note"`
	Source           string         `json:"source"`
	SourceApprovalID string         `json:"source_approval_id"`
	CreatedAt        string         `json:"created_at"`
	UpdatedAt        string         `json:"updated_at"`
	Hits             int            `json:"hits"`
	LastHitAt        *string        `json:"last_hit_at"`
}

// BuiltinRuleView 是内置规则清单项：enabled 为生效状态（无状态行＝default_enabled：硬规则启用、软规则停用）。
type BuiltinRuleView struct {
	builtinRule
	Enabled        bool `json:"enabled"`
	DefaultEnabled bool `json:"default_enabled"`
}

func nonNil(items []string) []string {
	if items == nil {
		return []string{}
	}
	return items
}

// matchView 按工具给出完整条件键（空列表/空串＝不限），便于前端直接回填编辑。
func matchView(tool string, m ruleMatch) map[string]any {
	switch tool {
	case ruleToolHTTP:
		return map[string]any{"methods": nonNil(m.Methods), "host": m.Host, "path": m.Path, "contains": nonNil(m.Contains), "regex": m.Regex}
	case ruleToolCommand:
		return map[string]any{"programs": nonNil(m.Programs), "args_contains": nonNil(m.ArgsContains), "regex": m.Regex}
	}
	return map[string]any{"path": m.Path}
}

func ruleMatchOf(model approvalRuleModel) ruleMatch {
	var m ruleMatch
	_ = json.Unmarshal([]byte(model.MatchJSON), &m)
	return m
}

type ruleHit struct {
	count int
	last  string
}

func (s *taskStore) ruleHits(ctx context.Context, ids []string) (map[string]ruleHit, error) {
	out := map[string]ruleHit{}
	if len(ids) == 0 {
		return out, nil
	}
	// 本租户范围规则是共享对象（TENANCY §15.4）：命中统计以 system(当前租户) 计全租户（含同事任务上的拦截），只回计数。
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return tenantWideTx(ctx, db, func() error {
			return scanRows(db.QueryContext(ctx, `SELECT rule_id, COUNT(*), MAX(created_at COLLATE "C") FROM webapi_gate_decisions WHERE rule_id IN (?) GROUP BY rule_id`, bun.In(ids)))(func(rows *sql.Rows) error {
				var id string
				var hit ruleHit
				if err := rows.Scan(&id, &hit.count, &hit.last); err != nil {
					return err
				}
				out[id] = hit
				return nil
			})
		})
	})
	return out, err
}

// ruleScopeLabels：资产名 / 任务标题（objective 首行）；不存在时回退为 id。
func (c *Capability) ruleScopeLabels(ctx context.Context, rows []approvalRuleModel) map[string]string {
	labels := map[string]string{}
	for _, row := range rows {
		key := row.Scope + "\x00" + row.ScopeID
		if _, ok := labels[key]; ok {
			continue
		}
		switch row.Scope {
		case ruleScopeGlobal:
			labels[key] = "全局"
		case ruleScopeAsset:
			labels[key] = "资产 " + row.ScopeID
			if asset, err := c.store.assetModel(ctx, row.ScopeID); err == nil && asset != nil {
				labels[key] = asset.Name
			}
		case ruleScopeTask:
			labels[key] = "任务 " + row.ScopeID
			if task, err := c.store.Get(ctx, row.ScopeID); err == nil && task != nil {
				if title := usageTitle(task.Objective); title != "" {
					labels[key] = title
				}
			}
		}
	}
	return labels
}

func (c *Capability) ruleViews(ctx context.Context, rows []approvalRuleModel) ([]RuleView, error) {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	hits, err := c.store.ruleHits(ctx, ids)
	if err != nil {
		return nil, err
	}
	labels := c.ruleScopeLabels(ctx, rows)
	out := make([]RuleView, 0, len(rows))
	for _, row := range rows {
		view := RuleView{ID: row.ID, Name: row.Name, Enabled: row.Enabled, Scope: row.Scope, ScopeID: row.ScopeID, ScopeLabel: labels[row.Scope+"\x00"+row.ScopeID],
			Tool: row.Tool, Action: row.Action, Match: matchView(row.Tool, ruleMatchOf(row)), Note: row.Note, Source: row.Source, SourceApprovalID: row.SourceApprovalID,
			CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt}
		if hit, ok := hits[row.ID]; ok {
			view.Hits = hit.count
			last := hit.last
			view.LastHitAt = &last
		}
		out = append(out, view)
	}
	return out, nil
}

func (s *taskStore) builtinStates(ctx context.Context) (map[string]bool, error) {
	var rows []approvalBuiltinStateModel
	if err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewSelect().Model(&rows).Where(currentTenantClause).Scan(ctx)
	}); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, row := range rows {
		out[row.RuleID] = row.Enabled
	}
	return out, nil
}

func (c *Capability) builtinViews(ctx context.Context, tool string) ([]BuiltinRuleView, error) {
	states, err := c.store.builtinStates(ctx)
	if err != nil {
		return nil, err
	}
	out := []BuiltinRuleView{}
	for _, rule := range builtinRules {
		if tool != "" && rule.Tool != tool {
			continue
		}
		enabled, ok := states[rule.ID]
		if !ok {
			enabled = rule.defaultEnabled()
		}
		out = append(out, BuiltinRuleView{builtinRule: rule, Enabled: enabled, DefaultEnabled: rule.defaultEnabled()})
	}
	return out, nil
}

func validRuleTool(tool string) bool {
	return tool == ruleToolHTTP || tool == ruleToolCommand || tool == ruleToolWrite
}

// handleRuleList: GET /api/webapi/approval-rules?scope=&scope_id=&tool=
func (c *Capability) handleRuleList(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	scope, scopeID, tool := query.Get("scope"), query.Get("scope_id"), query.Get("tool")
	switch {
	case scope != "" && scope != ruleScopeGlobal && scope != ruleScopeAsset && scope != ruleScopeTask:
		writeError(w, http.StatusBadRequest, "scope 只能是 global、asset 或 task")
		return
	case scopeID != "" && (scope == "" || scope == ruleScopeGlobal || validPathID(scopeID) != nil):
		writeError(w, http.StatusBadRequest, "scope_id 只能与 scope=asset|task 一起使用")
		return
	case tool != "" && !validRuleTool(tool):
		writeError(w, http.StatusBadRequest, "tool 只能是 http、command 或 write")
		return
	}
	var rows []approvalRuleModel
	if err := c.store.read(r.Context(), func(ctx context.Context, db bun.IDB) error {
		q := db.NewSelect().Model(&rows)
		if scope != "" {
			q = q.Where("scope = ?", scope)
		}
		if scopeID != "" {
			q = q.Where("scope_id = ?", scopeID)
		}
		if tool != "" {
			q = q.Where("tool = ?", tool)
		}
		return q.OrderExpr(`CASE scope WHEN 'global' THEN 0 WHEN 'asset' THEN 1 ELSE 2 END, created_at COLLATE "C", id COLLATE "C"`).Scan(ctx)
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "读取审批规则失败")
		return
	}
	items, err := c.ruleViews(r.Context(), rows)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取审批规则失败")
		return
	}
	builtins, err := c.builtinViews(r.Context(), tool)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取内置规则状态失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "builtins": builtins})
}

func (s *taskStore) approvalRule(ctx context.Context, id string) (*approvalRuleModel, error) {
	return readOptional[approvalRuleModel](ctx, s, "id = ?", id)
}

func decodeRuleInput(r *http.Request) (ruleInput, error) {
	var in ruleInput
	if err := decodeJSONBody(r, &in, true, false); err != nil {
		return in, err
	}
	return in, nil
}

// handleRuleCreate: POST /api/webapi/approval-rules → 201 RuleView。
func (c *Capability) handleRuleCreate(w http.ResponseWriter, r *http.Request) {
	in, err := decodeRuleInput(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if in.ID != "" {
		writeError(w, http.StatusBadRequest, "id 由服务端生成")
		return
	}
	model, status, err := c.validateRule(r.Context(), in)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	now := notifyTime(time.Now())
	model.ID, model.CreatedAt, model.UpdatedAt = newApprovalRuleID(), now, now
	if err := c.store.write(r.Context(), nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewInsert().Model(&model).Exec(ctx)
		return err
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "保存审批规则失败")
		return
	}
	c.auditRule(r.Context(), "approval_rule.create", nil, &model)
	c.writeRule(w, r.Context(), http.StatusCreated, model)
}

func (c *Capability) writeRule(w http.ResponseWriter, ctx context.Context, status int, model approvalRuleModel) {
	views, err := c.ruleViews(ctx, []approvalRuleModel{model})
	if err != nil || len(views) != 1 {
		writeError(w, http.StatusInternalServerError, "读取审批规则失败")
		return
	}
	writeJSON(w, status, views[0])
}

// handleRuleUpdate: PUT /api/webapi/approval-rules/{id}（整份覆盖；source 省略时保留原来源）。
func (c *Capability) handleRuleUpdate(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id", "规则")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	in, err := decodeRuleInput(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if in.ID != "" && in.ID != id {
		writeError(w, http.StatusBadRequest, "id 与路径不一致")
		return
	}
	existing, err := c.store.approvalRule(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取审批规则失败")
		return
	}
	if existing == nil {
		writeError(w, http.StatusNotFound, "审批规则不存在")
		return
	}
	if in.Source == "" {
		in.Source, in.SourceApprovalID = existing.Source, existing.SourceApprovalID
	}
	model, status, err := c.validateRule(r.Context(), in)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	model.ID, model.CreatedAt, model.UpdatedAt = id, existing.CreatedAt, existing.UpdatedAt
	before := *existing
	if ruleAuditValue(before) != nil && fmt.Sprint(ruleAuditValue(before)) == fmt.Sprint(ruleAuditValue(model)) {
		c.writeRule(w, r.Context(), http.StatusOK, *existing) // 未变化：不写、不审计
		return
	}
	model.UpdatedAt = notifyTime(time.Now())
	if err := c.store.write(r.Context(), nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewUpdate().Model(&model).WherePK().ExcludeColumn("created_at").Exec(ctx)
		return err
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "保存审批规则失败")
		return
	}
	c.auditRule(r.Context(), "approval_rule.update", &before, &model)
	c.writeRule(w, r.Context(), http.StatusOK, model)
}

// handleRuleDelete: DELETE /api/webapi/approval-rules/{id} → {id, deleted:true}；拦截记录保留（rule_id/rule_name 为当时快照）。
func (c *Capability) handleRuleDelete(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id", "规则")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var existing *approvalRuleModel
	if err := c.store.write(r.Context(), nil, func(ctx context.Context, tx bun.Tx) error {
		row, err := findOptional[approvalRuleModel](ctx, tx, "id = ?", id)
		if err != nil || row == nil {
			existing = nil
			return err
		}
		existing = row
		_, err = tx.NewDelete().Model((*approvalRuleModel)(nil)).Where("id = ?", id).Exec(ctx)
		return err
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "删除审批规则失败")
		return
	}
	if existing == nil {
		writeError(w, http.StatusNotFound, "审批规则不存在")
		return
	}
	c.auditRule(r.Context(), "approval_rule.delete", existing, nil)
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "deleted": true})
}

// handleBuiltinPut: PUT /api/webapi/approval-builtins/{rule_id} {enabled} → BuiltinRuleView。
func (c *Capability) handleBuiltinPut(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("rule_id")
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := decodeJSONBody(r, &body, true, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Enabled == nil {
		writeError(w, http.StatusBadRequest, "enabled 必填")
		return
	}
	if _, ok := levelRules[id]; ok {
		writeError(w, http.StatusBadRequest, "档位默认不能单独停用，请修改任务的审批档位")
		return
	}
	rule, ok := builtinByID(id)
	if !ok {
		writeError(w, http.StatusNotFound, "内置规则不存在")
		return
	}
	from := rule.defaultEnabled()
	now := notifyTime(time.Now())
	if err := c.store.write(r.Context(), nil, func(ctx context.Context, tx bun.Tx) error {
		row, err := findOptional[approvalBuiltinStateModel](ctx, tx, "rule_id = ?", id)
		if err != nil {
			return err
		}
		if row != nil {
			from = row.Enabled
		}
		_, err = tx.NewInsert().Model(&approvalBuiltinStateModel{RuleID: id, Enabled: *body.Enabled, UpdatedAt: now}).
			On("CONFLICT (tenant_id, rule_id) DO UPDATE").Set("enabled = EXCLUDED.enabled, updated_at = EXCLUDED.updated_at").Exec(ctx)
		return err
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "保存内置规则状态失败")
		return
	}
	if from != *body.Enabled {
		label := map[bool]string{true: "启用", false: "停用"}
		c.audit(r.Context(), auditEntry{Actor: auditActorOf(r.Context()), Action: "approval_rule.builtin", TargetKind: "approval_builtin", TargetID: id,
			Summary: label[*body.Enabled] + "内置审批规则：" + rule.Name, Detail: map[string]any{"rule_id": id, "name": rule.Name, "from": from, "to": *body.Enabled}})
	}
	writeJSON(w, http.StatusOK, BuiltinRuleView{builtinRule: rule, Enabled: *body.Enabled, DefaultEnabled: rule.defaultEnabled()})
}

// ---- 试一试 POST /api/webapi/approval-rules/test ----

type ruleTestInput struct {
	Tool      string     `json:"tool"`
	Input     string     `json:"input"`
	TaskID    string     `json:"task_id"`
	Approval  string     `json:"approval"`
	DraftRule *ruleInput `json:"draft_rule"`
	// RunModel（AP2）：规则层结果为“交给模型”时真实调用判断模型（计用量，不写记录、不用缓存）；默认不调，步骤显示 pending。
	RunModel bool `json:"run_model"`
}

func gateFinalText(decision gateDecision, unattended bool) string {
	switch decision.Outcome {
	case gateAllow:
		if decision.Source == gateSourceUser {
			text := "放行：" + decision.Reason
			if decision.WouldBe != nil {
				text += "（覆盖了：" + decision.WouldBe.Reason + "）"
			}
			return text
		}
		return "放行：无规则要求审批"
	case gateDeny:
		return "拒绝：" + decision.Reason
	case gateJudge:
		return "交给模型判断：" + decision.Reason
	}
	if unattended {
		return "无人值守自动拒绝（需人工审批）：" + decision.Reason
	}
	return "需人工审批：" + decision.Reason
}

// handleRuleTest：不执行任何东西、不写记录；与真实判定同一函数（gateRules.decide），范围同 httpScopeDecision。
func (c *Capability) handleRuleTest(w http.ResponseWriter, r *http.Request) {
	var in ruleTestInput
	if err := decodeJSONBody(r, &in, true, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !validRuleTool(in.Tool) {
		writeError(w, http.StatusBadRequest, "tool 只能是 http、command 或 write")
		return
	}
	if strings.TrimSpace(in.Input) == "" {
		writeError(w, http.StatusBadRequest, "input 不能为空")
		return
	}
	ctx := r.Context()
	var task *Task
	approval := in.Approval
	policy := TaskPolicy{Scope: ScopeUnrestricted}
	if in.TaskID != "" {
		if validPathID(in.TaskID) != nil {
			writeError(w, http.StatusBadRequest, "task_id 非法")
			return
		}
		var err error
		if task, err = c.store.Get(ctx, in.TaskID); err != nil {
			writeError(w, http.StatusInternalServerError, "读取任务失败")
			return
		}
		if task == nil {
			writeError(w, http.StatusNotFound, "任务不存在")
			return
		}
		if policy, err = c.store.policyForTask(ctx, task.ID); err != nil {
			writeError(w, http.StatusInternalServerError, "读取测试策略失败")
			return
		}
		approval = policy.Approval
	} else if approval == "" {
		approval = ApprovalOff
	} else if validPolicy(ScopeOrigins, approval) != nil {
		writeError(w, http.StatusBadRequest, "approval 只能是 off、high_risk 或 all")
		return
	}
	taskID := ""
	if task != nil {
		taskID = task.ID
	}
	rows, disabled, assetID, err := c.store.loadGateRows(ctx, taskID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取审批规则失败")
		return
	}
	if in.DraftRule != nil {
		draft, status, err := c.validateRule(ctx, *in.DraftRule)
		if err != nil {
			writeError(w, status, "draft_rule："+err.Error())
			return
		}
		draft.ID = in.DraftRule.ID
		if draft.ID == "" {
			draft.ID = "draft"
		}
		kept := rows[:0:0]
		for _, row := range rows {
			if row.ID != draft.ID {
				kept = append(kept, row)
			}
		}
		applies := task == nil || draft.Scope == ruleScopeGlobal || draft.Scope == ruleScopeTask && draft.ScopeID == taskID || draft.Scope == ruleScopeAsset && draft.ScopeID == assetID
		if draft.Enabled && applies {
			kept = append([]approvalRuleModel{draft}, kept...)
		}
		rows = kept
	}
	rules, err := newGateRules(approval, rows, disabled)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "审批规则无法加载："+err.Error())
		return
	}
	rules.judge = true
	input := gateInput{Tool: in.Tool}
	steps := []gateStep{}
	switch in.Tool {
	case ruleToolHTTP:
		parsed, err := parseRepeaterRequest([]byte(in.Input), "")
		if err != nil {
			writeError(w, http.StatusBadRequest, "input 不是可解析的 HTTP 请求（首行写 方法 绝对URL，可接请求头与正文）："+err.Error())
			return
		}
		input.HTTP = newGateHTTP(parsed.req, parsed.reviewHeaders, parsed.body)
		if task == nil {
			steps = append(steps, gateStep{Layer: "scope", Result: "skipped", Text: "未指定任务：不检查授权范围"})
		} else if decision, reason := httpScopeDecision(policy, task.Origins, parsed.req); decision != "" {
			steps = append(steps, gateStep{Layer: "scope", Result: gateDeny, Text: reason})
			writeJSON(w, http.StatusOK, map[string]any{"outcome": gateDeny, "final_text": "拒绝：" + reason + "（范围强制，规则不能推翻）", "unattended": false, "steps": steps})
			return
		} else {
			text := "在任务授权 origins 内"
			if policy.Scope == ScopeUnrestricted {
				text = "任务范围不限制"
			}
			steps = append(steps, gateStep{Layer: "scope", Result: "pass", Text: text})
		}
	case ruleToolCommand:
		input.Command = in.Input
	case ruleToolWrite:
		input.Path = strings.TrimSpace(in.Input)
	}
	decision := rules.decide(input)
	if decision.involvesJudge() && !c.judgeActive(ctx) {
		rules.judge = false // 模型判断未开启/未就绪：同真实判定，按需人工
		decision = rules.decide(input)
	}
	unattended := false
	if task != nil {
		if unattended, err = c.store.taskUnattended(ctx, task.ID); err != nil {
			writeError(w, http.StatusInternalServerError, "核对无人值守失败")
			return
		}
	}
	steps = append(steps, decision.Steps...)
	outcome := decision.Outcome
	finalText := gateFinalText(decision, unattended)
	var model any
	if outcome == gateJudge {
		if !in.RunModel {
			// 默认不调模型：最终结果待模型判断（outcome=judge）。
			steps = append(steps, gateStep{Layer: "model", Result: "pending", Text: "将交给模型判断"})
		} else {
			tool, arguments := ruleTestArguments(input, in.Input)
			judgeIn := judgeInput{Tool: tool, Arguments: arguments, Scope: policy.Scope, RuleID: decision.RuleID, RuleName: decision.RuleName, Unattended: unattended,
				Scrub: func(text string) string { return text }}
			if task != nil {
				judgeIn = c.judgeInputFor(ctx, task, policy, "", tool, arguments, decision, unattended)
				judgeIn.UseCache = false
			}
			result := c.judgeCall(ctx, judgeIn)
			model = result
			steps = append(steps, gateStep{Layer: "model", Result: result.Decision, Text: result.summary()})
			outcome = result.Decision
			switch result.Decision {
			case gateAllow:
				finalText = "模型放行：" + result.Reason + "（触发：" + decision.Reason + "）"
			case gateDeny:
				finalText = "模型拒绝：" + result.Reason + "（触发：" + decision.Reason + "）"
			default:
				reviewed := decision
				reviewed.Outcome, reviewed.Reason = gateReview, decision.Reason+"；"+result.text()
				finalText = gateFinalText(reviewed, unattended)
			}
		}
	}
	if outcome == gateReview {
		if unattended {
			outcome = gateDeny
			steps = append(steps, gateStep{Layer: "human", Result: "auto_rejected", Text: "无人值守任务：需人工审批的操作直接拒绝、未执行并记录"})
		} else {
			steps = append(steps, gateStep{Layer: "human", Result: "pending", Text: "挂起等待人工审批（10 分钟未处理视为拒绝）"})
		}
	}
	response := map[string]any{"outcome": outcome, "final_text": finalText, "unattended": unattended, "steps": steps, "model": model}
	if in.Tool == ruleToolCommand {
		response["invocations"] = decision.Invocations
	}
	writeJSON(w, http.StatusOK, response)
}

// loadGateRows 是 loadGateRules 的原始行（试一试替换草稿用）；另返回任务所属资产。
func (s *taskStore) loadGateRows(ctx context.Context, taskID string) ([]approvalRuleModel, []string, string, error) {
	var rows []approvalRuleModel
	var disabled []string
	assetID := ""
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		var err error
		if assetID, err = taskAssetIDTx(ctx, db, taskID); err != nil {
			return err
		}
		// “全局”＝本租户范围（TENANCY §2.2）：显式按当前身份租户取，system("") 下不会混入他租户规则。
		query := db.NewSelect().Model(&rows).Where("enabled").Where(currentTenantClause).WhereGroup(" AND ", func(q *bun.SelectQuery) *bun.SelectQuery {
			q = q.Where("scope = ?", ruleScopeGlobal)
			if assetID != "" {
				q = q.WhereOr("scope = ? AND scope_id = ?", ruleScopeAsset, assetID)
			}
			if taskID != "" {
				q = q.WhereOr("scope = ? AND scope_id = ?", ruleScopeTask, taskID)
			}
			return q
		})
		if err := query.OrderExpr(`CASE scope WHEN 'task' THEN 0 WHEN 'asset' THEN 1 ELSE 2 END, created_at COLLATE "C", id COLLATE "C"`).Scan(ctx); err != nil {
			return err
		}
		var states []approvalBuiltinStateModel
		if err := db.NewSelect().Model(&states).Where(currentTenantClause).Scan(ctx); err != nil {
			return err
		}
		disabled = disabledBuiltins(states)
		return nil
	})
	return rows, disabled, assetID, err
}

// ---- 规则草稿 ----

var (
	draftUUID   = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	draftHex    = regexp.MustCompile(`^[0-9a-fA-F]{16,}$`)
	draftNumber = regexp.MustCompile(`^[0-9]+$`)
	draftBase64 = regexp.MustCompile(`^[A-Za-z0-9_\-+=]{24,}$`)
	draftDigit  = regexp.MustCompile(`[0-9]`)
	draftLetter = regexp.MustCompile(`[A-Za-z]`)
)

// generalizeSegment：纯数字、UUID、≥16 位十六进制、长 base64 段（≥24 字且字母数字混合）、资产账号占位符 → *。
func generalizeSegment(segment string) string {
	switch {
	case segment == "":
		return segment
	case draftNumber.MatchString(segment), draftUUID.MatchString(segment), draftHex.MatchString(segment),
		draftBase64.MatchString(segment) && draftDigit.MatchString(segment) && draftLetter.MatchString(segment),
		strings.Contains(segment, "{{cred:"):
		return "*"
	}
	return segment
}

func generalizePath(p string) string {
	if p == "" {
		return "/"
	}
	segments := strings.Split(p, "/")
	for i, segment := range segments {
		segments[i] = generalizeSegment(segment)
	}
	return strings.Join(segments, "/")
}

func ruleToolOf(tool string) string {
	switch tool {
	case "bash":
		return ruleToolCommand
	case "write":
		return ruleToolWrite
	}
	return ruleToolHTTP
}

// ruleDraft 由审批/拦截记录的已遮盖摘要生成规则草稿（不依赖原始参数）：范围默认本任务（无任务为全局）。
func ruleDraft(tool, summary, taskID, sourceID, action string) (map[string]any, error) {
	if summary == "" || summary == approvalUnscrubbed {
		return nil, errors.New("该记录没有保存操作摘要（读取资产测试账号失败），无法生成规则草稿")
	}
	ruleTool := ruleToolOf(tool)
	match := ruleMatch{}
	name := ""
	verb := ruleActionText(action)
	switch ruleTool {
	case ruleToolHTTP:
		method, rawURL, ok := strings.Cut(summary, " ")
		u, err := url.Parse(strings.TrimSpace(rawURL))
		if !ok || err != nil || u.Host == "" {
			return nil, errors.New("摘要不是 方法 URL 形式，无法生成规则草稿")
		}
		method = strings.ToUpper(method)
		match.Methods, match.Host, match.Path = []string{method}, strings.ToLower(u.Host), generalizePath(u.Path)
		name = verb + " " + method + " " + match.Path
	case ruleToolCommand:
		invocations := commandInvocations(summary)
		chosen := -1
		for i, inv := range invocations {
			if inv.Program != "" && (chosen < 0 || len(inv.Hits) > 0 && len(invocations[chosen].Hits) == 0) {
				chosen = i
			}
		}
		if chosen < 0 {
			return nil, errors.New("摘要里找不到可识别的程序，无法生成命令规则草稿")
		}
		inv := invocations[chosen]
		match.Programs = []string{inv.Program}
		for _, arg := range inv.Args {
			if strings.HasPrefix(arg, "-") || strings.Contains(arg, "://") || !strings.Contains(arg, "/") {
				continue
			}
			dir := path.Dir(arg)
			if dir == "." || dir == "" {
				continue
			}
			if !strings.HasSuffix(dir, "/") {
				dir += "/"
			}
			if len(match.ArgsContains) < ruleListItems && !containsString(match.ArgsContains, dir) {
				match.ArgsContains = append(match.ArgsContains, dir)
			}
		}
		name = verb + " " + inv.Program
		if len(match.ArgsContains) > 0 {
			name += "（" + strings.Join(match.ArgsContains, "、") + "）"
		}
	case ruleToolWrite:
		dir := path.Dir(path.Clean(summary))
		match.Path = summary
		if dir != "." {
			match.Path = strings.TrimSuffix(dir, "/") + "/**"
		}
		name = verb + "写入 " + match.Path
	}
	scope, scopeID := ruleScopeTask, taskID
	if taskID == "" {
		scope = ruleScopeGlobal
	}
	if utf8.RuneCountInString(name) > ruleNameRunes {
		name = string([]rune(name)[:ruleNameRunes-1]) + "…"
	}
	return map[string]any{"name": name, "enabled": true, "scope": scope, "scope_id": scopeID, "tool": ruleTool, "action": action,
		"match": matchView(ruleTool, match), "note": "", "source": ruleSourceApproval, "source_approval_id": sourceID}, nil
}

func containsString(items []string, value string) bool {
	for _, item := range items {
		if item == value {
			return true
		}
	}
	return false
}

func draftAction(r *http.Request) (string, error) {
	action := r.URL.Query().Get("action")
	switch action {
	case "":
		return gateAllow, nil
	case gateAllow, gateDeny, gateReview:
		return action, nil
	}
	return "", errors.New("action 只能是 allow、deny 或 review")
}

// handleApprovalRuleDraft: GET /api/webapi/approvals/{id}/rule-draft?action=allow|deny|review → {draft}。
func (c *Capability) handleApprovalRuleDraft(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id", "审批")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	action, err := draftAction(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	record, err := c.store.approval(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取审批记录失败")
		return
	}
	if record == nil {
		writeError(w, http.StatusNotFound, "审批记录不存在")
		return
	}
	draft, err := ruleDraft(record.Tool, record.Summary, record.TaskID, record.ID, action)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"draft": draft})
}

// handleGateRuleDraft: GET /api/webapi/gate-decisions/{id}/rule-draft?action= → {draft}（来源记为拦截记录 id）。
func (c *Capability) handleGateRuleDraft(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id", "拦截记录")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	action, err := draftAction(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	record, err := c.store.gateDecision(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取拦截记录失败")
		return
	}
	if record == nil {
		writeError(w, http.StatusNotFound, "拦截记录不存在")
		return
	}
	source := record.ApprovalID
	if source == "" {
		source = record.ID
	}
	draft, err := ruleDraft(record.Tool, record.Summary, record.TaskID, source, action)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"draft": draft})
}

// ---- 任务视图：规则计数 ----

// RuleCounts 是作用于任务的启用规则数（任务策略视图 rule_counts）。
type RuleCounts struct {
	Global int `json:"global"`
	Asset  int `json:"asset"`
	Task   int `json:"task"`
}

func (s *taskStore) ruleCounts(ctx context.Context, taskID string) (RuleCounts, error) {
	var counts RuleCounts
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		assetID, err := taskAssetIDTx(ctx, db, taskID)
		if err != nil {
			return err
		}
		return db.QueryRowContext(ctx, `SELECT
	COUNT(*) FILTER (WHERE scope = 'global'),
	COUNT(*) FILTER (WHERE scope = 'asset' AND scope_id = ? AND ? <> ''),
	COUNT(*) FILTER (WHERE scope = 'task' AND scope_id = ?)
FROM webapi_approval_rules WHERE enabled`, assetID, assetID, taskID).Scan(&counts.Global, &counts.Asset, &counts.Task)
	})
	return counts, err
}
