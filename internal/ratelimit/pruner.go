package ratelimit

import (
	"context"
	"time"

	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/pkg/log"
	"gorm.io/gorm"
)

// Pruner deletes expired rate-limit windows.
type Pruner struct {
	db  *gorm.DB
	now clockFunc
}

// NewPruner creates a rate-limit token pruner.
func NewPruner(db *gorm.DB, opts ...Option) *Pruner {
	if db == nil {
		panic("rate limit pruner requires database connection")
	}
	p := &Pruner{db: db, now: func() time.Time { return time.Now().UTC() }}
	l := &Limiter{db: db, now: p.now}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		opt(l)
	}
	p.now = l.now
	return p
}

// Prune removes expired windows from both the default-namespace and
// non-default-namespace token tables and returns the total deleted row count.
func (p *Pruner) Prune(ctx context.Context) (int, error) {
	cutoff := p.now().UTC()
	var deleted int
	err := p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		resDefault := tx.Where("expires_at <= ?", cutoff).Delete(&models.RateLimitToken{})
		if resDefault.Error != nil {
			return resDefault.Error
		}
		resNamespaced := tx.Where("expires_at <= ?", cutoff).Delete(&models.NamespaceRateLimitToken{})
		if resNamespaced.Error != nil {
			return resNamespaced.Error
		}
		deleted = int(resDefault.RowsAffected + resNamespaced.RowsAffected)
		return nil
	})
	return deleted, err
}

// Run starts the pruning loop and returns when ctx is cancelled.
func (p *Pruner) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			count, err := p.Prune(ctx)
			if err != nil {
				log.Error("rate limit token pruner failed", "error", err)
				continue
			}
			if count > 0 {
				log.Info("rate limit token pruner removed expired rows", "count", count)
			}
		}
	}
}
