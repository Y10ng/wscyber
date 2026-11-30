package webapi

import (
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	coretool "github.com/chainreactors/cyber/core/tool"
)

// 终端工具全部经 ProxyHub（PX1b，native/PROXY.md §4）：每个终端进程在注入代理变量的同一时机、同一令牌下
// 再注入 LD_PRELOAD=libproxychains 与本令牌私有的 proxychains 配置，让 nc、bash /dev/tcp、python socket 等
// 不读代理变量的程序也经 ProxyHub（授权检查、记录、上游代理）。配置里 localnet 只排除 ProxyHub 自身端口：
// 读代理变量的程序（curl 等）连 ProxyHub 时直连，不会二次套 CONNECT。
//
// 注入点是 overlay 后的 coretool.EgressEnvironment（native/patches/cyber/core/tool/egress.go）：
// 它对每个代理 URL 回调 toolWrappers.environment，只有本扩展为终端令牌登记过的 URL 才追加变量；
// 浏览器/katana 的令牌、不含令牌的基础地址都返回空。

const egressToolDirName = "egress-tools" // state-dir 下的私有目录（0700），每令牌一个配置文件（0600），令牌释放时删除。

// proxychainsLibraryCandidates 是常见发行版的 libproxychains 安装路径（proxychains-ng 4.x）。
var proxychainsLibraryCandidates = []string{
	"/usr/lib/x86_64-linux-gnu/libproxychains.so.4",
	"/usr/lib/aarch64-linux-gnu/libproxychains.so.4",
	"/usr/lib/libproxychains.so.4",
	"/usr/lib/libproxychains4.so",
	"/usr/lib64/libproxychains4.so",
	"/usr/lib64/proxychains-ng/libproxychains4.so",
	"/usr/local/lib/libproxychains4.so",
	"/usr/local/lib/libproxychains.so.4",
}

// proxychainsLibrary 返回第一个存在的库文件路径，没有返回空串（测试可替换）。
var proxychainsLibrary = func() string {
	for _, path := range proxychainsLibraryCandidates {
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return path
		}
	}
	return ""
}

var proxychainsMissingOnce sync.Once

// warnToolWrapperMissing 在启动时（出口扩展 Load）打一行告警，进程内只打一次。
func warnToolWrapperMissing() {
	proxychainsMissingOnce.Do(func() {
		log.Printf("wscyber: 未找到 libproxychains（proxychains4），终端里不读代理变量的工具（nc、/dev/tcp、原始 socket 等）不会走出口代理，只注入代理变量；安装 proxychains4 后重启 Hub 生效")
	})
}

// ToolWrapperStatus 是 GET /api/webapi/settings/egress 的 tool_wrapper。
type ToolWrapperStatus struct {
	Available bool `json:"available"`
}

func toolWrapperStatus() ToolWrapperStatus {
	return ToolWrapperStatus{Available: proxychainsLibrary() != ""}
}

// toolWrapperRegistry：代理 URL（含令牌）→ 追加变量。全进程一份（overlay 钩子是包级的），键含随机令牌不会冲突。
type toolWrapperRegistry struct {
	mu    sync.RWMutex
	byURL map[string][]string
}

var toolWrappers = &toolWrapperRegistry{byURL: map[string][]string{}}

func init() { coretool.SetEgressEnvironmentExtension(toolWrappers.environment) }

func (r *toolWrapperRegistry) environment(proxyURL string) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	env := r.byURL[proxyURL]
	if len(env) == 0 {
		return nil
	}
	return append([]string(nil), env...)
}

func (r *toolWrapperRegistry) add(proxyURL string, env []string) {
	r.mu.Lock()
	r.byURL[proxyURL] = env
	r.mu.Unlock()
}

func (r *toolWrapperRegistry) remove(proxyURL string) {
	r.mu.Lock()
	delete(r.byURL, proxyURL)
	r.mu.Unlock()
}

// proxychains 超时（毫秒）：连 ProxyHub 是本机；读 CONNECT 应答要等 ProxyHub 连目标（含经上游代理，拨号预算 10s），留足余量。
const (
	proxychainsConnectTimeoutMS = 10000
	proxychainsReadTimeoutMS    = 30000
)

// proxychainsConfig 生成本令牌的配置：ProxyList 只有 ProxyHub（http，用户名＝令牌，与代理 URL 的 userinfo 一致、无口令段）。
func proxychainsConfig(proxyURL string) (string, error) {
	u, err := url.Parse(proxyURL)
	if err != nil || u.User == nil || u.User.Username() == "" {
		return "", fmt.Errorf("代理地址缺少令牌")
	}
	host, port := u.Hostname(), u.Port()
	ip := net.ParseIP(host)
	if ip == nil || ip.To4() == nil || port == "" {
		return "", fmt.Errorf("ProxyHub 地址须为 IPv4:端口")
	}
	token := u.User.Username()
	if strings.ContainsAny(token, " \t\r\n#") {
		return "", fmt.Errorf("令牌含非法字符")
	}
	var b strings.Builder
	b.WriteString("# wscyber 终端出口：本令牌私有，进程结束（令牌释放）时删除。\n")
	b.WriteString("strict_chain\nproxy_dns\nremote_dns_subnet 224\n")
	fmt.Fprintf(&b, "tcp_read_time_out %d\ntcp_connect_time_out %d\n", proxychainsReadTimeoutMS, proxychainsConnectTimeoutMS)
	// 只排除 ProxyHub 自身端口：读代理变量的程序连 ProxyHub 时不再套一层；其它 127.0.0.1 目标照样经 ProxyHub 授权与记录。
	fmt.Fprintf(&b, "localnet %s:%s/255.255.255.255\n", ip.String(), port)
	fmt.Fprintf(&b, "[ProxyList]\nhttp %s %s %s\n", ip.String(), port, token)
	return b.String(), nil
}

// terminalWrapper 为一个终端令牌写配置并登记追加变量；返回释放函数（删除登记与配置文件）。
// 库不存在、目录为空或写失败时返回 nil：该进程只有原有代理变量（不影响执行）。
// shared（节点隔离启用，P8）：目录在节点工作根下、0750+setgid（组＝节点用户组，只读不可写），文件 0640，
// 让以节点用户运行的终端进程能读到本令牌配置；否则目录 0700、文件 0600（与原来一致）。
func terminalWrapper(dir, library, proxyURL string, shared bool) func() {
	if dir == "" || library == "" || proxyURL == "" {
		return nil
	}
	config, err := proxychainsConfig(proxyURL)
	if err != nil {
		return nil
	}
	dirMode, fileMode := os.FileMode(0o700), os.FileMode(0o600)
	if shared {
		dirMode, fileMode = 0o750|os.ModeSetgid, 0o640
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		log.Printf("wscyber: 创建终端出口配置目录失败，本进程只注入代理变量")
		return nil
	}
	_ = os.Chmod(dir, dirMode)
	file, err := os.CreateTemp(dir, "proxychains-*.conf") // CreateTemp 即 0600
	if err != nil {
		log.Printf("wscyber: 写终端出口配置失败，本进程只注入代理变量")
		return nil
	}
	path := file.Name()
	_, writeErr := file.WriteString(config)
	closeErr := file.Close()
	if writeErr == nil && closeErr == nil && shared {
		writeErr = os.Chmod(path, fileMode)
	}
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(path)
		log.Printf("wscyber: 写终端出口配置失败，本进程只注入代理变量")
		return nil
	}
	toolWrappers.add(proxyURL, []string{
		"LD_PRELOAD=" + library,
		"PROXYCHAINS_CONF_FILE=" + path,
		"PROXYCHAINS_QUIET_MODE=1",
	})
	return func() {
		toolWrappers.remove(proxyURL)
		_ = os.Remove(path)
	}
}

func egressToolDir(stateDir string) string { return filepath.Join(stateDir, egressToolDirName) }
