package auth

import "context"

// Actor 是审计操作者（native/TENANCY.md §8）：人用操作＝该用户（Kind "user"，展示名为
// “显示名（用户名）”快照）；访问密钥 bearer＝Kind "system"、Name “访问密钥”、无用户 ID。
// 认证组件在 Track 时挂到请求 ctx 上，webapi 审计登记据此填 actor/actor_user_id/actor_name。
type Actor struct {
	Kind   string // "user" | "system"
	UserID string
	Name   string
}

// 审计操作者的固定文案。
const (
	ActorNameAccessKey = "访问密钥"
	ActorNameCLI       = "命令行"
	ActorNameSystem    = "系统"
	ActorKindUser      = "user"
	ActorKindSystem    = "system"
)

type actorKey struct{}

// WithActor 返回携带审计操作者的 ctx。
func WithActor(ctx context.Context, actor Actor) context.Context {
	return context.WithValue(ctx, actorKey{}, actor)
}

// ActorFrom 取 ctx 上的审计操作者。
func ActorFrom(ctx context.Context) (Actor, bool) {
	if ctx == nil {
		return Actor{}, false
	}
	actor, ok := ctx.Value(actorKey{}).(Actor)
	return actor, ok
}

// UserActorName 是用户的审计展示名快照：显示名（用户名）。
func UserActorName(displayName, username string) string {
	if displayName == "" || displayName == username {
		return username
	}
	return displayName + "（" + username + "）"
}
