package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/internal/pseudonym"
)

// Verbatim from git show v1.0.5:chain/cmd/dendra-gateway/workload_delivery.go (types and save), renamed.
type v105PendingResult struct {
	Job, Model, Primary, Beacon  string
	Committee                    []string
	Key                          []byte
	Fee, Input, Limit, OpenUntil int64
	DrawTime                     *time.Time
	Opening                      workloadReceipt
}

type v105JournalEntry struct {
	workloadReply
	Pending *v105PendingResult `json:"pending,omitempty"`
}

func (e v105JournalEntry) pendingWindowEnded(id string, head int64) bool {
	p := e.Pending
	return p != nil && e.Status == http.StatusAccepted && p.Job == id && p.OpenUntil > 1 &&
		head > max(p.OpenUntil, p.Opening.DebitUntil)
}

func (p *v105PendingResult) save(home string) error {
	return storeJournalJSON(filepath.Join(home, "workload-receipts", p.Job), "reply", v105JournalEntry{waitingReply(), p})
}

// Verbatim from git show 2c80d8ebf:chain/cmd/dendra-gateway/workload_delivery.go (the s8 writer).
type s8PendingResult struct {
	Job, Model, Primary, Beacon  string
	Committee                    []string
	Key                          []byte
	PromptNonce                  []byte
	Fee, Input, Limit, OpenUntil int64
	DrawTime                     *time.Time
	Opening                      workloadReceipt
}

type s8JournalEntry struct {
	workloadReply
	Pending *s8PendingResult `json:"pending,omitempty"`
}

func (p *s8PendingResult) save(home string) error {
	return storeJournalJSON(filepath.Join(home, "workload-receipts", p.Job), "reply", s8JournalEntry{waitingReply(), p})
}

// Verbatim from git show v1.0.5:chain/cmd/dendra-gateway/seal.go::openResult.
func v105OpenResult(jobID string, key []byte, s sealed) (string, error) {
	aead, err := aesGCM(key)
	if err != nil {
		return "", err
	}
	pt, err := aead.Open(nil, s.nonce, s.ct, []byte(jobID))
	if err != nil {
		return "", err
	}
	pt, err = pseudonym.Unpad(pt)
	if err != nil {
		return "", err
	}
	return string(pt), nil
}

func probeReplyPath(home string) string {
	return filepath.Join(home, "workload-receipts", deliveryID, "reply")
}

func probeTopKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	var outer struct {
		Pending map[string]json.RawMessage `json:"pending"`
	}
	if err := json.Unmarshal(raw, &outer); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for k := range outer.Pending {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// rewrite re-encodes the s9 pending entry with an older writer. The old reader is json.Unmarshal
// (workload_journal.go, unchanged since v1.0.5), so the decode is also the rollback read.
func probeRewrite(t *testing.T, home, writer string) ([]byte, []byte) {
	t.Helper()
	path := probeReplyPath(home)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(before, []byte(`"NonceRequired":true`)) {
		t.Fatalf("s9 writer did not mark the entry: %s", before)
	}
	switch writer {
	case "v105":
		var e v105JournalEntry
		if err := json.Unmarshal(before, &e); err != nil || e.Pending == nil {
			t.Fatalf("v1.0.5 reader refused the s9 entry: %v", err)
		}
		if err := e.Pending.save(home); err != nil {
			t.Fatal(err)
		}
	case "s8":
		var e s8JournalEntry
		if err := json.Unmarshal(before, &e); err != nil || e.Pending == nil || len(e.Pending.PromptNonce) != 12 {
			t.Fatalf("s8 reader refused the s9 entry: %v", err)
		}
		if err := e.Pending.save(home); err != nil {
			t.Fatal(err)
		}
	case "s9":
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return before, after
}

func probeContent(t *testing.T, body []byte) string {
	t.Helper()
	var doc struct {
		Choices []struct{ Message struct{ Content string } }
	}
	if err := json.Unmarshal(body, &doc); err != nil || len(doc.Choices) != 1 {
		return "<none>"
	}
	return doc.Choices[0].Message.Content
}

func probeOfferNonce(key []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("dendra/accept-answer/v1"))
	return mac.Sum(nil)[:12]
}

func TestCompatResume(t *testing.T) {
	padded, err := pseudonym.Pad([]byte("42"))
	if err != nil {
		t.Fatal(err)
	}
	wantV105Keys := []string{"Beacon", "Committee", "DrawTime", "Fee", "Input", "Job", "Key", "Limit", "Model", "Opening", "OpenUntil", "Primary"}
	sort.Strings(wantV105Keys)
	for _, tc := range []struct {
		name, writer, answer string
		reflected            bool
	}{
		{"v105_plain", "v105", "42", false},
		{"v105_padded", "v105", string(padded), false},
		{"v105_reflected", "v105", "", true},
		{"s8_plain", "s8", "42", false},
		{"s8_padded", "s8", string(padded), false},
		{"s8_reflected", "s8", "", true},
		{"s9_plain", "s9", "42", false},
		{"s9_reflected", "s9", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			g := deliveryGateway(t, dir)
			answer := tc.answer
			if answer == "" {
				answer = "42"
			}
			deliveryNetwork(t, g, dir, false, answer)
			if res := deliveryPost(t, g, workloadPath); res.Code != http.StatusAccepted {
				t.Fatalf("opening not pending: %d %s", res.Code, res.Body)
			}
			_, raw := probeRewrite(t, dir, tc.writer)
			keys := probeTopKeys(t, raw)
			var s9 privateJournalEntry
			if err := json.Unmarshal(raw, &s9); err != nil || s9.Pending == nil {
				t.Fatalf("s9 reader refused: %v", err)
			}
			var old v105JournalEntry
			if err := json.Unmarshal(raw, &old); err != nil || old.Pending == nil {
				t.Fatalf("v1.0.5 reader refused: %v", err)
			}
			p := s9.Pending
			t.Logf("writer=%s keys=%v fromV105=%v NonceRequired=%v PromptNonce=%d OpenUntil=%d DebitUntil=%d",
				tc.writer, keys, p.fromV105, p.NonceRequired, len(p.PromptNonce), p.OpenUntil, p.Opening.DebitUntil)
			if tc.writer == "v105" && !reflect.DeepEqual(keys, wantV105Keys) {
				t.Fatalf("v1.0.5 key set %v differs from the s9 fixture keys %v", keys, wantV105Keys)
			}
			if want := tc.writer == "v105"; p.fromV105 != want {
				t.Fatalf("fromV105=%v, want %v", p.fromV105, want)
			}
			proj := v105PendingResult{p.Job, p.Model, p.Primary, p.Beacon, p.Committee, p.Key, p.Fee, p.Input, p.Limit, p.OpenUntil, p.DrawTime, p.Opening}
			if !reflect.DeepEqual(&proj, old.Pending) {
				t.Fatalf("s9 and v1.0.5 decode different pending fields:\n%+v\n%+v", proj, *old.Pending)
			}
			last := max(p.OpenUntil, p.Opening.DebitUntil)
			for _, head := range []int64{p.OpenUntil - 1, p.OpenUntil, p.OpenUntil + 1, last, last + 1, last + 10} {
				if a, b := s9.pendingWindowEnded(deliveryID, head), old.pendingWindowEnded(deliveryID, head); a != b {
					t.Fatalf("window at head %d: s9=%v v105=%v", head, a, b)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, "relay-online"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			restarted := newGateway(g.cfg, t.Logf)
			restarted.payer.http.Transport = g.payer.http.Transport
			relay := restarted.jobs.(*networkJobs).relay
			relay.http.Transport = g.jobs.(*networkJobs).relay.http.Transport
			var res sealed
			prompt := "Six times seven?"
			if tc.reflected {
				// The relay hands back the sealed prompt: same nonce, same key, job id as AAD.
				a, err := aesGCM(p.Key)
				if err != nil {
					t.Fatal(err)
				}
				res = sealed{nonce: probeOfferNonce(p.Key), ct: a.Seal(nil, probeOfferNonce(p.Key), []byte(prompt), []byte(deliveryID))}
				relay.http.Transport = fixtureTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasPrefix(r.URL.Path, "/res/") {
						json.NewEncoder(w).Encode(map[string]string{"nonce": hex.EncodeToString(res.nonce), "ct": hex.EncodeToString(res.ct)})
						return
					}
					http.NotFound(w, r)
				}))
			} else {
				r := relay.get("res", deliveryID+"__dm1", 1)
				nonce, _ := hex.DecodeString(strField(r, "nonce"))
				ct, _ := hex.DecodeString(strField(r, "ct"))
				res = sealed{nonce: nonce, ct: ct}
			}
			ref, refErr := v105OpenResult(deliveryID, p.Key, res)
			recovered := deliveryPost(t, restarted, "/internal/workload/reconcile")
			replay := deliveryPost(t, restarted, workloadPath)
			again := deliveryPost(t, restarted, "/internal/workload/reconcile")
			ledger, _ := os.ReadFile(filepath.Join(dir, "ledger"))
			final, _ := os.ReadFile(probeReplyPath(dir))
			got := probeContent(t, recovered.Body.Bytes())
			t.Logf("v105_reference=%q err=%v | recovered=%d content=%q replay=%d again=%d same_bodies=%v ledger=%q pending_left=%v",
				ref, refErr, recovered.Code, got, replay.Code, again.Code,
				bytes.Equal(recovered.Body.Bytes(), replay.Body.Bytes()) && bytes.Equal(recovered.Body.Bytes(), again.Body.Bytes()),
				ledger, bytes.Contains(final, []byte(`"pending"`)))
		})
	}
}
