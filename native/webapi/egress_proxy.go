package webapi

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/uptrace/bun"
)

// 出口代理（PX1，契约 native/PROXY.md）：代理配置档、全局默认、资产/任务出口设置与生效值解析。
// 生效值 = 任务设置 → 资产设置 → 全局默认，每次连接现查（不缓存），所以配置写入后下一次连接即生效。
// 只代理测试目标流量（requestRecorder.send 与全工具出口 ProxyHub 上游，见 egress_dial.go）。

const (
	egressModeInherit = "inherit"
	egressModeDirect  = "direct"
	egressModeProxy   = "proxy"

	egressSettingsID = "default"

	recordKindRequest    = "request"     // webapi_requests（webapi_http / 越权对比 / 一键重放）
	recordKindEgressFlow = "egress_flow" // webapi_egress_flows（终端 / 浏览器 / 爬虫）

	maxProxyNameRunes = 128
	maxProxyHost      = 253
	maxProxyUsername  = 255
	maxProxyPassword  = 255
	maxProxyNote      = 2000
)

// proxyTypes 是可配置的代理类型（与 0004 CHECK 一致）→ proxyclient URL scheme。
var proxyTypes = map[string]string{
	"http": "http", "https": "https", "socks4": "socks4", "socks4a": "socks4a", "socks5": "socks5", "socks5_tls": "socks5+tls",
}

type proxyModel struct {
	bun.BaseModel `bun:"table:webapi_proxies,alias:webapi_proxy"`

	ID           string `bun:"id,pk"`
	Name         string `bun:"name,notnull"`
	Type         string `bun:"type,notnull"`
	Host         string `bun:"host,notnull"`
	Port         int64  `bun:"port,notnull"`
	Username     string `bun:"username,notnull"`
	SecretCipher string `bun:"secret_cipher,type:text,notnull"`
	Note         string `bun:"note,type:text,notnull"`
	CreatedAt    string `bun:"created_at,notnull"`
	UpdatedAt    string `bun:"updated_at,notnull"`
}

// egressSettingsModel 是全局默认（单行 id=default）；DefaultProxyID 空串＝直连。
type egressSettingsModel struct {
	bun.BaseModel `bun:"table:webapi_egress_settings,alias:webapi_egress_setting"`

	ID             string `bun:"id,pk"`
	DefaultProxyID string `bun:"default_proxy_id,notnull"`
	UpdatedAt      string `bun:"updated_at,notnull"`
}

// assetEgressModel / taskEgressModel：无行＝inherit；有行 mode 为 direct 或 proxy。
type assetEgressModel struct {
	bun.BaseModel `bun:"table:webapi_asset_egress,alias:webapi_asset_egress"`

	AssetID   string `bun:"asset_id,pk"`
	Mode      string `bun:"mode,notnull"`
	ProxyID   string `bun:"proxy_id,notnull"`
	UpdatedAt string `bun:"updated_at,notnull"`
}

type taskEgressModel struct {
	bun.BaseModel `bun:"table:webapi_task_egress,alias:webapi_task_egress"`

	TaskID    string `bun:"task_id,pk"`
	Mode      string `bun:"mode,notnull"`
	ProxyID   string `bun:"proxy_id,notnull"`
	UpdatedAt string `bun:"updated_at,notnull"`
}

// recordEgressProxyModel 是记录的代理标注（直连不写）；名称/类型为写入时快照。
type recordEgressProxyModel struct {
	bun.BaseModel `bun:"table:webapi_record_egress_proxy,alias:webapi_record_egress_proxy"`

	RecordKind string `bun:"record_kind,pk"`
	RecordID   string `bun:"record_id,pk"`
	TaskID     string `bun:"task_id,notnull"`
	ProxyID    string `bun:"proxy_id,notnull"`
	ProxyName  string `bun:"proxy_name,notnull"`
	ProxyType  string `bun:"proxy_type,notnull"`
	CreatedAt  string `bun:"created_at,notnull"`
}

// EgressSetting 是资产/任务接口里的 egress_proxy：{mode, proxy_id}；proxy_id 仅 mode=proxy 时非空。
type EgressSetting struct {
	Mode    string  `json:"mode"`
	ProxyID *string `json:"proxy_id"`
}

// EgressEffective 是任务接口附带的生效值（只读）：mode 为 direct 或 proxy，source 指出取自哪一级。
type EgressEffective struct {
	Mode   string           `json:"mode"`
	Source string           `json:"source"` // task | asset | global
	Proxy  *EgressProxyMark `json:"proxy"`
}

// EgressProxyMark 是记录/生效值上的代理标注 {id, name, type}。
type EgressProxyMark struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

func inheritSetting() EgressSetting { return EgressSetting{Mode: egressModeInherit} }

func settingOf(mode, proxyID string) EgressSetting {
	if mode == egressModeProxy {
		id := proxyID
		return EgressSetting{Mode: mode, ProxyID: &id}
	}
	return EgressSetting{Mode: mode}
}

func (s EgressSetting) proxyID() string {
	if s.ProxyID == nil {
		return ""
	}
	return *s.ProxyID
}

// validateEgressSetting 规范化输入的 egress_proxy；allowInherit=false 用于全局（只有 direct|proxy）。
func validateEgressSetting(input *EgressSetting, allowInherit bool) (EgressSetting, error) {
	if input == nil {
		return EgressSetting{}, errors.New("egress_proxy 不能为空")
	}
	mode := strings.TrimSpace(input.Mode)
	switch mode {
	case egressModeInherit:
		if !allowInherit {
			return EgressSetting{}, errors.New("egress_proxy.mode 只能是 direct 或 proxy")
		}
		if input.proxyID() != "" {
			return EgressSetting{}, errors.New("egress_proxy.mode=inherit 时不能给 proxy_id")
		}
		return inheritSetting(), nil
	case egressModeDirect:
		if input.proxyID() != "" {
			return EgressSetting{}, errors.New("egress_proxy.mode=direct 时不能给 proxy_id")
		}
		return EgressSetting{Mode: egressModeDirect}, nil
	case egressModeProxy:
		id := strings.TrimSpace(input.proxyID())
		if id == "" || validPathID(id) != nil {
			return EgressSetting{}, errors.New("egress_proxy.mode=proxy 时 proxy_id 必须是已有代理档 id")
		}
		return settingOf(egressModeProxy, id), nil
	}
	return EgressSetting{}, errors.New("egress_proxy.mode 只能是 inherit、direct 或 proxy")
}

var errEgressProxyMissing = errors.New("egress_proxy.proxy_id 指向的代理档不存在")

func proxyExistsTx(ctx context.Context, db bun.IDB, id string) (bool, error) {
	return db.NewSelect().Model((*proxyModel)(nil)).Where("id = ?", id).Exists(ctx)
}

// putTaskEgressTx / putAssetEgressTx 在调用方写事务里保存设置：inherit 删行；proxy 须引用已有代理档。
func putTaskEgressTx(ctx context.Context, tx bun.Tx, taskID string, setting EgressSetting) error {
	if setting.Mode == egressModeInherit {
		_, err := tx.NewDelete().Model((*taskEgressModel)(nil)).Where("task_id = ?", taskID).Exec(ctx)
		return err
	}
	if setting.Mode == egressModeProxy {
		ok, err := proxyExistsTx(ctx, tx, setting.proxyID())
		if err != nil {
			return err
		}
		if !ok {
			return errEgressProxyMissing
		}
	}
	model := &taskEgressModel{TaskID: taskID, Mode: setting.Mode, ProxyID: setting.proxyID(), UpdatedAt: nowRFC3339()}
	_, err := tx.NewInsert().Model(model).On("CONFLICT (task_id) DO UPDATE").Set("mode = EXCLUDED.mode, proxy_id = EXCLUDED.proxy_id, updated_at = EXCLUDED.updated_at").Exec(ctx)
	return err
}

func putAssetEgressTx(ctx context.Context, tx bun.Tx, assetID string, setting EgressSetting) error {
	if setting.Mode == egressModeInherit {
		_, err := tx.NewDelete().Model((*assetEgressModel)(nil)).Where("asset_id = ?", assetID).Exec(ctx)
		return err
	}
	if setting.Mode == egressModeProxy {
		ok, err := proxyExistsTx(ctx, tx, setting.proxyID())
		if err != nil {
			return err
		}
		if !ok {
			return errEgressProxyMissing
		}
	}
	model := &assetEgressModel{AssetID: assetID, Mode: setting.Mode, ProxyID: setting.proxyID(), UpdatedAt: nowRFC3339()}
	_, err := tx.NewInsert().Model(model).On("CONFLICT (asset_id) DO UPDATE").Set("mode = EXCLUDED.mode, proxy_id = EXCLUDED.proxy_id, updated_at = EXCLUDED.updated_at").Exec(ctx)
	return err
}

func taskEgressTx(ctx context.Context, db bun.IDB, taskID string) (EgressSetting, error) {
	row, err := findOptional[taskEgressModel](ctx, db, "task_id = ?", taskID)
	if err != nil || row == nil {
		return inheritSetting(), err
	}
	return settingOf(row.Mode, row.ProxyID), nil
}

func assetEgressTx(ctx context.Context, db bun.IDB, assetID string) (EgressSetting, error) {
	row, err := findOptional[assetEgressModel](ctx, db, "asset_id = ?", assetID)
	if err != nil || row == nil {
		return inheritSetting(), err
	}
	return settingOf(row.Mode, row.ProxyID), nil
}

func (s *taskStore) taskEgress(ctx context.Context, taskID string) (EgressSetting, error) {
	return readValue(ctx, s, func(ctx context.Context, db bun.IDB) (EgressSetting, error) { return taskEgressTx(ctx, db, taskID) })
}

func (s *taskStore) assetEgress(ctx context.Context, assetID string) (EgressSetting, error) {
	return readValue(ctx, s, func(ctx context.Context, db bun.IDB) (EgressSetting, error) { return assetEgressTx(ctx, db, assetID) })
}

// assetEgressMap 批量读资产设置（资产列表用）；未设置的资产不在 map 里（＝inherit）。
func (s *taskStore) assetEgressMap(ctx context.Context, assetIDs []string) (map[string]EgressSetting, error) {
	out := map[string]EgressSetting{}
	if len(assetIDs) == 0 {
		return out, nil
	}
	var rows []assetEgressModel
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewSelect().Model(&rows).Where("asset_id IN (?)", bun.In(assetIDs)).Scan(ctx)
	})
	for _, row := range rows {
		out[row.AssetID] = settingOf(row.Mode, row.ProxyID)
	}
	return out, err
}

func egressSettingsTx(ctx context.Context, db bun.IDB) (*egressSettingsModel, error) {
	return findOptional[egressSettingsModel](ctx, db, "id = ? AND "+currentTenantClause, egressSettingsID)
}

// ---- 生效值 ----

// resolvedProxy 是一次连接要用的代理（含解密后的口令，只在内存里，不进日志/响应/审计）。
type resolvedProxy struct {
	ID, Name, Type, Host string
	Port                 int
	Username, Password   string
}

func (p *resolvedProxy) mark() *EgressProxyMark {
	if p == nil {
		return nil
	}
	return &EgressProxyMark{ID: p.ID, Name: p.Name, Type: p.Type}
}

func (p *resolvedProxy) address() string { return net.JoinHostPort(p.Host, strconv.Itoa(p.Port)) }

// egressDecision 是某次连接的生效值：Proxy 为空＝直连。
type egressDecision struct {
	Source string // task | asset | global
	Proxy  *resolvedProxy
}

func (d *egressDecision) effective() EgressEffective {
	out := EgressEffective{Mode: egressModeDirect, Source: d.Source}
	if d.Proxy != nil {
		out.Mode, out.Proxy = egressModeProxy, d.Proxy.mark()
	}
	return out
}

var errEgressConfigUnavailable = errors.New("出口代理配置不可用")

// egressChoice 是解析链的结果（不含口令）：proxyID 为空＝直连。
type egressChoice struct {
	source  string
	proxyID string
}

// egressChoiceTx 按 任务 → 资产 → 全局 解析；taskID 为空（普通对话）直接取全局。
func egressChoiceTx(ctx context.Context, db bun.IDB, taskID string) (egressChoice, error) {
	if taskID != "" {
		setting, err := taskEgressTx(ctx, db, taskID)
		if err != nil {
			return egressChoice{}, err
		}
		if setting.Mode != egressModeInherit {
			return egressChoice{source: "task", proxyID: setting.proxyID()}, nil
		}
		var assetID string
		err = db.QueryRowContext(ctx, `SELECT asset_id FROM webapi_asset_tasks WHERE task_id = ?`, taskID).Scan(&assetID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return egressChoice{}, err
		}
		if assetID != "" {
			setting, err := assetEgressTx(ctx, db, assetID)
			if err != nil {
				return egressChoice{}, err
			}
			if setting.Mode != egressModeInherit {
				return egressChoice{source: "asset", proxyID: setting.proxyID()}, nil
			}
		}
	}
	settings, err := egressSettingsTx(ctx, db)
	if err != nil {
		return egressChoice{}, err
	}
	choice := egressChoice{source: "global"}
	if settings != nil {
		choice.proxyID = settings.DefaultProxyID
	}
	return choice, nil
}

// resolveEgress 现查一次生效值并解密口令。任何读取/解密失败都返回 errEgressConfigUnavailable
// （调用方按 fail-closed 处理：不发送、不回落直连）。
func (s *taskStore) resolveEgress(ctx context.Context, secrets *secretBox, taskID string) (*egressDecision, error) {
	var choice egressChoice
	var proxy *proxyModel
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		var err error
		if choice, err = egressChoiceTx(ctx, db, taskID); err != nil || choice.proxyID == "" {
			return err
		}
		proxy, err = findOptional[proxyModel](ctx, db, "id = ?", choice.proxyID)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("%w: 读取设置失败", errEgressConfigUnavailable)
	}
	decision := &egressDecision{Source: choice.source}
	if choice.proxyID == "" {
		return decision, nil
	}
	if proxy == nil {
		return nil, fmt.Errorf("%w: 代理档不存在", errEgressConfigUnavailable)
	}
	resolved, err := resolveProxyModel(proxy, secrets)
	if err != nil {
		return nil, err
	}
	decision.Proxy = resolved
	return decision, nil
}

func resolveProxyModel(proxy *proxyModel, secrets *secretBox) (*resolvedProxy, error) {
	resolved := &resolvedProxy{ID: proxy.ID, Name: proxy.Name, Type: proxy.Type, Host: proxy.Host, Port: int(proxy.Port), Username: proxy.Username}
	if proxy.SecretCipher != "" {
		if secrets == nil {
			return nil, fmt.Errorf("%w: 无法解密口令", errEgressConfigUnavailable)
		}
		aead, err := secrets.load(false)
		if err != nil {
			return nil, fmt.Errorf("%w: 无法解密口令", errEgressConfigUnavailable)
		}
		password, err := openProxySecret(aead, proxy.ID, proxy.SecretCipher)
		if err != nil {
			return nil, fmt.Errorf("%w: 无法解密口令", errEgressConfigUnavailable)
		}
		resolved.Password = password
	}
	return resolved, nil
}

// taskEgressView 是任务接口附带的 egress_proxy 与 egress_effective。
func (s *taskStore) taskEgressView(ctx context.Context, taskID string) (EgressSetting, *EgressEffective, error) {
	var setting EgressSetting
	var choice egressChoice
	var proxy *proxyModel
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		var err error
		if setting, err = taskEgressTx(ctx, db, taskID); err != nil {
			return err
		}
		if choice, err = egressChoiceTx(ctx, db, taskID); err != nil || choice.proxyID == "" {
			return err
		}
		proxy, err = findOptional[proxyModel](ctx, db, "id = ?", choice.proxyID)
		return err
	})
	if err != nil {
		return EgressSetting{}, nil, err
	}
	effective := &EgressEffective{Mode: egressModeDirect, Source: choice.source}
	if proxy != nil {
		effective.Mode, effective.Proxy = egressModeProxy, &EgressProxyMark{ID: proxy.ID, Name: proxy.Name, Type: proxy.Type}
	}
	return setting, effective, nil
}

// ---- 代理档 ----

func proxySecretAAD(id string) []byte { return []byte("proxy:" + id) }

func sealProxySecret(aead cipher.AEAD, id, plain string) (string, error) {
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := aead.Seal(nonce, nonce, []byte(plain), proxySecretAAD(id))
	return secretCipherV1 + base64.StdEncoding.EncodeToString(sealed), nil
}

func openProxySecret(aead cipher.AEAD, id, stored string) (string, error) {
	if !strings.HasPrefix(stored, secretCipherV1) {
		return "", errSecretDecrypt
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, secretCipherV1))
	if err != nil || len(raw) < aead.NonceSize() {
		return "", errSecretDecrypt
	}
	plain, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], proxySecretAAD(id))
	if err != nil {
		return "", errSecretDecrypt
	}
	return string(plain), nil
}

func newProxyID() string { return "px-" + newSessionID() }

// ProxyView 是代理档接口视图：口令只给 has_password。
type ProxyView struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Type        string          `json:"type"`
	Host        string          `json:"host"`
	Port        int64           `json:"port"`
	Username    string          `json:"username"`
	HasPassword bool            `json:"has_password"`
	Note        string          `json:"note"`
	IsDefault   bool            `json:"is_default"`
	References  ProxyReferences `json:"references"`
	CreatedAt   string          `json:"created_at"`
	UpdatedAt   string          `json:"updated_at"`
}

// ProxyReferences 是引用计数（删除前检查；is_default 另见 ProxyView.IsDefault）。
type ProxyReferences struct {
	Assets int `json:"assets"`
	Tasks  int `json:"tasks"`
}

func proxyView(model *proxyModel, defaultID string, refs ProxyReferences) ProxyView {
	return ProxyView{ID: model.ID, Name: model.Name, Type: model.Type, Host: model.Host, Port: model.Port, Username: model.Username,
		HasPassword: model.SecretCipher != "", Note: model.Note, IsDefault: model.ID == defaultID && defaultID != "", References: refs,
		CreatedAt: model.CreatedAt, UpdatedAt: model.UpdatedAt}
}

// proxyReferencesTx 统计引用（资产/任务设置）；返回全部代理的计数。代理档是租户共享对象（TENANCY §15.4）：
// 以 system(当前租户) 统计全租户的引用（含同事的资产/任务），只回计数不回明细——否则普通用户删得掉被同事引用的代理档。
func proxyReferencesTx(ctx context.Context, db bun.IDB) (map[string]ProxyReferences, error) {
	out := map[string]ProxyReferences{}
	err := tenantWideTx(ctx, db, func() error {
		return scanRows(db.QueryContext(ctx, `SELECT proxy_id, 'asset', count(*) FROM webapi_asset_egress WHERE proxy_id <> '' GROUP BY proxy_id
UNION ALL SELECT proxy_id, 'task', count(*) FROM webapi_task_egress WHERE proxy_id <> '' GROUP BY proxy_id`))(func(rows *sql.Rows) error {
			var id, kind string
			var count int
			if err := rows.Scan(&id, &kind, &count); err != nil {
				return err
			}
			refs := out[id]
			if kind == "asset" {
				refs.Assets = count
			} else {
				refs.Tasks = count
			}
			out[id] = refs
			return nil
		})
	})
	return out, err
}

func (s *taskStore) listProxies(ctx context.Context) ([]ProxyView, string, error) {
	var views []ProxyView
	defaultID := ""
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		var models []proxyModel
		if err := db.NewSelect().Model(&models).OrderExpr(`name COLLATE "C" ASC, id COLLATE "C" ASC`).Scan(ctx); err != nil {
			return err
		}
		settings, err := egressSettingsTx(ctx, db)
		if err != nil {
			return err
		}
		if settings != nil {
			defaultID = settings.DefaultProxyID
		}
		refs, err := proxyReferencesTx(ctx, db)
		if err != nil {
			return err
		}
		views = make([]ProxyView, 0, len(models))
		for i := range models {
			views = append(views, proxyView(&models[i], defaultID, refs[models[i].ID]))
		}
		return nil
	})
	return views, defaultID, err
}

func (s *taskStore) proxyByID(ctx context.Context, id string) (*proxyModel, error) {
	return readOptional[proxyModel](ctx, s, "id = ?", id)
}

func (s *taskStore) proxyViewByID(ctx context.Context, id string) (*ProxyView, error) {
	var view *ProxyView
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		model, err := findOptional[proxyModel](ctx, db, "id = ?", id)
		if err != nil || model == nil {
			return err
		}
		settings, err := egressSettingsTx(ctx, db)
		if err != nil {
			return err
		}
		refs, err := proxyReferencesTx(ctx, db)
		if err != nil {
			return err
		}
		defaultID := ""
		if settings != nil {
			defaultID = settings.DefaultProxyID
		}
		v := proxyView(model, defaultID, refs[id])
		view = &v
		return nil
	})
	return view, err
}

var (
	errProxyNameTaken = errors.New("代理名称已被使用")
	errProxyNotFound  = errors.New("代理档不存在")
)

// proxyInUseError：被资产/任务引用或为全局默认时禁止删除（409）。
type proxyInUseError struct {
	refs      ProxyReferences
	isDefault bool
}

func (e *proxyInUseError) Error() string {
	parts := []string{}
	if e.refs.Assets > 0 {
		parts = append(parts, fmt.Sprintf("%d 个资产", e.refs.Assets))
	}
	if e.refs.Tasks > 0 {
		parts = append(parts, fmt.Sprintf("%d 个任务", e.refs.Tasks))
	}
	if e.isDefault {
		parts = append(parts, "全局默认")
	}
	return "代理档仍被引用（" + strings.Join(parts, "、") + "），不能删除；先改为其它出口设置"
}

func proxyNameTakenTx(ctx context.Context, db bun.IDB, name, exceptID string) (bool, error) {
	return db.NewSelect().Model((*proxyModel)(nil)).Where("name = ? AND id <> ?", name, exceptID).Exists(ctx)
}

// saveProxy 新建（create=true）或整份替换可编辑字段；password 为 nil 保留原口令（新建为未设置）。
// 返回保存前的行（新建为 nil）。
func (s *taskStore) saveProxy(ctx context.Context, model proxyModel, create bool, secretCipher *string) (*proxyModel, error) {
	now := nowRFC3339()
	var before *proxyModel
	err := s.write(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		taken, err := proxyNameTakenTx(ctx, tx, model.Name, model.ID)
		if err != nil {
			return err
		}
		if taken {
			return errProxyNameTaken
		}
		if create {
			model.CreatedAt, model.UpdatedAt = now, now
			if secretCipher != nil {
				model.SecretCipher = *secretCipher
			}
			_, err := tx.NewInsert().Model(&model).Exec(ctx)
			return err
		}
		if before, err = findOptional[proxyModel](ctx, tx, "id = ?", model.ID); err != nil {
			return err
		}
		if before == nil {
			return errProxyNotFound
		}
		model.CreatedAt, model.UpdatedAt, model.SecretCipher = before.CreatedAt, now, before.SecretCipher
		if secretCipher != nil {
			model.SecretCipher = *secretCipher
		}
		_, err = tx.NewUpdate().Model(&model).Column("name", "type", "host", "port", "username", "secret_cipher", "note", "updated_at").WherePK().Exec(ctx)
		return err
	})
	return before, err
}

// deleteProxy 在写事务里检查引用后删除；返回删除前的行。
func (s *taskStore) deleteProxy(ctx context.Context, id string) (*proxyModel, error) {
	var before *proxyModel
	err := s.write(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		if before, err = findOptional[proxyModel](ctx, tx, "id = ?", id); err != nil {
			return err
		}
		if before == nil {
			return errProxyNotFound
		}
		refs, err := proxyReferencesTx(ctx, tx)
		if err != nil {
			return err
		}
		settings, err := egressSettingsTx(ctx, tx)
		if err != nil {
			return err
		}
		isDefault := settings != nil && settings.DefaultProxyID == id
		if ref := refs[id]; ref.Assets > 0 || ref.Tasks > 0 || isDefault {
			return &proxyInUseError{refs: ref, isDefault: isDefault}
		}
		_, err = tx.NewDelete().Model((*proxyModel)(nil)).Where("id = ?", id).Exec(ctx)
		return err
	})
	return before, err
}

// setDefaultProxy 保存全局默认（proxyID 空＝直连）；返回保存前的默认 id。
func (s *taskStore) setDefaultProxy(ctx context.Context, proxyID string) (string, error) {
	previous := ""
	err := s.write(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		settings, err := egressSettingsTx(ctx, tx)
		if err != nil {
			return err
		}
		if settings != nil {
			previous = settings.DefaultProxyID
		}
		if proxyID != "" {
			ok, err := proxyExistsTx(ctx, tx, proxyID)
			if err != nil {
				return err
			}
			if !ok {
				return errProxyNotFound
			}
		}
		model := &egressSettingsModel{ID: egressSettingsID, DefaultProxyID: proxyID, UpdatedAt: nowRFC3339()}
		_, err = tx.NewInsert().Model(model).On("CONFLICT (tenant_id, id) DO UPDATE").Set("default_proxy_id = EXCLUDED.default_proxy_id, updated_at = EXCLUDED.updated_at").Exec(ctx)
		return err
	})
	return previous, err
}

func (s *taskStore) egressSettings(ctx context.Context) (*egressSettingsModel, error) {
	return readOptional[egressSettingsModel](ctx, s, "id = ? AND "+currentTenantClause, egressSettingsID)
}

// ---- 标注 ----

// insertRecordEgressTx 写一条代理标注（直连 proxy=nil 不写）。
func insertRecordEgressTx(ctx context.Context, tx bun.Tx, kind, recordID, taskID string, proxy *EgressProxyMark) error {
	if proxy == nil {
		return nil
	}
	model := &recordEgressProxyModel{RecordKind: kind, RecordID: recordID, TaskID: taskID, ProxyID: proxy.ID, ProxyName: proxy.Name, ProxyType: proxy.Type, CreatedAt: nowRFC3339()}
	_, err := tx.NewInsert().Model(model).On("CONFLICT (record_kind, record_id) DO NOTHING").Exec(ctx)
	return err
}

// recordEgressMarks 批量读标注：record_id → {id,name,type}；无标注（直连）不在 map 里。
func (s *taskStore) recordEgressMarks(ctx context.Context, kind string, ids []string) (map[string]*EgressProxyMark, error) {
	out := map[string]*EgressProxyMark{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []recordEgressProxyModel
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		return db.NewSelect().Model(&rows).Where("record_kind = ? AND record_id IN (?)", kind, bun.In(ids)).Scan(ctx)
	})
	for _, row := range rows {
		out[row.RecordID] = &EgressProxyMark{ID: row.ProxyID, Name: row.ProxyName, Type: row.ProxyType}
	}
	return out, err
}

// ---- 校验 ----

// saveProxyInput 是 POST/PUT /proxies 请求体；password 省略＝不变（新建为未设置），空串＝清除。
type saveProxyInput struct {
	Name     string  `json:"name"`
	Type     string  `json:"type"`
	Host     string  `json:"host"`
	Port     int     `json:"port"`
	Username string  `json:"username"`
	Password *string `json:"password"`
	Note     string  `json:"note"`
}

func noControl(text string) bool {
	return !strings.ContainsFunc(text, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// normalizeProxyHost：非空、无空白/scheme/路径/userinfo；IPv6 字面量去掉方括号后保存。
func normalizeProxyHost(raw string) (string, error) {
	host := strings.TrimSpace(raw)
	if host == "" {
		return "", errors.New("host 不能为空")
	}
	if len(host) > maxProxyHost || strings.ContainsFunc(host, unicode.IsSpace) || !noControl(host) {
		return "", errors.New("host 不能含空白或控制字符")
	}
	if strings.Contains(host, "://") || strings.ContainsAny(host, "/?#@\\") {
		return "", errors.New("host 只填主机名或 IP，不含 scheme、路径或账号")
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	if strings.Contains(host, ":") {
		addr, err := netip.ParseAddr(host)
		if err != nil || !addr.Is6() {
			return "", errors.New("host 不能含端口（端口单独填写）")
		}
		return addr.String(), nil
	}
	if strings.ContainsAny(host, "[]") {
		return "", errors.New("host 非法")
	}
	return strings.ToLower(host), nil
}

func validateProxyInput(id string, input *saveProxyInput) (proxyModel, error) {
	name := strings.TrimSpace(input.Name)
	if name == "" {
		return proxyModel{}, errors.New("name 不能为空")
	}
	if utf8.RuneCountInString(name) > maxProxyNameRunes || !noControl(name) {
		return proxyModel{}, fmt.Errorf("name 不能超过 %d 字且不含控制字符", maxProxyNameRunes)
	}
	kind := strings.TrimSpace(input.Type)
	if _, ok := proxyTypes[kind]; !ok {
		return proxyModel{}, errors.New("type 只能是 http、https、socks4、socks4a、socks5 或 socks5_tls")
	}
	host, err := normalizeProxyHost(input.Host)
	if err != nil {
		return proxyModel{}, err
	}
	if input.Port < 1 || input.Port > 65535 {
		return proxyModel{}, errors.New("port 必须是 1–65535")
	}
	username := input.Username
	if len(username) > maxProxyUsername || !noControl(username) {
		return proxyModel{}, fmt.Errorf("username 不能超过 %d 字节且不含控制字符", maxProxyUsername)
	}
	if input.Password != nil && (len(*input.Password) > maxProxyPassword || !noControl(*input.Password)) {
		return proxyModel{}, fmt.Errorf("password 不能超过 %d 字节且不含控制字符", maxProxyPassword)
	}
	if (kind == "socks4" || kind == "socks4a") && (username != "" || input.Password != nil && *input.Password != "") {
		return proxyModel{}, errors.New("socks4/socks4a 不支持账号口令认证")
	}
	if utf8.RuneCountInString(input.Note) > maxProxyNote {
		return proxyModel{}, fmt.Errorf("note 不能超过 %d 字", maxProxyNote)
	}
	return proxyModel{ID: id, Name: name, Type: kind, Host: host, Port: int64(input.Port), Username: username, Note: input.Note}, nil
}

// proxyDisplay 是审计/摘要里的 type host:port（不含账号口令）。
func proxyDisplay(model *proxyModel) string {
	return model.Type + " " + net.JoinHostPort(model.Host, strconv.FormatInt(model.Port, 10))
}

func proxyAuditDetail(model *proxyModel) map[string]any {
	return map[string]any{"name": model.Name, "type": model.Type, "host_port": net.JoinHostPort(model.Host, strconv.FormatInt(model.Port, 10))}
}
