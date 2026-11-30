package webapi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	agenthooks "github.com/chainreactors/cyber/agent/hooks"
	"github.com/chainreactors/cyber/core/egress"
	"github.com/chainreactors/cyber/core/events"
	"github.com/chainreactors/cyber/core/extension"
	corehooks "github.com/chainreactors/cyber/core/hooks"
	"github.com/chainreactors/cyber/core/operation"
	"github.com/chainreactors/cyber/core/telemetry"
	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/tools/headless"
	"github.com/chainreactors/cyber/tools/katana"
	"github.com/chainreactors/cyber/tools/playwright"
	"github.com/go-rod/rod/lib/launcher"
)

// 浏览器与爬虫（M5c）：注册上游 playwright（go-rod）与 katana 命令，但由本项目包装执行，
// 让它们的全部流量经 B2 出口（ProxyHub）并带本次调用的会话归属。契约见 native/BROWSER.md。
//
//   - 不用上游 exts/browser、exts/katana：前者的 Chrome 不设代理（直连），后者把不带令牌的基础
//     代理地址作启动默认值、按调用的令牌只来自终端进程环境（会被记成 terminal）。两者都无法
//     区分工具或给 Chrome 带令牌；包装层只改启动方式与参数，不改上游代码。
//   - Chrome 不接受代理 URL 中的用户名口令：每个浏览器配一个 127.0.0.1 中继（egressRelay），
//     由中继补本次调用的令牌。Chrome 由本包启动（无头、固定参数），上游 playwright 经 CDP 连接；
//     katana 无头/混合模式用 -chrome-ws-url 连同一类实例。
//   - 拒绝模型改变出口或接管浏览器的参数；不自动下载浏览器。

const (
	egressToolBrowser = "browser"
	egressToolKatana  = "katana"
)

// unreachableURL 用于把浏览器内置的 Google 服务地址指向不可达端口（端口 1 无服务）。
const unreachableURL = "http://127.0.0.1:1"

var errBrowserMissing = errors.New("未找到 Chromium 可执行文件：请安装系统 chromium 或设置环境变量 CYBER_BROWSER_PATH 指向 Chrome/Chromium（平台不会自动下载浏览器）")

// chromiumPath 复用上游 tools/headless.Discover（CYBER_BROWSER_PATH → 系统查找，含 /usr/bin/chromium）；
// 找不到时直接报错，不交给 go-rod 的下载回退。
func chromiumPath() (string, error) {
	binary, err := headless.Discover()
	if err != nil {
		return "", fmt.Errorf("%w（%v）", errBrowserMissing, err)
	}
	if binary.Path == "" {
		return "", errBrowserMissing
	}
	return binary.Path, nil
}

// chromiumInstance 是本包启动的一个无头 Chromium，代理固定为中继地址。
// 节点隔离启用时（P8）由本包直接以节点用户启动（cmd/exited/dataDir），否则由 go-rod launcher 启动。
type chromiumInstance struct {
	launcher   *launcher.Launcher
	controlURL string
	cmd        *exec.Cmd
	exited     chan struct{}
	dataDir    string
}

// launchChromium 启动无头 Chromium；isolationRoot 非空（节点隔离已启用）时以节点用户运行、数据目录建在其下。
func launchChromium(proxy, isolationRoot string) (*chromiumInstance, error) {
	path, err := chromiumPath()
	if err != nil {
		return nil, err
	}
	l := launcher.New().Bin(path).Leakless(false).Headless(true).
		// 与上游 playwright 启动参数一致（ignore-certificate-errors 使 MITM 证书可用）。
		Set("disable-gpu").Set("no-sandbox").Set("disable-dev-shm-usage").Set("ignore-certificate-errors").Set("allow-insecure-localhost").
		// 出口：全部经中继；<-loopback> 取消 Chrome 对 localhost/127.0.0.1 的隐式直连。
		Set("proxy-server", proxy).Set("proxy-bypass-list", "<-loopback>").
		// 通用后台服务联网开关；launcher.New 已默认设置，此处显式保留，并非本次降噪的新增效果。
		Set("disable-background-networking").
		// 尽量关闭旁路与后台网络：QUIC、DNS 预取、超链接审计 ping、组件更新、域可靠性上报、WebRTC 非代理 UDP。
		Set("disable-quic").Set("dns-prefetch-disable").Set("no-pings").Set("disable-component-update").
		Set("disable-domain-reliability").Set("force-webrtc-ip-handling-policy", "disable_non_proxied_udp").
		Set("webrtc-ip-handling-policy", "disable_non_proxied_udp").Set("no-default-browser-check").
		// 关闭会主动联系 Google 服务的功能与后台请求（优化提示、翻译、媒体路由、自动填充服务器、网络授时、安全浏览、
		// 字段试验、扩展与组件），并把 Google 账号/搜索/变体服务地址指向不可达的本机端口。仍会出现的少量后台请求
		// 同样经出口按策略放行/拒绝并记录（见 BROWSER.md 已知限制）。
		Set("disable-features", "site-per-process", "TranslateUI", "Translate", "OptimizationHints", "OptimizationHintsFetching",
			"OptimizationGuideModelDownloading", "MediaRouter", "DialMediaRouteProvider", "AutofillServerCommunication",
			"CertificateTransparencyComponentUpdater", "InterestFeedContentSuggestions", "PrivacySandboxSettings4", "HttpsUpgrades",
			"NetworkTimeServiceQuerying", "SafeBrowsing",
			// 搜索引擎预连接：netlog 中 www.google.com 的 is_preconnect=true；禁用后本机测试不再出现。
			"PreconnectToSearch").
		Set("disable-field-trial-config").Set("disable-sync").Set("disable-extensions").Set("disable-default-apps").
		Set("disable-search-engine-choice-screen").Set("safebrowsing-disable-auto-update").Set("no-service-autorun").
		Set("password-store", "basic").Set("google-base-url", unreachableURL).Set("gaia-url", unreachableURL).
		Set("lso-url", unreachableURL).Set("variations-server-url", unreachableURL)
	if isolationRoot != "" {
		return launchNodeChromium(l, path, isolationRoot)
	}
	controlURL, err := l.Launch()
	if err != nil {
		l.Kill()
		return nil, fmt.Errorf("启动 Chromium 失败: %w", err)
	}
	return &chromiumInstance{launcher: l, controlURL: controlURL}, nil
}

// alive 只探测 CDP 端口是否还在（kill-all 或浏览器崩溃后需重启）。
func (c *chromiumInstance) alive() bool {
	u, err := url.Parse(c.controlURL)
	if err != nil {
		return false
	}
	conn, err := net.DialTimeout("tcp", u.Host, time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// launchNodeChromium 以节点用户启动 Chromium（go-rod launcher 无法换身份）：参数取自同一 launcher（与非隔离一致），
// 数据目录为 root 下新建的 2770 目录，环境为终端同款白名单（HOME＝数据目录），从输出解析 DevTools 地址。
func launchNodeChromium(l *launcher.Launcher, path, root string) (*chromiumInstance, error) {
	dataDir, err := os.MkdirTemp(root, "browser-")
	if err != nil {
		return nil, fmt.Errorf("创建浏览器数据目录失败: %w", err)
	}
	if err := os.Chmod(dataDir, 0o770|os.ModeSetgid); err != nil {
		_ = os.RemoveAll(dataDir)
		return nil, fmt.Errorf("设置浏览器数据目录权限失败: %w", err)
	}
	l.UserDataDir(dataDir)
	cmd := exec.Command(path, l.FormatArgs()...)
	cmd.Dir, cmd.Env = dataDir, coretool.ChildEnvironment(dataDir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	parser := launcher.NewURLParser().Context(ctx)
	cmd.Stdout, cmd.Stderr = parser, parser
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	coretool.PrepareNodeCommand(cmd)
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(dataDir)
		return nil, fmt.Errorf("启动 Chromium 失败: %w", err)
	}
	c := &chromiumInstance{cmd: cmd, exited: make(chan struct{}), dataDir: dataDir}
	go func() { _ = cmd.Wait(); close(c.exited) }()
	var debugURL string
	select {
	case debugURL = <-parser.URL:
	case <-c.exited:
		err = parser.Err()
	case <-time.After(30 * time.Second):
		err = errors.New("等待 DevTools 地址超时")
	}
	if err == nil {
		c.controlURL, err = launcher.ResolveURL(debugURL)
	}
	if err != nil {
		c.close()
		return nil, fmt.Errorf("启动 Chromium 失败: %w", err)
	}
	return c, nil
}

func (c *chromiumInstance) close() {
	if c != nil && c.cmd != nil {
		coretool.KillNodeProcessGroup(c.cmd.Process.Pid)
		select {
		case <-c.exited:
		case <-time.After(10 * time.Second):
		}
		_ = os.RemoveAll(c.dataDir)
		return
	}
	if c == nil || c.launcher == nil {
		return
	}
	c.launcher.Kill()
	done := make(chan struct{})
	go func() { c.launcher.Cleanup(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
	}
}

// browserSession 是一个 Agent 会话独享的浏览器：独立 Chromium 进程 + 独立中继 + 独立上游 Command，
// 不同会话之间不共享页面、Cookie 或出口归属。
type browserSession struct {
	sessionID string
	mu        sync.Mutex
	relay     *egressRelay
	chrome    *chromiumInstance
	command   *playwright.Command
}

type browserExtension struct {
	capability *Capability
	workDir    string

	endpoint *egressEndpoint
	katana   *katana.Command
	subs     []*corehooks.Subscription

	mu       sync.Mutex
	sessions map[string]*browserSession
	closed   bool
}

// BrowserExtension 返回模型节点用的浏览器（playwright）与爬虫（katana）扩展；须在
// EgressExtension 之后装配（取其 egress.Endpoint）。workDir 是节点工作区（截图、状态文件等相对路径）。
func (c *Capability) BrowserExtension(workDir string) extension.Extension {
	return &browserExtension{capability: c, workDir: workDir, sessions: map[string]*browserSession{}}
}

// isolationRoot 返回节点隔离启用时的节点工作根（浏览器以节点用户启动、katana 拒绝本机文件参数）；未启用为空串。
func (x *browserExtension) isolationRoot() string {
	if coretool.CurrentNodeIdentity() == nil || x.capability == nil {
		return ""
	}
	return x.capability.NodeWorkRoot()
}

func (x *browserExtension) Load(scope *extension.Scope) error {
	endpoint, err := extension.Use[egress.Endpoint](scope)
	if err != nil {
		return err
	}
	ours, ok := endpoint.(*egressEndpoint)
	if !ok {
		return errors.New("浏览器/爬虫需要 wscyber 全工具出口（EgressExtension）")
	}
	x.endpoint = ours
	logger, err := extension.Use[telemetry.Logger](scope)
	if err != nil {
		return err
	}
	stream, err := extension.Use[*events.Stream](scope)
	if err != nil {
		return err
	}
	registry, err := extension.Use[*corehooks.Registry](scope)
	if err != nil {
		return err
	}
	// 启动默认代理用不带令牌的基础地址：只有本包注入的调用令牌才能出网。
	x.katana = katana.New().WithLogger(logger).WithProxy(ours.ProxyURL()).WithEvents(stream)
	x.katana.SetWorkDir(x.workDir)
	usage := playwright.New(x.workDir)
	if err := extension.Add(scope,
		coretool.Command{Name: "playwright", Usage: usage.Usage(), DescriptionPath: "cyber://skills/runtime/playwright.md", Run: x.runPlaywright},
		coretool.Command{Name: "katana", Usage: katana.Usage(), Run: x.runKatana},
	); err != nil {
		return err
	}
	x.subs = append(x.subs, agenthooks.SessionEnd.On(registry, "wscyber-browser-session-end", func(_ context.Context, event agenthooks.SessionEvent) (struct{}, error) {
		x.dispose(event.SessionID)
		return struct{}{}, nil
	}))
	return nil
}

func (x *browserExtension) Close(ctx context.Context) error {
	x.mu.Lock()
	x.closed = true
	ids := make([]string, 0, len(x.sessions))
	for id := range x.sessions {
		ids = append(ids, id)
	}
	x.mu.Unlock()
	for _, id := range ids {
		x.dispose(id)
	}
	var err error
	for _, sub := range x.subs {
		err = errors.Join(err, sub.Close(ctx))
	}
	return err
}

func (x *browserExtension) session(sessionID string) (*browserSession, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.closed {
		return nil, coretool.ErrUnavailable
	}
	if s := x.sessions[sessionID]; s != nil {
		return s, nil
	}
	relay, err := newEgressRelay(x.endpoint.ProxyURL(), func(req *http.Request) {
		x.endpoint.denyUnrouted(sessionID, egressToolBrowser, req, "浏览器后台请求：当前没有进行中的 playwright 调用，中继未发送")
	})
	if err != nil {
		return nil, err
	}
	s := &browserSession{sessionID: sessionID, relay: relay}
	x.sessions[sessionID] = s
	return s, nil
}

func (x *browserExtension) dispose(sessionID string) {
	x.mu.Lock()
	s := x.sessions[sessionID]
	delete(x.sessions, sessionID)
	x.mu.Unlock()
	if s == nil {
		return
	}
	s.mu.Lock()
	s.stopBrowser()
	s.mu.Unlock()
	s.relay.Close()
}

// stopBrowser 关闭上游 Command（页面与 CDP 连接）并结束本包启动的 Chromium；调用方持 s.mu。
func (s *browserSession) stopBrowser() {
	if s.command != nil {
		done := make(chan struct{})
		command := s.command
		go func() { command.Close(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
		}
		s.command = nil
	}
	s.chrome.close()
	s.chrome = nil
}

// ensure 返回可用的上游 Command；浏览器未启动或已退出（kill-all、崩溃）时重新启动。
func (s *browserSession) ensure(workDir, isolationRoot string) (*playwright.Command, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.command != nil && s.chrome != nil && s.chrome.alive() {
		return s.command, nil
	}
	s.stopBrowser()
	chrome, err := launchChromium(s.relay.URL(), isolationRoot)
	if err != nil {
		return nil, fmt.Errorf("playwright: %w", err)
	}
	command := playwright.New(workDir)
	command.SetBrowserMode(false, chrome.controlURL)
	s.chrome, s.command = chrome, command
	return command, nil
}

// playwrightDenied 拒绝改变出口或接管浏览器的参数；返回空串表示允许。
func playwrightDenied(args []string) string {
	for i, arg := range args {
		name, _, _ := strings.Cut(arg, "=")
		switch name {
		case "--proxy-server", "--proxy-bypass":
			return "不允许自定义浏览器代理（" + name + "）：浏览器流量固定经平台出口"
		case "--cdp", "--cdp-url":
			return "不允许连接外部浏览器（" + name + "）"
		case "--headed":
			return "浏览器只以无头模式运行，不允许 --headed"
		}
		if arg == "attach" && playwrightSubcommandIndex(args) == i {
			return "不允许 attach 外部浏览器"
		}
	}
	// 打开地址的子命令（<url|session> 等位置参数）只接受 http/https：file:、data:、chrome: 等会让浏览器读本机内容。
	if index := playwrightSubcommandIndex(args); index >= 0 && playwrightNavigation[args[index]] {
		for _, arg := range args[index+1:] {
			if strings.HasPrefix(arg, "-") {
				continue
			}
			// xpath:<表达式> 是选择器语法，不是地址。
			if scheme := deniedURLScheme(arg); scheme != "" && scheme != "xpath" {
				return "浏览器只允许访问 http/https 地址，不允许 " + scheme + ": 地址"
			}
		}
	}
	return ""
}

// playwrightFileFlags 是 playwright 参数里以文件路径为值、由 Hub 进程读写的选项。
var playwrightFileFlags = map[string]bool{"--output": true, "--save-storage": true, "--save-har": true, "--load-storage": true}

// playwrightFileArgs 返回 playwright 参数会读写的本机文件路径：上述选项的值，以及 state-save/state-load 的最后一个位置参数。
func playwrightFileArgs(args []string) []string {
	var paths []string
	for i := 0; i < len(args); i++ {
		name, value, hasValue := strings.Cut(args[i], "=")
		if !playwrightFileFlags[name] {
			continue
		}
		if !hasValue {
			if i+1 >= len(args) {
				continue
			}
			i++
			value = args[i]
		}
		paths = append(paths, value)
	}
	if index := playwrightSubcommandIndex(args); index >= 0 && index < len(args) {
		if sub := args[index]; sub == "state-save" || sub == "state-load" {
			if last := args[len(args)-1]; len(args)-1 != index && last != "" {
				paths = append(paths, last)
			}
		}
	}
	return paths
}

// playwrightPathDenied 在节点隔离启用时限制 playwright 的文件路径：解析符号链接后必须仍在会话工作目录内，
// 否则返回拒绝原因。playwright 由 Hub 进程（Hub 用户）读写文件，不限制就能覆盖平台密钥或读到本机文件。
func playwrightPathDenied(path, dir string) string {
	path = strings.TrimSpace(path)
	if path == "" || dir == "" {
		return ""
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	target := path
	if !filepath.IsAbs(target) {
		target = filepath.Join(root, target)
	}
	target = filepath.Clean(target)
	inside := func(candidate string) bool {
		rel, err := filepath.Rel(root, candidate)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	if !inside(target) {
		return "节点隔离已启用，浏览器只读写本次会话工作目录内的文件（" + path + "）"
	}
	if parent, err := filepath.EvalSymlinks(filepath.Dir(target)); err == nil && !inside(filepath.Join(parent, filepath.Base(target))) {
		return "节点隔离已启用，浏览器只读写本次会话工作目录内的文件（" + path + " 的符号链接指向目录外）"
	}
	if resolved, err := filepath.EvalSymlinks(target); err == nil && !inside(resolved) {
		return "节点隔离已启用，浏览器只读写本次会话工作目录内的文件（" + path + " 的符号链接指向目录外）"
	}
	return ""
}

// playwrightNavigation 是按位置参数打开地址的 playwright 子命令。
var playwrightNavigation = map[string]bool{"goto": true, "content": true, "evaluate": true, "screenshot": true, "network": true, "pdf": true, "open": true}

// localURLSchemes 是浏览器内可读本机内容或执行脚本的 scheme：无论冒号后是什么都按地址处理。
var localURLSchemes = map[string]bool{
	"file": true, "data": true, "javascript": true, "vbscript": true, "about": true, "view-source": true, "blob": true, "filesystem": true,
	"chrome": true, "chrome-extension": true, "chrome-untrusted": true, "chrome-search": true, "chrome-devtools": true, "devtools": true,
}

// deniedURLScheme 返回参数里 http/https 以外的 URL scheme（小写）；不是 URL 形式（无 scheme，或 host:端口）返回空串。
func deniedURLScheme(value string) string {
	value = strings.TrimSpace(value)
	colon := strings.IndexByte(value, ':')
	if colon <= 0 {
		return ""
	}
	scheme := strings.ToLower(value[:colon])
	for i, r := range scheme {
		letter := r >= 'a' && r <= 'z'
		if !letter && (i == 0 || !(r >= '0' && r <= '9' || r == '+' || r == '-' || r == '.')) {
			return ""
		}
	}
	if scheme == "http" || scheme == "https" {
		return ""
	}
	if !localURLSchemes[scheme] {
		// host:端口（如 a.example.test:8080/x）不是 scheme；katana 会自动补 http(s)://。
		rest := value[colon+1:]
		digits := 0
		for digits < len(rest) && rest[digits] >= '0' && rest[digits] <= '9' {
			digits++
		}
		if digits > 0 && (digits == len(rest) || strings.ContainsRune("/?#", rune(rest[digits]))) {
			return ""
		}
	}
	return scheme
}

// playwrightSubcommandIndex 跳过全局 -s 参数，返回子命令位置（-1 表示无）。
func playwrightSubcommandIndex(args []string) int {
	for i := 0; i < len(args); i++ {
		if args[i] == "-s" {
			i++
			continue
		}
		if strings.HasPrefix(args[i], "-s=") {
			continue
		}
		return i
	}
	return -1
}

func (x *browserExtension) runPlaywright(ctx context.Context, execution *coretool.Execution) (any, error) {
	if reason := playwrightDenied(execution.Args); reason != "" {
		return nil, fmt.Errorf("playwright: %s（wscyber 出口策略）", reason)
	}
	// 节点隔离启用时，playwright 由 Hub 用户读写文件；路径越出会话工作目录（含符号链接）即拒绝。
	if x.isolationRoot() != "" {
		dir := execution.Dir
		if dir == "" {
			dir = x.workDir
		}
		for _, path := range playwrightFileArgs(execution.Args) {
			if reason := playwrightPathDenied(path, dir); reason != "" {
				return nil, fmt.Errorf("playwright: %s", reason)
			}
		}
	}
	if _, err := chromiumPath(); err != nil {
		return nil, fmt.Errorf("playwright: %w", err)
	}
	inv := operation.InvocationFromContext(ctx)
	s, err := x.session(inv.SessionID)
	if err != nil {
		return nil, err
	}
	// 先激活本次调用的令牌再启动/使用浏览器：启动期间的请求也归属本次调用。
	proxyURL, _, release := x.endpoint.egressFor(ctx, egressToolBrowser)
	deactivate := s.relay.activate(proxyURL)
	defer func() {
		deactivate() // 关闭本次调用的隧道与在途转发
		release()    // 上游等在途 flow 写完后失效令牌
	}()
	command, err := s.ensure(x.workDir, x.isolationRoot())
	if err != nil {
		return nil, err
	}
	result, err := command.Run(ctx, execution)
	if index := playwrightSubcommandIndex(execution.Args); index >= 0 && execution.Args[index] == "kill-all" {
		s.mu.Lock()
		s.stopBrowser()
		s.mu.Unlock()
	}
	return result, err
}

// katanaFlag 把 katana 参数规范为不带前导短横线的名字与（可选）值。
func katanaFlag(arg string) (string, string, bool) {
	if !strings.HasPrefix(arg, "-") || arg == "-" {
		return "", "", false
	}
	name, value, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
	return name, value, true
}

var katanaDeniedFlags = map[string]string{
	"proxy":         "不允许自定义代理：爬虫流量固定经平台出口",
	"chrome-ws-url": "不允许连接外部浏览器", "cwu": "不允许连接外部浏览器",
	"system-chrome-path": "不允许指定浏览器程序", "scp": "不允许指定浏览器程序",
	"show-browser": "爬虫浏览器只以无头模式运行", "sb": "爬虫浏览器只以无头模式运行",
	"headless-options": "不允许追加浏览器启动参数", "ho": "不允许追加浏览器启动参数",
	"kb-validate-secrets": "不允许向第三方服务验证密钥（其出站未核实经平台出口）",
}

// katanaPlan 检查参数：返回拒绝原因，以及是否需要浏览器（-headless/-hybrid）。
func katanaPlan(args []string) (string, bool) {
	browser := false
	for i, arg := range args {
		name, value, ok := katanaFlag(arg)
		if !ok {
			continue
		}
		if reason, denied := katanaDeniedFlags[name]; denied {
			return reason + "（-" + name + "）", false
		}
		if name == "u" || name == "list" {
			// 起始地址只接受 http/https（或不带 scheme 的主机，katana 自动补）；file:、data: 等明确拒绝。
			if !strings.Contains(arg, "=") && i+1 < len(args) {
				value = args[i+1]
			}
			for _, item := range strings.Split(value, ",") {
				if scheme := deniedURLScheme(item); scheme != "" {
					return "爬虫只允许 http/https 起始地址，不允许 " + scheme + ": 地址（-" + name + "）", false
				}
			}
		}
		switch name {
		case "headless", "hl", "hybrid", "hh":
			if value != "false" {
				browser = true
			}
		}
	}
	return "", browser
}

func (x *browserExtension) runKatana(ctx context.Context, execution *coretool.Execution) (any, error) {
	reason, needsBrowser := katanaPlan(execution.Args)
	if reason != "" {
		return nil, fmt.Errorf("katana: %s（wscyber 出口策略）", reason)
	}
	if x.isolationRoot() != "" {
		if reason := katanaLocalFileDenied(execution.Args, x.workDir); reason != "" {
			return nil, fmt.Errorf("katana: %s（wscyber 节点隔离）", reason)
		}
	}
	if needsBrowser {
		if _, err := chromiumPath(); err != nil {
			return nil, fmt.Errorf("katana: %w", err)
		}
	}
	inv := operation.InvocationFromContext(ctx)
	proxyURL, caPath, release := x.endpoint.egressFor(ctx, egressToolKatana)
	defer release()
	// 显式参数优先于 katana（goflags）配置文件：出口与浏览器相关项一律由平台给值，配置文件改不了。
	args := append([]string(nil), execution.Args...)
	args = append(args, "-proxy="+proxyURL, "-show-browser=false", "-kb-validate-secrets=false")
	if needsBrowser {
		relay, err := newEgressRelay(x.endpoint.ProxyURL(), func(req *http.Request) {
			x.endpoint.denyUnrouted(inv.SessionID, egressToolKatana, req, "katana 浏览器在调用结束后的请求，中继未发送")
		})
		if err != nil {
			return nil, err
		}
		deactivate := relay.activate(proxyURL)
		chrome, err := launchChromium(relay.URL(), x.isolationRoot())
		if err != nil {
			deactivate()
			relay.Close()
			return nil, fmt.Errorf("katana: %w", err)
		}
		defer func() {
			deactivate()
			chrome.close()
			relay.Close()
		}()
		args = append(args, "-chrome-ws-url="+chrome.controlURL)
	} else {
		args = append(args, "-headless=false", "-hybrid=false", "-chrome-ws-url=")
	}
	execution.Args = args
	execution.Env = append(withoutProxyEnv(execution.Env), coretool.EgressEnvironment(proxyURL, caPath)...)
	return x.katana.Run(ctx, execution)
}

// katanaFileFlags 是让 katana 写本机文件或目录（或读其配置/续跑文件）的参数。
var katanaFileFlags = map[string]bool{
	"o": true, "output": true, "srd": true, "store-response-dir": true, "cdd": true, "chrome-data-dir": true, "resume": true,
	"fc": true, "form-config": true, "flc": true, "field-config": true, "elog": true, "error-log": true, "config": true,
}

// katanaLocalFileDenied（节点隔离启用时）：katana 在 Hub 进程内以 Hub 用户运行，读写本机文件会绕过节点用户权限
// （如把平台密钥当作 URL/请求头列表读入）。拒绝文件类参数与任何指向已存在本机路径的参数值；返回空串表示允许。
func katanaLocalFileDenied(args []string, workDir string) string {
	for _, arg := range args {
		name, value, isFlag := katanaFlag(arg)
		if isFlag && katanaFileFlags[name] {
			return "节点隔离已启用，katana 在平台进程内运行，不读写本机文件（-" + name + "）；结果直接返回"
		}
		if !isFlag {
			value = arg
		}
		for _, item := range strings.Split(value, ",") {
			item = strings.TrimSpace(item)
			if item == "" || deniedURLScheme(item) != "" || strings.Contains(item, "://") {
				continue
			}
			path := item
			if !filepath.IsAbs(path) && workDir != "" {
				path = filepath.Join(workDir, path)
			}
			if _, err := os.Lstat(path); err == nil {
				return "节点隔离已启用，katana 在平台进程内运行，不读取本机文件（" + item + "）；请直接给出 URL、请求头等参数值"
			}
		}
	}
	return ""
}

// withoutProxyEnv 去掉终端进程注入的代理/CA 变量与 proxychains 包装（那是 terminal 的令牌），换成本次 katana 调用的。
func withoutProxyEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, item := range env {
		key, _, _ := strings.Cut(item, "=")
		switch strings.ToUpper(key) {
		case "ALL_PROXY", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "CURL_CA_BUNDLE", "SSL_CERT_FILE", "NODE_EXTRA_CA_CERTS", "REQUESTS_CA_BUNDLE", "GIT_SSL_CAINFO",
			"LD_PRELOAD", "PROXYCHAINS_CONF_FILE", "PROXYCHAINS_QUIET_MODE": // 终端令牌的 proxychains 包装（egress_wrapper.go）
			continue
		}
		out = append(out, item)
	}
	return out
}

// ensureToolConfigHome：katana 依赖的 goflags 会在用户配置目录（$XDG_CONFIG_HOME 或 $HOME/.config）下
// 生成默认配置；HOME 不可写时 katana 报错。未设置 XDG_CONFIG_HOME 时由 Hub 指到 state-dir 下。
func EnsureToolConfigHome(stateDir string) error {
	if os.Getenv("XDG_CONFIG_HOME") != "" {
		return nil
	}
	dir := stateDir + "/tool-config"
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Setenv("XDG_CONFIG_HOME", dir)
}

var _ extension.Extension = (*browserExtension)(nil)
