package main

import (
	"embed"
	"io/fs"
	"strings"
	"time"

	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

type PayChannelConfig struct {
	ID           int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID     int       `gorm:"column:tenant_id;not null;default:0;uniqueIndex:idx_pay_ch_uniq,priority:1" json:"tenantId"`
	IfCode       string    `gorm:"column:if_code;not null;uniqueIndex:idx_pay_ch_uniq,priority:2" json:"ifCode"`
	Name         string    `gorm:"column:name;not null;default:''" json:"name"`
	Enabled      bool      `gorm:"column:enabled;not null;default:true" json:"enabled"`
	ConfigCipher string    `gorm:"column:config_cipher;not null;default:''" json:"-"`
	UpdatedBy    string    `gorm:"column:updated_by;not null;default:''" json:"updatedBy"`
	UpdatedAt    time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`
}

func (PayChannelConfig) TableName() string { return pform.TableName("pay_channels") }

type PayOrder struct {
	OrderNo        string     `gorm:"column:order_no;primaryKey" json:"orderNo"`
	TenantID       int        `gorm:"column:tenant_id;not null;default:0;uniqueIndex:idx_pay_ord_mch,priority:1" json:"tenantId"`
	Caller         string     `gorm:"column:caller;not null;default:''" json:"caller"`
	MchOrderNo     string     `gorm:"column:mch_order_no;not null;uniqueIndex:idx_pay_ord_mch,priority:2" json:"mchOrderNo"`
	IfCode         string     `gorm:"column:if_code;not null" json:"ifCode"`
	WayCode        string     `gorm:"column:way_code;not null;default:''" json:"wayCode"`
	Amount         int64      `gorm:"column:amount;not null" json:"amount"`
	RefundedAmount int64      `gorm:"column:refunded_amount;not null;default:0" json:"refundedAmount"`
	Currency       string     `gorm:"column:currency;not null;default:'CNY'" json:"currency"`
	Subject        string     `gorm:"column:subject;not null;default:''" json:"subject"`
	Body           string     `gorm:"column:body;not null;default:''" json:"body"`
	State          string     `gorm:"column:state;not null;default:'WAITING'" json:"state"`
	ChannelOrderNo string     `gorm:"column:channel_order_no;not null;default:''" json:"channelOrderNo"`
	PayURL         string     `gorm:"column:pay_url;not null;default:''" json:"payUrl"`
	CredentialJSON string     `gorm:"column:credential_json;not null;default:'{}'" json:"credentialJson"`
	NotifyURL      string     `gorm:"column:notify_url;not null;default:''" json:"notifyUrl"`
	ReturnURL      string     `gorm:"column:return_url;not null;default:''" json:"returnUrl"`
	TopupTenantID  int        `gorm:"column:topup_tenant_id;not null;default:-1" json:"topupTenantId"`
	NotifyState    string     `gorm:"column:notify_state;not null;default:'NONE'" json:"notifyState"`
	ErrMsg         string     `gorm:"column:err_msg;not null;default:''" json:"errMsg"`
	ClientIP       string     `gorm:"column:client_ip;not null;default:''" json:"clientIp"`
	ExpireAt       time.Time  `gorm:"column:expire_at;not null" json:"expireAt"`
	PaidAt         *time.Time `gorm:"column:paid_at" json:"paidAt,omitempty"`
	CreatedAt      time.Time  `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
	UpdatedAt      time.Time  `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`
}

func (PayOrder) TableName() string { return pform.TableName("pay_orders") }

type PayRefund struct {
	RefundNo        string     `gorm:"column:refund_no;primaryKey" json:"refundNo"`
	TenantID        int        `gorm:"column:tenant_id;not null;default:0;uniqueIndex:idx_pay_ref_mch,priority:1" json:"tenantId"`
	OrderNo         string     `gorm:"column:order_no;not null" json:"orderNo"`
	MchRefundNo     string     `gorm:"column:mch_refund_no;not null;uniqueIndex:idx_pay_ref_mch,priority:2" json:"mchRefundNo"`
	IfCode          string     `gorm:"column:if_code;not null" json:"ifCode"`
	Amount          int64      `gorm:"column:amount;not null" json:"amount"`
	Currency        string     `gorm:"column:currency;not null;default:'CNY'" json:"currency"`
	Reason          string     `gorm:"column:reason;not null;default:''" json:"reason"`
	State           string     `gorm:"column:state;not null;default:'WAITING'" json:"state"`
	ChannelRefundNo string     `gorm:"column:channel_refund_no;not null;default:''" json:"channelRefundNo"`
	ErrMsg          string     `gorm:"column:err_msg;not null;default:''" json:"errMsg"`
	Actor           string     `gorm:"column:actor;not null;default:''" json:"actor"`
	CreatedAt       time.Time  `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
	CompletedAt     *time.Time `gorm:"column:completed_at" json:"completedAt,omitempty"`
}

func (PayRefund) TableName() string { return pform.TableName("pay_refunds") }

type PayTransfer struct {
	TransferNo        string     `gorm:"column:transfer_no;primaryKey" json:"transferNo"`
	TenantID          int        `gorm:"column:tenant_id;not null;default:0;uniqueIndex:idx_pay_tr_mch,priority:1" json:"tenantId"`
	MchTransferNo     string     `gorm:"column:mch_transfer_no;not null;uniqueIndex:idx_pay_tr_mch,priority:2" json:"mchTransferNo"`
	IfCode            string     `gorm:"column:if_code;not null" json:"ifCode"`
	Amount            int64      `gorm:"column:amount;not null" json:"amount"`
	Currency          string     `gorm:"column:currency;not null;default:'CNY'" json:"currency"`
	PayeeType         string     `gorm:"column:payee_type;not null;default:''" json:"payeeType"`
	PayeeAccount      string     `gorm:"column:payee_account;not null" json:"payeeAccount"`
	PayeeName         string     `gorm:"column:payee_name;not null;default:''" json:"payeeName"`
	Remark            string     `gorm:"column:remark;not null;default:''" json:"remark"`
	State             string     `gorm:"column:state;not null;default:'WAITING'" json:"state"`
	ChannelTransferNo string     `gorm:"column:channel_transfer_no;not null;default:''" json:"channelTransferNo"`
	ErrMsg            string     `gorm:"column:err_msg;not null;default:''" json:"errMsg"`
	IdempotencyKey    string     `gorm:"column:idempotency_key;not null;uniqueIndex" json:"idempotencyKey"`
	Actor             string     `gorm:"column:actor;not null;default:''" json:"actor"`
	CreatedAt         time.Time  `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
	CompletedAt       *time.Time `gorm:"column:completed_at" json:"completedAt,omitempty"`
}

func (PayTransfer) TableName() string { return pform.TableName("pay_transfers") }

type clusterKV struct {
	K string `gorm:"column:k;primaryKey"`
	V string `gorm:"column:v;not null"`
}

func (clusterKV) TableName() string { return "_pf_cluster_kv" }

func runMigrations(ormDB *gorm.DB) error {
	return pform.MigrateSQL(ormDB, migrationSource(ormDB, migrationsFS), "migrations")
}

type sqliteCompatFS struct {
	base fs.FS
}

func migrationSource(db *gorm.DB, src fs.FS) fs.FS {
	if db != nil && db.Dialector != nil && db.Dialector.Name() == "sqlite" {
		return &sqliteCompatFS{base: src}
	}
	return src
}

func (s *sqliteCompatFS) Open(name string) (fs.File, error)          { return s.base.Open(name) }
func (s *sqliteCompatFS) ReadDir(name string) ([]fs.DirEntry, error) { return fs.ReadDir(s.base, name) }
func (s *sqliteCompatFS) ReadFile(name string) ([]byte, error) {
	raw, err := fs.ReadFile(s.base, name)
	if err != nil {
		return nil, err
	}
	sql := string(raw)
	sql = strings.ReplaceAll(sql, "BIGSERIAL PRIMARY KEY", "INTEGER PRIMARY KEY AUTOINCREMENT")
	sql = strings.ReplaceAll(sql, "TIMESTAMPTZ", "DATETIME")
	sql = strings.ReplaceAll(sql, "DEFAULT now()", "DEFAULT CURRENT_TIMESTAMP")
	return []byte(sql), nil
}
