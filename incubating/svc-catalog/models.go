package main

import (
	"time"

	"github.com/platfarmai/sdk/go/pform"
)

// ── GORM Domain Models (100% Domain-Agnostic) ───────────────────────

type CatalogProduct struct {
	ID             int64         `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID       int           `gorm:"column:tenant_id" json:"tenantId"`
	StoreKey       string        `gorm:"column:store_key" json:"storeKey"`
	Slug           string        `gorm:"column:slug" json:"slug"`
	Name           string        `gorm:"column:name" json:"name"`
	Kind           string        `gorm:"column:kind" json:"kind"` // goods | digital | service | bundle
	UnitLabel      string        `gorm:"column:unit_label" json:"unitLabel"`
	UnitShort      string        `gorm:"column:unit_short" json:"unitShort"`
	Currency       string        `gorm:"column:currency" json:"currency"`
	MinAmount      int64         `gorm:"column:min_amount" json:"minAmount"`
	MaxAmount      int64         `gorm:"column:max_amount" json:"maxAmount"`
	StepAmount     int64         `gorm:"column:step_amount" json:"stepAmount"`
	ImageFileID    int64         `gorm:"column:image_file_id" json:"imageFileId"`
	ImageURL       string        `gorm:"column:image_url" json:"imageUrl"`
	SourceChannel  string        `gorm:"column:source_channel" json:"sourceChannel"`
	PriceAdjustBps *int          `gorm:"column:price_adjust_bps" json:"priceAdjustBps,omitempty"`
	TiersLocked    bool          `gorm:"column:tiers_locked" json:"tiersLocked"`
	Status         string        `gorm:"column:status" json:"status"` // active | draft | archived
	MetaJSON       pform.RawJSON `gorm:"column:meta_json" json:"meta"`
	CreatedAt      time.Time     `gorm:"column:created_at" json:"createdAt"`
	UpdatedAt      time.Time     `gorm:"column:updated_at" json:"updatedAt"`

	Variants []CatalogVariant   `gorm:"-" json:"variants,omitempty"`
	Tiers    []CatalogPriceTier `gorm:"-" json:"tiers,omitempty"`
}

func (CatalogProduct) TableName() string {
	return pform.TableName("catalog_products")
}

type CatalogVariant struct {
	ID               int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID         int       `gorm:"column:tenant_id" json:"tenantId"`
	ProductID        int64     `gorm:"column:product_id" json:"productId"`
	SKUKey           string    `gorm:"column:sku_key" json:"skuKey"`
	Name             string    `gorm:"column:name" json:"name"`
	UnitPriceMicros  int64     `gorm:"column:unit_price_micros" json:"unitPriceMicros"`
	UnitPriceDecimal string    `gorm:"-" json:"unitPriceDecimal"`
	SourceUnitMicros int64     `gorm:"column:source_unit_micros" json:"sourceUnitMicros"`
	PriceAdjustBps   *int      `gorm:"column:price_adjust_bps" json:"priceAdjustBps,omitempty"`
	PriceLocked      bool      `gorm:"column:price_locked" json:"priceLocked"`
	Available        int64     `gorm:"column:available" json:"available"`
	SellableMax      int64     `gorm:"-" json:"sellableMax"`
	SourceExternalID string    `gorm:"column:source_external_id" json:"sourceExternalId"`
	SourceVersion    int64     `gorm:"column:source_version" json:"sourceVersion"`
	SourceHash       string    `gorm:"column:source_hash" json:"-"`
	Status           string    `gorm:"column:status" json:"status"`
	SortOrder        int       `gorm:"column:sort_order" json:"sortOrder"`
	CreatedAt        time.Time `gorm:"column:created_at" json:"createdAt"`
	UpdatedAt        time.Time `gorm:"column:updated_at" json:"updatedAt"`
}

func (CatalogVariant) TableName() string {
	return pform.TableName("catalog_variants")
}

type CatalogPriceTier struct {
	ID          int64 `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID    int   `gorm:"column:tenant_id" json:"tenantId"`
	ProductID   int64 `gorm:"column:product_id" json:"productId"`
	MinAmount   int64 `gorm:"column:min_amount" json:"minAmount"`
	DiscountBps int   `gorm:"column:discount_bps" json:"discountBps"`
}

func (CatalogPriceTier) TableName() string {
	return pform.TableName("catalog_price_tiers")
}

type CatalogReservation struct {
	ID          int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID    int       `gorm:"column:tenant_id" json:"tenantId"`
	QuoteID     string    `gorm:"column:quote_id" json:"quoteId"`
	ProductID   int64     `gorm:"column:product_id" json:"productId"`
	VariantID   int64     `gorm:"column:variant_id" json:"variantId"`
	Amount      int64     `gorm:"column:amount" json:"amount"`
	TotalCents  int64     `gorm:"column:total_cents" json:"totalCents"`
	Currency    string    `gorm:"column:currency" json:"currency"`
	Status      string    `gorm:"column:status" json:"status"` // reserved | committed | released | expired
	PayOrderNo  string    `gorm:"column:pay_order_no" json:"payOrderNo"`
	CheckoutURL string    `gorm:"column:checkout_url" json:"checkoutUrl"`
	ExpiresAt   time.Time `gorm:"column:expires_at" json:"expiresAt"`
	CreatedAt   time.Time `gorm:"column:created_at" json:"createdAt"`
	UpdatedAt   time.Time `gorm:"column:updated_at" json:"updatedAt"`
}

func (CatalogReservation) TableName() string {
	return pform.TableName("catalog_reservations")
}

type CatalogSyncRule struct {
	ID             int64     `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID       int       `gorm:"column:tenant_id" json:"tenantId"`
	StoreKey       string    `gorm:"column:store_key" json:"storeKey"`
	SourceChannel  string    `gorm:"column:source_channel" json:"sourceChannel"`
	PriceAdjustBps int       `gorm:"column:price_adjust_bps" json:"priceAdjustBps"`
	DefaultStock   int64     `gorm:"column:default_stock" json:"defaultStock"`
	Enabled        bool      `gorm:"column:enabled" json:"enabled"`
	CreatedAt      time.Time `gorm:"column:created_at" json:"createdAt"`
	UpdatedAt      time.Time `gorm:"column:updated_at" json:"updatedAt"`
}

func (CatalogSyncRule) TableName() string {
	return pform.TableName("catalog_sync_rules")
}

type CatalogIOJob struct {
	ID             int64         `gorm:"column:id;primaryKey;autoIncrement" json:"id"`
	TenantID       int           `gorm:"column:tenant_id" json:"tenantId"`
	Kind           string        `gorm:"column:kind" json:"kind"` // import | export | fetch_image | scout_sync
	ExternalTaskID int64         `gorm:"column:external_task_id" json:"externalTaskId"`
	FileID         int64         `gorm:"column:file_id" json:"fileId"`
	Status         string        `gorm:"column:status" json:"status"`
	SummaryJSON    pform.RawJSON `gorm:"column:summary_json" json:"summary"`
	CreatedAt      time.Time     `gorm:"column:created_at" json:"createdAt"`
	UpdatedAt      time.Time     `gorm:"column:updated_at" json:"updatedAt"`
}

func (CatalogIOJob) TableName() string {
	return pform.TableName("catalog_io_jobs")
}

func hydrateVariant(v *CatalogVariant, p *CatalogProduct) {
	if v == nil {
		return
	}
	v.UnitPriceDecimal = formatMicros(v.UnitPriceMicros)
	if p != nil {
		v.SellableMax = sellableMax(p.MinAmount, p.MaxAmount, p.StepAmount, v.Available)
	}
}

func ensureJSONObject(raw pform.RawJSON) pform.RawJSON {
	if len(raw) == 0 || string(raw) == "null" {
		return pform.RawJSON(`{}`)
	}
	return raw
}
