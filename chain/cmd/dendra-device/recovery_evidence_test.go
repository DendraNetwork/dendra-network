package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/bech32"
)

const txRoute = "/cosmos/tx/v1beta1/txs"

func recoveryHook(d *device, f *fakeNet, hook func(http.ResponseWriter, *http.Request, *fakeNet) bool) {
	d.node.http.Transport = memoryTransport(func(w http.ResponseWriter, r *http.Request) {
		if !hook(w, r, f) {
			f.serveREST(w, r, r.URL.Path, nil)
		}
	})
}

func lastRecoveryLine(t *testing.T, j *journal) string {
	t.Helper()
	lines, err := j.lines()
	if err != nil || len(lines) == 0 {
		t.Fatalf("journal: %v, %v", lines, err)
	}
	return lines[len(lines)-1]
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A disabled CometBFT index returns 500 for both transaction routes. A proxy timeout
// on the hash route also leaves the journal proof available to every supported format.
func TestOpeningWithUnavailableHashRoute(t *testing.T) {
	const chain = "chain=dendra-local"
	const named = chain + " client=" + pinned12Addr
	for _, tc := range []struct {
		name, pending, opened string
		status                int
	}{
		{"scoped", named, named, 500}, {"both legacy", chain, chain, 500},
		{"legacy with chain", chain, named, 500}, {"legacy without chain", "", named, 500},
		{"gateway timeout", named, named, 504}, {"transport timeout", named, named, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, f := recoveryDevice(t, 5)
			f.jobs[nextJob] = &fakeJob{id: nextJob, creator: d.addr, model: "text", fee: 1, state: "open"}
			a, b := strings.Repeat("A", 64), strings.Repeat("B", 64)
			noteRecoveryOpening(t, d.journal, firstJob, tc.pending, a, 4, "open-released")
			noteRecoveryOpening(t, d.journal, nextJob, tc.opened, b, 4, "opened")
			hashReads := 0
			recoveryHook(d, f, func(w http.ResponseWriter, r *http.Request, _ *fakeNet) bool {
				if r.URL.Path == txRoute+"/"+a {
					hashReads++
					http.Error(w, "transaction indexing is disabled", tc.status)
					return true
				}
				if r.URL.Path == txRoute {
					http.Error(w, "transaction indexing is disabled", 500)
					return true
				}
				return false
			})
			if tc.name == "transport timeout" {
				rest := d.node.http.Transport
				d.node.http.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == txRoute+"/"+a {
						hashReads++
						return nil, context.DeadlineExceeded
					}
					return rest.RoundTrip(r)
				})
			}
			for range 2 {
				if pin, err := d.resolveEarlier(t.Context()); err != nil || pin != nil {
					t.Fatalf("journal proof: pin %v, error %v", pin, err)
				}
			}
			if hashReads != 1 || !strings.HasSuffix(lastRecoveryLine(t, d.journal), firstJob+" open-abandoned "+sequenceTakenBy+b) {
				t.Fatal("the journal did not resolve the opening once")
			}
		})
	}
}

// A read failure, an inclusion between reads, and an entry from another key or an
// earlier chain must each preserve the escrow that belongs to the pending job.
func TestJournalOccupantRechecksTheOpening(t *testing.T) {
	const named = "chain=dendra-local client=" + pinned12Addr
	const legacy = "chain=dendra-local"
	other := bech32Of(secp256k1.GenPrivKey().PubKey().(*secp256k1.PubKey))
	for _, tc := range []struct {
		name, scope                  string
		unreadable, late, foreignJob bool
		reads                        int
		refusal                      string
	}{
		{name: "legacy entry with unreadable job", scope: legacy, unreadable: true, reads: 2, refusal: "the job could not be read"},
		{name: "earlier chain with unreadable job", scope: named, unreadable: true, reads: 2, refusal: "the job could not be read"},
		{name: "landed during account read", scope: legacy, late: true, reads: 2},
		{name: "legacy entry with readable job", scope: legacy, reads: 1},
		{name: "shared journal with foreign legacy job", scope: legacy, foreignJob: true, reads: 1},
		{name: "named foreign entry", scope: legacy + " client=" + other, unreadable: true, reads: 1, refusal: "no proof for the account sequence"},
		{name: "same key after chain restart", scope: named, reads: 1, refusal: "archive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, f := recoveryDevice(t, 5)
			if tc.foreignJob {
				f.jobs[firstJob] = &fakeJob{id: firstJob, creator: other, model: "text", fee: 1, state: "open"}
			}
			a, b := strings.Repeat("A", 64), strings.Repeat("B", 64)
			noteRecoveryOpening(t, d.journal, firstJob, tc.scope, a, 4, "opened")
			noteRecoveryOpening(t, d.journal, nextJob, named, b, 4, "open-unknown")
			land := func() {
				f.jobs[nextJob] = &fakeJob{id: nextJob, creator: d.addr, model: "text", fee: 1, state: "open"}
				f.accts[d.addr].seq = 5
				f.txs[b] = seenTx{code: 0, height: 30}
			}
			if tc.late {
				f.accts[d.addr].seq = 4
				f.onAccountRead = land
			} else {
				land()
			}
			reads := 0
			recoveryHook(d, f, func(w http.ResponseWriter, r *http.Request, _ *fakeNet) bool {
				if r.URL.Path == jobsPath+"job/"+nextJob {
					reads++
					if tc.unreadable {
						http.Error(w, "job store unavailable", http.StatusServiceUnavailable)
						return true
					}
				}
				if r.URL.Path == txRoute {
					http.Error(w, "transaction indexing is disabled", 500)
					return true
				}
				return false
			})
			var msg strings.Builder
			d.logf = func(format string, args ...any) { fmt.Fprintf(&msg, format, args...) }
			pin, err := d.resolveEarlier(t.Context())
			last := lastRecoveryLine(t, d.journal)
			if reads != tc.reads || pin != nil {
				t.Fatalf("expected %d job reads and no pin, got %d and %v", tc.reads, reads, pin)
			}
			if tc.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refusal) || !strings.Contains(last, nextJob+" open-unknown ") {
					t.Fatalf("expected refusal containing %q, got %v; journal: %s", tc.refusal, err, last)
				}
				if tc.refusal == "archive" && !strings.Contains(err.Error(), firstJob) {
					t.Fatalf("missing conflicting entry: %v", err)
				}
			} else {
				if err != nil || !strings.Contains(last, nextJob+" opened ") {
					t.Fatalf("lost landed opening: %s, %v", last, err)
				}
				if !strings.Contains(msg.String(), firstJob) || !strings.Contains(msg.String(), "all lines for "+firstJob) {
					t.Fatalf("missing guidance for the legacy entry: %q", msg.String())
				}
			}
		})
	}
}

func signedOpening(t *testing.T, key *secp256k1.PrivKey, jid string, seq uint64) ([]byte, string) {
	t.Helper()
	raw, err := buildTx([]sdk.Msg{openJobMsg(pinned12Addr, jid, 1, "text")}, 100, nil, key.PubKey().(*secp256k1.PubKey), key, "dendra-local", account{Number: 2, Sequence: seq}, 0)
	if err != nil {
		t.Fatal(err)
	}
	return raw, fmt.Sprintf("%X", sha256.Sum256(raw))
}

// openingIndex serves raw as the one transaction of this key at sequence 4, in block 30.
func openingIndex(key *secp256k1.PrivKey, raw []byte, hash string) func(http.ResponseWriter, *http.Request, *fakeNet) bool {
	return func(w http.ResponseWriter, r *http.Request, f *fakeNet) bool {
		p := r.URL.Path
		switch {
		case p == "/cosmos/tx/v1beta1/txs" && r.Method == http.MethodGet:
			jsonOut(w, 200, map[string]any{"total": "1", "tx_responses": []any{map[string]any{"txhash": hash, "code": 0, "height": "30"}}})
		case p == "/cosmos/tx/v1beta1/txs/"+hash:
			info := map[string]any{"sequence": "4", "public_key": map[string]any{"@type": "/cosmos.crypto.secp256k1.PubKey", "key": key.PubKey().Bytes()}}
			jsonOut(w, 200, map[string]any{"tx_response": map[string]any{"txhash": hash, "code": 0, "height": "30"}, "tx": map[string]any{"auth_info": map[string]any{"signer_infos": []any{info}}}})
		case strings.HasSuffix(p, "/blocks/30"):
			jsonOut(w, 200, map[string]any{"block": map[string]any{"header": map[string]string{"height": "30"}, "data": map[string]any{"txs": [][]byte{raw}}}})
		default:
			return false
		}
		return true
	}
}

// An incorrect abandonment must identify the exact line to repair. Removing that
// line lets the honest node recover both the escrow and the competing opening.
func TestRepairAfterAnIncorrectSequenceReceipt(t *testing.T) {
	d, f := recoveryDevice(t, 5)
	d.journal.path = filepath.Join(filepath.Dir(d.journal.path), `repair folder\journal.log`)
	key, err := keyFromPhrase(pinned12)
	if err != nil {
		t.Fatal(err)
	}
	d.key = key
	rawA, a := signedOpening(t, key, firstJob, 4)
	rawB, b := signedOpening(t, key, nextJob, 4)
	scope := "chain=dendra-local client=" + d.addr
	const older = "dev2222222222222222222b"
	noteRecoveryOpening(t, d.journal, older, scope, strings.Repeat("C", 64), 3, "broadcast")
	if err := d.journal.note(older, "open-abandoned", sequenceTakenBy+strings.Repeat("D", 64)); err != nil {
		t.Fatal(err)
	}
	noteRecoveryOpening(t, d.journal, firstJob, scope, a, 4, "open-released")
	noteRecoveryOpening(t, d.journal, nextJob, scope, b, 4, "broadcast")
	lie := openingIndex(key, rawB, b)
	first := true
	recoveryHook(d, f, func(w http.ResponseWriter, r *http.Request, f *fakeNet) bool {
		if first && r.URL.Path == txRoute+"/"+b {
			first = false
			http.NotFound(w, r)
			return true
		}
		return lie(w, r, f)
	})
	if _, err := d.resolveEarlier(t.Context()); err == nil {
		t.Fatal("the second pending opening should still need its job")
	}
	bad := lastRecoveryLine(t, d.journal)
	if !strings.HasSuffix(bad, firstJob+" open-abandoned "+sequenceTakenBy+b) {
		t.Fatalf("missing abandonment: %s", bad)
	}
	// A later entry must survive the repair.
	if err := d.journal.note(nextJob, "broadcast", "tx="+b); err != nil {
		t.Fatal(err)
	}
	f.jobs[firstJob] = &fakeJob{id: firstJob, creator: d.addr, model: "text", fee: 1, state: "open"}
	recoveryHook(d, f, openingIndex(key, rawA, a))
	_, err = d.resolveEarlier(t.Context())
	lines, rerr := d.journal.lines()
	if rerr != nil {
		t.Fatal(rerr)
	}
	if err == nil || lines[len(lines)-2] != bad {
		t.Fatalf("expected a refusal with the abandonment still in the journal: %v", err)
	}
	for _, detail := range []string{firstJob, a, b, d.journal.path, fmt.Sprintf("delete line %d", len(lines)-1), fmt.Sprintf("%q", bad)} {
		if !strings.Contains(err.Error(), detail) {
			t.Fatalf("missing %q in repair instructions: %v", detail, err)
		}
	}
	if strings.Contains(err.Error(), "open it in vi") || strings.Contains(err.Error(), ":wq") {
		t.Fatalf("repair assumes an editor: %v", err)
	}
	if err := os.WriteFile(d.journal.path, []byte(strings.Join(append(lines[:len(lines)-2], lines[len(lines)-1]), "\r\n")+"\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if pin, err := d.resolveEarlier(t.Context()); err != nil || pin != nil {
		t.Fatalf("repair: %v, %v", pin, err)
	}
	lines, err = d.journal.lines()
	if err != nil || !strings.Contains(lines[len(lines)-2], firstJob+" opened ") || !strings.HasSuffix(lines[len(lines)-1], nextJob+" open-abandoned "+sequenceTakenBy+a) {
		t.Fatalf("incorrect recovery: %v, %v", lines, err)
	}
}

// An invalid occupant hash cannot supply evidence even when its entry is closed.
func TestMalformedJournalOccupant(t *testing.T) {
	d, _ := recoveryDevice(t, 5)
	noteRecoveryOpening(t, d.journal, firstJob, "chain=dendra-local", strings.Repeat("A", 64), 4, "broadcast")
	if err := d.journal.note(firstJob, "open-abandoned", sequenceTakenBy+"bad"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.journal.pendingOpens(); err == nil {
		t.Fatal("accepted a malformed occupant hash")
	}
}

// Both records refer to the same bytes. Opening evidence must survive either spelling of the hash.
func TestMergeOpenedEvidenceWithIndexedHash(t *testing.T) {
	a := sequenceEvidence{hash: strings.Repeat("ab", 32)}
	b := sequenceEvidence{hash: strings.ToUpper(a.hash), opened: true}
	if e := a.merge(b); !e.opened || e.conflict != "" {
		t.Fatalf("lost opening evidence: %+v", e)
	}
}

// A valid checksum with an empty payload cannot identify the account that owns a job.
func TestEmptyBech32OwnerKeepsOpeningPending(t *testing.T) {
	d, f, hash := squattedOpening(t, 5)
	owner, err := bech32.ConvertAndEncode(addrPrefix, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.jobs[firstJob].creator = owner
	f.txs[hash] = seenTx{code: 18}
	if _, err := d.resolveEarlier(t.Context()); err == nil || !strings.Contains(lastRecoveryLine(t, d.journal), firstJob+" open-unknown ") {
		t.Fatalf("accepted an empty address: %v", err)
	}
}

// Two job ids in a damaged journal can name the same signed bytes. The opening
// stays pending until there is evidence of a different transaction at its sequence.
func TestOpeningCannotDisplaceItsOwnHash(t *testing.T) {
	d, f := recoveryDevice(t, 5)
	scope := "chain=dendra-local client=" + d.addr
	hash := strings.Repeat("A", 64)
	noteRecoveryOpening(t, d.journal, firstJob, scope, hash, 4, "opened")
	noteRecoveryOpening(t, d.journal, nextJob, scope, hash, 4, "broadcast")
	recoveryHook(d, f, func(w http.ResponseWriter, r *http.Request, _ *fakeNet) bool { return false })
	if _, err := d.resolveEarlier(t.Context()); err == nil || !strings.Contains(lastRecoveryLine(t, d.journal), nextJob+" broadcast ") {
		t.Fatalf("the opening displaced its own hash: %v", err)
	}
}

// A conflict already present in the journal stops the run before it records any other outcome.
func TestDetectJournalConflictBeforeClosingAnotherJob(t *testing.T) {
	d, f := recoveryDevice(t, 5)
	scope := "chain=dendra-local client=" + d.addr
	noteRecoveryOpening(t, d.journal, firstJob, scope, strings.Repeat("A", 64), 1, "broadcast")
	f.jobs[firstJob] = &fakeJob{id: firstJob, creator: d.addr, fee: 1, state: "open"}
	noteRecoveryOpening(t, d.journal, "old", scope, strings.Repeat("C", 64), 3, "opened")
	noteRecoveryOpening(t, d.journal, "other", scope, strings.Repeat("D", 64), 3, "opened")
	noteRecoveryOpening(t, d.journal, nextJob, scope, strings.Repeat("B", 64), 3, "broadcast")
	last := lastRecoveryLine(t, d.journal)
	if _, err := d.resolveEarlier(t.Context()); err == nil || last != lastRecoveryLine(t, d.journal) {
		t.Fatalf("expected the conflict before any journal write: %v", err)
	}
}

// An opening resolved earlier in this run can conflict with the chainless evidence
// that another pending opening must consult. Check the merged evidence again.
func TestNewlyOpenedJobConflictsWithChainlessEvidence(t *testing.T) {
	d, f := recoveryDevice(t, 5)
	oldScope := "client=" + d.addr
	noteRecoveryOpening(t, d.journal, "old", oldScope, strings.Repeat("C", 64), 4, "opened")
	noteRecoveryOpening(t, d.journal, firstJob, "chain=dendra-local "+oldScope, strings.Repeat("A", 64), 4, "broadcast")
	f.jobs[firstJob] = &fakeJob{id: firstJob, creator: d.addr, fee: 1, state: "open"}
	noteRecoveryOpening(t, d.journal, nextJob, oldScope, strings.Repeat("B", 64), 4, "broadcast")
	_, err := d.resolveEarlier(t.Context())
	pending, _, readErr := d.journal.pendingOpens()
	if err == nil || !strings.Contains(err.Error(), "different transactions") || readErr != nil || len(pending) != 1 || pending[0].jid != nextJob {
		t.Fatalf("expected a pending opening at the conflicting sequence: %v, %v, %v", pending, readErr, err)
	}
}

// An unnamed historical opening can displace a named one only after its job
// identifies this account. Unavailable or foreign ownership leaves the opening pending.
func TestLegacyOccupantNeedsAnOwnerForANamedOpening(t *testing.T) {
	for _, owner := range []string{"this account", "another account", "missing"} {
		t.Run(owner, func(t *testing.T) {
			d, f := recoveryDevice(t, 5)
			recoveryHook(d, f, func(w http.ResponseWriter, r *http.Request, _ *fakeNet) bool { return false })
			hash := strings.Repeat("A", 64)
			noteRecoveryOpening(t, d.journal, firstJob, "chain=dendra-local", hash, 4, "opened")
			noteRecoveryOpening(t, d.journal, nextJob, "chain=dendra-local client="+d.addr, strings.Repeat("B", 64), 4, "broadcast")
			if owner != "missing" {
				addr := d.addr
				if owner == "another account" {
					addr = bech32Of(secp256k1.GenPrivKey().PubKey().(*secp256k1.PubKey))
				}
				f.jobs[firstJob] = &fakeJob{id: firstJob, creator: addr, fee: 1, state: "open"}
			}
			pin, err := d.resolveEarlier(t.Context())
			last := lastRecoveryLine(t, d.journal)
			if owner == "this account" {
				if pin != nil || err != nil || !strings.HasSuffix(last, nextJob+" open-abandoned "+sequenceTakenBy+hash) {
					t.Fatalf("missing journal proof: %v, %v, %s", pin, err, last)
				}
			} else if pin != nil || err == nil || !strings.Contains(last, nextJob+" broadcast ") {
				t.Fatalf("unproved occupant: %v, %v, %s", pin, err, last)
			}
		})
	}
}
