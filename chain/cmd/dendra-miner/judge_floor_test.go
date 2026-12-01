package main

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
)

// floorBench isolates the floor reading of the process and the environment for one test.
func floorBench(t *testing.T) {
	t.Helper()
	judgeFloorMu.Lock()
	saved := judgeFloor
	judgeFloor = judgeFloorReading{}
	judgeFloorMu.Unlock()
	t.Cleanup(func() { judgeFloorMu.Lock(); judgeFloor = saved; judgeFloorMu.Unlock() })
	t.Setenv("DENDRA_KIT_MIN", "")
	t.Setenv("DENDRA_KIT_DEADLINE", "")
}

// checkDigest asserts what the miner writes and whether the juror requires the digest, at now.
func checkDigest(t *testing.T, now time.Time, label string, wantBound, wantRequired bool) {
	t.Helper()
	old := digest([]byte("s|q"))
	want := old
	if wantBound {
		want = old + ":" + answerCommitment("s", "a")
	}
	if got := minerPromptCommit("s", "q", "a", now); got != want {
		t.Errorf("%s: the miner writes %s, want %s", label, got, want)
	}
	if got := judgeDigestRequired(now); got != wantRequired {
		t.Errorf("%s: the juror requires the digest: %v, want %v", label, got, wantRequired)
	}
}

// The digest policy reads the KIT_MIN and KIT_DEADLINE of the network-info file the health task of `run` reads every
// hour (run_verb.go::healthKit), since the mainnet compose sets no DENDRA_KIT_MIN. A process that reads no
// network-info file keeps the environment's reading, and the environment, when it names a floor, is read first.
func TestDigestPolicyReadsTheNetworkFloor(t *testing.T) {
	floorBench(t)
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	digestKit := fmt.Sprint(judgeAnswerDigestKit)
	version := "KIT_VERSION=" + digestKit + "\n"
	var served string
	var down error
	fetch := func(string) (string, error) { return served, down }
	board := status.NewBoard()
	mine := uint64(judgeAnswerDigestKit)
	check := func(label string, bound, required bool) { t.Helper(); checkDigest(t, now, label, bound, required) }

	// No network-info file to read (config_url empty): the floor is dormant, as before this change.
	h := newHealthKit(&config.Network{}, &mine)
	h.fetch = fetch
	served = version + "KIT_MIN=" + digestKit + "\nKIT_DEADLINE=2020-01-01T00:00:00Z\n"
	h.tick(board, now, func(string) {})
	check("no config_url, a tick", false, false)

	// A network-info file to read: until its first reading the floor is unread, which requires the digest of the
	// juror and keeps the old form of the miner (an older juror reads the new form as a question mismatch).
	h = newHealthKit(&config.Network{ConfigURL: "https://info.example/network-info.txt"}, &mine)
	h.fetch = fetch
	check("config_url, not read yet", false, true)

	h.tick(board, now, func(string) {})
	check("KIT_MIN names the digest kit, deadline passed", true, true)

	// A reading that does not reach the file changes nothing: the last reading stays, never a dormant floor.
	down = errors.New("connection refused")
	h.tick(board, now.Add(2*time.Hour), func(string) {})
	check("the file unreachable after a reading", true, true)
	down = nil

	// A body that is not a network-info file (no KIT_VERSION: a maintenance page served with 200) is no reading either.
	served = "<html><body>maintenance</body></html>\n"
	h.tick(board, now.Add(2*time.Hour+2*time.Minute), func(string) {})
	check("an HTML page served with 200 after a reading", true, true)

	// Within the hour of a reading, the file is not read again.
	served = version + "KIT_MIN=" + digestKit + "\nKIT_DEADLINE=2020-01-01T00:00:00Z\n"
	h.tick(board, now.Add(2*time.Hour+4*time.Minute), func(string) {})
	served = version
	h.tick(board, now.Add(2*time.Hour+30*time.Minute), func(string) {})
	check("a tick within the hour of a reading", true, true)

	h.tick(board, now.Add(4*time.Hour+4*time.Minute), func(string) {})
	check("a file that names no floor: dormant", false, false)

	served = version + "KIT_MIN=" + digestKit + "\nKIT_DEADLINE=2999-01-01T00:00:00Z\n"
	h.tick(board, now.Add(6*time.Hour), func(string) {})
	check("KIT_MIN names the digest kit, deadline ahead", true, false)

	served = version + fmt.Sprintf("KIT_MIN=%d\nKIT_DEADLINE=2020-01-01T00:00:00Z\n", judgeAnswerDigestKit-1)
	h.tick(board, now.Add(8*time.Hour), func(string) {})
	check("KIT_MIN below the digest kit", false, false)

	served = version + "KIT_MIN=" + digestKit + "\n"
	h.tick(board, now.Add(10*time.Hour), func(string) {})
	check("KIT_MIN without its deadline: unreadable", false, true)

	// The environment, when it names a floor, is read first (the testnet kit sets it from the same file).
	served = version + "KIT_MIN=" + digestKit + "\nKIT_DEADLINE=2020-01-01T00:00:00Z\n"
	h.tick(board, now.Add(12*time.Hour), func(string) {})
	t.Setenv("DENDRA_KIT_MIN", fmt.Sprint(judgeAnswerDigestKit-1))
	t.Setenv("DENDRA_KIT_DEADLINE", "2020-01-01T00:00:00Z")
	check("the environment names an older floor", false, false)
}

// A first reading that fails is retried within minutes, not after the hour: until it succeeds the floor is unread,
// and the juror abstains on every unbound reveal.
func TestHealthKitRetriesAFailedReadingSoon(t *testing.T) {
	floorBench(t)
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	digestKit := fmt.Sprint(judgeAnswerDigestKit)
	fetches := 0
	served := "<html>starting</html>\n"
	var down error = errors.New("no route to host")
	board := status.NewBoard()
	mine := uint64(judgeAnswerDigestKit)
	h := newHealthKit(&config.Network{ConfigURL: "https://info.example/network-info.txt"}, &mine)
	h.fetch = func(string) (string, error) { fetches++; return served, down }

	h.tick(board, now, func(string) {})
	checkDigest(t, now, "the first reading fails", false, true)
	h.tick(board, now.Add(30*time.Second), func(string) {})
	if fetches != 1 {
		t.Errorf("a failed reading is retried after %d fetches within 30 s, want 1 (no tight loop)", fetches)
	}
	down = nil
	h.tick(board, now.Add(2*time.Minute), func(string) {})
	if fetches != 2 {
		t.Errorf("a failed reading is not retried within two minutes (%d fetches)", fetches)
	}
	checkDigest(t, now, "an HTML body on the retry: still unread", false, true)
	served = "KIT_VERSION=" + digestKit + "\nKIT_MIN=" + digestKit + "\nKIT_DEADLINE=2020-01-01T00:00:00Z\n"
	h.tick(board, now.Add(4*time.Minute), func(string) {})
	checkDigest(t, now, "the retry reads the file", true, true)
	h.tick(board, now.Add(10*time.Minute), func(string) {})
	if fetches != 3 {
		t.Errorf("after a reading the file is read again within the hour (%d fetches)", fetches)
	}
}
