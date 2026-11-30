package webapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"sync"
	"time"

	agenthooks "github.com/chainreactors/cyber/agent/hooks"
	"github.com/uptrace/bun"
)

// 候选自动验证（R-AV，契约 native/VERIFICATION.md「候选自动验证」）：
// 研究一轮结束（含 Goal 结束）后，按任务串行把尚无同修订判读的候选逐个走与人工验证完全相同的
// 服务端启动路径（同一 saveVerification、同一首条消息、同一 startPinnedSession）；同时最多 1 个自动验证。
// 失败/中断只记一次（webapi_auto_verify_runs），不自动重试；人工仍可再发起点验证。
//
// 触发钩子：agenthooks.RunEnd（每个 Agent Run 结束，含研究会话的每个 Goal 轮次与验证会话）唤醒队列；
// 候选保存后也唤醒一次（研究空闲才会真正开始）。此外有周期检查，覆盖 Hub 重启等错过唤醒的情况。

const (
	autoVerifyInterval = 15 * time.Second
	// autoVerifyRekickDelay：RunEnd 后再次唤醒的延迟（等原生轮次收尾、节点释放）。
	autoVerifyRekickDelay = 2 * time.Second
	// autoVerifyInterruptedAfter：started 行对应会话已不在运行、且没有判读、也没有 TurnEnded 时，
	// 超过该时间按“中断”收尾（RunTurn 已持久化用户消息但派发被进程退出打断）。
	autoVerifyInterruptedAfter = 2 * time.Minute

	autoVerifyStarted   = "started"
	autoVerifyCompleted = "completed"
	autoVerifyFailed    = "failed"
	autoVerifyCanceled  = "canceled"
	// autoVerifyPending 只出现在候选视图，不在表里。
	autoVerifyPending = "pending"
)

// autoVerifyVerificationNamespace 是确定性验证 ID 的 UUIDv5 命名空间（固定随机值）。
var autoVerifyVerificationNamespace = [16]byte{0x9e, 0x51, 0x6b, 0x2f, 0x3c, 0x04, 0x4d, 0x71, 0xa8, 0x2e, 0x77, 0x1b, 0x5f, 0x60, 0xc3, 0x92}

// autoVerificationID = UUIDv5(命名空间, task_id, finding_id, revision_id)：同一候选修订只对应一个自动验证，
// 重复发起/重启续跑按同 ID 幂等。
func autoVerificationID(taskID, findingID, revisionID string) string {
	return namespacedUUID(autoVerifyVerificationNamespace, "autoverify", taskID, findingID, revisionID)
}

type taskAutoVerifyModel struct {
	bun.BaseModel `bun:"table:webapi_task_auto_verify,alias:task_auto_verify"`

	TaskID    string `bun:"task_id,pk"`
	Enabled   bool   `bun:"enabled,notnull"`
	UpdatedAt string `bun:"updated_at,notnull"`
}

type autoVerifyRunModel struct {
	bun.BaseModel `bun:"table:webapi_auto_verify_runs,alias:auto_verify_run"`

	ID                string `bun:"id,pk"`
	TaskID            string `bun:"task_id,notnull"`
	FindingID         string `bun:"finding_id,notnull"`
	FindingRevisionID string `bun:"finding_revision_id,notnull"`
	Status            string `bun:"status,notnull"`
	VerificationID    string `bun:"verification_id,notnull"`
	ErrorKind         string `bun:"error_kind,notnull"`
	StartedAt         string `bun:"started_at,notnull"`
	EndedAt           string `bun:"ended_at,notnull"`
	// TenantID 只读（scanonly）：后台跨租户收尾时带出记录租户（TENANCY §5）；写入由继承触发器填。
	TenantID string `bun:"tenant_id,scanonly"`
	// OwnerUserID 只读（scanonly）：继承自任务＝任务所有者（TENANCY §15）。
	OwnerUserID string `bun:"owner_user_id,scanonly"`
}

// FindingAutoVerify 是候选视图里的自动验证状态（只读派生）。
type FindingAutoVerify struct {
	Enabled        bool   `json:"enabled"`
	State          string `json:"state"` // pending|started|completed|failed|canceled|none
	ErrorKind      string `json:"error_kind,omitempty"`
	RunID          string `json:"run_id,omitempty"`
	VerificationID string `json:"verification_id,omitempty"`
	StartedAt      string `json:"started_at,omitempty"`
	EndedAt        string `json:"ended_at,omitempty"`
}

// ---- 存储 ----

// taskAutoVerifyEnabled：无行＝默认开。
func (s *taskStore) taskAutoVerifyEnabled(ctx context.Context, taskID string) (bool, error) {
	model, err := readOptional[taskAutoVerifyModel](ctx, s, "task_id = ?", taskID)
	if err != nil || model == nil {
		return true, err
	}
	return model.Enabled, nil
}

func (s *taskStore) putTaskAutoVerify(ctx context.Context, taskID string, enabled bool, at string) error {
	return s.write(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewInsert().Model(&taskAutoVerifyModel{TaskID: taskID, Enabled: enabled, UpdatedAt: at}).
			On("CONFLICT (task_id) DO UPDATE").Set("enabled = EXCLUDED.enabled").Set("updated_at = EXCLUDED.updated_at").Exec(ctx)
		return err
	})
}

// taskArchived：任务研究会话（初始会话）在原生 chat_sessions 里 archived 为真；会话行不存在视为未归档。
func (s *taskStore) taskArchived(ctx context.Context, taskID string) (bool, error) {
	var archived bool
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewRaw(`SELECT COALESCE((SELECT cs.archived FROM chat_sessions cs JOIN webapi_tasks t ON t.initial_session_id = cs.id WHERE t.id = ?), false)`, taskID).Scan(ctx, &archived)
	})
	return archived, err
}

func (s *taskStore) latestAutoVerifyRun(ctx context.Context, taskID, findingID string) (*autoVerifyRunModel, error) {
	var model autoVerifyRunModel
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewSelect().Model(&model).Where("task_id = ? AND finding_id = ?", taskID, findingID).
			OrderExpr("started_at DESC, id DESC").Limit(1).Scan(ctx)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &model, nil
}

func (s *taskStore) startedAutoVerifyRun(ctx context.Context, taskID string) (*autoVerifyRunModel, error) {
	var model autoVerifyRunModel
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewSelect().Model(&model).Where("task_id = ? AND status = ?", taskID, autoVerifyStarted).
			OrderExpr("started_at ASC, id ASC").Limit(1).Scan(ctx)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &model, nil
}

// startedAutoVerifyRuns 返回进行中的尝试（带租户）。后台以 system("") 扫描全部租户；归档租户的照样收尾
// （收尾只写本行终态，不发起新会话）。
func (s *taskStore) startedAutoVerifyRuns(ctx context.Context) ([]autoVerifyRunModel, error) {
	out := []autoVerifyRunModel{}
	if err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewSelect().Model(&out).ColumnExpr("?TableAlias.*").Where("status = ?", autoVerifyStarted).OrderExpr("started_at ASC, id ASC").Scan(ctx)
	}); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *taskStore) insertAutoVerifyRun(ctx context.Context, run *autoVerifyRunModel) error {
	return s.write(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewInsert().Model(run).Exec(ctx)
		return err
	})
}

func (s *taskStore) finishAutoVerifyRun(ctx context.Context, id, status, errorKind string) error {
	return s.write(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewUpdate().Model((*autoVerifyRunModel)(nil)).Set("status = ?", status).Set("error_kind = ?", errorKind).
			Set("ended_at = ?", nowRFC3339()).Where("id = ? AND status = ?", id, autoVerifyStarted).Exec(ctx)
		return err
	})
}

// cancelStartedAutoVerifyRuns 在任务关闭开关时把尚在 started 的行收尾为 canceled（不阻断之后重新开启）。
func (s *taskStore) cancelStartedAutoVerifyRuns(ctx context.Context, taskID string) error {
	return s.write(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewUpdate().Model((*autoVerifyRunModel)(nil)).Set("status = ?", autoVerifyCanceled).Set("error_kind = 'disabled'").
			Set("ended_at = ?", nowRFC3339()).Where("task_id = ? AND status = ?", taskID, autoVerifyStarted).Exec(ctx)
		return err
	})
}

func (s *taskStore) verificationResultExists(ctx context.Context, verificationID string) (bool, error) {
	var exists bool
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewRaw(`SELECT EXISTS (SELECT 1 FROM webapi_verification_results WHERE verification_id = ?)`, verificationID).Scan(ctx, &exists)
	})
	return exists, err
}

// autoVerifyCandidate 是待自动验证的候选（当前修订）。
type autoVerifyCandidate struct {
	FindingID  string
	RevisionID string
	Number     int64
}

// autoVerifyPendingConditions 是“待验证”的 SQL 条件（别名 f = webapi_findings）：
//   - 当前修订没有同修订的验证判读；
//   - 该候选没有任何尚无判读的验证（进行中，人工或平台）；
//   - 没有已记录的自动尝试（started/completed/failed；canceled 不阻断，重新开启可再试）。
const autoVerifyPendingConditions = `NOT EXISTS (
	SELECT 1 FROM webapi_verifications v JOIN webapi_verification_results r ON r.verification_id = v.id
	WHERE v.finding_id = f.id AND v.source_revision_id = f.current_revision_id
) AND NOT EXISTS (
	SELECT 1 FROM webapi_verifications v
	WHERE v.finding_id = f.id AND NOT EXISTS (SELECT 1 FROM webapi_verification_results r WHERE r.verification_id = v.id)
) AND NOT EXISTS (
	SELECT 1 FROM webapi_auto_verify_runs a
	WHERE a.finding_id = f.id AND a.finding_revision_id = f.current_revision_id AND a.status IN ('started', 'completed', 'failed')
)`

// autoVerifyTaskRef 是一个有待验证候选的任务及其租户、所有者（候选继承任务所有者）。
type autoVerifyTaskRef struct {
	TaskID, TenantID, OwnerID string
}

// autoVerifyPendingTasks 返回有待验证候选的任务（带租户，按任务 ID）。后台以 system("") 扫描，
// 归档租户的任务不返回（TENANCY §5“跳过归档”）。
func (s *taskStore) autoVerifyPendingTasks(ctx context.Context) ([]autoVerifyTaskRef, error) {
	out := []autoVerifyTaskRef{}
	err := s.queryRows(ctx, func(rows *sql.Rows) error {
		var ref autoVerifyTaskRef
		if err := rows.Scan(&ref.TaskID, &ref.TenantID, &ref.OwnerID); err != nil {
			return err
		}
		out = append(out, ref)
		return nil
	}, `SELECT DISTINCT f.task_id, f.tenant_id, COALESCE(f.owner_user_id, '') FROM webapi_findings f WHERE `+autoVerifyPendingConditions+
		` AND NOT EXISTS (SELECT 1 FROM tenants t WHERE t.id = f.tenant_id AND t.archived) ORDER BY f.task_id`)
	return out, err
}

// autoVerifyCandidate 取最早创建的待验证候选：按候选编号（平台在写锁内 MAX+1 分配，即提交顺序＝创建顺序），
// created_at/id 兜底。不直接用 created_at：它在取写锁前生成，同批保存时微秒级先后与编号不一致。
func (s *taskStore) autoVerifyCandidate(ctx context.Context, taskID string) (*autoVerifyCandidate, error) {
	var candidate autoVerifyCandidate
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewRaw(`SELECT f.id, f.current_revision_id, f.number FROM webapi_findings f WHERE f.task_id = ? AND `+autoVerifyPendingConditions+
			` ORDER BY f.number ASC, f.created_at ASC, f.id ASC LIMIT 1`, taskID).Scan(ctx, &candidate.FindingID, &candidate.RevisionID, &candidate.Number)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &candidate, nil
}

// findingEffectiveSeverity：候选的生效等级。人工处置取其所属漏洞条目（资产成员条目或
// finding:<id>）的 severity；否则取该候选最新一条 supported 验证的 suggested_severity。
func (c *Capability) findingEffectiveSeverity(ctx context.Context, taskID, findingID string) (string, string, error) {
	suggested, err := c.store.findingSuggestedSeverity(ctx, findingID)
	if err != nil {
		return "", "", err
	}
	human, err := c.store.findingTriageSeverity(ctx, findingID)
	if err != nil {
		return "", "", err
	}
	effective, source := effectiveSeverity(human, suggested)
	return effective, source, nil
}

func (s *taskStore) findingSuggestedSeverity(ctx context.Context, findingID string) (string, error) {
	var suggested string
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewRaw(`SELECT COALESCE(r.payload_json::jsonb #>> '{payload,suggested_severity}', '')
			FROM webapi_verifications v JOIN webapi_verification_results r ON r.verification_id = v.id
			WHERE v.finding_id = ?
			  AND COALESCE(r.payload_json::jsonb #>> '{payload,verdict}', '') = 'supported'
			  AND COALESCE(r.payload_json::jsonb #>> '{payload,suggested_severity}', '') <> ''
			ORDER BY r.created_at DESC, v.id DESC LIMIT 1`, findingID).Scan(ctx, &suggested)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return suggested, err
}

// findingTriageSeverity：候选所属漏洞条目的人工严重度；无条目记录为空串。
func (s *taskStore) findingTriageSeverity(ctx context.Context, findingID string) (string, error) {
	var key string
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewRaw(`SELECT COALESCE((SELECT m.vuln_id FROM webapi_asset_vuln_members m WHERE m.finding_id = ? LIMIT 1), 'finding:' || ?)`,
			findingID, findingID).Scan(ctx, &key)
	})
	if err != nil {
		return "", err
	}
	record, err := s.triageRecord(ctx, key)
	if err != nil || record == nil {
		return "", err
	}
	return record.Severity, nil
}

// findingAutoVerifyView：候选详情的自动验证状态。最近一次自动尝试针对当前修订时显示其状态；
// 否则按当前条件显示 pending/none（开关关闭为 none）。
func (c *Capability) findingAutoVerifyView(ctx context.Context, taskID string, detail *FindingDetail) (*FindingAutoVerify, error) {
	enabled, err := c.store.taskAutoVerifyEnabled(ctx, taskID)
	if err != nil {
		return nil, err
	}
	view := &FindingAutoVerify{Enabled: enabled, State: "none"}
	run, err := c.store.latestAutoVerifyRun(ctx, taskID, detail.FindingID)
	if err != nil {
		return nil, err
	}
	if run != nil && run.FindingRevisionID == detail.RevisionID {
		view.State, view.ErrorKind, view.RunID, view.VerificationID = run.Status, run.ErrorKind, run.ID, run.VerificationID
		view.StartedAt, view.EndedAt = run.StartedAt, run.EndedAt
		return view, nil
	}
	if !enabled {
		return view, nil
	}
	pending, err := c.store.autoVerifyFindingPending(ctx, taskID, detail.FindingID, detail.RevisionID)
	if err != nil {
		return nil, err
	}
	if pending {
		view.State = autoVerifyPending
	}
	return view, nil
}

func (s *taskStore) autoVerifyFindingPending(ctx context.Context, taskID, findingID, revisionID string) (bool, error) {
	var pending bool
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewRaw(`SELECT EXISTS (SELECT 1 FROM webapi_findings f WHERE f.id = ? AND f.task_id = ? AND f.current_revision_id = ? AND `+
			autoVerifyPendingConditions+`)`, findingID, taskID, revisionID).Scan(ctx, &pending)
	})
	return pending, err
}

// ---- 启动路径（计划后续与自动验证共用） ----

// startVerificationSession 是服务端发起独立验证的唯一内部路径：按固定修订认领验证（确定性 ID 幂等，
// 新建时登记 verification.start），再组装与人工/计划验证逐字相同的首条消息 Open+Run（startPinnedSession）。
// 错误原样返回：errVerificationConflict / errVerificationStale / errFindingNotFound / *AssetLaunchError / 存储错误。
func (c *Capability) startVerificationSession(ctx context.Context, task *Task, findingID, revisionID, verificationID string) error {
	summary, isNew, conflict, err := c.store.saveVerification(ctx, verificationID, task.ID, findingID, revisionID)
	if err != nil {
		return err
	}
	if conflict {
		return errVerificationConflict
	}
	if isNew {
		c.auditSessionStart(withSystemActor(ctx, auditNameAutoVerify), "verification", task.ID, findingID, verificationID, summary.SessionID)
	}
	return c.startPinnedSession(ctx, task, findingID, revisionID, summary.SessionID, "验证", verificationMessageVariant)
}

// launchAutoVerification 发起一次自动验证：先落 started 尝试（失败/中断也有记录），再走共用启动路径。
func (c *Capability) launchAutoVerification(ctx context.Context, task *Task, candidate autoVerifyCandidate) {
	run := &autoVerifyRunModel{
		ID:                "wav_" + newSessionID() + newSessionID(),
		TaskID:            task.ID,
		FindingID:         candidate.FindingID,
		FindingRevisionID: candidate.RevisionID,
		Status:            autoVerifyStarted,
		VerificationID:    autoVerificationID(task.ID, candidate.FindingID, candidate.RevisionID),
		StartedAt:         nowRFC3339(),
	}
	if err := c.store.insertAutoVerifyRun(ctx, run); err != nil {
		log.Printf("webapi 自动验证：登记尝试失败（任务 %s 候选 %s）：%v", task.ID, candidate.FindingID, err)
		return
	}
	// 任务所有者已停用：本次记 failed(owner_unavailable)，不换用他人身份/模型（TENANCY §5、§15.6）。
	if available, err := c.store.ownerAvailable(ctx, task.OwnerUserID); err != nil || !available {
		if err == nil {
			log.Printf("webapi 自动验证：任务 %s 的所有者已停用，未发起（候选 %s）", task.ID, candidate.FindingID)
			if finishErr := c.store.finishAutoVerifyRun(ctx, run.ID, autoVerifyFailed, "owner_unavailable"); finishErr != nil {
				log.Printf("webapi 自动验证：记录失败尝试出错（%s）：%v", run.ID, finishErr)
			}
		}
		return
	}
	// 任务所有者没有可用模型（P6c）：本次记 failed(no_model)，同修订不重试；所有者配好模型后可人工发起验证。
	if c.modelNodes() != nil {
		if reason, err := c.ownerCanRun(ctx, task.OwnerUserID); err == nil && reason != runOK {
			logNoModel("自动验证", task.ID, task.OwnerUserID)
			if finishErr := c.store.finishAutoVerifyRun(ctx, run.ID, autoVerifyFailed, reason); finishErr != nil {
				log.Printf("webapi 自动验证：记录失败尝试出错（%s）：%v", run.ID, finishErr)
			}
			c.registerAutoVerifyNoModel(ctx, task, reason)
			return
		}
	}
	if err := c.startVerificationSession(withSystemActor(ctx, auditNameAutoVerify), task, candidate.FindingID, candidate.RevisionID, run.VerificationID); err != nil {
		kind := "start"
		var launchErr *AssetLaunchError
		switch {
		case errors.Is(err, errVerificationConflict):
			kind = "conflict"
		case errors.Is(err, errVerificationStale):
			kind = "stale"
		case errors.Is(err, errFindingNotFound):
			kind = "not_found"
		case errors.As(err, &launchErr):
			kind = launchErr.Stage
		}
		log.Printf("webapi 自动验证：发起失败（任务 %s 候选 %s）：%s", task.ID, candidate.FindingID, kind)
		if finishErr := c.store.finishAutoVerifyRun(ctx, run.ID, autoVerifyFailed, kind); finishErr != nil {
			log.Printf("webapi 自动验证：记录失败尝试出错（%s）：%v", run.ID, finishErr)
		}
	}
}

// ---- 队列 ----

type autoVerifyRuntime struct {
	once   sync.Once
	cancel context.CancelFunc
	done   chan struct{}
	kick   chan struct{}
	// runMu 串行 processAutoVerify（周期、唤醒、测试直调共用一个入口）。
	runMu sync.Mutex
	// interval 仅测试设置。
	interval time.Duration
}

func newAutoVerifyRuntime() autoVerifyRuntime {
	return autoVerifyRuntime{kick: make(chan struct{}, 1)}
}

func (c *Capability) kickAutoVerify() {
	if c == nil {
		return
	}
	select {
	case c.autoVerify.kick <- struct{}{}:
	default:
	}
}

func (c *Capability) startAutoVerify() {
	c.autoVerify.once.Do(func() {
		// 身份按次决定（TENANCY §5）：扫描 system("")，每个任务/尝试以记录租户处理（processAutoVerify）。
		ctx, cancel := context.WithCancel(context.Background())
		c.autoVerify.cancel, c.autoVerify.done = cancel, make(chan struct{})
		interval := c.autoVerify.interval
		if interval <= 0 {
			interval = autoVerifyInterval
		}
		go func() {
			defer close(c.autoVerify.done)
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				case <-c.autoVerify.kick:
				}
				c.processAutoVerify(ctx)
			}
		}()
	})
}

func (c *Capability) stopAutoVerify() {
	c.autoVerify.once.Do(func() {})
	if c.autoVerify.cancel != nil {
		c.autoVerify.cancel()
		<-c.autoVerify.done
	}
}

// processAutoVerify 处理一轮：先收尾已结束/中断的 started 尝试，再给空闲任务各发起至多一个。
// 不同任务之间不设全局上限（模型调用排队由节点串行处理）；同一任务由 started 行保证至多一个。
// 多租户（TENANCY §5、§15.6）：以 system("") 扫描，每个尝试/任务以记录租户 system(t) 处理，发起时带任务所有者；
// 归档租户的任务不发起。
func (c *Capability) processAutoVerify(ctx context.Context) {
	if c.launcher == nil {
		return
	}
	c.autoVerify.runMu.Lock()
	defer c.autoVerify.runMu.Unlock()
	c.reconcileAutoVerifyRuns(ctx)
	tasks, err := c.store.autoVerifyPendingTasks(scanCtx(ctx))
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("webapi 自动验证：读取待验证任务失败：%v", err)
		}
		return
	}
	for _, ref := range interleaveByTenant(tasks, func(ref autoVerifyTaskRef) string { return ref.TenantID }) {
		if ctx.Err() != nil {
			return
		}
		// 自动验证以任务所有者运行（TENANCY §15.6）：验证会话落在所有者名下、用所有者的模型。
		c.processAutoVerifyTask(recordScope{TenantID: ref.TenantID, OwnerID: ref.OwnerID}.bind(ctx), ref.TaskID)
	}
}

func (c *Capability) processAutoVerifyTask(ctx context.Context, taskID string) {
	task, err := c.store.Get(ctx, taskID)
	if err != nil || task == nil {
		return
	}
	enabled, err := c.store.taskAutoVerifyEnabled(ctx, taskID)
	if err != nil || !enabled {
		return
	}
	archived, err := c.store.taskArchived(ctx, taskID)
	if err != nil || archived {
		return
	}
	if run, err := c.store.startedAutoVerifyRun(ctx, taskID); err != nil || run != nil {
		return // 本任务已有进行中的自动验证：串行等待
	}
	running, err := c.launcher.SessionRunning(ctx, task.InitialSessionID)
	if err != nil || running {
		return // 研究仍在运行：一轮结束时才发起（Goal 循环中间轮次不打断研究）
	}
	if running, err := c.store.taskHasRunningSubsession(ctx, taskID); err != nil || running {
		return // 子 Agent 仍在写候选
	}
	candidate, err := c.store.autoVerifyCandidate(ctx, taskID)
	if err != nil || candidate == nil {
		return
	}
	c.launchAutoVerification(ctx, task, *candidate)
}

// reconcileAutoVerifyRuns 收尾 started 行：有判读→completed；会话结束无判读→failed(no_result)；
// 关闭开关/归档→canceled；长时间不运行且无结束事件→failed(interrupted)（Hub 重启等）。
func (c *Capability) reconcileAutoVerifyRuns(ctx context.Context) {
	runs, err := c.store.startedAutoVerifyRuns(scanCtx(ctx))
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("webapi 自动验证：读取进行中尝试失败：%v", err)
		}
		return
	}
	for _, run := range runs {
		if ctx.Err() != nil {
			return
		}
		c.reconcileAutoVerifyRun(tenantScope(ctx, run.TenantID), run)
	}
}

func (c *Capability) reconcileAutoVerifyRun(ctx context.Context, run autoVerifyRunModel) {
	task, err := c.store.Get(ctx, run.TaskID)
	if err != nil {
		return
	}
	if task == nil {
		_ = c.store.finishAutoVerifyRun(ctx, run.ID, autoVerifyCanceled, "task_gone")
		return
	}
	enabled, err := c.store.taskAutoVerifyEnabled(ctx, run.TaskID)
	if err != nil {
		return
	}
	archived, err := c.store.taskArchived(ctx, run.TaskID)
	if err != nil {
		return
	}
	if !enabled || archived {
		kind := "disabled"
		if archived {
			kind = "archived"
		}
		_ = c.store.finishAutoVerifyRun(ctx, run.ID, autoVerifyCanceled, kind)
		return
	}
	if hasResult, err := c.store.verificationResultExists(ctx, run.VerificationID); err == nil && hasResult {
		_ = c.store.finishAutoVerifyRun(ctx, run.ID, autoVerifyCompleted, "")
		return
	}
	verification, err := readOptional[verificationModel](ctx, c.store, "id = ?", run.VerificationID)
	if err != nil {
		return
	}
	if verification == nil {
		if startedAgo(run.StartedAt) > autoVerifyInterruptedAfter {
			_ = c.store.finishAutoVerifyRun(ctx, run.ID, autoVerifyFailed, "interrupted")
		}
		return
	}
	running, err := c.launcher.SessionRunning(ctx, verification.SessionID)
	if err != nil || running {
		return
	}
	if ended, err := c.launcher.TurnEnded(ctx, verification.SessionID); err == nil && ended {
		// 会话已结束但没有判读：平台不再重试该修订（人工可再点验证）。
		_ = c.store.finishAutoVerifyRun(ctx, run.ID, autoVerifyFailed, "no_result")
		return
	}
	if startedAgo(run.StartedAt) > autoVerifyInterruptedAfter {
		_ = c.store.finishAutoVerifyRun(ctx, run.ID, autoVerifyFailed, "interrupted")
	}
}

func startedAgo(at string) time.Duration {
	if parsed := parseAt(at); !parsed.IsZero() {
		return time.Since(parsed)
	}
	return 0
}

// autoVerifyRunEnd 是 RunEnd 钩子（研究轮结束/Goal 结束、验证会话结束都会触发）：只非阻塞唤醒队列，
// 不在这里做读库/启动，避免拖慢 Agent 循环。任何 stop_reason 都唤醒，实际是否发起由队列按任务状态判定。
// RunEnd 在 Agent Run 返回前同步触发，此时原生轮次尚未写 TurnEnded、节点仍 Busy，队列会看到“研究仍在运行”；
// 因此另在短延迟后再唤醒一次（不依赖 15s 周期）。
func (c *Capability) autoVerifyRunEnd(_ context.Context, _ agenthooks.RunEndEvent) (struct{}, error) {
	c.kickAutoVerify()
	time.AfterFunc(autoVerifyRekickDelay, c.kickAutoVerify)
	return struct{}{}, nil
}

// ---- HTTP ----

type saveAutoVerify struct {
	Enabled *bool `json:"enabled"`
}

// handlePutAutoVerify: PUT /api/webapi/tasks/{id}/auto-verify body {enabled}；保存即生效。
func (c *Capability) handlePutAutoVerify(w http.ResponseWriter, r *http.Request) {
	id, err := taskIDFromPath(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	defer r.Body.Close()
	var body saveAutoVerify
	decoder := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxRequestBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "请求体须为只含 enabled 的 JSON 对象")
		return
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "请求体只能包含一个 JSON 对象")
		return
	}
	if body.Enabled == nil {
		writeError(w, http.StatusBadRequest, "enabled 必须提供")
		return
	}
	ctx := r.Context()
	task, err := c.store.Get(ctx, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取任务失败")
		return
	}
	if task == nil {
		writeError(w, http.StatusNotFound, "任务不存在")
		return
	}
	before, err := c.store.taskAutoVerifyEnabled(ctx, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取自动验证设置失败")
		return
	}
	enabled := *body.Enabled
	if before != enabled {
		if err := c.store.putTaskAutoVerify(ctx, id, enabled, nowRFC3339()); err != nil {
			writeError(w, http.StatusInternalServerError, "保存自动验证设置失败")
			return
		}
		if !enabled {
			if err := c.store.cancelStartedAutoVerifyRuns(ctx, id); err != nil {
				log.Printf("webapi 自动验证：关闭任务 %s 时收尾进行中尝试失败：%v", id, err)
			}
		} else {
			c.kickAutoVerify()
		}
		c.auditTaskAutoVerify(ctx, id, before, enabled)
	}
	writeJSON(w, http.StatusOK, map[string]any{"task_id": id, "auto_verify": enabled})
}
