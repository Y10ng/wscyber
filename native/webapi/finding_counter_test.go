package webapi

import (
	"net/http"
	"testing"

	"github.com/chainreactors/cyber/core/operation"
)

// 漏洞编号来自 webapi_counters（TENANCY §2.4）：在 0010 播种过的计数器上接续，删掉候选也不回收编号，
// 计数器按任务租户记账。
func TestFindingNumberUsesTenantCounter(t *testing.T) {
	capability, httpTool, task, inv, _, _ := newHTTPToolFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	_, evidence := executeHTTP(t, httpTool, inv, "GET", task.Origins[0]+"/n", "", "")
	tool := &findingTool{store: capability.store}
	create := func(call string) string {
		t.Helper()
		result, text := executeFinding(t, tool, operation.Invocation{SessionID: inv.SessionID, TurnID: "turn-n", CallID: call}, findingArguments(evidence.EvidenceID, "编号 "+call))
		if result == nil {
			t.Fatalf("create %s: %s", call, text)
		}
		return result.Number
	}
	if got := create("c1"); got != "WSC-000001" {
		t.Fatalf("首个编号 %s", got)
	}
	db := capability.store.sysORM(t)
	var tenant string
	var value int64
	if err := db.NewRaw(`SELECT tenant_id, value FROM webapi_counters WHERE name = ?`, findingNumberCounter).Scan(t.Context(), &tenant, &value); err != nil || tenant != identityDefaultTenant || value != 1 {
		t.Fatalf("计数器 %s=%d %v", tenant, value, err)
	}
	// 模拟升级前已有 41 号（0010 按 MAX(number) 播种）：新号接续为 42。
	if _, err := db.NewRaw(`UPDATE webapi_counters SET value = 41 WHERE name = ?`, findingNumberCounter).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := create("c2"); got != "WSC-000042" {
		t.Fatalf("接续编号 %s", got)
	}
	// 删掉全部候选后编号不回收（MAX+1 会退回 1）。
	if _, err := db.NewRaw(`DELETE FROM webapi_findings`).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := create("c3"); got != "WSC-000043" {
		t.Fatalf("删除后编号 %s", got)
	}
}
