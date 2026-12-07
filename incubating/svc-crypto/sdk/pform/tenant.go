package pform

import (
	"context"
	"errors"
	"reflect"
	"strings"

	"gorm.io/gorm"
)

type tenantCtxKey struct{}

var (
	// ErrMissingTenantContext is returned by TenantRepo when ctx has no tenant ID bound via WithTenantID.
	ErrMissingTenantContext = errors.New("pform: missing tenant_id in context (call pform.WithTenantID)")
	// ErrTenantMismatch is returned when an entity explicitly sets a non-zero TenantID different from ctx.
	ErrTenantMismatch = errors.New("pform: entity tenant_id does not match context tenant_id")
)

// WithTenantID binds a tenant ID (>= 0) into ctx for fail-closed TenantRepo operations.
func WithTenantID(ctx context.Context, tenantID int) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, tenantCtxKey{}, tenantID)
}

// TenantIDFromContext extracts the tenant ID previously bound via WithTenantID.
func TenantIDFromContext(ctx context.Context) (int, bool) {
	if ctx == nil {
		return 0, false
	}
	tid, ok := ctx.Value(tenantCtxKey{}).(int)
	if !ok || tid < 0 {
		return 0, false
	}
	return tid, true
}

// TenantScope returns a GORM scope restricting queries to tenant_id = tenantID.
func TenantScope(tenantID int) func(*gorm.DB) *gorm.DB {
	return func(db *gorm.DB) *gorm.DB {
		return db.Where("tenant_id = ?", tenantID)
	}
}

// TenantRepo wraps Repo[T] with mandatory fail-closed tenant_id isolation on every read/write/delete,
// preventing accidental cross-tenant data leaks in multi-tenant SaaS services.
type TenantRepo[T any] struct {
	base      *Repo[T]
	tenantCol string
}

// NewTenantRepo constructs a fail-closed multi-tenant repository for model T.
// Optional column overrides the default "tenant_id" column name.
func NewTenantRepo[T any](db *gorm.DB, column ...string) *TenantRepo[T] {
	col := "tenant_id"
	if len(column) > 0 && pgIdentRE.MatchString(column[0]) {
		col = column[0]
	}
	return &TenantRepo[T]{
		base:      NewRepo[T](db),
		tenantCol: col,
	}
}

// WithTx returns a clone of TenantRepo[T] bound to transaction tx.
func (r *TenantRepo[T]) WithTx(tx *gorm.DB) *TenantRepo[T] {
	return &TenantRepo[T]{
		base:      r.base.WithTx(tx),
		tenantCol: r.tenantCol,
	}
}

func (r *TenantRepo[T]) requireTenant(ctx context.Context) (int, error) {
	tid, ok := TenantIDFromContext(ctx)
	if !ok {
		return 0, ErrMissingTenantContext
	}
	return tid, nil
}

// Query returns a GORM query pre-filtered by the context's tenant_id.
func (r *TenantRepo[T]) Query(ctx context.Context) (*gorm.DB, error) {
	tid, err := r.requireTenant(ctx)
	if err != nil {
		return nil, err
	}
	return r.base.Query(ctx).Where(r.tenantCol+" = ?", tid), nil
}

// All returns all records belonging to the context's tenant matching optional scopes.
func (r *TenantRepo[T]) All(ctx context.Context, scopes ...func(*gorm.DB) *gorm.DB) ([]T, error) {
	q, err := r.Query(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]T, 0)
	if err := q.Scopes(scopes...).Find(&items).Error; err != nil {
		return nil, err
	}
	return items, nil
}

// Find retrieves a single record by primary key strictly within the context's tenant.
func (r *TenantRepo[T]) Find(ctx context.Context, id any) (*T, error) {
	q, err := r.Query(ctx)
	if err != nil {
		return nil, err
	}
	var entity T
	if err := q.Where(r.base.pkColumn()+" = ?", id).First(&entity).Error; err != nil {
		return nil, err
	}
	return &entity, nil
}

// FirstWhere retrieves the first record matching query within the context's tenant.
func (r *TenantRepo[T]) FirstWhere(ctx context.Context, query any, args ...any) (*T, error) {
	q, err := r.Query(ctx)
	if err != nil {
		return nil, err
	}
	var entity T
	if err := q.Where(query, args...).First(&entity).Error; err != nil {
		return nil, err
	}
	return &entity, nil
}

// Create stamps or verifies TenantID on entity from ctx and inserts it.
func (r *TenantRepo[T]) Create(ctx context.Context, entity *T) error {
	tid, err := r.requireTenant(ctx)
	if err != nil {
		return err
	}
	if err := bindEntityTenantID(entity, tid); err != nil {
		return err
	}
	return r.base.Create(ctx, entity)
}

// Updates modifies columns on primary key id strictly within the context's tenant.
func (r *TenantRepo[T]) Updates(ctx context.Context, id any, values map[string]any) error {
	q, err := r.Query(ctx)
	if err != nil {
		return err
	}
	if len(values) == 0 {
		return nil
	}
	safe := make(map[string]any, len(values))
	for k, v := range values {
		if strings.EqualFold(k, r.tenantCol) || strings.EqualFold(k, "TenantID") {
			continue
		}
		safe[k] = v
	}
	if len(safe) == 0 {
		return nil
	}
	res := q.Omit(r.tenantCol).Where(r.base.pkColumn()+" = ?", id).Updates(safe)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// Delete deletes primary key id strictly within the context's tenant.
func (r *TenantRepo[T]) Delete(ctx context.Context, id any) error {
	tid, err := r.requireTenant(ctx)
	if err != nil {
		return err
	}
	var zero T
	res := r.base.DB().WithContext(ctx).
		Where(r.tenantCol+" = ? AND "+r.base.pkColumn()+" = ?", tid, id).
		Delete(&zero)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// Paginate returns paginated records strictly scoped to the context's tenant.
func (r *TenantRepo[T]) Paginate(ctx context.Context, page, perPage int, scopes ...func(*gorm.DB) *gorm.DB) (*Page[T], error) {
	tid, err := r.requireTenant(ctx)
	if err != nil {
		return nil, err
	}
	scoped := append([]func(*gorm.DB) *gorm.DB{
		func(db *gorm.DB) *gorm.DB { return db.Where(r.tenantCol+" = ?", tid) },
	}, scopes...)
	return r.base.Paginate(ctx, page, perPage, scoped...)
}

func bindEntityTenantID(entity any, tid int) error {
	rv := reflect.ValueOf(entity)
	if rv.Kind() != reflect.Ptr || rv.IsNil() {
		return nil
	}
	elem := rv.Elem()
	if elem.Kind() != reflect.Struct {
		return nil
	}
	for _, name := range []string{"TenantID", "TenantId"} {
		f := elem.FieldByName(name)
		if !f.IsValid() || !f.CanSet() {
			continue
		}
		switch f.Kind() {
		case reflect.Int, reflect.Int32, reflect.Int64:
			cur := int(f.Int())
			if cur != 0 && cur != tid {
				return ErrTenantMismatch
			}
			f.SetInt(int64(tid))
			return nil
		case reflect.Uint, reflect.Uint32, reflect.Uint64:
			if tid < 0 {
				return ErrTenantMismatch
			}
			cur := f.Uint()
			if cur != 0 && cur != uint64(tid) {
				return ErrTenantMismatch
			}
			f.SetUint(uint64(tid))
			return nil
		}
	}
	return nil
}
