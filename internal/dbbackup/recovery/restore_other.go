//go:build !linux

package recovery

import (
	"context"

	"github.com/caesium-cloud/caesium/pkg/dqlite"
)

// Restore requires the Linux embedded dqlite engine.
func Restore(context.Context, string, map[string][]byte) error {
	return dqlite.ErrUnsupportedPlatform
}

func Validate(context.Context, map[string][]byte) error {
	return dqlite.ErrUnsupportedPlatform
}
