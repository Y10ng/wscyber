package webapi

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"

	provider "github.com/chainreactors/cyber/agent/provider"
	"github.com/chainreactors/cyber/core/types"

	webservice "github.com/chainreactors/cyber/pkg/web/service"
)

// 模型节点按所有者（native/TENANCY.md §13.4 方案 C）在 webapi 侧的接线：
//   - ModelNodes 是 Hub 注入的节点管理器（cmd/wscyber-hub）：Ensure 启动/找到用户的进程内模型节点，Reload 让节点
//     重新解析所有者生效档（只影响之后的轮次），Owner 反查节点所有者；
//   - 服务端发起会话（任务/验证/复测/报告/计划/自动验证）一律开在会话所有者的节点上；
//   - 无可用模型 → 交互入口 409 no_model（“请先在「我的模型」里配置模型”），后台（计划、自动验证）记失败。

// ModelNodes 是 Hub 注入的模型节点管理器（未注入＝旧单节点行为：按名册挑 webapi_http 节点）。
type ModelNodes interface {
	// Ensure 返回用户的模型节点 ID；节点未运行则启动并等到出现在名册（有上限）。
	Ensure(ctx context.Context, userID string) (string, error)
	// Reload 让用户节点按其生效档重新应用 Provider（节点未运行时什么都不做）。
	Reload(ctx context.Context, userID string)
	// Owner 返回节点所属用户；不是用户模型节点（外部节点）返回 ""。
	Owner(nodeID string) string
	// Running 返回运行中的节点的所有者列表（平台默认变化时逐个 Reload）。
	Running() []string
}

// noModelMessage 是交互入口的提示（§13.1、§15.5）。
const (
	noModelMessage      = "请先在「我的模型」里配置模型"
	noModelOwnerMessage = "所有者没有可用模型，请所有者先在「我的模型」里配置模型"
	noModelOwnerUnavail = "所有者已停用，不能代其使用模型"
)

type modelNodeSlot struct {
	mu    sync.RWMutex
	nodes ModelNodes
	// endpointRule 限定个人档可用的连接（本机受控验收模式只允许启动参数给的模拟端点）；nil＝不限。
	endpointRule func(baseURL, providerName, proxy string) error
}

var capabilityModelNodes sync.Map // *Capability → *modelNodeSlot（不扩大 Capability 结构体的零值语义）

func (c *Capability) modelSlot() *modelNodeSlot {
	value, _ := capabilityModelNodes.LoadOrStore(c, &modelNodeSlot{})
	return value.(*modelNodeSlot)
}

// SetModelNodes 注入节点管理器（Hub 正式/演示模型节点模式在 host 服务前调用）。
func (c *Capability) SetModelNodes(nodes ModelNodes) {
	slot := c.modelSlot()
	slot.mu.Lock()
	slot.nodes = nodes
	slot.mu.Unlock()
	// OpenSession 节点归属（§13.4）：装入认证组件（Hub 装入的那个）。
	c.authMu.Lock()
	svc := c.authSvc
	c.authMu.Unlock()
	if svc != nil {
		svc.SetNodeAuthorizer(c.AllowNode)
	}
}

// SetModelEndpointRule 限定个人档的连接（演示/验收模式：只允许本机模拟端点；保存时校验，不等节点应用失败）。
func (c *Capability) SetModelEndpointRule(rule func(baseURL, providerName, proxy string) error) {
	slot := c.modelSlot()
	slot.mu.Lock()
	slot.endpointRule = rule
	slot.mu.Unlock()
}

func (c *Capability) checkModelEndpoint(in modelProfileInput) error {
	slot := c.modelSlot()
	slot.mu.RLock()
	rule := slot.endpointRule
	slot.mu.RUnlock()
	if rule == nil {
		return nil
	}
	if err := rule(in.BaseURL, in.Provider, in.Proxy); err != nil {
		return errors.New("本 Hub 为本机受控验收模式：模型只能是 openai 兼容、地址为启动参数给定的本机模拟端点、不设代理")
	}
	return nil
}

func (c *Capability) modelNodes() ModelNodes {
	slot := c.modelSlot()
	slot.mu.RLock()
	defer slot.mu.RUnlock()
	return slot.nodes
}

// ResolveModel 是节点 Profile 的“期望配置”来源（Hub 节点管理器调用）：用户生效档的引擎配置；无可用模型返回空配置。
func (c *Capability) ResolveModel(ctx context.Context, userID string) (provider.ProviderConfig, error) {
	effective, err := c.resolveEffective(ctx, userID)
	if err != nil {
		return provider.ProviderConfig{}, err
	}
	if !effective.available() {
		return provider.ProviderConfig{}, nil
	}
	return cloneProviderConfig(effective.Config), nil
}

// UserModelNodeID 返回（必要时分配）用户的模型节点 ID（Hub 节点管理器调用）。
func (c *Capability) UserModelNodeID(ctx context.Context, userID string) (string, error) {
	// 旧 cyber.yaml 导入推迟到首个管理员出现（§13.7）：管理员在 Hub 运行中由 CLI 建出时，在其节点首次启动前补上。
	if _, err := c.CompleteModelImport(ctx); err != nil {
		log.Printf("webapi 模型配置导入：补复制首个管理员个人档失败：%v", err)
	}
	row, err := c.store.ensureUserModel(scanCtx(ctx), userID)
	if err != nil {
		return "", err
	}
	return row.NodeID, nil
}

// RecentModelUsers 返回近 days 天有会话的用户（Hub 启动时预启动其节点，§13.4）。
func (c *Capability) RecentModelUsers(ctx context.Context, since string) ([]string, error) {
	var users []string
	err := c.store.queryRows(scanCtx(ctx), func(rows *sql.Rows) error {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		users = append(users, id)
		return nil
	}, `SELECT DISTINCT s.owner_user_id FROM chat_sessions s JOIN users u ON u.id = s.owner_user_id
WHERE s.owner_user_id IS NOT NULL AND s.owner_user_id <> '' AND NOT u.disabled AND s.updated_at >= ? ORDER BY 1`, since)
	return users, err
}

// UserActive：用户存在且未停用（节点管理器拒绝新轮次用）。
func (c *Capability) UserActive(ctx context.Context, userID string) (bool, error) {
	if strings.TrimSpace(userID) == "" {
		return false, nil
	}
	return c.store.ownerAvailable(ctx, userID)
}

// reloadUserModel 在个人档/当前档变化提交后通知该用户节点（只影响之后的轮次）。
func (c *Capability) reloadUserModel(ctx context.Context, userID string) {
	if nodes := c.modelNodes(); nodes != nil {
		nodes.Reload(context.WithoutCancel(ctx), userID)
	}
}

// ReloadPlatformUsers 在平台默认档或允许开关变化后通知所有运行中的节点（各自重新解析；只有在用平台默认的会变）。
func (c *Capability) ReloadPlatformUsers(ctx context.Context) {
	nodes := c.modelNodes()
	if nodes == nil {
		return
	}
	for _, userID := range nodes.Running() {
		nodes.Reload(context.WithoutCancel(ctx), userID)
	}
}

// sessionOwner 返回服务端新会话的所有者：显式身份的 OwnerID（管理员按记录操作＝记录所有者、后台＝对象所有者）→ UserID（本人）。
// 访问密钥（system 无所有者）返回 ""。
func sessionOwner(ctx context.Context) string {
	identity, ok := webservice.IdentityFrom(ctx)
	if !ok {
		return ""
	}
	if identity.OwnerID != "" {
		return identity.OwnerID
	}
	return identity.UserID
}

// 后台/发起前的所有者可运行判定（ownerCanRun 的结果）。
const (
	runOK            = ""
	runOwnerDisabled = "owner_unavailable"
	runNoModel       = "no_model"
)

// ownerCanRun 判断会话所有者能否用模型发起新会话（§13.2、§15.6）：所有者为空＝最早的管理员（无主数据）；用户停用/不存在
// → owner_unavailable；没有可用模型 → no_model。没有任何管理员且所有者为空（未建号的库）→ 不检查（runOK）。
func (c *Capability) ownerCanRun(ctx context.Context, ownerID string) (string, error) {
	if strings.TrimSpace(ownerID) == "" {
		first, err := c.store.firstAdmin(ctx)
		if err != nil {
			return runOK, err
		}
		if first == "" {
			// 还没有管理员（新装、只用访问密钥）：无主节点用平台默认档。
			config, err := c.platformActiveConfig(ctx)
			if err != nil {
				return runOK, err
			}
			if strings.TrimSpace(config.Model) == "" || strings.TrimSpace(config.APIKey) == "" {
				return runNoModel, nil
			}
			return runOK, nil
		}
		ownerID = first
	}
	active, err := c.store.ownerAvailable(ctx, ownerID)
	if err != nil {
		return runOK, err
	}
	if !active {
		return runOwnerDisabled, nil
	}
	effective, err := c.resolveEffective(ctx, ownerID)
	if err != nil {
		return runOK, err
	}
	if !effective.available() {
		return runNoModel, nil
	}
	return runOK, nil
}

// nodeForOwner 返回服务端新会话应开在的节点：有节点管理器时开在所有者节点（Ensure）；所有者为空时开在首个管理员的
// 节点（访问密钥/无主数据，与 P6c 之前“唯一正式节点”一致）；无管理器时退回按名册挑节点（fixture/测试）。
func (c *Capability) nodeForOwner(ctx context.Context, ownerID string, agents []*types.AgentView) (*types.AgentView, string, error) {
	nodes := c.modelNodes()
	if nodes == nil {
		return pickWebAPINode(agents), "", nil
	}
	if strings.TrimSpace(ownerID) == "" {
		first, err := c.store.firstAdmin(ctx)
		if err != nil {
			return nil, "", err
		}
		ownerID = first // 还没有管理员＝""：无主节点（平台默认档）
	}
	nodeID, err := nodes.Ensure(ctx, ownerID)
	if err != nil {
		return nil, nodeID, err
	}
	agents = c.launcher.Agents()
	return findAgent(agents, nodeID), nodeID, nil
}

// firstAdmin 返回最早创建的启用管理员（system("")）。
func (s *taskStore) firstAdmin(ctx context.Context) (string, error) {
	var id string
	err := s.queryRows(scanCtx(ctx), func(rows *sql.Rows) error { return rows.Scan(&id) },
		`SELECT id FROM users WHERE role = 'admin' AND NOT disabled ORDER BY created_at COLLATE "C", id COLLATE "C" LIMIT 1`)
	return id, err
}

// noModelLaunchFail 是“无可用模型”的统一启动失败（409，阶段 no_model）。所有者是本人时提示去“我的模型”，
// 管理员代他人操作时提示所有者。
func noModelLaunchFail(ctx context.Context, ownerID, subject string, result *AssetLaunchResult) *AssetLaunchError {
	message := noModelMessage
	if identity, ok := webservice.IdentityFrom(ctx); ok && ownerID != "" && identity.UserID != ownerID {
		message = noModelOwnerMessage
	}
	return launchFail(http.StatusConflict, "no_model", message+"；"+subject+"已保存但未启动", result)
}

// AllowNode 是 OpenSession 节点归属检查（overlay application_dispatch.go 经认证器钩子调用，§13.4）：
// admin/system 不限；普通用户只能开在自己的模型节点上（外部节点、他人节点一律拒绝）。
func (c *Capability) AllowNode(identity webservice.Identity, nodeID string) bool {
	if identity.Role == identityRoleAdmin || identity.Role == identityRoleSystem {
		return true
	}
	nodes := c.modelNodes()
	if nodes == nil {
		return true // 无节点管理器（fixture/测试）：沿用 P6c 前行为
	}
	owner := nodes.Owner(nodeID)
	return owner != "" && owner == identity.UserID
}

// logNoModel 记录后台“无可用模型”（不含模型配置内容）。
func logNoModel(kind, objectID, ownerID string) {
	log.Printf("webapi %s：%s 的所有者 %s 没有可用模型，未发起", kind, objectID, ownerID)
}

// NodeOnline：节点在名册中（Hub 节点管理器等待节点上线用）。
func (c *Capability) NodeOnline(nodeID string) (*types.AgentView, bool) {
	if c.launcher == nil {
		return nil, false
	}
	agent := findAgent(c.launcher.Agents(), nodeID)
	return agent, agent != nil
}

// FirstAdmin 返回最早创建的启用管理员（Hub 节点管理器判断是否需要“无主节点”）。
func (c *Capability) FirstAdmin(ctx context.Context) (string, error) { return c.store.firstAdmin(ctx) }
