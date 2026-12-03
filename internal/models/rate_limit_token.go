package models

import "time"

// RateLimitToken stores consumed units for one resource/window pair in the
// default namespace. Keeping its (resource, window_key) primary key unchanged
// preserves ON CONFLICT(resource, window_key) compatibility for older nodes
// during mixed-version rolling upgrades while sharing the default-namespace
// budget across versions.
type RateLimitToken struct {
	Resource  string    `gorm:"type:text;primaryKey;column:resource" json:"resource"`
	WindowKey string    `gorm:"type:text;primaryKey;column:window_key" json:"window_key"`
	Consumed  int       `gorm:"not null;default:0" json:"consumed"`
	LimitVal  int       `gorm:"column:limit_val;not null" json:"limit_val"`
	ExpiresAt time.Time `gorm:"not null;index" json:"expires_at"`
}

func (RateLimitToken) TableName() string {
	return "rate_limit_tokens"
}

// NamespaceRateLimitToken stores consumed units for one non-default
// (namespace, resource, window_key) triple. This is a catalog table:
// namespaces and resources are declared in policy and job manifests and remain
// low-cardinality. Storing non-default namespaces in a separate table isolates
// per-namespace rate-limit budgets without altering rate_limit_tokens' primary
// key during rolling upgrades.
type NamespaceRateLimitToken struct {
	Namespace string    `gorm:"type:text;primaryKey;column:namespace" json:"namespace"`
	Resource  string    `gorm:"type:text;primaryKey;column:resource" json:"resource"`
	WindowKey string    `gorm:"type:text;primaryKey;column:window_key" json:"window_key"`
	Consumed  int       `gorm:"not null;default:0" json:"consumed"`
	LimitVal  int       `gorm:"column:limit_val;not null" json:"limit_val"`
	ExpiresAt time.Time `gorm:"not null;index" json:"expires_at"`
}

func (NamespaceRateLimitToken) TableName() string {
	return "namespace_rate_limit_tokens"
}
