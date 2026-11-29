package auth

import (
	"sync"
	"time"
)

// 失败限速（TENANCY §6.2，进程内、单实例）：
//   - 按用户名：连续 5 次失败锁 15 分钟（锁内正确口令也拒，429 + Retry-After）；成功清零；
//   - 按来源地址（RemoteAddr 的主机部分）：15 分钟窗口内 50 次失败即拒（反向代理后来源相同，故放宽）。
const (
	UserFailureLimit  = 5
	UserLockDuration  = 15 * time.Minute
	AddrFailureLimit  = 50
	AddrFailureWindow = 15 * time.Minute
	limiterMaxEntries = 10000
)

type userFailures struct {
	count       int
	lockedUntil time.Time
}

type limiter struct {
	mu    sync.Mutex
	users map[string]*userFailures
	addrs map[string][]time.Time
}

func newLimiter() *limiter {
	return &limiter{users: map[string]*userFailures{}, addrs: map[string][]time.Time{}}
}

// blocked 返回仍需等待的时长（>0 即拒绝）。
func (l *limiter) blocked(username, addr string, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if f := l.users[username]; f != nil && now.Before(f.lockedUntil) {
		return f.lockedUntil.Sub(now)
	}
	recent := l.recentLocked(addr, now)
	if len(recent) >= AddrFailureLimit {
		return recent[0].Add(AddrFailureWindow).Sub(now)
	}
	return 0
}

func (l *limiter) recentLocked(addr string, now time.Time) []time.Time {
	list := l.addrs[addr]
	cut := 0
	for cut < len(list) && now.Sub(list[cut]) >= AddrFailureWindow {
		cut++
	}
	list = list[cut:]
	if len(list) == 0 {
		delete(l.addrs, addr)
	} else {
		l.addrs[addr] = list
	}
	return list
}

// fail 记一次失败；返回本次是否触发了用户名锁定。
func (l *limiter) fail(username, addr string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pruneLocked(now)
	l.addrs[addr] = append(l.recentLocked(addr, now), now)
	f := l.users[username]
	if f == nil {
		f = &userFailures{}
		l.users[username] = f
	}
	if !f.lockedUntil.IsZero() && !now.Before(f.lockedUntil) {
		f.count, f.lockedUntil = 0, time.Time{} // 锁已到期：重新计数
	}
	f.count++
	if f.count >= UserFailureLimit && f.lockedUntil.IsZero() {
		f.lockedUntil = now.Add(UserLockDuration)
		return true
	}
	return false
}

func (l *limiter) success(username string) {
	l.mu.Lock()
	delete(l.users, username)
	l.mu.Unlock()
}

// pruneLocked 在表过大时丢弃已过期项（防内存增长）。
func (l *limiter) pruneLocked(now time.Time) {
	if len(l.users)+len(l.addrs) < limiterMaxEntries {
		return
	}
	for name, f := range l.users {
		if f.lockedUntil.IsZero() || !now.Before(f.lockedUntil) {
			delete(l.users, name)
		}
	}
	for addr := range l.addrs {
		l.recentLocked(addr, now)
	}
}
