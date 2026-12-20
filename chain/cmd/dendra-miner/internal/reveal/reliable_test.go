package reveal

// The bench of G127: how an honest reveal gets lost, and what keeps it. Each test is one way a reveal used to
// be lost, and runs the worker against a chain and a relay
// held in the test:
//
//   - the chain is this test binary run as `dendrad` (TestMain), answering from a world file named by
//     MINER_WORLD, the one variable of chaincli.ChildEnv a bench may set;
//   - the relay is an httptest server, write-once like the real one, that can be cut and restored.
//
// Nothing here reaches a network, a Docker volume or a real key.

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/types/bech32"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

const primaryID = "dm1primary"

func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "dendrad" {
		os.Exit(fakeDendrad(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// fakeWorld is the chain the fake `dendrad` answers from.
type fakeWorld struct {
	Height     uint64                    `json:"height"`
	Step       uint64                    `json:"step"`
	StatusDown bool                      `json:"status_down"`
	JobsDown   bool                      `json:"jobs_down"`
	JobsFlaky  int                       `json:"jobs_flaky"` // list-job calls that fail before one answers
	Params     map[string]any            `json:"params"`
	Jobs       []map[string]any          `json:"jobs"`
	Miners     []map[string]any          `json:"miners"`
	Juries     map[string]map[string]any `json:"juries"`
	Address    string                    `json:"address"`
	SignKey    string                    `json:"sign_key"`
	TxRefusals int                       `json:"tx_refusals"`
	TxDrops    int                       `json:"tx_drops"` // broadcasts accepted (code 0) that never execute
	JuryReads  int                       `json:"jury_reads"`
	TxCode     uint64                    `json:"tx_code"`
	TxLog      string                    `json:"tx_log"`
	Commits    map[string]string         `json:"commits"`
	Txs        [][]string                `json:"txs"`
}

func loadWorld(path string) (fakeWorld, error) {
	var w fakeWorld
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, &w)
	}
	return w, err
}

func saveWorld(path string, w fakeWorld) error {
	b, err := json.Marshal(w)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0600)
}

func positional(args []string) []string {
	for i, a := range args {
		if a == "--" {
			return args[i+1:]
		}
	}
	return nil
}

func has(args []string, flag string) bool {
	for _, a := range args {
		if a == flag {
			return true
		}
	}
	return false
}

// fakeDendrad answers one `dendrad` call from the world; a call it does not know is an error.
func fakeDendrad(args []string) int {
	path := os.Getenv("MINER_WORLD")
	w, err := loadWorld(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error: world unreadable:", err)
		return 3
	}
	emit := func(v any) int {
		b, _ := json.Marshal(v)
		fmt.Println(string(b))
		return 0
	}
	fail := func(msg string) int {
		fmt.Fprintln(os.Stderr, msg)
		return 1
	}
	head := strings.Join(args[:min(3, len(args))], " ")
	switch {
	case len(args) > 0 && args[0] == "status":
		if w.StatusDown {
			return fail("Error: node down")
		}
		h := w.Height
		w.Height += w.Step
		if err := saveWorld(path, w); err != nil {
			return fail("Error: " + err.Error())
		}
		return emit(map[string]any{"sync_info": map[string]any{"latest_block_height": strconv.FormatUint(h, 10)}})
	case head == "query auth account":
		return emit(map[string]any{"account": map[string]any{"base_account": map[string]any{"account_number": "9", "sequence": "2"}}})
	case len(args) > 2 && args[0] == "tx" && args[1] == "sign":
		raw, err := os.ReadFile(args[2])
		if err != nil {
			return fail("Error: " + err.Error())
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			return fail("Error: " + err.Error())
		}
		memo := wire.Text(wire.Obj(doc["body"])["memo"])
		msg, err := relay.SignBytes(memo, w.Address, 9, 2)
		if err != nil {
			return fail("Error: " + err.Error())
		}
		kb, _ := hex.DecodeString(w.SignKey)
		key := &secp256k1.PrivKey{Key: kb}
		sig, err := key.Sign(msg)
		if err != nil {
			return fail("Error: " + err.Error())
		}
		return emit(map[string]any{
			"auth_info": map[string]any{"signer_infos": []any{map[string]any{
				"public_key": map[string]any{"key": base64.StdEncoding.EncodeToString(key.PubKey().Bytes())},
				"mode_info":  map[string]any{"single": map[string]any{"mode": "SIGN_MODE_LEGACY_AMINO_JSON"}}}}},
			"signatures": []any{base64.StdEncoding.EncodeToString(sig)}})
	case head == "query jobs list-job":
		if w.JobsDown {
			return fail("Error: rpc error: code = Unavailable desc = node down")
		}
		if w.JobsFlaky > 0 {
			w.JobsFlaky--
			if err := saveWorld(path, w); err != nil {
				return fail("Error: " + err.Error())
			}
			return fail(`Error: post failed: Post "https://api.example/rpc": read: connection reset by peer`)
		}
		return emit(map[string]any{"job": w.Jobs, "pagination": map[string]any{}})
	case head == "query jobs list-miner":
		return emit(map[string]any{"miner": w.Miners, "pagination": map[string]any{}})
	case head == "query jobs get-commit":
		pos := positional(args)
		if len(pos) != 1 || w.Commits[pos[0]] == "" {
			return fail("Error: rpc error: code = NotFound desc = not found")
		}
		return emit(map[string]any{"commit": map[string]any{"job_id": pos[0], "promptCommit": w.Commits[pos[0]]}})
	case head == "query jobs audit-committee":
		w.JuryReads++
		if err := saveWorld(path, w); err != nil {
			return fail("Error: " + err.Error())
		}
		pos := positional(args)
		if has(args, "--redo") || len(pos) != 1 || w.Juries[pos[0]] == nil {
			return fail("Error: rpc error: code = NotFound desc = no jury anchored for this job")
		}
		return emit(w.Juries[pos[0]])
	case head == "query jobs params":
		if w.Params == nil {
			return fail("Error: rpc error: code = Unavailable desc = node down")
		}
		return emit(map[string]any{"params": w.Params})
	case head == "tx jobs create-commit":
		pos := positional(args)
		w.Txs = append(w.Txs, pos)
		code, log := uint64(0), ""
		if w.TxRefusals > 0 {
			w.TxRefusals--
			code, log = w.TxCode, w.TxLog
		} else if w.TxDrops > 0 {
			w.TxDrops--
		} else if len(pos) > 1 {
			if w.Commits == nil {
				w.Commits = map[string]string{}
			}
			w.Commits[pos[0]] = pos[1]
		}
		if err := saveWorld(path, w); err != nil {
			return fail("Error: " + err.Error())
		}
		return emit(map[string]any{"txhash": strings.Repeat("AB", 32), "code": code, "raw_log": log})
	}
	return fail("Error: unexpected command " + strings.Join(args, " "))
}

// fakeRelay is a write-once relay that can be cut.
type fakeRelay struct {
	mu         sync.Mutex
	down       bool
	refuseOnce map[string]bool
	stored     map[string][]byte
	posts      map[string]int
	get        map[string]wire.Object
}

func (f *fakeRelay) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		rw.WriteHeader(503)
		return
	}
	key := strings.TrimPrefix(r.URL.Path, "/")
	switch r.Method {
	case "GET":
		if v, ok := f.get[key]; ok {
			_ = json.NewEncoder(rw).Encode(v)
			return
		}
		if b, ok := f.stored[key]; ok {
			_, _ = rw.Write(b)
			return
		}
		rw.WriteHeader(404)
	case "POST":
		if r.Header.Get("X-Dendra-Sig") == "" {
			rw.WriteHeader(401)
			return
		}
		b, _ := io.ReadAll(r.Body)
		f.posts[key]++
		if f.refuseOnce[key] {
			delete(f.refuseOnce, key)
			rw.WriteHeader(503)
			return
		}
		if _, ok := f.stored[key]; ok {
			rw.WriteHeader(409)
			return
		}
		f.stored[key] = b
		rw.WriteHeader(201)
	}
}

func (f *fakeRelay) setDown(v bool) { f.mu.Lock(); f.down = v; f.mu.Unlock() }

func (f *fakeRelay) postsTo(key string) int { f.mu.Lock(); defer f.mu.Unlock(); return f.posts[key] }

func (f *fakeRelay) storedAt(key string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stored[key]
}

// rig is one primary, its jurors, the chain and the relay.
type rig struct {
	t      *testing.T
	dir    string
	world  string
	relay  *fakeRelay
	url    string
	sk     []byte
	jurors map[string]*ecdh.PrivateKey
	addr   string
	log    bytes.Buffer
}

func sealedParams(commit, rounds uint64) map[string]any {
	return map[string]any{"sealed_verdicts": true, "verdict_commit_blocks": strconv.FormatUint(commit, 10),
		"verdict_reveal_blocks": "5", "audit_max_rounds": strconv.FormatUint(rounds, 10), "audit_resolve_timeout": "240"}
}

func openParams(timeout uint64) map[string]any {
	return map[string]any{"audit_resolve_timeout": strconv.FormatUint(timeout, 10)}
}

func prompt(job string) string { return "Question of " + job + " caf\u00e9" }
func answer(job string) string { return "Answer of " + job }

func fakeChainRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, dir: t.TempDir(), jurors: map[string]*ecdh.PrivateKey{}}
	bin := filepath.Join(r.dir, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, filepath.Join(bin, "dendrad")); err != nil {
		t.Fatal(err)
	}
	chaincli.Use(&chaincli.Runner{Bin: filepath.Join(bin, "dendrad")})
	t.Cleanup(func() { chaincli.Use(nil) })
	r.world = filepath.Join(r.dir, "world.json")
	t.Setenv("MINER_WORLD", r.world)
	return r
}

func newRig(t *testing.T, jobs []string, members []string, anchored uint64, params map[string]any) *rig {
	t.Helper()
	r := fakeChainRig(t)
	primary, _ := ecdh.X25519().GenerateKey(rand.Reader)
	client, _ := ecdh.X25519().GenerateKey(rand.Reader)
	r.sk = primary.Bytes()
	signing := secp256k1.GenPrivKey()
	addr, err := bech32.ConvertAndEncode("dendra", signing.PubKey().Address())
	if err != nil {
		t.Fatal(err)
	}
	r.addr = addr
	r.relay = &fakeRelay{refuseOnce: map[string]bool{}, stored: map[string][]byte{}, posts: map[string]int{}, get: map[string]wire.Object{}}
	srv := httptest.NewServer(r.relay)
	t.Cleanup(srv.Close)
	r.url = srv.URL

	w := fakeWorld{Height: anchored + 1, Params: params, Juries: map[string]map[string]any{}, Address: r.addr,
		SignKey: hex.EncodeToString(signing.Key), Commits: map[string]string{}}
	for _, j := range []string{"dm1jurora", "dm1jurorb", "dm1jurorc"} {
		k, _ := ecdh.X25519().GenerateKey(rand.Reader)
		r.jurors[j] = k
		w.Miners = append(w.Miners, map[string]any{"miner_id": j, "enc_pubkey": hex.EncodeToString(k.PublicKey().Bytes())})
	}
	w.Miners = append(w.Miners, map[string]any{"miner_id": primaryID, "enc_pubkey": hex.EncodeToString(primary.PublicKey().Bytes())})
	for _, job := range jobs {
		w.Jobs = append(w.Jobs, map[string]any{"job_id": job, "state": "done+paid+optimistic+disputed", "miner_id": primaryID})
		w.Juries[job] = jury(members, anchored)
		k, err := SessionKey(client.Bytes(), primary.PublicKey().Bytes(), job)
		if err != nil {
			t.Fatal(err)
		}
		a, _ := gcm(k)
		seal := func(pt string) (string, string) {
			n := make([]byte, a.NonceSize())
			_, _ = rand.Read(n)
			return hex.EncodeToString(n), hex.EncodeToString(a.Seal(nil, n, []byte(pt), []byte(job)))
		}
		n, ct := seal(prompt(job))
		r.relay.get["req/"+job+"__"+primaryID] = wire.Object{"client_eph_pk": hex.EncodeToString(client.PublicKey().Bytes()), "nonce": n, "ct": ct}
		n, ct = seal(answer(job))
		r.relay.get["res/"+job+"__"+primaryID] = wire.Object{"nonce": n, "ct": ct}
	}
	if err := saveWorld(r.world, w); err != nil {
		t.Fatal(err)
	}
	return r
}

func jury(members []string, anchored uint64) map[string]any {
	list := make([]any, len(members))
	for i, m := range members {
		list[i] = m
	}
	return map[string]any{"members": list, "anchored_height": strconv.FormatUint(anchored, 10)}
}

func (r *rig) edit(f func(*fakeWorld)) {
	r.t.Helper()
	w, err := loadWorld(r.world)
	if err != nil {
		r.t.Fatal(err)
	}
	f(&w)
	if err := saveWorld(r.world, w); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) read() fakeWorld {
	r.t.Helper()
	w, err := loadWorld(r.world)
	if err != nil {
		r.t.Fatal(err)
	}
	return w
}

func (r *rig) worker(state string) *Worker {
	ch := &chaincli.Chain{ID: primaryID, ChainID: "bench-1", Backend: "test"}
	return &Worker{ID: primaryID, SK: append([]byte{}, r.sk...), Chain: ch, Relay: &relay.Client{URL: r.url, ID: primaryID},
		Signer: &relay.Signer{Chain: ch, Address: r.addr, Dir: r.dir}, EpochBlocks: 600, Poll: 1, StatePath: state, Log: &r.log}
}

func revealKey(job, juror string) string { return "reveal/" + job + "__" + juror + "__" + primaryID }

// opened is the reveal a juror reads, opened with its key.
func (r *rig) opened(job, juror string) map[string]string {
	r.t.Helper()
	raw := r.relay.storedAt(revealKey(job, juror))
	if raw == nil {
		r.t.Fatalf("no reveal of %s for %s", job, juror)
	}
	var env map[string]string
	if err := json.Unmarshal(raw, &env); err != nil {
		r.t.Fatal(err)
	}
	eph, _ := hex.DecodeString(env["client_eph_pk"])
	k, err := SessionKey(r.jurors[juror].Bytes(), eph, Info)
	if err != nil {
		r.t.Fatal(err)
	}
	a, _ := gcm(k)
	nonce, _ := hex.DecodeString(env["nonce"])
	ct, _ := hex.DecodeString(env["ct"])
	pt, err := a.Open(nil, nonce, ct, nil)
	if err != nil {
		r.t.Fatal("the juror cannot open its reveal:", err)
	}
	var out map[string]string
	if err := json.Unmarshal(pt, &out); err != nil {
		r.t.Fatal(err)
	}
	return out
}

func (r *rig) wantReveal(job, juror string) {
	r.t.Helper()
	got := r.opened(job, juror)
	if got["prompt"] != prompt(job) || got["answer"] != answer(job) || got["psalt"] != PromptSalt(r.sk, job) {
		r.t.Fatalf("reveal of %s for %s: %v", job, juror, got)
	}
}

func jobStatus(t *testing.T, w *Worker, job string) map[string]any {
	t.Helper()
	b, err := json.Marshal(w.Status())
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Jobs []map[string]any `json:"jobs"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	for _, j := range doc.Jobs {
		if j["job"] == job {
			return j
		}
	}
	t.Fatalf("no status for %s in %s", job, b)
	return nil
}

var t0 = time.Unix(1_800_000_000, 0)

// Loss 4: a juror drawn in a replacement round never received the reveal, since a job revealed once was done.
func TestReplacementJurorGetsTheReveal(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora", "dm1jurorb"}, 100, sealedParams(10, 2))
	w := r.worker("")
	w.Pass(t0)
	r.wantReveal("job1", "dm1jurora")
	r.wantReveal("job1", "dm1jurorb")
	// The commit phase closes at 110 with b mute: b is replaced by c, and a new phase runs to 120.
	r.edit(func(x *fakeWorld) { x.Height = 111; x.Juries["job1"] = jury([]string{"dm1jurora", "dm1jurorc"}, 100) })
	w.Pass(t0.Add(2 * time.Minute))
	r.wantReveal("job1", "dm1jurorc")
	for _, j := range []string{"dm1jurora", "dm1jurorb", "dm1jurorc"} {
		if n := r.relay.postsTo(revealKey("job1", j)); n != 1 {
			t.Fatalf("%s received %d deposit(s), want exactly 1", j, n)
		}
	}
}

func TestJobDiscoveryDoesNotDependOnLocalHistory(t *testing.T) {
	r := fakeChainRig(t)
	x := fakeWorld{Height: 101, Jobs: []map[string]any{
		{"job_id": "own", "state": "done+paid+optimistic+disputed", "miner_id": primaryID},
		{"job_id": "foreign", "state": "done+paid+optimistic+disputed", "miner_id": "dm1other"},
		{"job_id": "uncontested", "state": "done+paid+optimistic", "miner_id": primaryID},
		{"job_id": "resolved", "state": "done+paid+optimistic+disputed+resolved", "miner_id": primaryID},
		{"job_id": "bad/path", "state": "done+paid+optimistic+disputed", "miner_id": primaryID},
	}}
	if err := saveWorld(r.world, x); err != nil {
		t.Fatal(err)
	}
	w := r.worker(filepath.Join(r.dir, "missing-state.json"))
	w.NoMarker = true
	w.Pass(t0)
	if len(w.state.Jobs) != 1 || w.state.Jobs["own"] == nil || r.read().JuryReads == 0 {
		t.Fatalf("the walk did not select just the primary's disputed job: %v", w.state.Jobs)
	}
}

// Loss 6: nothing stopped a deposit after the last commit phase a juror could use.
func TestNoDepositOnceTheWindowIsClosed(t *testing.T) {
	for _, c := range []struct {
		height uint64
		want   int
	}{{109, 1}, {110, 0}, {150, 0}} {
		r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 100, sealedParams(10, 1))
		r.edit(func(x *fakeWorld) { x.Height = c.height })
		w := r.worker("")
		w.Pass(t0)
		if n := r.relay.postsTo(revealKey("job1", "dm1jurora")); n != c.want {
			t.Fatalf("height %d: %d deposit(s), want %d", c.height, n, c.want)
		}
		if c.want == 0 {
			if st := jobStatus(t, w, "job1"); st["phase"] != PhaseClosed {
				t.Fatalf("height %d: phase %v", c.height, st["phase"])
			}
			if !strings.Contains(r.log.String(), "alert: ") {
				t.Fatalf("height %d: a window closed before the reveal raised no alert:\n%s", c.height, r.log.String())
			}
		}
	}
}

// Loss 3: a marker refused once was retried only at the next epoch change, and the retry then failed on the
// relay's 409 for its own list.
func TestMarkerRefusedOnceIsAnchoredAgain(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 0, nil)
	r.edit(func(x *fakeWorld) {
		x.Height = 590
		x.TxRefusals, x.TxCode, x.TxLog = 1, 11, "out of gas in location: WriteFlat"
	})
	w := r.worker("")
	w.Pass(t0)
	r.wantReveal("job1", "dm1jurora")
	r.edit(func(x *fakeWorld) { x.Height = 600 })
	w.Pass(t0.Add(4 * time.Second))
	if c := r.read().Commits[MarkerKey(0, primaryID)]; c != "" {
		t.Fatal("the refusal was not applied by the bench")
	}
	r.edit(func(x *fakeWorld) { x.Height = 601 })
	w.Pass(t0.Add(2 * time.Minute))
	if c := r.read().Commits[MarkerKey(0, primaryID)]; c != MerkleRoot([]string{"job1"}) {
		t.Fatalf("marker of epoch 0 not anchored after one refusal: %q\n%s", c, r.log.String())
	}
	if n := len(r.read().Txs); n != 2 {
		t.Fatalf("%d marker transaction(s), want 2", n)
	}
}

// A marker the chain already holds ("index already set") is anchored: neither retried nor kept pending.
func TestMarkerAlreadySetIsAnchored(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 0, nil)
	r.edit(func(x *fakeWorld) {
		x.Height = 590
		x.TxRefusals, x.TxCode, x.TxLog = 1, 18, "failed to execute message; message index: 0: index already set: invalid request"
	})
	w := r.worker("")
	w.Pass(t0)
	r.edit(func(x *fakeWorld) { x.Height = 600 })
	w.Pass(t0.Add(time.Second))
	r.edit(func(x *fakeWorld) { x.Height = 601 })
	w.Pass(t0.Add(2 * time.Minute))
	if n := len(r.read().Txs); n != 1 {
		t.Fatalf("%d marker transaction(s) for a marker already set, want 1", n)
	}
	if p, _ := w.Status()["markers_pending"].([]any); len(p) != 0 {
		t.Fatalf("a marker already set is still pending: %v", p)
	}
}

// Loss 2: a restart lost the deliveries (every juror sealed again) and the jobs of the epoch's marker.
func TestRestartKeepsDeliveriesAndTheMarker(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora", "dm1jurorb"}, 0, nil)
	state := filepath.Join(r.dir, "state", "reveal-"+primaryID+".json")
	r.edit(func(x *fakeWorld) { x.Height = 590 })
	r.worker(state).Pass(t0)
	r.wantReveal("job1", "dm1jurora")
	r.edit(func(x *fakeWorld) { x.Height = 600 })
	again := r.worker(state)
	again.Pass(t0.Add(3 * time.Second))
	for _, j := range []string{"dm1jurora", "dm1jurorb"} {
		if n := r.relay.postsTo(revealKey("job1", j)); n != 1 {
			t.Fatalf("%s received %d deposit(s) across the restart, want 1", j, n)
		}
	}
	if c := r.read().Commits[MarkerKey(0, primaryID)]; c != MerkleRoot([]string{"job1"}) {
		t.Fatalf("the marker of the epoch before the restart was not anchored: %q\n%s", c, r.log.String())
	}
}

// Loss 2, the other side: a restart between the dispute and the reveal (relay cut before it) resumes the reveal
// with the window it had read, and a restart once the window is over deposits nothing.
func TestRestartBeforeTheReveal(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora", "dm1jurorb"}, 100, sealedParams(20, 1))
	state := filepath.Join(r.dir, "reveal.json")
	r.relay.setDown(true)
	r.worker(state).Pass(t0)
	if n := r.relay.postsTo(revealKey("job1", "dm1jurora")); n != 0 {
		t.Fatal("a deposit reached a relay that is down")
	}
	r.relay.setDown(false)
	r.edit(func(x *fakeWorld) { x.Height = 110; x.Params = nil }) // the restarted worker cannot read the params
	w := r.worker(state)
	w.Pass(t0.Add(time.Minute))
	r.wantReveal("job1", "dm1jurora")
	r.wantReveal("job1", "dm1jurorb")
	if st := jobStatus(t, w, "job1"); st["window"] == nil {
		t.Fatalf("the window read before the restart was lost: %v", st)
	}
	// A third process, after the window: the record says when it ended, and nothing goes out.
	r.edit(func(x *fakeWorld) { x.Height = 120; x.Juries["job1"] = jury([]string{"dm1jurora", "dm1jurorc"}, 100) })
	late := r.worker(state)
	late.Pass(t0.Add(2 * time.Minute))
	if n := r.relay.postsTo(revealKey("job1", "dm1jurorc")); n != 0 {
		t.Fatal("a deposit after the window's end")
	}
	if st := jobStatus(t, late, "job1"); st["phase"] != PhaseClosed {
		t.Fatalf("after the window: %v", st)
	}
}

// Loss 1: a relay cut during the window left nothing in the logs nor in the status; restored, it delivers.
func TestRelayCutThenRestored(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora", "dm1jurorb"}, 100, sealedParams(20, 1))
	r.relay.setDown(true)
	w := r.worker("")
	for i, c := range []struct {
		height uint64
		phase  string
	}{{101, PhaseOnTime}, {111, PhaseLate}, {116, PhaseClosing}} {
		r.edit(func(x *fakeWorld) { x.Height = c.height })
		w.Pass(t0.Add(time.Duration(i) * time.Second))
		if st := jobStatus(t, w, "job1"); st["phase"] != c.phase {
			t.Fatalf("height %d with the relay cut: phase %v, want %s", c.height, st["phase"], c.phase)
		}
	}
	if !strings.Contains(r.log.String(), "alert: ") {
		t.Fatalf("no alert while the window closes:\n%s", r.log.String())
	}
	r.relay.setDown(false)
	r.edit(func(x *fakeWorld) { x.Height = 117 })
	w.Pass(t0.Add(10 * time.Second))
	r.wantReveal("job1", "dm1jurora")
	r.wantReveal("job1", "dm1jurorb")
	if st := jobStatus(t, w, "job1"); st["phase"] != PhaseRevealed {
		t.Fatalf("after the relay came back: %v", st)
	}
}

// A deposit refused once by the relay is made again, and only that one.
func TestDepositRefusedOnceIsRetried(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora", "dm1jurorb"}, 100, sealedParams(20, 1))
	r.relay.refuseOnce[revealKey("job1", "dm1jurorb")] = true
	w := r.worker("")
	w.Pass(t0)
	w.Pass(t0.Add(time.Second))
	r.wantReveal("job1", "dm1jurorb")
	if a, b := r.relay.postsTo(revealKey("job1", "dm1jurora")), r.relay.postsTo(revealKey("job1", "dm1jurorb")); a != 1 || b != 2 {
		t.Fatalf("deposits: a %d, b %d; want 1 and 2", a, b)
	}
}

// The params unread are not a closed window: the reveal goes out, and the status says the window is unknown.
func TestUnreadParamsStillReveal(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 100, nil)
	w := r.worker("")
	w.Pass(t0)
	r.wantReveal("job1", "dm1jurora")
	if st := jobStatus(t, w, "job1"); st["phase"] != PhaseRevealed || st["window"] != nil {
		t.Fatalf("status: %v", st)
	}
}

// The state survives a restart without a secret: job and juror names and heights only, owner-only rights.
func TestStateHoldsNoSecret(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 100, sealedParams(20, 1))
	state := filepath.Join(r.dir, "state", "reveal.json")
	r.worker(state).Pass(t0)
	r.wantReveal("job1", "dm1jurora")
	raw, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{prompt("job1"), answer("job1"), "caf", PromptSalt(r.sk, "job1"), hex.EncodeToString(r.sk)} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("the state holds %q:\n%s", secret, raw)
		}
	}
	for path, want := range map[string]os.FileMode{state: 0600, filepath.Dir(state): 0700} {
		fi, err := os.Stat(path)
		if err != nil || fi.Mode().Perm() != want {
			t.Fatalf("%s: mode %v, want %v (%v)", path, fi.Mode().Perm(), want, err)
		}
	}
}

// An unreadable state is set aside, never erased, and the worker carries on.
func TestUnreadableStateIsSetAside(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 100, sealedParams(20, 1))
	state := filepath.Join(r.dir, "reveal.json")
	if err := os.WriteFile(state, []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	r.worker(state).Pass(t0)
	r.wantReveal("job1", "dm1jurora")
	kept, _ := filepath.Glob(state + ".unreadable-*")
	if len(kept) != 1 {
		t.Fatalf("the unreadable state was not kept aside: %v", kept)
	}
	if b, _ := os.ReadFile(kept[0]); string(b) != "{not json" {
		t.Fatalf("the state kept aside changed: %q", b)
	}
	if !strings.Contains(r.log.String(), "alert: ") {
		t.Fatal("no alert for an unreadable state")
	}
}

// A marker list the relay already holds with other jobs is never anchored over: its root would not be ours.
func TestForeignMarkerListIsNotAnchored(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 0, nil)
	other, _ := json.Marshal(map[string]any{"epoch": 0, "miner": primaryID, "root": MerkleRoot([]string{"job0"}), "jobs": []string{"job0"}})
	r.relay.stored["reveal/"+ListKey(0, primaryID)] = other
	r.edit(func(x *fakeWorld) { x.Height = 590 })
	w := r.worker("")
	w.Pass(t0)
	r.edit(func(x *fakeWorld) { x.Height = 600 })
	w.Pass(t0.Add(time.Second))
	if n := len(r.read().Txs); n != 0 {
		t.Fatalf("%d marker transaction(s) over a list that is not this miner's", n)
	}
	if !strings.Contains(r.log.String(), "alert: ") {
		t.Fatal("no alert for a marker that cannot be anchored")
	}
}

func TestWindowRules(t *testing.T) {
	w, ok := WindowOf(&Rules{Sealed: true, CommitBlocks: 10, MaxRounds: 2, ResolveTimeout: 240}, 100)
	if !ok {
		t.Fatal("window unread")
	}
	for _, c := range []struct {
		h, target uint64
		open      bool
	}{{100, 110, true}, {101, 110, true}, {110, 110, true}, {111, 120, true}, {119, 120, true}, {120, 120, false}, {125, 120, false}} {
		if w.Target(c.h) != c.target || w.Open(c.h) != c.open {
			t.Fatalf("height %d: target %d open %v", c.h, w.Target(c.h), w.Open(c.h))
		}
	}
	for h, want := range map[uint64]string{101: PhaseOnTime, 105: PhaseLate, 108: PhaseClosing, 110: PhaseClosing, 111: PhaseOnTime, 120: PhaseClosed} {
		if got := w.Phase(h); got != want {
			t.Fatalf("height %d: phase %s, want %s", h, got, want)
		}
	}
	open, ok := WindowOf(&Rules{ResolveTimeout: 240}, 100)
	if !ok || open.Target(5000) != 340 || !open.Open(5000) || open.Phase(339) != PhaseClosing || open.Phase(400) != PhaseLate {
		t.Fatal("open jury window", open)
	}
	if _, ok := WindowOf(&Rules{Sealed: true, CommitBlocks: 10, MaxRounds: 1}, 0); ok {
		t.Fatal("a jury without its seating height has a window")
	}
	if _, ok := WindowOf(nil, 100); ok {
		t.Fatal("unread rules gave a window")
	}
}

// The back-off never jumps past the end: at most half the time left, so a last attempt always comes first.
func TestBackoffLeavesALastAttempt(t *testing.T) {
	for k := 0; k < 20; k++ {
		for _, remaining := range []uint64{0, 1, 2, 7, 40, 500} {
			d := RecheckDelay(k, 4)
			if got := capDelay(d, remaining, true, 5, 4); got > float64(remaining)*5/2 || got > d {
				t.Fatalf("attempt %d, %d block(s) left: delay %g", k, remaining, got)
			}
			if got := capDelay(d, remaining, true, 0, 4); got > 4 {
				t.Fatalf("attempt %d without a block time: delay %g above the poll", k, got)
			}
		}
		if capDelay(RecheckDelay(k, 4), 0, false, 5, 4) != RecheckDelay(k, 4) {
			t.Fatal("a job without a deadline lost its back-off")
		}
	}
}

// The findings of the two reviews of the first delivery, one test each.

// Review C1: a height not read in the round never opens a sealed window, nor does an older one.
func TestHeightUnreadDepositsNothing(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 100, sealedParams(10, 1))
	r.edit(func(x *fakeWorld) { x.Height = 105 })
	r.relay.setDown(true)
	w := r.worker("")
	w.Pass(t0) // the window is dated, the height read: 105
	r.relay.setDown(false)
	r.edit(func(x *fakeWorld) { x.Height = 150; x.StatusDown = true })
	w.Pass(t0.Add(time.Second))
	if n := r.relay.postsTo(revealKey("job1", "dm1jurora")); n != 0 {
		t.Fatalf("%d deposit(s) with the height unread (chain at 150, window ended at 110)", n)
	}
	r.edit(func(x *fakeWorld) { x.Height = 108; x.StatusDown = false })
	w.Pass(t0.Add(2 * time.Second))
	r.wantReveal("job1", "dm1jurora")
}

// Reviews C2 and pannes 1: the params are read for each jury, never once for the process.
func TestRulesReadForEachJury(t *testing.T) {
	r := newRig(t, []string{"job1", "job2"}, []string{"dm1jurora"}, 100, sealedParams(10, 1))
	var later map[string]any
	r.edit(func(x *fakeWorld) { later = x.Jobs[1]; x.Jobs = x.Jobs[:1] })
	w := r.worker("")
	w.Pass(t0)
	r.wantReveal("job1", "dm1jurora")
	// A vote raises audit_max_rounds; job2's jury is seated at 200 under the new params, so it ends at 220.
	r.edit(func(x *fakeWorld) {
		x.Params = sealedParams(10, 2)
		x.Jobs = append(x.Jobs, later)
		x.Juries["job2"] = jury([]string{"dm1jurora"}, 200)
		x.Height = 201
	})
	w.Pass(t0.Add(2 * time.Minute))
	r.wantReveal("job2", "dm1jurora")
	r.edit(func(x *fakeWorld) { x.Height = 211; x.Juries["job2"] = jury([]string{"dm1jurora", "dm1jurorc"}, 200) })
	w.Pass(t0.Add(4 * time.Minute))
	r.wantReveal("job2", "dm1jurorc")
}

// Reviews C5 and pannes 2: after an incomplete reveal the jury is read again, never taken from the last round.
func TestStaleJuryNotReusedAfterIncomplete(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora", "dm1jurorb"}, 100, sealedParams(10, 2))
	r.relay.refuseOnce[revealKey("job1", "dm1jurorb")] = true
	w := r.worker("")
	w.Pass(t0)
	r.edit(func(x *fakeWorld) { x.Height = 111; x.Juries["job1"] = jury([]string{"dm1jurora", "dm1jurorc"}, 100) })
	w.Pass(t0.Add(time.Second))
	r.wantReveal("job1", "dm1jurorc")
	if n := r.relay.postsTo(revealKey("job1", "dm1jurorb")); n != 1 {
		t.Fatalf("the retired juror b received %d deposit attempt(s), want only the refused one", n)
	}
}

// Review pannes 3: a marker the chain holds is read there, so a restart after its transaction sends nothing.
func TestMarkerFoundOnChainIsNotSentAgain(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 0, nil)
	state := filepath.Join(r.dir, "reveal.json")
	r.edit(func(x *fakeWorld) { x.Height = 590 })
	r.worker(state).Pass(t0)
	r.edit(func(x *fakeWorld) { x.Height = 600; x.Commits[MarkerKey(0, primaryID)] = MerkleRoot([]string{"job1"}) })
	w := r.worker(state)
	w.Pass(t0.Add(time.Second))
	if n := len(r.read().Txs); n != 0 {
		t.Fatalf("%d transaction(s) for a marker the chain holds", n)
	}
	if p, _ := w.Status()["markers_pending"].([]any); len(p) != 0 {
		t.Fatalf("pending: %v", p)
	}
}

// Review pannes 8: a broadcast the mempool accepted counts once the chain holds it, and is sent again otherwise.
func TestBroadcastIsConfirmedOnChain(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 0, nil)
	r.edit(func(x *fakeWorld) { x.Height = 590; x.TxDrops = 1 })
	w := r.worker("")
	w.Pass(t0)
	r.edit(func(x *fakeWorld) { x.Height = 600 })
	w.Pass(t0.Add(time.Second))
	if p, _ := w.Status()["markers_pending"].([]any); len(p) != 1 {
		t.Fatalf("a broadcast that never executed counted as anchored: pending %v", p)
	}
	for i, h := range []uint64{601, 602} {
		r.edit(func(x *fakeWorld) { x.Height = h })
		w.Pass(t0.Add(time.Duration(i+1) * 2 * time.Minute))
	}
	if c := r.read().Commits[MarkerKey(0, primaryID)]; c != MerkleRoot([]string{"job1"}) || len(r.read().Txs) != 2 {
		t.Fatalf("commit %q after %d transaction(s)", c, len(r.read().Txs))
	}
	if p, _ := w.Status()["markers_pending"].([]any); len(p) != 0 {
		t.Fatalf("a marker read on chain is still pending: %v", p)
	}
}

// Review pannes 4: a marker refused for good is tried at a doubling interval, not every minute, and is an alert.
func TestMarkerRefusedForeverIsSpacedAndAlerted(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 0, nil)
	r.edit(func(x *fakeWorld) { x.Height = 590; x.TxRefusals, x.TxCode, x.TxLog = 1000, 4, "unauthorized" })
	w := r.worker("")
	w.Pass(t0)
	for i := 1; i <= 30; i++ {
		r.edit(func(x *fakeWorld) { x.Height = uint64(599 + i) })
		w.Pass(t0.Add(time.Duration(i) * 61 * time.Second))
	}
	if n := len(r.read().Txs); n < 3 || n > 12 {
		t.Fatalf("%d transaction(s) in 30 minutes for a marker refused for good", n)
	}
	b, _ := json.Marshal(w.Status()["alerts"])
	if !strings.Contains(string(b), "marker of epoch 0 not anchored") {
		t.Fatalf("no alert for a marker refused for good: %s", b)
	}
}

// Review pannes 5: the alert of a window closed before the reveal stays while the job is disputed.
func TestClosedAlertStaysWhileDisputed(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 100, sealedParams(10, 1))
	r.relay.setDown(true)
	r.edit(func(x *fakeWorld) { x.Height = 105 })
	w := r.worker("")
	w.Pass(t0)
	for i, h := range []uint64{110, 111, 112} {
		r.edit(func(x *fakeWorld) { x.Height = h })
		w.Pass(t0.Add(time.Duration(i+1) * time.Second))
		b, _ := json.Marshal(w.Status()["alerts"])
		if !strings.Contains(string(b), "job1: closed") {
			t.Fatalf("height %d: the missed reveal left the status: %s", h, b)
		}
	}
}

// Review pannes 6: a worker that restarts without its state after the window reads what the relay holds, and
// raises no alert for a reveal an earlier process made.
func TestRestartAfterCloseRaisesNoFalseAlert(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora", "dm1jurorb"}, 100, sealedParams(10, 1))
	r.worker("").Pass(t0)
	r.wantReveal("job1", "dm1jurorb")
	r.log.Reset()
	r.edit(func(x *fakeWorld) { x.Height = 115 })
	w := r.worker("")
	w.Pass(t0.Add(time.Minute))
	if strings.Contains(r.log.String(), "alert: ") {
		t.Fatalf("a false alert after the restart:\n%s", r.log.String())
	}
	if st := jobStatus(t, w, "job1"); st["phase"] != PhaseClosed || st["holding"] != float64(2) {
		t.Fatalf("status after the restart: %v", st)
	}
}

// Review pannes 7: a jury in the open past its first tally keeps its back-off instead of a read every round.
func TestOpenJuryPastItsTallyBacksOff(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 100, openParams(10))
	r.edit(func(x *fakeWorld) { x.Height = 200 })
	w := r.worker("")
	for i := 0; i < 10; i++ {
		w.Pass(t0.Add(time.Duration(i) * time.Second))
	}
	r.wantReveal("job1", "dm1jurora")
	if n := r.read().JuryReads; n > 5 {
		t.Fatalf("%d jury reads in 10 rounds of 1 s", n)
	}
}

// The mutations of a second replay (R1 to R7), one test each.

func writeState(t *testing.T, path string, doc map[string]any) {
	t.Helper()
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
}

// R1: the state of another miner is set aside, never read as this one's (its deliveries are not this miner's).
func TestStateOfAnotherMinerIsSetAside(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 100, sealedParams(20, 1))
	state := filepath.Join(r.dir, "reveal.json")
	writeState(t, state, map[string]any{"schema": stateSchema, "miner": "dm1other", "markers": map[string]any{},
		"jobs": map[string]any{"job1": map[string]any{"delivered": []string{"dm1jurora"}, "complete": true, "first_seen": 1}}})
	r.worker(state).Pass(t0)
	r.wantReveal("job1", "dm1jurora")
	if kept, _ := filepath.Glob(state + ".unreadable-*"); len(kept) != 1 {
		t.Fatalf("the state of another miner was not set aside: %v", kept)
	}
}

// R2: a job identifier the state file holds is read only when it is a safe one, even when the job list is not
// read in the round (no pruning then): an unsafe name never reaches the status.
func TestUnsafeJobInStateIsDropped(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 100, sealedParams(20, 1))
	state := filepath.Join(r.dir, "reveal.json")
	writeState(t, state, map[string]any{"schema": stateSchema, "miner": primaryID, "markers": map[string]any{},
		"jobs": map[string]any{"-bad/../x": map[string]any{"first_seen": 1}, "job1": map[string]any{"first_seen": 1}}})
	r.edit(func(x *fakeWorld) { x.JobsDown = true })
	w := r.worker(state)
	w.Pass(t0)
	b, _ := json.Marshal(w.Status())
	if strings.Contains(string(b), "-bad") || !strings.Contains(string(b), "job1") {
		t.Fatalf("status from a state with an unsafe job id: %s", b)
	}
}

// R3: a juror holds its deposit only when it is in the list, not when it sorts before one that is.
func TestDeliveredIsAnExactMatch(t *testing.T) {
	rec := &jobRecord{}
	rec.deliver("dm1jurorb")
	if rec.delivered("dm1jurora") || !rec.delivered("dm1jurorb") || rec.delivered("dm1jurorc") {
		t.Fatal("delivered is not an exact match:", rec.Delivered)
	}
	// Through the worker: b holds its deposit from an earlier process, a must still get its own.
	r := newRig(t, []string{"job1"}, []string{"dm1jurora", "dm1jurorb"}, 100, sealedParams(20, 1))
	state := filepath.Join(r.dir, "reveal.json")
	writeState(t, state, map[string]any{"schema": stateSchema, "miner": primaryID, "markers": map[string]any{},
		"jobs": map[string]any{"job1": map[string]any{"delivered": []string{"dm1jurorb"}, "first_seen": 1}}})
	r.worker(state).Pass(t0)
	r.wantReveal("job1", "dm1jurora")
}

// R4: sealed params without a commit phase are not params the chain accepts: the window is unknown (the reveal
// goes out), never a window closed at its seating.
func TestSealedParamsWithoutPhaseAreUnread(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 100, sealedParams(0, 2))
	w := r.worker("")
	w.Pass(t0)
	r.wantReveal("job1", "dm1jurora")
	if st := jobStatus(t, w, "job1"); st["window"] != nil {
		t.Fatalf("a window from a commit phase of 0 blocks: %v", st)
	}
}

// R5: an audit timeout past any real chain is not a value: no window, so no deadline that overflows.
func TestOutOfRangeTimeoutIsUnread(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 100, map[string]any{"audit_resolve_timeout": "18446744073709551615"})
	w := r.worker("")
	w.Pass(t0)
	r.wantReveal("job1", "dm1jurora")
	if st := jobStatus(t, w, "job1"); st["window"] != nil {
		t.Fatalf("a window from audit_resolve_timeout = 2^64-1: %v", st)
	}
}

// R7: a file already set aside under the same name is never overwritten: the state stays in memory instead.
func TestStateSetAsideNeverOverwritten(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 100, sealedParams(20, 1))
	state := filepath.Join(r.dir, "reveal.json")
	aside := fmt.Sprintf("%s.unreadable-%d", state, t0.Unix())
	if err := os.WriteFile(aside, []byte("set aside earlier"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(state, []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	r.worker(state).Pass(t0)
	r.wantReveal("job1", "dm1jurora")
	for path, want := range map[string]string{aside: "set aside earlier", state: "{not json"} {
		if b, _ := os.ReadFile(path); string(b) != want {
			t.Fatalf("%s now holds %q, want %q", filepath.Base(path), b, want)
		}
	}
	if !strings.Contains(r.log.String(), "kept in memory only") {
		t.Fatalf("no alert:\n%s", r.log.String())
	}
}

// The audit of the judges (kit.md section 0): one failed list-job call skipped the reveal round, and the log never
// said why. A page that fails once is read again; a listing that keeps failing names dendrad's answer.
func TestListingReadAgainAfterAFailedCall(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 100, sealedParams(20, 1))
	r.edit(func(x *fakeWorld) { x.JobsFlaky = 1 })
	r.worker("").Pass(t0)
	r.wantReveal("job1", "dm1jurora")
}

func TestUnreadListingNamesTheCause(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 100, sealedParams(20, 1))
	r.edit(func(x *fakeWorld) { x.JobsDown = true })
	r.worker("").Pass(t0)
	if log := r.log.String(); !strings.Contains(log, "list-job unreadable") || !strings.Contains(log, "node down") {
		t.Fatal("the cause of an unread listing is not in the log: ", log)
	}
}
