package webapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/uptrace/bun"

	webservice "github.com/chainreactors/cyber/pkg/web/service"

	"wscyber/native/pgschema"
)

// taskModel 是 webapi_tasks 的关系列投影，只操作此业务表。
type taskModel struct {
	bun.BaseModel `bun:"table:webapi_tasks,alias:webapi_task"`

	ID               string `bun:"id,pk"`
	KnownInfo        string `bun:"known_info,type:text,notnull"`
	Objective        string `bun:"objective,type:text,notnull"`
	OriginsJSON      string `bun:"origins_json,type:text,notnull"`
	InitialSessionID string `bun:"initial_session_id,notnull"`
	CreatedAt        string `bun:"created_at,notnull"`
	// TenantID/OwnerUserID 只读（scanonly，TENANCY §2.2、§15）：任务租户与所有者；写入由根表默认值填。NULL 读成 ""。
	// 读取它们须显式 ColumnExpr("?TableAlias.*")（scanonly 列默认不在 SELECT 里）。
	TenantID    string `bun:"tenant_id,scanonly"`
	OwnerUserID string `bun:"owner_user_id,scanonly"`
}

// requestModel 的 Flow 只进本库受保护业务行，不进入全局 Artifact archive。
type requestModel struct {
	bun.BaseModel `bun:"table:webapi_requests,alias:webapi_request"`

	ID               string         `bun:"id,pk"`
	TaskID           string         `bun:"task_id,notnull"`
	SessionID        string         `bun:"session_id,notnull"`
	TurnID           string         `bun:"turn_id,notnull"`
	CallID           string         `bun:"call_id,notnull"`
	Fingerprint      string         `bun:"fingerprint,notnull"`
	Method           string         `bun:"method,notnull"`
	URL              string         `bun:"url,notnull"`
	Status           string         `bun:"status,notnull"`
	Reason           string         `bun:"reason,type:text,notnull"`
	Sent             sql.NullBool   `bun:"sent"`
	StatusCode       sql.NullInt64  `bun:"status_code"`
	Preview          []byte         `bun:"preview,type:bytea,notnull"`
	PreviewTruncated bool           `bun:"preview_truncated,notnull"`
	CaptureTruncated bool           `bun:"capture_truncated,notnull"`
	FlowPB           []byte         `bun:"flow_pb,type:bytea,notnull"`
	CreatedAt        string         `bun:"created_at,notnull"`
	CompletedAt      sql.NullString `bun:"completed_at"`
}

// SchemaModule 是本能力的表声明。表由 pgschema 基线迁移建立；原生存储打开时
// 按此声明校验列存在（⊇），本包不建表。
func SchemaModule() webservice.SchemaModule {
	return webservice.SchemaModule{
		Name:   "webapi",
		Models: []any{(*taskModel)(nil), (*requestModel)(nil), (*findingModel)(nil), (*findingRevisionModel)(nil), (*verificationModel)(nil), (*verificationResultModel)(nil), (*reportModel)(nil), (*reportDraftModel)(nil), (*retestModel)(nil), (*retestResultModel)(nil), (*taskPolicyModel)(nil), (*taskPolicyEventModel)(nil), (*assetModel)(nil), (*assetCredentialModel)(nil), (*assetTaskModel)(nil), (*assetScheduleModel)(nil), (*scheduleRunModel)(nil), (*scheduleOptionsModel)(nil), (*scheduleRunFollowupModel)(nil), (*scheduleFollowupModel)(nil), (*assetVulnModel)(nil), (*assetVulnMemberModel)(nil), (*egressFlowModel)(nil), (*notifySettingsModel)(nil), (*notificationModel)(nil), (*auditEventModel)(nil), (*vulnTriageModel)(nil), (*vulnSLAModel)(nil), (*boardEndpointModel)(nil), (*boardIngestModel)(nil), (*boardFactModel)(nil), (*boardOracleModel)(nil), (*boardOracleEventModel)(nil), (*taskScenarioModel)(nil), (*assetScenarioModel)(nil), (*taskExploreModel)(nil), (*assetExploreModel)(nil), (*replayModel)(nil), (*subagentReservationModel)(nil), (*taskSubsessionModel)(nil), (*subsessionUsageModel)(nil), (*authzCompareModel)(nil), (*notifyOpsSettingsModel)(nil), (*notificationOpsModel)(nil), (*approvalModel)(nil), (*notifyRegistrationModel)(nil), (*evalUsageModel)(nil), (*proxyModel)(nil), (*egressSettingsModel)(nil), (*assetEgressModel)(nil), (*taskEgressModel)(nil), (*recordEgressProxyModel)(nil), (*recordTLSWarningModel)(nil), (*compactUsageModel)(nil), (*taskAutoVerifyModel)(nil), (*autoVerifyRunModel)(nil), (*approvalRuleModel)(nil), (*approvalBuiltinStateModel)(nil), (*gateDecisionModel)(nil), (*approvalNoteModel)(nil), (*judgeSettingsModel)(nil), (*judgeUsageModel)(nil)},
		Tables: map[string][]string{
			"webapi_tasks":                  {"id", "known_info", "objective", "origins_json", "initial_session_id", "created_at"},
			"webapi_requests":               {"id", "task_id", "session_id", "turn_id", "call_id", "fingerprint", "method", "url", "status", "reason", "sent", "status_code", "preview", "preview_truncated", "capture_truncated", "flow_pb", "created_at", "completed_at"},
			"webapi_findings":               {"id", "task_id", "number", "status", "current_revision", "current_revision_id", "created_at", "updated_at"},
			"webapi_finding_revisions":      {"id", "finding_id", "task_id", "number", "revision", "session_id", "turn_id", "call_id", "payload_json", "title", "created_at"},
			"webapi_verifications":          {"id", "task_id", "finding_id", "source_revision_id", "session_id", "created_at"},
			"webapi_verification_results":   {"verification_id", "session_id", "turn_id", "call_id", "payload_json", "created_at"},
			"webapi_reports":                {"id", "task_id", "session_id", "items_json", "created_at"},
			"webapi_report_drafts":          {"report_id", "session_id", "turn_id", "call_id", "payload_json", "created_at"},
			"webapi_retests":                {"id", "task_id", "finding_id", "source_revision_id", "session_id", "created_at"},
			"webapi_retest_results":         {"retest_id", "session_id", "turn_id", "call_id", "payload_json", "created_at"},
			"webapi_task_policies":          {"task_id", "scope", "approval", "updated_at"},
			"webapi_task_policy_events":     {"id", "task_id", "scope", "approval", "created_at"},
			"webapi_assets":                 {"id", "name", "owner", "environment", "known_info", "objective", "origins_json", "forbidden", "scope", "approval", "archived", "created_at", "updated_at"},
			"webapi_asset_credentials":      {"id", "asset_id", "label", "username", "secret_cipher", "note", "created_at", "updated_at"},
			"webapi_asset_tasks":            {"task_id", "asset_id", "created_at"},
			"webapi_asset_schedules":        {"asset_id", "cron", "enabled", "next_run_at", "updated_at"},
			"webapi_schedule_runs":          {"id", "asset_id", "scheduled_for", "task_id", "status", "error", "created_at"},
			"webapi_schedule_options":       {"asset_id", "auto_verify", "auto_retest", "updated_at"},
			"webapi_schedule_run_followups": {"run_id", "asset_id", "task_id", "auto_verify", "auto_retest", "planned_at", "completed_at"},
			"webapi_schedule_followups":     {"id", "run_id", "kind", "task_id", "finding_id", "revision_id", "target_id", "status", "error", "created_at", "updated_at"},
			"webapi_asset_vulns":            {"id", "asset_id", "endpoint_key", "title_override", "created_at", "updated_at"},
			"webapi_asset_vuln_members":     {"finding_id", "vuln_id", "asset_id", "task_id", "link", "created_at", "updated_at"},
			"webapi_egress_flows":           {"id", "task_id", "session_id", "turn_id", "call_id", "tool", "method", "url", "host", "decision", "sent", "http_status", "error", "flow_pb", "request_bytes", "response_bytes", "preview_truncated", "created_at", "completed_at"},
			"webapi_notify_settings":        {"id", "webhook_cipher", "enabled", "require_confirm", "base_url", "updated_at"},
			"webapi_notifications":          {"id", "dedupe_key", "kind", "task_id", "finding_id", "verification_id", "vuln_id", "status", "attempts", "next_attempt_at", "last_error", "created_at", "sent_at"},
			"webapi_audit_events":           {"id", "at", "actor", "action", "target_kind", "target_id", "task_id", "asset_id", "summary", "detail_json", "actor_user_id", "actor_name"},
			"webapi_vuln_triage":            {"vuln_key", "asset_id", "severity", "disposition", "owner", "due_date", "note", "created_at", "updated_at"},
			"webapi_vuln_sla":               {"id", "critical_days", "high_days", "medium_days", "low_days", "updated_at"},
			"webapi_board_endpoints":        {"id", "task_id", "endpoint_key", "method", "origin", "path", "params_json", "status_codes_json", "auth_seen", "request_count", "first_seen_at", "last_seen_at", "source", "note"},
			"webapi_board_ingest":           {"task_id", "last_created_at", "last_id"},
			"webapi_board_facts":            {"id", "task_id", "kind", "subject", "statement", "confidence", "evidence_ids_json", "status", "session_id", "turn_id", "call_id", "created_at", "updated_at"},
			"webapi_board_oracles":          {"id", "task_id", "number", "question", "category", "endpoint_keys_json", "priority", "status", "origin", "claimed_session_id", "result_summary", "evidence_ids_json", "finding_id", "dedupe_key", "created_at", "updated_at"},
			"webapi_board_oracle_events":    {"id", "oracle_id", "task_id", "from_status", "to_status", "actor", "session_id", "at", "summary"},
			"webapi_task_scenarios":         {"task_id", "scenario", "done_criteria", "updated_at"},
			"webapi_asset_scenarios":        {"asset_id", "scenario", "done_criteria", "updated_at"},
			"webapi_task_explore":           {"task_id", "max_rounds", "updated_at"},
			"webapi_asset_explore":          {"asset_id", "max_rounds", "updated_at"},
			"webapi_replays":                {"id", "vuln_key", "step", "task_id", "evidence_id", "original_evidence_id", "method", "url", "status_code", "verdict_hint", "created_at"},
			"webapi_subagent_reservations":  {"parent_session_id", "parent_call_id", "task_id", "oracle_id", "created_at"},
			"webapi_task_subsessions":       {"session_id", "task_id", "parent_session_id", "parent_call_id", "oracle_id", "agent_name", "status", "stop_reason", "error", "created_at", "ended_at"},
			"webapi_subsession_usage":       {"id", "session_id", "task_id", "model", "input_tokens", "output_tokens", "total_tokens", "cache_read_tokens", "cache_write_tokens", "created_at"},
			"webapi_authz_compares":         {"id", "task_id", "session_id", "original_evidence_id", "label", "variant_evidence_id", "status", "hint", "http_status", "created_at"},
			"webapi_notify_ops_settings":    {"id", "notify_approval", "notify_schedule_failed", "notify_weekly_digest", "weekly_digest_since", "updated_at"},
			"webapi_notification_ops":       {"notification_id", "title", "asset_id", "session_id", "payload_json"},
			"webapi_approvals":              {"id", "operation_id", "task_id", "session_id", "parent_session_id", "turn_id", "call_id", "tool", "summary", "reason", "status", "decided_by", "status_reason", "hub_instance", "created_at", "expires_at", "decided_at"},
			"webapi_notify_registrations":   {"key", "kind", "approval_id", "args_json", "attempts", "next_attempt_at", "last_error", "created_at"},
			"webapi_eval_usage":             {"id", "session_id", "task_id", "model", "input_tokens", "output_tokens", "total_tokens", "cache_read_tokens", "cache_write_tokens", "created_at"},
			"webapi_proxies":                {"id", "name", "type", "host", "port", "username", "secret_cipher", "note", "created_at", "updated_at"},
			"webapi_egress_settings":        {"id", "default_proxy_id", "updated_at"},
			"webapi_asset_egress":           {"asset_id", "mode", "proxy_id", "updated_at"},
			"webapi_task_egress":            {"task_id", "mode", "proxy_id", "updated_at"},
			"webapi_record_egress_proxy":    {"record_kind", "record_id", "task_id", "proxy_id", "proxy_name", "proxy_type", "created_at"},
			"webapi_record_tls_warning":     {"record_id", "task_id", "category", "subject", "issuer", "not_after", "created_at"},
			"webapi_compact_usage":          {"id", "session_id", "task_id", "model", "input_tokens", "output_tokens", "total_tokens", "cache_read_tokens", "cache_write_tokens", "created_at"},
			"webapi_task_auto_verify":       {"task_id", "enabled", "updated_at"},
			"webapi_auto_verify_runs":       {"id", "task_id", "finding_id", "finding_revision_id", "status", "verification_id", "error_kind", "started_at", "ended_at"},
			"webapi_approval_rules":         {"id", "name", "enabled", "scope", "scope_id", "tool", "action", "match_json", "note", "source", "source_approval_id", "created_at", "updated_at"},
			"webapi_approval_builtin_state": {"rule_id", "enabled", "updated_at"},
			"webapi_gate_decisions":         {"id", "task_id", "session_id", "parent_session_id", "turn_id", "call_id", "tool", "summary", "outcome", "decided_by", "rule_id", "rule_name", "would_be", "reason", "approval_id", "model_json", "created_at"},
			"webapi_approval_notes":         {"approval_id", "note", "created_at"},
			"webapi_judge_settings":         {"id", "enabled", "source", "provider", "base_url", "model", "api_key_cipher", "timeout_seconds", "strictness", "on_error", "updated_at"},
			"webapi_judge_usage":            {"id", "session_id", "task_id", "model", "input_tokens", "output_tokens", "total_tokens", "cache_read_tokens", "cache_write_tokens", "created_at"},
		},
		Indexes: []webservice.SchemaIndex{
			{Model: (*requestModel)(nil), Name: "webapi_requests_call", Columns: []string{"task_id", "turn_id", "call_id"}, Unique: true},
			{Model: (*requestModel)(nil), Name: "webapi_requests_task_created", Expr: "task_id, created_at DESC"},
			{Model: (*requestModel)(nil), Name: "webapi_requests_unknown", Columns: []string{"task_id", "fingerprint", "status"}},
			{Model: (*findingModel)(nil), Name: "webapi_findings_number", Columns: []string{"number"}, Unique: true},
			{Model: (*findingRevisionModel)(nil), Name: "webapi_finding_revisions_call", Columns: []string{"task_id", "session_id", "turn_id", "call_id"}, Unique: true},
			{Model: (*findingRevisionModel)(nil), Name: "webapi_finding_revisions_revision", Columns: []string{"finding_id", "revision"}, Unique: true},
			{Model: (*verificationModel)(nil), Name: "webapi_verifications_session", Columns: []string{"session_id"}, Unique: true},
			{Model: (*verificationModel)(nil), Name: "webapi_verifications_finding_created", Expr: "finding_id, created_at DESC, id DESC"},
			{Model: (*reportModel)(nil), Name: "webapi_reports_session", Columns: []string{"session_id"}, Unique: true},
			{Model: (*reportModel)(nil), Name: "webapi_reports_task_created", Expr: "task_id, created_at DESC, id DESC"},
			{Model: (*retestModel)(nil), Name: "webapi_retests_session", Columns: []string{"session_id"}, Unique: true},
			{Model: (*retestModel)(nil), Name: "webapi_retests_finding_created", Expr: "finding_id, created_at DESC, id DESC"},
			{Model: (*taskPolicyEventModel)(nil), Name: "webapi_task_policy_events_task_created", Expr: "task_id, created_at DESC, id DESC"},
			{Model: (*assetCredentialModel)(nil), Name: "webapi_asset_credentials_asset", Columns: []string{"asset_id", "created_at"}},
			{Model: (*assetTaskModel)(nil), Name: "webapi_asset_tasks_asset_created", Expr: "asset_id, created_at DESC"},
			{Model: (*scheduleRunModel)(nil), Name: "webapi_schedule_runs_asset_scheduled", Columns: []string{"asset_id", "scheduled_for"}, Unique: true},
			{Model: (*scheduleFollowupModel)(nil), Name: "webapi_schedule_followups_item", Columns: []string{"run_id", "kind", "finding_id"}, Unique: true},
			{Model: (*assetVulnModel)(nil), Name: "webapi_asset_vulns_asset", Columns: []string{"asset_id"}},
			{Model: (*assetVulnMemberModel)(nil), Name: "webapi_asset_vuln_members_vuln", Columns: []string{"vuln_id"}},
			{Model: (*assetVulnMemberModel)(nil), Name: "webapi_asset_vuln_members_asset", Columns: []string{"asset_id"}},
			{Model: (*egressFlowModel)(nil), Name: "webapi_egress_flows_task_created", Columns: []string{"task_id", "created_at"}},
			{Model: (*egressFlowModel)(nil), Name: "webapi_egress_flows_session", Columns: []string{"session_id"}},
			{Model: (*notificationModel)(nil), Name: "webapi_notifications_dedupe", Columns: []string{"dedupe_key", "kind", "verification_id"}, Unique: true},
			{Model: (*notificationModel)(nil), Name: "webapi_notifications_due", Columns: []string{"status", "next_attempt_at"}},
			{Model: (*notificationModel)(nil), Name: "webapi_notifications_created", Expr: "created_at DESC, id DESC"},
			{Model: (*auditEventModel)(nil), Name: "webapi_audit_events_at", Columns: []string{"at", "id"}},
			{Model: (*auditEventModel)(nil), Name: "webapi_audit_events_action", Columns: []string{"action"}},
			{Model: (*auditEventModel)(nil), Name: "webapi_audit_events_task", Columns: []string{"task_id"}},
			{Model: (*auditEventModel)(nil), Name: "webapi_audit_events_asset", Columns: []string{"asset_id"}},
			{Model: (*boardEndpointModel)(nil), Name: "webapi_board_endpoints_task_key", Columns: []string{"task_id", "endpoint_key"}, Unique: true},
			{Model: (*boardFactModel)(nil), Name: "webapi_board_facts_task_created", Expr: "task_id, created_at DESC, id DESC"},
			{Model: (*boardOracleModel)(nil), Name: "webapi_board_oracles_number", Columns: []string{"task_id", "number"}, Unique: true},
			{Model: (*boardOracleModel)(nil), Name: "webapi_board_oracles_dedupe", Columns: []string{"task_id", "dedupe_key"}, Unique: true},
			{Model: (*boardOracleEventModel)(nil), Name: "webapi_board_oracle_events_oracle", Columns: []string{"oracle_id", "at"}},
			{Model: (*replayModel)(nil), Name: "webapi_replays_vuln_created", Expr: "vuln_key, created_at DESC, id DESC"},
			{Model: (*taskSubsessionModel)(nil), Name: "webapi_task_subsessions_task_created", Expr: "task_id, created_at DESC"},
			{Model: (*subsessionUsageModel)(nil), Name: "webapi_subsession_usage_task_created", Columns: []string{"task_id", "created_at"}},
			{Model: (*authzCompareModel)(nil), Name: "webapi_authz_compares_task_created", Expr: "task_id, created_at DESC"},
			{Model: (*authzCompareModel)(nil), Name: "webapi_authz_compares_original", Columns: []string{"original_evidence_id"}},
			{Model: (*approvalModel)(nil), Name: "webapi_approvals_task_created", Expr: "task_id, created_at DESC, id DESC"},
			{Model: (*approvalModel)(nil), Name: "webapi_approvals_session", Columns: []string{"session_id"}},
			{Model: (*approvalModel)(nil), Name: "webapi_approvals_parent_session", Columns: []string{"parent_session_id"}},
			{Model: (*approvalModel)(nil), Name: "webapi_approvals_operation", Columns: []string{"operation_id"}},
			{Model: (*approvalModel)(nil), Name: "webapi_approvals_status_created", Expr: "status, created_at DESC, id DESC"},
			{Model: (*notifyRegistrationModel)(nil), Name: "webapi_notify_registrations_due", Columns: []string{"next_attempt_at", "key"}},
			{Model: (*notifyRegistrationModel)(nil), Name: "webapi_notify_registrations_approval", Columns: []string{"approval_id"}},
			{Model: (*evalUsageModel)(nil), Name: "webapi_eval_usage_task_created", Columns: []string{"task_id", "created_at"}},
			{Model: (*proxyModel)(nil), Name: "webapi_proxies_name", Columns: []string{"name"}, Unique: true},
			{Model: (*assetEgressModel)(nil), Name: "webapi_asset_egress_proxy", Columns: []string{"proxy_id"}},
			{Model: (*taskEgressModel)(nil), Name: "webapi_task_egress_proxy", Columns: []string{"proxy_id"}},
			{Model: (*recordEgressProxyModel)(nil), Name: "webapi_record_egress_proxy_task", Columns: []string{"task_id"}},
			{Model: (*recordTLSWarningModel)(nil), Name: "webapi_record_tls_warning_task", Columns: []string{"task_id"}},
			{Model: (*compactUsageModel)(nil), Name: "webapi_compact_usage_task_created", Columns: []string{"task_id", "created_at"}},
			{Model: (*autoVerifyRunModel)(nil), Name: "webapi_auto_verify_runs_task_started", Expr: "task_id, started_at DESC"},
			{Model: (*autoVerifyRunModel)(nil), Name: "webapi_auto_verify_runs_finding_revision", Columns: []string{"finding_revision_id"}},
			{Model: (*approvalRuleModel)(nil), Name: "webapi_approval_rules_scope", Columns: []string{"scope", "scope_id"}},
			{Model: (*gateDecisionModel)(nil), Name: "webapi_gate_decisions_task_created", Expr: "task_id, created_at DESC"},
			{Model: (*gateDecisionModel)(nil), Name: "webapi_gate_decisions_rule_created", Expr: "rule_id, created_at DESC"},
			{Model: (*gateDecisionModel)(nil), Name: "webapi_gate_decisions_created", Expr: "created_at DESC"},
			{Model: (*gateDecisionModel)(nil), Name: "webapi_gate_decisions_approval", Columns: []string{"approval_id"}},
			{Model: (*judgeUsageModel)(nil), Name: "webapi_judge_usage_task_created", Columns: []string{"task_id", "created_at"}},
		},
	}
}

// taskStore 持有 webapi 自己的 PostgreSQL 连接池（与上游原生存储分池、不共享事务），
// 仅操作本能力的业务表（另只读原生 chat_sessions/chat_aop_events）。
// 所有访问经 read/write 助手（store_tx.go）。
type taskStore struct {
	orm *bun.DB
	// database 是打开 orm 用的连接串（不回显）；只供测试另开 system("") 核对池（P5a 起强制 RLS，
	// 不带身份的直接查询读不到任何行）。
	database pgschema.DatabaseURL
	// sessionTenants 缓存会话→租户（TENANCY §3.6，见 identity.go sessionTenant）。
	sessionTenants     sync.Map
	sessionTenantCount atomic.Int64
}

// openTaskStore 用 pgschema 的统一连接参数打开 webapi 池，并要求库已迁移到
// 本二进制期望的版本；这里不建表、不迁移（迁移由 Hub 启动时 pgschema.Start 负责）。
func openTaskStore(database pgschema.DatabaseURL) (*taskStore, error) {
	if database.IsZero() {
		return nil, fmt.Errorf("webapi 数据库连接串不能为空")
	}
	orm, err := pgschema.OpenDB(database, pgschema.AppWebAPI, pgschema.DefaultPoolOptions)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := orm.PingContext(ctx); err != nil {
		_ = orm.Close()
		return nil, fmt.Errorf("连接 webapi 数据库 %s: %w", database, err)
	}
	if err := pgschema.RequireCurrent(ctx, orm); err != nil {
		_ = orm.Close()
		return nil, fmt.Errorf("webapi 数据库 %s: %w", database, err)
	}
	return &taskStore{orm: orm, database: database}, nil
}

func (s *taskStore) Close() error {
	if s == nil || s.orm == nil {
		return nil
	}
	return s.orm.Close()
}

// SaveOutcome 描述保存结果：Conflict=同 ID 不同内容（不覆盖原授权），
// Idempotent=同 ID 同规范内容返回已保存任务，否则为新建。
type SaveOutcome struct {
	Task       *Task
	Created    bool
	Conflict   bool
	Idempotent bool
}

// canonicalKey 是规范比较视图（两输入 + 规范化授权）的相等 JSON，
// 不含服务端生成字段，避免切片不可比。
func canonicalKey(knownInfo, objective string, origins []string) string {
	copied := append([]string(nil), origins...)
	raw, _ := json.Marshal(struct {
		KnownInfo string   `json:"known_info"`
		Objective string   `json:"objective"`
		Origins   []string `json:"origins"`
	}{KnownInfo: knownInfo, Objective: objective, Origins: copied})
	return string(raw)
}

func decodeOrigins(raw string) ([]string, error) {
	var origins []string
	if err := json.Unmarshal([]byte(raw), &origins); err != nil {
		return nil, err
	}
	return origins, nil
}

func (m *taskModel) toTask() (*Task, error) {
	origins, err := decodeOrigins(m.OriginsJSON)
	if err != nil {
		return nil, err
	}
	return &Task{
		ID:               m.ID,
		KnownInfo:        m.KnownInfo,
		Objective:        m.Objective,
		Origins:          origins,
		InitialSessionID: m.InitialSessionID,
		CreatedAt:        m.CreatedAt,
		OwnerUserID:      m.OwnerUserID,
	}, nil
}

func marshalOrigins(origins []string) (string, error) {
	raw, err := json.Marshal(origins)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// Get 按 id 回读真实保存字段；不存在返回 (nil, nil)。
func (s *taskStore) Get(ctx context.Context, id string) (*Task, error) {
	var model taskModel
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewSelect().Model(&model).ColumnExpr("?TableAlias.*").Where("id = ?", id).Limit(1).Scan(ctx)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return model.toTask()
}

// Save 在同一写事务内先 INSERT ... ON CONFLICT(id) DO NOTHING，再一次 SELECT
// 做规范比较；写事务持全局写锁串行，唯一约束保证并发同 ID 只有一条。
func (s *taskStore) Save(ctx context.Context, id, knownInfo, objective string, origins []string) (*SaveOutcome, error) {
	return s.SaveWithScenario(ctx, id, knownInfo, objective, origins, nil)
}

// SaveWithScenario 同 Save；scenario 非空且本次新建时在同一事务内写任务场景（M1）。
// 幂等重放与冲突都不改已保存场景（改场景走 PUT /tasks/{id}/scenario）。
// onCreate 只在本次新建时于同一事务内依次执行（如任务出口设置，PX1）。
func (s *taskStore) SaveWithScenario(ctx context.Context, id, knownInfo, objective string, origins []string, scenario *taskScenarioModel, onCreate ...func(context.Context, bun.Tx) error) (*SaveOutcome, error) {
	want := canonicalKey(knownInfo, objective, origins)
	originsJSON, err := marshalOrigins(origins)
	if err != nil {
		return nil, err
	}
	model := taskModel{
		ID:               id,
		KnownInfo:        knownInfo,
		Objective:        objective,
		OriginsJSON:      originsJSON,
		InitialSessionID: newSessionID(),
		CreatedAt:        time.Now().UTC().Format(time.RFC3339Nano),
	}
	outcome := &SaveOutcome{}
	err = s.write(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		res, err := tx.NewInsert().Model(&model).On("CONFLICT (id) DO NOTHING").Exec(ctx)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		var existing taskModel
		if err := tx.NewSelect().Model(&existing).ColumnExpr("?TableAlias.*").Where("id = ?", id).Limit(1).Scan(ctx); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return errIDTaken // 插不进又读不到：ID 被他租户占用（TENANCY §2.4）
			}
			return err
		}
		existingOrigins, err := decodeOrigins(existing.OriginsJSON)
		if err != nil {
			return err
		}
		task, err := existing.toTask()
		if err != nil {
			return err
		}
		outcome.Task = task
		if affected > 0 {
			outcome.Created = true
			if scenario != nil {
				if err := putTaskScenarioTx(ctx, tx, id, scenario.Scenario, scenario.DoneCriteria, scenario.MaxRounds); err != nil {
					return err
				}
			}
			for _, fn := range onCreate {
				if err := fn(ctx, tx); err != nil {
					return err
				}
			}
			return nil
		}
		if canonicalKey(existing.KnownInfo, existing.Objective, existingOrigins) != want {
			outcome.Conflict = true
			return nil
		}
		outcome.Idempotent = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	return outcome, nil
}
