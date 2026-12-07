// 共享模型与小型查询助手（poller / analyzer / GORM 共用）。
package main

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
)

var (
	ormDB *gorm.DB
	pfCli *pfclient.Client
)

const redactedSecretMask = "********"

type Repo struct {
	ID            int64      `json:"id" gorm:"primaryKey;autoIncrement"`
	TenantID      int        `json:"tenantId" gorm:"column:tenant_id;not null;default:1"`
	Owner         string     `json:"owner" gorm:"column:owner;not null"`
	Name          string     `json:"name" gorm:"column:name;not null"`
	Token         string     `json:"token" gorm:"column:token;not null;default:''"`
	Branch        string     `json:"branch" gorm:"column:branch;not null;default:''"` // 留空 = 默认分支
	DefaultBranch string     `json:"defaultBranch" gorm:"column:default_branch;not null;default:''"`
	PollEnabled   bool       `json:"pollEnabled" gorm:"column:poll_enabled;not null;default:true"`
	LastPolledAt  *time.Time `json:"lastPolledAt" gorm:"column:last_polled_at"`
	LastCommitAt  *time.Time `json:"lastCommitAt" gorm:"column:last_commit_at"`
	CreatedBy     string     `json:"createdBy" gorm:"column:created_by;not null;default:''"`
	CreatedAt     time.Time  `json:"createdAt" gorm:"column:created_at;autoCreateTime"`
	HasToken      bool       `json:"hasToken" gorm:"-"`
}

func (Repo) TableName() string {
	return pform.TableName("repos")
}

func newRepoRepository(db *gorm.DB) *pform.Repo[Repo] {
	return pform.NewRepo[Repo](db)
}

func redactRepo(r Repo) Repo {
	if r.Token != "" {
		r.HasToken = true
		r.Token = redactedSecretMask
	}
	return r
}

func redactRepos(list []Repo) []Repo {
	if len(list) == 0 {
		return []Repo{}
	}
	out := make([]Repo, len(list))
	for i := range list {
		out[i] = redactRepo(list[i])
	}
	return out
}

func newProxyHTTPClient(timeout time.Duration) *http.Client {
	tr := &http.Transport{Proxy: http.ProxyFromEnvironment}
	if proxyRaw := strings.TrimSpace(os.Getenv("PF_OUTBOUND_PROXY")); proxyRaw != "" {
		if pu, err := url.Parse(proxyRaw); err == nil && pu.Host != "" {
			tr.Proxy = http.ProxyURL(pu)
		}
	}
	return &http.Client{Timeout: timeout, Transport: tr}
}

type CommitLite struct {
	ID          int64
	SHA         string
	Message     string
	CommittedAt time.Time
	Files       []string
}

const repoCols = `id, tenant_id, owner, name, token, branch, default_branch, poll_enabled, last_polled_at, last_commit_at, created_by, created_at`

func scanRepo(row interface{ Scan(...any) error }) (Repo, error) {
	var r Repo
	err := row.Scan(&r.ID, &r.TenantID, &r.Owner, &r.Name, &r.Token, &r.Branch, &r.DefaultBranch, &r.PollEnabled,
		&r.LastPolledAt, &r.LastCommitAt, &r.CreatedBy, &r.CreatedAt)
	if r.TenantID <= 0 {
		r.TenantID = 1
	}
	r.HasToken = r.Token != ""
	return r, err
}

func loadRepos(ctx context.Context, db *pgxpool.Pool, onlyEnabled bool) ([]Repo, error) {
	return loadReposInternal(ctx, db, 0, onlyEnabled)
}

func loadReposForTenant(ctx context.Context, db *pgxpool.Pool, tenantID int, onlyEnabled bool) ([]Repo, error) {
	if tenantID <= 0 {
		tenantID = 1
	}
	return loadReposInternal(ctx, db, tenantID, onlyEnabled)
}

func loadReposInternal(ctx context.Context, db *pgxpool.Pool, tenantID int, onlyEnabled bool) ([]Repo, error) {
	if db == nil && ormDB != nil {
		var list []Repo
		q := ormDB.WithContext(ctx)
		if tenantID > 0 {
			q = q.Where("tenant_id = ?", tenantID)
		}
		if onlyEnabled {
			q = q.Where("poll_enabled = ?", true)
		}
		if err := q.Order("id ASC").Find(&list).Error; err != nil {
			return nil, err
		}
		for i := range list {
			if list[i].TenantID <= 0 {
				list[i].TenantID = 1
			}
			list[i].HasToken = list[i].Token != ""
		}
		return list, nil
	}
	if db == nil {
		return []Repo{}, nil
	}
	q := `SELECT ` + repoCols + ` FROM repos`
	var args []any
	var conds []string
	if tenantID > 0 {
		args = append(args, tenantID)
		conds = append(conds, `tenant_id=$1`)
	}
	if onlyEnabled {
		conds = append(conds, `poll_enabled`)
	}
	if len(conds) > 0 {
		q += ` WHERE ` + strings.Join(conds, ` AND `)
	}
	q += ` ORDER BY id`
	rows, err := db.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Repo
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func getRepo(ctx context.Context, db *pgxpool.Pool, id int64) (Repo, error) {
	if db == nil && ormDB != nil {
		repo, err := newRepoRepository(ormDB).Find(ctx, id)
		if err != nil {
			return Repo{}, err
		}
		repo.HasToken = repo.Token != ""
		return *repo, nil
	}
	return scanRepo(db.QueryRow(ctx, `SELECT `+repoCols+` FROM repos WHERE id=$1`, id))
}

func getRepoForTenant(ctx context.Context, db *pgxpool.Pool, tenantID int, id int64) (Repo, error) {
	if tenantID <= 0 {
		tenantID = 1
	}
	if db == nil && ormDB != nil {
		var repo Repo
		if err := ormDB.WithContext(ctx).Where("id = ? AND tenant_id = ?", id, tenantID).First(&repo).Error; err != nil {
			return Repo{}, err
		}
		repo.HasToken = repo.Token != ""
		return repo, nil
	}
	return scanRepo(db.QueryRow(ctx, `SELECT `+repoCols+` FROM repos WHERE id=$1 AND tenant_id=$2`, id, tenantID))
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
