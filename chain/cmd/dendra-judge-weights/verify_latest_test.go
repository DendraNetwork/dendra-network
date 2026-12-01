package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// verify --latest: the boundary checked is the last one the node has passed, read from its head and epoch_blocks, so
// a timer can run the same command every time (deploy/dendra-judge-weights, the periodic verify).

func TestLatestBoundary(t *testing.T) {
	_, addr := testKey(t)
	n := newKeeperNode(t, addr)
	ctx := context.Background()
	r := reader{n: n}
	for _, c := range []struct {
		head int64
		want uint64
	}{{testE - 1, 0}, {testE, testE}, {testE + 1, testE}, {2*testE - 1, testE}, {2 * testE, 2 * testE}, {3*testE + 7, 3 * testE}} {
		n.to(c.head)
		got, err := latestBoundary(ctx, r)
		if err != nil || got != c.want {
			t.Fatalf("head %d: latest boundary %d %v, want %d", c.head, got, err, c.want)
		}
	}
}

func TestLatestBoundary_ZeroEpochIsUnread(t *testing.T) {
	_, addr := testKey(t)
	n := newKeeperNode(t, addr)
	n.emission.EpochBlocks = 0
	n.to(testE + 1)
	if b, err := latestBoundary(context.Background(), reader{n: n}); err == nil {
		t.Fatalf("epoch_blocks 0 gave boundary %d and no error", b)
	}
}

func verifyOut(t *testing.T, n *keeperNode, period uint64, latest bool) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	rc := runVerify(context.Background(), reader{n: n}, period, latest, &out, &errb)
	return rc, out.String(), errb.String()
}

func TestRunVerify_Latest(t *testing.T) {
	key, addr := testKey(t)
	n := newKeeperNode(t, addr)
	seedJuries(n)
	s := newTestService(t, n, key)
	ctx := context.Background()

	// Before the first boundary there is nothing to check: said, and not a failure of the timer.
	if rc, out, _ := verifyOut(t, n, 0, true); rc != 0 || !strings.Contains(out, "no boundary has passed yet") {
		t.Fatalf("before the first boundary: rc %d out %q", rc, out)
	}

	s.pass(ctx) // the root of period testE
	n.block()
	s.pass(ctx)
	n.to(testE - testMargin)
	s.pass(ctx) // the list of period testE
	n.block()
	s.pass(ctx)
	n.to(testE + 1)
	if rc, out, errs := verifyOut(t, n, 0, true); rc != 0 || !strings.Contains(out, "period 100:") {
		t.Fatalf("after a boundary paid on time: rc %d out %q err %q", rc, out, errs)
	}

	// The next boundary passes with no list of its own: --latest now checks it, and it is a finding.
	n.to(2*testE + 1)
	rc, out, _ := verifyOut(t, n, 0, true)
	if rc != 1 || !strings.Contains(out, "no list posted for period 200") {
		t.Fatalf("a boundary passed with no list: rc %d out %q", rc, out)
	}
}

func TestRunVerify_LatestAndPeriodRefused(t *testing.T) {
	_, addr := testKey(t)
	n := newKeeperNode(t, addr)
	n.to(testE + 1)
	if rc, _, errs := verifyOut(t, n, testE, true); rc != 2 || !strings.Contains(errs, "not both") {
		t.Fatalf("--period with --latest: rc %d err %q", rc, errs)
	}
	if rc, _, errs := verifyOut(t, n, 0, false); rc != 2 || !strings.Contains(errs, "--period") {
		t.Fatalf("neither: rc %d err %q", rc, errs)
	}
}

func TestRunVerify_LatestUnreadable(t *testing.T) {
	_, addr := testKey(t)
	n := newKeeperNode(t, addr)
	n.emission.EpochBlocks = 0
	n.to(testE + 1)
	if rc, _, errs := verifyOut(t, n, 0, true); rc != 2 || !strings.Contains(errs, "unreadable") {
		t.Fatalf("an unread epoch length: rc %d err %q", rc, errs)
	}
}
