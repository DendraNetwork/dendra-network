package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// flakyNode fails the point read of the last period posted while fails is above zero, once per read.
type flakyNode struct {
	*keeperNode
	fails int
}

func (f *flakyNode) Query(ctx context.Context, path string, data []byte, height int64) ([]byte, error) {
	if path == jobsKeyPath && bytes.Equal(data, jobstypes.JudgeWeightsPeriodKey) && f.fails > 0 {
		f.fails--
		return nil, errors.New("read failed")
	}
	return f.keeperNode.Query(ctx, path, data, height)
}

// One failed read of the list a boundary was paid with is read again at the next pass: a boundary paid late is not
// hidden by a node that failed once (service.go::service.reportBoundary).
func TestReportBoundary_ReadsAgainAfterAFailure(t *testing.T) {
	ctx := context.Background()
	key, addr := testKey(t)
	n := newKeeperNode(t, addr)
	s := newTestService(t, n, key)
	n.to(testE + 1)
	f := &flakyNode{keeperNode: n, fails: 1}
	s.r = reader{n: f}
	if r := s.reportBoundary(ctx, testE+1, testE); r.read || r.boundary != testE {
		t.Fatalf("failed read: %+v", r)
	}
	if r := s.reportBoundary(ctx, testE+1, testE); !r.read || r.boundary != testE || r.listAt != 0 {
		t.Fatalf("second read: %+v, want the boundary read, passed with no list", r)
	}
	if r := s.reportBoundary(ctx, testE+1, testE); r != (boundaryReport{}) {
		t.Fatalf("a boundary read twice: %+v", r)
	}
}

// A read that fails every time is tried three times, then the boundary is left: the service does not stall on a
// state the node no longer holds.
func TestReportBoundary_LeavesAnUnreadableBoundaryAfterThreeReads(t *testing.T) {
	ctx := context.Background()
	key, addr := testKey(t)
	n := newKeeperNode(t, addr)
	s := newTestService(t, n, key)
	n.to(testE + 1)
	s.r = reader{n: &flakyNode{keeperNode: n, fails: 1 << 30}}
	for i := 1; i <= 3; i++ {
		if r := s.reportBoundary(ctx, testE+1, testE); r.read || r.boundary != testE {
			t.Fatalf("read %d: %+v", i, r)
		}
	}
	if s.checked != testE || s.tries != 0 {
		t.Fatalf("after three failed reads: checked %d, tries %d", s.checked, s.tries)
	}
	if r := s.reportBoundary(ctx, testE+1, testE); r != (boundaryReport{}) {
		t.Fatalf("a fourth read: %+v", r)
	}
}

// A service holding a key never signs for the chain the node names: newService refuses a key without --chain-id, and
// the pass refuses again if a service is built without it (service.go::service.pass).
func TestService_AKeyWithoutChainIDSignsNothing(t *testing.T) {
	ctx := context.Background()
	key, addr := testKey(t)
	n := newKeeperNode(t, addr)
	s := newTestService(t, n, key)
	s.cfg.chainID = ""
	sent := n.broadcasts
	if res := s.pass(ctx); res.err == nil || !strings.Contains(res.err.Error(), "the node serves chain") || n.broadcasts != sent {
		t.Fatalf("a key without --chain-id: %+v", res)
	}
}
