package main

import (
	"os"
	"testing"
	"time"
)

// TestReadinessOfCandidate: a candidate's first sight is recorded once, its offset is this machine's for
// that object, its urgency is the statement's unless it rotates the signers.
func TestReadinessOfCandidate(t *testing.T) {
	dir := t.TempDir()
	k := &kit{Dir: dir}
	os.WriteFile(k.env(), []byte("DENDRA_AUTO_UPDATE=1\n"), 0o644)
	now := mustTime(t, "2026-11-08T10:00:00Z")
	seed := []byte("0123456789abcdef0123456789abcdef")
	r := &runner{k: k, now: func() time.Time { return now }, st: newState(), seed: seed}
	c := &candidate{Tag: "v1.2.3", Obj: "obj1", Trust: &trust{Statement: &statement{}}, Rot: &rotation{}}
	rd, urgent := r.readinessOf(c)
	if urgent || rd.Ready || !rd.At.Equal(now.Add(delayNormal+spread(seed, "obj1", windowNormal))) {
		t.Fatalf("first sight: %+v urgent %v", rd, urgent)
	}
	// Seen again later: the first sight stays, the clock moves.
	later := now.Add(delayNormal + windowNormal)
	r.now = func() time.Time { return later }
	if rd2, _ := r.readinessOf(c); !rd2.At.Equal(rd.At) || !rd2.Ready {
		t.Fatalf("second sight: %+v", rd2)
	}
	// Urgent, the same signers: no delay, the urgent window.
	cu := &candidate{Tag: "v1.2.4", Obj: "obj2", Trust: &trust{Statement: &statement{Urgent: true}}, Rot: &rotation{}}
	rdu, urgent := r.readinessOf(cu)
	if !urgent || !rdu.At.Equal(later.Add(spread(seed, "obj2", windowUrgent))) {
		t.Fatalf("urgent: %+v %v", rdu, urgent)
	}
	// Urgent but rotating the signers: normal.
	cr := &candidate{Tag: "v1.2.5", Obj: "obj3", Trust: &trust{Statement: &statement{Urgent: true}}, Rot: &rotation{Kind: "addition"}}
	if rdr, urgent := r.readinessOf(cr); urgent || !rdr.At.Equal(later.Add(delayNormal+spread(seed, "obj3", windowNormal))) {
		t.Fatalf("urgent with a rotation: %+v %v", rdr, urgent)
	}
	if len(r.st.Seen) != 3 {
		t.Fatalf("seen %d, want 3", len(r.st.Seen))
	}
}

// TestStateRoundTrip: the record survives a save, and one that does not parse is kept aside.
func TestStateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	st := newState()
	st.Seen["o"] = &seenRelease{Tag: "v1", FirstSeen: mustTime(t, "2026-01-01T00:00:00Z"), FirstHeight: 7}
	st.Revoked = append(st.Revoked, revokedEntry{From: "revoke-1", Obj: "x", Tags: []string{"v9.9.9"}})
	if err := st.save(dir); err != nil {
		t.Fatal(err)
	}
	back, note, err := loadState(dir)
	if err != nil || note != "" || back.Seen["o"].FirstHeight != 7 || !back.revocations().Tags["v9.9.9"] {
		t.Fatalf("round trip: %v %q %+v", err, note, back)
	}
	os.WriteFile(dir+"/"+stateFileName, []byte("{not json"), 0o644)
	fresh, note, err := loadState(dir)
	if err != nil || note == "" || len(fresh.Seen) != 0 {
		t.Fatalf("an unreadable record: %v %q", err, note)
	}
	if _, err := os.Stat(dir + "/" + stateFileName); !os.IsNotExist(err) {
		t.Fatal("the unreadable record was not moved aside")
	}
}
