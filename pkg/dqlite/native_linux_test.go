//go:build linux

package dqlite

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSupportedOnLinux(t *testing.T) {
	require.True(t, Supported())
}
