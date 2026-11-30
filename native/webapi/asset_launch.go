package webapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"

	aop "github.com/chainreactors/cyber/aop"
	types "github.com/chainreactors/cyber/core/types"
	managementapi "github.com/chainreactors/cyber/pkg/web/api"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/uptrace/bun"
)

// 与前端 lib/session-agent.ts 相同的节点能力标志：只选明确提供 webapi_http 的节点；
// 本机受控模型节点 Run 预算固定 3（同前端 handleSendMessage）。
const (
	webapiHTTPCapability = "wscyber.webapi-http.v1"
	localModelCapability = "wscyber.local-model.v1"
	localModelMaxTurns   = 3
)

// sessionLauncher 是从资产发起任务所需的原生会话能力；生产实现包装管理 API
// （Routes 时注入），测试可替换。
type sessionLauncher interface {
	Agents() []*types.AgentView
	// Session 读已存在会话；不存在返回 (nil, nil)。
	Session(ctx context.Context, sessionID string) (*aop.Session, error)
	OpenSession(ctx context.Context, requestID string, request *aop.OpenSessionRequest) (*aop.OpenSessionResponse, error)
	RunTurn(ctx context.Context, requestID string, request *aop.RunTurnRequest) (*aop.RunTurnResponse, error)
	// UserTurn 判断会话里是否已有用户首条消息（Run 已被接受）。
	UserTurn(ctx context.Context, sessionID string) (turnID string, found bool, err error)
	// SessionRunning 判断会话是否仍有进行中的轮次（周期调度“上一次仍在运行”与并发计数用）。
	SessionRunning(ctx context.Context, sessionID string) (bool, error)
	// TurnEnded 判断会话事件里是否至少有一个 TurnEnded（计划后续“研究已结束”判定用）。
	TurnEnded(ctx context.Context, sessionID string) (bool, error)
	// DeleteSession 删除原生会话（连带其事件）；会话已不存在返回 (false, nil)，便于失败后重试续删。
	DeleteSession(ctx context.Context, sessionID string) (deleted bool, err error)
}

type apiLauncher struct{ api *managementapi.API }

func (l apiLauncher) Agents() []*types.AgentView {
	return l.api.ListAgents(&types.ListAgentsRequest{}).GetAgents()
}

func (l apiLauncher) Session(ctx context.Context, sessionID string) (*aop.Session, error) {
	if l.api.Sessions == nil {
		return nil, managementapi.Errorf(managementapi.CodeFailedPrecondition, "会话服务不可用")
	}
	response, err := l.api.Sessions.GetSession(ctx, &types.GetSessionRequest{SessionId: sessionID})
	if managementapi.ErrorCode(err) == managementapi.CodeNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return response.GetSession().GetSession(), nil
}

func (l apiLauncher) OpenSession(ctx context.Context, requestID string, request *aop.OpenSessionRequest) (*aop.OpenSessionResponse, error) {
	if l.api.Sessions == nil {
		return nil, managementapi.Errorf(managementapi.CodeFailedPrecondition, "会话服务不可用")
	}
	return l.api.Sessions.OpenSession(ctx, requestID, request)
}

func (l apiLauncher) RunTurn(ctx context.Context, requestID string, request *aop.RunTurnRequest) (*aop.RunTurnResponse, error) {
	if l.api.Sessions == nil {
		return nil, managementapi.Errorf(managementapi.CodeFailedPrecondition, "会话服务不可用")
	}
	return l.api.Sessions.RunTurn(ctx, requestID, request)
}

func (l apiLauncher) DeleteSession(ctx context.Context, sessionID string) (bool, error) {
	if l.api.Sessions == nil {
		return false, managementapi.Errorf(managementapi.CodeFailedPrecondition, "会话服务不可用")
	}
	response, err := l.api.Sessions.DeleteSession(ctx, &types.DeleteSessionRequest{RequestId: randomRequestID("wa-delete-"), SessionId: sessionID})
	if err != nil {
		return false, err
	}
	if rejected := response.GetRejected(); rejected != nil {
		if rejected.GetCode() == "NOT_FOUND" {
			return false, nil
		}
		return false, fmt.Errorf("删除会话被拒绝（%s：%s）", rejected.GetCode(), rejected.GetMessage())
	}
	if response.GetAccepted() == nil {
		return false, errors.New("删除会话无结果")
	}
	return true, nil
}

// 首条用户消息在 Run 接受时先于 Agent 执行持久化，位于会话最前部。
const userTurnScanLimit = 500

func (l apiLauncher) UserTurn(ctx context.Context, sessionID string) (string, bool, error) {
	if l.api.Sessions == nil {
		return "", false, managementapi.Errorf(managementapi.CodeFailedPrecondition, "会话服务不可用")
	}
	response, err := l.api.Sessions.ListEvents(ctx, &aop.ListEventsRequest{SessionId: sessionID, Limit: userTurnScanLimit})
	if err != nil {
		return "", false, err
	}
	for _, delivery := range response.GetEvents() {
		event := delivery.GetEvent()
		if message := event.GetMessage(); message != nil && message.GetRole() == "user" {
			return event.GetTurnId(), true, nil
		}
	}
	return "", false, nil
}

// sessionRunningPage 是扫描会话事件判定进行中轮次的分页大小。
const sessionRunningPage = 1000

// SessionRunning 依据原生会话状态判定“仍在运行”，三者同时成立才算：
//  1. 会话存在；
//  2. 会话绑定节点当前在线且 AgentView.Busy（原生 Agent 池中该连接有已派发未结束的轮次）；
//  3. 持久化事件里存在已开始（用户消息或 TurnStarted）但没有 TurnEnded 的轮次。
//
// 原生 RunTurn 先持久化用户消息再派发，轮次结束（含断连/派发失败/取消）由运行时写 TurnEnded。
// Hub 重启后旧轮次可能缺 TurnEnded，但重连后的节点连接不再 Busy，故条件 2 避免永久误判为运行中。
func (l apiLauncher) SessionRunning(ctx context.Context, sessionID string) (bool, error) {
	session, err := l.Session(ctx, sessionID)
	if err != nil || session == nil {
		return false, err
	}
	node := findAgent(l.Agents(), session.GetNodeId())
	if node == nil || !node.GetBusy() {
		return false, nil
	}
	turns := newTurnEvents()
	err = l.scanEvents(ctx, sessionID, func(event *aop.Event) bool {
		turns.observe(event)
		return true
	})
	return turns.openTurns() > 0, err
}

// turnEvents 按持久化事件汇总轮次：已开始（用户消息或 TurnStarted）未结束（TurnEnded）的轮次与是否出现过
// TurnEnded。Goal 评估循环（M3）的多轮共用一个 turn_id，中间轮次不发 TurnStarted/TurnEnded，
// 只在整个循环结束时发一次 TurnEnded（agent/session executeRun 包住 RunWithEval），故判定不变。
type turnEvents struct {
	open  map[string]bool
	ended bool
}

func newTurnEvents() *turnEvents { return &turnEvents{open: map[string]bool{}} }

func (t *turnEvents) observe(event *aop.Event) {
	if event.GetTurnEnded() != nil {
		t.ended = true
	}
	turnID := event.GetTurnId()
	if turnID == "" {
		return
	}
	switch {
	case event.GetTurnEnded() != nil:
		delete(t.open, turnID)
	case event.GetTurnStarted() != nil:
		t.open[turnID] = true
	case event.GetMessage() != nil && event.GetMessage().GetRole() == "user":
		t.open[turnID] = true
	}
}

func (t *turnEvents) openTurns() int { return len(t.open) }

// TurnEnded 判断会话持久化事件里是否至少有一个 TurnEnded（计划后续“研究已结束”判定用）。
func (l apiLauncher) TurnEnded(ctx context.Context, sessionID string) (bool, error) {
	session, err := l.Session(ctx, sessionID)
	if err != nil || session == nil {
		return false, err
	}
	turns := newTurnEvents()
	err = l.scanEvents(ctx, sessionID, func(event *aop.Event) bool {
		turns.observe(event)
		return !turns.ended
	})
	return turns.ended, err
}

// scanEvents 按页顺序读取会话持久化事件，visit 返回 false 时提前结束。
func (l apiLauncher) scanEvents(ctx context.Context, sessionID string, visit func(*aop.Event) bool) error {
	cursor := ""
	for {
		response, err := l.api.Sessions.ListEvents(ctx, &aop.ListEventsRequest{SessionId: sessionID, AfterCursor: cursor, Limit: sessionRunningPage})
		if err != nil {
			return err
		}
		for _, delivery := range response.GetEvents() {
			if !visit(delivery.GetEvent()) {
				return nil
			}
		}
		if len(response.GetEvents()) < sessionRunningPage || response.GetNextCursor() == "" || response.GetNextCursor() == cursor {
			return nil
		}
		cursor = response.GetNextCursor()
	}
}

// AssetLaunchOptions 覆盖资产默认值；空串＝用资产的 objective/scope/approval。
type AssetLaunchOptions struct {
	Objective string `json:"objective"`
	Scope     string `json:"scope"`
	Approval  string `json:"approval"`
	// EgressProxy 覆盖新任务的出口代理设置（PX1）；省略＝拷贝资产设置。已存在的任务不改。
	EgressProxy *EgressSetting `json:"egress_proxy,omitempty"`
}

// AssetLaunchProgress 如实记录已完成到哪一步。
type AssetLaunchProgress struct {
	TaskCreated   bool `json:"task_created"`
	SessionOpened bool `json:"session_opened"`
	TurnStarted   bool `json:"turn_started"`
}

// AssetLaunchResult 是发起结果（成功或部分完成）。
type AssetLaunchResult struct {
	AssetID   string              `json:"asset_id"`
	Task      *Task               `json:"task"`
	SessionID string              `json:"session_id"`
	NodeID    string              `json:"node_id"`
	TurnID    string              `json:"turn_id"`
	Progress  AssetLaunchProgress `json:"progress"`
	// Created=本次新建任务；Idempotent=本次调用前已全部完成，未做任何动作。
	Created    bool `json:"created"`
	Idempotent bool `json:"idempotent"`
}

// AssetLaunchError 带 HTTP 状态、失败阶段与已完成进度；重试同一 task_id 续完。
type AssetLaunchError struct {
	Status int
	Stage  string // validate | task | first_message | select_node | open_session | run_turn
	Msg    string
	Result *AssetLaunchResult
}

func (e *AssetLaunchError) Error() string { return e.Msg }

func launchFail(status int, stage, message string, result *AssetLaunchResult) *AssetLaunchError {
	return &AssetLaunchError{Status: status, Stage: stage, Msg: message, Result: result}
}

func randomRequestID(prefix string) string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// taskLaunchLock 按 task_id 串行化同进程内并发发起，避免重复 Open/Run。
func (c *Capability) taskLaunchLock(taskID string) func() {
	value, _ := c.launchLocks.LoadOrStore(taskID, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// LaunchAssetTask 从资产一次完成：建任务（含策略与资产关联）→ Open → Run（首条消息附
// 测试账号与禁止行为块）。按 task_id 幂等：已完成的步骤不重复；失败返回 *AssetLaunchError
// 说明阶段与进度，同 task_id 重试续完。供 HTTP 与周期调度共用。
func (c *Capability) LaunchAssetTask(ctx context.Context, assetID, taskID string, opts AssetLaunchOptions) (*AssetLaunchResult, error) {
	if err := validPathID(assetID); err != nil {
		return nil, launchFail(http.StatusBadRequest, "validate", "资产 id 非法", nil)
	}
	if err := validPathID(taskID); err != nil {
		return nil, launchFail(http.StatusBadRequest, "validate", "任务 id 非法", nil)
	}
	opts.Scope, opts.Approval = strings.TrimSpace(opts.Scope), strings.TrimSpace(opts.Approval)
	if opts.Scope != "" && opts.Scope != ScopeOrigins && opts.Scope != ScopeUnrestricted {
		return nil, launchFail(http.StatusBadRequest, "validate", "scope 只能是 origins 或 unrestricted", nil)
	}
	if opts.Approval != "" && opts.Approval != ApprovalOff && opts.Approval != ApprovalHighRisk && opts.Approval != ApprovalAll {
		return nil, launchFail(http.StatusBadRequest, "validate", "approval 只能是 off、high_risk 或 all", nil)
	}
	if opts.EgressProxy != nil {
		setting, err := validateEgressSetting(opts.EgressProxy, true)
		if err != nil {
			return nil, launchFail(http.StatusBadRequest, "validate", err.Error(), nil)
		}
		opts.EgressProxy = &setting
	}
	unlock := c.taskLaunchLock(taskID)
	defer unlock()

	asset, err := c.store.assetModel(ctx, assetID)
	if err != nil {
		return nil, launchFail(http.StatusInternalServerError, "task", "读取资产失败", nil)
	}
	if asset == nil {
		return nil, launchFail(http.StatusNotFound, "validate", "资产不存在", nil)
	}
	result := &AssetLaunchResult{AssetID: assetID}

	// 1. 任务 + 策略 + 关联（单事务）。已存在且属于本资产则原样沿用，不按当前资产重算。
	existing, err := c.store.Get(ctx, taskID)
	if err != nil {
		return nil, launchFail(http.StatusInternalServerError, "task", "读取任务失败", nil)
	}
	knownInfo := composeAssetKnownInfo(asset)
	objective := opts.Objective
	if strings.TrimSpace(objective) == "" {
		objective = asset.Objective
	}
	scope, approval := asset.Scope, asset.Approval
	if opts.Scope != "" {
		scope = opts.Scope
	}
	if opts.Approval != "" {
		approval = opts.Approval
	}
	origins, err := decodeOrigins(asset.OriginsJSON)
	if err != nil {
		return nil, launchFail(http.StatusInternalServerError, "task", "资产 origins 损坏", nil)
	}
	if existing == nil {
		if strings.TrimSpace(objective) == "" {
			return nil, launchFail(http.StatusBadRequest, "validate", "资产未设默认目标，请求也未提供 objective", nil)
		}
		if len(origins) == 0 {
			return nil, launchFail(http.StatusBadRequest, "validate", "资产没有授权 origin", nil)
		}
		if err := validPolicy(scope, approval); err != nil {
			return nil, launchFail(http.StatusBadRequest, "validate", err.Error(), nil)
		}
	}
	// 资产默认研究场景（M1）拷贝到新任务；资产无记录＝任务也用默认（不写记录）。
	var scenario *taskScenarioModel
	if existing == nil {
		assetScenario, err := readValue(ctx, c.store, func(ctx context.Context, db bun.IDB) (*assetScenarioModel, error) {
			return assetScenarioModelOf(ctx, db, assetID)
		})
		if err != nil {
			return nil, launchFail(http.StatusInternalServerError, "task", "读取资产研究场景失败", nil)
		}
		if assetScenario != nil {
			scenario = &taskScenarioModel{Scenario: assetScenario.Scenario, DoneCriteria: assetScenario.DoneCriteria, MaxRounds: assetScenario.MaxRounds}
		}
	}
	// 出口代理设置（PX1）：发起时覆盖，否则拷贝资产设置（同 scope/approval/场景：新建时拷贝，之后不随资产重算）。
	egress := opts.EgressProxy
	if existing == nil && egress == nil {
		assetEgress, err := c.store.assetEgress(ctx, assetID)
		if err != nil {
			return nil, launchFail(http.StatusInternalServerError, "task", "读取资产出口设置失败", nil)
		}
		egress = &assetEgress
	}
	task, created, err := c.store.createAssetTask(ctx, assetID, taskID, knownInfo, objective, origins, scope, approval, scenario, egress)
	if errors.Is(err, errAssetTaskOther) {
		return nil, launchFail(http.StatusConflict, "task", errAssetTaskOther.Error(), nil)
	}
	if errors.Is(err, errIDTaken) {
		return nil, launchFail(http.StatusConflict, "task", errIDTaken.Error(), nil)
	}
	if errors.Is(err, errEgressProxyMissing) {
		return nil, launchFail(http.StatusBadRequest, "validate", err.Error(), nil)
	}
	if err != nil {
		return nil, launchFail(http.StatusInternalServerError, "task", "保存任务失败", nil)
	}
	result.Created = created
	if created {
		c.auditTaskCreate(ctx, task, assetID, scope, approval)
	}
	result.Progress.TaskCreated = true
	result.SessionID = task.InitialSessionID
	if decorated, err := c.store.withPolicy(ctx, task); err == nil {
		result.Task = decorated
	} else {
		result.Task = task
	}

	// 2–4. 会话：已存在沿用原绑定节点；首条消息（解密测试账号）在 Open 前组装，密钥问题不留下空会话。
	// 研究会话走 Goal 评估循环（M3 持续探索）：完成标准与最大轮数在 Run 前读库。
	started, err := c.startSession(ctx, task.InitialSessionID, "任务", func() (string, error) { return c.assetFirstMessage(ctx, asset, task) }, result,
		func() (*types.AgentRunOptions, error) { return c.store.researchRunOptions(ctx, task.ID) })
	if err != nil {
		return result, err
	}
	result.Idempotent = started && !created
	return result, nil
}

// startSession 是服务端启动原生会话的公共步骤（资产发起任务与计划后续共用），按 sessionID 幂等：
// 会话已存在则沿用原绑定节点、不再 Open；会话里已有用户消息即视为已启动，不再 Run（返回 started=true）。
// 否则组装首条消息 → 选节点（在线且提供 webapi_http，按 node_id 取第一个；本机模型须已配置）→ Open → Run。
// subject 是失败文案里“已保存”的对象（任务/验证/复测）；失败返回 *AssetLaunchError（阶段与进度写入 result）。
// runOptions 非空（仅任务研究会话）时 RunTurn 带 AgentRunOptions 走 Goal 评估循环；本机受控模型节点不带
// （脚本模型不能充当评估器），验证/复测会话传 nil。
func (c *Capability) startSession(ctx context.Context, sessionID, subject string, buildMessage func() (string, error), result *AssetLaunchResult, runOptions func() (*types.AgentRunOptions, error)) (bool, error) {
	if c.launcher == nil {
		return false, launchFail(http.StatusServiceUnavailable, "open_session", "会话服务不可用，"+subject+"已保存但未启动；可重试", result)
	}
	session, err := c.launcher.Session(ctx, sessionID)
	if err != nil {
		return false, launchFail(http.StatusInternalServerError, "open_session", "暂不能核对原生会话状态，"+subject+"已保存；可重试（不会重复 Open）", result)
	}
	agents := c.launcher.Agents()
	if session != nil {
		result.Progress.SessionOpened = true
		result.NodeID = session.GetNodeId()
		turnID, found, err := c.launcher.UserTurn(ctx, sessionID)
		if err != nil {
			return false, launchFail(http.StatusInternalServerError, "run_turn", "暂不能核对首条消息是否已发送，"+subject+"与会话已就绪；可重试（不会盲发新 Run）", result)
		}
		if found {
			result.Progress.TurnStarted = true
			result.TurnID = turnID
			return true, nil
		}
	}

	message, err := buildMessage()
	if err != nil {
		return false, launchFail(http.StatusInternalServerError, "first_message", err.Error(), result)
	}

	// 会话用所有者的模型（TENANCY §13.2）：已有会话＝会话所有者，新会话＝身份代表的所有者（本人/记录所有者/后台对象所有者）。
	// 无所有者（访问密钥、未回填旧数据）＝最早的管理员（其节点即 P6c 之前唯一的正式节点）。
	// 所有者停用或无可用模型 → 不发起（409 no_model；后台据此记失败）。只在装了模型节点管理器时检查（fixture/单测沿用旧行为）。
	owner := sessionOwner(ctx)
	if session != nil {
		if scope, err := c.store.sessionScope(ctx, sessionID); err == nil && scope.OwnerID != "" {
			owner = scope.OwnerID
		}
	}
	if c.modelNodes() != nil {
		if reason, err := c.ownerCanRun(ctx, owner); err != nil {
			return false, launchFail(http.StatusInternalServerError, "select_node", "暂不能核对所有者的模型配置，"+subject+"已保存但未启动；可重试", result)
		} else if reason == runNoModel {
			return false, noModelLaunchFail(ctx, owner, subject, result)
		} else if reason == runOwnerDisabled {
			return false, launchFail(http.StatusConflict, "no_model", noModelOwnerUnavail+"；"+subject+"已保存但未启动", result)
		}
	}
	var node *types.AgentView
	if session != nil {
		node = findAgent(agents, session.GetNodeId())
		if node == nil && c.modelNodes() != nil && owner != "" {
			// 节点按需启动（§13.4）：已存在会话找不到节点时先拉起所有者节点（Hub 重启后旧会话）。
			if nodeID, err := c.modelNodes().Ensure(ctx, owner); err == nil && nodeID == session.GetNodeId() {
				node = findAgent(c.launcher.Agents(), nodeID)
			}
		}
		if node == nil {
			return false, launchFail(http.StatusConflict, "run_turn", "会话绑定的节点 "+session.GetNodeId()+" 当前不在线，"+subject+"与会话已保存但未启动；节点上线后重试", result)
		}
	} else {
		var nodeID string
		node, nodeID, err = c.nodeForOwner(ctx, owner, agents)
		if err != nil {
			return false, launchFail(http.StatusConflict, "select_node", "所有者的模型节点 "+nodeID+" 未能启动，"+subject+"已保存但未启动；可重试", result)
		}
		if node == nil {
			return false, launchFail(http.StatusConflict, "select_node", "当前没有已提供 webapi_http 工具的在线节点，"+subject+"已保存但未启动；请先启动或连接模型节点后重试", result)
		}
	}
	if hasCapability(node, localModelCapability) && (strings.TrimSpace(node.GetStatus().GetProvider()) == "" || strings.TrimSpace(node.GetStatus().GetModel()) == "") {
		return false, launchFail(http.StatusConflict, "select_node", "本机模型节点尚未配置模型，"+subject+"已保存但未启动；请在设置中配置模型后重试", result)
	}
	result.NodeID = node.GetHello().GetNodeId()
	if session == nil {
		response, err := c.launcher.OpenSession(ctx, randomRequestID("wa-open-"), &aop.OpenSessionRequest{SessionId: sessionID, NodeId: result.NodeID})
		if err != nil {
			return false, launchFail(http.StatusBadGateway, "open_session", "创建原生会话失败："+err.Error(), result)
		}
		if rejected := response.GetRejected(); rejected != nil || response.GetAccepted() == nil {
			return false, rejectionFail("open_session", "创建原生会话被拒绝", subject, rejected, result)
		}
		result.Progress.SessionOpened = true
	}

	maxTurns := uint32(0)
	localModel := hasCapability(node, localModelCapability)
	if localModel {
		maxTurns = localModelMaxTurns
	}
	var extensions []*anypb.Any
	if runOptions != nil && !localModel {
		options, err := runOptions()
		if err != nil {
			return false, launchFail(http.StatusInternalServerError, "run_turn", "读取持续探索设置失败，"+subject+"与会话已保存但未启动；可重试", result)
		}
		if extensions, err = packRunOptions(options); err != nil {
			return false, launchFail(http.StatusInternalServerError, "run_turn", "组装持续探索设置失败，"+subject+"与会话已保存但未启动；可重试", result)
		}
	}
	turnID := randomRequestID("")
	run, err := c.launcher.RunTurn(ctx, randomRequestID("wa-run-"), &aop.RunTurnRequest{
		SessionId: sessionID, TurnId: turnID, MaxTurns: maxTurns, Extensions: extensions,
		Input: &aop.Message{Id: randomRequestID(""), Role: "user", Content: []*aop.Content{{Value: &aop.Content_Text{Text: &aop.TextContent{Text: message}}}}},
	})
	if err != nil {
		return false, launchFail(http.StatusBadGateway, "run_turn", "发送首条消息失败："+err.Error(), result)
	}
	if rejected := run.GetRejected(); rejected != nil || run.GetAccepted() == nil {
		return false, rejectionFail("run_turn", "首条消息被拒绝", subject, rejected, result)
	}
	result.Progress.TurnStarted = true
	result.TurnID = run.GetAccepted().GetTurnId()
	return false, nil
}

func rejectionFail(stage, prefix, subject string, rejected *aop.Rejection, result *AssetLaunchResult) *AssetLaunchError {
	code, detail := rejected.GetCode(), rejected.GetMessage()
	status := http.StatusBadGateway
	message := fmt.Sprintf("%s（%s：%s），%s已保存；可重试", prefix, code, detail, subject)
	if code == string(managementapi.CodeUnavailable) {
		status = http.StatusConflict
		message = prefix + "：节点不在线，" + subject + "已保存但未启动；节点上线后重试"
	}
	return launchFail(status, stage, message, result)
}

func hasCapability(agent *types.AgentView, capability string) bool {
	for _, value := range agent.GetHello().GetCapabilities() {
		if value == capability {
			return true
		}
	}
	return false
}

func findAgent(agents []*types.AgentView, nodeID string) *types.AgentView {
	for _, agent := range agents {
		if agent.GetHello().GetNodeId() == nodeID && nodeID != "" {
			return agent
		}
	}
	return nil
}

// pickWebAPINode 同前端 findWebApiHttpNode：在线且提供 webapi_http；服务端无“当前选中”，
// 按 node_id 排序取第一个保证确定性。
func pickWebAPINode(agents []*types.AgentView) *types.AgentView {
	capable := []*types.AgentView{}
	for _, agent := range agents {
		if agent.GetHello().GetNodeId() != "" && hasCapability(agent, webapiHTTPCapability) {
			capable = append(capable, agent)
		}
	}
	sort.Slice(capable, func(i, j int) bool { return capable[i].GetHello().GetNodeId() < capable[j].GetHello().GetNodeId() })
	if len(capable) == 0 {
		return nil
	}
	return capable[0]
}

// webAPIFirstMessage 与前端 useChatSession.ts webApiFirstMessage 逐行一致。
func webAPIFirstMessage(task *Task) []string {
	scope := ScopeOrigins
	if task.Policy != nil {
		scope = task.Policy.Scope
	}
	lines := []string{
		"开始探索任务。",
		"",
		"目标／已知信息：" + task.KnownInfo,
		"希望达到的目标：" + task.Objective,
		"",
		scopeMessage(scope, false),
	}
	for _, origin := range task.Origins {
		lines = append(lines, "- "+origin)
	}
	return append(lines, "", "提示：需要发送 HTTP 请求时，优先使用 webapi_http 工具以留存请求/响应证据（此提示不构成额外授权）。")
}

// assetFirstMessage = 前端首条消息 + 测试账号占位符块 + 禁止行为块。
// 有 secret 的账号仍先解密一次（credentialResolver），但不把明文写进消息；密钥缺失/损坏仍在 first_message 阶段失败。
func (c *Capability) assetFirstMessage(ctx context.Context, asset *assetModel, task *Task) (string, error) {
	policy, err := c.store.policyForTask(ctx, task.ID)
	if err != nil {
		return "", err
	}
	current := *task
	current.Policy = &policy
	lines := webAPIFirstMessage(&current)
	resolver, err := loadCredentialResolverForAsset(ctx, c.store, c.secrets, asset.ID)
	if err != nil {
		return "", err
	}
	if accounts := resolver.credentialMessageLines(); len(accounts) > 0 {
		lines = append(lines, "")
		lines = append(lines, accounts...)
	}
	if forbidden := strings.TrimSpace(asset.Forbidden); forbidden != "" {
		lines = append(lines, "", "禁止行为（提示词约束，非拦截）：", forbidden)
	}
	return strings.Join(lines, "\n"), nil
}
