package pform

import (
	"context"
	"sync"

	"gorm.io/gorm"
)

// Page represents a Laravel-style length-aware paginated response.
type Page[T any] struct {
	Data        []T   `json:"data"`
	Total       int64 `json:"total"`
	CurrentPage int   `json:"current_page"`
	PerPage     int   `json:"per_page"`
	LastPage    int   `json:"last_page"`
}

// Repo provides type-safe Eloquent-style CRUD and pagination over GORM for model T.
type Repo[T any] struct {
	db     *gorm.DB
	pkOnce sync.Once
	pkCol  string
}

// NewRepo constructs a generic repository for model T backed by db.
func NewRepo[T any](db *gorm.DB) *Repo[T] {
	return &Repo[T]{db: db}
}

// DB returns the underlying *gorm.DB handle.
func (r *Repo[T]) DB() *gorm.DB {
	return r.db
}

// WithTx returns a shallow clone of Repo[T] bound to the transaction handle tx.
func (r *Repo[T]) WithTx(tx *gorm.DB) *Repo[T] {
	return &Repo[T]{
		db:    tx,
		pkCol: r.pkColumn(),
	}
}

func (r *Repo[T]) pkColumn() string {
	r.pkOnce.Do(func() {
		r.pkCol = "id"
		if r.db == nil {
			return
		}
		stmt := &gorm.Statement{DB: r.db}
		if err := stmt.Parse(new(T)); err == nil && stmt.Schema != nil && stmt.Schema.PrioritizedPrimaryField != nil {
			r.pkCol = stmt.Schema.PrioritizedPrimaryField.DBName
		}
	})
	if r.pkCol == "" {
		return "id"
	}
	return r.pkCol
}

// Query starts a context-aware GORM query scoped to model T.
func (r *Repo[T]) Query(ctx context.Context) *gorm.DB {
	if ctx == nil {
		ctx = context.Background()
	}
	return r.db.WithContext(ctx).Model(new(T))
}

// All returns all records matching optional GORM scopes.
func (r *Repo[T]) All(ctx context.Context, scopes ...func(*gorm.DB) *gorm.DB) ([]T, error) {
	items := make([]T, 0)
	err := r.Query(ctx).Scopes(scopes...).Find(&items).Error
	if err != nil {
		return nil, err
	}
	return items, nil
}

// Find retrieves a single record by its primary key (supports numeric, UUID, and string IDs).
func (r *Repo[T]) Find(ctx context.Context, id any) (*T, error) {
	var entity T
	err := r.Query(ctx).Where(r.pkColumn()+" = ?", id).First(&entity).Error
	if err != nil {
		return nil, err
	}
	return &entity, nil
}

// FirstWhere retrieves the first record matching the given WHERE clause.
func (r *Repo[T]) FirstWhere(ctx context.Context, query any, args ...any) (*T, error) {
	var entity T
	err := r.Query(ctx).Where(query, args...).First(&entity).Error
	if err != nil {
		return nil, err
	}
	return &entity, nil
}

// Create inserts a new entity into the database.
func (r *Repo[T]) Create(ctx context.Context, entity *T) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return r.db.WithContext(ctx).Create(entity).Error
}

// Save upserts/updates all fields of entity in the database.
func (r *Repo[T]) Save(ctx context.Context, entity *T) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return r.db.WithContext(ctx).Save(entity).Error
}

// Updates updates specific column values on the record identified by primary key id.
func (r *Repo[T]) Updates(ctx context.Context, id any, values map[string]any) error {
	if len(values) == 0 {
		return nil
	}
	return r.Query(ctx).Where(r.pkColumn()+" = ?", id).Updates(values).Error
}

// Delete removes the record identified by primary key id.
func (r *Repo[T]) Delete(ctx context.Context, id any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var zero T
	return r.db.WithContext(ctx).Where(r.pkColumn()+" = ?", id).Delete(&zero).Error
}

// countStripped executes COUNT(*) on an isolated clone of q with ORDER BY and LIMIT/OFFSET stripped
// (required by PostgreSQL without mutating q.Statement.Clauses for subsequent Find calls),
// and preserves multi-column / no-arg DISTINCT counts via subquery wrapping.
func (r *Repo[T]) countStripped(ctx context.Context, q *gorm.DB) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	countQ := q.Session(&gorm.Session{Initialized: true})
	delete(countQ.Statement.Clauses, "ORDER BY")
	delete(countQ.Statement.Clauses, "LIMIT")

	var total int64
	if countQ.Statement.Distinct && len(countQ.Statement.Selects) != 1 {
		err := r.db.WithContext(ctx).Table("(?) AS _pf_cnt", countQ).Count(&total).Error
		return total, err
	}
	err := countQ.Count(&total).Error
	return total, err
}

// Count returns the total number of records matching optional scopes.
func (r *Repo[T]) Count(ctx context.Context, scopes ...func(*gorm.DB) *gorm.DB) (int64, error) {
	q := r.Query(ctx)
	for _, fn := range scopes {
		if fn != nil {
			q = fn(q)
		}
	}
	return r.countStripped(ctx, q)
}

// Exists reports whether at least one record matches the given WHERE clause.
func (r *Repo[T]) Exists(ctx context.Context, query any, args ...any) (bool, error) {
	var hit int
	err := r.Query(ctx).Select("1").Where(query, args...).Limit(1).Scan(&hit).Error
	return hit == 1, err
}

// Paginate executes a count query + offset/limit fetch and returns Page[T].
// perPage defaults to 20 when <= 0 and is capped at 500 when > 500.
func (r *Repo[T]) Paginate(ctx context.Context, page, perPage int, scopes ...func(*gorm.DB) *gorm.DB) (*Page[T], error) {
	if page < 1 {
		page = 1
	}
	if perPage <= 0 {
		perPage = 20
	} else if perPage > 500 {
		perPage = 500
	}

	q := r.Query(ctx)
	for _, fn := range scopes {
		if fn != nil {
			q = fn(q)
		}
	}
	base := q.Session(&gorm.Session{Initialized: true})

	total, err := r.countStripped(ctx, base)
	if err != nil {
		return nil, err
	}

	items := make([]T, 0)
	offset := (page - 1) * perPage
	if total > 0 {
		if err := base.Session(&gorm.Session{Initialized: true}).Offset(offset).Limit(perPage).Find(&items).Error; err != nil {
			return nil, err
		}
	}

	lastPage := 1
	if total > 0 {
		lastPage = int((total + int64(perPage) - 1) / int64(perPage))
	}

	return &Page[T]{
		Data:        items,
		Total:       total,
		CurrentPage: page,
		PerPage:     perPage,
		LastPage:    lastPage,
	}, nil
}

// Transaction executes fn inside a database transaction, rolling back automatically on error or panic.
func Transaction(ctx context.Context, db *gorm.DB, fn func(tx *gorm.DB) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return db.WithContext(ctx).Transaction(fn)
}
