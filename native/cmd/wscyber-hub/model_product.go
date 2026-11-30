package main

import (
	"context"
	"errors"
	"reflect"
	"sync"

	"github.com/chainreactors/cyber/agent/provider"
	agentsession "github.com/chainreactors/cyber/agent/session"
	"github.com/chainreactors/cyber/aop"
	"github.com/chainreactors/cyber/core/extension"
	"github.com/chainreactors/cyber/core/namespaces"
	coreproc "github.com/chainreactors/cyber/core/proc"
	"github.com/chainreactors/cyber/core/telemetry"
	"github.com/chainreactors/cyber/core/types"
	consoleapi "github.com/chainreactors/cyber/pkg/console/api"
	"github.com/chainreactors/cyber/pkg/harness"
	"github.com/chainreactors/cyber/pkg/node"
	"github.com/chainreactors/cyber/pkg/profile"
	"github.com/chainreactors/cyber/pkg/web/host"

	"google.golang.org/protobuf/proto"

	businesswebapi "wscyber/native/webapi"
)

const productModelNodeID = "wscyber-model-node"

var errProductModelNodeClosed = errors.New("模型节点正在关闭，不接受配置应用")

// productModelClient 记录借给原生 State 的实例；排空后由本 Profile 关闭。
type productModelClient struct {
	original provider.ProviderConfig
	resolved provider.ProviderConfig
	client   provider.Provider
}

// productModelProfile 只组合原生 Harness/Runtime，不实现另一套会话或运行循环。
type productModelProfile struct {
	*harness.Harness
	capability *businesswebapi.Capability
	namespaces *namespaces.Registry
	protocols  *extension.Set
	processes  *coreproc.Manager
	runtime    *agentsession.Runtime
	// desired 是节点期望的 Provider（P6c：所有者生效档，见 modelNodeManager）；非空时 ReloadProvider 忽略广播内容、
	// 一律按 desired 解析（Hub 广播只当“该刷新了”的信号，TENANCY §13.4）。为空（单测直接装配）时按传入配置应用。
	desired func() (provider.ProviderConfig, error)
	// owner 是节点所有者（模型额度归属）；admit 在每个新轮次前核对所有者仍可用（停用即拒绝新轮次，§13.9 Q14）。
	owner string
	admit func(context.Context) error

	closeMu  sync.Mutex // 串行整个 Load/Close，避免关闭后继续发布资源。
	mu       sync.Mutex
	closing  bool
	closed   bool
	clients  []productModelClient
	released int
}

var _ profile.Profile = (*productModelProfile)(nil)

func newProductModelProfile(request profile.Request, directory string, capability *businesswebapi.Capability) (*productModelProfile, error) {
	// 节点始终以禁用 Provider 的原生 Profile 启动；保存后的广播只走 ReloadProvider。
	if request.ProviderMode != provider.StartupDisabled || request.Session == nil || capability == nil {
		return nil, errors.New("正式模型节点只接受禁用 Provider 的原生 Profile 装配")
	}
	session := *request.Session
	session.NodeName, session.Logger = productModelNodeID, telemetry.NopLogger()
	if request.Option != nil && request.Option.NodeID != "" {
		session.NodeName = request.Option.NodeID
	}
	h, err := harness.New(harness.Config{
		Base: harness.BaseConfig{
			Directory: directory, Logger: telemetry.NopLogger(),
			Provider: provider.StartupConfig{Mode: provider.StartupDisabled}, Egress: capability.EgressExtension(),
		},
		Extensions: []extension.Extension{capability.ToolExtension(), capability.ApprovalExtension(), capability.SubagentExtension(), capability.BrowserExtension(directory)}, Session: &session,
	})
	if err != nil {
		return nil, err
	}
	return &productModelProfile{Harness: h, capability: capability}, nil
}

func (p *productModelProfile) Load(ctx context.Context) error {
	p.closeMu.Lock()
	defer p.closeMu.Unlock()
	p.mu.Lock()
	closing := p.closing
	p.mu.Unlock()
	if closing {
		return errProductModelNodeClosed
	}
	if err := p.Harness.Load(ctx); err != nil {
		return err
	}
	runtime, err := p.Runtime()
	if err != nil {
		return err
	}
	p.runtime = runtime
	p.processes, err = p.Processes()
	if err != nil {
		return err
	}
	p.namespaces = namespaces.New()
	set, err := extension.New(p.namespaces, extension.Func{LoadFunc: func(scope *extension.Scope) error {
		// 原生会话绑定（核心命名空间前加一道新轮次准入：无可用模型/所有者停用即拒绝）+ 原生命令 + 测试策略审批
		// Pending/Resolve（不绑定上游 guardrail.NewProtocol）。
		return extension.Add(scope,
			aop.Shared(&aop.ProtocolMessage{}, p.handleCore),
			aop.Shared(&types.CommandProtocolMessage{}, runtime.HandleCommandNamespace),
			p.capability.ApprovalBinding())
	}})
	if err != nil {
		return err
	}
	p.protocols = set
	if err := set.Load(ctx); err != nil {
		return err
	}
	// 按所有者生效档应用 Provider（不等 Hub 广播：平台默认为空时上游首个广播会走“重建”而不调 ReloadProvider）。
	if p.desired != nil {
		if err := p.ReloadProvider(ctx, provider.ProviderConfig{}); err != nil {
			// 应用失败不阻止节点上线：AgentStatus 报 ConfigError，新轮次被准入拒绝。
			_ = err
		}
	}
	return nil
}

// handleCore 是核心命名空间：RunTurn 先过准入（当前 Provider 存在、所有者仍启用），其余原样交给原生 Runtime。
func (p *productModelProfile) handleCore(ctx context.Context, envelope *aop.Envelope, message proto.Message, send aop.SendFunc) error {
	if value, ok := message.(*aop.ProtocolMessage); ok && value.GetRunTurnRequest() != nil {
		if reason := p.turnDenied(ctx); reason != "" {
			rejected := &aop.Rejection{Code: "FAILED_PRECONDITION", Message: reason}
			return send(aop.Reply(envelope.Id, &aop.ProtocolMessage{Message: &aop.ProtocolMessage_RunTurnResponse{RunTurnResponse: &aop.RunTurnResponse{Outcome: &aop.RunTurnResponse_Rejected{Rejected: rejected}}}}))
		}
	}
	return p.runtime.HandleCoreNamespace(ctx, envelope, message, send)
}

// turnDenied 返回新轮次被拒绝的原因（空＝放行）。
func (p *productModelProfile) turnDenied(ctx context.Context) string {
	if p.admit != nil {
		if err := p.admit(ctx); err != nil {
			return err.Error()
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closing {
		return "模型节点正在关闭，未发送模型请求"
	}
	state, err := p.Providers()
	if err != nil {
		return "模型节点尚未就绪，未发送模型请求"
	}
	if active, _ := state.Current(); active == nil {
		return noModelTurnMessage
	}
	return ""
}

// noModelTurnMessage 是节点上无可用模型时新轮次的拒绝文案（与 webapi no_model 一致）。
const noModelTurnMessage = "请先在「我的模型」里配置模型（当前没有可用模型，未发送模型请求）"

func (p *productModelProfile) RegisterNamespaces(mux *aop.NamespaceMux) error {
	return p.namespaces.Bind(mux)
}
func (*productModelProfile) ConsoleBindings() *consoleapi.Bindings { return nil }

func (p *productModelProfile) AgentStatus() *aop.AgentStatus {
	var expected provider.ProviderConfig
	var err error
	if p.desired != nil {
		expected, err = p.desired()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	state, _ := p.Providers()
	status := node.AgentStatus(state)
	if state == nil || p.desired == nil {
		return status
	}
	if err != nil {
		status.ConfigError = "无法核对已保存模型配置；当前实例未被替换"
		return status
	}
	active, _ := state.Current()
	if active == nil && emptyModelNodeConfig(expected) {
		return status
	}
	for _, entry := range p.clients {
		if entry.client == active && reflect.DeepEqual(entry.original, expected) {
			return status
		}
	}
	status.ConfigError = "已保存模型配置尚未在节点应用；当前实例未被替换"
	return status
}

func (p *productModelProfile) ReloadProvider(ctx context.Context, config provider.ProviderConfig) error {
	if p.desired != nil {
		// 不持锁读库：期望配置＝所有者生效档（忽略广播内容）。
		desired, err := p.desired()
		if err != nil {
			return errors.New("无法读取所有者的模型配置；当前实例未被替换")
		}
		config = desired
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closing {
		return errProductModelNodeClosed
	}
	if err := ctx.Err(); err != nil {
		return errors.New("节点配置应用已取消；旧实例不变")
	}
	state, err := p.Providers()
	if err != nil {
		return errors.New("原生 Provider 状态尚未可用")
	}
	if emptyModelNodeConfig(config) {
		if active, _ := state.Current(); active != nil {
			state.Set(nil, provider.ProviderConfig{})
		}
		return nil
	}
	for _, entry := range p.clients {
		if reflect.DeepEqual(entry.original, config) {
			state.Set(entry.client, entry.resolved)
			return nil
		}
	}
	resolved, err := provider.Resolve(&config)
	if err != nil {
		return errors.New("模型供应商或参数无效；当前实例未被替换")
	}
	client, err := provider.NewProviderFromResolved(resolved)
	if err != nil {
		return errors.New("无法构造模型供应商；当前实例未被替换")
	}
	// 只拦 ChatCompletion 中的上游评估调用（verdict），把其 usage 计入任务/全局用量；其余透传（见 webapi/eval_usage.go）。
	// P6c：标明节点所有者，评估/压缩用量记在所有者名下（TENANCY §13.6）。
	client = p.capability.OwnedUsageProvider(client, p.owner)
	if err := ctx.Err(); err != nil {
		closeProductProvider(client)
		return errors.New("节点配置应用已取消；旧实例不变")
	}
	// Set 仅借入实例，不拥有也不探测；本会话/Harness 排空后才统一关闭。
	p.clients = append(p.clients, productModelClient{original: cloneModelNodeConfig(config), resolved: cloneModelNodeConfig(*resolved), client: client})
	state.Set(client, *resolved)
	return nil
}

func (p *productModelProfile) Close(ctx context.Context) error {
	p.closeMu.Lock()
	defer p.closeMu.Unlock()
	p.mu.Lock()
	p.closing = true
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return nil
	}
	if p.protocols != nil {
		if err := p.protocols.Close(ctx); err != nil {
			return err
		}
	}
	if err := p.Harness.Close(ctx); err != nil {
		return err
	}
	if p.processes != nil {
		// 原生 REPL 已随 Runtime 取消；Manager.Shutdown 再等待进程登记进入终态。
		p.processes.Shutdown()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, entry := range p.clients {
		closeProductProvider(entry.client)
		p.released++
	}
	p.closed = true
	return nil
}

func closeProductProvider(client provider.Provider) {
	if closer, ok := client.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func serveProductModelNode(ctx context.Context, config host.Config, stateDir, key string, report *modelNodeReport, capability *businesswebapi.Capability) (resultErr error) {
	if report == nil {
		report = &modelNodeReport{}
	}
	// 旧全局模型配置（state-dir model-config/cyber.yaml）导入为平台默认档 + 首个管理员的个人档（§13.7），之后不再读。
	if err := importLegacyModelConfig(ctx, stateDir, capability); err != nil {
		return err
	}
	// 平台默认档：上游 ConfigService 仍是编辑入口（仅管理员），存数据库（§13.4）。
	store := capability.PlatformConfigStore()
	store.Committed = auditModelConfigCommit(capability)
	capability.SetResearchModelReader(researchModelReaderFor(capability))
	config.Management.ConfigStore = store
	config.Management.ConfigAPI.Sections = host.SharedConfigCodec().Sections
	manager := newModelNodeManager(capability, stateDir, key, []string{"wscyber.model.v1", "wscyber.webapi-http.v1"}, nil)
	manager.build = func(request profile.Request, directory string, n *ownedNode) (ownedProfile, error) {
		p, err := newProductModelProfile(request, directory, capability)
		if err != nil {
			return nil, err
		}
		p.owner, p.desired, p.admit = n.owner, manager.desired(n), manager.admit(n)
		return p, nil
	}
	capability.SetModelNodes(manager)
	config.StartNode = manager.Serve
	resultErr = host.Serve(ctx, config)
	report.NodeReturned = true
	profiles, dirs := manager.profilesAndDirs()
	typed := make([]*productModelProfile, 0, len(profiles))
	for _, p := range profiles {
		typed = append(typed, p.(*productModelProfile))
	}
	resultErr = errors.Join(resultErr, closeProductModelProfiles(typed, report))
	return errors.Join(resultErr, removeWorkspaces(dirs, report))
}

func closeProductModelProfiles(profiles []*productModelProfile, report *modelNodeReport) (resultErr error) {
	report.Profiles, report.NoActiveProcesses = len(profiles), true
	for _, p := range profiles {
		err := p.Close(context.Background())
		resultErr = errors.Join(resultErr, err)
		p.mu.Lock()
		if p.closed {
			report.ProfilesClosed++
		}
		report.ClientsCreated += len(p.clients)
		report.ClientsReleased += p.released
		p.mu.Unlock()
		// 未加载/加载失败时 Manager 尚未发布；Close 的错误仍向上传递，
		// 不能将 nil 本身当作活跃资源。已发布的 Manager 仍逐项检查。
		if p.processes == nil {
			continue
		}
		for _, entry := range p.processes.List() {
			if entry.State.Active() {
				report.NoActiveProcesses = false
			}
		}
	}
	if !report.NoActiveProcesses {
		resultErr = errors.Join(resultErr, errors.New("原生节点仍有活跃资源"))
	}
	return resultErr
}
