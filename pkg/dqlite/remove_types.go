package dqlite

import "fmt"

// RemovalReason is the machine-readable reason a member removal was refused.
type RemovalReason string

const (
	// RemovalNotClustered: this process is not running a dqlite node (an
	// external database backs it), so there is no raft membership to change.
	RemovalNotClustered RemovalReason = "not_clustered"
	// RemovalNoLeader: no leader could be reached or it stopped leading
	// mid-request. Retryable.
	RemovalNoLeader RemovalReason = "no_leader"
	// RemovalNotAMember: the leader's configuration has no member with this ID
	// (never a member, or already removed).
	RemovalNotAMember RemovalReason = "not_a_member"
	// RemovalLocalNode: the ID is the node serving the request.
	RemovalLocalNode RemovalReason = "local_node"
	// RemovalLeader: the ID is the current leader.
	RemovalLeader RemovalReason = "leader"
	// RemovalVoter: the member still votes. A lost member is demoted to spare
	// by go-dqlite's role adjustment (every 30 s by default) once enough live
	// voters exist; an unreachable voter is therefore retryable.
	RemovalVoter RemovalReason = "voter"
	// RemovalInsufficientVoters: the cluster has fewer than three voters, so
	// it has no fault tolerance to restore and membership is not changed.
	RemovalInsufficientVoters RemovalReason = "insufficient_voters"
	// RemovalReachable: a dqlite node answers at the member's address. Only a
	// member that is gone may be removed.
	RemovalReachable RemovalReason = "reachable"
	// RemovalVotersUnreachable: at least one voter does not answer. A cluster
	// that is already degraded is not reconfigured.
	RemovalVotersUnreachable RemovalReason = "voters_unreachable"
	// RemovalConfigurationChange: the leader is applying another membership
	// or role change and refuses overlapping ones. Retryable.
	RemovalConfigurationChange RemovalReason = "configuration_change_in_progress"
)

// MemberRecord is a raft configuration entry as the leader records it.
type MemberRecord struct {
	ID      uint64
	Address string
	// Role is "voter", "standby" or "spare".
	Role   string
	Leader bool
	// Reachable is the probe result for the member a removal targeted; nil
	// when it was not probed.
	Reachable *bool
}

// MemberRemoval describes a completed removal.
type MemberRemoval struct {
	Removed MemberRecord
	Leader  MemberRecord
	// Members is the leader's configuration after the removal.
	Members []MemberRecord
}

// MemberRemovalRefusal is returned when a removal was not attempted, or was
// refused by the leader. The configuration is unchanged.
type MemberRemovalRefusal struct {
	ID uint64
	// Reason is the first applicable reason; Reasons lists every applicable
	// membership-state reason in the same order, so a caller can see all that
	// would have to change.
	Reason  RemovalReason
	Reasons []RemovalReason
	Detail  string
	// Retryable reports that the same request may succeed later without any
	// operator action: a configuration change in flight, a leader election,
	// or a lost voter that role adjustment has yet to demote.
	Retryable bool
	// Member is the target as the leader records it; nil when it is not a
	// member.
	Member *MemberRecord
	Leader *MemberRecord
}

func (r *MemberRemovalRefusal) Error() string {
	return fmt.Sprintf("dqlite: refusing to remove member %d: %s: %s", r.ID, r.Reason, r.Detail)
}
