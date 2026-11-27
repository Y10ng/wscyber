package webapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/chainreactors/cyber/aop/traffic"
	"github.com/chainreactors/cyber/core/operation"
)

// 人工 Repeater（R-RP 后端）：在任务工作区粘贴/编辑原始 HTTP 请求并发送一次。人工动作不走审批拦截
// （破坏性方法照发并标 destructive），但授权范围（scope=origins）、出口代理、证书放宽、AIA 补链、超时、
// 响应体上限、存证状态机（claim→send→finish）、同指纹未决保护与 webapi_http 完全相同。契约见 native/REPEATER.md。

const (
	repeaterSessionID      = "repeater" // 合成 session_id（不是模型会话，taskForSession 映射不到）
	evidenceSourceRepeater = "repeater"
	repeaterMaxRaw         = maxRequestBody // 原始请求字节上限 1MiB
	repeaterMaxTab         = 64
	repeaterDefaultTab     = "default"
	// JSON 请求体上限：1MiB 原始字节的 base64（4/3）加字段余量；超出同样 413。
	repeaterMaxJSON = repeaterMaxRaw/3*4 + 64<<10
)

// repeaterError 是解析/校验失败：code 为 HTTP 状态（400/413/422）。
type repeaterError struct {
	code    int
	message string
}

func (e *repeaterError) Error() string { return e.message }

func repeaterInvalid(format string, args ...any) error {
	return &repeaterError{code: http.StatusUnprocessableEntity, message: fmt.Sprintf(format, args...)}
}

// repeaterRequest 是解析校验后的待发请求。
type repeaterRequest struct {
	req                     *http.Request
	body                    []byte
	reviewHeaders           map[string]string // 破坏性信号判定用（同名多值以 ", " 合并，同一键重放）
	contentLengthRecomputed bool
}

// splitRawLines 按行切原始头部区：接受 CRLF 或 LF（可混用），遇到第一个空行结束；返回头部行与正文（空行之后的原始字节）。
// 请求行前的空行忽略（RFC 9112 §2.2）。没有空行时整段都是头部，正文为空。
func splitRawLines(raw []byte) ([]string, []byte) {
	lines := []string{}
	rest := raw
	for len(rest) > 0 {
		index := bytes.IndexByte(rest, '\n')
		var line []byte
		if index < 0 {
			line, rest = rest, nil
		} else {
			line, rest = rest[:index], rest[index+1:]
		}
		line = bytes.TrimSuffix(line, []byte("\r"))
		if len(line) == 0 {
			if len(lines) == 0 {
				continue
			}
			return lines, rest
		}
		lines = append(lines, string(line))
	}
	return lines, nil
}

// parseRepeaterRequest 把原始请求字节解析为待发请求。请求行目标为绝对 URL 时以它为准；origin-form 时用 targetURL
// （scheme://host[:port]）拼接；两者都给且 origin 不同 → 422。Host 与 URL authority 不一致 → 422（URL 是唯一 Host 来源）；
// Content-Length 忽略并按正文重算；其余头与一键重放/webapi_http 同一校验。
func parseRepeaterRequest(raw []byte, targetURL string) (*repeaterRequest, error) {
	if len(raw) > repeaterMaxRaw {
		return nil, &repeaterError{code: http.StatusRequestEntityTooLarge, message: fmt.Sprintf("原始请求 %d 字节，超过 1MiB 上限", len(raw))}
	}
	lines, body := splitRawLines(raw)
	if len(lines) == 0 {
		return nil, repeaterInvalid("原始请求为空：需要请求行（如 GET /path HTTP/1.1）")
	}
	method, requestTarget, err := parseRequestLine(lines[0])
	if err != nil {
		return nil, err
	}
	var origin string
	if targetURL = strings.TrimSpace(targetURL); targetURL != "" {
		origin, err = normalizeOrigin(targetURL)
		if err != nil {
			return nil, repeaterInvalid("target.url 必须是 scheme://host[:port]（%s）", err.Error())
		}
	}
	var fullURL string
	switch {
	case hasHTTPScheme(requestTarget):
		fullURL = requestTarget
		if origin != "" {
			lineOrigin, err := requestOrigin(requestTarget)
			if err != nil {
				return nil, repeaterInvalid("请求行绝对 URL 非法：%s", err.Error())
			}
			if lineOrigin != origin {
				return nil, repeaterInvalid("请求行绝对 URL 的 origin（%s）与 target.url（%s）不一致", lineOrigin, origin)
			}
		}
	case strings.HasPrefix(requestTarget, "/"):
		if origin == "" {
			return nil, repeaterInvalid("请求行是 origin-form（%s），需要 target.url 指定 scheme://host[:port]", clipRunes(requestTarget, 80))
		}
		fullURL = origin + requestTarget
	default:
		return nil, repeaterInvalid("请求目标须为绝对 http(s) URL 或以 / 开头的路径（不支持 authority-form / asterisk-form）")
	}
	req, err := buildHTTPRequest(method, fullURL, nil, body)
	if err != nil {
		return nil, repeaterInvalid("请求构造失败：%s", err.Error())
	}
	parsed := &repeaterRequest{req: req, body: body, reviewHeaders: map[string]string{}}
	seen := map[string]bool{}
	for index, line := range lines[1:] {
		if line[0] == ' ' || line[0] == '\t' {
			return nil, repeaterInvalid("第 %d 行：不支持头部折行（obs-fold）", index+2)
		}
		search := line
		offset := 0
		if strings.HasPrefix(line, ":") { // HTTP/2 伪头（:authority 等）：与一键重放相同跳过
			search, offset = line[1:], 1
		}
		colon := strings.IndexByte(search, ':')
		if colon < 0 {
			return nil, repeaterInvalid("第 %d 行不是 Name: value 形式的头部", index+2)
		}
		name, value := line[:colon+offset], strings.Trim(line[colon+offset+1:], " \t")
		if offset == 1 {
			continue
		}
		switch {
		case strings.EqualFold(name, "Content-Length"):
			parsed.contentLengthRecomputed = true
			continue
		case strings.EqualFold(name, "Host"):
			if !sameAuthority(req.URL.Scheme, value, req.Host) {
				return nil, repeaterInvalid("Host 头 %q 与 URL authority %q 不一致（URL 是唯一 Host 来源；如需改目标请改请求行或 target.url）", clipRunes(value, 80), req.Host)
			}
			continue
		}
		if err := checkRequestHeader(name, value); err != nil {
			return nil, repeaterInvalid("第 %d 行：%s", index+2, err.Error())
		}
		canonical := http.CanonicalHeaderKey(name)
		if !seen[canonical] {
			seen[canonical] = true
			req.Header.Del(canonical) // 原始包里的头替换默认 User-Agent/Accept-Encoding（同一键重放）。
			parsed.reviewHeaders[canonical] = value
		} else {
			parsed.reviewHeaders[canonical] += ", " + value
		}
		req.Header.Add(canonical, value)
	}
	return parsed, nil
}

// parseRequestLine：METHOD SP request-target [SP HTTP-version]。发送一律走 HTTP/1.1（同 webapi_http），版本只解析不强制。
func parseRequestLine(line string) (string, string, error) {
	space := strings.IndexAny(line, " \t")
	if space <= 0 {
		return "", "", repeaterInvalid("请求行须为 METHOD 目标 [HTTP/版本]")
	}
	method, rest := line[:space], strings.Trim(line[space+1:], " \t")
	if !httpgutsValidHeader(method, "") {
		return "", "", repeaterInvalid("请求方法 %q 非法", clipRunes(method, 40))
	}
	if last := strings.LastIndexAny(rest, " \t"); last >= 0 && strings.HasPrefix(strings.ToUpper(rest[last+1:]), "HTTP/") {
		rest = strings.TrimRight(rest[:last], " \t")
	}
	if rest == "" {
		return "", "", repeaterInvalid("请求行缺少请求目标")
	}
	return method, rest, nil
}

func hasHTTPScheme(target string) bool {
	lower := strings.ToLower(target)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func requestOrigin(rawURL string) (string, error) {
	start := strings.Index(rawURL, "://") + 3
	end := len(rawURL)
	if index := strings.IndexAny(rawURL[start:], "/?#"); index >= 0 {
		end = start + index
	}
	return normalizeOrigin(rawURL[:end])
}

// sameAuthority：Host 头与 URL authority 在规范化后（小写、默认端口省略）相同即一致。
func sameAuthority(scheme, hostHeader, urlHost string) bool {
	a, errA := normalizeOrigin(scheme + "://" + strings.TrimSpace(hostHeader))
	b, errB := normalizeOrigin(scheme + "://" + urlHost)
	return errA == nil && errB == nil && a == b
}

// hostPort 是审计用 host:port（总带端口；URL 已无 userinfo）。
func hostPort(req *http.Request) string {
	port := req.URL.Port()
	if port == "" {
		port = "80"
		if req.URL.Scheme == "https" {
			port = "443"
		}
	}
	return net.JoinHostPort(req.URL.Hostname(), port)
}

// ---- HTTP ----

type repeaterSendInput struct {
	Target *struct {
		URL string `json:"url"`
	} `json:"target"`
	RawBase64 string `json:"raw_base64"`
	Tab       string `json:"tab"`
	Mask      bool   `json:"mask"`
}

func decodeRepeaterInput(r *http.Request) (*repeaterSendInput, error) {
	defer r.Body.Close()
	data, err := io.ReadAll(io.LimitReader(r.Body, repeaterMaxJSON+1))
	if err != nil {
		return nil, &repeaterError{code: http.StatusBadRequest, message: "请求体不可读"}
	}
	if len(data) > repeaterMaxJSON {
		return nil, &repeaterError{code: http.StatusRequestEntityTooLarge, message: "请求体过大：原始请求上限 1MiB"}
	}
	var input repeaterSendInput
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		return nil, &repeaterError{code: http.StatusBadRequest, message: "请求体须为 JSON {target:{url}, raw_base64, tab, mask}：" + err.Error()}
	}
	if decoder.More() {
		return nil, &repeaterError{code: http.StatusBadRequest, message: "请求体只能有一个 JSON 对象"}
	}
	if len(input.Tab) > repeaterMaxTab {
		return nil, &repeaterError{code: http.StatusBadRequest, message: fmt.Sprintf("tab 超过 %d 字节", repeaterMaxTab)}
	}
	if !utf8.ValidString(input.Tab) || strings.ContainsFunc(input.Tab, func(c rune) bool { return c < 0x20 || c == 0x7f }) {
		return nil, &repeaterError{code: http.StatusBadRequest, message: "tab 不能含控制字符"}
	}
	if strings.TrimSpace(input.Tab) == "" {
		input.Tab = repeaterDefaultTab
	}
	return &input, nil
}

func writeRepeaterError(w http.ResponseWriter, err error) {
	var problem *repeaterError
	if errors.As(err, &problem) {
		writeError(w, problem.code, problem.message)
		return
	}
	writeError(w, http.StatusInternalServerError, err.Error())
}

// handleRepeaterSend: POST /api/webapi/tasks/{id}/repeater/send。
func (c *Capability) handleRepeaterSend(w http.ResponseWriter, r *http.Request) {
	taskID, err := taskIDFromPath(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	input, err := decodeRepeaterInput(r)
	if err != nil {
		writeRepeaterError(w, err)
		return
	}
	raw, err := base64.StdEncoding.DecodeString(input.RawBase64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "raw_base64 不是合法的标准 base64")
		return
	}
	targetURL := ""
	if input.Target != nil {
		targetURL = input.Target.URL
	}
	ctx := r.Context()
	// 任务、归档、策略每次现读（与 webapi_http / 一键重放一致）。任务不存在先于解析，避免对不存在的任务给出解析细节。
	task, err := c.store.Get(ctx, taskID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取任务失败")
		return
	}
	if task == nil {
		writeError(w, http.StatusNotFound, "任务不存在")
		return
	}
	parsed, err := parseRepeaterRequest(raw, targetURL)
	if err != nil {
		writeRepeaterError(w, err)
		return
	}
	assetID, err := c.store.taskAssetID(ctx, task.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取任务资产失败")
		return
	}
	if assetID != "" {
		asset, err := c.store.assetModel(ctx, assetID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "读取任务资产失败")
			return
		}
		if asset != nil && asset.Archived {
			writeReplayError(w, http.StatusConflict, "资产已归档，不发送", map[string]any{"status": "archived"})
			return
		}
	}
	policy, err := c.store.policyForTask(ctx, task.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "无法读取任务测试策略；未发送")
		return
	}
	var resolver *credentialResolver
	if input.Mask {
		if resolver, err = loadCredentialResolver(ctx, c.store, c.secrets, task.ID); err != nil {
			writeError(w, http.StatusInternalServerError, "读取资产口令失败，无法遮盖响应；未发送")
			return
		}
	}
	req, body := parsed.req, parsed.body
	destructiveReason := requestReview(req.Method, req.URL.String(), parsed.reviewHeaders, body)
	destructive := destructiveReason != ""
	turnID := "rp_" + newSessionID() + newSessionID()
	recorder := requestRecorder{store: c.store, secrets: c.secrets, taskID: task.ID, trusted: true,
		inv: operation.Invocation{SessionID: repeaterSessionID, TurnID: turnID, CallID: input.Tab}}
	audit := func(evidenceID, status string, httpStatus any, elapsed int64) {
		detail := map[string]any{"method": req.Method, "host_port": hostPort(req), "status": status, "http_status": httpStatus, "elapsed_ms": elapsed,
			"destructive": destructive, "evidence_id": evidenceID, "tab": input.Tab, "turn_id": turnID}
		outcome := status
		if code, ok := httpStatus.(int64); ok {
			outcome = fmt.Sprintf("%d", code)
		}
		suffix := ""
		if destructive {
			suffix = "（破坏性请求）"
		}
		c.audit(ctx, auditEntry{Actor: auditActorUser, Action: "repeater.send", TargetKind: "evidence", TargetID: evidenceID, TaskID: task.ID, AssetID: assetID,
			Summary: fmt.Sprintf("Repeater 发送：%s %s → %s%s", req.Method, hostPort(req), outcome, suffix), Detail: detail})
	}

	// 授权只取 scope 部分：人工动作不做审批拦截（httpReviewReason 不参与）。
	if decision, reason := httpScopeDecision(policy, task.Origins, req); decision != "" {
		extra := map[string]any{"status": "denied"}
		model, _, err := recorder.recordUnsent(ctx, req, body, decision, reason+"（人工 Repeater）")
		if model != nil {
			extra["evidence_id"] = model.ID
			audit(model.ID, "denied", nil, 0)
		} else if err != nil {
			log.Printf("webapi Repeater：保存未发送记录失败：%v", err)
		}
		writeReplayError(w, http.StatusForbidden, "请求 origin 不在任务授权 origins 内（测试策略 scope=origins），未发送", extra)
		return
	}

	started := time.Now()
	// 人工触发后发送与存证不随页面断开取消（directClient 自带 30s 超时），保证记录走完状态机。
	res := recorder.send(context.WithoutCancel(ctx), req, body)
	elapsed := time.Since(started).Milliseconds()
	switch res.state {
	case sendClaimFailed:
		if errors.Is(res.err, errUnknownReplay) && res.model != nil {
			writeReplayError(w, http.StatusConflict, "相同请求已有未解决的未知结果，不自动重发；请先核对该证据", map[string]any{"status": "unresolved", "evidence_id": res.model.ID})
			return
		}
		writeError(w, http.StatusInternalServerError, "发送前认领失败，未发送")
		return
	case sendExisting:
		writeError(w, http.StatusInternalServerError, "Repeater 记录冲突，未发送")
		return
	}
	response := c.repeaterResponse(ctx, res, parsed, raw, destructive, destructiveReason, elapsed, turnID, input.Tab, resolver)
	status, _ := response["status"].(string)
	audit(res.model.ID, status, response["http_status"], elapsed)
	if res.state == requestCompleted {
		writeJSON(w, http.StatusOK, response)
		return
	}
	response["error"] = res.note
	writeJSON(w, http.StatusBadGateway, response)
}

// repeaterResponse 组装发送结果（completed 为 200；unknown/capture_failed/proxy_failed/lost 同形，由调用方配 502 与 error）。
func (c *Capability) repeaterResponse(ctx context.Context, res sendResult, parsed *repeaterRequest, raw []byte, destructive bool, destructiveReason string, elapsed int64, turnID, tab string, resolver *credentialResolver) map[string]any {
	model := res.model
	status := model.Status
	if res.state == sendLost {
		status = requestUnknown // 认领行仍为 claimed：对调用方按结果未知处理
	}
	response := map[string]any{
		"evidence_id": model.ID, "status": status, "reason": model.Reason, "sent": nullableBool(model.Sent), "http_status": nil,
		"elapsed_ms": elapsed, "request_bytes": len(raw), "request_body_bytes": len(parsed.body), "response_bytes": 0,
		"capture_truncated": model.CaptureTruncated, "tls_warning": nil, "egress_proxy": nil,
		"destructive": destructive, "destructive_reason": destructiveReason, "content_length_recomputed": parsed.contentLengthRecomputed,
		"response_headers": []map[string]string{}, "body_base64": "", "reason_phrase": "",
		"turn_id": turnID, "tab": tab, "source": evidenceSourceRepeater,
	}
	if res.state == sendLost {
		response["sent"], response["reason"] = nil, res.note
	}
	if model.StatusCode.Valid {
		response["http_status"] = model.StatusCode.Int64
	}
	if res.tlsWarning != nil {
		response["tls_warning"] = res.tlsWarning
	}
	if marks, err := c.store.recordEgressMarks(ctx, recordKindRequest, []string{model.ID}); err == nil && marks[model.ID] != nil {
		response["egress_proxy"] = marks[model.ID]
	}
	var flow *traffic.Flow
	if decoded, err := decodeEvidenceFlow(model); err == nil {
		flow = decoded
	}
	if resp := flow.GetResponse(); resp != nil {
		masked := 0
		redact := func(text string) string {
			if resolver == nil {
				return text
			}
			out, count := resolver.redactCount(text)
			masked += count
			return out
		}
		headers := make([]map[string]string, 0, len(resp.GetHeaders()))
		for _, header := range resp.GetHeaders() {
			headers = append(headers, map[string]string{"name": header.GetName(), "value": redact(header.GetValue())})
		}
		responseBody := resp.GetBody()
		response["response_bytes"] = len(responseBody)
		response["response_headers"] = headers
		response["body_base64"] = base64Encode([]byte(redact(string(responseBody))))
		response["reason_phrase"] = resp.GetReasonPhrase()
		if response["http_status"] == nil && resp.GetStatusCode() != 0 {
			response["http_status"] = int64(resp.GetStatusCode())
		}
		if resolver != nil {
			response["masked_secrets"] = masked
		}
	}
	return response
}
