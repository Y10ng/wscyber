package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/chainreactors/cyber/agent/provider"
	"github.com/chainreactors/cyber/core/telemetry"
	cfg "github.com/chainreactors/cyber/pkg/config"
	"github.com/chainreactors/cyber/pkg/node"
	"github.com/chainreactors/cyber/pkg/profile"

	businesswebapi "wscyber/native/webapi"
)

// 模型节点按所有者（native/TENANCY.md §13.4 方案 C）：每个模型所有者一个进程内模型节点（节点 = 所有者），节点的
// Profile 只解析所有者的生效档（个人当前档 → 允许时平台默认 → 无）；会话按所有者开在其节点上。
//   - 按需启动（Ensure），Hub 启动时只预启动近 7 天有会话的用户；不随空闲停止（旧会话 RunTurn 需要节点在线）；
//   - 所有者停用：节点立即拒绝新轮次（准入），节点空闲后由巡检关闭（§13.9 Q14）；
//   - 库里还没有任何管理员（新装、只用访问密钥的验收/测试）：起一个“无主节点”（旧节点 ID），解析平台默认档，
//     与 P6c 之前唯一的正式节点行为一致；首个管理员出现后其节点接管这个节点 ID。
//   - 上游节点循环、Profile、Provider 状态都不改：每个节点就是一次 node.RunWebSocketWithCapabilities。

const (
	// modelNodeOnlineWait 是 Ensure 等节点出现在名册的上限（§13.4 ≤10s）。
	modelNodeOnlineWait = 10 * time.Second
	// modelNodeRecentDays：Hub 启动时预启动近 N 天有会话的用户节点。
	modelNodeRecentDays = 7
	// modelDesiredTTL：节点 AgentStatus 每秒核对期望配置，期望配置在内存缓存的时长；Reload 立即失效。
	modelDesiredTTL = 10 * time.Second
	// modelNodeSweep：巡检停用所有者的空闲节点的间隔。
	modelNodeSweep = 30 * time.Second
)

// ownedProfile 是两种模型节点 Profile（正式 / 本机受控验收）的共同部分。
type ownedProfile interface {
	profile.Profile
	ReloadProvider(context.Context, provider.ProviderConfig) error
}

// ownedNode 是一个所有者的节点（owner "" ＝ 无主节点）。
type ownedNode struct {
	owner, nodeID, directory string
	cancel                   context.CancelFunc
	done                     chan struct{}

	mu       sync.Mutex
	profiles []ownedProfile
	cached   provider.ProviderConfig
	cachedAt time.Time
	cacheOK  bool
}

type modelNodeManager struct {
	capability   *businesswebapi.Capability
	stateDir     string
	key          string
	capabilities []string
	// build 构造该所有者节点的 Profile（已装好 desired/owner/admit）。
	build func(request profile.Request, directory string, n *ownedNode) (ownedProfile, error)

	ready  chan struct{}
	once   sync.Once
	ctx    context.Context
	server string

	mu    sync.Mutex
	nodes map[string]*ownedNode // 所有者 → 运行中的节点
	all   []*ownedNode          // 启动过的全部节点（收尾统计、清理工作目录）
	wg    sync.WaitGroup
}

var _ businesswebapi.ModelNodes = (*modelNodeManager)(nil)

func newModelNodeManager(capability *businesswebapi.Capability, stateDir, key string, capabilities []string,
	build func(profile.Request, string, *ownedNode) (ownedProfile, error)) *modelNodeManager {
	return &modelNodeManager{capability: capability, stateDir: stateDir, key: key, capabilities: capabilities, build: build,
		ready: make(chan struct{}), nodes: map[string]*ownedNode{}}
}

// desired 返回节点的期望 Provider（缓存 modelDesiredTTL）：所有者生效档；无主节点＝平台默认档当前档。
func (m *modelNodeManager) desired(n *ownedNode) func() (provider.ProviderConfig, error) {
	return func() (provider.ProviderConfig, error) {
		n.mu.Lock()
		if n.cacheOK && time.Since(n.cachedAt) < modelDesiredTTL {
			value := cloneModelNodeConfig(n.cached)
			n.mu.Unlock()
			return value, nil
		}
		n.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var value provider.ProviderConfig
		var err error
		if n.owner == "" {
			value, err = m.capability.PlatformModel(ctx)
		} else {
			value, err = m.capability.ResolveModel(ctx, n.owner)
		}
		if err != nil {
			return provider.ProviderConfig{}, err
		}
		n.mu.Lock()
		n.cached, n.cachedAt, n.cacheOK = cloneModelNodeConfig(value), time.Now(), true
		n.mu.Unlock()
		return value, nil
	}
}

// admit 返回新轮次准入：所有者已停用即拒绝（无主节点不限）。
func (m *modelNodeManager) admit(n *ownedNode) func(context.Context) error {
	return func(ctx context.Context) error {
		if n.owner == "" {
			return nil
		}
		active, err := m.capability.UserActive(context.WithoutCancel(ctx), n.owner)
		if err != nil {
			return errors.New("暂不能核对模型所有者状态，未发送模型请求")
		}
		if !active {
			return errors.New("模型所有者已停用，不能发起新轮次")
		}
		return nil
	}
}

// Serve 是 host.Config.StartNode：记下回连地址，预启动节点，阻塞到 Hub 关闭后停止全部节点。
func (m *modelNodeManager) Serve(nodeCtx context.Context, address string) error {
	m.ctx = nodeCtx
	m.server = (&url.URL{Scheme: "http", Host: nodeDialAddress(address), User: url.User(m.key)}).String()
	m.once.Do(func() { close(m.ready) })
	go m.prestart(nodeCtx)
	ticker := time.NewTicker(modelNodeSweep)
	defer ticker.Stop()
	for {
		select {
		case <-nodeCtx.Done():
			m.mu.Lock()
			for _, n := range m.nodes {
				n.cancel()
			}
			m.mu.Unlock()
			m.wg.Wait()
			return nil
		case <-ticker.C:
			m.sweep(nodeCtx)
		}
	}
}

// prestart：没有任何管理员 → 无主节点；否则近 7 天有会话的用户节点（各自后台启动，失败只记提示）。
func (m *modelNodeManager) prestart(ctx context.Context) {
	first, err := m.capability.FirstAdmin(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		notice("预启动模型节点：读取管理员失败（%v）；节点将按需启动", err)
		return
	}
	if first == "" {
		if _, err := m.Ensure(ctx, ""); err != nil && ctx.Err() == nil {
			notice("无主模型节点未能启动：%v", err)
		}
		return
	}
	users, err := m.capability.RecentModelUsers(ctx, time.Now().AddDate(0, 0, -modelNodeRecentDays).UTC().Format(time.RFC3339Nano))
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		notice("预启动模型节点：读取近期用户失败（%v）；节点将按需启动", err)
		return
	}
	for _, user := range users {
		if _, err := m.Ensure(ctx, user); err != nil && ctx.Err() == nil {
			notice("预启动用户模型节点失败（%s）：%v", user, err)
		}
	}
}

// sweep 关闭“所有者已停用且空闲”的节点（运行中的轮次自然结束后，§13.9 Q14）。
func (m *modelNodeManager) sweep(ctx context.Context) {
	m.mu.Lock()
	nodes := make([]*ownedNode, 0, len(m.nodes))
	for _, n := range m.nodes {
		if n.owner != "" {
			nodes = append(nodes, n)
		}
	}
	m.mu.Unlock()
	for _, n := range nodes {
		active, err := m.capability.UserActive(ctx, n.owner)
		if err != nil || active {
			continue
		}
		if agent, online := m.capability.NodeOnline(n.nodeID); online && agent.GetBusy() {
			continue
		}
		n.cancel()
	}
}

// Ensure 返回用户（"" ＝ 无主）的模型节点 ID；未运行则启动并等到出现在名册。
func (m *modelNodeManager) Ensure(ctx context.Context, userID string) (string, error) {
	select {
	case <-m.ready:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	nodeID := productModelNodeID
	if userID != "" {
		active, err := m.capability.UserActive(ctx, userID)
		if err != nil {
			return "", err
		}
		if !active {
			return "", errors.New("用户已停用，不启动其模型节点")
		}
		if nodeID, err = m.capability.UserModelNodeID(ctx, userID); err != nil {
			return "", err
		}
	}
	for attempt := 0; ; attempt++ {
		m.mu.Lock()
		if n := m.nodes[userID]; n != nil && n.nodeID == nodeID {
			m.mu.Unlock()
			return nodeID, m.waitOnline(ctx, n)
		}
		// 节点 ID 被另一所有者的节点占着（无主节点 → 首个管理员接管旧节点 ID）：先停它再起。
		var conflict *ownedNode
		for _, other := range m.nodes {
			if other.nodeID == nodeID {
				conflict = other
			}
		}
		if conflict == nil {
			n, err := m.startLocked(userID, nodeID)
			m.mu.Unlock()
			if err != nil {
				return nodeID, err
			}
			return nodeID, m.waitOnline(ctx, n)
		}
		m.mu.Unlock()
		if attempt > 0 {
			return nodeID, fmt.Errorf("模型节点 %s 仍被占用", nodeID)
		}
		conflict.cancel()
		select {
		case <-conflict.done:
		case <-ctx.Done():
			return nodeID, ctx.Err()
		}
	}
}

func (m *modelNodeManager) startLocked(owner, nodeID string) (*ownedNode, error) {
	if err := m.ctx.Err(); err != nil {
		return nil, err
	}
	label := "shared"
	if owner != "" {
		label = strings.TrimPrefix(nodeID, "wscyber-model-")
	}
	directory, err := nodeWorkspace(m.stateDir, m.capability.NodeWorkRoot(), "model-node-"+label+"-")
	if err != nil {
		return nil, err
	}
	nodeCtx, cancel := context.WithCancel(m.ctx)
	n := &ownedNode{owner: owner, nodeID: nodeID, directory: directory, cancel: cancel, done: make(chan struct{})}
	m.nodes[owner] = n
	m.all = append(m.all, n)
	option := &cfg.Option{
		Explicit:     map[string]bool{},
		Context:      &cfg.Context{Directory: directory, Home: directory, Executable: filepath.Join(directory, "model-node"), LookupEnv: func(string) (string, bool) { return "", false }},
		NodeOptions:  cfg.NodeOptions{NodeID: nodeID, NodeName: nodeID},
		MiscOptions:  cfg.MiscOptions{DataDir: directory},
		AgentOptions: cfg.AgentOptions{ServerURL: m.server, Timeout: 3600},
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer close(n.done)
		err := node.RunWebSocketWithCapabilities(nodeCtx, func(request profile.Request) (profile.Profile, error) {
			p, err := m.build(request, directory, n)
			if err != nil {
				return nil, err
			}
			n.mu.Lock()
			n.profiles = append(n.profiles, p)
			n.mu.Unlock()
			return p, nil
		}, option, telemetry.NopLogger(), m.capabilities...)
		if err != nil && !errors.Is(err, context.Canceled) && nodeCtx.Err() == nil {
			notice("模型节点 %s 退出（不输出含认证信息的底层错误）；下次使用时按需重启", nodeID)
		}
		m.mu.Lock()
		if m.nodes[owner] == n {
			delete(m.nodes, owner)
		}
		m.mu.Unlock()
	}()
	return n, nil
}

func (m *modelNodeManager) waitOnline(ctx context.Context, n *ownedNode) error {
	ctx, cancel := context.WithTimeout(ctx, modelNodeOnlineWait)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, online := m.capability.NodeOnline(n.nodeID); online {
			return nil
		}
		select {
		case <-n.done:
			return fmt.Errorf("模型节点 %s 未能启动", n.nodeID)
		case <-ctx.Done():
			return fmt.Errorf("模型节点 %s 在 %s 内未上线", n.nodeID, modelNodeOnlineWait)
		case <-ticker.C:
		}
	}
}

// Reload 让用户节点按其生效档重新应用 Provider（只影响之后的轮次）；节点未运行时什么都不做。
func (m *modelNodeManager) Reload(ctx context.Context, userID string) {
	m.mu.Lock()
	n := m.nodes[userID]
	m.mu.Unlock()
	if n == nil {
		return
	}
	n.mu.Lock()
	n.cacheOK = false
	profiles := append([]ownedProfile(nil), n.profiles...)
	n.mu.Unlock()
	for _, p := range profiles {
		// desired 已装好：传入配置被忽略，按所有者生效档解析；已关闭的旧 Profile 返回错误，忽略。
		_ = p.ReloadProvider(ctx, provider.ProviderConfig{})
	}
}

// Owner 返回节点所属用户；无主节点与外部节点返回 ""。
func (m *modelNodeManager) Owner(nodeID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	for owner, n := range m.nodes {
		if n.nodeID == nodeID {
			return owner
		}
	}
	return ""
}

// Running 返回运行中节点的所有者（含无主节点 ""）。
func (m *modelNodeManager) Running() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.nodes))
	for owner := range m.nodes {
		out = append(out, owner)
	}
	return out
}

// profilesAndDirs 是收尾用：全部节点的 Profile 与工作目录。
func (m *modelNodeManager) profilesAndDirs() ([]ownedProfile, []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var profiles []ownedProfile
	var dirs []string
	for _, n := range m.all {
		n.mu.Lock()
		profiles = append(profiles, n.profiles...)
		n.mu.Unlock()
		dirs = append(dirs, n.directory)
	}
	return profiles, dirs
}

// removeWorkspaces 在全部 Profile 已关闭且无活跃进程时删除各节点工作目录。
func removeWorkspaces(dirs []string, report *modelNodeReport) error {
	if report.ProfilesClosed != report.Profiles || !report.NoActiveProcesses {
		return nil // 未排空不删仍被使用的工作区
	}
	var result error
	for _, dir := range dirs {
		result = errors.Join(result, os.RemoveAll(dir))
	}
	report.WorkspaceRemoved = result == nil
	return result
}

// researchModelReaderFor 是“沿用研究模型”按会话所有者解析（§13.8）：所有者为空（没有任何管理员）＝平台默认档。
func researchModelReaderFor(capability *businesswebapi.Capability) businesswebapi.ResearchModelReader {
	return func(ctx context.Context, owner string) (provider.ProviderConfig, error) {
		if owner == "" {
			return capability.PlatformModel(ctx)
		}
		return capability.ResolveModel(ctx, owner)
	}
}
