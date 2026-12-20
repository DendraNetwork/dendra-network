package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
)

func TestReviewerBaseFormatPendingAfterPinnedOpening(t *testing.T) {
	r := newRig(t, 100, nil)
	ts := r.d.journal.now().UTC().Format("2006-01-02T15:04:05Z07:00")
	opening := ts + " devdeadbeef opening escrow_udndr=1000 model=text chain=dendra-fake max_udndr=2000000\n"
	signed := ts + " devdeadbeef open-signed tx=" + strings.Repeat("AB", 32) + " seq=0 fee_udndr=400 limit=50\n"
	released := strings.Replace(signed, "open-signed", "open-released", 1)
	if err := os.WriteFile(filepath.Join(r.dir, "journal.log"), []byte(opening+signed+released), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ask(t, fastOptions("q")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ask(t, fastOptions("q")); err != nil {
		t.Fatalf("second ask refused: %v\njournal:\n%s", err, r.journalText())
	}
	if !strings.Contains(r.journalText(), "devdeadbeef open-abandoned ") {
		t.Fatalf("journal:\n%s", r.journalText())
	}
}

const (
	firstJob = "dev0123456789abcdef0123"
	nextJob  = "dev1111111111111111111a"
)

func recoveryDevice(t *testing.T, seq uint64) (*device, *fakeNet) {
	t.Helper()
	f := &fakeNet{nodeChain: "dendra-local", accts: map[string]*fakeAcct{pinned12Addr: {num: 2, seq: seq}}, jobs: map[string]*fakeJob{}, txs: map[string]seenTx{}}
	hc := &http.Client{Transport: memoryTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cosmos/tx/v1beta1/txs" {
			t.Error("recovery required a transaction index")
			http.Error(w, "transaction indexing is disabled", http.StatusServiceUnavailable)
			return
		}
		f.serveREST(w, r, r.URL.Path, nil)
	})}
	return &device{addr: pinned12Addr, journal: &journal{path: filepath.Join(t.TempDir(), "journal.log"), now: time.Now}, net: &network{ChainID: f.nodeChain}, node: &node{"http://127.0.0.1", hc}}, f
}

func noteRecoveryOpening(t *testing.T, j *journal, jid, scope, hash string, seq uint64, step string) {
	t.Helper()
	for _, entry := range [][2]string{
		{"opening", "escrow_udndr=1 model=text max_udndr=200 " + scope},
		{"open-signed", fmt.Sprintf("tx=%s seq=%d fee_udndr=1 limit=0", hash, seq)},
		{step, "tx=" + hash},
	} {
		if err := j.note(jid, entry[0], entry[1]); err != nil {
			t.Fatal(err)
		}
	}
}

func checkLegacyOpening(t *testing.T, scope string) {
	t.Helper()
	d, _ := recoveryDevice(t, 5)
	occupant := strings.Repeat("B", 64)
	noteRecoveryOpening(t, d.journal, firstJob, scope, strings.Repeat("A", 64), 4, "open-released")
	noteRecoveryOpening(t, d.journal, nextJob, "chain=dendra-local client="+d.addr, occupant, 4, "opened")
	for range 2 {
		if pin, err := d.resolveEarlier(t.Context()); err != nil || pin != nil {
			t.Fatalf("expected the pinned opening to resolve the earlier one, got %v, %v", pin, err)
		}
	}
	lines, err := d.journal.lines()
	if err != nil || !strings.HasSuffix(lines[len(lines)-1], firstJob+" open-abandoned sequence taken by tx="+occupant) {
		t.Fatalf("missing occupant in journal: %v, %v", lines, err)
	}
}

func TestRV14LegacyEntryWithChain(t *testing.T)    { checkLegacyOpening(t, "chain=dendra-local") }
func TestRV14LegacyEntryWithoutChain(t *testing.T) { checkLegacyOpening(t, "") }

func squattedOpening(t *testing.T, seq uint64) (*device, *fakeNet, string) {
	t.Helper()
	d, f := recoveryDevice(t, seq)
	hash := strings.Repeat("A", 64)
	noteRecoveryOpening(t, d.journal, firstJob, "chain=dendra-local client="+d.addr, hash, 4, "open-unknown")
	f.jobs[firstJob] = &fakeJob{id: firstJob, creator: bech32Of(secp256k1.GenPrivKey().PubKey().(*secp256k1.PubKey)), model: "text", fee: 1, state: "open"}
	return d, f, hash
}

func TestRV14SquattedJobIDFailedInBlock(t *testing.T) {
	d, f, hash := squattedOpening(t, 5)
	f.txs[hash] = seenTx{code: 18, log: "job already exists"}
	for range 2 {
		if pin, err := d.resolveEarlier(t.Context()); err != nil || pin != nil {
			t.Fatalf("expected the failure receipt to close the opening, got %v, %v", pin, err)
		}
	}
	lines, err := d.journal.lines()
	if err != nil || !strings.HasSuffix(lines[len(lines)-1], firstJob+" failed-in-block code=18") {
		t.Fatalf("missing failed opening in journal: %v, %v", lines, err)
	}
}

func TestRV14SquattedJobIDNeverLanded(t *testing.T) {
	d, _, _ := squattedOpening(t, 4)
	for range 2 {
		if pin, err := d.resolveEarlier(t.Context()); err != nil || pin == nil || *pin != 4 {
			t.Fatalf("expected another opening pinned to sequence 4, got %v, %v", pin, err)
		}
	}
	lines, err := d.journal.lines()
	if err != nil || !strings.Contains(lines[len(lines)-1], firstJob+" open-released ") {
		t.Fatalf("opening should still be pending: %v, %v", lines, err)
	}
}

func TestIncompleteJobOwnerKeepsOpeningPending(t *testing.T) {
	d, f, hash := squattedOpening(t, 5)
	f.txs[hash] = seenTx{code: 18}
	for _, owner := range []string{"", "unknown", strings.ToUpper(d.addr)} {
		f.jobs[firstJob].creator = owner
		if pin, err := d.resolveEarlier(t.Context()); err == nil || pin != nil {
			t.Fatalf("treated client %q as another account: pin %v, error %v", owner, pin, err)
		}
		lines, err := d.journal.lines()
		if err != nil || !strings.Contains(lines[len(lines)-1], firstJob+" open-unknown ") {
			t.Fatalf("expected an unresolved opening: %v, %v", lines, err)
		}
	}
}

func TestRV14TwoOpenedSameSlot(t *testing.T) {
	d, _ := recoveryDevice(t, 3)
	scope := "chain=dendra-local client=" + d.addr
	noteRecoveryOpening(t, d.journal, firstJob, scope, strings.Repeat("A", 64), 0, "opened")
	noteRecoveryOpening(t, d.journal, nextJob, scope, strings.Repeat("B", 64), 0, "opened")
	var messages strings.Builder
	d.logf = func(format string, args ...any) { fmt.Fprintf(&messages, format, args...) }
	for range 2 {
		if pin, err := d.resolveEarlier(t.Context()); err != nil || pin != nil {
			t.Fatalf("closed history blocked a new opening: %v, %v", pin, err)
		}
	}
	for _, want := range []string{firstJob, nextJob, "archive"} {
		if !strings.Contains(messages.String(), want) {
			t.Fatalf("missing %q in repair message %q", want, messages.String())
		}
	}
	noteRecoveryOpening(t, d.journal, "pending", scope, strings.Repeat("C", 64), 3, "open-unknown")
	if pin, err := d.resolveEarlier(t.Context()); err != nil || pin == nil || *pin != 3 {
		t.Fatalf("unrelated sequence should remain pinned: %v, %v", pin, err)
	}
	noteRecoveryOpening(t, d.journal, "ambiguous", scope, strings.Repeat("D", 64), 0, "open-unknown")
	if pin, err := d.resolveEarlier(t.Context()); err == nil || pin != nil || !strings.Contains(err.Error(), firstJob) || !strings.Contains(err.Error(), nextJob) {
		t.Fatalf("ambiguous sequence should require repair: %v, %v", pin, err)
	}
}
