package sealbox

import (
	"os"
	"path/filepath"
	"testing"
)

// Forget removes the records it is told to and no other; a record that does not read stays, and is still an error
// for the readers.
func TestForgetRemovesOnlyTheRecordsNamed(t *testing.T) {
	b, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	invalid, valid := seat(), seat()
	valid.JobID = "job2"
	if _, err := b.Create(invalid, VoteInvalid); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Create(valid, VoteValid); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(b.dir, "broken.json")
	if err := os.WriteFile(broken, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	drop := func(r Record) bool { return r.Vote == VoteInvalid }
	if n, err := b.Forget(drop); err != nil || n != 1 {
		t.Fatalf("%d records forgotten, %v", n, err)
	}
	if r, err := b.Load(invalid); err != nil || r != nil {
		t.Fatalf("the record is still there: %+v %v", r, err)
	}
	if r, err := b.Load(valid); err != nil || r == nil || r.Vote != VoteValid {
		t.Fatalf("another record was touched: %+v %v", r, err)
	}
	if _, err := os.Stat(broken); err != nil {
		t.Fatal("an unreadable record was removed:", err)
	}
	if _, err := b.List(); err == nil {
		t.Fatal("an unreadable record is no longer reported")
	}
	if n, err := b.Forget(drop); err != nil || n != 0 {
		t.Fatalf("a second pass forgets %d records, %v", n, err)
	}
}
