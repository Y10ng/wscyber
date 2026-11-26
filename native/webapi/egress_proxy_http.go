package webapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uptrace/bun"
)

// isUniqueViolation：唯一约束冲突（23505，如代理名称并发重名）。
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// 出口代理接口（PX1，契约 native/PROXY.md §6）。口令只写不读：响应只有 has_password；
// 审计 detail 只含 name/type/host:port（测试连通另带目标 origin 与结果），绝不含口令。

func (c *Capability) handleProxyList(w http.ResponseWriter, r *http.Request) {
	views, defaultID, err := c.store.listProxies(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取代理档失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"proxies": views, "default_proxy_id": nullableString(defaultID)})
}

func nullableString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func (c *Capability) handleProxyGet(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id", "代理")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	c.writeProxy(w, r.Context(), id, http.StatusOK)
}

func (c *Capability) writeProxy(w http.ResponseWriter, ctx context.Context, id string, status int) {
	view, err := c.store.proxyViewByID(ctx, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取代理档失败")
		return
	}
	if view == nil {
		writeError(w, http.StatusNotFound, errProxyNotFound.Error())
		return
	}
	writeJSON(w, status, view)
}

// sealProxyPassword 加密口令：password=nil 不变；空串清除（返回指向空串）。
func (c *Capability) sealProxyPassword(ctx context.Context, id string, password *string) (*string, error) {
	if password == nil {
		return nil, nil
	}
	if *password == "" {
		empty := ""
		return &empty, nil
	}
	existing, err := c.store.hasAnySecretCipher(ctx)
	if err != nil {
		return nil, errors.New("读取密钥状态失败")
	}
	aead, err := c.secrets.load(!existing)
	if err != nil {
		return nil, err
	}
	sealed, err := sealProxySecret(aead, id, *password)
	if err != nil {
		return nil, errors.New("加密代理口令失败")
	}
	return &sealed, nil
}

func (c *Capability) handleProxyCreate(w http.ResponseWriter, r *http.Request) {
	var input saveProxyInput
	if err := decodeJSONBody(r, &input, true, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	id := newProxyID()
	model, err := validateProxyInput(id, &input)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cipherText, err := c.sealProxyPassword(r.Context(), id, input.Password)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, err := c.store.saveProxy(r.Context(), model, true, cipherText); err != nil {
		c.writeProxySaveError(w, err)
		return
	}
	detail := proxyAuditDetail(&model)
	c.audit(r.Context(), auditEntry{Actor: auditActorOf(r.Context()), Action: "proxy.create", TargetKind: "proxy", TargetID: id,
		Summary: fmt.Sprintf("新建出口代理「%s」（%s）", model.Name, proxyDisplay(&model)), Detail: detail})
	c.writeProxy(w, r.Context(), id, http.StatusCreated)
}

func (c *Capability) writeProxySaveError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errProxyNameTaken), isUniqueViolation(err):
		writeError(w, http.StatusConflict, errProxyNameTaken.Error())
	case errors.Is(err, errProxyNotFound):
		writeError(w, http.StatusNotFound, errProxyNotFound.Error())
	default:
		writeError(w, http.StatusInternalServerError, "保存代理档失败")
	}
}

func (c *Capability) handleProxyUpdate(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id", "代理")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var input saveProxyInput
	if err := decodeJSONBody(r, &input, true, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	model, err := validateProxyInput(id, &input)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	current, err := c.store.proxyByID(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取代理档失败")
		return
	}
	if current == nil {
		writeError(w, http.StatusNotFound, errProxyNotFound.Error())
		return
	}
	if (model.Type == "socks4" || model.Type == "socks4a") && current.SecretCipher != "" && input.Password == nil {
		writeError(w, http.StatusBadRequest, "socks4/socks4a 不支持口令认证：改为该类型时须同时以 password=\"\" 清除原口令")
		return
	}
	cipherText, err := c.sealProxyPassword(r.Context(), id, input.Password)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	before, err := c.store.saveProxy(r.Context(), model, false, cipherText)
	if err != nil {
		c.writeProxySaveError(w, err)
		return
	}
	c.auditProxyUpdate(r.Context(), before, &model, input.Password)
	c.writeProxy(w, r.Context(), id, http.StatusOK)
}

// auditProxyUpdate：无变化不登记；口令只记 password_changed / password_cleared 布尔。
func (c *Capability) auditProxyUpdate(ctx context.Context, before, after *proxyModel, password *string) {
	if before == nil {
		return
	}
	changed := []string{}
	for _, field := range []struct {
		key      string
		old, new any
	}{
		{"name", before.Name, after.Name}, {"type", before.Type, after.Type}, {"host", before.Host, after.Host},
		{"port", before.Port, after.Port}, {"username", before.Username, after.Username}, {"note", before.Note, after.Note},
	} {
		if field.old != field.new {
			changed = append(changed, field.key)
		}
	}
	passwordChanged, passwordCleared := false, false
	if password != nil {
		if *password == "" {
			passwordCleared = before.SecretCipher != ""
		} else {
			passwordChanged = true
			if before.SecretCipher != "" {
				if previous, err := resolveProxyModel(before, c.secrets); err == nil && previous.Password == *password {
					passwordChanged = false
				}
			}
		}
	}
	if passwordChanged || passwordCleared {
		changed = append(changed, "password")
	}
	if len(changed) == 0 {
		return
	}
	detail := proxyAuditDetail(after)
	detail["changed"] = changed
	detail["password_changed"] = passwordChanged
	detail["password_cleared"] = passwordCleared
	if before.Name != after.Name || proxyDisplay(before) != proxyDisplay(after) {
		detail["from"] = proxyAuditDetail(before)
	}
	c.audit(ctx, auditEntry{Actor: auditActorOf(ctx), Action: "proxy.update", TargetKind: "proxy", TargetID: after.ID,
		Summary: fmt.Sprintf("修改出口代理「%s」：%s", after.Name, strings.Join(changed, "、")), Detail: detail})
}

func (c *Capability) handleProxyDelete(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id", "代理")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := decodeJSONBody(r, &struct{}{}, true, true); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	before, err := c.store.deleteProxy(r.Context(), id)
	var inUse *proxyInUseError
	switch {
	case errors.As(err, &inUse):
		writeJSON(w, http.StatusConflict, map[string]any{"error": inUse.Error(), "code": "in_use", "references": inUse.refs, "is_default": inUse.isDefault})
		return
	case errors.Is(err, errProxyNotFound):
		writeError(w, http.StatusNotFound, errProxyNotFound.Error())
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, "删除代理档失败")
		return
	}
	c.audit(r.Context(), auditEntry{Actor: auditActorOf(r.Context()), Action: "proxy.delete", TargetKind: "proxy", TargetID: id,
		Summary: fmt.Sprintf("删除出口代理「%s」（%s）", before.Name, proxyDisplay(before)), Detail: proxyAuditDetail(before)})
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "deleted": true})
}

// ---- 全局默认 ----

func (c *Capability) egressSettingsView(ctx context.Context) (map[string]any, error) {
	settings, err := c.store.egressSettings(ctx)
	if err != nil {
		return nil, err
	}
	view := map[string]any{"default_proxy_id": nil, "mode": egressModeDirect, "proxy": nil, "updated_at": nil}
	view["tool_wrapper"] = toolWrapperStatus() // 终端 proxychains 包装是否可用（PX1b）；false 时前端提示不读代理变量的工具不走出口
	if settings == nil {
		return view, nil
	}
	view["updated_at"] = settings.UpdatedAt
	if settings.DefaultProxyID != "" {
		view["default_proxy_id"], view["mode"] = settings.DefaultProxyID, egressModeProxy
		if proxy, err := c.store.proxyByID(ctx, settings.DefaultProxyID); err == nil && proxy != nil {
			view["proxy"] = &EgressProxyMark{ID: proxy.ID, Name: proxy.Name, Type: proxy.Type}
		} else if err != nil {
			return nil, err
		}
	}
	return view, nil
}

func (c *Capability) handleEgressSettingsGet(w http.ResponseWriter, r *http.Request) {
	view, err := c.egressSettingsView(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取出口设置失败")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// handleEgressSettingsPut: PUT /api/webapi/settings/egress {default_proxy_id: null|id}（null/""＝直连）。
func (c *Capability) handleEgressSettingsPut(w http.ResponseWriter, r *http.Request) {
	present := map[string]any{}
	if err := decodeJSONBody(r, &present, false, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, ok := present["default_proxy_id"]; !ok || len(present) != 1 {
		writeError(w, http.StatusBadRequest, "请求体须为只含 default_proxy_id 的 JSON 对象（null＝直连）")
		return
	}
	proxyID := ""
	switch value := present["default_proxy_id"].(type) {
	case nil:
	case string:
		proxyID = strings.TrimSpace(value)
		if proxyID != "" && validPathID(proxyID) != nil {
			writeError(w, http.StatusBadRequest, "default_proxy_id 非法")
			return
		}
	default:
		writeError(w, http.StatusBadRequest, "default_proxy_id 须为代理档 id 或 null")
		return
	}
	previous, err := c.store.setDefaultProxy(r.Context(), proxyID)
	if errors.Is(err, errProxyNotFound) {
		writeError(w, http.StatusBadRequest, "default_proxy_id 指向的代理档不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存出口设置失败")
		return
	}
	if previous != proxyID {
		c.auditProxyDefault(r.Context(), previous, proxyID)
	}
	c.handleEgressSettingsGet(w, r)
}

func (c *Capability) auditProxyDefault(ctx context.Context, previous, current string) {
	label := func(id string) (string, map[string]any) {
		if id == "" {
			return "直连", nil
		}
		proxy, err := c.store.proxyByID(ctx, id)
		if err != nil || proxy == nil {
			return id, map[string]any{"id": id}
		}
		detail := proxyAuditDetail(proxy)
		detail["id"] = id
		return "「" + proxy.Name + "」", detail
	}
	fromLabel, from := label(previous)
	toLabel, to := label(current)
	targetID := current
	if targetID == "" {
		targetID = previous
	}
	c.audit(ctx, auditEntry{Actor: auditActorOf(ctx), Action: "proxy.default", TargetKind: "proxy", TargetID: targetID,
		Summary: "修改全局出口默认：" + fromLabel + " → " + toLabel, Detail: map[string]any{"from": from, "to": to}})
}

// ---- 任务出口设置 ----

// handlePutTaskEgress: PUT /api/webapi/tasks/{id}/egress {mode, proxy_id}，保存即生效（下一次连接）。
func (c *Capability) handlePutTaskEgress(w http.ResponseWriter, r *http.Request) {
	id, err := taskIDFromPath(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var input EgressSetting
	if err := decodeJSONBody(r, &input, true, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	setting, err := validateEgressSetting(&input, true)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	task, err := c.store.Get(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取任务失败")
		return
	}
	if task == nil {
		writeError(w, http.StatusNotFound, "任务不存在")
		return
	}
	before, err := c.store.taskEgress(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取任务出口设置失败")
		return
	}
	err = c.store.write(r.Context(), nil, func(ctx context.Context, tx bun.Tx) error { return putTaskEgressTx(ctx, tx, id, setting) })
	if errors.Is(err, errEgressProxyMissing) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "保存任务出口设置失败")
		return
	}
	if !sameEgressSetting(before, setting) {
		c.auditEgressSetting(r.Context(), "task.egress", "task", id, id, "", "修改任务出口代理", before, setting)
	}
	saved, effective, err := c.store.taskEgressView(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取任务出口设置失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"task_id": id, "egress_proxy": saved, "egress_effective": effective})
}

func sameEgressSetting(a, b EgressSetting) bool {
	return a.Mode == b.Mode && a.proxyID() == b.proxyID()
}

func (c *Capability) egressSettingLabel(ctx context.Context, setting EgressSetting) string {
	switch setting.Mode {
	case egressModeDirect:
		return "直连"
	case egressModeProxy:
		if proxy, err := c.store.proxyByID(ctx, setting.proxyID()); err == nil && proxy != nil {
			return "「" + proxy.Name + "」"
		}
		return setting.proxyID()
	}
	return "跟随上级"
}

// auditEgressSetting 登记任务/资产出口设置变化（task.egress / asset.egress）；detail 只含 mode/proxy_id 与代理名称。
func (c *Capability) auditEgressSetting(ctx context.Context, action, kind, targetID, taskID, assetID, prefix string, before, after EgressSetting) {
	c.audit(ctx, auditEntry{Actor: auditActorOf(ctx), Action: action, TargetKind: kind, TargetID: targetID, TaskID: taskID, AssetID: assetID,
		Summary: prefix + "：" + c.egressSettingLabel(ctx, before) + " → " + c.egressSettingLabel(ctx, after),
		Detail:  map[string]any{"from": before, "to": after}})
}

// ---- 测试连通 ----

const (
	proxyTestTimeout  = 15 * time.Second
	proxyTestMaxBytes = 4 << 10
)

// proxyTestRoots 是测试连通校验目标证书的信任锚（nil = 系统根库；测试注入合成根）。
var proxyTestRoots *x509.CertPool

// ProxyTestStage 是测试连通的一个阶段；ms 为空表示该阶段不能单独计时（见 PROXY.md §6）。
type ProxyTestStage struct {
	Stage  string `json:"stage"`
	OK     bool   `json:"ok"`
	MS     *int64 `json:"ms"`
	Reason string `json:"reason"`
}

func msOf(d time.Duration) *int64 {
	value := d.Milliseconds()
	return &value
}

// handleProxyTest: POST /api/webapi/proxies/{id}/test {url}：经该代理对 url 发一次 GET（不跟随跳转、最多读 4KiB、
// 总超时 15s），返回分阶段结果。人工动作，不进任务证据、不受任务范围约束；登记 proxy.test。
func (c *Capability) handleProxyTest(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id", "代理")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var input struct {
		URL string `json:"url"`
	}
	if err := decodeJSONBody(r, &input, true, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	target, err := url.Parse(strings.TrimSpace(input.URL))
	if err != nil || target.Host == "" || target.Hostname() == "" || target.User != nil || (target.Scheme != "http" && target.Scheme != "https") {
		writeError(w, http.StatusBadRequest, "url 必须是无账号信息的 http/https 绝对地址")
		return
	}
	target.Fragment = ""
	model, err := c.store.proxyByID(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取代理档失败")
		return
	}
	if model == nil {
		writeError(w, http.StatusNotFound, errProxyNotFound.Error())
		return
	}
	proxy, err := resolveProxyModel(model, c.secrets)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "代理口令无法解密（密钥文件可能被替换）")
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), proxyTestTimeout)
	defer cancel()
	stages, statusCode, total := runProxyTest(ctx, proxy, target)
	ok := len(stages) > 0 && stages[len(stages)-1].Stage == "http" && stages[len(stages)-1].OK
	failed := ""
	for _, stage := range stages {
		if !stage.OK {
			failed = stage.Stage
		}
	}
	origin, _ := normalizeOrigin(target.Scheme + "://" + target.Host)
	detail := proxyAuditDetail(model)
	detail["target_origin"], detail["ok"], detail["failed_stage"], detail["status_code"] = origin, ok, failed, statusCode
	result := "成功"
	if !ok {
		result = "失败（" + failed + "）"
	}
	c.audit(r.Context(), auditEntry{Actor: auditActorOf(r.Context()), Action: "proxy.test", TargetKind: "proxy", TargetID: id,
		Summary: fmt.Sprintf("测试出口代理「%s」连通 %s：%s", model.Name, origin, result), Detail: detail})
	writeJSON(w, http.StatusOK, map[string]any{"proxy_id": id, "url": target.String(), "ok": ok, "stages": stages, "status_code": statusCode, "total_ms": total.Milliseconds()})
}

// runProxyTest 分阶段执行：proxy_connect → proxy_auth → target_connect →（https）tls → http。
// 失败即停，后续阶段不出现；原因只给固定类别文案。
func runProxyTest(ctx context.Context, proxy *resolvedProxy, target *url.URL) ([]ProxyTestStage, *int, time.Duration) {
	start := time.Now()
	var stages []ProxyTestStage
	add := func(stage string, ok bool, ms *int64, reason string) {
		stages = append(stages, ProxyTestStage{Stage: stage, OK: ok, MS: ms, Reason: reason})
	}
	port := target.Port()
	if port == "" {
		port = "80"
		if target.Scheme == "https" {
			port = "443"
		}
	}
	address := net.JoinHostPort(target.Hostname(), port)
	trace := &proxyDialTrace{}
	conn, err := dialViaProxy(ctx, proxy, "tcp", address, proxyTestTimeout, trace)
	if err != nil {
		category := proxyConnectFailed
		var proxyErr *egressProxyError
		if errors.As(err, &proxyErr) {
			category = proxyErr.category
		}
		reason := category + "：" + proxyFailureText[category]
		switch {
		case !trace.connected:
			add("proxy_connect", false, nil, reason)
		case category == proxyAuthFailed:
			add("proxy_connect", true, msOf(trace.connectTime), "")
			add("proxy_auth", false, nil, reason)
		case category == proxyTargetRefused:
			add("proxy_connect", true, msOf(trace.connectTime), "")
			add("proxy_auth", true, nil, authNote(proxy))
			add("target_connect", false, nil, reason)
		default: // 连上 TCP 后握手失败/超时：到代理的连接阶段未完成
			add("proxy_connect", false, msOf(trace.connectTime), reason)
		}
		return stages, nil, time.Since(start)
	}
	defer conn.Close()
	add("proxy_connect", true, msOf(trace.connectTime), "")
	add("proxy_auth", true, nil, authNote(proxy))
	add("target_connect", true, msOf(trace.handshakeTime), "")
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	var stream net.Conn = conn
	if target.Scheme == "https" {
		tlsStart := time.Now()
		// PX1b 放宽：证书不受信/过期/主机名不符时照常握手，tls 阶段 ok=true、reason 写固定类别“已继续”。
		var warning *TLSWarning
		host := target.Hostname()
		tlsConn := tls.Client(conn, &tls.Config{ServerName: host, InsecureSkipVerify: true,
			VerifyConnection: func(cs tls.ConnectionState) error {
				var err error
				warning, err = lenientVerify(ctx, verifyStandard(proxyTestRoots, host, time.Now(), cs.PeerCertificates), cs.PeerCertificates)
				return err
			}})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			add("tls", false, msOf(time.Since(tlsStart)), tlsFailureReason(err))
			return stages, nil, time.Since(start)
		}
		reason := ""
		if warning != nil {
			reason = tlsWarningStageReason(warning.Category)
		}
		add("tls", true, msOf(time.Since(tlsStart)), reason)
		stream = tlsConn
	}
	httpStart := time.Now()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	req.Header.Set("User-Agent", "wscyber-webapi/1 proxy-test")
	req.Header.Set("Accept-Encoding", "identity")
	req.Close = true
	used := false
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true, DisableCompression: true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			if used {
				return nil, errors.New("test connection already used")
			}
			used = true
			return stream, nil
		},
	}
	if target.Scheme == "https" {
		transport.DialTLSContext = transport.DialContext
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		reason := "http_failed：发送请求或读取响应头失败"
		if isTimeout(err) {
			reason = "http_timeout：等待响应超时"
		}
		add("http", false, msOf(time.Since(httpStart)), reason)
		return stages, nil, time.Since(start)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, proxyTestMaxBytes))
	resp.Body.Close()
	status := resp.StatusCode
	add("http", true, msOf(time.Since(httpStart)), "")
	return stages, &status, time.Since(start)
}

func authNote(proxy *resolvedProxy) string {
	if proxy.Username == "" && proxy.Password == "" {
		return "未配置账号（无需认证）；认证与连目标为同一次握手，耗时计入 target_connect"
	}
	return "认证通过；认证与连目标为同一次握手，耗时计入 target_connect"
}

func tlsFailureReason(err error) string {
	var verificationError *tls.CertificateVerificationError
	var authorityError x509.UnknownAuthorityError
	var hostnameError x509.HostnameError
	if errors.As(err, &verificationError) || errors.As(err, &authorityError) || errors.As(err, &hostnameError) {
		return "tls_certificate：目标证书校验失败"
	}
	if isTimeout(err) {
		return "tls_timeout：TLS 握手超时"
	}
	return "tls_failed：TLS 握手失败"
}
