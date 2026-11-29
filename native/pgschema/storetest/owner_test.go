package storetest_test

import (
	"context"
	"testing"

	aop "github.com/chainreactors/cyber/aop"
	service "github.com/chainreactors/cyber/pkg/web/service"
)

func userCtx(user string) context.Context {
	return service.WithIdentity(context.Background(), service.Identity{Role: "user", TenantID: "default", UserID: user})
}

// P6a2（native/TENANCY.md §15）：overlay 存储事务设 app.owner_user_id——用户会话建的会话归本人、同租户他人看不到；
// 管理员代所有者落库（OwnerID）；普通用户不能代表他人；节点制品按事件会话的所有者分组写。
func TestOwnerSessionsAndArtifacts(t *testing.T) {
	f := newFixture(t)
	createSession(t, userCtx("u-alice"), f.store, "s-alice")
	createSession(t, userCtx("u-carol"), f.store, "s-carol")
	admin := service.WithIdentity(context.Background(), service.Identity{Role: "admin", TenantID: "default", UserID: "u-admin", OwnerID: "u-alice"})
	createSession(t, admin, f.store, "s-admin-for-alice")
	for session, want := range map[string]string{"s-alice": "u-alice", "s-carol": "u-carol", "s-admin-for-alice": "u-alice"} {
		if owner := tenantOf(t, f.raw, `SELECT owner_user_id FROM chat_sessions WHERE id = ?`, session); owner != want {
			t.Errorf("%s owner = %q, want %q", session, owner, want)
		}
	}
	// 同租户他人：GetSession 不可见；本人可见。
	if record, err := f.store.GetSession(userCtx("u-carol"), "s-alice"); err == nil && record != nil {
		t.Fatalf("carol 看到了 alice 的会话: %v", record)
	}
	if record, err := f.store.GetSession(userCtx("u-alice"), "s-alice"); err != nil || record == nil {
		t.Fatalf("alice 读自己的会话: %v %v", record, err)
	}
	// 普通用户不能代表他人（存储身份校验）。
	forged := service.WithIdentity(context.Background(), service.Identity{Role: "user", TenantID: "default", UserID: "u-carol", OwnerID: "u-alice"})
	if _, err := f.store.GetSession(forged, "s-alice"); err == nil {
		t.Fatal("user 身份 OwnerID≠UserID 应报错")
	}
	// 事件随会话继承所有者；节点制品（Background）按会话所有者分组写。
	if err := f.store.AddAOPEvent(context.Background(), "s-alice", messageEvent("e-alice", "s-alice", "x")); err != nil {
		t.Fatal(err)
	}
	if owner := tenantOf(t, f.raw, `SELECT owner_user_id FROM chat_aop_events WHERE event_id = 'e-alice'`); owner != "u-alice" {
		t.Fatalf("event owner = %q", owner)
	}
	a, c := artifactEvent(t, "a-alice"), artifactEvent(t, "a-carol")
	a.SessionId, c.SessionId = "s-alice", "s-carol"
	if err := service.ArchiveArtifactEventsForTest(f.store, context.Background(), []*aop.Event{a, c}); err != nil {
		t.Fatal(err)
	}
	for event, want := range map[string]string{"a-alice": "u-alice", "a-carol": "u-carol"} {
		if owner := tenantOf(t, f.raw, `SELECT owner_user_id FROM raw_artifacts WHERE event_id = ?`, event); owner != want {
			t.Errorf("%s owner = %q, want %q", event, owner, want)
		}
	}
	page, err := f.store.SyncArtifactEvents(userCtx("u-carol"), nil, 0)
	if err != nil || len(page) != 1 || page[0].GetEvent().GetId() != "a-carol" {
		t.Fatalf("carol artifact page = %v %v", page, err)
	}
	// 请求账本：发起请求者。
	if err := f.store.SaveAOPRequest(userCtx("u-carol"), "req-carol", "CancelTurn", []byte{1}, &aop.CancelTurnResponse{}); err != nil {
		t.Fatal(err)
	}
	if owner := tenantOf(t, f.raw, `SELECT owner_user_id FROM aop_request_ledger WHERE request_id = 'req-carol'`); owner != "u-carol" {
		t.Fatalf("ledger owner = %q", owner)
	}
}
