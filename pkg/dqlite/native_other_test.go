//go:build !linux

package dqlite

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestUnsupportedPlatformBehavior(t *testing.T) {
	ctx := context.Background()

	require.False(t, Supported())

	_, err := OpenSQLDB(ctx, "caesium")
	require.ErrorIs(t, err, ErrNoNativeApp)
	require.ErrorIs(t, err, ErrUnsupportedPlatform)

	_, err = gorm.Open(Open("caesium"), &gorm.Config{})
	require.ErrorIs(t, err, ErrUnsupportedPlatform)

	_, err = Cluster(ctx)
	require.ErrorIs(t, err, ErrNoNativeApp)
	require.ErrorIs(t, err, ErrUnsupportedPlatform)

	isLeader, err := IsLocalLeader(ctx)
	require.False(t, isLeader)
	require.ErrorIs(t, err, ErrNoNativeApp)
	require.ErrorIs(t, err, ErrUnsupportedPlatform)

	_, err = RemoveStaleMember(ctx, 42)
	refusal, ok := errors.AsType[*MemberRemovalRefusal](err)
	require.True(t, ok)
	require.Equal(t, uint64(42), refusal.ID)
	require.Equal(t, RemovalNotClustered, refusal.Reason)
	require.Equal(t, []RemovalReason{RemovalNotClustered}, refusal.Reasons)
}
