package webapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"

	agenthooks "github.com/chainreactors/cyber/agent/hooks"
	"github.com/chainreactors/cyber/core/operation"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uptrace/bun"

	webservice "github.com/chainreactors/cyber/pkg/web/service"
)

// webapi 存储身份（native/TENANCY.md §3.4、§3.6、§3.7）。身份来源，按序：
//   - ctx 有显式身份（HTTP 中间件、后台显式 WithSystem）→ 照用（user 必须带租户）；
//   - 否则 ctx 有节点调用上下文（operation.Invocation.SessionID）→ 按会话推断 system(会话租户)；
//   - 否则报 errNoIdentity（编程错误，日志带调用点），不再回退 default。

const (
	identityRoleAdmin  = "admin"
	identityRoleUser   = "user"
	identityRoleSystem = "system"
	// identityDefaultTenant 是基线种子里的默认租户 ID。
	identityDefaultTenant = "default"
)

// errNoIdentity：存储访问既无显式身份也无可推断的节点调用上下文。
var errNoIdentity = errors.New("webapi 存储：无身份（入口未设置身份）")

// testFallbackIdentity 只由测试设置（生产恒为 nil）：既有单租户测试大量直接以 t.Context()
// 调存储/处理器，P5b 前等价于 system+default。租户测试用 strictIdentity(t) 临时清空它，
// 生产路径漏设身份由真实 Hub（cmd/wscyber-hub 测试、演示环境）暴露。
var testFallbackIdentity *webservice.Identity

// ---- 后台任务身份（TENANCY §5、§15.6） ----

// recordScope 是后台任务处理一条记录（或一个租户的一批记录）时代表的归属：租户必填；
// OwnerID 为对象所有者（P6a2 起由调用方填资产/任务所有者，P5c 恒空）。
type recordScope struct {
	TenantID string
	OwnerID  string
}

// bind 返回以该归属处理记录的 ctx：system(租户) + 所有者；不继承调用方已有身份。
func (r recordScope) bind(ctx context.Context) context.Context {
	return webservice.WithIdentity(ctx, webservice.Identity{Role: identityRoleSystem, TenantID: r.TenantID, OwnerID: r.OwnerID})
}

// tenantScope 是只按租户的归属：处理不新建根表/无主子表行的后台步骤（投递、收尾、启动恢复等）；
// 会新建行的后台步骤用带所有者的 recordScope（计划＝资产所有者、自动验证＝任务所有者，§15.6）。
func tenantScope(ctx context.Context, tenantID string) context.Context {
	return recordScope{TenantID: tenantID}.bind(ctx)
}

// scanCtx 是后台扫描身份 system("")：跨租户只读找出待处理的记录/租户，不用它写业务行。
func scanCtx(ctx context.Context) context.Context { return webservice.WithSystem(ctx, "") }

// workTenants 在 system("") 下找出有待处理行的租户（TENANCY §5“扫描 system("")、逐租户处理”）。
// query 只选出一列 tenant_id（可 UNION 多个来源）；activeOnly 时排除归档租户（后台运行类任务跳过归档租户，
// 启动收尾类任务不排除）。NULL 租户（平台级行）不返回。按租户 ID 排序，结果稳定。
func (s *taskStore) workTenants(ctx context.Context, activeOnly bool, query string, args ...any) ([]string, error) {
	filter := ""
	if activeOnly {
		filter = " WHERE NOT t.archived"
	}
	out := []string{}
	err := s.queryRows(scanCtx(ctx), func(rows *sql.Rows) error {
		var tenant string
		if err := rows.Scan(&tenant); err != nil {
			return err
		}
		out = append(out, tenant)
		return nil
	}, `SELECT t.id FROM tenants AS t WHERE t.id IN (`+query+`)`+strings.Replace(filter, "WHERE", "AND", 1)+` ORDER BY t.id COLLATE "C"`, args...)
	return out, err
}

// activeTenantSet 返回全部未归档租户（system("")）。
func (s *taskStore) activeTenantSet(ctx context.Context) (map[string]bool, error) {
	tenants, err := s.workTenants(ctx, true, `SELECT id AS tenant_id FROM tenants`)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(tenants))
	for _, tenant := range tenants {
		out[tenant] = true
	}
	return out, nil
}

// detachedCtx 把调用上下文的身份固定下来、去掉取消，供请求结束后异步写库（AIA 迟到审计等，TENANCY §4.3）：
// 显式身份照用；节点调用上下文按会话推断；都没有＝system("")（平台级，审计行按任务/资产补租户，都没有为 NULL）。
func (s *taskStore) detachedCtx(ctx context.Context) context.Context {
	ctx = context.WithoutCancel(ctx)
	if _, ok := webservice.IdentityFrom(ctx); ok {
		return ctx
	}
	if sessionID := operation.InvocationFromContext(ctx).SessionID; sessionID != "" {
		return s.withSessionTenant(ctx, sessionID)
	}
	return scanCtx(ctx)
}

// validIdentity 校验并规范化显式身份。
func validIdentity(identity webservice.Identity) (webservice.Identity, error) {
	identity.TenantID = strings.TrimSpace(identity.TenantID)
	identity.UserID = strings.TrimSpace(identity.UserID)
	identity.OwnerID = strings.TrimSpace(identity.OwnerID)
	switch identity.Role {
	case identityRoleAdmin, identityRoleSystem:
	case identityRoleUser:
		if identity.TenantID == "" {
			return webservice.Identity{}, fmt.Errorf("webapi 存储身份：角色 %q 必须带租户", identity.Role)
		}
		// 普通用户只能代表自己落库（TENANCY §15.2）：OwnerID 为空即本人，给了他人即编程错误。
		if identity.OwnerID != "" && identity.OwnerID != identity.UserID {
			return webservice.Identity{}, fmt.Errorf("webapi 存储身份：普通用户不能代表他人落库")
		}
		identity.OwnerID = identity.UserID
	default:
		return webservice.Identity{}, fmt.Errorf("webapi 存储身份：未知角色 %q", identity.Role)
	}
	return identity, nil
}

// identityFor 解析本次访问实际使用的身份（见文件头）。
func (s *taskStore) identityFor(ctx context.Context) (webservice.Identity, error) {
	if identity, ok := webservice.IdentityFrom(ctx); ok {
		return validIdentity(identity)
	}
	if sessionID := operation.InvocationFromContext(ctx).SessionID; sessionID != "" {
		scope, err := s.sessionScope(ctx, sessionID)
		if err != nil {
			return webservice.Identity{}, err
		}
		// 会话尚无记录（见 withSessionTenant）：system("")，按会话 ID 的精确查询查不到即非任务会话。
		// P6a2：所有者＝会话所有者（§15.4），无任务的子表行（普通对话出口记录、审批等）落在会话所有者名下。
		return webservice.Identity{Role: identityRoleSystem, TenantID: scope.TenantID, OwnerID: scope.OwnerID}, nil
	}
	if fallback := testFallbackIdentity; fallback != nil {
		if !calledFromTest() {
			// 测试里由生产 goroutine（处理器/钩子/后台）触发的回退：生产会报 errNoIdentity，记下供核查。
			log.Printf("webapi 测试回退身份（生产无身份）：%s", callerChain())
		}
		return *fallback, nil
	}
	log.Printf("webapi 存储无身份：%s", callerChain())
	return webservice.Identity{}, errNoIdentity
}

// calledFromTest 判断当前调用栈是否经过 _test.go 文件（只用于测试回退身份的诊断日志）。
func calledFromTest() bool {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs)])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.File, "_test.go") {
			return true
		}
		if !more {
			return false
		}
	}
}

// callerChain 返回 webapi 包内最近几层调用点（无身份日志用）。
func callerChain() string {
	var parts []string
	for skip := 3; skip < 12 && len(parts) < 4; skip++ {
		_, file, line, ok := runtime.Caller(skip)
		if !ok {
			break
		}
		if name := filepath.Base(file); !strings.HasPrefix(name, "store_tx.go") && !strings.HasPrefix(name, "identity.go") {
			parts = append(parts, fmt.Sprintf("%s:%d", name, line))
		}
	}
	return strings.Join(parts, " ← ")
}

// sessionTenantCap 是会话→(租户, 所有者)缓存容量；租户与所有者不可改（WT004/WT007），缓存永不过期，只按容量淘汰。
// 例外：所有者为 NULL 的旧会话回填后变为有值——回填只在 Hub 启动前/CLI 中进行，进程内缓存此时为空。
const sessionTenantCap = 4096

// sessionScope 在 system("") 下解析会话所属租户与所有者（TENANCY §3.6、§15.4）：Hub 会话行，或 webapi
// 记录里的会话（任务首个会话、验证/复测/报告会话、子 Agent 会话——后者 Hub 无会话行）。
// 找不到返回零值（不缓存：会话可能稍后才建）。所有者为 NULL（无所有者）读成 ""。
func (s *taskStore) sessionScope(ctx context.Context, sessionID string) (recordScope, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return recordScope{}, nil
	}
	if value, ok := s.sessionTenants.Load(sessionID); ok {
		return value.(recordScope), nil
	}
	var rows []struct {
		TenantID string         `bun:"tenant_id"`
		OwnerID  sql.NullString `bun:"owner_user_id"`
	}
	err := s.inTx(webservice.WithSystem(ctx, ""), &sql.TxOptions{ReadOnly: true}, nil, func(ctx context.Context, tx bun.Tx) error {
		return tx.NewRaw(`SELECT tenant_id, owner_user_id FROM (
  SELECT tenant_id, owner_user_id, 1 AS rank FROM chat_sessions WHERE id = ?0
  UNION ALL SELECT tenant_id, owner_user_id, 2 FROM webapi_tasks WHERE initial_session_id = ?0
  UNION ALL SELECT tenant_id, owner_user_id, 3 FROM webapi_verifications WHERE session_id = ?0
  UNION ALL SELECT tenant_id, owner_user_id, 4 FROM webapi_retests WHERE session_id = ?0
  UNION ALL SELECT tenant_id, owner_user_id, 5 FROM webapi_reports WHERE session_id = ?0
  UNION ALL SELECT tenant_id, owner_user_id, 6 FROM webapi_task_subsessions WHERE session_id = ?0
) found ORDER BY rank LIMIT 1`, sessionID).Scan(ctx, &rows)
	})
	if err != nil || len(rows) == 0 {
		return recordScope{}, err
	}
	scope := recordScope{TenantID: rows[0].TenantID, OwnerID: rows[0].OwnerID.String}
	if s.sessionTenantCount.Add(1) > sessionTenantCap {
		s.sessionTenants.Range(func(key, _ any) bool {
			s.sessionTenants.Delete(key)
			return s.sessionTenantCount.Add(-1) > sessionTenantCap/2
		})
	}
	s.sessionTenants.Store(sessionID, scope)
	return scope, nil
}

// sessionTenant 是 sessionScope 的租户部分。
func (s *taskStore) sessionTenant(ctx context.Context, sessionID string) (string, error) {
	scope, err := s.sessionScope(ctx, sessionID)
	return scope.TenantID, err
}

// withSessionTenant 给没有 Hub 身份、但知道会话的节点侧入口（钩子、出口代理、事件观察者等）
// 挂上 system(会话租户) + 会话所有者；ctx 已有显式身份时不变。会话还没有任何记录（普通对话尚未落库、
// 测试/本机直连会话）时挂 system("")：这些入口都按会话 ID 精确查询，查不到即“非任务会话”，
// 与 P5b 前语义一致；需要新建根表行的写入在 system("") 下仍会 WT001 失败，不会落错租户。
// 查询失败时原样返回（随后存储按规则报错）。
func (s *taskStore) withSessionTenant(ctx context.Context, sessionID string) context.Context {
	if _, ok := webservice.IdentityFrom(ctx); ok {
		return ctx
	}
	scope, err := s.sessionScope(ctx, sessionID)
	if err != nil {
		return ctx
	}
	return scope.bind(ctx)
}

// identityTenant 返回 ctx 身份的租户（"" = 全部租户视图 / system("")）。
func (s *taskStore) identityTenant(ctx context.Context) (string, error) {
	identity, err := s.identityFor(ctx)
	return identity.TenantID, err
}

// asRecord（TENANCY §3.4、§15.5）：管理员（或访问密钥 system）对既有记录操作时，按记录执行——
//   - 未选租户（全部租户视图 admin("")、不带 X-WSCyber-Tenant 的 system("")）→ 换成记录租户，后续写
//     （启动会话、推送入队、审计）落记录租户；
//   - OwnerID 换成记录所有者：新根表行（从资产发起的任务、验证/复测/报告会话）落在所有者名下、会话用所有者的
//     模型；审计 actor 仍是管理员本人（actor_user_id 取 UserID）。记录无所有者（NULL，旧数据/访问密钥建的）时
//     OwnerID 清空＝按本人。
//
// user 只看得到自己的记录，不受影响。只由 HTTP 路由包装调用，后台 system("") 扫描不经过这里。
func asRecord(ctx context.Context, record recordScope) context.Context {
	identity, ok := webservice.IdentityFrom(ctx)
	if !ok || record.TenantID == "" || (identity.Role != identityRoleAdmin && identity.Role != identityRoleSystem) {
		return ctx
	}
	if identity.TenantID == "" {
		identity.TenantID = record.TenantID
	}
	identity.OwnerID = record.OwnerID
	return webservice.WithIdentity(ctx, identity)
}

// tenantWideTx 在当前事务里临时以 system(当前租户) 执行 fn（TENANCY §15.4）：租户共享对象（代理档、本租户范围
// 审批规则）的引用计数与命中统计要算上同事的资产/任务，调用方只回计数不回明细。只放宽所有者维度：租户 GUC
// 不变（未选租户的全部租户视图仍跨租户）。非普通用户本就不受所有者限制，直接执行。fn 必须在返回前读完结果集。
func tenantWideTx(ctx context.Context, db bun.IDB, fn func() error) error {
	var role string
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(current_setting('app.role', true), '')`).Scan(&role); err != nil {
		return err
	}
	if role != identityRoleUser {
		return fn()
	}
	if _, err := db.ExecContext(ctx, `SELECT set_config('app.role', ?, true)`, identityRoleSystem); err != nil {
		return err
	}
	err := fn()
	if _, restoreErr := db.ExecContext(ctx, `SELECT set_config('app.role', ?, true)`, role); restoreErr != nil && err == nil {
		err = restoreErr
	}
	return err
}

// isTenantRequired：未选租户却要新建根表行（WT001 或上游 ErrTenantRequired）。
func isTenantRequired(err error) bool {
	var pgErr *pgconn.PgError
	return errors.Is(err, webservice.ErrTenantRequired) || errors.As(err, &pgErr) && pgErr.Code == "WT001"
}

// isForeignTenantRef：引用了他租户（或不可见）的对象（WT005）。
func isForeignTenantRef(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "WT005"
}

// errIDTaken：客户端指定 ID 已被占用且对当前身份不可见（他租户，TENANCY §2.4）。
var errIDTaken = errors.New("id_taken")

// writeTenantError 把租户相关错误映射为 HTTP 响应（TENANCY §3.4）；不是这类错误返回 false。
func writeTenantError(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return false
	case isTenantRequired(err):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "tenant_required"})
	case errors.Is(err, errIDTaken):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "id_taken"})
	case isForeignTenantRef(err):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "引用的对象不存在"})
	case errors.Is(err, errNoIdentity):
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "缺少身份"})
	default:
		return false
	}
	return true
}

// requireTenant：新建顶层对象与租户设置前，全部租户视图（无租户）→ tenant_required。
func (s *taskStore) requireTenant(ctx context.Context) (string, error) {
	tenant, err := s.identityTenant(ctx)
	if err != nil {
		return "", err
	}
	if tenant == "" {
		return "", webservice.ErrTenantRequired
	}
	return tenant, nil
}

// sessionScoped 包一个按会话事件触发的钩子：事件自带会话 ID、ctx 未必带调用上下文
// （RunEnd/BeforeRun/ModelRequestPolicy/SessionStart/SessionEnd 等），这里按会话推断租户
// 挂 system(t)（TENANCY §3.6）。
func sessionScoped[E, R any](store *taskStore, sessionOf func(E) string, fn func(context.Context, E) (R, error)) func(context.Context, E) (R, error) {
	return func(ctx context.Context, event E) (R, error) {
		return fn(store.withSessionTenant(ctx, sessionOf(event)), event)
	}
}

func modelRequestSession(event agenthooks.ModelRequestEvent) string { return event.SessionID }
func runStartSession(event agenthooks.RunStartEvent) string         { return event.SessionID }
func runEndSession(event agenthooks.RunEndEvent) string             { return event.SessionID }

// sessionParent：子会话事件按父会话推断（父会话 ID 为空时用自身）。
func sessionParent(event agenthooks.SessionEvent) string {
	if event.ParentID != "" {
		return event.ParentID
	}
	return event.SessionID
}

// usageCtx 是评估/压缩用量登记的身份（TENANCY §2.2、§3.6、§13.6）：认领到会话 → system(会话租户)+会话所有者；
// 认领不到但知道节点所有者（P6c 每用户一个模型节点）→ system(所有者工作区)+所有者；都没有（外部节点、无管理器）
// → system("")，用量行 tenant_id 为 NULL（平台级，仅管理员全部租户视图可见）。
func (c *Capability) usageCtx(ctx context.Context, sessionID string) context.Context {
	ctx = context.WithoutCancel(ctx)
	if _, ok := webservice.IdentityFrom(ctx); ok {
		return ctx
	}
	if sessionID != "" {
		if scope, err := c.store.sessionScope(ctx, sessionID); err == nil && scope.TenantID != "" {
			return scope.bind(ctx) // P6a2：用量行所有者＝会话所有者（有任务时随任务继承）
		}
	}
	if owner := nodeOwnerFrom(ctx); owner != "" {
		tenant, err := c.store.userTenant(ctx, owner)
		if err == nil && tenant != "" {
			return recordScope{TenantID: tenant, OwnerID: owner}.bind(ctx)
		}
		// 所有者没有工作区（0013 之前的管理员尚未回填）：平台级，带所有者（§13.6“管理员节点上匹配不到”）。
		return webservice.WithIdentity(ctx, webservice.Identity{Role: identityRoleSystem, OwnerID: owner})
	}
	return webservice.WithSystem(ctx, "")
}

type nodeOwnerKey struct{}

// withNodeOwner 标明本次模型调用发生在哪个用户的模型节点上（用量归属用）。
func withNodeOwner(ctx context.Context, ownerUserID string) context.Context {
	return context.WithValue(ctx, nodeOwnerKey{}, ownerUserID)
}

func nodeOwnerFrom(ctx context.Context) string {
	owner, _ := ctx.Value(nodeOwnerKey{}).(string)
	return owner
}

// ownedBy 返回“会话属于本节点所有者”的过滤（无节点所有者＝不过滤）；会话所有者查不到时不接受。
func (c *Capability) ownedBy(ctx context.Context) func(string) bool {
	owner := nodeOwnerFrom(ctx)
	if owner == "" {
		return nil
	}
	return func(sessionID string) bool {
		scope, err := c.store.sessionScope(context.WithoutCancel(ctx), sessionID)
		return err == nil && scope.OwnerID == owner
	}
}

// userTenant 在 system("") 下读用户的工作区（users.tenant_id；NULL 读成 ""）。
func (s *taskStore) userTenant(ctx context.Context, userID string) (string, error) {
	var tenant sql.NullString
	err := s.read(scanCtx(ctx), func(ctx context.Context, db bun.IDB) error {
		return db.QueryRowContext(ctx, `SELECT tenant_id FROM users WHERE id = ?`, userID).Scan(&tenant)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return tenant.String, err
}

// currentTenantClause 把单行设置读取收窄到当前身份的租户（TENANCY §3.4）：RLS 下 system("")/
// admin("") 能看到全部租户的行，单行设置必须显式按租户取；全部租户视图（无租户）读到“无行”
// ＝默认值，写入由入口先 requireTenant 拒绝。
const currentTenantClause = "tenant_id = wscyber_current_tenant()"

// readSettingsRow 读当前租户的单行设置并带出 tenant_id（scanonly 列默认不在 SELECT 里）。
func readSettingsRow[M any](ctx context.Context, s *taskStore, id string) (*M, error) {
	return readValue(ctx, s, func(ctx context.Context, db bun.IDB) (*M, error) {
		model := new(M)
		err := db.NewSelect().Model(model).ColumnExpr("?TableAlias.*").Where("id = ? AND "+currentTenantClause, id).Limit(1).Scan(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return model, nil
	})
}

// ownerAvailable 判断后台任务的对象所有者是否仍可代表其运行（TENANCY §15.6）：所有者为空（无所有者的旧数据、
// 访问密钥建的对象）＝可用（以 system 运行）；用户存在且未停用＝可用；已停用或已不存在＝不可用。
// 以 system("") 查用户表（users 策略：未设租户的 system 全见）。“无可用模型”的判断在 P6c 加入。
func (s *taskStore) ownerAvailable(ctx context.Context, ownerID string) (bool, error) {
	if strings.TrimSpace(ownerID) == "" {
		return true, nil
	}
	var available bool
	err := s.read(scanCtx(ctx), func(ctx context.Context, db bun.IDB) error {
		return db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id = ? AND NOT disabled)`, ownerID).Scan(&available)
	})
	return available, err
}
