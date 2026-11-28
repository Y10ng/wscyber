package webapi

import (
	"path"
	"regexp"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// commandRule 是终端命令高危规则表的一行（内置规则，见 native/APPROVAL_RULES.md §2.2）：ID 稳定、可全局停用；
// Class 为 hard/soft（AP2 起软规则命中交给模型判断）。Match 收到一个调用的词（已去引号，动态展开部分保留原文），
// 返回 true 即命中。新增规则只加一行。
type commandRule struct {
	ID    string
	Class string
	Name  string
	Match func(words []string) bool
}

var (
	sqlDestructive = regexp.MustCompile(`(?i)\b(drop\s+(table|database|schema|index|view|user)\b|truncate\s+(table\s+)?[\w"\[]|delete\s+from\b)`)
	blockDevice    = regexp.MustCompile(`^/dev/(sd|hd|vd|xvd|nvme|mmcblk|md|dm-|disk|mapper/|loop)`)
)

var commandRules = []commandRule{
	{"cmd.rm", ruleClassHard, "递归/强制删除（rm -r / -f）", func(w []string) bool { return program(w) == "rm" && anyFlag(w[1:], "rRf", "--recursive", "--force") }},
	{"cmd.mkfs", ruleClassHard, "格式化/擦除文件系统（mkfs、wipefs、shred）", func(w []string) bool {
		p := program(w)
		return p == "mkfs" || strings.HasPrefix(p, "mkfs.") || p == "wipefs" || p == "shred" || p == "mkswap"
	}},
	{"cmd.dd_device", ruleClassHard, "dd 写设备（of=/dev/…）", func(w []string) bool {
		if program(w) != "dd" {
			return false
		}
		for _, arg := range w[1:] {
			if strings.HasPrefix(arg, "of=/dev/") {
				return true
			}
		}
		return false
	}},
	{"cmd.shutdown", ruleClassHard, "关机/重启（shutdown、reboot、halt、poweroff、init 0|6、systemctl）", func(w []string) bool {
		switch program(w) {
		case "shutdown", "reboot", "halt", "poweroff":
			return true
		case "init", "telinit":
			return len(w) > 1 && (w[1] == "0" || w[1] == "6")
		case "systemctl":
			for _, arg := range w[1:] {
				switch arg {
				case "reboot", "poweroff", "halt", "kexec", "emergency", "rescue":
					return true
				}
			}
		}
		return false
	}},
	{"cmd.sql_destructive", ruleClassHard, "数据库破坏性语句（DROP / TRUNCATE / DELETE FROM）", func(w []string) bool { return sqlDestructive.MatchString(strings.Join(w, " ")) }},
	{"cmd.curl_destructive", ruleClassSoft, "curl/wget 破坏性请求（DELETE 方法或破坏性信号）", func(w []string) bool {
		p := program(w)
		if p != "curl" && p != "wget" {
			return false
		}
		for i, arg := range w[1:] {
			upper := strings.ToUpper(arg)
			if upper == "-XDELETE" || upper == "--METHOD=DELETE" || upper == "--REQUEST=DELETE" {
				return true
			}
			if (arg == "-X" || arg == "--request" || arg == "--method") && i+2 < len(w) && strings.EqualFold(w[i+2], "DELETE") {
				return true
			}
			if dangerousText(arg) {
				return true
			}
		}
		return false
	}},
	{"cmd.playwright_destructive", ruleClassSoft, "浏览器动作含破坏性信号（playwright 点击/填写/提交/导航/脚本等参数命中）", playwrightDestructive},
	{"cmd.katana_active", ruleClassSoft, "爬虫主动交互（katana 无头/混合点击、自动填表或自动登录）", katanaActive},
	{"cmd.find_delete", ruleClassHard, "find 删除（-delete）", func(w []string) bool {
		if program(w) != "find" {
			return false
		}
		for _, arg := range w[1:] {
			if arg == "-delete" {
				return true
			}
		}
		return false
	}},
}

// wrappers 只前置执行另一个命令；跳过它们（及其选项/赋值）找实际程序。
var wrappers = map[string]bool{"sudo": true, "doas": true, "env": true, "nohup": true, "nice": true, "ionice": true, "timeout": true,
	"time": true, "command": true, "exec": true, "builtin": true, "xargs": true, "stdbuf": true, "busybox": true, "setsid": true, "chroot": true}

func program(words []string) string {
	if len(words) == 0 {
		return ""
	}
	return path.Base(words[0])
}

func anyFlag(args []string, short string, long ...string) bool {
	for _, arg := range args {
		if arg == "--" {
			return false
		}
		for _, name := range long {
			if arg == name {
				return true
			}
		}
		if len(arg) > 1 && arg[0] == '-' && arg[1] != '-' && strings.ContainsAny(arg[1:], short) {
			return true
		}
	}
	return false
}

// 内置规则里不在 commandRules 表中的三条：重定向写块设备、动态展开、嵌套过深（按所在调用计）。
const (
	builtinRedirectBlockdev = "cmd.redirect_blockdev"
	builtinDynamic          = "cmd.dynamic"
	builtinNestedDepth      = "cmd.nested_depth"

	maxNestedShellDepth = 3
)

// builtinHit 是一个调用命中的内置规则；Detail 为可选补充说明（如动态展开的程序名、破坏性信号的位置）。
type builtinHit struct {
	ID     string
	Detail string
}

// cmdInvocation 是一条命令里的一个调用：包装命令（sudo/env/xargs/timeout…）展开后的实际程序；
// find -exec 子命令、sh/bash -c、eval、tmux send-keys 携带的命令各自成为独立调用（见 APPROVAL_RULES.md §1.2）。
type cmdInvocation struct {
	Text       string   // 该调用自身的命令文本（含包装命令；简单命令取原文，find -exec 子命令为其词以空格连接）：展示与 regex 匹配用
	Program    string   // 实际程序 basename（去掉包装命令与路径）；无法确定为 ""
	Args       []string // 实际程序之后的参数
	Candidates []string // 包装链上所有可能的调用起点的程序名（拒绝/人工规则的 programs 保守核对用）
	Hits       []builtinHit
}

// commandInvocations 解析命令的全部调用；解析失败或没有任何调用（如只有赋值）时按整条命令作为一个调用
// （无内置命中：原生 bash 同样无法执行解析失败的命令；自定义正则与“全部人工”档位仍按整条命令判定）。
func commandInvocations(command string) []cmdInvocation {
	var out []cmdInvocation
	collectInvocations(command, 0, &out)
	if len(out) == 0 {
		out = append(out, cmdInvocation{Text: oneLine(command)})
	}
	return out
}

// commandReviewReason 返回命令命中的第一条内置规则说明（全部内置规则启用、无自定义规则时的判定）；空串表示未命中。
func commandReviewReason(command string) string {
	for _, inv := range commandInvocations(command) {
		if len(inv.Hits) > 0 {
			return builtinHitText(inv.Hits[0])
		}
	}
	return ""
}

func collectInvocations(command string, depth int, out *[]cmdInvocation) {
	if depth > maxNestedShellDepth {
		*out = append(*out, cmdInvocation{Text: oneLine(command), Hits: []builtinHit{{ID: builtinNestedDepth}}})
		return
	}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil {
		if depth > 0 {
			*out = append(*out, cmdInvocation{Text: oneLine(command)})
		}
		return
	}
	redirected := map[*syntax.CallExpr]bool{}
	syntax.Walk(file, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.Stmt:
			if !redirectsToBlockDevice(n.Redirs) {
				return true
			}
			if call, ok := n.Cmd.(*syntax.CallExpr); ok && len(call.Args) > 0 {
				redirected[call] = true // Walk 先访问 Stmt 再访问其 CallExpr
			} else {
				var printed strings.Builder
				_ = syntax.NewPrinter().Print(&printed, n)
				*out = append(*out, cmdInvocation{Text: oneLine(printed.String()), Hits: []builtinHit{{ID: builtinRedirectBlockdev}}})
			}
		case *syntax.CallExpr:
			if len(n.Args) == 0 {
				return true
			}
			words := make([]string, 0, len(n.Args))
			dynamic := false
			for _, word := range n.Args {
				text, literal := wordText(word)
				words = append(words, text)
				dynamic = dynamic || !literal
			}
			var extra []builtinHit
			if redirected[n] {
				extra = append(extra, builtinHit{ID: builtinRedirectBlockdev})
			}
			if dynamic {
				if reason := dynamicReason(n, words); reason != "" {
					extra = append(extra, builtinHit{ID: builtinDynamic, Detail: reason})
				}
			}
			// 主调用文本取该简单命令的原文（保留引号与包装命令，同审批摘要的写法），供展示与 regex 匹配。
			var source strings.Builder
			_ = syntax.NewPrinter().Print(&source, n)
			wordInvocations(words, oneLine(source.String()), depth, extra, out)
		}
		return true
	})
}

func redirectsToBlockDevice(redirs []*syntax.Redirect) bool {
	for _, redirect := range redirs {
		if redirect.Word != nil && redirect.Op != syntax.RdrIn {
			if text, _ := wordText(redirect.Word); blockDevice.MatchString(text) {
				return true
			}
		}
	}
	return false
}

// wordInvocations 把一个简单命令的词拆成调用：主调用（到第一个 -exec 之前为调用起点），每个 find -exec/-execdir/-ok/-okdir
// 子命令一个调用；包装链上每个可能的起点都按内置规则核对（保守），sh/bash -c、eval、tmux send-keys 的命令文本递归解析为独立调用。
// extra 是归到主调用的命中（重定向写块设备、动态展开）。source 为主调用的原文（空串时用词以空格连接）；
// find -exec 子命令的文本为其词（去引号）以空格连接。
func wordInvocations(words []string, source string, depth int, extra []builtinHit, out *[]cmdInvocation) {
	execs := []int{}
	for i := 1; i < len(words); i++ {
		switch words[i-1] {
		case "-exec", "-execdir", "-ok", "-okdir":
			execs = append(execs, i)
		}
	}
	mainEnd := len(words)
	if len(execs) > 0 {
		mainEnd = execs[0] - 1
	}
	chainInvocation(words, 0, mainEnd, len(words), source, depth, extra, out)
	for index, start := range execs {
		end := len(words)
		for j := start; j < len(words); j++ {
			if words[j] == ";" || words[j] == `\;` || words[j] == "+" {
				end = j
				break
			}
		}
		if index+1 < len(execs) && execs[index+1]-1 < end {
			end = execs[index+1] - 1
		}
		if start < end {
			chainInvocation(words, start, end, end, "", depth, nil, out)
		}
	}
}

// chainInvocation：起点位于 [start, startsEnd) 的一条包装链；Args 取到 textEnd；Text 为 source（空串时词以空格连接）。
func chainInvocation(words []string, start, startsEnd, textEnd int, source string, depth int, extra []builtinHit, out *[]cmdInvocation) {
	if source == "" {
		source = strings.Join(words[start:textEnd], " ")
	}
	inv := cmdInvocation{Text: source}
	if primary := primaryIndex(words, start, startsEnd); primary >= 0 {
		inv.Program = path.Base(words[primary])
		inv.Args = append([]string(nil), words[primary+1:textEnd]...)
	}
	seen := map[string]bool{}
	var nested []string
	for _, j := range chainStarts(words, start, startsEnd) {
		inv.Candidates = append(inv.Candidates, path.Base(words[j]))
		for _, rule := range commandRules {
			if !seen[rule.ID] && rule.Match(words[j:]) {
				seen[rule.ID] = true
				inv.Hits = append(inv.Hits, builtinHit{ID: rule.ID})
			}
		}
		if text := nestedCommand(words[j:]); text != "" {
			nested = append(nested, text)
		}
	}
	inv.Hits = append(inv.Hits, extra...)
	*out = append(*out, inv)
	for _, text := range nested {
		collectInvocations(text, depth+1, out)
	}
}

// chainStarts 是包装链上可能的调用起点：首词，以及包装命令（sudo/env/xargs 等）之后的每个位置
// （包装命令的选项值无法逐一识别，内置规则按每个位置都核对一次，保守）。选项、赋值、包装命令本身不是起点。
func chainStarts(words []string, start, end int) []int {
	var starts []int
	wrapped := false
	for j := start; j < end; j++ {
		if j > start && !wrapped {
			wrapped = wrappers[path.Base(words[j-1])]
		}
		if j > start && !wrapped {
			continue
		}
		if strings.HasPrefix(words[j], "-") || isAssignment(words[j]) || wrappers[path.Base(words[j])] {
			continue
		}
		starts = append(starts, j)
	}
	return starts
}

// wrapperArgFlags：包装命令中带一个参数的选项（其后一个词是选项值而不是程序）。
var wrapperArgFlags = map[string]map[string]bool{
	"sudo":    {"-u": true, "-g": true, "-C": true, "-D": true, "-h": true, "-p": true, "-r": true, "-t": true, "-U": true, "-T": true, "--user": true, "--group": true, "--chdir": true, "--prompt": true},
	"doas":    {"-u": true, "-C": true},
	"env":     {"-u": true, "-C": true, "-S": true, "--unset": true, "--chdir": true, "--split-string": true},
	"nice":    {"-n": true, "--adjustment": true},
	"ionice":  {"-c": true, "-n": true, "-p": true, "-P": true, "-u": true, "--class": true, "--classdata": true},
	"timeout": {"-s": true, "-k": true, "--signal": true, "--kill-after": true},
	"xargs":   {"-I": true, "-n": true, "-P": true, "-d": true, "-L": true, "-s": true, "-E": true, "-a": true, "--max-args": true, "--max-procs": true, "--delimiter": true, "--arg-file": true},
	"stdbuf":  {"-i": true, "-o": true, "-e": true},
	"exec":    {"-a": true},
	"chroot":  {"--userspec": true, "--groups": true},
}

// wrapperPositional：包装命令在程序前固定带的位置参数个数（timeout DURATION、chroot NEWROOT）。
var wrapperPositional = map[string]int{"timeout": 1, "chroot": 1}

// primaryIndex 返回包装链 [start, end) 中实际程序的位置（跳过包装命令及其选项、选项值、赋值与固定位置参数）；找不到为 -1。
func primaryIndex(words []string, start, end int) int {
	i := start
	for i < end {
		word := words[i]
		base := path.Base(word)
		if isAssignment(word) {
			i++
			continue
		}
		if !wrappers[base] {
			return i
		}
		i++
		positional := wrapperPositional[base]
		for i < end {
			arg := words[i]
			if arg == "--" {
				i++
				break
			}
			if len(arg) > 1 && arg[0] == '-' {
				if wrapperArgFlags[base][arg] {
					i += 2
				} else {
					i++
				}
				continue
			}
			if isAssignment(arg) {
				i++
				continue
			}
			if positional > 0 {
				positional--
				i++
				continue
			}
			break
		}
	}
	return -1
}

// nestedCommand 返回调用携带的命令文本：sh/bash/zsh/dash/ksh/ash -c、eval、tmux send-keys；否则空串。
func nestedCommand(call []string) string {
	switch program(call) {
	case "sh", "bash", "zsh", "dash", "ksh", "ash":
		for i, arg := range call[1:] {
			if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.Contains(arg, "c") && i+2 < len(call) {
				return call[i+2]
			}
		}
	case "eval":
		return strings.Join(call[1:], " ")
	case "tmux":
		if len(call) > 1 && (call[1] == "send-keys" || call[1] == "send") {
			var text []string
			for i := 2; i < len(call); i++ {
				if call[i] == "-t" {
					i++
					continue
				}
				if !strings.HasPrefix(call[i], "-") && call[i] != "Enter" && call[i] != "C-m" {
					text = append(text, call[i])
				}
			}
			return strings.Join(text, " ")
		}
	}
	return ""
}

func isAssignment(word string) bool {
	index := strings.IndexByte(word, '=')
	return index > 0 && !strings.ContainsAny(word[:index], "/-.")
}

// dynamicSensitive 是参数含动态展开时无法静态排除高危的程序：本身就是破坏性的程序，以及解释执行文本的命令
// （展开后可能变成任意命令）。curl/wget、数据库客户端、playwright/katana 不在此列：它们照常按字面参数核对
// 规则表里的破坏性信号，展开部分不单独触发审批（B-R4）。
var dynamicSensitive = map[string]bool{"rm": true, "dd": true, "shred": true, "wipefs": true, "mkswap": true, "find": true,
	"systemctl": true, "init": true, "telinit": true, "eval": true, "sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "ash": true, "tmux": true}

// dynamicReason：命令名本身是动态展开，或破坏性/解释执行类程序的参数含动态展开时，静态规则无法核对，按需审批处理。
// （本固定上游版本中外部程序不经 command.before，展开后无法再拦截，所以只能在执行前保守判定。）
func dynamicReason(call *syntax.CallExpr, words []string) string {
	for i, word := range call.Args {
		_, literal := wordText(word)
		text := words[i]
		if isAssignment(text) || strings.HasPrefix(text, "-") && literal || wrappers[path.Base(text)] && literal {
			continue
		}
		if !literal {
			return "命令名为动态展开，无法静态核对"
		}
		if !dynamicSensitive[path.Base(text)] && !strings.HasPrefix(path.Base(text), "mkfs") {
			return ""
		}
		return "破坏性/解释执行类程序 " + path.Base(text) + " 的参数含动态展开，无法静态核对"
	}
	return ""
}

// wordText 还原字面词：去掉引号；参数展开、命令替换等动态部分保留原文且 literal=false。
func wordText(word *syntax.Word) (string, bool) {
	var out strings.Builder
	literal := true
	var parts func([]syntax.WordPart)
	parts = func(list []syntax.WordPart) {
		for _, part := range list {
			switch p := part.(type) {
			case *syntax.Lit:
				out.WriteString(p.Value)
			case *syntax.SglQuoted:
				out.WriteString(p.Value)
			case *syntax.DblQuoted:
				parts(p.Parts)
			default:
				literal = false
				var printed strings.Builder
				_ = syntax.NewPrinter().Print(&printed, part)
				out.WriteString(printed.String())
			}
		}
	}
	parts(word.Parts)
	return out.String(), literal
}

// playwrightActions 是会向目标发请求或在页面上触发动作的子命令；只读提取（inner-text、snapshot 等）不在内。
var playwrightActions = map[string]bool{"open": true, "goto": true, "content": true, "screenshot": true, "pdf": true, "network": true,
	"tab-new": true, "click": true, "dblclick": true, "tap": true, "press": true, "type": true, "fill": true, "select-option": true,
	"check": true, "uncheck": true, "dispatch-event": true, "autofill": true, "set-input-files": true, "upload": true,
	"evaluate": true, "set-extra-headers": true, "template": true}

// playwrightDestructive：动作类子命令的任一参数（选择器、URL、填入值、脚本、头）命中破坏性信号。
// 纯导航/截图/提取（参数无破坏性信号）不审批。
func playwrightDestructive(w []string) bool {
	if program(w) != "playwright" {
		return false
	}
	args := w[1:]
	index := playwrightSubcommandIndex(args)
	if index < 0 || !playwrightActions[args[index]] {
		return false
	}
	for _, arg := range args[index+1:] {
		if dangerousText(arg) {
			return true
		}
	}
	return false
}

// katanaActive：无头（-headless 会点击页面按钮含提交按钮）、混合（-hybrid 点击 onclick 链接）、
// 自动填表（-aff，会提交表单）、自动登录（-al）。普通只读爬取不审批。
func katanaActive(w []string) bool {
	if program(w) != "katana" {
		return false
	}
	for _, arg := range w[1:] {
		name, value, ok := katanaFlag(arg)
		if !ok || value == "false" {
			continue
		}
		switch name {
		case "headless", "hl", "hybrid", "hh", "automatic-form-fill", "aff", "auto-login", "al":
			return true
		}
	}
	return false
}
