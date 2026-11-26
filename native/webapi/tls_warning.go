package webapi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"sync"
	"time"

	"github.com/uptrace/bun"
)

// HTTPS 证书放宽（PX1b，native/RUNNING.md §6）：路径 A（webapi_http / 越权对比 / 一键重放）与测试连通在
// 目标证书不受信（含自签、AIA 补链后仍不受信或补链未完成）、过期、主机名不符时照常完成握手并发送，
// 把问题如实标在证据上（旁表 webapi_record_tls_warning）。能补全的缺链仍视为受信、不标注；
// 握手本身失败（协议/超时/上层截止）仍按原分类失败。没有“严格模式”开关。

const (
	tlsWarnUnknownAuthority = "tls_unknown_authority"
	tlsWarnExpired          = "tls_expired"
	tlsWarnHostnameMismatch = "tls_hostname_mismatch"
	tlsWarnOther            = "tls_other"
)

var tlsWarningLabels = map[string]string{
	tlsWarnUnknownAuthority: "签发者不受信任或自签名",
	tlsWarnExpired:          "证书已过期或尚未生效",
	tlsWarnHostnameMismatch: "证书主机名与目标不符",
	tlsWarnOther:            "其它证书问题",
}

// tlsWarningSummaryRunes 限制证书主题/签发者摘要长度（来自目标，属目标可控输入）。
const tlsWarningSummaryRunes = 200

// TLSWarning 是证据上的 tls_warning：{category, subject, issuer, not_after}。
type TLSWarning struct {
	Category string `json:"category"`
	Subject  string `json:"subject"`
	Issuer   string `json:"issuer"`
	NotAfter string `json:"not_after"`
}

// tlsWarningNote 是工具结果前置的固定提示与测试连通 tls 阶段的 reason。
func tlsWarningNote(category string) string {
	return "注意：目标证书未通过校验（" + tlsWarningLabels[category] + "），已按不校验继续发送"
}

func tlsWarningStageReason(category string) string {
	return category + "：目标证书未通过校验（" + tlsWarningLabels[category] + "），已继续"
}

// tlsWarningCategory 把证书校验错误归为固定类别。
func tlsWarningCategory(err error) string {
	var authority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	var incomplete *tlsChainIncompleteError
	switch {
	case errors.As(err, &hostname):
		return tlsWarnHostnameMismatch
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return tlsWarnExpired
	case errors.As(err, &authority), errors.As(err, &incomplete):
		return tlsWarnUnknownAuthority
	}
	return tlsWarnOther
}

func newTLSWarning(err error, certs []*x509.Certificate) *TLSWarning {
	warning := &TLSWarning{Category: tlsWarningCategory(err)}
	if len(certs) > 0 {
		leaf := certs[0]
		warning.Subject = capRunes(oneLine(leaf.Subject.String()), tlsWarningSummaryRunes)
		warning.Issuer = capRunes(oneLine(leaf.Issuer.String()), tlsWarningSummaryRunes)
		warning.NotAfter = leaf.NotAfter.UTC().Format(time.RFC3339)
	}
	return warning
}

// lenientVerify 包装严格校验：通过返回 (nil, nil)；证书问题返回 (warning, nil) 让握手继续；
// 补链未完成且握手上下文已结束（上层截止/取消）时仍返回原错误（握手本就无法完成，保持原分类）。
func lenientVerify(ctx context.Context, err error, certs []*x509.Certificate) (*TLSWarning, error) {
	if err == nil {
		return nil, nil
	}
	var incomplete *tlsChainIncompleteError
	if errors.As(err, &incomplete) && ctx.Err() != nil {
		return nil, err
	}
	return newTLSWarning(err, certs), nil
}

// verifyStandard：测试连通用的标准校验（roots=nil 为系统根库，不补链）。
func verifyStandard(roots *x509.CertPool, host string, now time.Time, certs []*x509.Certificate) error {
	if len(certs) == 0 {
		return &tls.CertificateVerificationError{Err: errors.New("tls: server sent no certificate")}
	}
	intermediates := x509.NewCertPool()
	for _, cert := range certs[1:] {
		intermediates.AddCert(cert)
	}
	_, err := certs[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, DNSName: host, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	return wrapVerification(certs, err)
}

// tlsWarningBox 收握手期间的证书标注（每次发送一个；DisableKeepAlives，每次发送只握手一次）。
type tlsWarningBox struct {
	mu      sync.Mutex
	warning *TLSWarning
}

func (b *tlsWarningBox) set(warning *TLSWarning) {
	if b == nil || warning == nil {
		return
	}
	b.mu.Lock()
	b.warning = warning
	b.mu.Unlock()
}

func (b *tlsWarningBox) get() *TLSWarning {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.warning
}

// ---- 存储 ----

// recordTLSWarningModel 是证据（webapi_requests）的证书标注旁表（迁移 0005）；无问题不写。
type recordTLSWarningModel struct {
	bun.BaseModel `bun:"table:webapi_record_tls_warning,alias:webapi_record_tls_warning"`

	RecordID  string `bun:"record_id,pk"`
	TaskID    string `bun:"task_id,notnull"`
	Category  string `bun:"category,notnull"`
	Subject   string `bun:"subject,notnull"`
	Issuer    string `bun:"issuer,notnull"`
	NotAfter  string `bun:"not_after,notnull"`
	CreatedAt string `bun:"created_at,notnull"`
}

func insertRecordTLSWarningTx(ctx context.Context, tx bun.Tx, recordID, taskID string, warning *TLSWarning) error {
	if warning == nil {
		return nil
	}
	model := &recordTLSWarningModel{RecordID: recordID, TaskID: taskID, Category: warning.Category, Subject: warning.Subject, Issuer: warning.Issuer, NotAfter: warning.NotAfter, CreatedAt: nowRFC3339()}
	_, err := tx.NewInsert().Model(model).On("CONFLICT (record_id) DO NOTHING").Exec(ctx)
	return err
}

func (s *taskStore) insertRecordTLSWarning(ctx context.Context, recordID, taskID string, warning *TLSWarning) error {
	if warning == nil {
		return nil
	}
	return s.write(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return insertRecordTLSWarningTx(ctx, tx, recordID, taskID, warning)
	})
}

// recordTLSWarnings 批量读证书标注：record_id → TLSWarning；无标注不在 map 里。
func (s *taskStore) recordTLSWarnings(ctx context.Context, ids []string) (map[string]*TLSWarning, error) {
	out := map[string]*TLSWarning{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []recordTLSWarningModel
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewSelect().Model(&rows).Where("record_id IN (?)", bun.In(ids)).Scan(ctx)
	})
	for _, row := range rows {
		out[row.RecordID] = &TLSWarning{Category: row.Category, Subject: row.Subject, Issuer: row.Issuer, NotAfter: row.NotAfter}
	}
	return out, err
}
