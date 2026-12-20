package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
)

func TestForeignPendingOpeningWithUnavailableHash(t *testing.T) {
	key, err := keyFromPhrase(pinned12)
	if err != nil {
		t.Fatal(err)
	}
	other := bech32Of(secp256k1.GenPrivKey().PubKey().(*secp256k1.PubKey))
	raw, occupant := signedOpening(t, key, nextJob, 4)
	for _, tc := range []struct {
		name, client             string
		journal, transport, late bool
	}{
		{name: "indexed legacy"},
		{name: "journaled legacy", journal: true},
		{name: "legacy transport failure", journal: true, transport: true},
		{name: "named foreign", client: " client=" + other, journal: true},
		{name: "foreign job appears on second read", journal: true, late: true},
		{name: "foreign job appears after the index read", late: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, f := recoveryDevice(t, 5)
			d.key = key
			pending := strings.Repeat("C", 64)
			if tc.journal {
				noteRecoveryOpening(t, d.journal, nextJob, "chain=dendra-local client="+d.addr, occupant, 4, "opened")
			}
			noteRecoveryOpening(t, d.journal, firstJob, "chain=dendra-local"+tc.client, pending, 4, "broadcast")
			job := &fakeJob{id: firstJob, creator: other, model: "text", fee: 1, state: "open"}
			if tc.late {
				f.onAccountRead = func() { f.jobs[firstJob] = job }
			} else {
				f.jobs[firstJob] = job
			}
			index := openingIndex(key, raw, occupant)
			recoveryHook(d, f, func(w http.ResponseWriter, r *http.Request, f *fakeNet) bool {
				if r.URL.Path == txRoute+"/"+pending {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return true
				}
				return index(w, r, f)
			})
			if tc.transport {
				next := d.node.http.Transport
				d.node.http.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == txRoute+"/"+pending {
						return nil, context.DeadlineExceeded
					}
					return next.RoundTrip(r)
				})
			}
			before := lastRecoveryLine(t, d.journal)
			pin, err := d.resolveEarlier(t.Context())
			if pin != nil || err == nil || before != lastRecoveryLine(t, d.journal) {
				t.Fatalf("foreign opening changed: pin %v, error %v, last %s", pin, err, lastRecoveryLine(t, d.journal))
			}
			for _, detail := range []string{firstJob, pending, d.addr, other, "back up", "separate journal"} {
				if !strings.Contains(err.Error(), detail) {
					t.Errorf("missing %q from %v", detail, err)
				}
			}
		})
	}
}

func TestProxyHashFailureLeavesJournalProofUsable(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests, http.StatusOK} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			d, f := recoveryDevice(t, 5)
			d.node.base += "/rest"
			scope := "chain=dendra-local client=" + d.addr
			a, b := strings.Repeat("A", 64), strings.Repeat("B", 64)
			noteRecoveryOpening(t, d.journal, firstJob, scope, a, 4, "broadcast")
			noteRecoveryOpening(t, d.journal, nextJob, scope, b, 4, "opened")
			recoveryHook(d, f, func(w http.ResponseWriter, r *http.Request, f *fakeNet) bool {
				path := strings.TrimPrefix(r.URL.Path, "/rest")
				if !strings.HasPrefix(path, txRoute) {
					f.serveREST(w, r, path, nil)
					return true
				}
				if path != txRoute+"/"+a {
					t.Errorf("looked up the index before using journal proof: %s", r.URL)
				}
				w.Header().Set("Content-Type", "text/html")
				w.WriteHeader(status)
				fmt.Fprint(w, "<html>proxy page</html>")
				return true
			})
			pin, err := d.resolveEarlier(t.Context())
			if pin != nil || err != nil || !strings.HasSuffix(lastRecoveryLine(t, d.journal), firstJob+" open-abandoned "+sequenceTakenBy+b) {
				t.Fatalf("journal proof: pin %v, error %v, last %s", pin, err, lastRecoveryLine(t, d.journal))
			}
		})
	}
}

func TestUnindexedUnsentOpeningPinsOnlyAtItsSequence(t *testing.T) {
	for _, seq := range []uint64{3, 4, 5} {
		t.Run(fmt.Sprint(seq), func(t *testing.T) {
			d, f := recoveryDevice(t, seq)
			if err := d.journal.note(firstJob, "opening", "chain=dendra-local client="+d.addr); err != nil {
				t.Fatal(err)
			}
			if err := d.journal.note(firstJob, "open-signed", "tx="+strings.Repeat("A", 64)+" seq=4 fee_udndr=1 limit=0"); err != nil {
				t.Fatal(err)
			}
			recoveryHook(d, f, func(w http.ResponseWriter, r *http.Request, _ *fakeNet) bool {
				if !strings.HasPrefix(r.URL.Path, txRoute) {
					return false
				}
				http.Error(w, "indexer is null", http.StatusInternalServerError)
				return true
			})
			pin, err := d.resolveEarlier(t.Context())
			if seq == 4 {
				if err != nil || pin == nil || *pin != seq || !strings.Contains(lastRecoveryLine(t, d.journal), firstJob+" open-released ") {
					t.Fatalf("expected a pending opening pinned to %d: %v, %v", seq, pin, err)
				}
			} else if err == nil || pin != nil || !strings.Contains(lastRecoveryLine(t, d.journal), firstJob+" open-signed ") {
				t.Fatalf("sequence %d must leave the opening pending: %v, %v", seq, pin, err)
			} else if seq < 4 && !strings.Contains(err.Error(), "the transaction could not be read") {
				t.Fatalf("the hash failure was lost: %v", err)
			}
		})
	}
}

func TestIndexedOpeningRequiresDecodedReceipt(t *testing.T) {
	d, f := recoveryDevice(t, 5)
	key, err := keyFromPhrase(pinned12)
	if err != nil {
		t.Fatal(err)
	}
	d.key = key
	raw, hash := signedOpening(t, key, nextJob, 4)
	noteRecoveryOpening(t, d.journal, firstJob, "chain=dendra-local client="+d.addr, strings.Repeat("A", 64), 4, "broadcast")
	index := openingIndex(key, raw, hash)
	recoveryHook(d, f, func(w http.ResponseWriter, r *http.Request, f *fakeNet) bool {
		if r.URL.Path == txRoute+"/"+hash {
			jsonOut(w, 200, map[string]any{"tx_response": map[string]any{"txhash": hash, "code": 0, "height": "30"}})
			return true
		}
		return index(w, r, f)
	})
	before := lastRecoveryLine(t, d.journal)
	if _, err := d.resolveEarlier(t.Context()); err == nil || !strings.Contains(err.Error(), "expected one signer") || before != lastRecoveryLine(t, d.journal) {
		t.Fatalf("the block alone was accepted as an index proof: %v", err)
	}
}

func TestOpeningRepairPreservesConfirmedLine(t *testing.T) {
	for _, step := range []string{"opened", "broadcast"} {
		t.Run(step, func(t *testing.T) {
			d, f := recoveryDevice(t, 5)
			key, err := keyFromPhrase(pinned12)
			if err != nil {
				t.Fatal(err)
			}
			d.key = key
			raw, indexed := signedOpening(t, key, "dev2222222222222222222b", 4)
			hash := strings.Repeat("A", 64)
			scope := "chain=dendra-local"
			if step == "opened" {
				scope += " client=" + d.addr
			} else {
				f.jobs[firstJob] = &fakeJob{id: firstJob, creator: d.addr, model: "text", fee: 1, state: "open"}
			}
			noteRecoveryOpening(t, d.journal, firstJob, scope, hash, 4, step)
			noteRecoveryOpening(t, d.journal, nextJob, "chain=dendra-local client="+d.addr, hash, 4, "broadcast")
			recoveryHook(d, f, openingIndex(key, raw, indexed))
			_, err = d.resolveEarlier(t.Context())
			if err == nil || !strings.Contains(err.Error(), "but the journal records "+hash+" for job "+firstJob) ||
				strings.Contains(err.Error(), "delete line") || strings.Contains(err.Error(), "check line") {
				t.Fatalf("expected the conflict without a repair instruction: %v", err)
			}
		})
	}
}

func TestOpeningPrefersNamedAndUnambiguousJournalEvidence(t *testing.T) {
	for _, named := range []bool{false, true} {
		t.Run(fmt.Sprintf("named=%t", named), func(t *testing.T) {
			d, f := recoveryDevice(t, 5)
			const legacy = "dev2222222222222222222b"
			scope := "chain=dendra-local"
			hash := strings.Repeat("A", 64)
			f.jobs[legacy] = &fakeJob{id: legacy, creator: d.addr, model: "text", fee: 1, state: "open"}
			noteRecoveryOpening(t, d.journal, legacy, scope, strings.Repeat("B", 64), 4, "opened")
			if named {
				noteRecoveryOpening(t, d.journal, firstJob, scope+" client="+d.addr, hash, 4, "opened")
			} else {
				noteRecoveryOpening(t, d.journal, firstJob, scope, hash, 4, "opened")
			}
			noteRecoveryOpening(t, d.journal, nextJob, scope+" client="+d.addr, hash, 4, "broadcast")
			before := lastRecoveryLine(t, d.journal)
			recoveryHook(d, f, func(w http.ResponseWriter, r *http.Request, _ *fakeNet) bool {
				if r.URL.Path == txRoute {
					http.Error(w, "index unavailable", http.StatusServiceUnavailable)
					return true
				}
				return false
			})
			if _, err := d.resolveEarlier(t.Context()); err == nil || before != lastRecoveryLine(t, d.journal) {
				t.Fatalf("legacy evidence displaced the pending opening: %v", err)
			}
		})
	}
}

func TestContradictoryHashReceiptOverridesJournalEvidence(t *testing.T) {
	key, err := keyFromPhrase(pinned12)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"wrong receipt hash", "wrong signer by hash", "two receipt signers"} {
		t.Run(name, func(t *testing.T) {
			d, f := recoveryDevice(t, 5)
			d.key = key
			scope := "chain=dendra-local client=" + d.addr
			a, b := strings.Repeat("A", 64), strings.Repeat("B", 64)
			noteRecoveryOpening(t, d.journal, firstJob, scope, a, 4, "broadcast")
			noteRecoveryOpening(t, d.journal, nextJob, scope, b, 4, "opened")
			before := lastRecoveryLine(t, d.journal)
			hash, signer := a, key
			if name == "wrong receipt hash" {
				hash = b
			}
			if name == "wrong signer by hash" {
				signer = secp256k1.GenPrivKey()
			}
			info := map[string]any{"sequence": "4", "public_key": map[string]any{"@type": "/cosmos.crypto.secp256k1.PubKey", "key": signer.PubKey().Bytes()}}
			signers := []any{info}
			if name == "two receipt signers" {
				signers = append(signers, info)
			}
			recoveryHook(d, f, func(w http.ResponseWriter, r *http.Request, _ *fakeNet) bool {
				if r.URL.Path != txRoute+"/"+a {
					return false
				}
				jsonOut(w, 200, map[string]any{"tx_response": map[string]any{"txhash": hash, "code": 5, "height": "30"}, "tx": map[string]any{"auth_info": map[string]any{"signer_infos": signers}}})
				return true
			})
			if pin, err := d.resolveEarlier(t.Context()); err == nil || pin != nil || before != lastRecoveryLine(t, d.journal) {
				t.Fatalf("the contradictory receipt let journal evidence close the opening: %v, %v", pin, err)
			}
		})
	}
}

func TestUnreadableLegacyOwnerNeedsOwnershipGuidance(t *testing.T) {
	d, f := recoveryDevice(t, 5)
	key, err := keyFromPhrase(pinned12)
	if err != nil {
		t.Fatal(err)
	}
	d.key = key
	raw, hash := signedOpening(t, key, nextJob, 4)
	pending := strings.Repeat("A", 64)
	noteRecoveryOpening(t, d.journal, firstJob, "chain=dendra-local", pending, 4, "broadcast")
	before := lastRecoveryLine(t, d.journal)
	index := openingIndex(key, raw, hash)
	recoveryHook(d, f, func(w http.ResponseWriter, r *http.Request, f *fakeNet) bool {
		if r.URL.Path == jobsPath+"job/"+firstJob || r.URL.Path == txRoute+"/"+pending {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return true
		}
		return index(w, r, f)
	})
	pin, err := d.resolveEarlier(t.Context())
	if err == nil || pin != nil || before != lastRecoveryLine(t, d.journal) {
		t.Fatalf("unreadable legacy opening changed: %v, %v", pin, err)
	}
	for _, want := range []string{firstJob, d.addr, "Verify ownership on a trusted node"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q from %v", want, err)
		}
	}
}
