//go:build !linux

package dqlite

import "context"

// RemoveStaleMember refuses on platforms without an embedded dqlite node.
func RemoveStaleMember(_ context.Context, id uint64) (MemberRemoval, error) {
	return MemberRemoval{}, &MemberRemovalRefusal{
		ID:      id,
		Reason:  RemovalNotClustered,
		Reasons: []RemovalReason{RemovalNotClustered},
		Detail:  "embedded dqlite is not supported on this platform; there is no raft membership to change",
	}
}
