package webapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	provider "github.com/chainreactors/cyber/agent/provider"
	"github.com/chainreactors/cyber/core/types"
	cfg "github.com/chainreactors/cyber/pkg/config"
	managementapi "github.com/chainreactors/cyber/pkg/web/api"
	"github.com/uptrace/bun"
	"google.golang.org/protobuf/encoding/protojson"
)

// 研究模型按用户（native/TENANCY.md §13，迁移 0014）。
//
// 每个用户（含管理员）可有多档个人模型档、选一档为当前档；管理员另设平台默认档（上游 ConfigService 编辑，
// 存 webapi_platform_model）与“允许没配模型的用户使用平台默认”开关（默认关闭，§16.1）。
// 生效顺序：个人当前档 → （允许时）平台默认档 → 无可用模型。
//
// 模型节点按所有者划分（§13.4 方案 C）：每个用户一个进程内模型节点，节点的 Profile 只解析所有者的生效档；
// 这里只提供“解析”与“节点归属”，节点本身在 cmd/wscyber-hub 的管理器里。
// 三张表都不是租户业务表（pgschema.UserTables）：个人档与当前档按用户，平台默认档是平台级单行。

const (
	// modelKeyAADPrefix：个人档密文 AAD＝model:<档 id>；不能把密文挪到另一档。
	modelKeyAADPrefix = "model:"
	// platformModelID 是平台默认档的固定单行 ID。
	platformModelID = "default"
	// platformModelAADPrefix：平台默认档每个档的密文 AAD＝model:platform:<档 id>。
	platformModelAADPrefix = "model:platform:"
	// profileIDPrefix 是新建个人档的 ID 前缀（随机后缀）。
	profileIDPrefix = "mp_"
)

// 模型档经过的上游契约字段（§13.1，沿用 LLMProviderConfig）。
type modelProfileInput struct {
	Name          string `json:"name"`
	Provider      string `json:"provider"`
	BaseURL       string `json:"base_url"`
	APIKey        string `json:"api_key"`
	Model         string `json:"model"`
	Proxy         string `json:"proxy"`
	MaxTokens     int32  `json:"max_tokens"`
	ContextWindow int32  `json:"context_window"`
	Timeout       int32  `json:"timeout"`
	Images        *bool  `json:"images"`
}

// modelProfile 是库中的一行个人档（api_key_cipher 从不出接口）。
type modelProfile struct {
	bun.BaseModel `bun:"table:webapi_model_profiles,alias:webapi_model_profile"`

	ID           string `bun:"id,pk"`
	OwnerUserID  string `bun:"owner_user_id,notnull"`
	Name         string `bun:"name,notnull"`
	Provider     string `bun:"provider,notnull"`
	BaseURL      string `bun:"base_url,notnull"`
	APIKeyCipher string `bun:"api_key_cipher,notnull"`
	Model        string `bun:"model,notnull"`
	Proxy        string `bun:"proxy,notnull"`
	MaxTokens    int32  `bun:"max_tokens,notnull"`
	ContextWin   int32  `bun:"context_window,notnull"`
	Timeout      int32  `bun:"timeout,notnull"`
	Images       *bool  `bun:"images"`
	CreatedAt    string `bun:"created_at,notnull"`
	UpdatedAt    string `bun:"updated_at,notnull"`
}

// userModelRow 是 webapi_user_models 的一行：当前档与节点 ID。
type userModelRow struct {
	bun.BaseModel   `bun:"table:webapi_user_models,alias:webapi_user_model"`
	UserID          string `bun:"user_id,pk"`
	ActiveProfileID string `bun:"active_profile_id,notnull"`
	NodeID          string `bun:"node_id,notnull"`
	UpdatedAt       string `bun:"updated_at,notnull"`
}

// platformModelRow 是平台默认档单行。
type platformModelRow struct {
	bun.BaseModel      `bun:"table:webapi_platform_model,alias:webapi_platform_model"`
	ID                 string `bun:"id,pk"`
	LLMJSON            string `bun:"llm_json,notnull"`
	KeysCipher         string `bun:"keys_cipher,notnull"`
	AllowUsers         bool   `bun:"allow_users,notnull"`
	ImportAdminPending bool   `bun:"import_admin_pending,notnull"`
	UpdatedAt          string `bun:"updated_at,notnull"`
}

var errModelProfileNotFound = errors.New("模型档不存在")

// validateModelProfile 校验并规范化一档输入（与上游 ValidateLLMConfig 同口径，空密钥在本层按“未填”处理）。
func validateModelProfile(in *modelProfileInput) (modelProfileInput, error) {
	out := modelProfileInput{
		Name:          strings.TrimSpace(in.Name),
		Provider:      strings.ToLower(strings.TrimSpace(in.Provider)),
		BaseURL:       strings.TrimSpace(in.BaseURL),
		APIKey:        strings.TrimSpace(in.APIKey),
		Model:         strings.TrimSpace(in.Model),
		Proxy:         strings.TrimSpace(in.Proxy),
		MaxTokens:     in.MaxTokens,
		ContextWindow: in.ContextWindow,
		Timeout:       in.Timeout,
		Images:        in.Images,
	}
	if out.Name == "" {
		return out, fmt.Errorf("请填写配置名称")
	}
	if len(out.Name) > 64 {
		return out, fmt.Errorf("配置名称最长 64 个字符")
	}
	probe := &types.LLMProviderConfig{Id: "probe", Name: out.Name, Provider: out.Provider, BaseUrl: out.BaseURL, ApiKey: out.APIKey,
		Model: out.Model, Proxy: out.Proxy, MaxTokens: out.MaxTokens, ContextWindow: out.ContextWindow, Timeout: out.Timeout}
	if err := validateLLMProvider(probe); err != nil {
		return out, err
	}
	out.Provider = probe.Provider
	return out, nil
}

// validateLLMProvider 复用上游 LLM 校验：供应商、模型名、数值范围。
func validateLLMProvider(profile *types.LLMProviderConfig) error {
	if profile == nil {
		return fmt.Errorf("模型配置不能为空")
	}
	if err := managementapi.ValidateLLMConfig(&types.LLMConfig{Providers: []*types.LLMProviderConfig{profile}}); err != nil {
		return fmt.Errorf("模型配置无效：请检查供应商、模型与数值范围")
	}
	return nil
}

// modelProfileFromInput 把输入转成存储行（cipher 为已加密的密钥；修改时未给密钥由调用方传入原密文）。
func modelProfileFromInput(ownerID, id string, in modelProfileInput, cipher string, now string) *modelProfile {
	return &modelProfile{ID: id, OwnerUserID: ownerID, Name: in.Name, Provider: in.Provider, BaseURL: in.BaseURL, APIKeyCipher: cipher,
		Model: in.Model, Proxy: in.Proxy, MaxTokens: in.MaxTokens, ContextWin: in.ContextWindow, Timeout: in.Timeout, Images: in.Images,
		CreatedAt: now, UpdatedAt: now}
}

// providerConfig 把一行个人档解密成引擎配置（含密钥，绝不回显/记录）。
func (c *Capability) providerConfig(ctx context.Context, row *modelProfile) (provider.ProviderConfig, error) {
	key := ""
	if row.APIKeyCipher != "" {
		aead, err := c.secrets.load(false)
		if err != nil {
			return provider.ProviderConfig{}, err
		}
		if key, err = openSealed(aead, modelKeyAAD(row.ID), row.APIKeyCipher); err != nil {
			return provider.ProviderConfig{}, err
		}
	}
	timeout := int(row.Timeout)
	if timeout <= 0 {
		timeout = 120 // 同上游 providerConfigFromProto 的默认
	}
	return provider.ProviderConfig{Provider: row.Provider, BaseURL: row.BaseURL, APIKey: key, Model: row.Model, Proxy: row.Proxy,
		Timeout: timeout, Images: row.Images, MaxTokens: int(row.MaxTokens), ContextWindow: int(row.ContextWin)}, nil
}

func modelKeyAAD(profileID string) []byte { return []byte(modelKeyAADPrefix + profileID) }

// ---- 生效档解析（§13.1 生效顺序） ----

const (
	// modelSourceOwn：用户的个人当前档。
	modelSourceOwn = "own"
	// modelSourcePlatform：没个人档时使用平台默认档（需开关允许）。
	modelSourcePlatform = "platform"
	// modelSourceNone：无可用模型。
	modelSourceNone = "none"
)

// effectiveModel 是一次解析结果：生效档、来源与（解密后的）引擎配置。配置额外动作由调用方注入（如用量包装）。
type effectiveModel struct {
	Source    string
	Profile   *modelProfile // 仅 own 时有值（名称/供应商/模型可回显）
	ProfileID string
	Config    provider.ProviderConfig
}

func (e effectiveModel) available() bool {
	return e.Source != modelSourceNone && strings.TrimSpace(e.Config.Model) != "" && strings.TrimSpace(e.Config.APIKey) != ""
}

// platformLLM 读平台默认档的 LLMConfig（api_key 已清空；密钥另存 keys_cipher）。
func (s *taskStore) platformLLM(ctx context.Context) (*platformModelRow, *types.LLMConfig, error) {
	var row platformModelRow
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewSelect().Model(&row).Where("id = ?", platformModelID).Limit(1).Scan(ctx)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	llm, err := decodeLLMConfig(row.LLMJSON)
	return &row, llm, err
}

func decodeLLMConfig(raw string) (*types.LLMConfig, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	llm := &types.LLMConfig{}
	if err := protojson.Unmarshal([]byte(raw), llm); err != nil {
		return nil, fmt.Errorf("平台默认模型配置无法解析")
	}
	return llm, nil
}

func encodeLLMConfig(llm *types.LLMConfig) (string, error) {
	if llm == nil {
		return "", nil
	}
	raw, err := protojson.Marshal(llm)
	return string(raw), err
}

// platformKeys 解密平台默认档每个档的密钥。
func (c *Capability) platformKeys(ctx context.Context, row *platformModelRow) (map[string]string, error) {
	keys := map[string]string{}
	if row == nil || strings.TrimSpace(row.KeysCipher) == "" {
		return keys, nil
	}
	var sealed map[string]string
	if err := json.Unmarshal([]byte(row.KeysCipher), &sealed); err != nil || len(sealed) == 0 {
		return keys, nil
	}
	aead, err := c.secrets.load(false)
	if err != nil {
		return nil, err
	}
	for id, cipher := range sealed {
		if plain, err := openSealed(aead, []byte(platformModelAADPrefix+id), cipher); err == nil {
			keys[id] = plain
		}
	}
	return keys, nil
}

// modelProfileRow 读本人（或管理员读任一用户）的一档；不可见＝不存在。
func (s *taskStore) modelProfileRow(ctx context.Context, userID, profileID string) (*modelProfile, error) {
	var row modelProfile
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewSelect().Model(&row).Where("id = ? AND owner_user_id = ?", profileID, userID).Limit(1).Scan(ctx)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// userModel 读用户的当前档与节点 ID（无行＝未初始化）。
func (s *taskStore) userModel(ctx context.Context, userID string) (*userModelRow, error) {
	var row userModelRow
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewSelect().Model(&row).Where("user_id = ?", userID).Limit(1).Scan(ctx)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// resolveEffective 解析用户生效档（§13.1）：个人当前档 → （允许时）平台默认 → 无可用模型。
// 读用户行、个人档、平台默认档都在 system("") 下（按用户维度，不经租户 RLS）。
func (c *Capability) resolveEffective(ctx context.Context, userID string) (effectiveModel, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return effectiveModel{Source: modelSourceNone}, nil
	}
	ctx = scanCtx(ctx)
	user, err := c.store.userModel(ctx, userID)
	if err != nil {
		return effectiveModel{}, err
	}
	if user != nil && user.ActiveProfileID != "" {
		row, err := c.store.modelProfileRow(ctx, userID, user.ActiveProfileID)
		if err != nil {
			return effectiveModel{}, err
		}
		if row != nil && strings.TrimSpace(row.Model) != "" {
			config, err := c.providerConfig(ctx, row)
			if err != nil {
				return effectiveModel{}, err
			}
			result := effectiveModel{Source: modelSourceOwn, Profile: row, ProfileID: row.ID, Config: config}
			if result.available() {
				return result, nil
			}
		}
	}
	// 平台默认档（§13.1、§16.1）：只在“允许没配模型的用户使用平台默认”打开时可用；规则对所有用户一致（管理员也一样，
	// 管理员要用就给自己配个人档，或打开开关）。
	row, llm, err := c.store.platformLLM(ctx)
	if err != nil {
		return effectiveModel{}, err
	}
	if row == nil || !row.AllowUsers {
		return effectiveModel{Source: modelSourceNone}, nil
	}
	active := cfg.ActiveLLMProvider(llm)
	if active == nil || strings.TrimSpace(active.Model) == "" {
		return effectiveModel{Source: modelSourceNone}, nil
	}
	keys, err := c.platformKeys(ctx, row)
	if err != nil {
		return effectiveModel{}, err
	}
	config := cfg.ProviderConfigFromProto(&types.LLMConfig{Providers: []*types.LLMProviderConfig{active}, ActiveProfile: active.Id})
	config.APIKey = keys[active.Id]
	result := effectiveModel{Source: modelSourcePlatform, ProfileID: active.Id, Config: config}
	if !result.available() {
		return effectiveModel{Source: modelSourceNone}, nil
	}
	return result, nil
}

// userRole 在 system("") 下读用户角色（不存在＝普通用户口径，仍按无档处理）。
func (s *taskStore) userRole(ctx context.Context, userID string) (string, error) {
	var role string
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.QueryRowContext(ctx, `SELECT role FROM users WHERE id = ?`, userID).Scan(&role)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return identityRoleUser, nil
	}
	return role, err
}

// userDisplayName 在 system("") 下读用户显示名（节点对外显示用）。
func (s *taskStore) userDisplayName(ctx context.Context, userID string) (string, error) {
	var name string
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.QueryRowContext(ctx, `SELECT display_name FROM users WHERE id = ?`, userID).Scan(&name)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return name, err
}

// defaultNodeID 是用户模型节点 ID（§13.4）：首个管理员沿用旧节点 ID，其余 wscyber-model-u-<用户 ID 前 12 位>。
func defaultNodeID(userID string) string {
	trimmed := strings.ReplaceAll(userID, "-", "")
	if len(trimmed) > 12 {
		trimmed = trimmed[:12]
	}
	return "wscyber-model-u-" + trimmed
}

// legacyModelNodeID 是 P6c 之前唯一的正式模型节点 ID；首个管理员沿用（旧会话仍绑在可用节点上，§13.7）。
const legacyModelNodeID = "wscyber-model-node"

// ensureUserModel 返回用户的模型行，必要时建行（分配节点 ID）：首个管理员＝旧节点 ID，其余＝defaultNodeID；
// 节点 ID 已被他行占用（重名残留）时加随机后缀。
func (s *taskStore) ensureUserModel(ctx context.Context, userID string) (*userModelRow, error) {
	if row, err := s.userModel(scanCtx(ctx), userID); err != nil || row != nil {
		return row, err
	}
	role, err := s.userRole(scanCtx(ctx), userID)
	if err != nil {
		return nil, err
	}
	nodeID := defaultNodeID(userID)
	if role == identityRoleAdmin {
		var first string
		if err := s.read(scanCtx(ctx), func(ctx context.Context, db bun.IDB) error {
			return db.QueryRowContext(ctx, `SELECT id FROM users WHERE role = 'admin' ORDER BY created_at COLLATE "C", id COLLATE "C" LIMIT 1`).Scan(&first)
		}); err == nil && first == userID {
			nodeID = legacyModelNodeID
		}
	}
	row := &userModelRow{UserID: userID, NodeID: nodeID, UpdatedAt: nowRFC3339()}
	err = s.write(scanCtx(ctx), nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewInsert().Model(row).On("CONFLICT (user_id) DO NOTHING").Exec(ctx)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.userModel(scanCtx(ctx), userID)
}

// ---- 平台默认档的“当前档”（ConfigStore 兼容视图） ----

// platformActiveConfig 把平台默认档解析成引擎配置（当前档 + 密钥），供读取内容与旧 cyber.yaml 导入复用。
func (c *Capability) platformActiveConfig(ctx context.Context) (provider.ProviderConfig, error) {
	row, llm, err := c.store.platformLLM(scanCtx(ctx))
	if err != nil || row == nil {
		return provider.ProviderConfig{}, err
	}
	active := cfg.ActiveLLMProvider(llm)
	if active == nil {
		return provider.ProviderConfig{}, nil
	}
	keys, err := c.platformKeys(scanCtx(ctx), row)
	if err != nil {
		return provider.ProviderConfig{}, err
	}
	config := cfg.ProviderConfigFromProto(&types.LLMConfig{Providers: []*types.LLMProviderConfig{active}, ActiveProfile: active.Id})
	config.APIKey = keys[active.Id]
	return config, nil
}

// sortedProfiles 按创建时间、ID 排序（结果稳定）。
func sortedProfiles(rows []*modelProfile) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].CreatedAt != rows[j].CreatedAt {
			return rows[i].CreatedAt < rows[j].CreatedAt
		}
		return rows[i].ID < rows[j].ID
	})
}

// profileView 是接口里的个人档视图（绝不带密钥，只回 api_key_set）。
func profileView(row *modelProfile, active bool) map[string]any {
	view := map[string]any{
		"id": row.ID, "name": row.Name, "provider": row.Provider, "base_url": row.BaseURL, "model": row.Model,
		"proxy": row.Proxy, "max_tokens": row.MaxTokens, "context_window": row.ContextWin, "timeout": row.Timeout,
		"images": row.Images, "api_key_set": row.APIKeyCipher != "", "active": active,
		"created_at": row.CreatedAt, "updated_at": row.UpdatedAt,
	}
	return view
}

// platformSummary 是平台默认档对外摘要（不含密钥）。
func platformSummary(llm *types.LLMConfig, allowUsers bool) map[string]any {
	summary := map[string]any{"configured": false, "name": "", "provider": "", "model": "", "allow_users": allowUsers}
	active := cfg.ActiveLLMProvider(llm)
	if active != nil && strings.TrimSpace(active.Model) != "" {
		summary["configured"] = true
		summary["name"] = active.Name
		summary["provider"] = provider.NormalizeProvider(active.Provider)
		summary["model"] = active.Model
	}
	return summary
}

// ---- 审计 ----

// auditModelProfile 登记个人档的增删改/切换（平台级消息体：owner 为本人；不含密钥，只记名称/供应商/模型）。
func (c *Capability) auditModelProfile(ctx context.Context, action, profileID, name, providerName, model string) {
	detail := map[string]any{"profile_id": profileID, "name": name, "provider": providerName, "model": model}
	summary := map[string]string{"model.profile_create": "新建个人模型档", "model.profile_update": "修改个人模型档",
		"model.profile_delete": "删除个人模型档", "model.select": "切换个人模型当前档"}[action]
	if summary == "" {
		summary = "个人模型档变更"
	}
	c.audit(ctx, auditEntry{Actor: auditActorUser, Action: action, TargetKind: "model_profile", TargetID: profileID, Summary: summary, Detail: detail})
}

// auditModelPolicy 登记平台默认开关变更。
func (c *Capability) auditModelPolicy(ctx context.Context, allowUsers bool) {
	c.audit(ctx, auditEntry{Actor: auditActorUser, Action: "model.policy", TargetKind: "model_policy", TargetID: platformModelID,
		Summary: "平台默认模型开关", Detail: map[string]any{"allow_users": allowUsers}})
}

// cloneProviderConfig 复制一份可安全写入 State 的配置。
func cloneProviderConfig(value provider.ProviderConfig) provider.ProviderConfig {
	if value.Images != nil {
		images := *value.Images
		value.Images = &images
	}
	return value
}
