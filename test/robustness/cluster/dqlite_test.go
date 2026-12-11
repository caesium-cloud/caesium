//go:build integration

package cluster

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/canonical/go-dqlite/v3/client"
)

func TestDiscoverMembershipBoundsStalledMemberAndReportsAllErrors(t *testing.T) {
	origTimeout := memberQueryTimeout
	memberQueryTimeout = 150 * time.Millisecond
	t.Cleanup(func() { memberQueryTimeout = origTimeout })

	// First member: blackhole TCP listener that accepts and never responds.
	stalledLn, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen stalled: %v", err)
	}
	defer func() { _ = stalledLn.Close() }()
	go func() {
		var conns []net.Conn
		defer func() {
			for _, c := range conns {
				_ = c.Close()
			}
		}()
		for {
			c, err := stalledLn.Accept()
			if err != nil {
				return
			}
			conns = append(conns, c)
		}
	}()

	// Second member: closed TCP port (immediate connection refused).
	closedLn, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen closed: %v", err)
	}
	closedAddr := closedLn.Addr().String()
	_ = closedLn.Close()

	stalledAddr := stalledLn.Addr().String()
	outerCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	start := time.Now()
	_, err = DiscoverMembership(outerCtx, []string{stalledAddr, closedAddr})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected DiscoverMembership to fail when members are unreachable")
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("stalled member consumed outer deadline: elapsed=%v err=%v", elapsed, err)
	}
	msg := err.Error()
	if !strings.Contains(msg, stalledAddr) || !strings.Contains(msg, closedAddr) {
		t.Fatalf("expected error to report every failing member (%s and %s), got: %v", stalledAddr, closedAddr, err)
	}
}

func TestDiscoverMembershipContinuesPastHungMemberToProbePeers(t *testing.T) {
	origTimeout := memberQueryTimeout
	origQuery := queryNodeFn
	memberQueryTimeout = 100 * time.Millisecond
	t.Cleanup(func() {
		memberQueryTimeout = origTimeout
		queryNodeFn = origQuery
	})

	var probed []string
	leader := &client.NodeInfo{ID: 2, Address: "10.0.0.2:9001", Role: client.Voter}
	members := []client.NodeInfo{
		{ID: 1, Address: "10.0.0.1:9001", Role: client.Voter},
		{ID: 2, Address: "10.0.0.2:9001", Role: client.Voter},
		{ID: 3, Address: "10.0.0.3:9001", Role: client.Voter},
	}
	queryNodeFn = func(ctx context.Context, addr string) (*client.NodeInfo, []client.NodeInfo, error) {
		probed = append(probed, addr)
		if addr == "10.0.0.1:9001" {
			<-ctx.Done()
			return nil, nil, ctx.Err()
		}
		return leader, members, nil
	}

	outerCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := DiscoverMembership(outerCtx, []string{"10.0.0.1:9001", "10.0.0.2:9001", "10.0.0.3:9001"})
	if err == nil {
		t.Fatal("expected DiscoverMembership to fail with 2/3 responsive members")
	}
	if len(probed) != 3 {
		t.Fatalf("expected all 3 members to be probed despite hung first member, probed=%v", probed)
	}
	if !strings.Contains(err.Error(), "2/3 advertised members") {
		t.Fatalf("expected 2/3 healthy members to be reported, got: %v", err)
	}
}
