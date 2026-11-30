// wscyber-hub 提供显式本机 Hub；模型配置管理与固定工具 fixture 分别选择。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/chainreactors/cyber/core/telemetry"
	webext "github.com/chainreactors/cyber/exts/web"
	"github.com/chainreactors/cyber/pkg/web/host"

	"wscyber/native/internal/buildinfo"
	"wscyber/native/pgschema"
	"wscyber/native/webapi"
)

type options struct {
	localHub bool
	listen   string
	keyFile  string
	stateDir string
	uiDir    string
	// PostgreSQL 连接串：database 非零时直接使用（serve 已解析、测试注入）；
	// 否则由 serveLocalHub 按 databaseURLFile > $WSCYBER_DATABASE_URL_FILE > $WSCYBER_DATABASE_URL 读取。
	databaseURLFile string
	database        pgschema.DatabaseURL
	fixtureNode     bool
	modelConfig     bool
	modelNode       bool
	modelEndpoint   string
	modelReport     *modelNodeReport   // 仅收尾诊断，不是节点应用回执。
	fixtureReport   *fixtureNodeReport // 仅收尾验收摘要，不是业务状态。
	// serve 子命令专用：允许非 loopback 监听、密钥文件 0600/0400、无 --ui-dir 时使用嵌入前端。
	serve   bool
	embedUI fs.FS
	// 启动期间由 serveLocalHub 填写，供 ready 事件读取；可为 nil。
	status *hubStatus
	// 节点工具进程隔离（P8）：节点用户为空（且无 $WSCYBER_NODE_USER）＝关闭；工作根默认 <state-dir 父目录>/wscyber-node-work。
	nodeUser     string
	nodeWorkRoot string
}

// hubStatus 只记录启动时实际选用的前端来源、清单哈希与数据库位置，不含 key、口令等私有信息。
type hubStatus struct {
	frontend       string // "ui-dir" | "embed" | ""
	manifestSHA256 string
	database       pgschema.DatabaseURL // ready 事件只取 host/port/database/user
	nodeIsolation  nodeIsolationStatus  // 节点隔离：关闭 / 已启用 / 启用但不可用（P8）
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "wscyber-hub:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, output io.Writer) error {
	// 首参不以 "-" 开头即子命令；否则走原有旗标解析（演示栈、测试、验收分支不变）。
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "serve":
			return runServe(ctx, args[1:], output)
		case "version":
			return runVersion(args[1:], output)
		case "healthcheck":
			return runHealthcheck(ctx, args[1:], output)
		case "user":
			return runUser(ctx, args[1:], output)
		case "tenant":
			return runTenant(ctx, args[1:], output)
		default:
			return fmt.Errorf("未知子命令 %q；可用：serve、version、healthcheck、user、tenant（或旧旗标形式 --local-hub …）", args[0])
		}
	}
	var opts options
	flags := flag.NewFlagSet("wscyber-hub", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.BoolVar(&opts.localHub, "local-hub", false, "显式启用本机 Hub；配合 --model-node 启动正式模型节点")
	flags.BoolVar(&opts.fixtureNode, "fixture-node", false, "仅本机固定工具 fixture；仍须 --local-hub，不接真实模型")
	flags.BoolVar(&opts.modelConfig, "model-config", false, "仅管理原生模型配置；不接执行节点/Provider，与 --fixture-node 互斥")
	flags.BoolVar(&opts.modelNode, "model-node", false, "启动原生正式模型节点；显式 --model-endpoint 时保留本机受控验收分支")
	flags.StringVar(&opts.modelEndpoint, "model-endpoint", "", "模型节点独立允许的 http://127.0.0.1:非零端口/v1；不由保存配置授予")
	flags.StringVar(&opts.listen, "listen", "127.0.0.1:0", "仅允许 loopback IP:port；0 为随机端口")
	flags.StringVar(&opts.keyFile, "access-key-file", "", "0600 普通文件，内含本机专用非空测试 key")
	flags.StringVar(&opts.stateDir, "state-dir", "", "必须是尚不存在的新目录；父目录须已存在")
	flags.StringVar(&opts.uiDir, "ui-dir", "", "可选固定原生UI构建产物目录；不配置仍无前端，key/state必须在其外")
	flags.StringVar(&opts.databaseURLFile, "database-url-file", "", "PostgreSQL 连接串文件（属主私有 0600/0400）；默认 $"+pgschema.EnvDatabaseURLFile+"，或读 $"+pgschema.EnvDatabaseURL+"（读后从环境删除）")
	addNodeIsolationFlags(flags, &opts.nodeUser, &opts.nodeWorkRoot)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			flags.SetOutput(output)
			flags.PrintDefaults()
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("不接受位置参数")
	}
	return runHub(ctx, opts, output, nil)
}

// runHub 启动 Hub 并输出 JSON 行事件 ready → (*-closed) → stopped；extra 为 ready 的附加字段。
func runHub(ctx context.Context, opts options, output io.Writer, extra map[string]any) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	encoder := json.NewEncoder(output)
	var readyErr error
	if opts.fixtureNode && !opts.modelConfig && !opts.modelNode {
		opts.fixtureReport = &fixtureNodeReport{}
	}
	if opts.modelNode && !opts.fixtureNode && !opts.modelConfig {
		opts.modelReport = &modelNodeReport{}
	}
	if opts.status == nil {
		opts.status = &hubStatus{}
	}
	browser := browserPath()
	err := serveLocalHub(ctx, opts, func(addr string) {
		mode := "local-hub"
		if opts.serve {
			mode = "serve"
		}
		// 不输出 key、Cookie 或上游配置；这不是业务事件/状态协议。
		event := map[string]any{
			"event": "ready", "address": addr, "mode": mode,
			"execution_node": false, "fixture_node_configured": opts.fixtureNode, "frontend": opts.status.frontend != "",
			"model_config_management": opts.modelConfig || opts.modelNode, "model_node_configured": opts.modelNode,
			"version": currentBuildInfo(opts.status.manifestSHA256).Version, "browser": browser,
			"database": databaseEvent(opts.status.database), "schema": buildinfo.SchemaVersion,
			"node_isolation": opts.status.nodeIsolation,
			// ready 仅指 Hub 监听；节点就绪必须通过原生握手和实际 API 核验。
		}
		for name, value := range extra {
			event[name] = value
		}
		readyErr = encoder.Encode(event)
		if readyErr != nil {
			cancel()
		}
	})
	if opts.fixtureReport != nil {
		err = errors.Join(err, encoder.Encode(map[string]any{"event": "fixture-closed", "fixture": opts.fixtureReport}))
	}
	if opts.modelReport != nil {
		err = errors.Join(err, encoder.Encode(map[string]any{"event": "model-node-closed", "node": opts.modelReport}))
	}
	if err = errors.Join(err, readyErr); err != nil {
		return err
	}
	return encoder.Encode(map[string]string{"event": "stopped"})
}

// databaseEvent 是 ready 事件里的数据库位置；只含 host/port/database/user，不含口令。
func databaseEvent(u pgschema.DatabaseURL) map[string]any {
	return map[string]any{"host": u.Host(), "port": u.Port(), "database": u.Database(), "user": u.User()}
}

// instanceLockCheckInterval 是单实例锁存活检查周期；测试可调小。
var instanceLockCheckInterval = 30 * time.Second

// errInstanceLockLost 表示运行中单实例锁丢失（PG 重启、连接被终止等）；Hub 正常走停止流程后以非 0 退出。
var errInstanceLockLost = errors.New("PostgreSQL 单实例锁丢失，Hub 已停止")

// errInstanceLockCheckFailed 表示连续检查失败，已无法确认锁仍由本进程持有。
var errInstanceLockCheckFailed = errors.New("PostgreSQL 单实例锁检查连续失败，Hub 已停止")

// instanceLockChecker 让看门狗测试可注入确定的检查结果。
type instanceLockChecker interface {
	Check(context.Context) error
}

// instanceLockCheckTimeout 限制每次检查；超时只计一次失败，不单独判定锁已丢失。
var instanceLockCheckTimeout = 10 * time.Second

// watchInstanceLock 每 interval 检查一次锁；明确丢失时立即调用 lost，其它错误连续
// 三次才停止，成功一次即清零。返回的 stop 取消检查并等待检查协程退出（须在释放锁
// 之前调用，避免与 Release 并发使用锁连接）。
func watchInstanceLock(ctx context.Context, lock instanceLockChecker, interval time.Duration, lost func(error)) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		consecutiveFailures := 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			checkCtx, cancelCheck := context.WithTimeout(ctx, instanceLockCheckTimeout)
			err := lock.Check(checkCtx)
			cancelCheck()
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				consecutiveFailures = 0
				continue
			}
			if errors.Is(err, pgschema.ErrInstanceLockLost) {
				lost(err)
				return
			}
			consecutiveFailures++
			if consecutiveFailures >= 3 {
				lost(fmt.Errorf("单实例锁连续 %d 次检查失败，最后错误: %w", consecutiveFailures, err))
				return
			}
			notice("单实例锁检查失败，稍后重试（连续 %d/3 次）：%v", consecutiveFailures, err)
		}
	}()
	return func() { cancel(); <-done }
}

func serveLocalHub(ctx context.Context, opts options, ready func(string)) (err error) {
	if !opts.localHub {
		return fmt.Errorf("必须显式指定 --local-hub")
	}
	if opts.modelConfig && opts.fixtureNode {
		return fmt.Errorf("--model-config 与 --fixture-node 不可同时启用")
	}
	if err := validateModelNodeOptions(opts); err != nil {
		return err
	}
	addr, err := netip.ParseAddrPort(opts.listen)
	if opts.serve {
		// serve 允许内网/通配地址（反向代理终止 TLS）；仍只接受 IP 字面量，不解析主机名。
		if err != nil || addr.Addr().Zone() != "" {
			return fmt.Errorf("--listen 必须为 IP:port（如 127.0.0.1:8080、0.0.0.0:8080）")
		}
	} else if err != nil || !addr.Addr().IsLoopback() || addr.Addr().Zone() != "" {
		return fmt.Errorf("--listen 必须为明确的 loopback IP:port")
	}
	if strings.TrimSpace(opts.stateDir) == "" {
		return fmt.Errorf("--state-dir 必须指定")
	}
	stateDir, err := filepath.Abs(opts.stateDir)
	if err != nil {
		return err
	}
	database := opts.database
	if database.IsZero() {
		if database, err = loadDatabaseURL(opts.databaseURLFile); err != nil {
			return err
		}
	}
	key, err := readPrivateKey(opts.keyFile, opts.serve)
	if err != nil {
		return err
	}
	// 前端选择：--ui-dir（开发预览）> 嵌入前端（仅 serve）> 无前端。
	var assets *uiAssets
	source := ""
	if opts.uiDir != "" {
		assets, err = openUIAssets(opts.uiDir, opts.keyFile, stateDir)
		if err != nil {
			return fmt.Errorf("加载原生UI资产: %w", err)
		}
		defer assets.Close()
		source = "ui-dir"
	} else if opts.embedUI != nil {
		if assets, err = openEmbeddedUI(opts.embedUI); err != nil {
			return err
		}
		if assets != nil {
			source = "embed"
		}
	}
	manifestSHA := ""
	if assets != nil {
		manifestSHA = assets.manifestSHA256
	}
	if opts.status != nil {
		opts.status.frontend, opts.status.manifestSHA256, opts.status.database = source, manifestSHA, database
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// 数据库先于 state-dir：角色检查 → 单实例锁 → 迁移（pgschema.Start）。同库已有 Hub、
	// 角色不安全或库比本程序新时在此失败，不创建 state-dir。Instance 持有到本函数返回，
	// 晚于 host/webapi 关闭才释放锁（defer 逆序）。
	instance, err := pgschema.Start(ctx, database, func(format string, args ...any) { notice(format, args...) })
	if err != nil {
		return fmt.Errorf("启动 PostgreSQL: %w", err)
	}
	defer func() { err = errors.Join(err, instance.Close()) }()
	var lostMu sync.Mutex
	var lostErr error
	ctx, cancelHub := context.WithCancel(ctx)
	defer cancelHub()
	stopWatch := watchInstanceLock(ctx, instance.Lock(), instanceLockCheckInterval, func(cause error) {
		kind := errInstanceLockCheckFailed
		message := "PostgreSQL 单实例锁检查连续失败（%v）；停止 Hub"
		if errors.Is(cause, pgschema.ErrInstanceLockLost) {
			kind = errInstanceLockLost
			message = "PostgreSQL 单实例锁丢失（%v）；停止 Hub"
		}
		lostMu.Lock()
		lostErr = fmt.Errorf("%w：%v", kind, cause)
		lostMu.Unlock()
		notice(message, cause)
		cancelHub()
	})
	defer func() {
		stopWatch()
		lostMu.Lock()
		defer lostMu.Unlock()
		err = errors.Join(err, lostErr)
	}()
	// 验收模式仍独占新目录；正式模式只重开本入口自己的已有状态，不清空/迁移。
	if opts.modelNode && opts.modelEndpoint == "" {
		if err := os.MkdirAll(stateDir, 0700); err != nil {
			return fmt.Errorf("创建或重开正式 state-dir: %w", err)
		}
		if err := os.Chmod(stateDir, 0700); err != nil {
			return fmt.Errorf("保护正式 state-dir: %w", err)
		}
	} else if err := os.Mkdir(stateDir, 0700); err != nil {
		return fmt.Errorf("创建专属新 state-dir: %w", err)
	}
	config := host.Config{
		Addr: addr.String(),
		// 上游 host.Serve 会向 Logger.Infof 传入 AccessKey。明确使用
		// 原生 io.Discard 日志器，禁止改接控制台/全局 logger。
		Logger: telemetry.NopLogger(),
		Management: webext.Config{
			Product: "wscyber-local-hub",
			// 上游原生存储（P2 overlay 的 PG 版）用此 DSN 自建运行池；上游只校验非空、不打印。
			Database: database.DSN(), AccessKey: key,
			// 默认不构造 Profile、ConfigStore、RuntimeLLM 或 Scans，
			// 不发现/读取宿主配置；UI仅通过原生host.Config.Static挂载。
		},
		Ready: ready,
	}
	// 原生Web业务扩展：保存“两输入+明确授权”任务记录、HTTP Flow证据、候选验证及报告。
	// 与原生存储同库、各自连接池；state-dir 只放凭据密钥、出口 CA 等文件。
	webapiCapability, err := webapi.NewCapability(database, stateDir)
	if err != nil {
		return fmt.Errorf("初始化 webapi 能力: %w", err)
	}
	// 覆盖初始化后、host 接管前的失败路径；Capability.Close 可重复调用。
	defer func() { _ = webapiCapability.Close(context.Background()) }()
	// 节点工具进程隔离（P8）：在任何节点启动前生效；不可用只告警，平台照常工作。
	isolation := setupNodeIsolation(opts.nodeUser, opts.nodeWorkRoot, stateDir)
	if opts.status != nil {
		opts.status.nodeIsolation = isolation.status
	}
	if isolation.status.Enabled && !isolation.status.Available {
		notice("已配置节点用户 %s，但节点隔离不可用：%s；终端与浏览器子进程仍以 Hub 用户运行", isolation.status.User, isolation.status.Reason)
	}
	defer isolation.activate()()
	workRoot := ""
	if isolation.identity != nil {
		workRoot = isolation.status.WorkRoot
		webapiCapability.SetNodeWorkRoot(workRoot)
	}
	config.Management.Capabilities = append(config.Management.Capabilities, webapiCapability)
	// 正式认证组件（native/TENANCY.md §6）：用户会话 + 访问密钥 bearer + 路径策略；在线复核随 Hub 生命周期运行。
	authService := webapiCapability.AuthService(key)
	// 用户内隔离（TENANCY §15.7）：0012 应用时库里已有管理员（升级的预览库）→ 启动时把无主数据回填给最早的管理员，只做一次。
	if backfill, err := authService.BackfillOwners(ctx); err != nil {
		return fmt.Errorf("回填数据所有者: %w", err)
	} else if backfill.Done {
		notice("已把升级前的数据归属首个管理员（%d 张表）", len(backfill.Rows))
	}
	// 个人工作区（TENANCY §16.1）：0013 之前建的管理员补工作区（最早的接手 default，其余新建 ws-<用户名>），幂等。
	if workspaces, err := authService.BackfillWorkspaces(ctx); err != nil {
		return fmt.Errorf("回填管理员个人工作区: %w", err)
	} else if workspaces.Done {
		notice("已为 %d 个管理员补上个人工作区", len(workspaces.Assignments))
	}
	authCtx, stopAuth := context.WithCancel(ctx)
	authDone := make(chan struct{})
	go func() { defer close(authDone); authService.Run(authCtx) }()
	// 晚于 Capability.Close 的 defer 注册 → 先执行：复核协程在连接池关闭前退出。
	defer func() { stopAuth(); <-authDone }()
	config.Extensions = append(config.Extensions, versionExtension(currentBuildInfo(manifestSHA)),
		authenticatorExtension(authService))
	if assets != nil {
		config.Static = assets
		config.Extensions = append(config.Extensions, uiFallbackExtension(assets))
	}
	if opts.modelConfig {
		store := newModelConfigStore(stateDir)
		store.committed = auditModelConfigCommit(webapiCapability)
		webapiCapability.SetResearchModelReader(researchModelReader(store))
		config.Management.ConfigStore = store
		config.Management.ConfigAPI.Sections = store.native.Codec.Sections
		config.Management.RuntimeLLM = store.native.RuntimeLLM
		config.Extensions = append(config.Extensions, modelProbeDenialExtension())
	}
	if opts.modelNode {
		// katana（上游 goflags）在用户配置目录生成默认配置；未设 XDG_CONFIG_HOME 时指到 state-dir 下（见 native/BROWSER.md）。
		if err := webapi.EnsureToolConfigHome(stateDir); err != nil {
			return err
		}
		if opts.modelEndpoint == "" {
			return serveProductModelNode(ctx, config, stateDir, key, opts.modelReport, webapiCapability)
		}
		return serveModelNode(ctx, config, stateDir, key, opts.modelEndpoint, opts.modelReport, webapiCapability)
	}
	if !opts.fixtureNode {
		return host.Serve(ctx, config)
	}
	return serveFixtureNode(ctx, config, stateDir, workRoot, key, opts.fixtureReport)
}

// readPrivateKey 读取访问密钥。旧旗标形式要求恰为 0600；serve（relaxed）另接受 0400
// （systemd LoadCredential）。两者都拒绝符号链接与特殊文件。
func readPrivateKey(path string, relaxed bool) (string, error) {
	if path == "" {
		return "", fmt.Errorf("必须指定 --access-key-file；不允许关闭鉴权")
	}
	raw, err := readPrivateFile(path, relaxed)
	if err != nil {
		if relaxed {
			return "", fmt.Errorf("访问密钥文件%w", err)
		}
		// 旧旗标形式保留原错误文本。
		var fileErr *privateFileError
		errors.As(err, &fileErr)
		switch fileErr.kind {
		case privateFileOpen:
			return "", fmt.Errorf("无法打开私有测试 key 文件")
		case privateFileMode:
			return "", fmt.Errorf("测试 key 必须来自权限为 0600 的普通文件")
		default:
			return "", fmt.Errorf("测试 key 文件不可读或超过 4096 字节")
		}
	}
	key := strings.TrimSpace(string(raw))
	if key == "" || strings.ContainsFunc(key, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return "", fmt.Errorf("测试 key 必须非空且不含内部空白/控制字符")
	}
	return key, nil
}

type privateFileErrorKind int

const (
	privateFileOpen privateFileErrorKind = iota
	privateFileMode
	privateFileSize
)

// privateFileError 只描述失败类别，不含文件内容。
type privateFileError struct {
	kind privateFileErrorKind
	msg  string
}

func (e *privateFileError) Error() string { return e.msg }

// readPrivateFile 读取 ≤4096 字节的私有普通文件：不跟随符号链接、不因 FIFO 等阻塞；
// 权限须恰为 0600，relaxed 时另接受 0400（属主只读，group/other 无任何权限）。
func readPrivateFile(path string, relaxed bool) ([]byte, error) {
	// 本入口面向 Linux。
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, &privateFileError{privateFileOpen, "无法打开（须存在且不是符号链接）"}
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, &privateFileError{privateFileMode, "须为普通文件"}
	}
	if perm := info.Mode().Perm(); perm != 0600 && !(relaxed && perm == 0400) {
		allowed := "0600"
		if relaxed {
			allowed = "0600 或 0400"
		}
		return nil, &privateFileError{privateFileMode, fmt.Sprintf("权限须为 %s（当前 %04o）", allowed, perm)}
	}
	raw, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil || len(raw) > 4096 {
		return nil, &privateFileError{privateFileSize, "不可读或超过 4096 字节"}
	}
	return raw, nil
}
