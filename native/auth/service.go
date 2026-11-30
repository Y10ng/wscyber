package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chainreactors/cyber/pkg/rpc"
	webservice "github.com/chainreactors/cyber/pkg/web/service"

	"wscyber/native/pgschema"
)

// Service 是正式认证组件（native/TENANCY.md §6），实现 overlay 的 webservice.RequestAuthenticator：
//   - 浏览器：用户名口令登录 → 会话 cookie（库存 sha256(token)）；绝对 7 天、空闲 12 小时、续期节流 5 分钟；
//   - 脚本/节点：bearer 访问密钥 → system(X-WSCyber-Tenant 或 "")；浏览器不再接受访问密钥登录；
//   - 路径策略（§7.1 “仅管理员”）、在线连接登记与踢线（登出、改口令、停用、切换租户、归档、过期）；
//   - 会话缓存 30s（吊销时显式清除），Connect 拦截器的第二次 Authenticate 命中缓存不查库。
type Service struct {
	store     *Store
	accessKey string
	verifier  PasswordVerifier
	now       func() time.Time
	limiter   *limiter

	mu      sync.Mutex
	cache   map[string]cachedSession // 会话哈希（十六进制）→ 会话
	mustPwd map[string]bool          // 用户 ID → 须先改口令（最近一次解析的会话所得）
	online  map[string]map[uint64]context.CancelFunc
	nextID  uint64
	tenants map[string]tenantCheck // 访问密钥租户头核对缓存

	lookups atomic.Int64 // 会话查库次数（测试观测缓存命中）

	// SweepInterval：在线连接复核周期（CLI 停用/改口令、归档、过期后踢掉已连 WebSocket）；测试可调小。
	SweepInterval time.Duration

	// nodeAuthorizer：OpenSession 节点归属（P6c，TENANCY §13.4；由 webapi 装入，nil＝不限）。
	nodeMu         sync.RWMutex
	nodeAuthorizer func(webservice.Identity, string) bool
}

// SetNodeAuthorizer 装入节点归属检查（webapi 模型节点管理器就绪时调用）。
func (s *Service) SetNodeAuthorizer(allow func(webservice.Identity, string) bool) {
	s.nodeMu.Lock()
	s.nodeAuthorizer = allow
	s.nodeMu.Unlock()
}

// AllowNode 实现 overlay webservice.NodeAuthorizer：Application WS 的 OpenSession 只能开在调用者能用的节点上。
func (s *Service) AllowNode(identity webservice.Identity, nodeID string) bool {
	s.nodeMu.RLock()
	allow := s.nodeAuthorizer
	s.nodeMu.RUnlock()
	return allow == nil || allow(identity, nodeID)
}

var _ webservice.NodeAuthorizer = (*Service)(nil)

// PasswordVerifier 是口令校验扩展点（§6.2）：以后 LDAP/企业微信只替换校验与用户来源，
// 会话/租户/角色逻辑不变。默认实现核对 users.password_hash（argon2id）。
type PasswordVerifier interface {
	Verify(ctx context.Context, user *User, password string) (bool, error)
}

type localVerifier struct{}

func (localVerifier) Verify(ctx context.Context, user *User, password string) (bool, error) {
	return VerifyPassword(ctx, user.PasswordHash, password)
}

// DefaultSweepInterval 是在线连接复核周期（Hub 外的 CLI 停用/改口令、归档、过期后最多这么久断线）；测试可调小。
var DefaultSweepInterval = 15 * time.Second

// 期限（§6.2、§12 Q8；不做配置项）。
const (
	SessionAbsolute = 7 * 24 * time.Hour
	SessionIdle     = 12 * time.Hour
	TouchInterval   = 5 * time.Minute
	CacheTTL        = 30 * time.Second
	tenantCheckTTL  = 10 * time.Second
	cleanupInterval = time.Hour
	tokenBytes      = 32
)

type cachedSession struct {
	row *sessionRow
	at  time.Time
}

type tenantCheck struct {
	msg string
	at  time.Time
}

// session 是 Authenticate 交给 Track 的会话句柄（访问密钥为 nil）。
type session struct {
	hash []byte
	key  string
	row  *sessionRow
}

// NewService 构造认证组件；accessKey 为 Hub 访问密钥（bearer 用）。
func NewService(store *Store, accessKey string) *Service {
	return &Service{store: store, accessKey: accessKey, verifier: localVerifier{}, now: time.Now, limiter: newLimiter(),
		cache: map[string]cachedSession{}, mustPwd: map[string]bool{}, online: map[string]map[uint64]context.CancelFunc{},
		tenants: map[string]tenantCheck{}, SweepInterval: DefaultSweepInterval}
}

// SetClock 替换时钟（测试用）。
func (s *Service) SetClock(now func() time.Time) { s.now = now }

// SetPasswordVerifier 替换口令校验（扩展点）。
func (s *Service) SetPasswordVerifier(v PasswordVerifier) { s.verifier = v }

// Lookups 返回会话查库次数（测试用）。
func (s *Service) Lookups() int64 { return s.lookups.Load() }

// Store 返回数据访问。
func (s *Service) Store() *Store { return s.store }

var _ webservice.RequestAuthenticator = (*Service)(nil)

// Run 运行后台复核（在线连接每 SweepInterval 一次）与过期会话清理（每小时），直到 ctx 结束。
func (s *Service) Run(ctx context.Context) {
	sweep := time.NewTicker(s.SweepInterval)
	defer sweep.Stop()
	cleanup := time.NewTicker(cleanupInterval)
	defer cleanup.Stop()
	s.cleanup(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-sweep.C:
			s.Sweep(ctx)
		case <-cleanup.C:
			s.cleanup(ctx)
		}
	}
}

func (s *Service) cleanup(ctx context.Context) {
	if n, err := s.store.deleteExpired(ctx, s.now()); err != nil && ctx.Err() == nil {
		log.Printf("认证：清理过期登录会话失败：%v", err)
	} else if n > 0 {
		log.Printf("认证：已清理 %d 个过期登录会话", n)
	}
}

// Sweep 复核全部在线连接所属会话与缓存中的会话：仍有长连接的会话视为在用（节流续期空闲期限），
// 已删除/过期/用户停用/租户归档的会话清缓存并踢掉其连接（CLI 在 Hub 外改库时最多一个复核周期后失效、断线）。
func (s *Service) Sweep(ctx context.Context) {
	s.mu.Lock()
	var hashes, onlineHashes [][]byte
	seen := map[string]bool{}
	for key := range s.online {
		if hash, err := hex.DecodeString(key); err == nil {
			hashes, onlineHashes = append(hashes, hash), append(onlineHashes, hash)
			seen[key] = true
		}
	}
	// 缓存中的会话也复核：Hub 外（CLI）停用/改口令后，不必等 30s 缓存过期。
	for key := range s.cache {
		if hash, err := hex.DecodeString(key); err == nil && !seen[key] {
			hashes = append(hashes, hash)
		}
	}
	s.mu.Unlock()
	if len(hashes) == 0 {
		return
	}
	now := s.now()
	if len(onlineHashes) == 0 {
		// 无在线长连接：只复核，不续期。
	} else if err := s.store.touchSessions(ctx, onlineHashes, now, now.Add(SessionIdle), now.Add(-TouchInterval)); err != nil {
		if ctx.Err() == nil {
			log.Printf("认证：在线会话续期失败：%v", err)
		}
		return
	}
	live, err := s.store.liveSessions(ctx, hashes, now)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("认证：复核在线会话失败：%v", err)
		}
		return
	}
	for _, hash := range hashes {
		key := hex.EncodeToString(hash)
		if !live[key] {
			s.revoke(key, 0)
		} else if seen[key] {
			s.invalidate(key) // 在线会话可能刚续期：下次请求重读（空闲期限已推后）
		}
	}
}

// BackfillOwners 是 Hub 启动时的一次性所有者回填（TENANCY §15.7，见 Store.BackfillOwners）。
func (s *Service) BackfillOwners(ctx context.Context) (pgschema.OwnerBackfill, error) {
	return s.store.BackfillOwners(ctx, s.now())
}

// ---- Authenticate / Authorize / Track ----

// Authenticate 只依赖请求头（Connect 拦截器传只含头的请求，URL 为 nil）。
func (s *Service) Authenticate(r *http.Request) (webservice.Identity, webservice.AuthSession, bool) {
	if identity, present, ok := webservice.AccessKeyIdentity(s.accessKey, r); present {
		return identity, nil, ok // 显式 bearer 无效不回落 cookie
	}
	sess, err := s.sessionFromRequest(r)
	if err != nil || sess == nil {
		return webservice.Identity{}, nil, false
	}
	return identityOf(sess.row), sess, true
}

func identityOf(row *sessionRow) webservice.Identity {
	if row.Role == RoleAdmin {
		return webservice.Identity{Role: RoleAdmin, TenantID: row.ActiveTenantID, UserID: row.UserID}
	}
	// 普通用户只能代表自己落库（TENANCY §15.2）。
	return webservice.Identity{Role: RoleUser, TenantID: row.UserTenantID, UserID: row.UserID, OwnerID: row.UserID}
}

func tokenFromCookie(r *http.Request) ([]byte, bool) {
	if r == nil {
		return nil, false
	}
	cookie, err := r.Cookie(webservice.CookieName)
	if err != nil {
		return nil, false
	}
	token, err := base64.RawURLEncoding.DecodeString(cookie.Value)
	if err != nil || len(token) != tokenBytes {
		return nil, false
	}
	sum := sha256.Sum256(token)
	return sum[:], true
}

// sessionFromRequest 解析 cookie 会话（缓存 30s）；无效返回 nil。
func (s *Service) sessionFromRequest(r *http.Request) (*session, error) {
	hash, ok := tokenFromCookie(r)
	if !ok {
		return nil, nil
	}
	key := hex.EncodeToString(hash)
	now := s.now()
	s.mu.Lock()
	cached, hit := s.cache[key]
	s.mu.Unlock()
	row := cached.row
	if !hit || now.Sub(cached.at) >= CacheTTL {
		s.lookups.Add(1)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var err error
		if row, err = s.store.lookupSession(ctx, hash); err != nil {
			return nil, err
		}
		s.mu.Lock()
		if row == nil {
			delete(s.cache, key)
		} else {
			if len(s.cache) > 4096 {
				s.cache = map[string]cachedSession{}
			}
			s.cache[key] = cachedSession{row: row, at: now}
		}
		s.mu.Unlock()
	}
	if row == nil || !sessionValid(row, now) {
		return nil, nil
	}
	s.mu.Lock()
	s.mustPwd[row.UserID] = row.MustChange
	s.mu.Unlock()
	return &session{hash: hash, key: key, row: row}, nil
}

func sessionValid(row *sessionRow, now time.Time) bool {
	if row.Disabled || (row.Role == RoleUser && row.TenantArchived) {
		return false
	}
	return now.Before(row.ExpiresAt) && now.Before(row.IdleExpiresAt)
}

// 仅管理员的 Connect 过程（§7.1：平台默认模型配置写入与探测）。
var adminProcedures = map[string]bool{
	rpc.ConfigServiceUpdateConfigProcedure:    true,
	rpc.ConfigServiceActivateProfileProcedure: true,
	rpc.ConfigServiceTestLLMProcedure:         true,
	rpc.ConfigServiceListModelsProcedure:      true,
	rpc.ConfigServiceTestConnectionProcedure:  true,
}

// 未改口令前仍可用的路径（会话、登出、改口令）。
var passwordChangePaths = map[string]bool{"/api/auth/session": true, "/api/auth/logout": true, "/api/auth/password": true}

// PolicyError 是路径策略拒绝的错误码（响应体 {"error": code}）。
type PolicyError string

func (e PolicyError) Error() string { return string(e) }

// Authorize 是路径策略（§7.1，集中一处）：返回 (0, nil) 放行。
func (s *Service) Authorize(identity webservice.Identity, r *http.Request) (int, error) {
	path := ""
	if r != nil && r.URL != nil {
		path = r.URL.Path
	}
	privileged := identity.Role == RoleAdmin || identity.Role == RoleSystem
	if identity.Role == RoleSystem {
		// 访问密钥：只核对租户头指向的租户存在且未归档。
		if identity.TenantID != "" {
			if msg := s.checkTenant(identity.TenantID); msg != "" {
				return http.StatusBadRequest, errors.New(msg)
			}
		}
		return 0, nil
	}
	// 用户会话：租户只由会话决定（管理员经 POST /api/auth/tenant 切换），请求头不能另选租户。
	if header := strings.TrimSpace(r.Header.Get(webservice.TenantHeader)); header != "" && header != identity.TenantID {
		return http.StatusForbidden, PolicyError("tenant_header_not_allowed")
	}
	switch {
	case path == webservice.NodeWebSocketPath:
		return http.StatusForbidden, PolicyError("forbidden") // 节点 WS 只给访问密钥
	case !privileged && (adminProcedures[path] || path == "/api/auth/agent-token" || strings.HasPrefix(path, "/api/webapi/admin/")):
		return http.StatusForbidden, PolicyError("forbidden")
	}
	if identity.UserID != "" && !passwordChangePaths[path] && (strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/cyber.rpc.")) {
		s.mu.Lock()
		must := s.mustPwd[identity.UserID]
		s.mu.Unlock()
		if must {
			return http.StatusForbidden, PolicyError("password_change_required")
		}
	}
	return 0, nil
}

type requestKey struct{}

type requestSession struct {
	sess *session
	id   uint64
}

// Track 登记在线连接（可取消 ctx，踢线时取消；WS 经上游 AfterFunc 关闭）、挂审计操作者，
// 并按 5 分钟节流续期空闲期限。
func (s *Service) Track(ctx context.Context, handle webservice.AuthSession) (context.Context, func()) {
	sess, _ := handle.(*session)
	if sess == nil {
		return WithActor(ctx, Actor{Kind: ActorKindSystem, Name: ActorNameAccessKey}), nil
	}
	ctx = WithActor(ctx, Actor{Kind: ActorKindUser, UserID: sess.row.UserID, Name: UserActorName(sess.row.DisplayName, sess.row.Username)})
	ctx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	if s.online[sess.key] == nil {
		s.online[sess.key] = map[uint64]context.CancelFunc{}
	}
	s.online[sess.key][id] = cancel
	s.mu.Unlock()
	ctx = context.WithValue(ctx, requestKey{}, requestSession{sess: sess, id: id})
	now := s.now()
	if now.Sub(sess.row.LastSeenAt) > TouchInterval {
		touchCtx, cancelTouch := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		if err := s.store.touchSession(touchCtx, sess.hash, now, now.Add(SessionIdle)); err != nil {
			log.Printf("认证：续期会话失败：%v", err)
		} else {
			s.mu.Lock()
			if cached, ok := s.cache[sess.key]; ok {
				row := *cached.row
				row.LastSeenAt, row.IdleExpiresAt = now, now.Add(SessionIdle)
				s.cache[sess.key] = cachedSession{row: &row, at: cached.at}
			}
			s.mu.Unlock()
		}
		cancelTouch()
	}
	return ctx, func() {
		s.mu.Lock()
		if conns := s.online[sess.key]; conns != nil {
			delete(conns, id)
			if len(conns) == 0 {
				delete(s.online, sess.key)
			}
		}
		s.mu.Unlock()
		cancel()
	}
}

func (s *Service) invalidate(key string) {
	s.mu.Lock()
	delete(s.cache, key)
	s.mu.Unlock()
}

// revoke 清缓存并取消该会话的在线连接（except 为保留的请求登记 ID，0 表示全部）。
func (s *Service) revoke(key string, except uint64) {
	s.mu.Lock()
	delete(s.cache, key)
	var cancels []context.CancelFunc
	for id, cancel := range s.online[key] {
		if id != except {
			cancels = append(cancels, cancel)
			delete(s.online[key], id)
		}
	}
	if len(s.online[key]) == 0 {
		delete(s.online, key)
	}
	s.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (s *Service) revokeHashes(hashes [][]byte) {
	for _, hash := range hashes {
		s.revoke(hex.EncodeToString(hash), 0)
	}
}

// OnlineCount 返回某会话当前登记的在线连接数（测试用）。
func (s *Service) onlineCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, conns := range s.online {
		n += len(conns)
	}
	return n
}

// checkTenant 返回空串表示租户可用；否则错误文本（10 秒缓存）。
func (s *Service) checkTenant(id string) string {
	now := s.now()
	s.mu.Lock()
	cached, ok := s.tenants[id]
	s.mu.Unlock()
	if ok && now.Sub(cached.at) < tenantCheckTTL {
		return cached.msg
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tenant, err := s.store.tenant(ctx, id)
	if err != nil {
		return "读取租户失败" // 不缓存
	}
	msg := ""
	switch {
	case tenant == nil:
		msg = fmt.Sprintf("租户 %q 不存在", strings.TrimSpace(id))
	case tenant.Archived:
		msg = fmt.Sprintf("租户 %q 已归档", strings.TrimSpace(id))
	}
	s.mu.Lock()
	if len(s.tenants) > 256 {
		s.tenants = map[string]tenantCheck{}
	}
	s.tenants[id] = tenantCheck{msg: msg, at: now}
	s.mu.Unlock()
	return msg
}

// ---- 管理操作（P7a 管理接口与测试复用；CLI 在 Hub 外直接改库，由 Sweep 断线） ----

// DisableUser 停用/启用用户（管理接口规则：不能停用自己、不能停用最后一个启用的管理员）；停用时同事务删除其全部会话，
// 提交后清缓存并取消其在线连接（禁用即踢）。
func (s *Service) DisableUser(ctx context.Context, userID string, disabled bool, actor Actor) error {
	_, err := s.AdminUpdateUser(ctx, userID, UserUpdate{Disabled: &disabled}, actor)
	return err
}

// BackfillWorkspaces 是 Hub 启动时的一次性工作区回填（TENANCY §16.1，见 pgschema.BackfillWorkspaces）。
func (s *Service) BackfillWorkspaces(ctx context.Context) (pgschema.WorkspaceBackfill, error) {
	return s.store.BackfillWorkspaces(ctx, s.now())
}

func newToken() ([]byte, string, error) {
	token := make([]byte, tokenBytes)
	if _, err := rand.Read(token); err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(token)
	return sum[:], base64.RawURLEncoding.EncodeToString(token), nil
}

func remoteHost(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
