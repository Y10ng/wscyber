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
//   - routeRecord（A）：对既有记录操作，按路径参数找到记录租户后以该租户执行（asRecordTenant）；
//     记录不存在照常交给处理器（404）；
//   - routeRecordOrTenant：同 routeRecord，但记录不存在时是新建（T）→ 409 tenant_required。
type routeClass int

const (
	routeStatic routeClass = iota + 1
	routeRead
	routeTenant
	routeRecord
	routeRecordOrTenant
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
}

// withTenancy 按 routeTenancies 包住处理器；未登记的路由原样返回（测试会失败）。
func (c *Capability) withTenancy(pattern string, handler http.Handler) http.Handler {
	tenancy, ok := routeTenancies[pattern]
	if !ok || tenancy.class == routeStatic || tenancy.class == routeRead {
		return handler
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity, ok := webservice.IdentityFrom(r.Context())
		if !ok || identity.TenantID != "" {
			handler.ServeHTTP(w, r)
			return
		}
		if tenancy.class == routeTenant {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "tenant_required"})
			return
		}
		tenant, err := c.store.recordTenant(r.Context(), tenancy.root, r.PathValue(tenancy.root.param))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取记录所属租户失败"})
			return
		}
		if tenant == "" {
			if tenancy.class == routeRecordOrTenant {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "tenant_required"})
				return
			}
			handler.ServeHTTP(w, r) // 记录不存在：交给处理器按原语义 404
			return
		}
		handler.ServeHTTP(w, r.WithContext(asRecordTenant(r.Context(), tenant)))
	})
}

// recordTenant 在当前（未选租户）身份下找记录所属租户；不存在或不可见返回 ""。
func (s *taskStore) recordTenant(ctx context.Context, root recordRoot, value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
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
		return "", fmt.Errorf("路由记录根未配置")
	}
	var tenant string
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewSelect().Table(table).Column("tenant_id").Where("? = ?", bun.Ident(column), value).Limit(1).Scan(ctx, &tenant)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return tenant, err
}
