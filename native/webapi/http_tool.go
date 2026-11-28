package webapi

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	agenthooks "github.com/chainreactors/cyber/agent/hooks"
	aop "github.com/chainreactors/cyber/aop"
	"github.com/chainreactors/cyber/aop/traffic"
	"github.com/chainreactors/cyber/core/extension"
	corehooks "github.com/chainreactors/cyber/core/hooks"
	"github.com/chainreactors/cyber/core/operation"
	coretool "github.com/chainreactors/cyber/core/tool"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	maxCaptureBytes = 64 * 1024
	maxPreviewBytes = maxCaptureBytes // 模型看到的响应预览与存证上限一致（64KiB）
	maxRequestBody  = 1 << 20
	httpTimeout     = 30 * time.Second
)

// reviewRecheckDenied 是发送前复核需人工但本调用未获批时的未发送原因（纠正 3：不记 review_required，以免锁住本轮）。
const reviewRecheckDenied = "发送前复核：该请求按当前规则需人工审批，但本调用未经审批（规则可能刚变更或读取失败）；未发送，可重新发起以进入审批"

type httpToolArguments struct {
	Method  string            `json:"method" jsonschema:"required,description=HTTP method"`
	URL     string            `json:"url" jsonschema:"required,description=Absolute HTTP(S) URL within the saved task authorization"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    string            `json:"body,omitempty" jsonschema:"description=Literal request body bytes as UTF-8 text"`
}

type httpTool struct {
	store     *taskStore
	secrets   *secretBox
	approvals *approvalRuntime // 为空时视为无人批准：需审批的请求一律记 review_required，0发送。
}

// ToolExtension 在原生Harness工具集中注册，复用Capability同一store。
func (c *Capability) ToolExtension() extension.Extension {
	var subscriptions []*corehooks.Subscription
	return extension.Func{
		LoadFunc: func(scope *extension.Scope) error {
			if err := extension.Add[coretool.Tool](scope, &httpTool{store: c.store, secrets: c.secrets, approvals: c.approvals}); err != nil {
				return err
			}
			if err := extension.Add[coretool.Tool](scope, &authzCompareTool{store: c.store, secrets: c.secrets}); err != nil {
				return err
			}
			if err := extension.Add[coretool.Tool](scope, &findingTool{store: c.store, onSaved: func(context.Context, string) { c.kickAutoVerify() }}); err != nil {
				return err
			}
			if err := extension.Add[coretool.Tool](scope, &verificationTool{store: c.store}); err != nil {
				return err
			}
			if err := extension.Add[coretool.Tool](scope, &reportDraftTool{store: c.store}); err != nil {
				return err
			}
			if err := extension.Add[coretool.Tool](scope, &retestTool{store: c.store}); err != nil {
				return err
			}
			for _, tool := range []coretool.Tool{&boardReadTool{store: c.store}, &boardMapTool{store: c.store}, &boardFactTool{store: c.store}, &boardOracleTool{store: c.store}} {
				if err := extension.Add[coretool.Tool](scope, tool); err != nil {
					return err
				}
			}
			registry, err := extension.Use[*corehooks.Registry](scope)
			if err != nil {
				return err
			}
			subscriptions = append(subscriptions, agenthooks.ModelRequestPolicy.On(registry, "wscyber-webapi-unresolved", sessionScoped(c.store, modelRequestSession, func(ctx context.Context, event agenthooks.ModelRequestEvent) (agenthooks.ModelPolicy, error) {
				blocked, err := c.store.unresolvedTurn(ctx, event.SessionID, event.TurnID)
				if err != nil {
					return agenthooks.ModelPolicy{Deny: errors.New("无法核对当前turn未决HTTP，停止下一次模型调用")}, nil
				}
				if blocked {
					return agenthooks.ModelPolicy{Deny: errors.New("当前turn已有claimed/unknown/capture_failed/review_required HTTP；先核对，不继续模型调用")}, nil
				}
				return agenthooks.ModelPolicy{}, nil
			})))
			// 研究会话按任务场景注入身份/边界/黑板纪律/证据标准/方法/完成标准（M1，见 native/SCENARIO.md）。
			subscriptions = append(subscriptions, agenthooks.BeforeRun.On(registry, "wscyber-webapi-scenario", sessionScoped(c.store, runStartSession, c.scenarioBeforeRun)))
			// 持续探索：研究会话的 Goal 评估追加平台黑板段（M3，见 explore.go）。
			explore, err := c.registerExplore(scope, registry)
			if err != nil {
				return err
			}
			subscriptions = append(subscriptions, explore)
			// 研究轮结束/Goal 结束（任何 stop_reason）与验证会话结束：非阻塞唤醒候选自动验证队列（R-AV）。
			subscriptions = append(subscriptions, agenthooks.RunEnd.On(registry, "wscyber-webapi-autoverify", c.autoVerifyRunEnd))
			return nil
		},
		CloseFunc: func(ctx context.Context) error {
			var result error
			for _, subscription := range subscriptions {
				result = errors.Join(result, subscription.Close(ctx))
			}
			return result
		},
	}
}

func (*httpTool) Name() string { return "webapi_http" }
func (*httpTool) Description() string {
	return "Send an actual HTTP(S) request within the current saved task's authorized origins and retain bounded request/response evidence. URL, header values and body support {{cred:<credential_id>.username}} and {{cred:<credential_id>.secret}} for credentials of the task asset. Never use it for unauthorized hosts."
}
func (*httpTool) Definition() *aop.ToolDefinition {
	return coretool.Def("webapi_http", "在已保存任务的明确origin授权内发送一次具体HTTP请求；url、headers值、body可用本任务资产账号占位符 {{cred:<id>.username}} 与 {{cred:<id>.secret}}，平台发送前替换，工具结果回替 secret；禁止自报task/session/授权，结果提供有界预览与证据ID。结果含 response_body_bytes（实际收到的响应体字节数）与 content_length（响应头声明值）；preview_truncated 仅表示预览被截取。", httpToolArguments{})
}

func buildHTTPRequest(method, rawURL string, headers map[string]string, body []byte) (*http.Request, error) {
	method = strings.ToUpper(strings.TrimSpace(method))
	if method == "" || strings.ContainsAny(method, " \t\r\n") {
		return nil, errors.New("method 非法")
	}
	if len(body) > maxRequestBody {
		return nil, errors.New("body 超过1MiB")
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Fragment != "" {
		return nil, errors.New("url 必须是无userinfo/fragment的绝对HTTP(S) URL")
	}
	origin, err := normalizeOrigin(u.Scheme + "://" + u.Host)
	if err != nil {
		return nil, fmt.Errorf("url origin非法: %w", err)
	}
	u.Host = strings.TrimPrefix(origin, u.Scheme+"://")
	// 大小写scheme经url.Parse会丢RawPath，先单独恢复保留原转义的路径。
	original := strings.TrimSpace(rawURL)
	pathStart := strings.Index(original, "://") + 3
	if pathStart < 3 {
		return nil, errors.New("url缺少scheme")
	}
	if index := strings.IndexAny(original[pathStart:], "/?#"); index >= 0 {
		pathStart += index
	} else {
		pathStart = len(original)
	}
	pathEnd := len(original)
	if index := strings.IndexAny(original[pathStart:], "?#"); index >= 0 {
		pathEnd = pathStart + index
	}
	rawPath := original[pathStart:pathEnd]
	if rawPath == "" {
		rawPath = "/"
	}
	decodedPath, err := url.PathUnescape(rawPath)
	if err != nil {
		return nil, errors.New("url path转义非法")
	}
	u.Path = decodedPath
	// RawPath 必须是合法的全 ASCII 转义形式；保留已有 %XX，将其余需转义字节（含非 ASCII）按 UTF-8 编码。
	u.RawPath = escapeRawPath(rawPath)
	req, err := http.NewRequest(method, u.String(), strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	req.Host = u.Host // 与URL authority完全相同，仅让Flow保留实际Host。
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "wscyber-webapi/1")
	}
	if req.Header.Get("Accept-Encoding") == "" {
		req.Header.Set("Accept-Encoding", "identity")
	}
	// URL authority 是唯一Host来源；请求头不能改Host或传输跳转策略。
	for key, value := range headers {
		if err := checkRequestHeader(key, value); err != nil {
			return nil, err
		}
		req.Header.Set(http.CanonicalHeaderKey(key), value)
	}
	return req, nil
}

// checkRequestHeader：URL authority 是唯一 Host 来源，请求头不能改 Host、framing 或代理鉴权；名/值须合法。
func checkRequestHeader(key, value string) error {
	if strings.EqualFold(key, "Host") || strings.EqualFold(key, "Content-Length") || strings.EqualFold(key, "Transfer-Encoding") || strings.EqualFold(key, "Connection") || strings.EqualFold(key, "Proxy-Authorization") {
		return fmt.Errorf("header %s 不允许覆盖传输目标/ framing", key)
	}
	if !httpgutsValidHeader(key, value) {
		return fmt.Errorf("header %s 非法", key)
	}
	return nil
}

func escapeRawPath(rawPath string) string {
	const upperhex = "0123456789ABCDEF"
	var escaped strings.Builder
	escaped.Grow(len(rawPath))
	for i := 0; i < len(rawPath); i++ {
		c := rawPath[i]
		alphanumeric := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if alphanumeric || strings.IndexByte("-_.~/!$&'()*+,;=:@[]%", c) >= 0 {
			escaped.WriteByte(c)
			continue
		}
		escaped.WriteByte('%')
		escaped.WriteByte(upperhex[c>>4])
		escaped.WriteByte(upperhex[c&15])
	}
	return escaped.String()
}

func httpgutsValidHeader(name, value string) bool {
	return name != "" && !strings.ContainsAny(name, "()<>@,;:\\\"/[]?={} \t\r\n") && !strings.ContainsAny(value, "\r\n") && !strings.ContainsFunc(name, func(r rune) bool { return r < 0x21 || r > 0x7e })
}

func fingerprintRequest(req *http.Request, body []byte) string {
	encoded, err := json.Marshal(struct {
		Method  string              `json:"method"`
		URL     string              `json:"url"`
		Headers map[string][]string `json:"headers"`
		Body    []byte              `json:"body"`
	}{Method: req.Method, URL: req.URL.String(), Headers: canonicalHeaders(req.Header), Body: body})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func canonicalHeaders(header http.Header) map[string][]string {
	result := make(map[string][]string, len(header))
	for name, values := range header {
		result[strings.ToLower(name)] = append([]string(nil), values...)
	}
	return result
}

func originAllowed(rawURL string, origins []string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	origin, err := normalizeOrigin(u.Scheme + "://" + u.Host)
	if err != nil {
		return false
	}
	for _, allowed := range origins {
		if origin == allowed {
			return true
		}
	}
	return false
}

var directTransport = &http.Transport{
	Proxy: nil, DisableKeepAlives: true, ForceAttemptHTTP2: false, DisableCompression: true,
	// TCP 拨号按本次发送的出口生效值直连或经代理（egress_dial.go）；代理只是隧道，明文 HTTP 也经隧道原样发送。
	DialContext: directTargetDialer.DialContext,
	// HTTPS 握手与证书校验见 tls_chain.go（系统根库严格校验 + 缺中间证书时按 AIA 补链）。
	DialTLSContext: directTLS.dialTLS,
}

var directClient = &http.Client{
	Transport:     directTransport,
	Timeout:       httpTimeout,
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
}

func (t *httpTool) Execute(ctx context.Context, arguments string) (*aop.ToolResult, error) {
	inv := operation.InvocationFromContext(ctx)
	if inv.SessionID == "" || inv.CallID == "" || inv.TurnID == "" {
		return stopTool("缺少可信原生 session/turn/call 上下文；0发送"), nil
	}
	args, err := coretool.ParseArgs[httpToolArguments](arguments)
	if err != nil {
		return inputError("参数不是合法请求JSON（" + strictToolJSONError(err, arguments).Error() + "）；0发送；请按 schema 传 method、url（必填）与可选 headers（字符串到字符串的对象）、body（字符串）后重试"), nil
	}
	// task/session/origins/approved即使伪造在JSON里也不进入ParseArgs结构或授权。
	task, err := t.store.taskForSession(ctx, inv.SessionID)
	if err != nil || task == nil {
		return stopTool("session无已保存任务授权；0发送"), nil
	}
	resolver, err := loadCredentialResolver(ctx, t.store, t.secrets, task.ID)
	if err != nil {
		return stopTool("读取测试账号或密钥失败，无法解析占位符或回替工具结果；0发送"), nil
	}
	finish := func(result *aop.ToolResult) (*aop.ToolResult, error) {
		return redactToolResult(result, resolver), nil
	}
	args, err = resolver.resolveHTTPArguments(args)
	if err != nil {
		return finish(inputError(err.Error() + "；0发送"))
	}
	// 测试策略每次调用现读，保存即生效；只由人经鉴权 API 设置。
	policy, err := t.store.policyForTask(ctx, task.ID)
	if err != nil {
		return finish(stopTool("无法读取任务测试策略；0发送"))
	}
	body := []byte(args.Body)
	req, err := buildHTTPRequest(args.Method, args.URL, args.Headers, body)
	if err != nil {
		return finish(inputError("请求构造失败：" + err.Error() + "；0发送；请修正 method/url/headers/body 后重试"))
	}
	switch decision, reason := t.store.httpPolicyDecision(ctx, task, policy, req, args.Headers, body); decision {
	case "denied":
		// 超出授权 origins 是模型可自行修正的输入错误：留 denied 证据、不终止本轮。
		result, _ := t.recordUnsent(ctx, inv, task.ID, req, body, decision, reason+"；请改用任务授权 origins 内的 URL")
		return finish(result)
	case "rule_denied":
		// 审批规则拒绝（通常已在原生 tool.before 拦下；此处兜底）：记 denied，不触发未决保护。
		result, _ := t.recordUnsent(ctx, inv, task.ID, req, body, "denied", "审批规则拒绝："+reason)
		return finish(result)
	case "review_required":
		// 审批由原生 tool.before 挂起处理；已获批的照常发送。发送前复核得“需人工”而本调用未获批（规则刚变更、
		// 读规则失败、或装配里没有审批扩展）时记不阻断的 denied（sent=false）：不进未决集合、不锁住本轮，模型可重新发起以进入审批。
		if !t.approvals.isApproved(inv) {
			result, _ := t.recordUnsent(ctx, inv, task.ID, req, body, "denied", reviewRecheckDenied+"（"+reason+"）")
			return finish(result)
		}
	}
	return finish(httpSendResult(requestRecorder{store: t.store, secrets: t.secrets, inv: inv, taskID: task.ID}.send(ctx, req, body)))
}

// httpPolicyDecision 是 webapi_http、一键重放与越权对比变体共用的发送前判定（策略与审批规则由调用方每次现读）：
// scope=origins 且 origin 不在任务授权内 → "denied"（规则不能推翻）；规则层拒绝 → "rule_denied"；
// 需人工 → "review_required"；否则放行（""）。规则层见 approval_rules.go。
func (s *taskStore) httpPolicyDecision(ctx context.Context, task *Task, policy TaskPolicy, req *http.Request, headers map[string]string, body []byte) (string, string) {
	decision, reason, _ := s.httpGateDecision(ctx, task, policy, req, headers, body)
	return decision, reason
}

func (s *taskStore) httpGateDecision(ctx context.Context, task *Task, policy TaskPolicy, req *http.Request, headers map[string]string, body []byte) (string, string, gateDecision) {
	if decision, reason := httpScopeDecision(policy, task.Origins, req); decision != "" {
		return decision, reason, gateDecision{Outcome: gateDeny}
	}
	gate := s.gateDecide(ctx, task.ID, policy.Approval, gateInput{Tool: ruleToolHTTP, HTTP: newGateHTTP(req, headers, body)})
	switch gate.Outcome {
	case gateDeny:
		return "rule_denied", gate.Reason, gate
	case gateReview, gateJudge:
		return "review_required", gate.Reason, gate
	}
	return "", "", gate
}

// httpScopeDecision 是 httpPolicyDecision 的范围部分（人工 Repeater 只取这一部分，见 repeater.go）：
// scope=origins 且 origin 不在任务授权内 → "denied"；否则放行（""）。
func httpScopeDecision(policy TaskPolicy, origins []string, req *http.Request) (string, string) {
	if policy.Scope != ScopeUnrestricted && !originAllowed(req.URL.String(), origins) {
		return "denied", "实际origin不在持久授权内（测试策略 scope=origins）"
	}
	return "", ""
}

// httpSendResult 把共用发送路径的结果映射成 webapi_http 工具结果（文案与旧实现一致）；
// 目标证书未通过校验但已继续发送时，结果前加一行固定提示（PX1b）。
func httpSendResult(res sendResult) *aop.ToolResult {
	prefix := ""
	if res.tlsWarning != nil {
		prefix = tlsWarningNote(res.tlsWarning.Category) + "\n"
	}
	switch res.state {
	case sendClaimFailed:
		if res.model != nil {
			return stopTool(formatEvidence(res.model, res.err.Error()))
		}
		return stopTool("发送前认领失败，0发送: " + publicStoreError(res.err))
	case sendExisting:
		if res.model.Status == requestCompleted {
			return coretool.TextResult(formatEvidence(res.model, "同调用已完成，返回已保存结果；未再次发送"))
		}
		return stopTool(formatEvidence(res.model, "同调用已有未解决结果，不再次发送"))
	case sendLost:
		return stopTool(prefix + "证据ID " + res.model.ID + "：已发送但capture_failed保存也失败；保持未知，不自动重试")
	case requestProxyFailed:
		// 代理阶段失败＝目标请求未发送（sent=false），不是未决结果：不终止回合，模型可修正后继续。
		return coretool.ErrorResult(formatEvidence(res.model, res.note))
	case requestCompleted:
		return coretool.TextResult(prefix + formatEvidence(res.model, "HTTP请求完成；仅代表目标响应，不是漏洞结论"))
	default: // unknown / capture_failed
		return stopTool(prefix + formatEvidence(res.model, res.note))
	}
}

// ---- 共用发送与存证（webapi_http、一键重放 replay.go 与人工 Repeater repeater.go） ----

const (
	sendClaimFailed = "claim_failed" // 认领失败，0发送（含同指纹未决 errUnknownReplay）
	sendExisting    = "existing"     // 同 task/turn/call 已有记录，未再次发送
	sendLost        = "lost"         // 已发送但 capture_failed 也保存失败，保持认领行
)

// requestRecorder 是 claim→send→finish 状态机的归属：模型调用经 claim 核对 session→任务；
// trusted=true（一键重放/人工 Repeater 的合成 session）由调用方先核对任务，认领走 claimRequest。
type requestRecorder struct {
	store   *taskStore
	secrets *secretBox // 解密出口代理口令（为空时带口令的代理按配置不可用处理）
	inv     operation.Invocation
	taskID  string
	trusted bool
}

// sendResult：state 为 sendClaimFailed/sendExisting/sendLost 或最终记录状态（completed/unknown/capture_failed）。
type sendResult struct {
	state string
	model *requestModel
	note  string
	err   error
	// tlsWarning：目标证书未通过校验但已按不校验继续发送（PX1b），已写证据旁表。
	tlsWarning *TLSWarning
}

func (r requestRecorder) claim(ctx context.Context, spec requestSpec, status, reason string) (*requestModel, bool, error) {
	if r.trusted {
		return r.store.claimRequest(ctx, r.inv, r.taskID, spec, status, reason)
	}
	return r.store.claim(ctx, r.inv, r.taskID, spec, status, reason)
}

func requestSpecFor(id string, req *http.Request, body []byte) (requestSpec, *traffic.Flow) {
	flow := traffic.FlowFromHTTP(req, nil, body, nil)
	flow.Id, flow.Timestamp = id, nowTimestamp()
	return requestSpec{method: req.Method, url: req.URL.String(), fingerprint: fingerprintRequest(req, body), body: body, flow: flow}, flow
}

// recordUnsent 留一条发送前即终止的记录（denied/review_*，sent=false）。
func (r requestRecorder) recordUnsent(ctx context.Context, req *http.Request, body []byte, status, reason string) (*requestModel, bool, error) {
	spec, _ := requestSpecFor(newRequestID(), req, body)
	return r.claim(ctx, spec, status, reason)
}

// send：现查出口生效值 → 认领（claimed）→ directClient 发送一次 → 有界捕获 → finish。发送/读取失败记 unknown，
// 保存失败记 capture_failed；代理阶段失败（目标请求字节发出前）记 proxy_failed（sent=false）；任何情况都不自动重试。
func (r requestRecorder) send(ctx context.Context, req *http.Request, body []byte) sendResult {
	id := newRequestID()
	spec, flow := requestSpecFor(id, req, body)
	// 出口生效值每次发送现查（任务 → 资产 → 全局，见 egress_proxy.go）；读不到即不发送，绝不回落直连。
	decision, egressErr := r.store.resolveEgress(ctx, r.secrets, r.taskID)
	if egressErr != nil {
		reason := proxyFailureReason(egressConfigUnavailable)
		spec.flow.Error = reason
		model, fresh, err := r.claim(ctx, spec, requestProxyFailed, reason)
		if err != nil {
			return sendResult{state: sendClaimFailed, model: model, err: err}
		}
		if !fresh {
			return sendResult{state: sendExisting, model: model}
		}
		return sendResult{state: requestProxyFailed, model: model, note: reason}
	}
	spec.egress = decision.Proxy.mark()
	claimed, fresh, err := r.claim(ctx, spec, "claimed", "发送前已认领")
	if err != nil {
		return sendResult{state: sendClaimFailed, model: claimed, err: err}
	}
	if !fresh {
		return sendResult{state: sendExisting, model: claimed}
	}

	// sendCtx 与 directClient.Timeout 同截止：trace 把它带进 DialTLS（拨号上下文脱离请求取消），
	// 补链随本次发送截止/取消而停止。补链审计在 Do 返回后写库，不在握手路径上等待数据库。
	sendCtx, cancel := sendContext(ctx)
	defer cancel()
	sink := &aiaAuditSink{store: r.store, taskID: r.taskID, base: context.WithoutCancel(ctx)}
	trace := &tlsSendTrace{taskID: r.taskID, sessionID: r.inv.SessionID, parent: sendCtx, record: sink.add}
	egress := &egressSendState{decision: decision}
	resp, sendErr := directClient.Do(req.WithContext(withEgressSend(withTLSTrace(sendCtx, trace), egress)))
	sink.flush(ctx)
	if sendErr != nil {
		// 没有建立过任何到目标的隧道就失败在代理阶段：目标请求字节确未发出，记未发送而不是 unknown。
		if category := egress.unsentFailure(); category != "" {
			return r.finishProxyFailed(ctx, claimed, flow, category)
		}
		return r.withTLSWarning(ctx, r.finishUnknown(ctx, claimed, flow, httpFailureReason(trace.classify(sendErr), false), nil), trace)
	}
	return r.withTLSWarning(ctx, r.receive(ctx, claimed, id, req, resp, body, flow), trace)
}

// withTLSWarning 把握手时的证书标注写到证据旁表（握手已完成才可能有标注；写失败只记日志，结果照常）。
func (r requestRecorder) withTLSWarning(ctx context.Context, res sendResult, trace *tlsSendTrace) sendResult {
	warning := trace.tlsWarning()
	if warning == nil || res.model == nil {
		return res
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := r.store.insertRecordTLSWarning(cleanup, res.model.ID, r.taskID, warning); err != nil {
		log.Printf("wscyber: 写证据证书标注失败")
	}
	res.tlsWarning = warning
	return res
}

// receive 读取有界响应并收为 completed（读失败 unknown、保存失败 capture_failed）。
func (r requestRecorder) receive(ctx context.Context, claimed *requestModel, id string, req *http.Request, resp *http.Response, body []byte, flow *traffic.Flow) sendResult {
	defer resp.Body.Close()
	captured, readErr := io.ReadAll(io.LimitReader(resp.Body, maxCaptureBytes+1))
	captureTruncated := len(captured) > maxCaptureBytes
	if captureTruncated {
		captured = captured[:maxCaptureBytes]
	}
	flow = traffic.FlowFromHTTP(req, resp, body, captured)
	flow.Id, flow.Timestamp = id, nowTimestamp()
	flow.Complete = !captureTruncated && readErr == nil
	statusCode := resp.StatusCode
	if readErr != nil {
		flow.Complete = false
		return r.finishUnknown(ctx, claimed, flow, httpFailureReason(readErr, true), &statusCode)
	}
	preview, previewTruncated := responsePreview(captured, resp.Header.Get("Content-Type"), captureTruncated)
	model, err := r.store.finish(ctx, claimed.ID, requestCompleted, "已收到并保存有界响应", preview, previewTruncated, captureTruncated, &statusCode, flow)
	if err != nil {
		return r.saveFailure(ctx, claimed, flow, &statusCode, preview, previewTruncated, captureTruncated)
	}
	return sendResult{state: requestCompleted, model: model}
}

func sendContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if directClient.Timeout > 0 {
		return context.WithTimeout(ctx, directClient.Timeout)
	}
	return context.WithCancel(ctx)
}

// httpFailureReason only emits fixed classifications, never err.Error(): wrapped
// URL/net/TLS errors may contain credentials, target addresses or response text.
// A Do error does not establish whether the target received the request.
func httpFailureReason(err error, readingBody bool) string {
	stage := "发送或接收响应头失败"
	if readingBody {
		stage = "响应体读取失败"
	}
	var networkError net.Error
	var dnsError *net.DNSError
	var verificationError *tls.CertificateVerificationError
	var authorityError x509.UnknownAuthorityError
	var hostnameError x509.HostnameError
	var certificateError x509.CertificateInvalidError
	var chainIncomplete *tlsChainIncompleteError
	classification := "transport_other：其它传输错误"
	switch {
	case errors.As(err, &chainIncomplete):
		// 先于 timeout：补链未完成（预算耗尽/单次超时/补链期间上层截止）的真因是证书链不完整。
		classification = "tls_chain_incomplete：证书链补全未完成"
	case errors.Is(err, context.Canceled):
		classification = "context_canceled：上下文取消"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &networkError) && networkError.Timeout():
		// Timeout takes precedence over DNS so DNS timeouts remain recognizable.
		classification = "timeout：超时"
	case errors.As(err, &dnsError):
		classification = "dns：DNS解析失败"
	case errors.Is(err, syscall.ECONNREFUSED):
		classification = "connection_refused：连接被拒绝"
	case errors.As(err, &verificationError), errors.As(err, &authorityError), errors.As(err, &hostnameError), errors.As(err, &certificateError):
		classification = "tls_certificate：TLS证书校验失败"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed),
		errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.ECONNABORTED), errors.Is(err, syscall.EPIPE):
		classification = "connection_interrupted：连接中断或EOF"
	}
	return stage + "（" + classification + "），目标结果未知；不自动重试"
}

func (r requestRecorder) finishUnknown(ctx context.Context, claimed *requestModel, flow *traffic.Flow, reason string, statusCode *int) sendResult {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	model, err := r.store.finish(cleanup, claimed.ID, requestUnknown, reason, []byte("目标响应未知"), false, false, statusCode, flow)
	if err != nil {
		return r.saveFailure(ctx, claimed, flow, statusCode, nil, false, false)
	}
	return sendResult{state: requestUnknown, model: model, note: reason}
}

// finishProxyFailed 把认领行收为 proxy_failed（sent=false，固定类别文案，不含底层错误/地址/口令）。
func (r requestRecorder) finishProxyFailed(ctx context.Context, claimed *requestModel, flow *traffic.Flow, category string) sendResult {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	reason := proxyFailureReason(category)
	flow.Error = reason
	model, err := r.store.finish(cleanup, claimed.ID, requestProxyFailed, reason, []byte("请求未发送（出口代理阶段失败）"), false, false, nil, flow)
	if err != nil {
		return r.saveFailure(ctx, claimed, flow, nil, nil, false, false)
	}
	return sendResult{state: requestProxyFailed, model: model, note: reason}
}

func (r requestRecorder) saveFailure(ctx context.Context, claimed *requestModel, flow *traffic.Flow, statusCode *int, preview []byte, previewTruncated, captureTruncated bool) sendResult {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	const note = "已发送但结果保存失败；不自动重试"
	model, err := r.store.finish(cleanup, claimed.ID, requestCaptureFailed, note, preview, previewTruncated, captureTruncated, statusCode, flow)
	if err != nil {
		return sendResult{state: sendLost, model: claimed, note: "已发送但capture_failed保存也失败；保持未知，不自动重试"}
	}
	return sendResult{state: requestCaptureFailed, model: model, note: note}
}

// trimIncompleteUTF8Tail 去掉末尾被截断的不完整 UTF-8 序列（最多回退 3 字节），返回去掉的字节数。
// 只处理“合法前缀被截断”的情形；真正的非法字节保留，由调用方按二进制处理。
func trimIncompleteUTF8Tail(data []byte) ([]byte, int) {
	for back := 1; back <= 3 && back <= len(data); back++ {
		start := len(data) - back
		if !utf8.RuneStart(data[start]) {
			continue
		}
		if !utf8.FullRune(data[start:]) {
			return data[:start], back
		}
		break
	}
	return data, 0
}

// responsePreview 生成给模型/证据详情的响应预览。cut 表示 captured 已被调用方截断（捕获上限）；
// 截断或长度达到预览上限时，先去掉末尾被切断的多字节字符，避免文本因截断点落在字符中间而被误判为二进制。
func responsePreview(captured []byte, contentType string, cut bool) ([]byte, bool) {
	preview, truncated, _ := responsePreviewCharset(captured, contentType, cut)
	return preview, truncated
}

// responsePreviewCharset 同 responsePreview，并返回非 UTF-8 文本转码所用字符集（未转码为空，见 preview_charset.go）。
// 预览上限按转码后的 UTF-8 字节计，切在 rune 边界。
func responsePreviewCharset(captured []byte, contentType string, cut bool) ([]byte, bool, string) {
	source := decodeTextPreview(captured, contentType, cut)
	if !source.ok {
		const prefix = "base64:"
		// 保留一个原字节余量，使base64长度恰为4的倍数且含前缀不超maxPreviewBytes。
		limit := (maxPreviewBytes-len(prefix))/4*3 - 1
		truncated := len(captured) > limit
		if truncated {
			captured = captured[:limit]
		}
		return []byte(prefix + base64.StdEncoding.EncodeToString(captured)), truncated, ""
	}
	text := source.text
	truncated := source.trimmed > 0 || len(text) > maxPreviewBytes
	if len(text) > maxPreviewBytes {
		text = text[:maxPreviewBytes]
		for len(text) > 0 && !utf8.Valid(text) {
			text = text[:len(text)-1]
		}
	}
	return text, truncated, source.charset
}

// 发送取消/进程中断留下的 claimed 也永不自动重发，无需借新CallID规避。

func nowTimestamp() *timestamppb.Timestamp { return timestamppb.Now() }

// inputError 是模型可自行修正的 0 发送输入错误（参数、占位符、请求构造、超出 origins 等）：普通错误结果，
// 不终止当前自动回合，模型可在同一轮改正后再调用（B-R4）。需要人工核对的情况仍用 stopTool。
func inputError(message string) *aop.ToolResult {
	return coretool.ErrorResult(message)
}

func stopTool(message string) *aop.ToolResult {
	result := coretool.ErrorResult(message)
	result.Terminate = true // StandardLoop实测支持：停止当前自动回合，不造暂停调度器。
	return result
}

func publicStoreError(err error) string {
	switch {
	case errors.Is(err, errUnknownSession), errors.Is(err, errCallConflict), errors.Is(err, errUnknownReplay):
		return err.Error()
	default:
		return "证据存储操作失败"
	}
}

func (t *httpTool) recordUnsent(ctx context.Context, inv operation.Invocation, taskID string, req *http.Request, body []byte, status, reason string) (*aop.ToolResult, error) {
	model, fresh, err := requestRecorder{store: t.store, inv: inv, taskID: taskID}.recordUnsent(ctx, req, body, status, reason)
	if err != nil && model == nil {
		return stopTool("保存拒绝/待审记录失败；0发送"), nil
	}
	if !fresh && model != nil {
		reason = "已有同调用记录；0发送"
	}
	if status == "denied" && model != nil && model.Status == "denied" {
		return inputError(formatEvidence(model, reason+"；0发送")), nil
	}
	return stopTool(formatEvidence(model, reason+"；0发送")), nil
}

func valueOrZero(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}

// modelToolResultBudget 是给模型的单个工具结果文本预算，保证 JSON 完整不被上游截断。上游有两道边界：
// 传输层 core/tool toolResultBudgetBytes=64KiB（超出在中间截断）；agent 循环给模型的投影再按
// agent.DefaultMaxResultSize=50KiB 截头（modelToolResultMessage）。取较小者 50KiB 减去余量。
const modelToolResultBudget = 48 << 10

// modelResponseHeadersBudget 是 webapi_http 工具结果里 response_headers 的上限（各行 "Name: value" 字节之和）。
const modelResponseHeadersBudget = 8 << 10

// formatEvidence 组装给模型的证据结果。存证与证据详情仍是完整 preview（≤maxPreviewBytes）与完整 Flow；
// 只有序列化后超过 modelToolResultBudget 时才缩短本结果：先缩 preview（照实标 preview_truncated），
// preview 缩到空仍超预算再缩 response_headers（照实标 response_headers_truncated）。
func formatEvidence(model *requestModel, note string) string {
	if model == nil {
		return note
	}
	value := map[string]any{
		"evidence_id": model.ID, "task_id": model.TaskID, "session_id": model.SessionID,
		"turn_id": model.TurnID, "call_id": model.CallID, "status": model.Status,
		"sent": nullableBool(model.Sent), "preview": string(model.Preview), "preview_truncated": model.PreviewTruncated,
		"capture_truncated": model.CaptureTruncated, "note": note,
	}
	if model.StatusCode.Valid {
		value["http_status"] = model.StatusCode.Int64
	}
	addResponseSize(value, model.FlowPB)
	if charset := evidencePreviewCharset(model.FlowPB, model.Preview, model.CaptureTruncated); charset != "" {
		value["preview_charset"] = charset
	}
	headers, hasResponse := evidenceResponseHeaderLines(model.FlowPB)
	setHeaders := func(limit int) {
		if !hasResponse {
			return
		}
		lines, truncated := boundHeaderLines(headers, limit)
		value["response_headers"] = lines
		if truncated {
			value["response_headers_truncated"] = true
		} else {
			delete(value, "response_headers_truncated")
		}
	}
	setHeaders(modelResponseHeadersBudget)
	raw, _ := json.Marshal(value)
	if len(raw) <= modelToolResultBudget {
		return string(raw)
	}
	preview := string(model.Preview)
	encode := func(keep int) []byte {
		value["preview"] = cutModelPreview(preview, keep)
		value["preview_truncated"] = true
		out, _ := json.Marshal(value)
		return out
	}
	// 二分出整体不超预算时 preview 可保留的最多字节数（按 rune / base64 4 字节边界切）。
	low, high := 0, len(preview)
	for low < high {
		mid := (low + high + 1) / 2
		if len(encode(mid)) <= modelToolResultBudget {
			low = mid
		} else {
			high = mid - 1
		}
	}
	out := encode(low)
	if len(out) <= modelToolResultBudget || !hasResponse {
		return string(out)
	}
	// preview 已缩到空仍超预算（note 或头部极大）：再二分响应头可保留的字节数。
	low, high = 0, modelResponseHeadersBudget
	for low < high {
		mid := (low + high + 1) / 2
		setHeaders(mid)
		if len(encode(0)) <= modelToolResultBudget {
			low = mid
		} else {
			high = mid - 1
		}
	}
	setHeaders(low)
	return string(encode(0))
}

// evidenceResponseHeaderLines 从存证 Flow 取响应头为 "Name: value" 行（按 Flow 保存顺序，同名多值各占一行）；
// 无响应或无法解析时 ok=false。
func evidenceResponseHeaderLines(flowPB []byte) ([]string, bool) {
	if len(flowPB) == 0 {
		return nil, false
	}
	var flow traffic.Flow
	if proto.Unmarshal(flowPB, &flow) != nil || flow.GetResponse() == nil {
		return nil, false
	}
	lines := make([]string, 0, len(flow.GetResponse().GetHeaders()))
	for _, header := range flow.GetResponse().GetHeaders() {
		lines = append(lines, header.GetName()+": "+header.GetValue())
	}
	return lines, true
}

// boundHeaderLines 按顺序保留至多 limit 字节的头行；放不下的那一行在 rune 边界截短后停止。
func boundHeaderLines(lines []string, limit int) ([]string, bool) {
	out := make([]string, 0, len(lines))
	used := 0
	for _, line := range lines {
		if used+len(line) <= limit {
			out = append(out, line)
			used += len(line)
			continue
		}
		if keep := limit - used; keep > 0 {
			for keep > 0 && !utf8.RuneStart(line[keep]) {
				keep--
			}
			if keep > 0 {
				out = append(out, line[:keep])
			}
		}
		return out, true
	}
	return out, false
}

// cutModelPreview 把预览缩到至多 keep 字节：base64 预览按 4 字节对齐（保持可解码），文本按 rune 边界。
func cutModelPreview(preview string, keep int) string {
	if keep >= len(preview) {
		return preview
	}
	const prefix = "base64:"
	if strings.HasPrefix(preview, prefix) {
		if keep < len(prefix) {
			return prefix
		}
		payload := keep - len(prefix)
		return preview[:len(prefix)+payload/4*4]
	}
	for keep > 0 && !utf8.RuneStart(preview[keep]) {
		keep--
	}
	return preview[:keep]
}

// responseSize 是从证据 Flow 现算的响应体大小事实（不另存列）：BodyBytes 为实际保存的响应体字节数
// （捕获截断时即截断后长度；读取中断时为中断前已收到的字节），ContentLength 为响应头声明值（无或不可解析为 nil）。
type responseSize struct {
	BodyBytes     int
	ContentLength *int64
}

// evidenceResponseSize 解析存证 flow_pb；无响应（未发送、发送失败未收到响应头）或无法解析时 ok=false。
func evidenceResponseSize(flowPB []byte) (responseSize, bool) {
	if len(flowPB) == 0 {
		return responseSize{}, false
	}
	var flow traffic.Flow
	if proto.Unmarshal(flowPB, &flow) != nil || flow.GetResponse() == nil {
		return responseSize{}, false
	}
	size := responseSize{BodyBytes: len(flow.GetResponse().GetBody())}
	// 多个 Content-Length 头须全部一致才给出（与 net/http 接受的形态一致），否则省略。
	var declared *int64
	for _, header := range flow.GetResponse().GetHeaders() {
		if !strings.EqualFold(header.GetName(), "Content-Length") {
			continue
		}
		value, err := strconv.ParseInt(strings.TrimSpace(header.GetValue()), 10, 64)
		if err != nil || value < 0 || (declared != nil && *declared != value) {
			return size, true
		}
		declared = &value
	}
	size.ContentLength = declared
	return size, true
}

// addResponseSize 把 response_body_bytes / content_length 写入工具结果或证据详情 capture；无响应时都不写。
func addResponseSize(target map[string]any, flowPB []byte) {
	size, ok := evidenceResponseSize(flowPB)
	if !ok {
		return
	}
	target["response_body_bytes"] = size.BodyBytes
	if size.ContentLength != nil {
		target["content_length"] = *size.ContentLength
	}
}

func nullableBool(value sql.NullBool) *bool {
	if !value.Valid {
		return nil
	}
	return &value.Bool
}

// Evidence 是列表/工具摘要共用的元数据；不含Flow protobuf原件。
type Evidence struct {
	ID               string `json:"evidence_id"`
	TaskID           string `json:"task_id"`
	SessionID        string `json:"session_id"`
	TurnID           string `json:"turn_id"`
	CallID           string `json:"call_id"`
	Fingerprint      string `json:"request_fingerprint"`
	Method           string `json:"method"`
	URL              string `json:"url"`
	Status           string `json:"status"`
	Reason           string `json:"reason"`
	Sent             *bool  `json:"sent"`
	HTTPStatus       *int64 `json:"http_status,omitempty"`
	PreviewTruncated bool   `json:"preview_truncated"`
	CaptureTruncated bool   `json:"capture_truncated"`
	CreatedAt        string `json:"created_at"`
	CompletedAt      string `json:"completed_at,omitempty"`
	// Source：一键重放为 replay、人工 Repeater 为 repeater（合成 session），越权对比为 authz_compare（call_id 前缀）；普通模型调用省略。
	Source string `json:"source,omitempty"`
	// EgressProxy：经出口代理发送为 {id,name,type}（写入时快照），直连/未发送到拨号为 null。
	EgressProxy *EgressProxyMark `json:"egress_proxy"`
	// TLSWarning：目标证书未通过校验但已按不校验继续发送（PX1b）为 {category,subject,issuer,not_after}，否则 null。
	TLSWarning *TLSWarning `json:"tls_warning"`
}

func evidenceMetadata(model requestModel) Evidence {
	e := Evidence{ID: model.ID, TaskID: model.TaskID, SessionID: model.SessionID, TurnID: model.TurnID, CallID: model.CallID,
		Fingerprint: model.Fingerprint, Method: model.Method, URL: model.URL, Status: model.Status, Reason: model.Reason,
		Sent: nullableBool(model.Sent), PreviewTruncated: model.PreviewTruncated, CaptureTruncated: model.CaptureTruncated, CreatedAt: model.CreatedAt, CompletedAt: model.CompletedAt.String}
	if model.StatusCode.Valid {
		e.HTTPStatus = &model.StatusCode.Int64
	}
	// 合成 session 优先于 call_id 前缀：Repeater 的 call_id 是用户给的 tab，不能借前缀改标来源。
	switch {
	case model.SessionID == replaySessionID:
		e.Source = evidenceSourceReplay
	case model.SessionID == repeaterSessionID:
		e.Source = evidenceSourceRepeater
	case strings.HasPrefix(model.CallID, authzCompareCallPrefix):
		e.Source = evidenceSourceAuthz
	}
	return e
}

func (c *Capability) handleEvidenceList(w http.ResponseWriter, r *http.Request) {
	taskID, err := taskIDFromPath(r)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 200 {
			writeJSON(w, 400, map[string]string{"error": "limit须为1至200"})
			return
		}
	}
	afterCreatedAt, afterID := "", ""
	if encoded := r.URL.Query().Get("cursor"); encoded != "" {
		decoded, decodeErr := base64.RawURLEncoding.DecodeString(encoded)
		parts := strings.Split(string(decoded), "\n")
		if decodeErr != nil || len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			writeJSON(w, 400, map[string]string{"error": "cursor非法"})
			return
		}
		afterCreatedAt, afterID = parts[0], parts[1]
	}
	// 按路径 ID 读：任务不存在或属他租户（RLS 不可见）一律 404（TENANCY §4.2）。
	if task, err := c.store.Get(r.Context(), taskID); err != nil {
		writeJSON(w, 500, map[string]string{"error": "读取任务失败"})
		return
	} else if task == nil {
		writeJSON(w, 404, map[string]string{"error": "任务不存在"})
		return
	}
	models, err := c.store.evidenceList(r.Context(), taskID, limit, afterCreatedAt, afterID)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "读取证据元数据失败"})
		return
	}
	hasMore := len(models) > limit
	if hasMore {
		models = models[:limit]
	}
	ids := make([]string, 0, len(models))
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	marks, err := c.store.recordEgressMarks(r.Context(), recordKindRequest, ids)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "读取出口代理标注失败"})
		return
	}
	warnings, err := c.store.recordTLSWarnings(r.Context(), ids)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "读取证书标注失败"})
		return
	}
	items := make([]Evidence, 0, len(models))
	for _, model := range models {
		item := evidenceMetadata(model)
		item.EgressProxy = marks[model.ID]
		item.TLSWarning = warnings[model.ID]
		items = append(items, item)
	}
	response := map[string]any{"task_id": taskID, "items": items, "limit": limit, "has_more": hasMore, "next_cursor": nil}
	if hasMore {
		last := models[len(models)-1]
		response["next_cursor"] = base64.RawURLEncoding.EncodeToString([]byte(last.CreatedAt + "\n" + last.ID))
	}
	if r.URL.Query().Get("mask") == "1" {
		resolver, err := loadCredentialResolver(r.Context(), c.store, c.secrets, taskID)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": "读取资产口令失败，无法遮盖证据"})
			return
		}
		count := 0
		for i := range items {
			count += redactEvidenceMetadata(&items[i], resolver)
		}
		response["masked_secrets"] = count
	}
	writeJSON(w, 200, response)
}

func redactEvidenceMetadata(meta *Evidence, resolver *credentialResolver) int {
	var urlCount, reasonCount int
	meta.URL, urlCount = resolver.redactCount(meta.URL)
	meta.Reason, reasonCount = resolver.redactCount(meta.Reason)
	return urlCount + reasonCount
}

// 二进制预览沿用 base64: 编码；先解码遮盖，再编码，避免编码绕过。
func redactEvidencePreview(preview string, resolver *credentialResolver) (string, int) {
	if strings.HasPrefix(preview, "base64:") {
		if data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(preview, "base64:")); err == nil {
			text, count := resolver.redactCount(string(data))
			return "base64:" + base64Encode([]byte(text)), count
		}
	}
	return resolver.redactCount(preview)
}

func (c *Capability) handleEvidenceGet(w http.ResponseWriter, r *http.Request) {
	taskID, err := taskIDFromPath(r)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	model, err := c.store.evidenceByID(r.Context(), taskID, r.PathValue("evidence_id"))
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "读取证据失败"})
		return
	}
	if model == nil {
		writeJSON(w, 404, map[string]string{"error": "任务内证据不存在"})
		return
	}
	meta, preview, flowPB := evidenceMetadata(*model), string(model.Preview), model.FlowPB
	marks, err := c.store.recordEgressMarks(r.Context(), recordKindRequest, []string{model.ID})
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "读取出口代理标注失败"})
		return
	}
	meta.EgressProxy = marks[model.ID]
	warnings, err := c.store.recordTLSWarnings(r.Context(), []string{model.ID})
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "读取证书标注失败"})
		return
	}
	meta.TLSWarning = warnings[model.ID]
	mask, count := r.URL.Query().Get("mask") == "1", 0
	if mask {
		resolver, loadErr := loadCredentialResolver(r.Context(), c.store, c.secrets, taskID)
		if loadErr != nil {
			writeJSON(w, 500, map[string]string{"error": "读取资产口令失败，无法遮盖证据"})
			return
		}
		flowPB, count, err = resolver.redactEvidenceFlow(flowPB)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		count += redactEvidenceMetadata(&meta, resolver)
		var previewCount int
		preview, previewCount = redactEvidencePreview(preview, resolver)
		count += previewCount
	}
	flowJSON, err := flowDetailJSON(flowPB)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	capture := map[string]any{"request": "结构化重建，含完整请求body；非逐字节线上报文", "response_body_limit": maxCaptureBytes, "preview_limit": maxPreviewBytes, "capture_truncated": model.CaptureTruncated, "preview_truncated": model.PreviewTruncated, "auto_decompressed": false}
	// 按原件（遮盖前）现算，与工具结果一致。
	addResponseSize(capture, model.FlowPB)
	if charset := evidencePreviewCharset(model.FlowPB, model.Preview, model.CaptureTruncated); charset != "" {
		capture["preview_charset"] = charset
	}
	response := map[string]any{
		"metadata": meta, "preview": preview,
		"flow_protobuf_base64": base64Encode(model.FlowPB),
		"flow":                 flowJSON,
		"capture":              capture,
		"egress_proxy":         meta.EgressProxy,
		"tls_warning":          meta.TLSWarning,
	}
	if mask {
		delete(response, "flow_protobuf_base64")
		response["masked_secrets"] = count
	}
	writeJSON(w, 200, response)
}

func base64Encode(value []byte) string { return base64.StdEncoding.EncodeToString(value) }
