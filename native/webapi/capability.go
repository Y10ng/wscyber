// Package webapi 保存“目标/已知信息 + 希望达到的目标 + 明确授权 origins”任务记录，
// 为后续原生 Open/Run 与 HTTP 证据接线提供可持久回读的关联意图。
package webapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	aop "github.com/chainreactors/cyber/aop"
	"github.com/chainreactors/cyber/pkg/web"
	managementapi "github.com/chainreactors/cyber/pkg/web/api"
	webservice "github.com/chainreactors/cyber/pkg/web/service"
	"github.com/uptrace/bun"

	"wscyber/native/auth"
	"wscyber/native/pgschema"
)

// Task 是已保存任务的可核对记录。InitialSessionID 是服务端首次生成的
// 原生首次会话关联意图，不代表 session 已创建。
type Task struct {
	ID               string   `json:"id"`
	KnownInfo        string   `json:"known_info"`
	Objective        string   `json:"objective"`
	Origins          []string `json:"origins"`
	InitialSessionID string   `json:"initial_session_id"`
	CreatedAt        string   `json:"created_at"`
	// OwnerUserID 是任务所有者（P6a2，TENANCY §15；无所有者为空），只在读取时附带，不进入任务规范比较。
	OwnerUserID string `json:"owner_user_id"`
	// Policy 只在接口响应中附带当前测试策略，不进入任务规范比较。
	Policy *TaskPolicy `json:"policy,omitempty"`
	// Asset 只在接口响应中附带：从资产发起的任务为 {id,name}，否则 null。
	Asset *TaskAssetRef `json:"asset"`
	// Scenario 只在接口响应中附带当前研究场景（M1），不进入任务规范比较。
	Scenario *TaskScenario `json:"scenario,omitempty"`
	// EgressProxy / EgressEffective 只在接口响应中附带（PX1）：任务自身的出口设置与按 任务→资产→全局 解析的生效值。
	EgressProxy     *EgressSetting   `json:"egress_proxy,omitempty"`
	EgressEffective *EgressEffective `json:"egress_effective,omitempty"`
	// AutoVerify 是任务级自动验证开关（R-AV，无记录默认开），只在接口响应中附带。
	AutoVerify bool `json:"auto_verify"`
	// Unattended：计划任务（及其验证/复测会话）＝无人值守，需人工审批的操作直接拒绝（AP1），只在接口响应中附带。
	Unattended bool `json:"unattended"`
}

// taskAuthorization 是规范保存的授权部分（已规范化 origins）。
type taskAuthorization struct {
	Confirmed bool     `json:"confirmed"`
	Origins   []string `json:"origins"`
}

// SaveTask 是 PUT 请求体。初始 session id 只由服务端生成，不接受客户端指定。
type SaveTask struct {
	KnownInfo     string             `json:"known_info"`
	Objective     string             `json:"objective"`
	Authorization *taskAuthorization `json:"authorization"`
	// 可选研究场景（M1）：只在新建任务时随任务保存；不参与规范比较。
	Scenario     *string `json:"scenario,omitempty"`
	DoneCriteria *string `json:"done_criteria,omitempty"`
	// 可选出口代理设置（PX1）：只在新建任务时随任务保存；不参与规范比较（改设置走 PUT /tasks/{id}/egress）。
	EgressProxy *EgressSetting `json:"egress_proxy,omitempty"`
}

// SaveResult 是 PUT 响应体。已存在且内容一致时返回同一任务（规范字段一致，
// 忽略服务端生成字段）。
type SaveResult struct {
	Task       *Task `json:"task"`
	Conflict   bool  `json:"conflict"`
	Created    bool  `json:"created"`
	Idempotent bool  `json:"idempotent"`
}

// normalizeOrigin 规范化一个明确 HTTP(S) origin：拒 userinfo/路径/query/fragment，
// scheme/host 小写、默认端口省略、IPv6 保留方括号、端口范围 1-65535；
// 非法或空返回错误。用 JoinHostPort 重建 authority，不做 DNS/连通探测。
func normalizeOrigin(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("origin 不能为空")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("origin 解析失败")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("origin 必须是 http/https")
	}
	if u.User != nil {
		return "", fmt.Errorf("origin 不允许 userinfo")
	}
	if u.Path != "" && u.Path != "/" {
		return "", fmt.Errorf("origin 不允许路径")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("origin 不允许 query/fragment")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", fmt.Errorf("origin 缺少 host")
	}
	port := u.Port()
	if port == "" {
		if scheme == "http" {
			port = "80"
		} else {
			port = "443"
		}
	} else if n, convErr := strconv.Atoi(port); convErr != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("origin 端口超出范围")
	}
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		return scheme + "://" + defaultPortHost(host), nil
	}
	return scheme + "://" + net.JoinHostPort(host, port), nil
}

// defaultPortHost 在省略端口时重建 authority：IPv6 需保留方括号。
func defaultPortHost(host string) string {
	if strings.Contains(host, ":") {
		return "[" + strings.Trim(host, "[]") + "]"
	}
	return host
}

// newSessionID 生成独立会话关联 ID（与上游 randomID 同实现：8 字节加密随机 hex）。
func newSessionID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// validateSaveTask 校验并规范化输入；保存原始两输入文本（仅 Trim 判空），
// origins 去重规范化。这里只保存授权，不发网络、不做 DNS/连通探测。
func validateSaveTask(body *SaveTask) (origins []string, err error) {
	if body == nil {
		return nil, fmt.Errorf("请求体不能为空")
	}
	if strings.TrimSpace(body.KnownInfo) == "" {
		return nil, fmt.Errorf("known_info 不能为空")
	}
	if strings.TrimSpace(body.Objective) == "" {
		return nil, fmt.Errorf("objective 不能为空")
	}
	auth := body.Authorization
	if auth == nil || !auth.Confirmed {
		return nil, fmt.Errorf("授权必须 confirmed=true")
	}
	seen := map[string]bool{}
	for _, raw := range auth.Origins {
		norm, normErr := normalizeOrigin(raw)
		if normErr != nil {
			return nil, normErr
		}
		if !seen[norm] {
			seen[norm] = true
			origins = append(origins, norm)
		}
	}
	if len(origins) == 0 {
		return nil, fmt.Errorf("授权至少需要一个 origin")
	}
	// 排序保证同集合换序提交是同一规范请求，不产生无意义 409。
	sort.Strings(origins)
	return origins, nil
}

// decodeSaveTask 解析 JSON 请求体；顶层必须恰好一个 JSON 值（尾随再 Decode
// 应得 io.EOF），简单 JSON 错误返回 400。
func decodeSaveTask(r *http.Request) (*SaveTask, error) {
	defer r.Body.Close()
	var body SaveTask
	decoder := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxRequestBytes))
	if err := decoder.Decode(&body); err != nil {
		return nil, fmt.Errorf("请求体不是合法 JSON")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("请求体只能包含一个 JSON 对象")
	}
	return &body, nil
}

const maxRequestBytes = 1 << 20 // 1 MiB，沿用普通 JSON 请求上限习惯。

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// taskIDFromPath 校验路径中的任务 ID：普通安全路径 ID，不含分隔符/控制字符。
func taskIDFromPath(r *http.Request) (string, error) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" || len(id) > 128 {
		return "", fmt.Errorf("任务 id 非法")
	}
	if strings.ContainsAny(id, "/\\?#%") || strings.ContainsFunc(id, func(c rune) bool { return c < 0x20 || c == 0x7f }) {
		return "", fmt.Errorf("任务 id 非法")
	}
	return id, nil
}

// handlePutTask 保存任务：同一 ID 同规范请求返回同一任务；不同内容 409，不覆盖原授权。
func (c *Capability) handlePutTask(w http.ResponseWriter, r *http.Request) {
	id, err := taskIDFromPath(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	body, err := decodeSaveTask(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	origins, err := validateSaveTask(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var scenario *taskScenarioModel
	if input := (scenarioInput{Scenario: body.Scenario, DoneCriteria: body.DoneCriteria}); input.provided() {
		key, criteria, err := input.resolve(ScenarioWebAPIPentest, "")
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		scenario = &taskScenarioModel{Scenario: key, DoneCriteria: criteria}
	}
	var onCreate []func(context.Context, bun.Tx) error
	if body.EgressProxy != nil {
		setting, err := validateEgressSetting(body.EgressProxy, true)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		onCreate = append(onCreate, func(ctx context.Context, tx bun.Tx) error { return putTaskEgressTx(ctx, tx, id, setting) })
	}
	result, err := c.store.SaveWithScenario(r.Context(), id, body.KnownInfo, body.Objective, origins, scenario, onCreate...)
	if errors.Is(err, errEgressProxyMissing) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if writeTenantError(w, err) {
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存任务失败"})
		return
	}
	task, err := c.store.withPolicy(r.Context(), result.Task)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取测试策略失败"})
		return
	}
	result.Task = task
	switch {
	case result.Conflict:
		writeJSON(w, http.StatusConflict, map[string]any{"error": "任务已存在且内容不同", "conflict": true, "task": result.Task})
	case result.Idempotent:
		writeJSON(w, http.StatusOK, SaveResult{Task: result.Task, Idempotent: true})
	default:
		c.auditTaskCreate(r.Context(), result.Task, "", result.Task.Policy.Scope, result.Task.Policy.Approval)
		status := http.StatusCreated
		writeJSON(w, status, SaveResult{Task: result.Task, Created: true})
	}
}

// handleGetTask 回读真实保存字段；不存在 404。
func (c *Capability) handleGetTask(w http.ResponseWriter, r *http.Request) {
	id, err := taskIDFromPath(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	task, err := c.store.Get(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取任务失败"})
		return
	}
	if task == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "任务不存在"})
		return
	}
	if task, err = c.store.withPolicy(r.Context(), task); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取测试策略失败"})
		return
	}
	writeJSON(w, http.StatusOK, task)
}

func (c *Capability) handleGetTaskBySession(w http.ResponseWriter, r *http.Request) {
	sessionID := r.URL.Query().Get("session_id")
	if sessionID == "" {
		writeJSON(w, 400, map[string]string{"error": "session_id不能为空"})
		return
	}
	task, err := c.store.taskForSession(r.Context(), sessionID)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "读取会话任务失败"})
		return
	}
	if task == nil {
		writeJSON(w, 404, map[string]string{"error": "会话无已保存任务"})
		return
	}
	if task, err = c.store.withPolicy(r.Context(), task); err != nil {
		writeJSON(w, 500, map[string]string{"error": "读取测试策略失败"})
		return
	}
	writeJSON(w, 200, task)
}

// Capability 是原生 Web Capability：任务与受保护HTTP证据业务表 + 鉴权内路由。
type Capability struct {
	store *taskStore
	// authSvc 是 Hub 装入的认证组件（AuthService）；管理接口共用其缓存与在线登记。
	authMu    sync.Mutex
	authSvc   *auth.Service
	approvals *approvalRuntime
	// instance 是本进程的随机实例 ID（写入审批记录）；启动时只把其它实例遗留的 pending 判为“Hub 重启中断”。
	instance string
	// backlog 是写库失败、待补写的审批终态（见 approval_record.go）。
	backlog approvalBacklog
	// secrets 加密资产测试账号；密钥文件在 state-dir。
	secrets *secretBox
	// launcher 由 Routes 从原生管理 API 注入（从资产发起任务用）；测试可替换。
	launcher    sessionLauncher
	launchLocks sync.Map
	// vulnLocks 按资产串行漏洞库同步与人工归并操作。
	vulnLocks sync.Map
	// triageMu 串行漏洞处置与 SLA 的读改写（资产条目另持 vulnLocks，先资产锁后本锁）。
	triageMu sync.Mutex
	// 周期计划调度器（Routes 拿到原生管理 API 时启动，Close 停止）；测试可注入时钟与时区。
	sched       scheduler
	scheduleNow func() time.Time
	scheduleLoc *time.Location
	// egressCADir 是全工具出口 MITM CA 目录：state-dir 下 egress-ca/，不在节点工作区内。
	egressCADir string
	// egressToolDir 是终端出口包装（proxychains）每令牌配置的私有目录：state-dir 下 egress-tools/。
	egressToolDir string
	// nodeWorkRoot 非空＝节点隔离已启用（P8，SetNodeWorkRoot）：proxychains 配置、出口 CA 证书副本、
	// 隔离浏览器的数据目录放这里（节点用户可读），egressToolDir 随之改到其下。
	nodeWorkRoot string
	// notify 是企业微信推送 goroutine（Routes 拿到原生管理 API 时启动，Close 停止）与发送频率窗口。
	notify notifyRuntime
	// replays 是一键重放的进行中占位与按条目限频（进程内存，见 replay.go）。
	replays replayRuntime
	// subsessions 是本进程内运行中的子 Agent 会话 → 任务（节点侧用量观察用，见 subagent.go）。
	subsessions sync.Map
	// subsessionModelCalls 是子会话的模型请求计数（*atomic.Int64），SessionEnd 清除。
	subsessionModelCalls sync.Map
	// evalClaims 是持续探索评估的认领登记（评估调用用量归属，见 eval_usage.go）。
	evalClaims *evalClaimRegistry
	// compactions 是正在压缩上下文的会话（压缩调用用量归属，见 compact_usage.go）。
	compactions *compactionTracker
	// autoVerify 是候选自动验证队列（R-AV，见 auto_verify.go）。
	autoVerify autoVerifyRuntime
	// judges 是审批判断模型的运行时（研究模型读取、Provider/JEV 客户端与判断缓存，AP2，见 judge.go）。
	judges *judgeRuntime
}

// NewCapability 创建能力。database 是已迁移的 PostgreSQL 库（与原生存储同库、分池）；
// stateDir 存放凭据/Webhook 加密密钥与出口 CA。
func NewCapability(database pgschema.DatabaseURL, stateDir string) (*Capability, error) {
	if stateDir == "" {
		return nil, fmt.Errorf("webapi state-dir 不能为空")
	}
	store, err := openTaskStore(database)
	if err != nil {
		return nil, fmt.Errorf("打开 webapi 任务存储: %w", err)
	}
	capability := &Capability{store: store, approvals: newApprovalRuntime(), instance: "hub_" + newSessionID() + newSessionID(),
		secrets: newSecretBox(filepath.Join(stateDir, secretKeyFileName)), egressCADir: filepath.Join(stateDir, egressCADirName),
		egressToolDir: egressToolDir(stateDir),
		evalClaims:    newEvalClaimRegistry(), compactions: newCompactionTracker(), autoVerify: newAutoVerifyRuntime(), judges: newJudgeRuntime()}
	notifyCapabilities.Store(store, capability)
	return capability, nil
}

// SetNodeWorkRoot 在节点隔离启用时由 Hub 于启动节点前调用一次（root 为节点工作根，wscyber:wscyber-node 2770）：
// 终端 proxychains 配置改放 root/egress-tools（0750 + 文件 0640，节点用户组可读），出口 CA 证书副本放
// root/egress-ca.pem，隔离浏览器的数据目录建在 root 下。未调用＝与原来一致（全在 state-dir 下、0700/0600）。
func (c *Capability) SetNodeWorkRoot(root string) {
	c.nodeWorkRoot = root
	if root != "" {
		c.egressToolDir = filepath.Join(root, egressToolDirName)
	}
}

// NodeWorkRoot 返回节点工作根（未启用隔离为空串）。
func (c *Capability) NodeWorkRoot() string { return c.nodeWorkRoot }

func (c *Capability) ID() string { return "webapi" }

func (c *Capability) Manifest() web.Capability {
	return web.Capability{ID: "webapi", Title: "Web/API 任务输入", APIRoutes: []string{"WebAPITaskService"}}
}

// SchemaModules 声明本能力任务、证据、候选、验证、报告和复测业务表。
func (c *Capability) SchemaModules() []webservice.SchemaModule {
	return []webservice.SchemaModule{SchemaModule()}
}

// Routes 注册原生鉴权内的业务输入/读取路由。
func (c *Capability) Routes(api *managementapi.API) []web.Route {
	if api != nil {
		c.launcher = apiLauncher{api: api}
		// 模型节点随 Hub 进程启动：上次遗留的 running 子会话按已中断结束并释放 Oracle（M5a）。
		// 启动恢复跨租户（TENANCY §5）：system("")。
		if err := c.store.releaseOrphanSubsessions(scanCtx(context.Background()), time.Now()); err != nil {
			log.Printf("webapi 遗留子会话释放失败：%v", err)
		}
		// 上次进程遗留的待审批：调用已随进程中断，记录改为 canceled 并写审计，对应待审批通知不再登记/发送（R2）；
		// 扫描 system("")、逐租户 system(t)（见 recoverInterruptedApprovals）。
		if err := c.recoverInterruptedApprovals(context.Background()); err != nil {
			log.Printf("webapi 遗留待审批清理失败：%v", err)
		}
		c.startScheduler()
		c.startNotifier()
		c.startAutoVerify()
	}
	routes := []web.Route{
		{Pattern: "PUT /api/webapi/tasks/{id}", Handler: http.HandlerFunc(c.handlePutTask)},
		{Pattern: "DELETE /api/webapi/tasks/{id}", Handler: http.HandlerFunc(c.handleDeleteTask)},
		{Pattern: "GET /api/webapi/tasks", Handler: http.HandlerFunc(c.handleGetTaskBySession)},
		{Pattern: "GET /api/webapi/tasks/{id}", Handler: http.HandlerFunc(c.handleGetTask)},
		{Pattern: "PUT /api/webapi/tasks/{id}/policy", Handler: http.HandlerFunc(c.handlePutPolicy)},
		{Pattern: "PUT /api/webapi/tasks/{id}/auto-verify", Handler: http.HandlerFunc(c.handlePutAutoVerify)},
		{Pattern: "PUT /api/webapi/tasks/{id}/scenario", Handler: http.HandlerFunc(c.handlePutTaskScenario)},
		{Pattern: "PUT /api/webapi/tasks/{id}/egress", Handler: http.HandlerFunc(c.handlePutTaskEgress)},
		{Pattern: "GET /api/webapi/scenarios", Handler: http.HandlerFunc(c.handleScenarioList)},
		{Pattern: "GET /api/webapi/tasks/{id}/evidence", Handler: http.HandlerFunc(c.handleEvidenceList)},
		{Pattern: "GET /api/webapi/tasks/{id}/evidence/{evidence_id}", Handler: http.HandlerFunc(c.handleEvidenceGet)},
		{Pattern: "GET /api/webapi/tasks/{id}/evidence/{evidence_id}/image.png", Handler: http.HandlerFunc(c.handleEvidenceImage)},
		{Pattern: "POST /api/webapi/tasks/{id}/repeater/send", Handler: http.HandlerFunc(c.handleRepeaterSend)},
		{Pattern: "GET /api/webapi/tasks/{id}/egress", Handler: http.HandlerFunc(c.handleEgressList)},
		{Pattern: "GET /api/webapi/tasks/{id}/egress/{flow_id}", Handler: http.HandlerFunc(c.handleEgressGet)},
		{Pattern: "GET /api/webapi/tasks/{id}/egress/{flow_id}/image.png", Handler: http.HandlerFunc(c.handleEgressImage)},
		{Pattern: "GET /api/webapi/tasks/{id}/authz-compares", Handler: http.HandlerFunc(c.handleAuthzCompareList)},
		{Pattern: "GET /api/webapi/tasks/{id}/subsessions", Handler: http.HandlerFunc(c.handleSubsessionList)},
		{Pattern: "GET /api/webapi/tasks/{id}/board", Handler: http.HandlerFunc(c.handleBoardGet)},
		{Pattern: "GET /api/webapi/tasks/{id}/board/endpoints", Handler: http.HandlerFunc(c.handleBoardEndpoints)},
		{Pattern: "GET /api/webapi/tasks/{id}/board/facts", Handler: http.HandlerFunc(c.handleBoardFacts)},
		{Pattern: "GET /api/webapi/tasks/{id}/board/oracles", Handler: http.HandlerFunc(c.handleBoardOracles)},
		{Pattern: "POST /api/webapi/tasks/{id}/board/oracles", Handler: http.HandlerFunc(c.handleBoardOracleCreate)},
		{Pattern: "PUT /api/webapi/tasks/{id}/board/oracles/{number}", Handler: http.HandlerFunc(c.handleBoardOracleUpdate)},
		{Pattern: "GET /api/webapi/tasks/{id}/activity", Handler: http.HandlerFunc(c.handleTaskActivity)},
		{Pattern: "GET /api/webapi/tasks/{id}/findings", Handler: http.HandlerFunc(c.handleFindingList)},
		{Pattern: "GET /api/webapi/tasks/{id}/findings/{finding_id}", Handler: http.HandlerFunc(c.handleFindingCurrent)},
		{Pattern: "GET /api/webapi/tasks/{id}/findings/{finding_id}/history", Handler: http.HandlerFunc(c.handleFindingHistory)},
		{Pattern: "GET /api/webapi/tasks/{id}/findings/{finding_id}/revisions/{revision_id}", Handler: http.HandlerFunc(c.handleFindingRevision)},
		{Pattern: "PUT /api/webapi/tasks/{id}/findings/{finding_id}/verifications/{verification_id}", Handler: http.HandlerFunc(c.handleVerificationPut)},
		{Pattern: "GET /api/webapi/tasks/{id}/findings/{finding_id}/verifications/{verification_id}", Handler: http.HandlerFunc(c.handleVerificationGet)},
		{Pattern: "GET /api/webapi/tasks/{id}/findings/{finding_id}/verifications", Handler: http.HandlerFunc(c.handleVerificationList)},
		{Pattern: "GET /api/webapi/verifications", Handler: http.HandlerFunc(c.handleVerificationBySession)},
		{Pattern: "PUT /api/webapi/tasks/{id}/findings/{finding_id}/retests/{retest_id}", Handler: http.HandlerFunc(c.handleRetestPut)},
		{Pattern: "GET /api/webapi/tasks/{id}/findings/{finding_id}/retests/{retest_id}", Handler: http.HandlerFunc(c.handleRetestGet)},
		{Pattern: "GET /api/webapi/tasks/{id}/findings/{finding_id}/retests", Handler: http.HandlerFunc(c.handleRetestList)},
		{Pattern: "GET /api/webapi/retests", Handler: http.HandlerFunc(c.handleRetestBySession)},
		{Pattern: "PUT /api/webapi/tasks/{id}/reports/{report_id}", Handler: http.HandlerFunc(c.handleReportPut)},
		{Pattern: "GET /api/webapi/tasks/{id}/reports", Handler: http.HandlerFunc(c.handleReportList)},
		{Pattern: "GET /api/webapi/tasks/{id}/reports/{report_id}", Handler: http.HandlerFunc(c.handleReportGet)},
		{Pattern: "GET /api/webapi/tasks/{id}/reports/{report_id}/export", Handler: http.HandlerFunc(c.handleReportExport)},
		{Pattern: "GET /api/webapi/reports", Handler: http.HandlerFunc(c.handleReportBySession)},
		{Pattern: "POST /api/webapi/session-kinds", Handler: http.HandlerFunc(c.handleSessionKinds)},
		{Pattern: "GET /api/webapi/usage", Handler: http.HandlerFunc(c.handleUsage)},
		{Pattern: "GET /api/webapi/task-list", Handler: http.HandlerFunc(c.handleTaskList)},
		{Pattern: "GET /api/webapi/vulns", Handler: http.HandlerFunc(c.handleGlobalVulns)},
		{Pattern: "PUT /api/webapi/vulns/{key}/triage", Handler: http.HandlerFunc(c.handleVulnTriagePut)},
		{Pattern: "GET /api/webapi/vulns/{key}/card", Handler: http.HandlerFunc(c.handleVulnCard)},
		{Pattern: "GET /api/webapi/vulns/{key}/card/curl", Handler: http.HandlerFunc(c.handleVulnCardCurl)},
		{Pattern: "POST /api/webapi/vulns/{key}/card/replay", Handler: http.HandlerFunc(c.handleVulnCardReplay)},
		{Pattern: "POST /api/webapi/vulns/{key}/card/retest", Handler: http.HandlerFunc(c.handleVulnCardRetest)},
		{Pattern: "POST /api/webapi/vulns/{key}/card/notify", Handler: http.HandlerFunc(c.handleVulnCardNotify)},
		{Pattern: "GET /api/webapi/vulns/{key}/card/notify/preview", Handler: http.HandlerFunc(c.handleVulnCardNotifyPreview)},
		{Pattern: "GET /api/webapi/vulns/{key}/card/export", Handler: http.HandlerFunc(c.handleVulnCardExport)},
		{Pattern: "POST /api/webapi/vulns/export", Handler: http.HandlerFunc(c.handleVulnExport)},
		{Pattern: "GET /api/webapi/vuln-sla", Handler: http.HandlerFunc(c.handleVulnSLAGet)},
		{Pattern: "PUT /api/webapi/vuln-sla", Handler: http.HandlerFunc(c.handleVulnSLAPut)},
		{Pattern: "GET /api/webapi/report-list", Handler: http.HandlerFunc(c.handleGlobalReportList)},
		{Pattern: "GET /api/webapi/overview", Handler: http.HandlerFunc(c.handleOverview)},
		{Pattern: "GET /api/webapi/assets", Handler: http.HandlerFunc(c.handleAssetList)},
		{Pattern: "GET /api/webapi/assets/{id}", Handler: http.HandlerFunc(c.handleAssetGet)},
		{Pattern: "PUT /api/webapi/assets/{id}", Handler: http.HandlerFunc(c.handleAssetPut)},
		{Pattern: "PUT /api/webapi/assets/{id}/credentials/{cid}", Handler: http.HandlerFunc(c.handleCredentialPut)},
		{Pattern: "DELETE /api/webapi/assets/{id}/credentials/{cid}", Handler: http.HandlerFunc(c.handleCredentialDelete)},
		{Pattern: "GET /api/webapi/assets/{id}/tasks", Handler: http.HandlerFunc(c.handleAssetTasks)},
		{Pattern: "PUT /api/webapi/assets/{id}/tasks/{task_id}", Handler: http.HandlerFunc(c.handleAssetLaunch)},
		{Pattern: "GET /api/webapi/assets/{id}/schedule", Handler: http.HandlerFunc(c.handleScheduleGet)},
		{Pattern: "PUT /api/webapi/assets/{id}/schedule", Handler: http.HandlerFunc(c.handleSchedulePut)},
		{Pattern: "DELETE /api/webapi/assets/{id}/schedule", Handler: http.HandlerFunc(c.handleScheduleDelete)},
		{Pattern: "GET /api/webapi/assets/{id}/schedule/runs", Handler: http.HandlerFunc(c.handleScheduleRuns)},
		{Pattern: "GET /api/webapi/assets/{id}/vulns", Handler: http.HandlerFunc(c.handleVulnList)},
		{Pattern: "GET /api/webapi/assets/{id}/vulns/{vid}", Handler: http.HandlerFunc(c.handleVulnGet)},
		{Pattern: "PUT /api/webapi/assets/{id}/vulns/{vid}", Handler: http.HandlerFunc(c.handleVulnTitle)},
		{Pattern: "PUT /api/webapi/assets/{id}/vulns/{vid}/members/{finding_id}", Handler: http.HandlerFunc(c.handleVulnMember)},
		{Pattern: "POST /api/webapi/assets/{id}/vulns/{vid}/merge", Handler: http.HandlerFunc(c.handleVulnMerge)},
		{Pattern: "GET /api/webapi/schedules", Handler: http.HandlerFunc(c.handleScheduleList)},
		{Pattern: "GET /api/webapi/schedule-runs/{run_id}/followups", Handler: http.HandlerFunc(c.handleScheduleRunFollowups)},
		{Pattern: "GET /api/webapi/proxies", Handler: http.HandlerFunc(c.handleProxyList)},
		{Pattern: "POST /api/webapi/proxies", Handler: http.HandlerFunc(c.handleProxyCreate)},
		{Pattern: "GET /api/webapi/proxies/{id}", Handler: http.HandlerFunc(c.handleProxyGet)},
		{Pattern: "PUT /api/webapi/proxies/{id}", Handler: http.HandlerFunc(c.handleProxyUpdate)},
		{Pattern: "DELETE /api/webapi/proxies/{id}", Handler: http.HandlerFunc(c.handleProxyDelete)},
		{Pattern: "POST /api/webapi/proxies/{id}/test", Handler: http.HandlerFunc(c.handleProxyTest)},
		{Pattern: "GET /api/webapi/settings/egress", Handler: http.HandlerFunc(c.handleEgressSettingsGet)},
		{Pattern: "PUT /api/webapi/settings/egress", Handler: http.HandlerFunc(c.handleEgressSettingsPut)},
		{Pattern: "GET /api/webapi/notify/wecom", Handler: http.HandlerFunc(c.handleNotifySettingsGet)},
		{Pattern: "PUT /api/webapi/notify/wecom", Handler: http.HandlerFunc(c.handleNotifySettingsPut)},
		{Pattern: "POST /api/webapi/notify/wecom/test", Handler: http.HandlerFunc(c.handleNotifyTest)},
		{Pattern: "GET /api/webapi/notifications", Handler: http.HandlerFunc(c.handleNotificationList)},
		{Pattern: "POST /api/webapi/notifications/{id}/confirm", Handler: http.HandlerFunc(c.handleNotificationConfirm)},
		{Pattern: "POST /api/webapi/notifications/{id}/dismiss", Handler: http.HandlerFunc(c.handleNotificationDismiss)},
		{Pattern: "POST /api/webapi/notifications/{id}/retry", Handler: http.HandlerFunc(c.handleNotificationRetry)},
		{Pattern: "GET /api/webapi/audit", Handler: http.HandlerFunc(c.handleAuditList)},
		{Pattern: "GET /api/webapi/approvals", Handler: http.HandlerFunc(c.handleApprovalList)},
		{Pattern: "GET /api/webapi/tasks/{id}/approvals", Handler: http.HandlerFunc(c.handleTaskApprovals)},
		{Pattern: "POST /api/webapi/approvals/{id}/resolve", Handler: http.HandlerFunc(c.handleApprovalResolve)},
		{Pattern: "GET /api/webapi/approvals/{id}/rule-draft", Handler: http.HandlerFunc(c.handleApprovalRuleDraft)},
		{Pattern: "GET /api/webapi/approval-rules", Handler: http.HandlerFunc(c.handleRuleList)},
		{Pattern: "POST /api/webapi/approval-rules", Handler: http.HandlerFunc(c.handleRuleCreate)},
		{Pattern: "POST /api/webapi/approval-rules/test", Handler: http.HandlerFunc(c.handleRuleTest)},
		{Pattern: "PUT /api/webapi/approval-rules/{id}", Handler: http.HandlerFunc(c.handleRuleUpdate)},
		{Pattern: "DELETE /api/webapi/approval-rules/{id}", Handler: http.HandlerFunc(c.handleRuleDelete)},
		{Pattern: "PUT /api/webapi/approval-builtins/{rule_id}", Handler: http.HandlerFunc(c.handleBuiltinPut)},
		{Pattern: "GET /api/webapi/gate-decisions", Handler: http.HandlerFunc(c.handleGateDecisionList)},
		{Pattern: "GET /api/webapi/judge", Handler: http.HandlerFunc(c.handleJudgeGet)},
		{Pattern: "PUT /api/webapi/judge", Handler: http.HandlerFunc(c.handleJudgePut)},
		{Pattern: "POST /api/webapi/judge/test", Handler: http.HandlerFunc(c.handleJudgeTest)},
		{Pattern: "GET /api/webapi/gate-decisions/{id}/rule-draft", Handler: http.HandlerFunc(c.handleGateRuleDraft)},
		// 用户管理（TENANCY §16.2，仅系统管理员；平台级，与所选工作区无关）。
		{Pattern: "GET /api/webapi/admin/users", Handler: http.HandlerFunc(c.handleAdminUserList)},
		{Pattern: "POST /api/webapi/admin/users", Handler: http.HandlerFunc(c.handleAdminUserCreate)},
		{Pattern: "GET /api/webapi/admin/users/{id}", Handler: http.HandlerFunc(c.handleAdminUserGet)},
		{Pattern: "PUT /api/webapi/admin/users/{id}", Handler: http.HandlerFunc(c.handleAdminUserUpdate)},
		{Pattern: "POST /api/webapi/admin/users/{id}/password", Handler: http.HandlerFunc(c.handleAdminUserPassword)},
		// 我的模型（TENANCY §13.5，按用户；与所选工作区无关）。
		{Pattern: "GET /api/webapi/me/models", Handler: http.HandlerFunc(c.handleMeModels)},
		{Pattern: "POST /api/webapi/me/models", Handler: http.HandlerFunc(c.handleMeModelCreate)},
		{Pattern: "PUT /api/webapi/me/models/{id}", Handler: http.HandlerFunc(c.handleMeModelUpdate)},
		{Pattern: "DELETE /api/webapi/me/models/{id}", Handler: http.HandlerFunc(c.handleMeModelDelete)},
		{Pattern: "POST /api/webapi/me/models/{id}/test", Handler: http.HandlerFunc(c.handleMeModelTest)},
		{Pattern: "GET /api/webapi/me/model", Handler: http.HandlerFunc(c.handleMeModelGet)},
		{Pattern: "PUT /api/webapi/me/model", Handler: http.HandlerFunc(c.handleMeModelSelect)},
		{Pattern: "GET /api/webapi/admin/model-users", Handler: http.HandlerFunc(c.handleAdminModelUsers)},
		{Pattern: "PUT /api/webapi/admin/platform-model/policy", Handler: http.HandlerFunc(c.handleAdminModelPolicy)},
	}
	// 全部租户视图下按路由分类处理（TENANCY §4.2、§7.2，见 route_tenancy.go）。
	for index := range routes {
		routes[index].Handler = c.withTenancy(routes[index].Pattern, routes[index].Handler)
	}
	return routes
}

func (c *Capability) RegisterNamespaces(_ *aop.NamespaceMux) error { return nil }

// Close 生命周期跟随原生 Capability.Close，关闭自有连接。
func (c *Capability) Close(_ context.Context) error {
	c.stopScheduler()
	c.stopNotifier()
	c.stopAutoVerify()
	if c.store != nil {
		notifyCapabilities.Delete(c.store)
		return c.store.Close()
	}
	return nil
}

var _ webservice.Capability = (*Capability)(nil)
