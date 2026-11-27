package webapi

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	aop "github.com/chainreactors/cyber/aop"
	"github.com/chainreactors/cyber/aop/traffic"
	"github.com/chainreactors/cyber/core/operation"
	toolhooks "github.com/chainreactors/cyber/core/tool/hooks"
	"github.com/uptrace/bun"
	"google.golang.org/protobuf/proto"
)

// 证据引用（B-R4）：事实、候选、验证/复测结果除 webapi_http 的 evidence_id（we_…）外，也可引用同任务
// 终端/浏览器/爬虫出口记录（webapi_egress_flows，wx_…）。只读引用：不重放、不改变授权检查。
// 条件：同任务、decision=allowed 且 sent=true（拿到了响应或建立了隧道）。证据快照带 source_kind 区分。

const (
	evidenceSourceRequest = "request" // webapi_requests（webapi_http / 重放 / 越权对比）
	evidenceSourceEgress  = "egress"  // webapi_egress_flows（终端 terminal / 浏览器 browser / 爬虫 katana）

	egressRecordPrefix = "wx_"

	// egressEvidenceNote 是出口记录作证据时的固定说明（与出口详情 capture.note 同义）。
	egressEvidenceNote = "出口代理观察到的流量；正文只保存前 4096 字节"
)

func isEgressRecordID(id string) bool { return strings.HasPrefix(id, egressRecordPrefix) }

// evidenceReferenceHint 是工具描述与报错共用的引用说明。
const evidenceReferenceHint = "引用本任务 webapi_http 的 evidence_id 或终端/浏览器出口记录 ID（wx_…）"

// egressEvidenceUsable：可作证据的出口记录（已放行且确已发送）。
func egressEvidenceUsable(model *egressFlowModel) bool {
	return model != nil && model.Decision == egressAllowed && model.Sent.Valid && model.Sent.Bool
}

// egressResponsePreview 取出口记录 Flow 里已保存的响应正文预览（上游只保留前 4096 字节）：UTF-8 文本原样，
// 否则按声明字符集转码，仍不行则 base64:。
func egressResponsePreview(flowPB []byte) string {
	var flow traffic.Flow
	if len(flowPB) == 0 || proto.Unmarshal(flowPB, &flow) != nil || flow.GetResponse() == nil {
		return ""
	}
	body := flow.GetResponse().GetBody()
	if len(body) == 0 {
		return ""
	}
	contentType := ""
	for _, header := range flow.GetResponse().GetHeaders() {
		if strings.EqualFold(header.GetName(), "Content-Type") {
			contentType = header.GetValue()
			break
		}
	}
	preview, _, _ := responsePreviewCharset(body, contentType, true)
	return string(preview)
}

// snapshotEgressEvidence 是出口记录被引用时点的快照（不复制 Flow 原件，只带 ≤4096 字节的已保存预览）。
func snapshotEgressEvidence(model egressFlowModel, relation string) FindingEvidenceSnapshot {
	snapshot := FindingEvidenceSnapshot{
		EvidenceID: model.ID, Relation: relation, SessionID: model.SessionID, TurnID: model.TurnID, CallID: model.CallID,
		Method: model.Method, URL: model.URL, Status: model.Decision, Reason: model.Error, Sent: nullableBool(model.Sent),
		PreviewTruncated: model.PreviewTruncated, CaptureTruncated: model.PreviewTruncated, CreatedAt: model.CreatedAt, CompletedAt: model.CompletedAt.String,
		SourceKind: evidenceSourceEgress, EgressTool: model.Tool, EgressPreview: egressResponsePreview(model.FlowPB), Note: egressEvidenceNote,
	}
	if model.HTTPStatus.Valid {
		status := model.HTTPStatus.Int64
		snapshot.HTTPStatus = &status
	}
	if len(model.FlowPB) > 0 {
		sum := sha256.Sum256(model.FlowPB)
		snapshot.FlowSHA256 = "sha256:" + hex.EncodeToString(sum[:])
	}
	return snapshot
}

// referencedEvidence 是一条已核对的证据引用：请求证据（request）或出口记录（egress）二者之一。
type referencedEvidence struct {
	request *requestModel
	egress  *egressFlowModel
}

func (r referencedEvidence) snapshot(relation string) FindingEvidenceSnapshot {
	if r.egress != nil {
		return snapshotEgressEvidence(*r.egress, relation)
	}
	return snapshotFindingEvidence(*r.request, relation)
}

// egressEvidenceByID 读同任务出口记录（含 flow_pb）；不存在返回 nil。
func egressEvidenceByID(ctx context.Context, db bun.IDB, taskID, id string) (*egressFlowModel, error) {
	var model egressFlowModel
	err := db.NewSelect().Model(&model).Where("task_id = ? AND id = ?", taskID, id).Limit(1).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &model, nil
}

// egressEvidenceProblem 返回出口记录不能作为证据的原因（空串表示可用）。
func egressEvidenceProblem(model *egressFlowModel) string {
	switch {
	case model == nil:
		return "不是本任务的证据或出口记录（" + evidenceReferenceHint + "）"
	case model.Decision != egressAllowed:
		return "是被拒绝的出口记录（未发送），不能作为证据"
	case !model.Sent.Valid || !model.Sent.Bool:
		return "出口记录未确认发送（代理阶段失败或结果未知），不能作为证据"
	}
	return ""
}

// ---- 终端工具结果附出口记录 ID ----

const maxEgressRecordsInResult = 20

// egressRecordsLine 读本次调用（session/turn/call）产生的出口记录，格式化为工具结果末尾的一行；无记录返回空串。
func (s *taskStore) egressRecordsLine(ctx context.Context, inv operation.Invocation) (string, error) {
	if inv.SessionID == "" || inv.CallID == "" {
		return "", nil
	}
	var models []egressFlowModel
	var total int
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		where := "session_id = ? AND turn_id = ? AND call_id = ?"
		count, err := db.NewSelect().Model((*egressFlowModel)(nil)).Where(where, inv.SessionID, inv.TurnID, inv.CallID).Count(ctx)
		if err != nil || count == 0 {
			return err
		}
		total = int(count)
		return db.NewSelect().Model(&models).Column("id", "method", "url", "decision", "sent", "http_status").
			Where(where, inv.SessionID, inv.TurnID, inv.CallID).
			OrderExpr(`created_at COLLATE "C" ASC, id COLLATE "C" ASC`).Limit(maxEgressRecordsInResult).Scan(ctx)
	})
	if err != nil || len(models) == 0 {
		return "", err
	}
	parts := make([]string, 0, len(models))
	for _, model := range models {
		outcome := "无响应"
		switch {
		case model.Decision != egressAllowed:
			outcome = "denied"
		case model.HTTPStatus.Valid:
			outcome = fmt.Sprint(model.HTTPStatus.Int64)
		case model.Sent.Valid && model.Sent.Bool:
			outcome = "sent"
		case model.Sent.Valid:
			outcome = "未发送"
		}
		parts = append(parts, fmt.Sprintf("%s(%s %s %s)", model.ID, model.Method, outcome, clipRunes(model.URL, 200)))
	}
	line := "egress_records: " + strings.Join(parts, ", ")
	if total > len(models) {
		line += fmt.Sprintf(", …（共 %d 条，只列前 %d 条）", total, len(models))
	}
	return line, nil
}

// egressToolLabel 是出口记录来源工具的展示名（terminal|browser|katana）。
func egressToolLabel(tool string) string {
	switch tool {
	case egressToolName:
		return "terminal 终端"
	case "browser":
		return "browser 浏览器"
	case "katana":
		return "katana 爬虫"
	}
	return tool
}

func clipRunes(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit]) + "…"
}

// appendEgressRecords 是 tool.after 处理：bash 调用产生了出口记录时，在结果末尾附一行 egress_records。
// 读库失败只跳过（不影响原结果）。
func (s *taskStore) appendEgressRecords(ctx context.Context, event toolhooks.ResultEvent) (struct{}, error) {
	if event.Call.GetName() != "bash" || event.Result == nil {
		return struct{}{}, nil
	}
	line, err := s.egressRecordsLine(context.WithoutCancel(ctx), operation.InvocationFromContext(ctx))
	if err != nil || line == "" {
		return struct{}{}, nil
	}
	appendResultLine(event.Result, line)
	return struct{}{}, nil
}

// appendResultLine 在结果最后一个文本块后追加一行（没有文本块则新增一块）。
func appendResultLine(result *aop.ToolResult, line string) {
	for index := len(result.Output) - 1; index >= 0; index-- {
		if text := result.Output[index].GetText(); text != nil {
			if text.Text != "" && !strings.HasSuffix(text.Text, "\n") {
				text.Text += "\n"
			}
			text.Text += line
			return
		}
	}
	result.Output = append(result.Output, aop.Text(line))
}

// MarshalJSON：旧快照没有 source_kind，读出时补 request（新写入的快照总带该字段）。
func (s FindingEvidenceSnapshot) MarshalJSON() ([]byte, error) {
	type plain FindingEvidenceSnapshot
	if s.SourceKind == "" {
		s.SourceKind = evidenceSourceRequest
	}
	return json.Marshal(plain(s))
}
