package webapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/chainreactors/cyber/agent/provider"
	aop "github.com/chainreactors/cyber/aop"
	types "github.com/chainreactors/cyber/core/types"
	"github.com/uptrace/bun"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// 任务活动流（B-A1）：只读聚合黑板 Oracle 事件、事实、候选、验证、复测、报告、研究会话模型最终文字回复与会话结束，
// 按 at 倒序（同时刻按 id 倒序）分页。不改任何已有表与接口。契约见 native/ACTIVITY.md。

const (
	activityDefaultLimit = 200
	activityMaxLimit     = 500
	activityTitleRunes   = 160
	activitySummaryRunes = 800

	activityLaneMain = "main"

	ActivityOracle       = "oracle"
	ActivityFact         = "fact"
	ActivityFinding      = "finding"
	ActivityVerification = "verification"
	ActivityRetest       = "retest"
	ActivityReport       = "report"
	ActivityReasoning    = "reasoning"
	ActivitySession      = "session"

	activityRunning    = "running" // 验证/复测未出结论、报告未生成草稿
	activityDrafted    = "drafted" // 报告已生成草稿（has_draft=true）
	activityCompleted  = "completed"
	activityError      = "error"
	activityInterrupt  = "interrupted"
	activitySevUnrated = "unrated"
)

var (
	activityKinds = []string{ActivityOracle, ActivityFact, ActivityFinding, ActivityVerification, ActivityRetest, ActivityReport, ActivityReasoning, ActivitySession}
	// 会话类型名（session 条目 title）。
	activitySessionTitles = map[string]string{"research": "研究会话", "subagent": "子 Agent 会话", "verification": "独立验证会话", "retest": "复测会话", "report": "报告会话"}

	activityMessageField   = activityEventField("message")
	activityTurnEndedField = activityEventField("turn_ended")
	activityStatusField    = activityEventField("status")
)

func activityEventField(name protoreflect.Name) protowire.Number {
	return protowire.Number((&aop.Event{}).ProtoReflect().Descriptor().Fields().ByName(name).Number())
}

// ActivityRefs 是条目关联的对象；无关联为空串 / 空数组。
type ActivityRefs struct {
	SessionID      string   `json:"session_id"`
	FindingID      string   `json:"finding_id"`
	FindingNumber  string   `json:"finding_number"`
	VerificationID string   `json:"verification_id"`
	RetestID       string   `json:"retest_id"`
	ReportID       string   `json:"report_id"`
	OracleID       string   `json:"oracle_id"`
	FactID         string   `json:"fact_id"`
	EvidenceIDs    []string `json:"evidence_ids"`
}

type ActivityItem struct {
	ID               string       `json:"id"`
	Kind             string       `json:"kind"`
	At               string       `json:"at"`
	EndedAt          *string      `json:"ended_at"`
	Lane             string       `json:"lane"`
	Status           string       `json:"status"`
	Title            string       `json:"title"`
	Summary          string       `json:"summary"`
	SummaryTruncated bool         `json:"summary_truncated"`
	Severity         string       `json:"severity"`
	OracleNumber     string       `json:"oracle_number"`
	Category         string       `json:"category"`
	Refs             ActivityRefs `json:"refs"`

	at time.Time
}

type ActivityCounts struct {
	Total              int            `json:"total"`
	ByKind             map[string]int `json:"by_kind"`
	ByLane             map[string]int `json:"by_lane"`
	FindingsBySeverity map[string]int `json:"findings_by_severity"`
}

// activityBuilder 收集条目；时间无法解析的来源行跳过（不进条目也不进计数）。
type activityBuilder struct {
	items []ActivityItem
}

func (b *activityBuilder) add(item ActivityItem, rawAt string, rawEnded string) {
	at, err := time.Parse(time.RFC3339Nano, rawAt)
	if err != nil {
		return
	}
	item.at = at.UTC()
	item.At = item.at.Format(time.RFC3339Nano)
	if rawEnded != "" {
		if ended, err := time.Parse(time.RFC3339Nano, rawEnded); err == nil {
			value := ended.UTC().Format(time.RFC3339Nano)
			item.EndedAt = &value
		}
	}
	if item.Lane == "" {
		item.Lane = activityLaneMain
	}
	if item.Refs.EvidenceIDs == nil {
		item.Refs.EvidenceIDs = []string{}
	}
	item.Title = capRunes(strings.TrimSpace(item.Title), activityTitleRunes)
	summary := strings.TrimSpace(item.Summary)
	if utf8.RuneCountInString(summary) > activitySummaryRunes {
		summary, item.SummaryTruncated = capRunes(summary, activitySummaryRunes), true
	}
	item.Summary = summary
	b.items = append(b.items, item)
}

// activityLess：at 倒序，同时刻 id 倒序（稳定、确定）。
func activityLess(a, b ActivityItem) bool {
	if !a.at.Equal(b.at) {
		return a.at.After(b.at)
	}
	return a.ID > b.ID
}

// activityAfter：item 是否排在游标 (at, id) 之后。
func activityAfter(item ActivityItem, at time.Time, id string) bool {
	return item.at.Before(at) || (item.at.Equal(at) && item.ID < id)
}

func activityCounts(items []ActivityItem, findingSeverity map[string]string) ActivityCounts {
	counts := ActivityCounts{Total: len(items), ByKind: map[string]int{}, ByLane: map[string]int{activityLaneMain: 0},
		FindingsBySeverity: map[string]int{SeverityCritical: 0, SeverityHigh: 0, SeverityMedium: 0, SeverityLow: 0, SeverityInfo: 0, activitySevUnrated: 0}}
	for _, kind := range activityKinds {
		counts.ByKind[kind] = 0
	}
	for _, category := range boardOracleCategory {
		counts.ByLane[category] = 0
	}
	for _, item := range items {
		counts.ByKind[item.Kind]++
		counts.ByLane[item.Lane]++
	}
	for _, severity := range findingSeverity {
		if severity == "" {
			severity = activitySevUnrated
		}
		counts.FindingsBySeverity[severity]++
	}
	return counts
}

// ---- 读取 ----

type activityRevision struct {
	ID          string `bun:"id"`
	FindingID   string `bun:"finding_id"`
	Number      int64  `bun:"number"`
	Title       string `bun:"title"`
	PayloadJSON string `bun:"payload_json"`
}

type activityPinned struct {
	ID, FindingID, SourceRevisionID, SessionID, CreatedAt string
	resultAt, resultJSON                                  string
	hasResult                                             bool
}

// taskActivity 在一个只读事务里读取任务全部活动，返回已排序条目与计数。
func (s *taskStore) taskActivity(ctx context.Context, taskID string) ([]ActivityItem, ActivityCounts, error) {
	builder := &activityBuilder{}
	findingSeverity := map[string]string{}
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		oracles, err := activityOracles(ctx, db, taskID, builder)
		if err != nil {
			return err
		}
		if err := activityFacts(ctx, db, taskID, builder); err != nil {
			return err
		}
		pins, err := activityFindings(ctx, db, taskID, builder, findingSeverity)
		if err != nil {
			return err
		}
		if err := activityReports(ctx, db, taskID, builder); err != nil {
			return err
		}
		return activitySessions(ctx, db, taskID, oracles, pins, builder)
	})
	if err != nil {
		return nil, ActivityCounts{}, err
	}
	sort.Slice(builder.items, func(i, j int) bool { return activityLess(builder.items[i], builder.items[j]) })
	return builder.items, activityCounts(builder.items, findingSeverity), nil
}

func activityOracles(ctx context.Context, db bun.IDB, taskID string, b *activityBuilder) (map[string]boardOracleModel, error) {
	var oracles []boardOracleModel
	if err := db.NewSelect().Model(&oracles).Where("task_id = ?", taskID).Scan(ctx); err != nil {
		return nil, err
	}
	byID := make(map[string]boardOracleModel, len(oracles))
	for _, oracle := range oracles {
		byID[oracle.ID] = oracle
	}
	var events []boardOracleEventModel
	if err := db.NewSelect().Model(&events).Where("task_id = ?", taskID).OrderExpr(`at COLLATE "C" ASC, id COLLATE "C" ASC`).Scan(ctx); err != nil {
		return nil, err
	}
	last := map[string]int{}
	for index, event := range events {
		last[event.OracleID] = index
	}
	findingNumbers, err := activityFindingNumbers(ctx, db, taskID)
	if err != nil {
		return nil, err
	}
	seq := map[string]int{}
	for index, event := range events {
		oracle, ok := byID[event.OracleID]
		if !ok {
			continue
		}
		seq[oracle.ID]++
		item := ActivityItem{ID: "oracle:" + oracle.ID + ":" + strconv.Itoa(seq[oracle.ID]), Kind: ActivityOracle, Lane: oracle.Category, Status: event.ToStatus,
			Title: oracle.Question, Summary: event.Summary, OracleNumber: oracleNumber(oracle.Number), Category: oracle.Category,
			Refs: ActivityRefs{SessionID: event.SessionID, OracleID: oracle.ID}}
		// 产生当前结论的那次完成事件：summary 用完整 result_summary，并带结论证据与关联候选。
		concluded := event.ToStatus == oracleHolds || event.ToStatus == oracleRefuted || event.ToStatus == oracleBlocked
		if concluded && last[oracle.ID] == index && oracle.Status == event.ToStatus {
			if oracle.ResultSummary != "" {
				item.Summary = oracle.ResultSummary
			}
			item.Refs.EvidenceIDs = decodeStrings(oracle.EvidenceIDsJSON)
			if oracle.FindingID != "" {
				item.Refs.FindingID, item.Refs.FindingNumber = oracle.FindingID, findingNumbers[oracle.FindingID]
			}
		}
		b.add(item, event.At, "")
	}
	return byID, nil
}

func activityFindingNumbers(ctx context.Context, db bun.IDB, taskID string) (map[string]string, error) {
	var rows []struct {
		ID     string `bun:"id"`
		Number int64  `bun:"number"`
	}
	if err := db.NewSelect().Model((*findingModel)(nil)).Column("id", "number").Where("task_id = ?", taskID).Scan(ctx, &rows); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, row := range rows {
		out[row.ID] = findingNumber(row.Number)
	}
	return out, nil
}

func activityFacts(ctx context.Context, db bun.IDB, taskID string, b *activityBuilder) error {
	var facts []boardFactModel
	if err := db.NewSelect().Model(&facts).Where("task_id = ?", taskID).Scan(ctx); err != nil {
		return err
	}
	for _, fact := range facts {
		refs := ActivityRefs{SessionID: fact.SessionID, FactID: fact.ID, EvidenceIDs: decodeStrings(fact.EvidenceIDsJSON)}
		b.add(ActivityItem{ID: "fact:" + fact.ID, Kind: ActivityFact, Status: fact.Confidence, Title: fact.Subject, Summary: fact.Statement, Refs: refs}, fact.CreatedAt, "")
		if fact.Status == factRetracted {
			b.add(ActivityItem{ID: "fact:" + fact.ID + ":retracted", Kind: ActivityFact, Status: factRetracted, Title: fact.Subject, Summary: fact.Statement, Refs: refs}, fact.UpdatedAt, "")
		}
	}
	return nil
}

func evidenceIDsOf(snapshots []FindingEvidenceSnapshot) []string {
	ids := make([]string, 0, len(snapshots))
	for _, snapshot := range snapshots {
		ids = append(ids, snapshot.EvidenceID)
	}
	return ids
}

// activityPinnedRows 读取验证或复测固定记录及其不可变结果。
func activityPinnedRows(ctx context.Context, db bun.IDB, table, resultTable, resultKey, taskID string) ([]activityPinned, error) {
	var out []activityPinned
	query := `SELECT p.id, p.finding_id, p.source_revision_id, p.session_id, p.created_at, r.created_at, r.payload_json FROM ` + table + ` AS p LEFT JOIN ` +
		resultTable + ` AS r ON r.` + resultKey + ` = p.id WHERE p.task_id = ?`
	err := scanRows(db.QueryContext(ctx, query, taskID))(func(rows *sql.Rows) error {
		var row activityPinned
		var resultAt, resultJSON sql.NullString
		if err := rows.Scan(&row.ID, &row.FindingID, &row.SourceRevisionID, &row.SessionID, &row.CreatedAt, &resultAt, &resultJSON); err != nil {
			return err
		}
		row.resultAt, row.resultJSON, row.hasResult = resultAt.String, resultJSON.String, resultJSON.Valid
		out = append(out, row)
		return nil
	})
	return out, err
}

// activityPins 是会话到验证/复测/报告记录的映射，供 session 条目补 refs。
type activityPins struct {
	verifications map[string]activityPinned
	retests       map[string]activityPinned
	findings      map[string]string // finding_id → WSC 编号
}

func activityFindings(ctx context.Context, db bun.IDB, taskID string, b *activityBuilder, severity map[string]string) (*activityPins, error) {
	var findings []findingModel
	if err := db.NewSelect().Model(&findings).Where("task_id = ?", taskID).Scan(ctx); err != nil {
		return nil, err
	}
	verifications, err := activityPinnedRows(ctx, db, "webapi_verifications", "webapi_verification_results", "verification_id", taskID)
	if err != nil {
		return nil, err
	}
	retests, err := activityPinnedRows(ctx, db, "webapi_retests", "webapi_retest_results", "retest_id", taskID)
	if err != nil {
		return nil, err
	}
	revisionIDs := make([]string, 0, len(findings)+len(verifications)+len(retests))
	for _, finding := range findings {
		revisionIDs = append(revisionIDs, finding.CurrentRevisionID)
	}
	for _, pin := range append(append([]activityPinned{}, verifications...), retests...) {
		revisionIDs = append(revisionIDs, pin.SourceRevisionID)
	}
	revisions := map[string]activityRevision{}
	if len(revisionIDs) > 0 {
		var rows []activityRevision
		if err := db.NewSelect().Model((*findingRevisionModel)(nil)).Column("id", "finding_id", "number", "title", "payload_json").
			Where("task_id = ? AND id IN (?)", taskID, bun.In(revisionIDs)).Scan(ctx, &rows); err != nil {
			return nil, err
		}
		for _, row := range rows {
			revisions[row.ID] = row
		}
	}
	pins := &activityPins{verifications: map[string]activityPinned{}, retests: map[string]activityPinned{}, findings: map[string]string{}}
	for _, finding := range findings {
		pins.findings[finding.ID] = findingNumber(finding.Number)
	}

	// 候选建议等级：最新一条带建议等级的 supported 验证给出的 AI 建议等级（与漏洞 K1 同口径）；无为 ""。
	type suggestion struct {
		at       time.Time
		key      string
		severity string
	}
	latest := map[string]suggestion{}
	for _, pin := range verifications {
		pins.verifications[pin.SessionID] = pin
		item := ActivityItem{ID: "verification:" + pin.ID, Kind: ActivityVerification, Status: activityRunning, Title: revisions[pin.SourceRevisionID].Title,
			Refs: ActivityRefs{SessionID: pin.SessionID, FindingID: pin.FindingID, FindingNumber: pins.findings[pin.FindingID], VerificationID: pin.ID}}
		ended := ""
		if pin.hasResult {
			var stored storedVerificationResult
			if err := json.Unmarshal([]byte(pin.resultJSON), &stored); err != nil {
				return nil, err
			}
			payload := stored.Payload
			item.Status, item.Summary, item.Refs.EvidenceIDs, ended = payload.Verdict, payload.Summary, evidenceIDsOf(stored.Evidence), pin.resultAt
			if payload.Verdict == "supported" && triageSeveritySet[payload.SuggestedSeverity] {
				item.Severity = payload.SuggestedSeverity
				at := parseAt(pin.resultAt)
				if current, ok := latest[pin.FindingID]; !ok || laterThan(at, pin.ID, current.at, current.key) {
					latest[pin.FindingID] = suggestion{at: at, key: pin.ID, severity: payload.SuggestedSeverity}
				}
			}
		}
		b.add(item, pin.CreatedAt, ended)
	}
	for _, pin := range retests {
		pins.retests[pin.SessionID] = pin
		item := ActivityItem{ID: "retest:" + pin.ID, Kind: ActivityRetest, Status: activityRunning, Title: revisions[pin.SourceRevisionID].Title,
			Refs: ActivityRefs{SessionID: pin.SessionID, FindingID: pin.FindingID, FindingNumber: pins.findings[pin.FindingID], RetestID: pin.ID}}
		ended := ""
		if pin.hasResult {
			var stored storedRetestResult
			if err := json.Unmarshal([]byte(pin.resultJSON), &stored); err != nil {
				return nil, err
			}
			item.Status, item.Summary, item.Refs.EvidenceIDs, ended = stored.Payload.Conclusion, stored.Payload.Summary, evidenceIDsOf(stored.Evidence), pin.resultAt
		}
		b.add(item, pin.CreatedAt, ended)
	}
	for _, finding := range findings {
		item := ActivityItem{ID: "finding:" + finding.ID, Kind: ActivityFinding, Status: finding.Status, Severity: latest[finding.ID].severity,
			Refs: ActivityRefs{FindingID: finding.ID, FindingNumber: pins.findings[finding.ID]}}
		severity[finding.ID] = item.Severity
		if revision, ok := revisions[finding.CurrentRevisionID]; ok {
			var payload storedFindingPayload
			if err := json.Unmarshal([]byte(revision.PayloadJSON), &payload); err != nil {
				return nil, err
			}
			item.Title, item.Summary, item.Refs.EvidenceIDs = revision.Title, payload.Content.Description, evidenceIDsOf(payload.Evidence)
		}
		b.add(item, finding.CreatedAt, "")
	}
	return pins, nil
}

// reportOverviewLead 取概述首段（首个非空段落）。
func reportOverviewLead(overview string) string {
	for _, paragraph := range strings.Split(strings.ReplaceAll(overview, "\r\n", "\n"), "\n\n") {
		if paragraph = strings.TrimSpace(paragraph); paragraph != "" {
			return paragraph
		}
	}
	return ""
}

func activityReports(ctx context.Context, db bun.IDB, taskID string, b *activityBuilder) error {
	var reports []reportModel
	if err := db.NewSelect().Model(&reports).Where("task_id = ?", taskID).Scan(ctx); err != nil {
		return err
	}
	if len(reports) == 0 {
		return nil
	}
	ids := make([]string, 0, len(reports))
	for _, report := range reports {
		ids = append(ids, report.ID)
	}
	var drafts []reportDraftModel
	if err := db.NewSelect().Model(&drafts).Where("report_id IN (?)", bun.In(ids)).Scan(ctx); err != nil {
		return err
	}
	byReport := make(map[string]reportDraftModel, len(drafts))
	for _, draft := range drafts {
		byReport[draft.ReportID] = draft
	}
	for _, report := range reports {
		item := ActivityItem{ID: "report:" + report.ID, Kind: ActivityReport, Status: activityRunning, Refs: ActivityRefs{SessionID: report.SessionID, ReportID: report.ID}}
		ended := ""
		if draft, ok := byReport[report.ID]; ok {
			var stored storedReportDraft
			if err := json.Unmarshal([]byte(draft.PayloadJSON), &stored); err != nil {
				return err
			}
			item.Status, item.Title, item.Summary, ended = activityDrafted, stored.Payload.Title, reportOverviewLead(stored.Payload.Overview), draft.CreatedAt
		}
		b.add(item, report.CreatedAt, ended)
	}
	return nil
}

// ---- 会话：子 Agent 结束（登记表）+ Hub 持久化会话事件（研究模型最终文字回复、各会话轮次结束） ----

func activitySessions(ctx context.Context, db bun.IDB, taskID string, oracles map[string]boardOracleModel, pins *activityPins, b *activityBuilder) error {
	var subsessions []taskSubsessionModel
	if err := db.NewSelect().Model(&subsessions).Where("task_id = ? AND status = ?", taskID, subsessionEnded).Scan(ctx); err != nil {
		return err
	}
	for _, sub := range subsessions {
		if !sub.EndedAt.Valid {
			continue
		}
		item := ActivityItem{ID: "session:" + sub.SessionID, Kind: ActivitySession, Status: sub.StopReason, Title: activitySessionTitles["subagent"], Summary: sub.Error,
			Refs: ActivityRefs{SessionID: sub.SessionID, OracleID: sub.OracleID}}
		if oracle, ok := oracles[sub.OracleID]; ok {
			item.Lane, item.Category, item.OracleNumber = oracle.Category, oracle.Category, oracleNumber(oracle.Number)
		}
		b.add(item, sub.EndedAt.String, "")
	}

	// 会话→任务映射与用量口径一致（usageSessionsTx）；子 Agent 会话 Hub 不持久化事件，跳过。
	sessions, _, err := usageSessionsTx(ctx, db, []string{taskID})
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(sessions))
	for id, ref := range sessions {
		if ref.role != "subagent" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	reports := map[string]string{}
	for session, ref := range sessions {
		if ref.role == "report" {
			reports[session] = ref.reportID
		}
	}
	scan := &activitySessionScan{b: b, sessions: sessions, pins: pins, reports: reports}
	err = inChunks(ids, func(placeholders string, args []any) error {
		return scanRows(db.QueryContext(ctx, `SELECT session_id, turn_id, created_at, event_proto FROM chat_aop_events WHERE session_id IN (`+placeholders+`) ORDER BY session_id, cursor`, args...))(func(rows *sql.Rows) error {
			var session, turn, rawAt string
			var raw []byte
			if err := rows.Scan(&session, &turn, &rawAt, &raw); err != nil {
				return err
			}
			scan.observe(session, turn, rawAt, raw)
			return nil
		})
	})
	scan.finishSession()
	return err
}

// activityTurn 是一个 turn 内的扫描状态。Goal 模式（持续探索）多轮共用一个 turn_id，以持久化的 eval_end 状态分轮。
type activityTurn struct {
	order      int
	ended      bool
	round      int
	lastText   string // 本轮最近一条 assistant 消息的文字部分（不含思维链、工具调用参数与结果）
	lastTextAt string
}

type activitySessionScan struct {
	b        *activityBuilder
	sessions map[string]usageSessionRef
	pins     *activityPins
	reports  map[string]string

	session string
	turns   map[string]*activityTurn
	order   int
}

type activityPayload struct {
	message   *aop.Message
	turnEnded *aop.TurnEnded
	status    *aop.Status
}

// decodeActivityEvent 只扫描顶层字段，按需反序列化 Message / TurnEnded / Status（工具结果等其它负载只跳过）。
func decodeActivityEvent(raw []byte) (activityPayload, bool) {
	var out activityPayload
	for len(raw) > 0 {
		number, kind, n := protowire.ConsumeTag(raw)
		if n < 0 {
			return out, false
		}
		raw = raw[n:]
		if kind == protowire.BytesType && (number == activityMessageField || number == activityTurnEndedField || number == activityStatusField) {
			value, m := protowire.ConsumeBytes(raw)
			if m < 0 {
				return out, false
			}
			var target proto.Message
			switch number {
			case activityMessageField:
				out.message = &aop.Message{}
				target = out.message
			case activityTurnEndedField:
				out.turnEnded = &aop.TurnEnded{}
				target = out.turnEnded
			default:
				out.status = &aop.Status{}
				target = out.status
			}
			return out, proto.Unmarshal(value, target) == nil
		}
		m := protowire.ConsumeFieldValue(number, kind, raw)
		if m < 0 {
			return out, false
		}
		raw = raw[m:]
	}
	return out, true
}

func (s *activitySessionScan) observe(session, turnID, rawAt string, raw []byte) {
	if session != s.session {
		s.finishSession()
		s.session, s.turns, s.order = session, map[string]*activityTurn{}, 0
	}
	if turnID == "" {
		return
	}
	turn := s.turns[turnID]
	if turn == nil {
		s.order++
		turn = &activityTurn{order: s.order, round: 1}
		s.turns[turnID] = turn
	}
	payload, ok := decodeActivityEvent(raw)
	if !ok || turn.ended {
		return
	}
	research := s.sessions[session].role == "research"
	switch {
	case payload.message != nil && payload.message.GetRole() == "assistant":
		if research {
			turn.lastText, turn.lastTextAt = strings.TrimSpace(provider.MessageText(payload.message)), rawAt
		}
	case payload.status != nil && payload.status.GetState() == types.EvalStateEnd:
		if research {
			s.flushReasoning(turnID, turn, activityCompleted)
		}
	case payload.turnEnded != nil:
		turn.ended = true
		stop := payload.turnEnded.GetStopReason()
		if research {
			s.flushReasoning(turnID, turn, reasoningStatus(stop))
		}
		s.addSessionEnd(turnID, stop, payload.turnEnded.GetError().GetMessage(), rawAt)
	}
}

// finishSession：未写 TurnEnded 但之后已有新 turn 的旧 turn 视为中断；最后一个仍未结束的 turn 尚无最终回复，不出条目。
func (s *activitySessionScan) finishSession() {
	if s.session == "" || s.sessions[s.session].role != "research" {
		return
	}
	for turnID, turn := range s.turns {
		if !turn.ended && turn.order < s.order {
			s.flushReasoning(turnID, turn, activityInterrupt)
		}
	}
}

func reasoningStatus(stop string) string {
	switch stop {
	case "completed", "terminated", "stopped":
		return activityCompleted
	case "error":
		return activityError
	default:
		return activityInterrupt
	}
}

func (s *activitySessionScan) flushReasoning(turnID string, turn *activityTurn, status string) {
	text, at := turn.lastText, turn.lastTextAt
	turn.lastText, turn.lastTextAt = "", ""
	round := turn.round
	turn.round++
	if text == "" {
		return
	}
	title := text
	if line, _, ok := strings.Cut(text, "\n"); ok {
		title = line
	}
	s.b.add(ActivityItem{ID: "reasoning:" + s.session + ":" + turnID + ":" + strconv.Itoa(round), Kind: ActivityReasoning, Status: status, Title: title, Summary: text,
		Refs: ActivityRefs{SessionID: s.session}}, at, "")
}

func (s *activitySessionScan) addSessionEnd(turnID, stop, errText, rawAt string) {
	ref := s.sessions[s.session]
	item := ActivityItem{ID: "session:" + s.session + ":" + turnID, Kind: ActivitySession, Status: stop, Title: activitySessionTitles[ref.role], Summary: errText,
		Refs: ActivityRefs{SessionID: s.session}}
	switch ref.role {
	case "verification":
		pin := s.pins.verifications[s.session]
		item.Refs.VerificationID, item.Refs.FindingID, item.Refs.FindingNumber = pin.ID, pin.FindingID, s.pins.findings[pin.FindingID]
	case "retest":
		pin := s.pins.retests[s.session]
		item.Refs.RetestID, item.Refs.FindingID, item.Refs.FindingNumber = pin.ID, pin.FindingID, s.pins.findings[pin.FindingID]
	case "report":
		item.Refs.ReportID = s.reports[s.session]
	}
	s.b.add(item, rawAt, "")
}

// ---- HTTP ----

// handleTaskActivity: GET /api/webapi/tasks/{id}/activity?limit=&cursor=
func (c *Capability) handleTaskActivity(w http.ResponseWriter, r *http.Request) {
	taskID, err := taskIDFromPath(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	query := r.URL.Query()
	limit := activityDefaultLimit
	if raw := query.Get("limit"); raw != "" {
		value, convErr := strconv.Atoi(raw)
		if convErr != nil || value < 1 || value > activityMaxLimit {
			writeError(w, http.StatusBadRequest, "limit须为1至"+strconv.Itoa(activityMaxLimit))
			return
		}
		limit = value
	}
	afterAt, afterID, hasCursor, err := decodeKeyCursor(query.Get("cursor"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	task, err := c.store.Get(r.Context(), taskID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取任务失败")
		return
	}
	if task == nil {
		writeError(w, http.StatusNotFound, "任务不存在")
		return
	}
	items, counts, err := c.store.taskActivity(r.Context(), taskID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取任务活动失败")
		return
	}
	if hasCursor {
		start := sort.Search(len(items), func(i int) bool { return activityAfter(items[i], afterAt, afterID) })
		items = items[start:]
	}
	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}
	if items == nil {
		items = []ActivityItem{} // 空任务返回空数组而不是 null，前端无需兜底。
	}
	var next any
	if hasMore {
		last := items[len(items)-1]
		next = encodeKeyCursor(last.At, last.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"task_id": taskID, "items": items, "has_more": hasMore, "next_cursor": next, "counts": counts})
}
