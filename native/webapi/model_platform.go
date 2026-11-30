package webapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	provider "github.com/chainreactors/cyber/agent/provider"
	"github.com/chainreactors/cyber/core/types"
	cfg "github.com/chainreactors/cyber/pkg/config"
	managementapi "github.com/chainreactors/cyber/pkg/web/api"
	"github.com/chainreactors/cyber/pkg/web/host"
	webservice "github.com/chainreactors/cyber/pkg/web/service"
	"github.com/uptrace/bun"
	"google.golang.org/protobuf/proto"
)

// 平台默认档的数据库版 ConfigStore（native/TENANCY.md §13.4“上游 Config Service 与配置下发”）：上游 ConfigService
// （GetConfig/UpdateConfig/ActivateProfile）照旧作为管理员编辑平台默认档的入口，读写 webapi_platform_model 单行，
// 不再读写 state-dir cyber.yaml。只接受 LLM 章节；密钥按档加密（AAD model:platform:<档 id>），llm_json 不含密钥。
// GetDistributeConfig 返回含密钥的配置（上游 View 只回 api_key_configured；节点广播需要密钥给外部节点）。

// PlatformConfigStore 实现 webservice.ConfigStore 四方法。
type PlatformConfigStore struct {
	c *Capability
	// Validate 是额外校验（演示模式限定本机模拟端点）；nil＝只做通用 LLM 校验。
	Validate func(*types.DistributeConfig) error
	// Committed 在提交成功后调用（审计 model_config.*）。
	Committed func(ctx context.Context)
}

var _ webservice.ConfigStore = (*PlatformConfigStore)(nil)

// platformConfigPath 是上游 ConfigView.path 的显示值（不是文件）。
const platformConfigPath = "database:webapi_platform_model"

// PlatformConfigStore 返回本能力的平台默认档存储。
func (c *Capability) PlatformConfigStore() *PlatformConfigStore { return &PlatformConfigStore{c: c} }

// GetDistributeConfig：当前平台默认档（含密钥）；无行＝空配置（loaded=false）。
func (s *PlatformConfigStore) GetDistributeConfig(ctx context.Context) (string, bool, *types.DistributeConfig, error) {
	if err := ctx.Err(); err != nil {
		return "", false, nil, err
	}
	row, llm, err := s.c.store.platformLLM(scanCtx(ctx))
	if err != nil {
		return "", false, nil, managementapi.Errorf(managementapi.CodeFailedPrecondition, "无法读取平台默认模型配置")
	}
	value := &types.DistributeConfig{}
	if row == nil || llm == nil {
		return platformConfigPath, false, value, nil
	}
	keys, err := s.c.platformKeys(ctx, row)
	if err != nil {
		return "", false, nil, managementapi.Errorf(managementapi.CodeFailedPrecondition, "平台默认模型密钥无法解密（密钥文件可能被替换）")
	}
	for _, entry := range llm.GetProviders() {
		entry.ApiKey = keys[entry.GetId()]
	}
	value.Llm = llm
	return platformConfigPath, true, value, nil
}

// PrepareDistributeConfig：只接受 LLM 章节；未给密钥的档保留原密钥（上游 PreserveLLMProfileSecrets）。
func (s *PlatformConfigStore) PrepareDistributeConfig(ctx context.Context, value *types.DistributeConfig) (*webservice.PreparedConfig, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validatePlatformConfig(value); err != nil {
		return nil, err
	}
	_, _, current, err := s.GetDistributeConfig(ctx)
	if err != nil {
		return nil, err
	}
	next := &types.DistributeConfig{}
	if value != nil && value.Llm != nil {
		next.Llm = proto.CloneOf(value.Llm)
	} else if current.GetLlm() != nil {
		next.Llm = proto.CloneOf(current.Llm)
	}
	if next.Llm != nil {
		cfg.NormalizeLLMConfig(next.Llm)
		host.PreserveLLMProfileSecrets(next.Llm, current.GetLlm())
	}
	if s.Validate != nil {
		if err := s.Validate(next); err != nil {
			return nil, err
		}
	}
	return &webservice.PreparedConfig{Config: next, TargetPath: platformConfigPath}, nil
}

// CommitDistributeConfig 写平台默认档（保留 allow_users），提交后通知各用户节点重新解析（只有在用平台默认的会变）。
func (s *PlatformConfigStore) CommitDistributeConfig(ctx context.Context, prepared *webservice.PreparedConfig) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if prepared == nil || prepared.Config == nil {
		return fmt.Errorf("prepared config is incomplete")
	}
	if err := s.c.writePlatformLLM(ctx, prepared.Config.GetLlm(), nil); err != nil {
		return managementapi.Errorf(managementapi.CodeFailedPrecondition, "无法保存平台默认模型配置")
	}
	if s.Committed != nil {
		s.Committed(ctx)
	}
	s.c.ReloadPlatformUsers(ctx)
	return nil
}

// DiscardDistributeConfig：准备阶段不落任何东西，无需清理。
func (s *PlatformConfigStore) DiscardDistributeConfig(*webservice.PreparedConfig) {}

// validatePlatformConfig：只接受 LLM 章节（同 --model-config 模式的限制）。
func validatePlatformConfig(value *types.DistributeConfig) error {
	if value == nil {
		return nil
	}
	if proto.Size(value.Agent) != 0 || proto.Size(value.Traffic) != 0 || proto.Size(value.Node) != 0 ||
		len(value.Extensions) != 0 || len(value.ProtoReflect().GetUnknown()) != 0 {
		return managementapi.Errorf(managementapi.CodeInvalidArgument, "平台默认模型只接受模型配置，不接受 Agent、流量、节点或扩展设置")
	}
	if err := managementapi.ValidateLLMConfig(value.Llm); err != nil {
		return managementapi.Errorf(managementapi.CodeInvalidArgument, "模型配置无效：请检查供应商、模型、配置标识和数值范围")
	}
	return nil
}

// writePlatformLLM 写平台默认档：llm_json 不含密钥，密钥按档加密进 keys_cipher。allow 非空时同时写开关（导入用）。
func (c *Capability) writePlatformLLM(ctx context.Context, llm *types.LLMConfig, allow *bool) error {
	stripped, sealed, err := c.sealPlatformLLM(llm)
	if err != nil {
		return err
	}
	return c.store.write(scanCtx(ctx), nil, func(ctx context.Context, tx bun.Tx) error {
		return upsertPlatformTx(ctx, tx, stripped, sealed, allow, nil)
	})
}

func (c *Capability) sealPlatformLLM(llm *types.LLMConfig) (string, string, error) {
	if llm == nil {
		return "", "{}", nil
	}
	clone := proto.CloneOf(llm)
	sealed := map[string]string{}
	for _, entry := range clone.GetProviders() {
		if key := strings.TrimSpace(entry.GetApiKey()); key != "" {
			aead, err := c.secrets.load(true)
			if err != nil {
				return "", "", err
			}
			cipher, err := sealWithAAD(aead, []byte(platformModelAADPrefix+entry.GetId()), key)
			if err != nil {
				return "", "", err
			}
			sealed[entry.GetId()] = cipher
		}
		entry.ApiKey = ""
	}
	raw, err := encodeLLMConfig(clone)
	if err != nil {
		return "", "", err
	}
	keys, err := json.Marshal(sealed)
	return raw, string(keys), err
}

func upsertPlatformTx(ctx context.Context, tx bun.Tx, llmJSON, keys string, allow *bool, pending *bool) error {
	now := nowRFC3339()
	allowValue, pendingValue := false, false
	if allow != nil {
		allowValue = *allow
	}
	if pending != nil {
		pendingValue = *pending
	}
	set := "llm_json = EXCLUDED.llm_json, keys_cipher = EXCLUDED.keys_cipher, updated_at = EXCLUDED.updated_at"
	if allow != nil {
		set += ", allow_users = EXCLUDED.allow_users"
	}
	if pending != nil {
		set += ", import_admin_pending = EXCLUDED.import_admin_pending"
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO webapi_platform_model (id, llm_json, keys_cipher, allow_users, import_admin_pending, updated_at) VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (id) DO UPDATE SET `+set, platformModelID, llmJSON, keys, allowValue, pendingValue, now)
	return err
}

// PlatformModel 返回平台默认档的当前档引擎配置（含密钥）；未配置为空。没有任何管理员时的“无主节点”用它（Hub 调用）。
func (c *Capability) PlatformModel(ctx context.Context) (provider.ProviderConfig, error) {
	return c.platformActiveConfig(ctx)
}

// ---- 旧单用户预览迁移（§13.7） ----

// ModelImport 是 cyber.yaml 导入结果（Hub 启动时一行提示用）。
type ModelImport struct {
	Imported   bool // 本次导入了平台默认档
	Profiles   int  // 复制给首个管理员的个人档数
	AdminID    string
	Pending    bool // 还没有管理员，个人档复制推迟到首个管理员出现
	ActiveName string
}

// ImportLegacyModelConfig 把旧全局模型配置（state-dir model-config/cyber.yaml，已由调用方解析成 LLMConfig，含密钥）导入：
//  1. 平台默认档为空时写入（allow_users 按 §16.1 默认关闭——首个管理员另有个人档，升级前的行为不变）；
//  2. 已有管理员：全部档复制为最早管理员的个人档，当前档＝yaml 当前档，节点 ID＝旧节点（§13.7）；没有管理员：标记待办，
//     首个管理员出现时（Hub 启动、或其模型行首次建立时）完成。
//
// 平台默认档已存在时什么都不做（幂等；调用方随后把 yaml 改名）。
func (c *Capability) ImportLegacyModelConfig(ctx context.Context, llm *types.LLMConfig) (ModelImport, error) {
	var result ModelImport
	if llm == nil || len(llm.GetProviders()) == 0 {
		return result, nil
	}
	cfg.NormalizeLLMConfig(llm)
	stripped, sealed, err := c.sealPlatformLLM(llm)
	if err != nil {
		return result, err
	}
	err = c.store.write(scanCtx(ctx), []string{webapiWriteLock, "wscyber:model-import"}, func(ctx context.Context, tx bun.Tx) error {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM webapi_platform_model WHERE id = ?)`, platformModelID).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return nil
		}
		allow, pending := false, true
		if err := upsertPlatformTx(ctx, tx, stripped, sealed, &allow, &pending); err != nil {
			return err
		}
		result.Imported = true
		if active := cfg.ActiveLLMProvider(llm); active != nil {
			result.ActiveName = active.GetName()
		}
		copied, adminID, err := c.copyPlatformToFirstAdminTx(ctx, tx, llm)
		if err != nil {
			return err
		}
		result.Profiles, result.AdminID, result.Pending = copied, adminID, adminID == ""
		return nil
	})
	return result, err
}

// CompleteModelImport 完成推迟的个人档复制（有待办且已有管理员时）；幂等。返回复制的档数。
func (c *Capability) CompleteModelImport(ctx context.Context) (ModelImport, error) {
	var result ModelImport
	row, llm, err := c.store.platformLLM(scanCtx(ctx))
	if err != nil || row == nil || !row.ImportAdminPending {
		return result, err
	}
	keys, err := c.platformKeys(ctx, row)
	if err != nil {
		return result, err
	}
	for _, entry := range llm.GetProviders() {
		entry.ApiKey = keys[entry.GetId()]
	}
	err = c.store.write(scanCtx(ctx), []string{webapiWriteLock, "wscyber:model-import"}, func(ctx context.Context, tx bun.Tx) error {
		var pending bool
		if err := tx.QueryRowContext(ctx, `SELECT import_admin_pending FROM webapi_platform_model WHERE id = ? FOR UPDATE`, platformModelID).Scan(&pending); err != nil || !pending {
			return err
		}
		copied, adminID, err := c.copyPlatformToFirstAdminTx(ctx, tx, llm)
		if err != nil || adminID == "" {
			return err
		}
		result.Profiles, result.AdminID = copied, adminID
		return nil
	})
	return result, err
}

// copyPlatformToFirstAdminTx 把 llm（含密钥）的全部档复制为最早管理员的个人档并设当前档与旧节点 ID，清除待办标记。
// 没有管理员返回 ("", nil)（待办保持）。管理员已有个人档时不复制（只清标记），避免重复。
func (c *Capability) copyPlatformToFirstAdminTx(ctx context.Context, tx bun.Tx, llm *types.LLMConfig) (int, string, error) {
	var adminID string
	err := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE role = 'admin' ORDER BY created_at COLLATE "C", id COLLATE "C" LIMIT 1`).Scan(&adminID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", err
	}
	var existing int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM webapi_model_profiles WHERE owner_user_id = ?`, adminID).Scan(&existing); err != nil {
		return 0, "", err
	}
	copied, activeID := 0, ""
	if existing == 0 {
		active := cfg.ActiveLLMProvider(llm)
		names := map[string]bool{}
		for _, entry := range llm.GetProviders() {
			name := strings.TrimSpace(entry.GetName())
			if name == "" {
				name = entry.GetModel()
			}
			for base, n := name, 2; names[name]; n++ {
				name = fmt.Sprintf("%s（%d）", base, n)
			}
			names[name] = true
			id := profileIDPrefix + newSessionID() + newSessionID()
			cipher, err := c.sealModelKey(id, strings.TrimSpace(entry.GetApiKey()))
			if err != nil {
				return 0, "", err
			}
			now := nowRFC3339()
			row := &modelProfile{ID: id, OwnerUserID: adminID, Name: name, Provider: provider.NormalizeProvider(entry.GetProvider()), BaseURL: entry.GetBaseUrl(),
				APIKeyCipher: cipher, Model: entry.GetModel(), Proxy: entry.GetProxy(), MaxTokens: entry.GetMaxTokens(), ContextWin: entry.GetContextWindow(),
				Timeout: entry.GetTimeout(), Images: entry.Images, CreatedAt: now, UpdatedAt: now}
			if row.Provider == "" {
				row.Provider = provider.ProviderOpenAI
			}
			if _, err := tx.NewInsert().Model(row).Exec(ctx); err != nil {
				return 0, "", err
			}
			if active != nil && entry.GetId() == active.GetId() {
				activeID = id
			}
			copied++
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO webapi_user_models (user_id, active_profile_id, node_id, updated_at) VALUES (?, ?, ?, ?)
ON CONFLICT (user_id) DO UPDATE SET active_profile_id = CASE WHEN webapi_user_models.active_profile_id = '' THEN EXCLUDED.active_profile_id ELSE webapi_user_models.active_profile_id END,
  node_id = EXCLUDED.node_id, updated_at = EXCLUDED.updated_at`, adminID, activeID, legacyModelNodeID, nowRFC3339()); err != nil {
		return 0, "", err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE webapi_platform_model SET import_admin_pending = false WHERE id = ?`, platformModelID); err != nil {
		return 0, "", err
	}
	log.Printf("webapi 模型配置导入：已复制 %d 个档为首个管理员的个人档", copied)
	return copied, adminID, nil
}
