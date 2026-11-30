package webapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/uptrace/bun"

	webservice "github.com/chainreactors/cyber/pkg/web/service"
)

// 路由的租户分类（native/TENANCY.md §4.2 “视图”列、§7.2）。每条 webapi 路由必须登记一类；
// Routes 用 withTenancy 包住处理器，未登记的路由在测试里失败（route_tenancy_test.go）。
//
// 只在“未选租户”的身份（全部租户视图 admin("")，或不带 X-WSCyber-Tenant 的访问密钥
// system("")）下起作用；已选租户的身份一律直通，靠 RLS 收窄（他租户对象＝404）。
//
//   - routeStatic：静态内容，与租户无关；
//   - routeRead（R）：只读汇总，全部租户视图下 RLS 返回全部租户；
//   - routeTenant（T）：租户设置/新建顶层对象，必须先选租户 → 409 tenant_required；
//   - routeRecord（A）：对既有记录操作，按路径参数找到记录租户（与所有者）后以之执行（asRecord）；
//     记录不存在照常交给处理器（404）；
//   - routeRecordOrTenant：同 routeRecord，但记录不存在时是新建（T）→ 409 tenant_required；
//   - routePlatform：平台管理（用户管理，TENANCY §16.2）与按用户的“我的模型”（§13.5）：仅系统管理员/访问密钥，与所选工作区无关，直通处理器
//     （处理器以 system("") 读写身份表）。租户/所有者隔离的路由表驱动测试不覆盖这一类（另有 admin_users_test.go）。
type routeClass int

const (
	routeStatic routeClass = iota + 1
	routeRead
	routeTenant
	routeRecord
	routeRecordOrTenant
	routePlatform
)

// recordRoot 是 routeRecord 用来找记录租户的根对象（路径参数 → 表）。
type recordRoot struct {
	param, table, column string
}

var (
	rootTask         = recordRoot{"id", "webapi_tasks", "id"}
	rootAsset        = recordRoot{"id", "webapi_assets", "id"}
	rootProxy        = recordRoot{"id", "webapi_proxies", "id"}
	rootNotification = recordRoot{"id", "webapi_notifications", "id"}
	rootApproval     = recordRoot{"id", "webapi_approvals", "id"}
	rootRule         = recordRoot{"id", "webapi_approval_rules", "id"}
	// rootVulnKey：finding:<id> → 候选；其它 → 资产漏洞条目。
	rootVulnKey = recordRoot{param: "key"}
)

type routeTenancy struct {
	class routeClass
	root  recordRoot
}

func tenancyStatic() routeTenancy                { return routeTenancy{class: routeStatic} }
func tenancyPlatform() routeTenancy              { return routeTenancy{class: routePlatform} }
func tenancyRead() routeTenancy                  { return routeTenancy{class: routeRead} }
func tenancyTenant() routeTenancy                { return routeTenancy{class: routeTenant} }
func tenancyRecord(root recordRoot) routeTenancy { return routeTenancy{class: routeRecord, root: root} }
func tenancyRecordOrNew(root recordRoot) routeTenancy {
	return routeTenancy{class: routeRecordOrTenant, root: root}
}

// routeTenancies 与 Routes 一一对应（键＝路由 Pattern）。
var routeTenancies = map[string]routeTenancy{
	"PUT /api/webapi/tasks/{id}":                                                       tenancyRecordOrNew(rootTask),
	"DELETE /api/webapi/tasks/{id}":                                                    tenancyRecord(rootTask),
	"GET /api/webapi/tasks":                                                            tenancyRead(),
	"GET /api/webapi/tasks/{id}":                                                       tenancyRead(),
	"PUT /api/webapi/tasks/{id}/policy":                                                tenancyRecord(rootTask),
	"PUT /api/webapi/tasks/{id}/auto-verify":                                           tenancyRecord(rootTask),
	"PUT /api/webapi/tasks/{id}/scenario":                                              tenancyRecord(rootTask),
	"PUT /api/webapi/tasks/{id}/egress":                                                tenancyRecord(rootTask),
	"GET /api/webapi/scenarios":                                                        tenancyStatic(),
	"GET /api/webapi/tasks/{id}/evidence":                                              tenancyRead(),
	"GET /api/webapi/tasks/{id}/evidence/{evidence_id}":                                tenancyRead(),
	"GET /api/webapi/tasks/{id}/evidence/{evidence_id}/image.png":                      tenancyRead(),
	"POST /api/webapi/tasks/{id}/repeater/send":                                        tenancyRecord(rootTask),
	"GET /api/webapi/tasks/{id}/egress":                                                tenancyRead(),
	"GET /api/webapi/tasks/{id}/egress/{flow_id}":                                      tenancyRead(),
	"GET /api/webapi/tasks/{id}/egress/{flow_id}/image.png":                            tenancyRead(),
	"GET /api/webapi/tasks/{id}/authz-compares":                                        tenancyRead(),
	"GET /api/webapi/tasks/{id}/subsessions":                                           tenancyRead(),
	"GET /api/webapi/tasks/{id}/board":                                                 tenancyRead(),
	"GET /api/webapi/tasks/{id}/board/endpoints":                                       tenancyRead(),
	"GET /api/webapi/tasks/{id}/board/facts":                                           tenancyRead(),
	"GET /api/webapi/tasks/{id}/board/oracles":                                         tenancyRead(),
	"POST /api/webapi/tasks/{id}/board/oracles":                                        tenancyRecord(rootTask),
	"PUT /api/webapi/tasks/{id}/board/oracles/{number}":                                tenancyRecord(rootTask),
	"GET /api/webapi/tasks/{id}/activity":                                              tenancyRead(),
	"GET /api/webapi/tasks/{id}/findings":                                              tenancyRead(),
	"GET /api/webapi/tasks/{id}/findings/{finding_id}":                                 tenancyRead(),
	"GET /api/webapi/tasks/{id}/findings/{finding_id}/history":                         tenancyRead(),
	"GET /api/webapi/tasks/{id}/findings/{finding_id}/revisions/{revision_id}":         tenancyRead(),
	"PUT /api/webapi/tasks/{id}/findings/{finding_id}/verifications/{verification_id}": tenancyRecord(rootTask),
	"GET /api/webapi/tasks/{id}/findings/{finding_id}/verifications/{verification_id}": tenancyRead(),
	"GET /api/webapi/tasks/{id}/findings/{finding_id}/verifications":                   tenancyRead(),
	"GET /api/webapi/verifications":                                                    tenancyRead(),
	"PUT /api/webapi/tasks/{id}/findings/{finding_id}/retests/{retest_id}":             tenancyRecord(rootTask),
	"GET /api/webapi/tasks/{id}/findings/{finding_id}/retests/{retest_id}":             tenancyRead(),
	"GET /api/webapi/tasks/{id}/findings/{finding_id}/retests":                         tenancyRead(),
	"GET /api/webapi/retests":                                                          tenancyRead(),
	"PUT /api/webapi/tasks/{id}/reports/{report_id}":                                   tenancyRecord(rootTask),
	"GET /api/webapi/tasks/{id}/reports":                                               tenancyRead(),
	"GET /api/webapi/tasks/{id}/reports/{report_id}":                                   tenancyRead(),
	"GET /api/webapi/tasks/{id}/reports/{report_id}/export":                            tenancyRead(),
	"GET /api/webapi/reports":                                                          tenancyRead(),
	"POST /api/webapi/session-kinds":                                                   tenancyRead(),
	"GET /api/webapi/usage":                                                            tenancyRead(),
	"GET /api/webapi/task-list":                                                        tenancyRead(),
	"GET /api/webapi/vulns":                                                            tenancyRead(),
	"PUT /api/webapi/vulns/{key}/triage":                                               tenancyRecord(rootVulnKey),
	"GET /api/webapi/vulns/{key}/card":                                                 tenancyRead(),
	"GET /api/webapi/vulns/{key}/card/curl":                                            tenancyRecord(rootVulnKey),
	"POST /api/webapi/vulns/{key}/card/replay":                                         tenancyRecord(rootVulnKey),
	"POST /api/webapi/vulns/{key}/card/retest":                                         tenancyRecord(rootVulnKey),
	"POST /api/webapi/vulns/{key}/card/notify":                                         tenancyRecord(rootVulnKey),
	"GET /api/webapi/vulns/{key}/card/notify/preview":                                  tenancyRecord(rootVulnKey),
	"GET /api/webapi/vulns/{key}/card/export":                                          tenancyRead(),
	"POST /api/webapi/vulns/export":                                                    tenancyRead(),
	"GET /api/webapi/vuln-sla":                                                         tenancyTenant(),
	"PUT /api/webapi/vuln-sla":                                                         tenancyTenant(),
	"GET /api/webapi/report-list":                                                      tenancyRead(),
	"GET /api/webapi/overview":                                                         tenancyRead(),
	"GET /api/webapi/assets":                                                           tenancyRead(),
	"GET /api/webapi/assets/{id}":                                                      tenancyRead(),
	"PUT /api/webapi/assets/{id}":                                                      tenancyRecordOrNew(rootAsset),
	"PUT /api/webapi/assets/{id}/credentials/{cid}":                                    tenancyRecord(rootAsset),
	"DELETE /api/webapi/assets/{id}/credentials/{cid}":                                 tenancyRecord(rootAsset),
	"GET /api/webapi/assets/{id}/tasks":                                                tenancyRead(),
	"PUT /api/webapi/assets/{id}/tasks/{task_id}":                                      tenancyRecord(rootAsset),
	"GET /api/webapi/assets/{id}/schedule":                                             tenancyRead(),
	"PUT /api/webapi/assets/{id}/schedule":                                             tenancyRecord(rootAsset),
	"DELETE /api/webapi/assets/{id}/schedule":                                          tenancyRecord(rootAsset),
	"GET /api/webapi/assets/{id}/schedule/runs":                                        tenancyRead(),
	"GET /api/webapi/assets/{id}/vulns":                                                tenancyRead(),
	"GET /api/webapi/assets/{id}/vulns/{vid}":                                          tenancyRead(),
	"PUT /api/webapi/assets/{id}/vulns/{vid}":                                          tenancyRecord(rootAsset),
	"PUT /api/webapi/assets/{id}/vulns/{vid}/members/{finding_id}":                     tenancyRecord(rootAsset),
	"POST /api/webapi/assets/{id}/vulns/{vid}/merge":                                   tenancyRecord(rootAsset),
	"GET /api/webapi/schedules":                                                        tenancyRead(),
	"GET /api/webapi/schedule-runs/{run_id}/followups":                                 tenancyRead(),
	"GET /api/webapi/proxies":                                                          tenancyTenant(),
	"POST /api/webapi/proxies":                                                         tenancyTenant(),
	"GET /api/webapi/proxies/{id}":                                                     tenancyRead(),
	"PUT /api/webapi/proxies/{id}":                                                     tenancyRecord(rootProxy),
	"DELETE /api/webapi/proxies/{id}":                                                  tenancyRecord(rootProxy),
	"POST /api/webapi/proxies/{id}/test":                                               tenancyRecord(rootProxy),
	"GET /api/webapi/settings/egress":                                                  tenancyTenant(),
	"PUT /api/webapi/settings/egress":                                                  tenancyTenant(),
	"GET /api/webapi/notify/wecom":                                                     tenancyTenant(),
	"PUT /api/webapi/notify/wecom":                                                     tenancyTenant(),
	"POST /api/webapi/notify/wecom/test":                                               tenancyTenant(),
	"GET /api/webapi/notifications":                                                    tenancyRead(),
	"POST /api/webapi/notifications/{id}/confirm":                                      tenancyRecord(rootNotification),
	"POST /api/webapi/notifications/{id}/dismiss":                                      tenancyRecord(rootNotification),
	"POST /api/webapi/notifications/{id}/retry":                                        tenancyRecord(rootNotification),
	"GET /api/webapi/audit":                                                            tenancyRead(),
	"GET /api/webapi/approvals":                                                        tenancyRead(),
	"GET /api/webapi/tasks/{id}/approvals":                                             tenancyRead(),
	"POST /api/webapi/approvals/{id}/resolve":                                          tenancyRecord(rootApproval),
	"GET /api/webapi/approvals/{id}/rule-draft":                                        tenancyRead(),
	"GET /api/webapi/approval-rules":                                                   tenancyTenant(),
	"POST /api/webapi/approval-rules":                                                  tenancyTenant(),
	"POST /api/webapi/approval-rules/test":                                             tenancyTenant(),
	"PUT /api/webapi/approval-rules/{id}":                                              tenancyRecord(rootRule),
	"DELETE /api/webapi/approval-rules/{id}":                                           tenancyRecord(rootRule),
	"PUT /api/webapi/approval-builtins/{rule_id}":                                      tenancyTenant(),
	"GET /api/webapi/gate-decisions":                                                   tenancyRead(),
	"GET /api/webapi/judge":                                                            tenancyTenant(),
	"PUT /api/webapi/judge":                                                            tenancyTenant(),
	"POST /api/webapi/judge/test":                                                      tenancyTenant(),
	"GET /api/webapi/gate-decisions/{id}/rule-draft":                                   tenancyRead(),
	"GET /api/webapi/admin/users":                                                      tenancyPlatform(),
	"POST /api/webapi/admin/users":                                                     tenancyPlatform(),
	"GET /api/webapi/admin/users/{id}":                                                 tenancyPlatform(),
	"PUT /api/webapi/admin/users/{id}":                                                 tenancyPlatform(),
	"POST /api/webapi/admin/users/{id}/password":                                       tenancyPlatform(),
	"GET /api/webapi/me/models":                                                        tenancyPlatform(),
	"POST /api/webapi/me/models":                                                       tenancyPlatform(),
	"PUT /api/webapi/me/models/{id}":                                                   tenancyPlatform(),
	"DELETE /api/webapi/me/models/{id}":                                                tenancyPlatform(),
	"POST /api/webapi/me/models/{id}/test":                                             tenancyPlatform(),
	"GET /api/webapi/me/model":                                                         tenancyPlatform(),
	"PUT /api/webapi/me/model":                                                         tenancyPlatform(),
	"GET /api/webapi/admin/model-users":                                                tenancyPlatform(),
	"PUT /api/webapi/admin/platform-model/policy":                                      tenancyPlatform(),
}

// platformRoute：平台管理路由（不参与租户/所有者隔离的表驱动测试）。
func platformRoute(pattern string) bool { return routeTenancies[pattern].class == routePlatform }

// withTenancy 按 routeTenancies 包住处理器；未登记的路由原样返回（测试会失败）。
//
// 未选租户的身份（admin("")、不带租户头的 system("")）：T 类 409 tenant_required；A 类按记录租户执行。
// P6a2（TENANCY §15.5）：admin/system 的 A 类操作不论是否选了租户，都按记录所有者执行（asRecord：新建的
// 会话/任务落在所有者名下、用所有者的模型，审计 actor 仍是本人）；普通用户只看得到自己的记录，直通。
func (c *Capability) withTenancy(pattern string, handler http.Handler) http.Handler {
	tenancy, ok := routeTenancies[pattern]
	if !ok || tenancy.class == routeStatic || tenancy.class == routeRead || tenancy.class == routePlatform {
		return handler
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity, ok := webservice.IdentityFrom(r.Context())
		if !ok || identity.Role == identityRoleUser {
			handler.ServeHTTP(w, r)
			return
		}
		if tenancy.class == routeTenant {
			if identity.TenantID == "" {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "tenant_required"})
				return
			}
			handler.ServeHTTP(w, r)
			return
		}
		record, found, err := c.store.recordScopeOf(r.Context(), tenancy.root, r.PathValue(tenancy.root.param))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取记录归属失败"})
			return
		}
		if !found {
			if tenancy.class == routeRecordOrTenant && identity.TenantID == "" {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "tenant_required"})
				return
			}
			handler.ServeHTTP(w, r) // 记录不存在：交给处理器按原语义 404（或在所选租户下新建，所有者＝本人）
			return
		}
		handler.ServeHTTP(w, r.WithContext(asRecord(r.Context(), record)))
	})
}

// recordScopeOf 在当前身份下找记录所属租户与所有者；不存在或不可见 found=false。租户共享对象（代理档）
// 没有所有者列，所有者为空；无所有者（NULL）读成 ""。
func (s *taskStore) recordScopeOf(ctx context.Context, root recordRoot, value string) (recordScope, bool, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return recordScope{}, false, nil
	}
	table, column := root.table, root.column
	if root == rootVulnKey {
		if findingID, ok := strings.CutPrefix(value, "finding:"); ok {
			table, column, value = "webapi_findings", "id", findingID
		} else {
			table, column = "webapi_asset_vulns", "id"
		}
	}
	if table == "" {
		return recordScope{}, false, fmt.Errorf("路由记录根未配置")
	}
	owner := "owner_user_id"
	if table == rootProxy.table {
		owner = "''" // 租户共享（无所有者列）
	}
	var row struct {
		TenantID string         `bun:"tenant_id"`
		OwnerID  sql.NullString `bun:"owner_user_id"`
	}
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewSelect().Table(table).Column("tenant_id").ColumnExpr(owner+" AS owner_user_id").Where("? = ?", bun.Ident(column), value).Limit(1).Scan(ctx, &row)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return recordScope{}, false, nil
	}
	if err != nil {
		return recordScope{}, false, err
	}
	return recordScope{TenantID: row.TenantID, OwnerID: row.OwnerID.String}, true, nil
}
