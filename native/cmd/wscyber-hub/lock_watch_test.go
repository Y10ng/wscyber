package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"wscyber/native/pgschema"
)

type fakeInstanceLockChecker struct {
	checks  chan error
	checked chan struct{}
}

func (c *fakeInstanceLockChecker) Check(context.Context) error {
	err := <-c.checks
	c.checked <- struct{}{}
	return err
}

func TestWatchInstanceLockRetriesAndStopsAfterThreeFailures(t *testing.T) {
	checker := &fakeInstanceLockChecker{checks: make(chan error), checked: make(chan struct{})}
	lost := make(chan error, 1)
	stop := watchInstanceLock(t.Context(), checker, time.Millisecond, func(err error) { lost <- err })
	defer stop()
	transient := fmt.Errorf("检查单实例锁: %w", context.DeadlineExceeded)
	for attempt := 1; attempt <= 2; attempt++ {
		checker.checks <- transient
		<-checker.checked
		select {
		case err := <-lost:
			t.Fatalf("第 %d 次瞬时错误不应停服: %v", attempt, err)
		default:
		}
	}
	checker.checks <- transient
	<-checker.checked
	select {
	case err := <-lost:
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, pgschema.ErrInstanceLockLost) {
			t.Fatalf("连续失败应保留原错误且不是锁丢失哨兵: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("第三次连续失败后未停止")
	}
}

func TestWatchInstanceLockStopsImmediatelyOnConfirmedLoss(t *testing.T) {
	checker := &fakeInstanceLockChecker{checks: make(chan error), checked: make(chan struct{})}
	lost := make(chan error, 1)
	stop := watchInstanceLock(t.Context(), checker, time.Millisecond, func(err error) { lost <- err })
	defer stop()
	checker.checks <- fmt.Errorf("复查锁状态: %w", pgschema.ErrInstanceLockLost)
	<-checker.checked
	select {
	case err := <-lost:
		if !errors.Is(err, pgschema.ErrInstanceLockLost) {
			t.Fatalf("丢失原因未保留: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("确认锁丢失后未立即停止")
	}
}

func TestWatchInstanceLockSuccessResetsFailureCount(t *testing.T) {
	checker := &fakeInstanceLockChecker{checks: make(chan error), checked: make(chan struct{})}
	lost := make(chan error, 1)
	stop := watchInstanceLock(t.Context(), checker, time.Millisecond, func(err error) { lost <- err })
	defer stop()
	badConnection := fmt.Errorf("检查单实例锁: %w", driver.ErrBadConn)
	for _, err := range []error{badConnection, badConnection, nil, badConnection, badConnection, nil, nil} {
		checker.checks <- err
		<-checker.checked
		select {
		case cause := <-lost:
			t.Fatalf("成功检查未清零连续失败计数: %v", cause)
		default:
		}
	}
}

func TestWatchInstanceLockStopCancelsWithoutCallingLost(t *testing.T) {
	checker := &fakeInstanceLockChecker{checks: make(chan error), checked: make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	lost := make(chan error, 1)
	stop := watchInstanceLock(ctx, checker, time.Millisecond, func(err error) { lost <- err })
	checker.checks <- fmt.Errorf("检查单实例锁: %w", sql.ErrConnDone)
	<-checker.checked
	cancel()
	stop()
	select {
	case err := <-lost:
		t.Fatalf("正常关闭不应报告锁故障: %v", err)
	default:
	}
}

func TestWatchInstanceLockLogsRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	oldNotices := notices
	t.Cleanup(func() { cancel(); notices = oldNotices })
	var text lockedBuffer
	notices = &text
	checker := &fakeInstanceLockChecker{checks: make(chan error), checked: make(chan struct{})}
	watchInstanceLock(ctx, checker, time.Millisecond, func(error) {})
	checker.checks <- errors.New("synthetic transient failure")
	<-checker.checked
	deadline := time.Now().Add(time.Second)
	for {
		if got := text.String(); strings.Contains(got, "单实例锁检查失败，稍后重试") && strings.Contains(got, "1/3") {
			cancel()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("重试日志: %q", text.String())
		}
		time.Sleep(time.Millisecond)
	}
}
