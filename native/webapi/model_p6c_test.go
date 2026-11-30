package webapi

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	provider "github.com/chainreactors/cyber/agent/provider"
	aop "github.com/chainreactors/cyber/aop"
	"github.com/chainreactors/cyber/core/types"

	webservice "github.com/chainreactors/cyber/pkg/web/service"
)

// P6c 按用户模型（native/TENANCY.md §13）的 webapi 定向用例：所有者解析（研究/验证/计划/自动验证会话开在所有者节点）、
// 无可用模型（交互 409 no_model、计划记失败并登记 schedule_failed、自动验证记 failed(no_model) 并登记运营通知）、
// 平台默认开关、判断模型“沿用研究模型”＝会话所有者、评估/压缩用量按节点所有者、节点归属检查、Reload 通知。全部为合成数据。

// fakeModelNodes 是测试用节点管理器：每个用户一个节点 node-<用户>，Ensure 把节点加进假名册。
type fakeModelNodes struct {
	mu       sync.Mutex
	launcher *fakeLauncher
	ensured  []string
	reloads  []string
}

func (n *fakeModelNodes) nodeID(user string) string {
	if user == "" {
		return "node-shared"
	}
	return "node-" + user
}

func (n *fakeModelNodes) Ensure(_ context.Context, user string) (string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	id := n.nodeID(user)
	n.ensured = append(n.ensured, user)
	if findAgent(n.launcher.Agents(), id) == nil {
		n.launcher.mu.Lock()
		n.launcher.agents = append(n.launcher.agents, productAgent(id))
		n.launcher.mu.Unlock()
	}
	return id, nil
}

func (n *fakeModelNodes) Reload(_ context.Context, user string) {
	n.mu.Lock()
	n.reloads = append(n.reloads, user)
	n.mu.Unlock()
}

func (n *fakeModelNodes) Owner(nodeID string) string {
	if user, ok := strings.CutPrefix(nodeID, "node-"); ok && user != "shared" {
		return user
	}
	return ""
}

func (n *fakeModelNodes) Running() []string { return []string{ownerAlice, ownerCarol} }

// giveModel 给用户建一档并设为当前档（模型名 model）。
func giveModel(t *testing.T, c *Capability, user, model string) {
	t.Helper()
	cipher, err := c.sealModelKey("mp-"+user, "synthetic-key-"+user)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.store.sysORM(t).NewRaw(`INSERT INTO webapi_model_profiles (id, owner_user_id, name, provider, base_url, api_key_cipher, model, created_at, updated_at)
VALUES (?, ?, '合成档', 'openai', 'http://127.0.0.1:1/v1', ?, ?, 'x', 'x')`, "mp-"+user, user, cipher, model).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := c.store.setActiveProfile(t.Context(), user, "mp-"+user, ""); err != nil {
		t.Fatal(err)
	}
}

func p6cFixture(t *testing.T) (*tenantBackgroundFixture, *fakeModelNodes) {
	t.Helper()
	f := newTenantBackgroundFixture(t)
	addUserRows(t, f.capability.store)
	nodes := &fakeModelNodes{launcher: f.launcher}
	f.capability.SetModelNodes(nodes)
	return f, nodes
}

func TestP6COwnerNodesAndNoModel(t *testing.T) {
	f, nodes := p6cFixture(t)
	giveModel(t, f.capability, ownerAlice, "alice-model")
	// alice 从资产发起任务：会话开在 alice 的节点上。
	f.mustAsUser(ownerAlice, "PUT", "/api/webapi/assets/al-asset", assetBody, 201)
	status, launched, raw := f.doAsUser(ownerAlice, "PUT", "/api/webapi/assets/al-asset/tasks/al-task", `{"objective":"合成目标"}`)
	if status != 201 && status != 200 {
		t.Fatalf("alice 发起 = %d %s", status, raw)
	}
	if launched["node_id"] != "node-"+ownerAlice {
		t.Fatalf("alice 任务会话节点 %v", launched["node_id"])
	}
	// carol 没有模型：409 no_model，提示去「我的模型」；任务已保存但未开会话。
	f.mustAsUser(ownerCarol, "PUT", "/api/webapi/assets/ca-asset", assetBody, 201)
	status, launched, raw = f.doAsUser(ownerCarol, "PUT", "/api/webapi/assets/ca-asset/tasks/ca-task", `{"objective":"合成目标"}`)
	if status != 409 || launched["stage"] != "no_model" || !strings.Contains(raw, noModelMessage) {
		t.Fatalf("carol 无模型发起 = %d %s", status, raw)
	}
	for _, open := range f.launcher.opens {
		if open.NodeId == "node-"+ownerCarol {
			t.Fatal("无模型仍开了会话")
		}
	}
	// 管理员代 carol 按记录发起：提示“所有者没有可用模型”。
	tf := &tenantFixture{&globalFixture{t: t, mux: f.mux}}
	status, raw = tf.call(asAdmin(identityDefaultTenant), "PUT", "/api/webapi/assets/ca-asset/tasks/ca-task-2", `{"objective":"合成目标"}`)
	if status != 409 || !strings.Contains(raw, "no_model") {
		t.Fatalf("管理员代 carol 发起 = %d %s", status, raw)
	}

	// 平台默认档：开关关闭 → carol 仍无；打开 → carol 可用（节点 Reload 被通知）。
	if err := f.capability.writePlatformLLM(t.Context(), &types.LLMConfig{ActiveProfile: "p", Providers: []*types.LLMProviderConfig{{Id: "p", Name: "平台", Provider: "openai", BaseUrl: "http://127.0.0.1:1/v1", ApiKey: "platform-synthetic", Model: "platform-model"}}}, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.capability.ResolveModel(t.Context(), ownerCarol); got.Model != "" {
		t.Fatalf("开关关闭时 carol 生效 %s", got.Model)
	}
	if err := f.capability.store.setPlatformAllow(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.capability.ResolveModel(t.Context(), ownerCarol); got.Model != "platform-model" || got.APIKey != "platform-synthetic" {
		t.Fatalf("开关打开时 carol 生效 %+v", got.Model)
	}
	if got, _ := f.capability.ResolveModel(t.Context(), ownerAlice); got.Model != "alice-model" {
		t.Fatalf("有个人档优先：%s", got.Model)
	}
	f.capability.ReloadPlatformUsers(t.Context())
	if len(nodes.reloads) != 2 {
		t.Fatalf("平台默认变化应通知运行中节点：%v", nodes.reloads)
	}

	// 节点归属：普通用户只能用自己的节点；外部节点拒绝；管理员/system 不限。
	user := func(id string) webservice.Identity {
		return webservice.Identity{Role: identityRoleUser, TenantID: identityDefaultTenant, UserID: id}
	}
	for _, c := range []struct {
		identity webservice.Identity
		node     string
		want     bool
	}{
		{user(ownerAlice), "node-" + ownerAlice, true},
		{user(ownerAlice), "node-" + ownerCarol, false},
		{user(ownerAlice), "external-node", false},
		{webservice.Identity{Role: identityRoleAdmin, UserID: ownerAdmin}, "node-" + ownerCarol, true},
		{webservice.Identity{Role: identityRoleSystem}, "external-node", true},
	} {
		if got := f.capability.AllowNode(c.identity, c.node); got != c.want {
			t.Errorf("AllowNode(%s, %s) = %v", c.identity.UserID, c.node, got)
		}
	}
}

func TestP6CBackgroundNoModel(t *testing.T) {
	f, _ := p6cFixture(t)
	giveModel(t, f.capability, ownerAlice, "alice-model")
	f.mustAs(identityDefaultTenant, "PUT", "/api/webapi/notify/wecom", notifySettingsBody(f.wecom.webhook(), false, "", `"notify_schedule_failed":true`), 200)
	f.setNow("2026-11-18T09:30:00Z")
	f.mustAsUser(ownerAlice, "PUT", "/api/webapi/assets/al-asset", assetBody, 201)
	f.mustAsUser(ownerAlice, "PUT", "/api/webapi/assets/al-asset/schedule", `{"cron":"0 * * * *"}`, 201)
	f.mustAsUser(ownerCarol, "PUT", "/api/webapi/assets/ca-asset", assetBody, 201)
	f.mustAsUser(ownerCarol, "PUT", "/api/webapi/assets/ca-asset/schedule", `{"cron":"0 * * * *"}`, 201)
	f.setNow("2026-11-18T10:00:10Z")
	if err := f.capability.runDueSchedules(t.Context()); err != nil {
		t.Fatal(err)
	}
	// alice 的计划：研究会话开在 alice 的节点、以 alice 为所有者。
	task := f.taskOf(identityDefaultTenant, scheduleTaskID("al-asset", "2026-11-18T10:00:00Z"))
	if got := f.launcher.openOwners[task.InitialSessionID]; got != ownerAlice {
		t.Fatalf("计划会话所有者 %q", got)
	}
	if session := f.launcher.sessions[task.InitialSessionID]; session.GetNodeId() != "node-"+ownerAlice {
		t.Fatalf("计划会话节点 %s", session.GetNodeId())
	}
	// carol 的计划：无可用模型 → 本次 failed + schedule_failed 待登记（落 carol 名下），不建任务、不换用他人模型。
	var status, message string
	if err := f.capability.store.sysORM(t).NewRaw(`SELECT status, error FROM webapi_schedule_runs WHERE asset_id = 'ca-asset'`).Scan(t.Context(), &status, &message); err != nil {
		t.Fatal(err)
	}
	if status != ScheduleRunFailed || !strings.HasPrefix(message, "no_model：") {
		t.Fatalf("无模型计划运行 %s %s", status, message)
	}
	if got := f.ownerOf(`SELECT owner_user_id FROM webapi_notify_registrations WHERE kind = ? AND key LIKE '%ca-asset%'`, NotifyKindScheduleFailed); got != ownerCarol {
		t.Fatalf("计划失败待登记所有者 %s", got)
	}
	f.capability.retryOpsRegistrations(t.Context())
	var payload string
	if err := f.capability.store.sysORM(t).NewRaw(`SELECT o.payload_json FROM webapi_notification_ops o JOIN webapi_notifications n ON n.id = o.notification_id WHERE n.kind = ?`, NotifyKindScheduleFailed).Scan(t.Context(), &payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, `"stage":"no_model"`) {
		t.Fatalf("计划失败通知 %s", payload)
	}

	// 自动验证：carol 的任务没有可用模型 → failed(no_model)、不建验证、登记一次运营通知；alice 的照常开在其节点。
	for user, id := range map[string]string{ownerAlice: "av-alice", ownerCarol: "av-carol"} {
		if _, err := f.capability.store.Save(asUser(identityDefaultTenant, user)(t.Context()), id, "合成任务", "合成目标", []string{"https://api.example.test"}); err != nil {
			t.Fatal(err)
		}
		f.addTenantFinding(identityDefaultTenant, id, "合成候选 "+user)
	}
	f.capability.processAutoVerify(t.Context())
	var state string
	if err := f.capability.store.sysORM(t).NewRaw(`SELECT status || ':' || error_kind FROM webapi_auto_verify_runs WHERE task_id = 'av-carol'`).Scan(t.Context(), &state); err != nil {
		t.Fatal(err)
	}
	if state != "failed:no_model" {
		t.Fatalf("无模型自动验证 %s", state)
	}
	if got := f.tenantOf("webapi_verifications", "task_id = 'av-carol'"); len(got) != 0 {
		t.Fatalf("无模型不应建验证: %v", got)
	}
	var notices int
	if err := f.capability.store.sysORM(t).NewRaw(`SELECT count(*) FROM webapi_notifications WHERE kind = ? AND owner_user_id = ?`, NotifyKindAutoVerifyNoModel, ownerCarol).Scan(t.Context(), &notices); err != nil || notices != 1 {
		t.Fatalf("自动验证无模型运营通知 %d %v", notices, err)
	}
	var verificationSession string
	if err := f.capability.store.sysORM(t).NewRaw(`SELECT session_id FROM webapi_verifications WHERE task_id = 'av-alice'`).Scan(t.Context(), &verificationSession); err != nil {
		t.Fatal(err)
	}
	if session := f.launcher.sessions[verificationSession]; session.GetNodeId() != "node-"+ownerAlice {
		t.Fatalf("alice 自动验证节点 %v", session.GetNodeId())
	}
}

// 判断模型“沿用研究模型”＝被判调用所在会话的所有者（身份 OwnerID）；试一试＝本人；访问密钥/无主＝最早的管理员。
func TestP6CJudgeFollowsOwnerModel(t *testing.T) {
	f, _ := p6cFixture(t)
	var asked []string
	f.capability.SetResearchModelReader(func(_ context.Context, owner string) (provider.ProviderConfig, error) {
		asked = append(asked, owner)
		return provider.ProviderConfig{Provider: "openai", Model: "m-" + owner, APIKey: "k"}, nil
	})
	settings := judgeSettingsModel{Source: judgeSourceResearch, TimeoutSeconds: 5}
	for _, c := range []struct {
		identity webservice.Identity
		want     string
	}{
		{webservice.Identity{Role: identityRoleSystem, TenantID: identityDefaultTenant, OwnerID: ownerCarol}, ownerCarol}, // 节点侧：会话所有者
		{webservice.Identity{Role: identityRoleUser, TenantID: identityDefaultTenant, UserID: ownerAlice}, ownerAlice},    // 试一试：本人
		{webservice.Identity{Role: identityRoleAdmin, UserID: ownerAdmin, OwnerID: ownerAlice}, ownerAlice},               // 管理员按记录
		{webservice.Identity{Role: identityRoleSystem, TenantID: identityDefaultTenant}, ownerAdmin},                      // 访问密钥：最早管理员
	} {
		conn, notReady := f.capability.judgeConnection(webservice.WithIdentity(t.Context(), c.identity), settings, "")
		if notReady != "" || conn.Model != "m-"+c.want {
			t.Errorf("身份 %+v → %s %q", c.identity, conn.Model, notReady)
		}
	}
}

// 评估/压缩用量按节点所有者归属：认领只在本节点所有者的会话里找；认领不到时记在所有者工作区、带所有者。
func TestP6CEvalUsageByNodeOwner(t *testing.T) {
	f, _ := p6cFixture(t)
	if _, err := f.capability.store.sysORM(t).NewRaw(`UPDATE users SET tenant_id = 'default' WHERE id = ?`, ownerAdmin).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
	usage := &aop.TokenUsage{InputTokens: 7, OutputTokens: 3, TotalTokens: 10}
	request := &provider.ChatCompletionRequest{Model: "m", Tools: []*aop.ToolDefinition{{Name: upstreamVerdictTool, Description: upstreamVerdictDescription}},
		Messages: []*aop.Message{provider.TextMessage("system", "s"), provider.TextMessage("user", "评估：合成目标")}}
	f.capability.recordEvaluatorUsage(withNodeOwner(t.Context(), ownerCarol), request, usage)
	var tenant, owner, session string
	if err := f.capability.store.sysORM(t).NewRaw(`SELECT COALESCE(tenant_id, '<NULL>'), COALESCE(owner_user_id, '<NULL>'), session_id FROM webapi_eval_usage`).Scan(t.Context(), &tenant, &owner, &session); err != nil {
		t.Fatal(err)
	}
	if tenant != identityDefaultTenant || owner != ownerCarol || session != "" {
		t.Fatalf("未认领评估用量 tenant=%s owner=%s session=%s", tenant, owner, session)
	}
	// 按用户统计：carol 只看到自己的 10。
	report, err := f.capability.store.Usage(asUser(identityDefaultTenant, ownerCarol)(t.Context()), "", time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.ByUser) != 1 || report.ByUser[0].UserID != ownerCarol || report.ByUser[0].TotalTokens != 10 || report.ByUser[0].Username != "carol" {
		t.Fatalf("carol by_user %+v", report.ByUser)
	}
	report, err = f.capability.store.Usage(asUser(identityDefaultTenant, ownerAlice)(t.Context()), "", time.Time{}, time.Time{})
	if err != nil || len(report.ByUser) != 0 {
		t.Fatalf("alice 不应看到 carol 的用量 %+v %v", report.ByUser, err)
	}
}
