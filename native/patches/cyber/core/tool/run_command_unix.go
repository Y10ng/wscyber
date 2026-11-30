//go:build !windows

// wscyber overlay（native/patches/README.md，P8 节点隔离）：与上游相比只改两处——启动前调用
// PrepareNodeCommand（配置了节点用户时换身份，见 node_identity.go），取消时用 KillNodeProcessGroup 结束整组
// （sudo 形态下 Hub 无权直接向节点用户进程发信号）；未配置节点用户时两者与上游行为相同。

package tool

import (
	"context"
	"os/exec"
	"syscall"
)

func runExternalCommand(ctx context.Context, cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	PrepareNodeCommand(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(stopped)
		KillNodeProcessGroup(cmd.Process.Pid)
	})
	err := cmd.Wait()
	if !stop() {
		<-stopped
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
