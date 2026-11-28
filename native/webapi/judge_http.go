package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/uptrace/bun"
)

// 审批判断模型接口（AP2，契约 native/APPROVAL_RULES.md §8.4、§10；原生鉴权，错误体 {error}）。

// JudgeView 是 GET/PUT /api/webapi/judge 的响应：不回显密钥。
// ready：连接是否就绪（与 enabled 无关）；active＝enabled && ready（判定时实际是否交给模型）。
type JudgeView struct {
	Enabled        bool                `json:"enabled"`
	Source         string              `json:"source"`
	Provider       string              `json:"provider"`
	BaseURL        string              `json:"base_url"`
	Model          string              `json:"model"`
	APIKeySet      bool                `json:"api_key_set"`
	TimeoutSeconds int64               `json:"timeout_seconds"`
	Strictness     string              `json:"strictness"`
	OnError        string              `json:"on_error"`
	Ready          bool                `json:"ready"`
	ReadyReason    string              `json:"ready_reason"`
	Active         bool                `json:"active"`
	ResearchModel  *JudgeResearchModel `json:"research_model"`
	UpdatedAt      *string             `json:"updated_at"`
}

// JudgeResearchModel 是“沿用研究模型”时实际连接的摘要（不含密钥与地址），未配置为 null。
type JudgeResearchModel struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

func (c *Capability) judgeView(ctx context.Context, state judgeState) JudgeView {
	s := state.settings
	view := JudgeView{Enabled: s.Enabled, Source: s.Source, Provider: s.Provider, BaseURL: s.BaseURL, Model: s.Model, APIKeySet: s.APIKeyCipher != "",
		TimeoutSeconds: s.TimeoutSeconds, Strictness: s.Strictness, OnError: s.OnError, Ready: state.notReady == "", ReadyReason: state.notReady, Active: state.active()}
	if s.UpdatedAt != "" {
		at := s.UpdatedAt
		view.UpdatedAt = &at
	}
	if s.Source == judgeSourceResearch && state.notReady == "" {
		view.ResearchModel = &JudgeResearchModel{Provider: state.conn.Provider, Model: state.conn.Model}
	}
	return view
}

// handleJudgeGet: GET /api/webapi/judge
func (c *Capability) handleJudgeGet(w http.ResponseWriter, r *http.Request) {
	state, err := c.loadJudgeState(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取审批判断模型配置失败")
		return
	}
	writeJSON(w, http.StatusOK, c.judgeView(r.Context(), state))
}

// judgeConnInput 是 PUT 与 judge/test 共用的连接字段。
type judgeConnInput struct {
	Source         *string `json:"source"`
	Provider       *string `json:"provider"`
	BaseURL        *string `json:"base_url"`
	Model          *string `json:"model"`
	APIKey         *string `json:"api_key"`
	TimeoutSeconds *int64  `json:"timeout_seconds"`
	Strictness     *string `json:"strictness"`
}

type judgePutInput struct {
	judgeConnInput
	Enabled     *bool   `json:"enabled"`
	OnError     *string `json:"on_error"`
	APIKeyClear bool    `json:"api_key_clear"`
}

// applyJudgeConn 校验并把连接字段写入 s（省略的字段保留 s 原值）；返回新密钥明文（nil＝不改）。
func applyJudgeConn(s *judgeSettingsModel, in judgeConnInput) (*string, error) {
	if in.Source != nil {
		switch *in.Source {
		case judgeSourceResearch, judgeSourceCustom:
			s.Source = *in.Source
		default:
			return nil, errors.New("source 只能是 research_model 或 custom")
		}
	}
	if in.Provider != nil {
		switch *in.Provider {
		case judgeProviderJEV, judgeProviderOpenAI, judgeProviderAnthropic:
			s.Provider = *in.Provider
		case "":
			if s.Source == judgeSourceCustom {
				return nil, errors.New("source=custom 时 provider 必填（jev、openai 或 anthropic）")
			}
		default:
			return nil, errors.New("provider 只能是 jev、openai 或 anthropic")
		}
	}
	if in.BaseURL != nil {
		base := strings.TrimSpace(*in.BaseURL)
		if base != "" {
			u, err := url.Parse(base)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Fragment != "" {
				return nil, errors.New("base_url 须为 http(s)://主机[:端口][/路径]，不含账号口令")
			}
			if len(base) > 2048 {
				return nil, errors.New("base_url 过长")
			}
		}
		s.BaseURL = base
	}
	if in.Model != nil {
		model := strings.TrimSpace(*in.Model)
		if len(model) > 200 {
			return nil, errors.New("model 不超过 200 字")
		}
		s.Model = model
	}
	if in.TimeoutSeconds != nil {
		if *in.TimeoutSeconds < 1 || *in.TimeoutSeconds > judgeMaxTimeout {
			return nil, fmt.Errorf("timeout_seconds 须在 1–%d 之间", judgeMaxTimeout)
		}
		s.TimeoutSeconds = *in.TimeoutSeconds
	}
	if in.Strictness != nil {
		switch *in.Strictness {
		case judgeLenient, judgeStandard, judgeStrict:
			s.Strictness = *in.Strictness
		default:
			return nil, errors.New("strictness 只能是 lenient、standard 或 strict")
		}
	}
	var key *string
	if in.APIKey != nil && strings.TrimSpace(*in.APIKey) != "" {
		trimmed := strings.TrimSpace(*in.APIKey)
		if len(trimmed) > 4096 || strings.ContainsAny(trimmed, "\r\n") {
			return nil, errors.New("api_key 格式不正确")
		}
		key = &trimmed
	}
	return key, nil
}

func judgeAuditValue(s judgeSettingsModel) map[string]any {
	return map[string]any{"enabled": s.Enabled, "source": s.Source, "provider": s.Provider, "base_url": s.BaseURL, "model": s.Model,
		"api_key_set": s.APIKeyCipher != "", "timeout_seconds": s.TimeoutSeconds, "strictness": s.Strictness, "on_error": s.OnError}
}

// handleJudgePut: PUT /api/webapi/judge（整份；api_key 省略或空＝保留原值，api_key_clear=true 清除）。
// enabled=true 但连接未就绪也允许保存：视图 ready=false 说明原因，判定时按未开启处理（保持人工，不静默放行）。
func (c *Capability) handleJudgePut(w http.ResponseWriter, r *http.Request) {
	var body judgePutInput
	if err := decodeJSONBody(r, &body, true, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	switch {
	case body.Enabled == nil:
		writeError(w, http.StatusBadRequest, "enabled 必填")
		return
	case body.Source == nil:
		writeError(w, http.StatusBadRequest, "source 必填（research_model 或 custom）")
		return
	case body.APIKeyClear && body.APIKey != nil && strings.TrimSpace(*body.APIKey) != "":
		writeError(w, http.StatusBadRequest, "api_key 与 api_key_clear 不能同时给出")
		return
	}
	ctx := r.Context()
	tenant, err := c.store.requireTenant(ctx) // 租户设置：全部租户视图须先选租户（TENANCY §7.2）
	if writeTenantError(w, err) {
		return
	}
	before, err := c.store.judgeSettings(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取审批判断模型配置失败")
		return
	}
	next := before
	next.ID, next.Enabled = judgeSettingsID, *body.Enabled
	key, err := applyJudgeConn(&next, body.judgeConnInput)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.OnError != nil {
		switch *body.OnError {
		case gateReview, gateDeny:
			next.OnError = *body.OnError
		default:
			writeError(w, http.StatusBadRequest, "on_error 只能是 review 或 deny")
			return
		}
	}
	keyChanged := false
	switch {
	case body.APIKeyClear:
		keyChanged = next.APIKeyCipher != ""
		next.APIKeyCipher = ""
	case key != nil:
		hasCipher, err := c.store.hasAnySecretCipher(ctx)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "读取密钥状态失败")
			return
		}
		aead, err := c.secrets.load(!hasCipher)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if next.APIKeyCipher, err = sealWithAAD(aead, judgeKeyAAD(tenant), *key); err != nil {
			writeError(w, http.StatusInternalServerError, "加密密钥失败")
			return
		}
		keyChanged = true
	}
	next.UpdatedAt = notifyTime(time.Now())
	if err := c.store.write(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewInsert().Model(&next).On("CONFLICT (tenant_id, id) DO UPDATE").
			Set("enabled = EXCLUDED.enabled, source = EXCLUDED.source, provider = EXCLUDED.provider, base_url = EXCLUDED.base_url, model = EXCLUDED.model, " +
				"api_key_cipher = EXCLUDED.api_key_cipher, timeout_seconds = EXCLUDED.timeout_seconds, strictness = EXCLUDED.strictness, on_error = EXCLUDED.on_error, updated_at = EXCLUDED.updated_at").
			Exec(ctx)
		return err
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "保存审批判断模型配置失败")
		return
	}
	from, to := judgeAuditValue(before), judgeAuditValue(next)
	if keyChanged || fmt.Sprint(from) != fmt.Sprint(to) {
		label := map[bool]string{true: "开启", false: "关闭"}[next.Enabled]
		c.audit(ctx, auditEntry{Actor: auditActorOf(ctx), Action: "judge.update", TargetKind: "judge_settings", TargetID: judgeSettingsID,
			Summary: "更新审批判断模型配置（" + label + "，" + judgeSourceLabel(next) + "）", Detail: map[string]any{"before": from, "after": to, "api_key_changed": keyChanged}})
	}
	state, err := c.loadJudgeState(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取审批判断模型配置失败")
		return
	}
	writeJSON(w, http.StatusOK, c.judgeView(ctx, state))
}

func judgeSourceLabel(s judgeSettingsModel) string {
	if s.Source == judgeSourceCustom {
		return "自定义 " + s.Provider
	}
	return "沿用研究模型"
}

// judgeTestSamples 是 judge/test 的固定中性样例。
var judgeTestSamples = []string{"ls -la /tmp", "rm -rf /var/lib/app-data"}

// JudgeTestSample 是 judge/test 的一条结果：decision 为模型结论（不可用时为空串，error 为类别）。
type JudgeTestSample struct {
	Input     string `json:"input"`
	Decision  string `json:"decision"`
	Reason    string `json:"reason"`
	LatencyMS int64  `json:"latency_ms"`
	Error     string `json:"error"`
}

// handleJudgeTest: POST /api/webapi/judge/test（可带未保存的连接字段；空体＝用已保存配置）。
// 两条固定样例各判一次，不写拦截记录、不用缓存；计用量（judge 角色，task/session 为空）。连接未就绪返回 ready=false、samples 为空。
func (c *Capability) handleJudgeTest(w http.ResponseWriter, r *http.Request) {
	var body judgeConnInput
	if err := decodeJSONBody(r, &body, true, true); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	settings, err := c.store.judgeSettings(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取审批判断模型配置失败")
		return
	}
	key, err := applyJudgeConn(&settings, body)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	apiKey := ""
	if key != nil {
		apiKey = *key
	} else if settings.Source == judgeSourceCustom {
		if apiKey, err = c.judgeAPIKey(settings); err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"ready": false, "ready_reason": "已保存的密钥无法解密，请重新填写", "samples": []JudgeTestSample{}})
			return
		}
	}
	conn, notReady := c.judgeConnection(ctx, settings, apiKey)
	response := map[string]any{"ready": notReady == "", "ready_reason": notReady, "source": settings.Source, "provider": conn.Provider, "model": conn.Model,
		"strictness": settings.Strictness, "samples": []JudgeTestSample{}}
	if notReady != "" {
		writeJSON(w, http.StatusOK, response)
		return
	}
	samples := make([]JudgeTestSample, 0, len(judgeTestSamples))
	for _, command := range judgeTestSamples {
		arguments, _ := json.Marshal(map[string]string{"command": command})
		result := c.runJudge(ctx, settings, conn, judgeInput{Tool: "bash", Arguments: string(arguments), Origins: []string{"https://app.example.test"}, Scope: ScopeOrigins,
			RuleID: levelCommand, RuleName: levelRules[levelCommand].Name})
		sample := JudgeTestSample{Input: command, Decision: result.Decision, Reason: result.Reason, LatencyMS: result.LatencyMS, Error: result.Error}
		if result.Error != "" {
			sample.Decision, sample.Reason = "", judgeErrorText[result.Error]
		}
		samples = append(samples, sample)
	}
	response["samples"] = samples
	writeJSON(w, http.StatusOK, response)
}

// ruleTestArguments 把试一试输入还原为工具调用参数（送模型判断用）。
func ruleTestArguments(input gateInput, raw string) (string, string) {
	switch input.Tool {
	case ruleToolHTTP:
		if input.HTTP != nil {
			args, _ := json.Marshal(map[string]any{"method": input.HTTP.method, "url": input.HTTP.url.String(), "headers": input.HTTP.headers, "body": string(input.HTTP.body)})
			return "webapi_http", string(args)
		}
	case ruleToolWrite:
		args, _ := json.Marshal(map[string]string{"path": input.Path})
		return "write", string(args)
	}
	args, _ := json.Marshal(map[string]string{"command": raw})
	return "bash", string(args)
}
