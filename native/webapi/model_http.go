package webapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	provider "github.com/chainreactors/cyber/agent/provider"
	aop "github.com/chainreactors/cyber/aop"
	"github.com/uptrace/bun"

	webservice "github.com/chainreactors/cyber/pkg/web/service"
)

// 我的模型接口（native/TENANCY.md §13.5）。个人档只给本人（身份 UserID）；访问密钥（无用户）400。
// 读写个人档在 system("") 下按 owner_user_id = 本人 过滤（表不属租户，§13.3）；密钥只写不回显（api_key_set）。

func meUser(r *http.Request) (webservice.Identity, bool) {
	identity, ok := webservice.IdentityFrom(r.Context())
	return identity, ok && strings.TrimSpace(identity.UserID) != ""
}

func writeNoUser(w http.ResponseWriter) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": "user_required", "message": "我的模型只对登录用户开放（访问密钥没有个人模型）"})
}

// listProfiles 读本人全部档（system("")）。
func (s *taskStore) listProfiles(ctx context.Context, userID string) ([]*modelProfile, error) {
	var rows []*modelProfile
	err := s.read(scanCtx(ctx), func(ctx context.Context, db bun.IDB) error {
		return db.NewSelect().Model(&rows).Where("owner_user_id = ?", userID).Scan(ctx)
	})
	sortedProfiles(rows)
	return rows, err
}

// modelsView 是 GET /me/models 的响应体。
func (c *Capability) modelsView(ctx context.Context, userID string) (map[string]any, error) {
	rows, err := c.store.listProfiles(ctx, userID)
	if err != nil {
		return nil, err
	}
	user, err := c.store.userModel(scanCtx(ctx), userID)
	if err != nil {
		return nil, err
	}
	activeID := ""
	if user != nil {
		activeID = user.ActiveProfileID
	}
	items := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		items = append(items, profileView(row, row.ID == activeID))
	}
	platform, llm, err := c.store.platformLLM(scanCtx(ctx))
	if err != nil {
		return nil, err
	}
	allow := platform != nil && platform.AllowUsers
	summary := platformSummary(llm, allow)
	// 平台默认对本人是否可用：已配置且开关允许（规则对所有用户一致）。
	summary["usable"] = summary["configured"] == true && allow
	effective, err := c.resolveEffective(ctx, userID)
	if err != nil {
		return nil, err
	}
	source := modelSourceNone
	if effective.available() {
		source = effective.Source
	}
	return map[string]any{"items": items, "active_profile_id": activeID, "platform": summary, "source": source,
		"effective": effectiveSummary(effective)}, nil
}

// effectiveSummary 是生效档摘要（名称/供应商/模型；不含密钥）。
func effectiveSummary(e effectiveModel) map[string]any {
	if !e.available() {
		return nil
	}
	name := ""
	if e.Profile != nil {
		name = e.Profile.Name
	}
	return map[string]any{"source": e.Source, "profile_id": e.ProfileID, "name": name, "provider": e.Config.Provider, "model": e.Config.Model}
}

// GET /api/webapi/me/models
func (c *Capability) handleMeModels(w http.ResponseWriter, r *http.Request) {
	identity, ok := meUser(r)
	if !ok {
		writeNoUser(w)
		return
	}
	view, err := c.modelsView(r.Context(), identity.UserID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取模型配置失败")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, view)
}

// sealModelKey 加密个人档密钥（AAD＝model:<档 id>）。
func (c *Capability) sealModelKey(profileID, key string) (string, error) {
	if key == "" {
		return "", nil
	}
	aead, err := c.secrets.load(true)
	if err != nil {
		return "", err
	}
	return sealWithAAD(aead, modelKeyAAD(profileID), key)
}

func isUniqueName(err error) bool {
	return err != nil && strings.Contains(err.Error(), "23505")
}

// POST /api/webapi/me/models
func (c *Capability) handleMeModelCreate(w http.ResponseWriter, r *http.Request) {
	identity, ok := meUser(r)
	if !ok {
		writeNoUser(w)
		return
	}
	var body modelProfileInput
	if err := decodeJSONBody(r, &body, true, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	in, err := validateModelProfile(&body)
	if err == nil {
		err = c.checkModelEndpoint(in)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if in.APIKey == "" {
		writeError(w, http.StatusBadRequest, "请填写密钥")
		return
	}
	id := profileIDPrefix + newSessionID() + newSessionID()
	cipher, err := c.sealModelKey(id, in.APIKey)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "加密密钥失败")
		return
	}
	now := nowRFC3339()
	row := modelProfileFromInput(identity.UserID, id, in, cipher, now)
	activated := false
	err = c.store.write(scanCtx(r.Context()), nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewInsert().Model(row).Exec(ctx); err != nil {
			return err
		}
		// 第一档自动成为当前档（还没有当前档时），免得建了档仍“无可用模型”。
		res, err := tx.ExecContext(ctx, `UPDATE webapi_user_models SET active_profile_id = ?, updated_at = ? WHERE user_id = ? AND active_profile_id = ''`, id, now, identity.UserID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		activated = n > 0
		return nil
	})
	if isUniqueName(err) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "name_taken", "message": "已有同名配置"})
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存模型配置失败")
		return
	}
	if !activated {
		// 还没有用户行（从未打开过“我的模型”）：建行并设当前档。
		if user, err := c.store.ensureUserModel(r.Context(), identity.UserID); err == nil && user.ActiveProfileID == "" {
			activated = c.store.setActiveProfile(r.Context(), identity.UserID, id, "") == nil
		}
	}
	c.auditModelProfile(r.Context(), "model.profile_create", id, row.Name, row.Provider, row.Model)
	if activated {
		c.auditModelProfile(r.Context(), "model.select", id, row.Name, row.Provider, row.Model)
		c.reloadUserModel(r.Context(), identity.UserID)
	}
	writeJSON(w, http.StatusCreated, profileView(row, activated))
}

// setActiveProfile 切当前档（profileID "" ＝不选）；expectOld 非空时只在当前档仍为它时改（删除用）。
func (s *taskStore) setActiveProfile(ctx context.Context, userID, profileID, expectOld string) error {
	if _, err := s.ensureUserModel(ctx, userID); err != nil {
		return err
	}
	return s.write(scanCtx(ctx), nil, func(ctx context.Context, tx bun.Tx) error {
		query := `UPDATE webapi_user_models SET active_profile_id = ?, updated_at = ? WHERE user_id = ?`
		args := []any{profileID, nowRFC3339(), userID}
		if expectOld != "" {
			query += ` AND active_profile_id = ?`
			args = append(args, expectOld)
		}
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	})
}

// PUT /api/webapi/me/models/{id}：api_key 省略或空＝保留原密钥（改其它字段不要求重填）。
func (c *Capability) handleMeModelUpdate(w http.ResponseWriter, r *http.Request) {
	identity, ok := meUser(r)
	if !ok {
		writeNoUser(w)
		return
	}
	id := r.PathValue("id")
	existing, err := c.store.modelProfileRow(scanCtx(r.Context()), identity.UserID, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取模型配置失败")
		return
	}
	if existing == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "模型配置不存在"})
		return
	}
	var body modelProfileInput
	if err := decodeJSONBody(r, &body, true, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	in, err := validateModelProfile(&body)
	if err == nil {
		err = c.checkModelEndpoint(in)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cipher := existing.APIKeyCipher
	if in.APIKey != "" {
		if cipher, err = c.sealModelKey(id, in.APIKey); err != nil {
			writeError(w, http.StatusInternalServerError, "加密密钥失败")
			return
		}
	}
	row := modelProfileFromInput(identity.UserID, id, in, cipher, nowRFC3339())
	row.CreatedAt = existing.CreatedAt
	err = c.store.write(scanCtx(r.Context()), nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewUpdate().Model(row).Column("name", "provider", "base_url", "api_key_cipher", "model", "proxy", "max_tokens", "context_window", "timeout", "images", "updated_at").
			Where("id = ? AND owner_user_id = ?", id, identity.UserID).Exec(ctx)
		return err
	})
	if isUniqueName(err) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "name_taken", "message": "已有同名配置"})
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存模型配置失败")
		return
	}
	user, _ := c.store.userModel(scanCtx(r.Context()), identity.UserID)
	active := user != nil && user.ActiveProfileID == id
	c.auditModelProfile(r.Context(), "model.profile_update", id, row.Name, row.Provider, row.Model)
	if active {
		c.reloadUserModel(r.Context(), identity.UserID)
	}
	writeJSON(w, http.StatusOK, profileView(row, active))
}

// DELETE /api/webapi/me/models/{id}：删当前档 → 当前档清空（回落平台默认或无可用模型）。
func (c *Capability) handleMeModelDelete(w http.ResponseWriter, r *http.Request) {
	identity, ok := meUser(r)
	if !ok {
		writeNoUser(w)
		return
	}
	id := r.PathValue("id")
	existing, err := c.store.modelProfileRow(scanCtx(r.Context()), identity.UserID, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取模型配置失败")
		return
	}
	if existing == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "模型配置不存在"})
		return
	}
	wasActive := false
	err = c.store.write(scanCtx(r.Context()), nil, func(ctx context.Context, tx bun.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE webapi_user_models SET active_profile_id = '', updated_at = ? WHERE user_id = ? AND active_profile_id = ?`, nowRFC3339(), identity.UserID, id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		wasActive = n > 0
		_, err = tx.ExecContext(ctx, `DELETE FROM webapi_model_profiles WHERE id = ? AND owner_user_id = ?`, id, identity.UserID)
		return err
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "删除模型配置失败")
		return
	}
	c.auditModelProfile(r.Context(), "model.profile_delete", id, existing.Name, existing.Provider, existing.Model)
	if wasActive {
		c.reloadUserModel(r.Context(), identity.UserID)
	}
	view, err := c.modelsView(r.Context(), identity.UserID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取模型配置失败")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// PUT /api/webapi/me/model {"active_profile_id": "<id>"|""}：切当前档，触发 Reload（只影响之后的轮次）。
func (c *Capability) handleMeModelSelect(w http.ResponseWriter, r *http.Request) {
	identity, ok := meUser(r)
	if !ok {
		writeNoUser(w)
		return
	}
	var body struct {
		ActiveProfileID *string `json:"active_profile_id"`
	}
	if err := decodeJSONBody(r, &body, true, false); err != nil || body.ActiveProfileID == nil {
		writeError(w, http.StatusBadRequest, "请求体须为 {\"active_profile_id\": \"<id>\" 或 \"\"}")
		return
	}
	id := strings.TrimSpace(*body.ActiveProfileID)
	var row *modelProfile
	if id != "" {
		var err error
		if row, err = c.store.modelProfileRow(scanCtx(r.Context()), identity.UserID, id); err != nil {
			writeError(w, http.StatusInternalServerError, "读取模型配置失败")
			return
		}
		if row == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "模型配置不存在"})
			return
		}
	}
	if err := c.store.setActiveProfile(r.Context(), identity.UserID, id, ""); err != nil {
		writeError(w, http.StatusInternalServerError, "切换当前档失败")
		return
	}
	if row != nil {
		c.auditModelProfile(r.Context(), "model.select", id, row.Name, row.Provider, row.Model)
	} else {
		c.auditModelProfile(r.Context(), "model.select", "", "", "", "")
	}
	c.reloadUserModel(r.Context(), identity.UserID)
	c.handleMeModelGet(w, r)
}

// GET /api/webapi/me/model：生效档摘要 + 本人模型节点（先 Ensure，按需启动）。
func (c *Capability) handleMeModelGet(w http.ResponseWriter, r *http.Request) {
	identity, ok := meUser(r)
	if !ok {
		writeNoUser(w)
		return
	}
	effective, err := c.resolveEffective(r.Context(), identity.UserID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取模型配置失败")
		return
	}
	user, err := c.store.ensureUserModel(r.Context(), identity.UserID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取模型节点失败")
		return
	}
	source := modelSourceNone
	if effective.available() {
		source = effective.Source
	}
	node := map[string]any{"node_id": user.NodeID, "online": false, "ready": false, "model": "", "config_error": ""}
	if nodes := c.modelNodes(); nodes != nil {
		ensureCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		nodeID, err := nodes.Ensure(ensureCtx, identity.UserID)
		cancel()
		if err == nil {
			node["node_id"] = nodeID
		}
		if c.launcher != nil {
			if agent := findAgent(c.launcher.Agents(), node["node_id"].(string)); agent != nil {
				status := agent.GetStatus()
				node["online"] = true
				node["model"] = status.GetModel()
				node["config_error"] = status.GetConfigError()
				node["ready"] = source != modelSourceNone && status.GetModel() == effective.Config.Model && status.GetConfigError() == ""
			}
		}
	}
	response := map[string]any{"source": source, "effective": effectiveSummary(effective), "active_profile_id": user.ActiveProfileID, "node": node}
	if source == modelSourceNone {
		response["message"] = noModelMessage
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, response)
}

// POST /api/webapi/me/models/{id}/test：用该档发一次最小判断请求测试连接（计用量角色 probe，不计入任务）。
func (c *Capability) handleMeModelTest(w http.ResponseWriter, r *http.Request) {
	identity, ok := meUser(r)
	if !ok {
		writeNoUser(w)
		return
	}
	row, err := c.store.modelProfileRow(scanCtx(r.Context()), identity.UserID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取模型配置失败")
		return
	}
	if row == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "模型配置不存在"})
		return
	}
	config, err := c.providerConfig(r.Context(), row)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "已保存的密钥无法解密，请重新填写"})
		return
	}
	writeJSON(w, http.StatusOK, c.probeModel(r.Context(), config))
}

// ---- 管理员 ----

// GET /api/webapi/admin/model-users：各用户是否已配置、当前档名称/供应商/模型、是否在用平台默认；不含密钥。
func (c *Capability) handleAdminModelUsers(w http.ResponseWriter, r *http.Request) {
	if _, ok := adminAllowed(r); !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		return
	}
	ctx := scanCtx(r.Context())
	type userRow struct {
		ID          string `bun:"id"`
		Username    string `bun:"username"`
		DisplayName string `bun:"display_name"`
		Role        string `bun:"role"`
		Disabled    bool   `bun:"disabled"`
		Profiles    int    `bun:"profiles"`
		NodeID      string `bun:"node_id"`
	}
	var users []userRow
	err := c.store.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewRaw(`SELECT u.id, u.username, u.display_name, u.role, u.disabled,
  (SELECT count(*) FROM webapi_model_profiles p WHERE p.owner_user_id = u.id) AS profiles,
  COALESCE(m.node_id, '') AS node_id
FROM users u LEFT JOIN webapi_user_models m ON m.user_id = u.id ORDER BY u.created_at COLLATE "C", u.id COLLATE "C"`).Scan(ctx, &users)
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取用户模型状态失败")
		return
	}
	platform, llm, err := c.store.platformLLM(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取平台默认模型失败")
		return
	}
	allow := platform != nil && platform.AllowUsers
	running := map[string]bool{}
	if nodes := c.modelNodes(); nodes != nil {
		for _, id := range nodes.Running() {
			running[id] = true
		}
	}
	items := make([]map[string]any, 0, len(users))
	for _, u := range users {
		effective, err := c.resolveEffective(ctx, u.ID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "读取用户模型状态失败")
			return
		}
		source := modelSourceNone
		if effective.available() {
			source = effective.Source
		}
		items = append(items, map[string]any{"user_id": u.ID, "username": u.Username, "display_name": u.DisplayName, "role": u.Role,
			"disabled": u.Disabled, "profiles": u.Profiles, "configured": u.Profiles > 0, "source": source, "uses_platform": source == modelSourcePlatform,
			"effective": effectiveSummary(effective), "node_id": u.NodeID, "node_running": running[u.ID]})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "platform": platformSummary(llm, allow)})
}

// PUT /api/webapi/admin/platform-model/policy {"allow_users": bool}
func (c *Capability) handleAdminModelPolicy(w http.ResponseWriter, r *http.Request) {
	if _, ok := adminAllowed(r); !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		return
	}
	var body struct {
		AllowUsers *bool `json:"allow_users"`
	}
	if err := decodeJSONBody(r, &body, true, false); err != nil || body.AllowUsers == nil {
		writeError(w, http.StatusBadRequest, "请求体须为 {\"allow_users\": true|false}")
		return
	}
	if err := c.store.setPlatformAllow(r.Context(), *body.AllowUsers); err != nil {
		writeError(w, http.StatusInternalServerError, "保存平台默认开关失败")
		return
	}
	c.auditModelPolicy(r.Context(), *body.AllowUsers)
	c.ReloadPlatformUsers(r.Context())
	_, llm, err := c.store.platformLLM(scanCtx(r.Context()))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取平台默认模型失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"platform": platformSummary(llm, *body.AllowUsers)})
}

// setPlatformAllow 写平台默认开关（无行时建空行）。
func (s *taskStore) setPlatformAllow(ctx context.Context, allow bool) error {
	return s.write(scanCtx(ctx), nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO webapi_platform_model (id, allow_users, updated_at) VALUES (?, ?, ?)
ON CONFLICT (id) DO UPDATE SET allow_users = EXCLUDED.allow_users, updated_at = EXCLUDED.updated_at`, platformModelID, allow, nowRFC3339())
		return err
	})
}

// probeSessionID 标记“测试连接”的用量行（无会话、无任务；记在判断用量表，session_id 固定为它，§13.5 角色 probe）。
const probeSessionID = "model-probe"

// probeModel 用给定配置发一次最小请求；返回是否成功、延迟、模型回显（不含密钥）。用量按调用者计（不计入任务）。
func (c *Capability) probeModel(ctx context.Context, config provider.ProviderConfig) map[string]any {
	if config.Timeout <= 0 {
		config.Timeout = 30
	}
	client, err := c.judges.llmProvider(config)
	if err != nil {
		return map[string]any{"ok": false, "error": "模型配置无效：请检查供应商、地址与模型"}
	}
	timeout := time.Duration(config.Timeout) * time.Second
	request := &provider.ChatCompletionRequest{Purpose: "wscyber-model-probe", Timeout: timeout, MaxTokens: 16,
		Messages: []*aop.Message{provider.TextMessage("user", "ping")}}
	callCtx, cancel := context.WithTimeout(ctx, timeout+time.Second)
	defer cancel()
	started := time.Now()
	response, err := client.ChatCompletion(callCtx, request)
	latency := time.Since(started).Milliseconds()
	if err != nil || response == nil || response.Error != nil {
		message := "连接失败"
		var apiErr *provider.APIError
		switch {
		case errors.Is(err, provider.ErrCallTimeout), errors.Is(err, context.DeadlineExceeded):
			message = "连接超时"
		case errors.As(err, &apiErr), response != nil && response.Error != nil:
			message = "模型服务返回错误（请检查密钥、模型名与地址）"
		}
		return map[string]any{"ok": false, "error": message, "latency_ms": latency}
	}
	c.recordJudgeUsage(ctx, probeSessionID, "", config.Model, response.Usage)
	return map[string]any{"ok": true, "latency_ms": latency, "model": config.Model}
}
