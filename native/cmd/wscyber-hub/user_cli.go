package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/term"

	"wscyber/native/auth"
	"wscyber/native/pgschema"
)

// 账号与租户命令行（native/TENANCY.md §6.4）：
//
//	wscyber-hub user add [--admin] --username U [--display-name N] [--password-stdin] [--database-url-file F]
//	    （同事务建个人工作区 ws-<用户名>，名称＝显示名；第一个管理员接手 default，见 native/TENANCY.md §16）
//	wscyber-hub user add [--admin] --tenant T --username U …   （放进已有租户 T，不建工作区；运维/演示用）
//	wscyber-hub user set-password --username U [--password-stdin]   （删除其全部会话；新口令须首次登录后改）
//	wscyber-hub user disable|enable --username U                     （停用即删除其全部会话）
//	wscyber-hub tenant add --id ID --name 名称
//
// 连库方式与 serve 相同（--database-url-file / WSCYBER_DATABASE_URL_FILE / WSCYBER_DATABASE_URL）。连库后先迁移：
// 取得单实例锁（库上没有运行中的 Hub）时执行迁移，使升级顺序可以是“停 Hub → 建首个管理员 → 起 Hub”；
// Hub 运行中（锁被占用）只校验 schema 版本。写入以 system("") 身份，审计操作者“命令行”。
// Hub 运行中执行安全：只写用户/会话/租户表；Hub 的会话缓存 30s 过期，在线连接每 15s 复核（停用/改口令后断线）。

var cliActor = auth.Actor{Kind: auth.ActorKindSystem, Name: auth.ActorNameCLI}

// cliStdin 是读口令的输入（测试可替换）。
var cliStdin io.Reader = os.Stdin

func runUser(ctx context.Context, args []string, output io.Writer) error {
	if len(args) == 0 {
		return errors.New("用法：wscyber-hub user add|set-password|disable|enable …")
	}
	sub, args := args[0], args[1:]
	flags := flag.NewFlagSet("user "+sub, flag.ContinueOnError)
	username := flags.String("username", "", "用户名（2–64 位小写字母、数字或 . _ @ -）")
	databaseFile := flags.String("database-url-file", "", "PostgreSQL 连接串文件；默认同 serve")
	passwordStdin := flags.Bool("password-stdin", false, "从标准输入读口令（一行）；默认在终端输入两次")
	var admin bool
	var tenant, displayName string
	if sub == "add" {
		flags.BoolVar(&admin, "admin", false, "建系统管理员（也有自己的个人工作区，另可查看全部用户）；默认普通用户")
		flags.StringVar(&tenant, "tenant", "", "放进已有租户 ID（运维/演示用）；默认新建个人工作区 ws-<用户名>")
		flags.StringVar(&displayName, "display-name", "", "显示名（默认同用户名）")
	}
	switch sub {
	case "add", "set-password", "disable", "enable":
	default:
		return fmt.Errorf("未知子命令 user %s；可用：add、set-password、disable、enable", sub)
	}
	if help, err := parseSubcommand(flags, args, output); help || err != nil {
		return err
	}
	if strings.TrimSpace(*username) == "" {
		return errors.New("--username 必填")
	}
	store, done, err := openCLIStore(ctx, *databaseFile)
	if err != nil {
		return err
	}
	defer done()
	now := time.Now()
	switch sub {
	case "add":
		password, err := readNewPassword(*passwordStdin, output)
		if err != nil {
			return err
		}
		role := auth.RoleUser
		if admin {
			role = auth.RoleAdmin
		}
		// CLI 建的号：首个管理员由操作者本人设口令，不强制改；为他人建的普通用户首次登录须改口令（§12 Q9）。
		created, err := store.CreateUser(ctx, auth.NewUser{Username: *username, DisplayName: displayName, Role: role, TenantID: tenant,
			Password: password, MustChangePassword: !admin}, cliActor, now)
		if err != nil {
			return cliError(err)
		}
		where := "放进租户 " + created.TenantID
		switch {
		case created.DefaultClaimed:
			where = "个人工作区 default（接手原默认租户）"
		case created.WorkspaceCreated:
			where = "个人工作区 " + created.TenantID
		}
		_, err = fmt.Fprintf(output, "已创建%s %s（id %s，%s）\n", map[bool]string{true: "管理员", false: "用户"}[admin], auth.NormalizeUsername(*username), created.ID, where)
		return err
	case "set-password":
		password, err := readNewPassword(*passwordStdin, output)
		if err != nil {
			return err
		}
		removed, err := store.SetPasswordByName(ctx, *username, password, true, cliActor, now)
		if err != nil {
			return cliError(err)
		}
		_, err = fmt.Fprintf(output, "已重置 %s 的口令，删除其 %d 个登录会话；下次登录后须修改口令\n", auth.NormalizeUsername(*username), len(removed))
		return err
	default:
		disabled := sub == "disable"
		removed, err := store.SetDisabledByName(ctx, *username, disabled, cliActor, now)
		if err != nil {
			return cliError(err)
		}
		if disabled {
			_, err = fmt.Fprintf(output, "已停用 %s，删除其 %d 个登录会话\n", auth.NormalizeUsername(*username), len(removed))
		} else {
			_, err = fmt.Fprintf(output, "已启用 %s\n", auth.NormalizeUsername(*username))
		}
		return err
	}
}

func runTenant(ctx context.Context, args []string, output io.Writer) error {
	if len(args) == 0 || args[0] != "add" {
		return errors.New("用法：wscyber-hub tenant add --id ID --name 名称")
	}
	flags := flag.NewFlagSet("tenant add", flag.ContinueOnError)
	id := flags.String("id", "", "租户 ID（2–32 位小写字母、数字或 -）")
	name := flags.String("name", "", "租户名称")
	databaseFile := flags.String("database-url-file", "", "PostgreSQL 连接串文件；默认同 serve")
	if help, err := parseSubcommand(flags, args[1:], output); help || err != nil {
		return err
	}
	store, done, err := openCLIStore(ctx, *databaseFile)
	if err != nil {
		return err
	}
	defer done()
	if err := store.CreateTenant(ctx, *id, *name, cliActor, time.Now()); err != nil {
		return cliError(err)
	}
	_, err = fmt.Fprintf(output, "已创建租户 %s（%s）\n", strings.TrimSpace(*id), strings.TrimSpace(*name))
	return err
}

func cliError(err error) error {
	switch {
	case errors.Is(err, auth.ErrUsernameTaken):
		return errors.New("用户名已存在")
	case errors.Is(err, auth.ErrTenantTaken):
		return errors.New("租户 ID 已存在")
	case errors.Is(err, auth.ErrNoSuchTenant):
		return errors.New("租户不存在")
	case errors.Is(err, auth.ErrNoSuchUser):
		return errors.New("用户不存在")
	}
	return err
}

// openCLIStore 连库 → 角色检查 → 迁移（库上无运行中 Hub 时）或只校验版本（Hub 运行中）。
func openCLIStore(ctx context.Context, databaseFile string) (*auth.Store, func(), error) {
	database, err := loadDatabaseURL(databaseFile)
	if err != nil {
		return nil, nil, err
	}
	// 3 条：单实例锁 + 迁移锁 + 迁移连接。
	db, err := pgschema.OpenDB(database, pgschema.AppControl, pgschema.PoolOptions{MaxOpenConns: 3, MaxIdleConns: 1})
	if err != nil {
		return nil, nil, err
	}
	fail := func(err error) (*auth.Store, func(), error) {
		_ = db.Close()
		return nil, nil, err
	}
	pingCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		return fail(fmt.Errorf("连接 PostgreSQL（%s）失败: %w", database, err))
	}
	if err := pgschema.CheckRole(ctx, db); err != nil {
		return fail(err)
	}
	lock, err := pgschema.AcquireInstanceLock(ctx, db.DB)
	switch {
	case errors.Is(err, pgschema.ErrInstanceLocked):
		// Hub 运行中：迁移归 Hub，这里只校验版本。
		if err := pgschema.RequireCurrent(ctx, db); err != nil {
			return fail(fmt.Errorf("Hub 正在运行且%w", err))
		}
	case err != nil:
		return fail(err)
	default:
		result, err := pgschema.Migrate(ctx, db)
		_ = lock.Release()
		if err != nil {
			return fail(err)
		}
		if len(result.Applied) > 0 {
			notice("PostgreSQL schema 已迁移: %v", result.Applied)
		}
	}
	return auth.NewStore(db), func() { _ = db.Close() }, nil
}

// readNewPassword 读新口令：--password-stdin 读一行；否则要求终端并输入两次（不回显）。
func readNewPassword(fromStdin bool, output io.Writer) (string, error) {
	if fromStdin {
		line, err := bufio.NewReader(io.LimitReader(cliStdin, 4096)).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		password := strings.TrimRight(line, "\r\n")
		if password == "" {
			return "", errors.New("标准输入没有读到口令")
		}
		return password, nil
	}
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", errors.New("标准输入不是终端；请用 --password-stdin 从管道传入口令")
	}
	read := func(prompt string) (string, error) {
		fmt.Fprint(output, prompt)
		raw, err := term.ReadPassword(fd)
		fmt.Fprintln(output)
		return string(raw), err
	}
	first, err := read("口令：")
	if err != nil {
		return "", err
	}
	second, err := read("再次输入口令：")
	if err != nil {
		return "", err
	}
	if first != second {
		return "", errors.New("两次输入的口令不一致")
	}
	return first, nil
}
