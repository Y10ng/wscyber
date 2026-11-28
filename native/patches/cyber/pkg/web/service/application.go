// wscyber overlay：整文件替换上游 pkg/web/service/application.go（固定版本 f4b1fb2f，
// 上游源 sha256 见 native/patches/cyber/manifest.json）。
//
// 与上游的唯一差异（native/TENANCY.md §3.3）：ServeApplication 的连接 ctx 派生自
// s.workContext（服务生命周期），请求 ctx 上的身份会丢失；这里把 IdentityFrom(ctx)
// 复制到 workCtx，使 WS/AOPService.Connect 连接内的全部消息处理按升级请求的身份
// 访问存储。原有 AfterFunc(ctx, connection.Close) 保证请求 ctx 取消时连接关闭。

package service

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/chainreactors/cyber/agent/provider"
	aop "github.com/chainreactors/cyber/aop"
	"github.com/chainreactors/cyber/pkg/aopconn"
	profile "github.com/chainreactors/cyber/pkg/profile"
)

func (s *Service) providers() *provider.State {
	s.appMu.Lock()
	defer s.appMu.Unlock()
	if s.closing || s.workContext.Err() != nil || s.profile == nil {
		return nil
	}
	providers, _ := s.profile.Providers()
	return providers
}

// swapProfile runs under configGate. Stop admission before cancellation; wait
// without appMu so accepted work can finish its own cleanup.
func (s *Service) swapProfile(next profile.Profile, commit func() error) error {
	if s == nil || next == nil {
		return fmt.Errorf("service and profile are required")
	}
	if !next.Active() {
		return fmt.Errorf("profile is not active")
	}
	s.appMu.Lock()
	if s.closing {
		s.appMu.Unlock()
		return fmt.Errorf("service is closing")
	}
	prev := s.profile
	if prev == next {
		s.appMu.Unlock()
		if commit != nil {
			return commit()
		}
		return nil
	}
	s.stopWork()
	s.appMu.Unlock()
	s.work.Wait()
	if commit != nil {
		if err := commit(); err != nil {
			// The previous profile is still active. Reopen its existing admission
			// gate after a failed file commit; the candidate remains pending.
			s.appMu.Lock()
			s.workContext, s.stopWork = context.WithCancel(context.Background())
			s.appMu.Unlock()
			return err
		}
	}
	if prev != nil {
		if err := prev.Close(context.Background()); err != nil {
			slog.Error("close previous profile", "error", err)
		}
	}
	s.appMu.Lock()
	s.profile = next
	s.workContext, s.stopWork = context.WithCancel(context.Background())
	s.appMu.Unlock()
	return nil
}

// ServeApplication performs Application Endpoint initialization and dispatches
// application business messages through the unified Connection.
func (s *Service) ServeApplication(ctx context.Context, stream aop.EnvelopeStream) error {
	if s == nil || s.api == nil || s.api.Sessions == nil || stream == nil {
		return fmt.Errorf("application AOP stream is unavailable")
	}
	workCtx, admitted := s.beginWork()
	if !admitted {
		return fmt.Errorf("web service is switching or closing")
	}
	defer s.work.Done()
	if identity, ok := IdentityFrom(ctx); ok {
		workCtx = WithIdentity(workCtx, identity)
	}
	connection, err := aopconn.NewConnection(workCtx, stream)
	if err != nil {
		return err
	}
	stopRequest := context.AfterFunc(ctx, connection.Close)
	defer stopRequest()
	s.appMu.Lock()
	p := s.profile
	s.appMu.Unlock()
	if p == nil {
		return s.serveApplication(connection, nil)
	}
	return s.serveApplication(connection, p.RegisterNamespaces)
}
