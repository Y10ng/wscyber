package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// 口令哈希（native/TENANCY.md §6.2）：argon2id m=64MiB t=3 p=2、16 字节盐、32 字节输出，PHC 串
// $argon2id$v=19$m=65536,t=3,p=2$<盐>$<哈希>（无填充标准 base64）。比较用常量时间；
// 校验按哈希串里记录的参数计算（测试可用低参数构造，生产参数不变）。

// Argon2Params 是 argon2id 参数。
type Argon2Params struct {
	Memory  uint32 // KiB
	Time    uint32
	Threads uint8
}

// ProductionParams 是生产参数（§6.2，不做配置项）。
var ProductionParams = Argon2Params{Memory: 64 * 1024, Time: 3, Threads: 2}

// hashParams 是新哈希使用的参数；只有测试经 SetHashParamsForTest 改它。
var (
	paramsMu   sync.RWMutex
	hashParams = ProductionParams
)

// SetHashParamsForTest 临时替换新哈希的参数并返回恢复函数（仅测试用：argon2 生产参数每次 64MiB/数百毫秒）。
func SetHashParamsForTest(p Argon2Params) (restore func()) {
	paramsMu.Lock()
	old := hashParams
	hashParams = p
	paramsMu.Unlock()
	resetDummyHash()
	return func() {
		paramsMu.Lock()
		hashParams = old
		paramsMu.Unlock()
		resetDummyHash()
	}
}

func currentParams() Argon2Params {
	paramsMu.RLock()
	defer paramsMu.RUnlock()
	return hashParams
}

const (
	saltBytes = 16
	keyBytes  = 32
	// PasswordMinRunes / PasswordMaxRunes：口令长度（字符），无复杂度要求（不过度收紧）。
	PasswordMinRunes = 8
	PasswordMaxRunes = 128
)

// hashGate 限制全进程同时进行的哈希计算（每次 64MiB，防内存 DoS）。
var hashGate = make(chan struct{}, 2)

func withHashGate(ctx context.Context, fn func()) error {
	select {
	case hashGate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-hashGate }()
	fn()
	return nil
}

// ErrPasswordRule 是口令不符合规则（长度、与用户名相同）。
var ErrPasswordRule = errors.New("password_rule")

// CheckPasswordRule 校验口令规则：8–128 字符、不能与用户名相同。返回给人看的中文说明。
func CheckPasswordRule(username, password string) error {
	n := utf8.RuneCountInString(password)
	if !utf8.ValidString(password) || n < PasswordMinRunes || n > PasswordMaxRunes {
		return fmt.Errorf("%w：口令须为 %d–%d 个字符", ErrPasswordRule, PasswordMinRunes, PasswordMaxRunes)
	}
	if strings.EqualFold(strings.TrimSpace(password), strings.TrimSpace(username)) {
		return fmt.Errorf("%w：口令不能与用户名相同", ErrPasswordRule)
	}
	return nil
}

// HashPassword 生成 PHC 串（经全进程并发闸门）。
func HashPassword(ctx context.Context, password string) (string, error) {
	salt := make([]byte, saltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	p := currentParams()
	var key []byte
	if err := withHashGate(ctx, func() { key = argon2.IDKey([]byte(password), salt, p.Time, p.Memory, p.Threads, keyBytes) }); err != nil {
		return "", err
	}
	return encodePHC(p, salt, key), nil
}

func encodePHC(p Argon2Params, salt, key []byte) string {
	b64 := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, p.Memory, p.Time, p.Threads, b64.EncodeToString(salt), b64.EncodeToString(key))
}

func decodePHC(encoded string) (Argon2Params, []byte, []byte, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return Argon2Params{}, nil, nil, errors.New("口令哈希格式无效")
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return Argon2Params{}, nil, nil, errors.New("口令哈希版本无效")
	}
	var p Argon2Params
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.Memory, &p.Time, &p.Threads); err != nil || p.Memory == 0 || p.Time == 0 || p.Threads == 0 ||
		p.Memory > 1<<20 || p.Time > 16 {
		return Argon2Params{}, nil, nil, errors.New("口令哈希参数无效")
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) < 8 {
		return Argon2Params{}, nil, nil, errors.New("口令哈希盐无效")
	}
	key, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(key) < 16 {
		return Argon2Params{}, nil, nil, errors.New("口令哈希值无效")
	}
	return p, salt, key, nil
}

// VerifyPassword 常量时间比较口令与 PHC 串；哈希串无效时按不匹配处理（仍计算一次假哈希，等时）。
func VerifyPassword(ctx context.Context, encoded, password string) (bool, error) {
	p, salt, want, err := decodePHC(encoded)
	if err != nil {
		encoded = dummyHash()
		p, salt, want, _ = decodePHC(encoded)
		_ = withHashGate(ctx, func() { argon2.IDKey([]byte(password), salt, p.Time, p.Memory, p.Threads, uint32(len(want))) })
		return false, ctx.Err()
	}
	var got []byte
	if err := withHashGate(ctx, func() { got = argon2.IDKey([]byte(password), salt, p.Time, p.Memory, p.Threads, uint32(len(want))) }); err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// 用户不存在时也跑一次哈希（等时）：用当前参数的一个固定假哈希。
var (
	dummyMu  sync.Mutex
	dummyPHC string
)

func dummyHash() string {
	dummyMu.Lock()
	defer dummyMu.Unlock()
	if dummyPHC == "" {
		salt := make([]byte, saltBytes)
		_, _ = rand.Read(salt)
		key := make([]byte, keyBytes)
		_, _ = rand.Read(key)
		dummyPHC = encodePHC(currentParams(), salt, key)
	}
	return dummyPHC
}

func resetDummyHash() {
	dummyMu.Lock()
	dummyPHC = ""
	dummyMu.Unlock()
}

// burnDummy 对不存在的用户做一次等时校验（结果恒为 false）。
func burnDummy(ctx context.Context, password string) {
	_, _ = VerifyPassword(ctx, dummyHash(), password)
}
