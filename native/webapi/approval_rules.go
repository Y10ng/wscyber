package webapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/uptrace/bun"
)

// 审批规则（AP1）：规则模型、匹配与统一判定。契约见 native/APPROVAL_RULES.md §1–§2。
//
// 一次受控调用（webapi_http、bash、write，及共用判定的越权对比变体、一键重放）：
// ① 范围（scope=origins 越界拒绝，由调用方先判，规则不能推翻）→ ② 规则层：自定义规则（全局+资产+任务，命中取最严格，
// 有命中即为准）→ 内置规则（可全局逐条停用）→ 档位默认 → ③ 模型判断（AP2）→ ④ 人工（无人值守任务直接拒绝）。
// 命令按调用逐条判，整条取最严格。

const (
	gateAllow  = "allow"
	gateJudge  = "judge" // AP2：交给模型判断（只在模型判断已开启且就绪时产生，否则按需人工）
	gateReview = "review"
	gateDeny   = "deny"

	gateSourceUser    = "user"
	gateSourceBuiltin = "builtin"
	gateSourceLevel   = "level"
	gateSourceNone    = "none"

	ruleToolHTTP    = "http"
	ruleToolCommand = "command"
	ruleToolWrite   = "write"

	ruleScopeGlobal = "global"
	ruleScopeAsset  = "asset"
	ruleScopeTask   = "task"

	ruleSourceManual   = "manual"
	ruleSourceApproval = "approval"

	ruleClassHard = "hard"
	ruleClassSoft = "soft"

	builtinHTTPDelete = "http.delete_method"
	builtinHTTPSignal = "http.destructive_signal"

	levelHTTPWrite = "level.all.http_write"
	levelCommand   = "level.all.command"
	levelWrite     = "level.all.write"

	ruleNameRunes   = 80
	ruleNoteRunes   = 500
	ruleRegexBytes  = 1000
	ruleListItems   = 20
	ruleItemRunes   = 200
	gateLoadFailure = "读取审批规则失败，按需人工审批处理"
)

func gateRank(outcome string) int {
	switch outcome {
	case gateDeny:
		return 3
	case gateReview:
		return 2
	case gateJudge:
		return 1
	}
	return 0
}

// ---- 内置规则 ----

// builtinRule 是内置规则清单的一项（只能全局停用/启用，不改内容）。
type builtinRule struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Tool        string `json:"tool"`
	Class       string `json:"class"`
	Description string `json:"description"`
}

var builtinCommandDescriptions = map[string]string{
	"cmd.rm":                     "rm 带 -r/-R/-f 或 --recursive/--force",
	"cmd.mkfs":                   "mkfs*、wipefs、shred、mkswap",
	"cmd.dd_device":              "dd 的 of= 指向 /dev/…",
	"cmd.shutdown":               "shutdown/reboot/halt/poweroff、init 0|6、systemctl reboot/poweroff/halt/kexec/emergency/rescue",
	"cmd.sql_destructive":        "参数中出现 DROP TABLE/DATABASE/…、TRUNCATE、DELETE FROM",
	"cmd.curl_destructive":       "curl/wget 使用 DELETE 方法，或参数含破坏性关键词（delete/remove/drop/purge…）",
	"cmd.playwright_destructive": "playwright 动作类子命令（open/goto/click/fill/press/evaluate 等）的参数含破坏性关键词",
	"cmd.katana_active":          "katana 带 -headless/-hybrid/-aff/-al（主动点击、填表提交、自动登录）",
	"cmd.find_delete":            "find 带 -delete（find -exec 的子命令按独立调用判）",
	builtinRedirectBlockdev:      "输出重定向到块设备（/dev/sd*、/dev/nvme* 等）",
	builtinDynamic:               "命令名为动态展开，或破坏性/解释执行类程序（rm、dd、find、sh/bash、eval、tmux 等）的参数含动态展开，无法静态核对",
	builtinNestedDepth:           "sh -c / eval / tmux send-keys 嵌套超过 3 层，无法逐条核对",
}

// builtinRules 是全部内置规则（契约 §2.2；档位默认不在此列，随任务审批档位）。
var builtinRules = func() []builtinRule {
	rules := []builtinRule{
		{builtinHTTPDelete, "DELETE 方法", ruleToolHTTP, ruleClassHard, "webapi_http（含越权对比变体、一键重放）使用 DELETE 方法"},
		{builtinHTTPSignal, "破坏性操作信号（路径/查询/方法覆盖头/正文）", ruleToolHTTP, ruleClassSoft, "路径、查询、X-HTTP-Method-Override 等方法覆盖头或正文（含 JSON 键值）出现 delete/remove/destroy/drop/truncate/purge/erase/wipe/reset/revoke/shutdown/terminate、删除/清空/销毁/注销 等关键词"},
	}
	for _, rule := range commandRules {
		rules = append(rules, builtinRule{rule.ID, rule.Name, ruleToolCommand, rule.Class, builtinCommandDescriptions[rule.ID]})
	}
	return append(rules,
		builtinRule{builtinRedirectBlockdev, "重定向写块设备", ruleToolCommand, ruleClassHard, builtinCommandDescriptions[builtinRedirectBlockdev]},
		builtinRule{builtinDynamic, "动态展开，无法静态核对", ruleToolCommand, ruleClassSoft, builtinCommandDescriptions[builtinDynamic]},
		builtinRule{builtinNestedDepth, "嵌套 shell 层数过多，无法逐条核对", ruleToolCommand, ruleClassSoft, builtinCommandDescriptions[builtinNestedDepth]},
	)
}()

// levelRules 是档位默认（approval=all）的三条，均为软规则；不能单独停用（改任务审批档位）。
var levelRules = map[string]builtinRule{
	levelHTTPWrite: {levelHTTPWrite, "全部人工审批：非只读 HTTP 方法", ruleToolHTTP, ruleClassSoft, "approval=all 时 GET/HEAD/OPTIONS 以外的 webapi_http"},
	levelCommand:   {levelCommand, "全部人工审批：终端命令", ruleToolCommand, ruleClassSoft, "approval=all 时全部终端命令（含 playwright、katana）"},
	levelWrite:     {levelWrite, "全部人工审批：文件写入", ruleToolWrite, ruleClassSoft, "approval=all 时全部 write"},
}

// defaultEnabled：无状态行时的默认（用户定调：审批是可选能力、开了也不能什么都拦）——硬规则启用、软规则停用。
func (r builtinRule) defaultEnabled() bool { return r.Class == ruleClassHard }

// disabledBuiltins 由状态行得出生效停用集合：显式停用 + 无状态行的软规则。
func disabledBuiltins(states []approvalBuiltinStateModel) []string {
	explicit := map[string]bool{}
	for _, state := range states {
		explicit[state.RuleID] = state.Enabled
	}
	var out []string
	for _, rule := range builtinRules {
		enabled, ok := explicit[rule.ID]
		if !ok {
			enabled = rule.defaultEnabled()
		}
		if !enabled {
			out = append(out, rule.ID)
		}
	}
	return out
}

func builtinByID(id string) (builtinRule, bool) {
	for _, rule := range builtinRules {
		if rule.ID == id {
			return rule, true
		}
	}
	return builtinRule{}, false
}

func builtinName(id string) string {
	if rule, ok := builtinByID(id); ok {
		return rule.Name
	}
	if rule, ok := levelRules[id]; ok {
		return rule.Name
	}
	return id
}

// builtinHitText 是命中说明（原因文案的一部分）：“递归/强制删除（rm -r / -f）”或“动态展开…：<细节>”。
func builtinHitText(hit builtinHit) string {
	if hit.Detail != "" && hit.ID == builtinDynamic {
		return hit.Detail
	}
	text := builtinName(hit.ID)
	if hit.Detail != "" {
		text += "：" + hit.Detail
	}
	return text
}

func builtinReason(tool string, hit builtinHit) string {
	prefix := "高危终端命令：内置规则「"
	if tool == ruleToolHTTP {
		prefix = "危险请求：内置规则「"
	}
	reason := prefix + builtinName(hit.ID) + "」"
	if hit.Detail != "" {
		reason += "：" + hit.Detail
	}
	return reason
}

// ---- 自定义规则 ----

// ruleMatch 是规则条件（按工具取用）：条件之间为“且”，空条件＝任意。
type ruleMatch struct {
	Methods      []string `json:"methods,omitempty"`
	Host         string   `json:"host,omitempty"`
	Path         string   `json:"path,omitempty"`
	Contains     []string `json:"contains,omitempty"`
	Regex        string   `json:"regex,omitempty"`
	Programs     []string `json:"programs,omitempty"`
	ArgsContains []string `json:"args_contains,omitempty"`
}

// approvalRuleModel 是一条自定义审批规则（webapi_approval_rules，全局表）。
type approvalRuleModel struct {
	bun.BaseModel `bun:"table:webapi_approval_rules,alias:webapi_approval_rule"`

	ID               string `bun:"id,pk"`
	Name             string `bun:"name,notnull"`
	Enabled          bool   `bun:"enabled,notnull"`
	Scope            string `bun:"scope,notnull"`
	ScopeID          string `bun:"scope_id,notnull"`
	Tool             string `bun:"tool,notnull"`
	Action           string `bun:"action,notnull"`
	MatchJSON        string `bun:"match_json,type:text,notnull"`
	Note             string `bun:"note,type:text,notnull"`
	Source           string `bun:"source,notnull"`
	SourceApprovalID string `bun:"source_approval_id,notnull"`
	CreatedAt        string `bun:"created_at,notnull"`
	UpdatedAt        string `bun:"updated_at,notnull"`
}

// approvalBuiltinStateModel：内置规则开关；无行＝按类别默认（硬规则启用、软规则停用）。
type approvalBuiltinStateModel struct {
	bun.BaseModel `bun:"table:webapi_approval_builtin_state,alias:webapi_approval_builtin_state"`

	RuleID    string `bun:"rule_id,pk"`
	Enabled   bool   `bun:"enabled,notnull"`
	UpdatedAt string `bun:"updated_at,notnull"`
}

func newApprovalRuleID() string { return "ar_" + newSessionID() + newSessionID() }

func ruleScopeText(scope string) string {
	switch scope {
	case ruleScopeAsset:
		return "资产"
	case ruleScopeTask:
		return "本任务"
	}
	return "全局"
}

func ruleActionText(action string) string {
	switch action {
	case gateAllow:
		return "放行"
	case gateDeny:
		return "拒绝"
	case gateJudge:
		return "交给模型"
	}
	return "需人工"
}

// compiledRule 是加载后可直接匹配的规则。
type compiledRule struct {
	model    approvalRuleModel
	match    ruleMatch
	regex    *regexp.Regexp
	host     *regexp.Regexp
	hostPort bool
	path     *regexp.Regexp
}

var hostPortPattern = regexp.MustCompile(`:(\d+|\*)$`)

// globRegexp：path 为 true 时 `**` 跨段、`*` 一段内任意字符；否则 `*` 任意字符（host，不分大小写）。整串匹配。
func globRegexp(pattern string, isPath bool) (*regexp.Regexp, error) {
	var out strings.Builder
	if !isPath {
		out.WriteString("(?i)")
	}
	out.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		switch {
		case isPath && strings.HasPrefix(pattern[i:], "**"):
			out.WriteString(".*")
			i++
		case pattern[i] == '*' && isPath:
			out.WriteString("[^/]*")
		case pattern[i] == '*':
			out.WriteString(".*")
		default:
			_, size := utf8.DecodeRuneInString(pattern[i:])
			out.WriteString(regexp.QuoteMeta(pattern[i : i+size]))
			i += size - 1
		}
	}
	out.WriteString("$")
	return regexp.Compile(out.String())
}

func compileRule(model approvalRuleModel) (*compiledRule, error) {
	rule := &compiledRule{model: model}
	if err := json.Unmarshal([]byte(model.MatchJSON), &rule.match); err != nil {
		return nil, fmt.Errorf("规则 %s 条件无法解析: %w", model.ID, err)
	}
	var err error
	if pattern := rule.match.Regex; pattern != "" {
		// 命令的放行规则正则须匹配整个调用文本（隐式 ^…$）；其余为包含匹配（契约 §1.2）。
		if model.Tool == ruleToolCommand && model.Action == gateAllow {
			pattern = `^(?:` + pattern + `)$`
		}
		if rule.regex, err = regexp.Compile(pattern); err != nil {
			return nil, fmt.Errorf("规则 %s 正则非法: %w", model.ID, err)
		}
	}
	if rule.match.Host != "" {
		rule.hostPort = hostPortPattern.MatchString(rule.match.Host)
		if rule.host, err = globRegexp(rule.match.Host, false); err != nil {
			return nil, err
		}
	}
	if rule.match.Path != "" {
		if rule.path, err = globRegexp(rule.match.Path, true); err != nil {
			return nil, err
		}
	}
	return rule, nil
}

func (r *compiledRule) reason() string {
	return "自定义规则「" + r.model.Name + "」（" + ruleScopeText(r.model.Scope) + "）"
}

// gateHTTP 是一次 HTTP 判定的输入（与发送使用同一构造结果）。
type gateHTTP struct {
	method  string
	url     *url.URL
	headers map[string]string
	body    []byte
}

func newGateHTTP(req *http.Request, headers map[string]string, body []byte) *gateHTTP {
	return &gateHTTP{method: strings.ToUpper(req.Method), url: req.URL, headers: headers, body: body}
}

func defaultPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

func (r *compiledRule) matchHTTP(in *gateHTTP) bool {
	m := r.match
	if len(m.Methods) > 0 && !slices.Contains(m.Methods, in.method) {
		return false
	}
	if r.host != nil {
		target := strings.ToLower(in.url.Hostname())
		if r.hostPort {
			target += ":" + defaultPort(in.url)
		}
		if !r.host.MatchString(target) {
			return false
		}
	}
	if r.path != nil {
		decoded := in.url.Path
		if decoded == "" {
			decoded = "/"
		}
		if !r.path.MatchString(decoded) {
			return false
		}
	}
	if len(m.Contains) > 0 {
		query, _ := url.QueryUnescape(in.url.RawQuery)
		haystack := strings.ToLower(in.url.Path + "?" + in.url.RawQuery + "\n" + query + "\n" + string(in.body))
		for _, needle := range m.Contains {
			if !strings.Contains(haystack, strings.ToLower(needle)) {
				return false
			}
		}
	}
	if r.regex != nil && !r.regex.MatchString(in.method+" "+in.url.String()+"\n\n"+string(in.body)) {
		return false
	}
	return true
}

// matchCommand：programs 按调用的实际程序（放行规则只认实际程序；拒绝/人工规则另核对包装链上每个可能的起点，保守）；
// args_contains 全部出现在该调用参数中（子串）；regex 匹配该调用自身的命令文本（cmdInvocation.Text）。
func (r *compiledRule) matchCommand(command string, inv cmdInvocation) bool {
	m := r.match
	if len(m.Programs) > 0 {
		ok := inv.Program != "" && slices.Contains(m.Programs, inv.Program)
		if !ok && r.model.Action != gateAllow {
			for _, candidate := range inv.Candidates {
				if slices.Contains(m.Programs, candidate) {
					ok = true
					break
				}
			}
		}
		if !ok {
			return false
		}
	}
	if len(m.ArgsContains) > 0 {
		haystack := strings.Join(inv.Args, " ")
		if inv.Program == "" {
			haystack = inv.Text
		}
		for _, needle := range m.ArgsContains {
			if !strings.Contains(haystack, needle) {
				return false
			}
		}
	}
	if r.regex != nil {
		// 按该调用自身的文本匹配（放行隐式 ^…$）：放行正则不能连带放行同一行的其它调用。
		text := inv.Text
		if text == "" {
			text = strings.TrimSpace(command)
		}
		if !r.regex.MatchString(text) {
			return false
		}
	}
	return true
}

func (r *compiledRule) matchWrite(filePath string) bool {
	return r.path == nil || r.path.MatchString(filePath)
}

// ---- 判定 ----

// gateStep 是判定路径的一步（试一试与拦截记录展示用）。
type gateStep struct {
	Layer    string `json:"layer"` // scope | user | builtin | level | model | human
	Result   string `json:"result"`
	RuleID   string `json:"rule_id,omitempty"`
	RuleName string `json:"rule_name,omitempty"`
	Text     string `json:"text"`
}

// gateInvocation 是命令中一个调用的判定结果。
type gateInvocation struct {
	Text     string `json:"text"`
	Outcome  string `json:"outcome"`
	RuleName string `json:"rule_name"`
}

// gateDecision 是统一判定结果（契约 §2.3）。WouldBe 非空：自定义放行覆盖了内置/档位，记下本来的结果。
type gateDecision struct {
	Outcome     string
	Source      string
	RuleID      string
	RuleName    string
	Reason      string
	WouldBe     *gateDecision
	Steps       []gateStep
	Invocations []gateInvocation
}

// involvesJudge：结果、“本来会怎样”或某个调用的结果里出现 judge（模型判断未开启时须按 AP1 重判）。
func (d gateDecision) involvesJudge() bool {
	if d.Outcome == gateJudge || d.WouldBe != nil && d.WouldBe.Outcome == gateJudge {
		return true
	}
	for _, inv := range d.Invocations {
		if inv.Outcome == gateJudge {
			return true
		}
	}
	return false
}

// gateRules 是一次判定可见的规则层：任务的审批档位、作用于该任务的启用自定义规则（任务 → 资产 → 全局顺序）、停用的内置规则。
type gateRules struct {
	approval string
	rules    []*compiledRule
	disabled map[string]bool
	// judge：模型判断已开启且连接就绪（AP2）。为 true 时软内置规则命中、all 档位默认与自定义“交给模型”规则得 judge；
	// 否则三者都按需人工（review，与 AP1 一致）。越权对比变体、一键重放、command.before 兜底与发送前复核总是 false。
	judge bool
}

// gateInput 是一次判定的输入：Tool 为 http/command/write。
type gateInput struct {
	Tool    string
	HTTP    *gateHTTP
	Command string
	// Invocations 给出时（command.before 兜底）直接按这些调用判，不再解析 Command。
	Invocations []cmdInvocation
	Path        string
	// NoLevel：不看档位默认（command.before 兜底：整条命令已在 tool.before 按档位判过）。
	NoLevel bool
}

func gateLoadFailed() gateDecision {
	return gateDecision{Outcome: gateReview, Source: gateSourceBuiltin, RuleName: "读取审批规则失败", Reason: gateLoadFailure,
		Steps: []gateStep{{Layer: "user", Result: gateReview, Text: gateLoadFailure}}}
}

// decide 是唯一的规则层判定（webapi_http、bash、write、command.before 兜底、越权对比变体、一键重放、试一试共用）。
func (g *gateRules) decide(in gateInput) gateDecision {
	switch in.Tool {
	case ruleToolHTTP:
		var hits []builtinHit
		if in.HTTP != nil {
			hits = httpBuiltinHits(in.HTTP.method, in.HTTP.url.String(), in.HTTP.headers, in.HTTP.body)
		}
		level := func() (string, string) {
			if in.HTTP != nil && !readOnlyMethods[in.HTTP.method] {
				return levelHTTPWrite, "全部人工审批：非只读方法 " + in.HTTP.method
			}
			return "", ""
		}
		return g.decideOne(ruleToolHTTP, func(r *compiledRule) bool { return in.HTTP != nil && r.matchHTTP(in.HTTP) }, hits, level)
	case ruleToolWrite:
		filePath := in.Path
		if filePath != "" {
			filePath = path.Clean(filePath)
		}
		return g.decideOne(ruleToolWrite, func(r *compiledRule) bool { return r.matchWrite(filePath) }, nil,
			func() (string, string) { return levelWrite, "全部人工审批：文件写入" })
	default:
		invocations := in.Invocations
		if invocations == nil {
			invocations = commandInvocations(in.Command)
		}
		return g.decideCommand(in.Command, invocations, in.NoLevel)
	}
}

// firstHit 取第一条启用的内置命中；模型判断开启时硬规则优先（硬规则仍直接人工，模型不能降级）。
func (g *gateRules) firstHit(hits []builtinHit) (builtinHit, bool) {
	if g.judge {
		for _, hit := range hits {
			if rule, ok := builtinByID(hit.ID); ok && rule.Class == ruleClassHard && !g.disabled[hit.ID] {
				return hit, true
			}
		}
	}
	for _, hit := range hits {
		if !g.disabled[hit.ID] {
			return hit, true
		}
	}
	return builtinHit{}, false
}

// softOutcome：软规则/档位默认/自定义“交给模型”的结果——模型判断开启时 judge，否则需人工。
func (g *gateRules) softOutcome() string {
	if g.judge {
		return gateJudge
	}
	return gateReview
}

func builtinIsSoft(id string) bool {
	rule, ok := builtinByID(id)
	return ok && rule.Class == ruleClassSoft
}

const judgeStepSuffix = "（交给模型判断）"

// decideOne：自定义层（命中取最严格，有命中即为准）→ 内置层 → 档位默认。approval=off 跳过后两层。
func (g *gateRules) decideOne(tool string, matches func(*compiledRule) bool, hits []builtinHit, level func() (string, string)) gateDecision {
	var hit *compiledRule
	for _, rule := range g.rules {
		if rule.model.Tool == tool && matches(rule) && (hit == nil || gateRank(rule.model.Action) > gateRank(hit.model.Action)) {
			hit = rule
		}
	}
	fallback := func() gateDecision {
		if g.approval == ApprovalOff {
			return gateDecision{Outcome: gateAllow, Source: gateSourceNone, Steps: []gateStep{
				{Layer: "builtin", Result: "skipped", Text: "审批档位 off：跳过内置规则与档位默认"},
				{Layer: "level", Result: "skipped", Text: "审批档位 off"}}}
		}
		if found, ok := g.firstHit(hits); ok {
			reason := builtinReason(tool, found)
			outcome, text := gateReview, reason
			if builtinIsSoft(found.ID) && g.judge {
				outcome, text = gateJudge, reason+judgeStepSuffix
			}
			return gateDecision{Outcome: outcome, Source: gateSourceBuiltin, RuleID: found.ID, RuleName: builtinName(found.ID), Reason: reason, Steps: []gateStep{
				{Layer: "builtin", Result: outcome, RuleID: found.ID, RuleName: builtinName(found.ID), Text: text},
				{Layer: "level", Result: "skipped", Text: "内置规则已命中"}}}
		}
		steps := []gateStep{{Layer: "builtin", Result: "none", Text: "无内置规则命中"}}
		if g.approval == ApprovalAll {
			if id, reason := level(); id != "" {
				outcome, text := g.softOutcome(), reason
				if outcome == gateJudge {
					text += judgeStepSuffix
				}
				return gateDecision{Outcome: outcome, Source: gateSourceLevel, RuleID: id, RuleName: levelRules[id].Name, Reason: reason,
					Steps: append(steps, gateStep{Layer: "level", Result: outcome, RuleID: id, RuleName: levelRules[id].Name, Text: text})}
			}
		}
		text := "审批档位 " + g.approval + "：不要求审批"
		if g.approval == ApprovalAll {
			text = "审批档位 all：只读方法不要求审批"
		}
		return gateDecision{Outcome: gateAllow, Source: gateSourceNone, Steps: append(steps, gateStep{Layer: "level", Result: "none", Text: text})}
	}
	if hit == nil {
		decision := fallback()
		decision.Steps = append([]gateStep{{Layer: "user", Result: "none", Text: "无自定义规则命中"}}, decision.Steps...)
		return decision
	}
	reason := hit.reason()
	outcome, actionText := hit.model.Action, ruleActionText(hit.model.Action)
	if outcome == gateJudge && !g.judge {
		// 模型判断关闭或未就绪：“交给模型”按需人工（契约 §8.1）。
		outcome, actionText = gateReview, "交给模型（模型判断未开启，按需人工）"
	}
	decision := gateDecision{Outcome: outcome, Source: gateSourceUser, RuleID: hit.model.ID, RuleName: hit.model.Name, Reason: reason,
		Steps: []gateStep{{Layer: "user", Result: outcome, RuleID: hit.model.ID, RuleName: hit.model.Name, Text: reason + actionText}}}
	skipped := "自定义规则已决定，不再看内置规则与档位"
	if hit.model.Action == gateAllow {
		if would := fallback(); would.Outcome != gateAllow {
			would.Steps = nil
			decision.WouldBe = &would
			skipped = "已被自定义放行覆盖（本来：" + would.Reason + "）"
		}
	}
	decision.Steps = append(decision.Steps, gateStep{Layer: "builtin", Result: "skipped", Text: skipped}, gateStep{Layer: "level", Result: "skipped", Text: skipped})
	return decision
}

// decideCommand：每个调用分别判，整条取最严格（同级取先出现的）；整条为放行而某调用的自定义放行覆盖了内置/档位时，
// 以该调用的结果为准（记录“本来会怎样”）。
func (g *gateRules) decideCommand(command string, invocations []cmdInvocation, noLevel bool) gateDecision {
	level := func() (string, string) { return levelCommand, "全部人工审批：终端命令" }
	if noLevel {
		level = func() (string, string) { return "", "" }
	}
	var final, override *gateDecision
	decisive := 0
	list := make([]gateInvocation, 0, len(invocations))
	for index, inv := range invocations {
		decision := g.decideOne(ruleToolCommand, func(r *compiledRule) bool { return r.matchCommand(command, inv) }, inv.Hits, level)
		list = append(list, gateInvocation{Text: capRunes(inv.Text, approvalSummaryRunes), Outcome: decision.Outcome, RuleName: decision.RuleName})
		if final == nil || gateRank(decision.Outcome) > gateRank(final.Outcome) {
			copied := decision
			final, decisive = &copied, index
		}
		if decision.WouldBe != nil && (override == nil || gateRank(decision.WouldBe.Outcome) > gateRank(override.WouldBe.Outcome)) {
			copied := decision
			override = &copied
		}
	}
	if final.Outcome == gateAllow && override != nil {
		final = override
	} else if len(invocations) > 1 && final.Outcome != gateAllow {
		final.Reason += "（调用：" + capRunes(invocations[decisive].Text, 80) + "）"
	}
	final.Invocations = list
	return *final
}

// ---- 加载 ----

// loadGateRules 读作用于该任务（taskID 可空＝只有全局规则）的启用规则与内置开关；每次判定现读，保存即生效。
func (s *taskStore) loadGateRules(ctx context.Context, taskID, approval string) (*gateRules, error) {
	rows, disabled, _, err := s.loadGateRows(ctx, taskID)
	if err != nil {
		return nil, err
	}
	return newGateRules(approval, rows, disabled)
}

func newGateRules(approval string, rows []approvalRuleModel, disabled []string) (*gateRules, error) {
	rules := &gateRules{approval: approval, disabled: map[string]bool{}}
	for _, id := range disabled {
		rules.disabled[id] = true
	}
	for _, row := range rows {
		compiled, err := compileRule(row)
		if err != nil {
			return nil, err
		}
		rules.rules = append(rules.rules, compiled)
	}
	return rules, nil
}

// gateDecide 读规则层并判定（不产生 judge：越权对比变体、一键重放、command.before 兜底与发送前复核用，judge 按需人工）；
// 读失败按需人工（原因写明，不静默放行）。
func (s *taskStore) gateDecide(ctx context.Context, taskID, approval string, in gateInput) gateDecision {
	rules, err := s.loadGateRules(ctx, taskID, approval)
	if err != nil {
		log.Printf("webapi 审批规则：读取任务 %q 的规则失败，按需人工处理：%v", taskID, err)
		return gateLoadFailed()
	}
	return rules.decide(in)
}

// gateDecideJudge 同 gateDecide，但允许产生 judge（只有 tool.before 的 admitTool 用）：先按“模型判断开启”判，
// 结果为 judge 时才核对 active（模型判断已开启且连接就绪，读配置），未开启则按 AP1 重判（judge → 需人工）。
// 这样未命中软规则/档位/judge 规则的调用不额外读配置。
func (s *taskStore) gateDecideJudge(ctx context.Context, taskID, approval string, in gateInput, active func() bool) gateDecision {
	rules, err := s.loadGateRules(ctx, taskID, approval)
	if err != nil {
		log.Printf("webapi 审批规则：读取任务 %q 的规则失败，按需人工处理：%v", taskID, err)
		return gateLoadFailed()
	}
	rules.judge = true
	decision := rules.decide(in)
	if decision.involvesJudge() && !active() {
		rules.judge = false
		decision = rules.decide(in)
	}
	return decision
}

// taskUnattended：计划任务（webapi_schedule_runs.task_id 指向）＝无人值守；验证/复测/子 Agent 会话按会话映射到任务即同样适用。
func (s *taskStore) taskUnattended(ctx context.Context, taskID string) (bool, error) {
	if taskID == "" {
		return false, nil
	}
	return readValue(ctx, s, func(ctx context.Context, db bun.IDB) (bool, error) {
		return db.NewSelect().Table("webapi_schedule_runs").Where("task_id = ?", taskID).Exists(ctx)
	})
}

// ---- 规则校验 ----

// ruleInput 是创建/整份覆盖/试一试草稿的请求体。
type ruleInput struct {
	ID               string          `json:"id,omitempty"` // 仅 draft_rule：按 id 替换同 id 规则
	Name             string          `json:"name"`
	Enabled          *bool           `json:"enabled"`
	Scope            string          `json:"scope"`
	ScopeID          string          `json:"scope_id"`
	Tool             string          `json:"tool"`
	Action           string          `json:"action"`
	Match            json.RawMessage `json:"match"`
	Note             string          `json:"note"`
	Source           string          `json:"source"`
	SourceApprovalID string          `json:"source_approval_id"`
}

var httpMethodPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_-]{0,31}$`)

func cleanList(label string, items []string, transform func(string) string) ([]string, error) {
	if len(items) > ruleListItems {
		return nil, fmt.Errorf("%s 最多 %d 项", label, ruleListItems)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			return nil, fmt.Errorf("%s 不能有空项", label)
		}
		if utf8.RuneCountInString(item) > ruleItemRunes {
			return nil, fmt.Errorf("%s 每项不超过 %d 字", label, ruleItemRunes)
		}
		if transform != nil {
			item = transform(item)
		}
		if !slices.Contains(out, item) {
			out = append(out, item)
		}
	}
	return out, nil
}

// validateRuleMatch 解析并规范化条件；不属于该工具的条件、未知字段、全空条件都 400。
func validateRuleMatch(tool string, raw json.RawMessage) (ruleMatch, error) {
	var m ruleMatch
	if len(raw) == 0 || string(raw) == "null" {
		return m, errors.New("match 至少需要一个条件")
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&m); err != nil {
		return m, fmt.Errorf("match 不是合法条件对象：%v", err)
	}
	var err error
	allowed := map[string][]string{ruleToolHTTP: {"methods", "host", "path", "contains", "regex"}, ruleToolCommand: {"programs", "args_contains", "regex"}, ruleToolWrite: {"path"}}[tool]
	present := map[string]bool{"methods": len(m.Methods) > 0, "host": strings.TrimSpace(m.Host) != "", "path": strings.TrimSpace(m.Path) != "",
		"contains": len(m.Contains) > 0, "regex": strings.TrimSpace(m.Regex) != "", "programs": len(m.Programs) > 0, "args_contains": len(m.ArgsContains) > 0}
	found := false
	for key, ok := range present {
		if !ok {
			continue
		}
		if !slices.Contains(allowed, key) {
			return m, fmt.Errorf("match.%s 不适用于 %s 规则", key, tool)
		}
		found = true
	}
	if !found {
		return m, errors.New("match 至少需要一个条件")
	}
	if m.Methods, err = cleanList("match.methods", m.Methods, strings.ToUpper); err != nil {
		return m, err
	}
	for _, method := range m.Methods {
		if !httpMethodPattern.MatchString(method) {
			return m, fmt.Errorf("match.methods 含非法方法 %q", method)
		}
	}
	if m.Contains, err = cleanList("match.contains", m.Contains, nil); err != nil {
		return m, err
	}
	if m.ArgsContains, err = cleanList("match.args_contains", m.ArgsContains, nil); err != nil {
		return m, err
	}
	if m.Programs, err = cleanList("match.programs", m.Programs, path.Base); err != nil {
		return m, err
	}
	m.Host, m.Path, m.Regex = strings.TrimSpace(m.Host), strings.TrimSpace(m.Path), strings.TrimSpace(m.Regex)
	for label, value := range map[string]string{"host": m.Host, "path": m.Path} {
		if utf8.RuneCountInString(value) > ruleItemRunes {
			return m, fmt.Errorf("match.%s 不超过 %d 字", label, ruleItemRunes)
		}
	}
	if m.Host != "" && strings.ContainsAny(m.Host, "/ \t") {
		return m, errors.New("match.host 只写主机名（可带 :端口，可用 * 通配），不含 scheme 与路径")
	}
	if m.Path != "" && !strings.HasPrefix(m.Path, "/") && tool == ruleToolHTTP {
		return m, errors.New("match.path 须以 / 开头")
	}
	if m.Regex != "" {
		if len(m.Regex) > ruleRegexBytes {
			return m, fmt.Errorf("match.regex 不超过 %d 字节", ruleRegexBytes)
		}
		if _, err := regexp.Compile(m.Regex); err != nil {
			return m, fmt.Errorf("match.regex 不是合法 RE2 正则：%v", err)
		}
	}
	return m, nil
}

// validateRule 校验请求体并生成规则行（不含 id/时间）；scope_id 须存在。
func (c *Capability) validateRule(ctx context.Context, in ruleInput) (approvalRuleModel, int, error) {
	model := approvalRuleModel{Name: strings.TrimSpace(in.Name), Enabled: in.Enabled == nil || *in.Enabled, Scope: in.Scope, ScopeID: strings.TrimSpace(in.ScopeID),
		Tool: in.Tool, Action: in.Action, Note: strings.TrimSpace(in.Note), Source: in.Source, SourceApprovalID: strings.TrimSpace(in.SourceApprovalID)}
	bad := func(format string, args ...any) (approvalRuleModel, int, error) {
		return model, http.StatusBadRequest, fmt.Errorf(format, args...)
	}
	if model.Name == "" || utf8.RuneCountInString(model.Name) > ruleNameRunes {
		return bad("name 必填且不超过 %d 字", ruleNameRunes)
	}
	if utf8.RuneCountInString(model.Note) > ruleNoteRunes {
		return bad("note 不超过 %d 字", ruleNoteRunes)
	}
	switch model.Tool {
	case ruleToolHTTP, ruleToolCommand, ruleToolWrite:
	default:
		return bad("tool 只能是 http、command 或 write")
	}
	switch model.Action {
	case gateAllow, gateReview, gateDeny, gateJudge:
	default:
		return bad("action 只能是 allow、review、deny 或 judge")
	}
	if model.Source == "" {
		model.Source = ruleSourceManual
	}
	switch model.Source {
	case ruleSourceManual:
		model.SourceApprovalID = ""
	case ruleSourceApproval:
		if validPathID(model.SourceApprovalID) != nil {
			return bad("source=approval 时 source_approval_id 必填")
		}
	default:
		return bad("source 只能是 manual 或 approval")
	}
	match, err := validateRuleMatch(model.Tool, in.Match)
	if err != nil {
		return bad("%s", err.Error())
	}
	raw, _ := json.Marshal(match)
	model.MatchJSON = string(raw)
	switch model.Scope {
	case ruleScopeGlobal:
		if model.ScopeID != "" {
			return bad("scope=global 时 scope_id 须为空")
		}
	case ruleScopeAsset, ruleScopeTask:
		if validPathID(model.ScopeID) != nil {
			return bad("scope=%s 时 scope_id 必填", model.Scope)
		}
		exists := false
		if model.Scope == ruleScopeAsset {
			asset, err := c.store.assetModel(ctx, model.ScopeID)
			if err != nil {
				return model, http.StatusInternalServerError, errors.New("读取资产失败")
			}
			exists = asset != nil
		} else {
			task, err := c.store.Get(ctx, model.ScopeID)
			if err != nil {
				return model, http.StatusInternalServerError, errors.New("读取任务失败")
			}
			exists = task != nil
		}
		if !exists {
			return bad("scope_id 指向的%s不存在", ruleScopeText(model.Scope))
		}
	default:
		return bad("scope 只能是 global、asset 或 task")
	}
	if _, err := compileRule(model); err != nil {
		return bad("%s", err.Error())
	}
	return model, 0, nil
}
