package main

import (
	"context"
	"crypto/ecdh"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgeseat"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/kit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/models"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

const journalName = "pending-commitments.json"
const legacyJournal = "\x65\x6e\x67\x61\x67\x65\x6d\x65\x6e\x74\x73\x2d\x65\x6e\x2d\x61\x74\x74\x65\x6e\x74\x65\x2e\x6a\x73\x6f\x6e"
const failuresName = "job-failures.json"

var errCommitEpochUnread = errors.New("commit postponed: the jobs module version could not be read")

type miner struct {
	id, relay, dir, address, model, whash   string
	sk, vsk                                 []byte
	chain                                   chain
	engine                                  engine
	kit                                     *uint64
	kitCLI                                  *bool
	signer                                  *relay.Signer
	relayOnce                               sync.Once
	relayReader                             *relay.Client
	done                                    map[string]bool
	settlements                             settlementScan
	epochApplied, epochUnknown              bool
	epochAt, epochConfirmedAt, weightsAt    time.Time
	epochWait                               time.Duration
	epochCache                              presence.EpochCache
	prover                                  *presence.Prover
	blockTime, blockReadAt, blockMeasuredAt time.Time
	draining                                atomic.Bool  // read by the daemon and the registration tasks
	liveOff                                 atomic.Int64 // until when the relay is not asked to take the words of an answer (live.go)
	// journalNote hears every read and write of the commitment journal a pass makes: e is nil when it
	// succeeded (run_verb.go writes the failures into the state document, as jobs.journal_error).
	journalNote func(kind string, e *journalError)
	listingNote func(int, error)
	failureNote func(object)
	// serving is the serve gate's verdict on the work model (serve_gate.go): a job is taken only on a model served.
	serving     serving
	mainnetWork bool
	cardNote    func(string)

	// What the pause after a held pass goes by: when the last list was asked for, and whether the relay held it. The
	// upkeep of the chain keeps its own pace, since a list told at once can bring several passes a second.
	listedAt, upkeepAt time.Time
	listHeld           bool

	search *webSearch // the web search of this machine (search_loop.go)
	turn   turn       // when the question at hand was asked, and who waits behind it
}

// journalError is a commitment journal a pass could not read or write (miner.py::_journal_for_pass,
// _journal_commitment): the pass stops on it, and C9 of the self-test reads it from the state document.
type journalError struct {
	Kind, Path string
	Err        error
}

func (e *journalError) Error() string {
	return "commitment journal " + e.Path + " (" + e.Kind + "): " + e.Err.Error()
}

func (m *miner) noteJournal(kind string, e *journalError) {
	if m.journalNote != nil {
		m.journalNote(kind, e)
	}
}

func openMiner(id, relay, dir, backend string) (*miner, error) {
	return openMinerForRole(id, relay, dir, backend, false)
}

func openMinerForRole(id, relay, dir, backend string, cpuJudge bool) (*miner, error) {
	if backend != "ollama" && backend != "mock" {
		return nil, errors.New("unsupported backend")
	}
	if backend == "mock" && os.Getenv("DENDRA_ALLOW_MOCK") != "1" {
		return nil, errors.New("mock requires DENDRA_ALLOW_MOCK=1")
	}
	if os.Getenv("DENDRA_MINER_OWNER") != "" || os.Getenv("DENDRA_MINER_JUDGE") == "1" {
		return nil, errors.New("owner and judge workers belong to later port steps")
	}
	runner, err := chaincli.NewRunner()
	if err != nil {
		return nil, err
	}
	chaincli.Use(runner)
	keydir := env("DENDRA_KEYRING_DIR", env("DENDRA_HOME", dir))
	kr, pass, err := resolveKeyring(keydir)
	if err != nil {
		return nil, err
	}
	c := chain{chaincli.Chain{ID: id, KeyDir: keydir, Backend: kr, Pass: pass, Node: os.Getenv("DENDRA_NODE")}}
	o, _, err := command(c.input(), append([]string{"keys", "show", id, "-a"}, c.keyFlags()...)...)
	if err != nil || !regexp.MustCompile(`^dendra1[0-9a-z]+$`).MatchString(strings.TrimSpace(o)) {
		return nil, errors.New("existing signing identity unreadable")
	}
	address := strings.TrimSpace(o)
	status, _ := c.read("status")
	info := obj(status["node_info"])
	if info == nil {
		info = obj(status["NodeInfo"])
	}
	if c.ChainID, err = chaincli.PinChainID(os.Getenv("DENDRA_CHAIN_ID"), text(info["network"])); err != nil {
		return nil, err
	}
	if c.ChainID == "dendra" && (backend != "ollama" || os.Getenv("DENDRA_CHAIN_ID") != c.ChainID || strings.TrimSpace(os.Getenv("DENDRA_MODEL_ID")) == "") {
		return nil, errors.New("start the installed mainnet miner with its signed network settings")
	}
	sealWith := pass
	if kr == "test" && os.Getenv("DENDRA_MINER_PASSPHRASE") == "" {
		sealWith = ""
	}
	sk, err := loadSecret(filepath.Join(dir, id+".sk"), pass, "dendra-sk", sealWith)
	if err != nil {
		return nil, err
	}
	if _, err := ecdh.X25519().NewPrivateKey(sk); err != nil {
		clear(sk)
		return nil, err
	}
	vraw, err := loadSecret(filepath.Join(dir, id+".vrf"), pass, "dendra-vrf", sealWith)
	if err != nil {
		clear(sk)
		return nil, err
	}
	defer clear(vraw)
	vsk, err := hex.DecodeString(strings.TrimSpace(string(vraw)))
	if err != nil || len(vsk) != 64 {
		clear(sk)
		return nil, errors.New("VRF identity unreadable")
	}
	m := &miner{mainnetWork: c.ChainID == "dendra" && !cpuJudge, id: id, relay: strings.TrimRight(relay, "/"), dir: dir, address: address, sk: sk, vsk: vsk, chain: c, done: map[string]bool{}, model: os.Getenv("DENDRA_MODEL_ID")}
	m.engine = engine{Name: backend, Endpoint: env("OLLAMA_ENDPOINT", "http://localhost:11434"), Model: env("OLLAMA_MODEL", "llama3.1:8b-instruct-q4_K_M"), EmbedMode: strings.ToLower(env("DENDRA_EMBED_MODE", "hash")), EmbedModel: os.Getenv("DENDRA_EMBED_API_MODEL")}
	if m.engine.EmbedMode == "st" {
		clear(sk)
		clear(vsk)
		return nil, errors.New("sentence-transformers embedding is outside this port")
	}
	judgeEndpoint := strings.TrimRight(strings.TrimSpace(os.Getenv("DENDRA_JUDGE_ENDPOINT")), "/")
	if !cpuJudge && judgeEndpoint != "" && strings.TrimRight(strings.TrimSpace(m.engine.Endpoint), "/") == judgeEndpoint {
		clear(sk)
		clear(vsk)
		return nil, errors.New("a shared engine requires the CPU-only judge settings")
	}
	m.kit = kit.Version(env("DENDRA_KIT_VERSION_FILE", kit.VersionFile))
	if m.kit == nil {
		fmt.Fprintln(os.Stderr, "kit version unreadable; deposits carry no kit_version")
	}
	allowed, err := readSearchModels(searchModelsFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "web search off: %v. The miner answers without it until a corrected kit is installed.\n", err)
	}
	m.search = newWebSearch(allowed, searchAskSocket, m.kit)
	// The mock backend serves no weights file: the gate checks the engine's, and names them in every commit.
	if backend == "ollama" {
		m.serving.gate = models.ProcessGate()
	}
	// The profile the tuning measured for this machine (G140), when there is one and it is still valid for it.
	if backend == "ollama" && !cpuJudge {
		applyTuningAtStart(realTuneDeps(), m.engine.Model)
	}
	m.readWeights()
	return m, nil
}

func readObject(path string, strict bool) (object, error) { return wire.ReadObject(path, strict) }
func (m *miner) journal() (object, error)                 { return readObject(m.journalPath(), true) }

// journalPath is the journal a pass reads: the current one, or the legacy one while only it exists.
func (m *miner) journalPath() string {
	p := filepath.Join(m.dir, journalName)
	if _, err := os.Stat(p); os.IsNotExist(err) {
		if _, err := os.Stat(filepath.Join(m.dir, legacyJournal)); err == nil {
			p = filepath.Join(m.dir, legacyJournal)
		}
	}
	return p
}
func (m *miner) writeJournal(d object) error {
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if err := privateWrite(filepath.Join(m.dir, journalName), b); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(m.dir, legacyJournal))
	return nil
}
func (m *miner) failures() object {
	d, _ := readObject(filepath.Join(m.dir, failuresName), false)
	for k, v := range d {
		if obj(v) == nil {
			delete(d, k)
		}
	}
	return d
}
func (m *miner) writeFailures(d object) error {
	b, _ := json.Marshal(d)
	if err := privateWrite(filepath.Join(m.dir, failuresName), append(b, '\n')); err != nil {
		fmt.Fprintln(os.Stderr, "failure schedule not saved")
		return err
	}
	return nil
}
func failureDue(d object) bool {
	if d["abandoned"] == true {
		return false
	}
	n, err := strconv.ParseFloat(fmt.Sprint(d["next_at"]), 64)
	return err != nil || float64(time.Now().UnixMilli())/1000 >= n
}
func (m *miner) fail(d object, key, kind, why string, counted bool, retryData object) error {
	e := obj(d[key])
	repeated := text(e["kind"]) == kind && text(e["why"]) == why
	wasAbandoned := e["abandoned"] == true
	first := obj(e["first_failure"])
	if first == nil && text(e["why"]) != "" {
		first = object{"at": e["last_at"], "kind": e["kind"], "why": e["why"]}
	}
	// The attempt limit covers the whole job, including failures recorded by an older kit.
	count, _ := pythonInt(e["counted"])
	if text(e["kind"]) != kind {
		e = object{"kind": kind}
	}
	n, _ := pythonInt(e["failures"])
	n++
	e["failures"] = n
	if counted {
		count++
	}
	e["counted"] = count
	pauses := []float64{60, 300, 1800}
	if kind == "serve" || kind == "fetch" || kind == "anchor" || kind == "deposit" {
		pauses = []float64{3, 9, 30}
	}
	pause := pauses[min(n-1, 2)]
	if kind == "deposit" {
		pause += float64(rand.IntN(1000)) / 1000
	}
	now := float64(time.Now().UnixMilli()) / 1000
	next := now + pause
	e["last_at"] = now
	e["next_at"] = next
	e["why"] = why
	if first == nil {
		first = object{"at": now, "kind": kind, "why": why}
	}
	e["first_failure"] = first
	for field, value := range retryData {
		e[field] = value
	}
	limit := int(positiveEnv("DENDRA_JOB_MAX_ATTEMPTS", 3))
	if counted && count >= limit {
		e["abandoned"] = true
	}
	if kind == "expired" {
		fmt.Fprintf(os.Stderr, "job %s: %s\n", key, why)
	} else if e["abandoned"] == true {
		fmt.Fprintf(os.Stderr, "job %s refused after %d counted failures: %s\n", key, count, why)
		fmt.Fprintf(os.Stderr, "The retry limit is %d. Check the engine and node with "+hostcmd.Miner("selftest --quick")+" and look for a successful next job in "+hostcmd.Miner("status --json")+".\n", limit)
	} else if until, ok := uintValue(e["retry_until"]); kind == "deposit" && ok && next*1000 >= float64(until) {
		fmt.Fprintf(os.Stderr, "job %s: %s (attempt %d, no time left to retry within the gateway wait)\n", key, why, n)
	} else {
		fmt.Fprintf(os.Stderr, "job %s: %s (attempt %d, retry in %.0fs)\n", key, why, n, pause)
	}
	d[key] = e
	err := m.writeFailures(d)
	if m.failureNote != nil && (!repeated || wasAbandoned != (e["abandoned"] == true)) {
		m.failureNote(object{"job": key, "at": now, "stage": kind, "reason": why, "attempts": n, "refused": e["abandoned"] == true, "first_failure": first})
	}
	return err
}
func (m *miner) drain() bool {
	_, err := os.Lstat(filepath.Join(m.dir, "drain"))
	if err == nil {
		m.draining.Store(true)
	} else if os.IsNotExist(err) {
		m.draining.Store(false)
	}
	return m.draining.Load()
}

// gatewayJobMS reads the opening time of a job in its id: "job", the milliseconds, and eight random digits for the
// questions of the site (cmd/dendra-gateway/job.go::networkJobs.submitJob).
var gatewayJobMS = regexp.MustCompile(`^job([0-9]{13})(?:x[0-9a-f]{8})?$`)

func newest(keys any, suffix string) []string {
	list, _ := keys.([]any)
	out := []string{}
	for _, v := range list {
		k, ok := v.(string)
		if ok && strings.HasSuffix(k, suffix) && len(k) > len(suffix) {
			out = append(out, k)
		}
	}
	// Reverse the input first so unknown ages and equal timestamps keep Python's tie order.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	age := func(k string) int64 {
		p := gatewayJobMS.FindStringSubmatch(strings.TrimSuffix(k, suffix))
		if p == nil {
			return -1
		}
		n, _ := strconv.ParseInt(p[1], 10, 64)
		return n
	}
	sort.SliceStable(out, func(i, j int) bool { return age(out[i]) > age(out[j]) })
	return out
}
func (m *miner) stale(jid string) bool {
	p := gatewayJobMS.FindStringSubmatch(jid)
	if p == nil {
		return false
	}
	n, _ := strconv.ParseInt(p[1], 10, 64)
	limit := positiveEnv("DENDRA_REQUEST_MAX_AGE_S", 600)
	now := time.Now()
	age := float64(now.UnixMilli()-n) / 1000
	if age <= limit {
		return false
	}
	if m.blockReadAt.IsZero() || now.Sub(m.blockReadAt) >= 30*time.Second {
		m.blockReadAt = now
		info := m.chain.status()
		if bt, err := time.Parse(time.RFC3339Nano, text(info["latest_block_time"])); err == nil {
			m.blockTime = bt
			m.blockMeasuredAt = now
		}
	}
	if m.blockTime.IsZero() {
		return true
	}
	return m.blockTime.Add(time.Since(m.blockMeasuredAt)).Sub(time.UnixMilli(n)).Seconds() > limit
}

// journalFlags are the model flags of an answer's commit, from its journal entry: the model, its weights, the
// config_hash recorded when the job ran (an entry of an earlier kit has none, and none is sent), and the answer hash
// computed then under those same weights (F15; an entry of an earlier kit has none, and the chain refuses its
// primary commit).
func journalFlags(e object) []string {
	return journalFlagsWith(e, commitAnswerFlags(text(e["answer_hash"])))
}

// journalFlagsWith are journalFlags with the answer flag already read (anchor reads it once for the result and the
// flags of one commit).
func journalFlagsWith(e object, answer []string) []string {
	var f []string
	for _, pair := range [][2]string{{"model_id", "--model-id"}, {"weights_hash", "--weights-hash"}} {
		if v := text(e[pair[0]]); v != "" {
			f = append(f, pair[1], v)
		}
	}
	f = append(f, commitConfigFlags(text(e["config_hash"]))...)
	return append(f, answer...)
}

// anchoredNow is the result_commit of the commit under key and its answer flag, from one reading of the flag
// (crypto.go::miner.anchoredResult); an empty result anchors nothing.
func (m *miner) anchoredNow(key string, e object) (string, []string) {
	answer := commitAnswerFlags(text(e["answer_hash"]))
	return m.anchoredResult(key, e, answer), answer
}

func (m *miner) anchor(key string, e object, tries int) bool {
	return m.anchorFailure(key, e, tries) == ""
}

func (m *miner) anchorFailure(key string, e object, tries int) string {
	// G154: the hash of the embedding on a chain that reads the answer hash, nothing when no answer flag can go there
	// (crypto.go::miner.anchoredResult). The result and the flag come from one reading.
	commit, answer := m.anchoredNow(key, e)
	if commit == "" {
		return "cannot construct a compatible commitment"
	}
	pc := text(e["pcommit"])
	if pc == "" {
		pc = commit
	}
	if m.chain.matches(key, commit) {
		return ""
	}
	// Admission checked the model before inference. Finish the recorded answer
	// with its original weights even if the card policy has changed since.
	reason := "commit inclusion not confirmed"
	for n := 0; n < tries; n++ {
		// The kit is this process's, never the journal's: a replay after an update declares the new kit.
		out, err := m.chain.tx("create-commit", []string{key, pc, commit, "infer"}, append(journalFlagsWith(e, answer), presence.CommitKitFlags(m.kit)...))
		if errors.Is(err, errCommitEpochUnread) {
			return err.Error()
		}
		doc, code, read := transaction(out)
		switch {
		case read && code != 0 && !chaincli.InMempoolCache(doc, code):
			reason = fmt.Sprintf("commit refused (code %d)", code)
		case errors.Is(err, chaincli.ErrMessageRefused):
			reason = "commit not broadcast: local transaction settings refused"
		case err != nil || !read:
			reason = "commit broadcast could not be verified"
		default:
			reason = "commit inclusion not confirmed"
		}
		height, accepted := m.chain.fate(out)
		if tries > 1 {
			time.Sleep(2 * time.Second)
		}
		if (tries > 1 || (accepted && height > 0)) && m.chain.matches(key, commit) {
			return ""
		}
	}
	return reason
}
func (m *miner) savePending(key string, journal, fails object) error {
	if err := m.writeJournal(journal); err != nil {
		je := &journalError{Kind: "write", Path: filepath.Join(m.dir, journalName), Err: err}
		m.noteJournal("write", je)
		m.fail(fails, key, "journal", "commitment journal write failed", false, nil)
		return je
	}
	m.noteJournal("write", nil)
	return nil
}

// Use the original computation time for the whole delivery, across retries and restarts.
// For an older entry without a timestamp, recover the job time or persist the first observation.
func (m *miner) expireDelivery(key string, e, journal, fails object, now time.Time) (bool, error) {
	stamp, _ := uintValue(e["ts"])
	if stamp == 0 || stamp > uint64(now.Unix()) {
		stamp = uint64(now.Unix())
		if parts := gatewayJobMS.FindStringSubmatch(strings.TrimSuffix(key, "__"+m.id)); parts != nil {
			ms, _ := strconv.ParseUint(parts[1], 10, 64)
			stamp = min(stamp, ms/1000)
		}
		e["ts"] = stamp
		if err := m.savePending(key, journal, fails); err != nil {
			return false, err
		}
	}
	const week = 7 * 24 * 60 * 60
	retention := max(float64(week), positiveEnv("DENDRA_RELAY_RETENTION", week))
	if float64(now.Unix()-int64(stamp)) <= retention {
		return false, nil
	}
	// Record the terminal failure before removing the only durable copy of the pending answer.
	if obj(fails[key])["kind"] != "expired" {
		if err := m.fail(fails, key, "expired", "delivery retry window expired", false, object{"abandoned": true}); err != nil {
			return false, err
		}
	}
	delete(journal, key)
	return true, m.savePending(key, journal, fails)
}

// Match the default DENDRA_TIMEOUT in chain/cmd/dendra-gateway/main.go::loadConfig.
const gatewayDefaultWait = 240 * time.Second

// The gateway starts waiting after submission (cmd/dendra-gateway/job.go::waitResults).
// Its timestamped job IDs give an earlier bound. For opaque IDs, use the miner's first reading,
// or the computation time of an entry written by a kit that did not record the reading.
func depositRetryDeadline(key, suffix string, e object) time.Time {
	stamp, _ := strconv.ParseInt(fmt.Sprint(e["request_seen_at"]), 10, 64)
	if stamp <= 0 {
		seconds, _ := strconv.ParseInt(fmt.Sprint(e["ts"]), 10, 64)
		stamp = seconds * 1000
	}
	if parts := gatewayJobMS.FindStringSubmatch(strings.TrimSuffix(key, suffix)); parts != nil {
		ms, _ := strconv.ParseInt(parts[1], 10, 64)
		if stamp <= 0 || ms < stamp {
			stamp = ms
		}
	}
	return time.UnixMilli(stamp).Add(gatewayDefaultWait)
}

// deliver resumes a computed answer from the journal, including after the request leaves the relay.
func (m *miner) deliver(key string, e, journal, fails object, responseListed bool) error {
	fe := obj(fails[key])
	body := obj(e["sealed"])
	if body == nil {
		body = obj(fe["sealed"])
	}
	deposited := e["deposited"] == true
	if !deposited && responseListed {
		if body == nil {
			deposited = true
		} else {
			// A previous POST may have reached the relay before the miner recorded its receipt.
			stored := m.relayClient().GetKind("res", key)
			deposited = text(body["nonce"]) != "" && text(stored["nonce"]) == text(body["nonce"]) && text(stored["ct"]) == text(body["ct"])
		}
	}
	due := failureDue(fe)
	retrying := text(fe["kind"]) == "deposit" || e["deposit_started"] == true
	deadline := depositRetryDeadline(key, "__"+m.id, e)
	if retrying && !due && fe["abandoned"] != true {
		last, err := strconv.ParseFloat(fmt.Sprint(fe["last_at"]), 64)
		// Old journals can have a delay of several minutes. Use the new maximum delay.
		due = err == nil && float64(time.Now().UnixMilli())/1000 >= last+31
	}
	if !due {
		if !deposited {
			return nil
		}
		expected, _ := m.anchoredNow(key, e)
		if !m.chain.matches(key, expected) {
			return nil
		}
	} else {
		if !deposited {
			ctx := context.Background()
			if retrying {
				if !time.Now().Before(deadline) {
					return nil
				}
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, deadline)
				defer cancel()
			}
			if obj(e["sealed"]) == nil || e["deposit_started"] != true {
				e["sealed"] = body
				e["deposit_started"] = true
				if err := m.savePending(key, journal, fails); err != nil {
					return err
				}
			}
			if err := m.relayClient().PutResponseContext(ctx, key, body, m.kit, m.relaySigner()); err != nil {
				m.fail(fails, key, "deposit", err.Error(), false, object{"sealed": body, "retry_until": uint64(deadline.UnixMilli())})
				return nil
			}
		}
		if e["deposited"] != true {
			e["deposited"] = true
			delete(e, "sealed")
			if err := m.savePending(key, journal, fails); err != nil {
				return err
			}
		}
		if why := m.anchorFailure(key, e, 1); why != "" {
			m.fail(fails, key, "anchor", why, false, nil)
			return nil
		}
	}
	delete(journal, key)
	if err := m.savePending(key, journal, fails); err != nil {
		return err
	}
	m.done[key] = true
	if _, ok := fails[key]; ok {
		delete(fails, key)
		m.writeFailures(fails)
	}
	return nil
}

func (m *miner) readyForRequest() string {
	if m.drain() {
		return "miner is draining"
	}
	if !m.serves() {
		if m.serving.verdict.CardReason != "" {
			return m.serving.verdict.CardReason
		}
		return "model or weights refused by the registry gate"
	}
	if m.engine.Name == "ollama" {
		loaded, _, _ := judgeseat.ModelLoaded(m.engine.Endpoint, m.engine.Model)
		if loaded == nil {
			return "work engine is unavailable"
		}
		if !*loaded {
			if m.engine.Load() {
				loaded, _, _ = judgeseat.ModelLoaded(m.engine.Endpoint, m.engine.Model)
			}
			if loaded != nil && *loaded {
				return ""
			}
			return "work model is not loaded"
		}
	}
	return ""
}

// The pace of the daemon. A relay that holds the list for pollWait makes the pause itself.
const (
	pollWait  = 3 // seconds, the wait asked of the relay
	pollEvery = pollWait * time.Second
	pollFloor = 250 * time.Millisecond // between two lists, whatever the relay answers
)

// poll runs one turn after the other until ctx ends.
func (m *miner) poll(ctx context.Context, beat func(), turn func() error) error {
	for ctx.Err() == nil {
		beat()
		err := turn()
		beat()
		select {
		case <-ctx.Done():
		case <-time.After(m.pause(err, time.Now())):
		}
	}
	return nil
}

// pause is the time to wait after a turn. The wait of the relay counts in the pace, and so does the time of a job. After an
// error the miners of a relay that stopped do not come back all at once.
func (m *miner) pause(err error, now time.Time) time.Duration {
	switch {
	case err != nil:
		return pollEvery + rand.N(2*time.Second) // #nosec G404 -- it only spreads the miners in time
	case m.listedAt.IsZero():
		return pollEvery
	case m.listHeld:
		return max(0, pollFloor-now.Sub(m.listedAt))
	}
	return max(0, pollEvery-now.Sub(m.listedAt))
}

// pass is one turn without a wait at the relay.
func (m *miner) pass() error { return m.passHeld(context.Background(), 0) }

// passHeld is one turn of the daemon: the queue of the miner, which the relay may hold for wait seconds while it does not
// change, then the jobs in it.
func (m *miner) passHeld(ctx context.Context, wait int) error {
	if now := time.Now(); wait == 0 || m.upkeepAt.IsZero() || now.Sub(m.upkeepAt) >= pollEvery {
		m.upkeepAt = now
		m.epochTick()
		m.presence()
	}
	m.listedAt = time.Now()
	lst, held, listingErr := m.relayClient().HoldListing(ctx, wait)
	m.listHeld = held
	if ctx.Err() != nil {
		return nil // the daemon stops
	}
	mine := newest(lst["req"], "__"+m.id)
	if m.listingNote != nil {
		m.listingNote(len(mine), listingErr)
	}
	journal, err := m.journal()
	if err != nil {
		je := &journalError{Kind: "read", Path: m.journalPath(), Err: err}
		m.noteJournal("read", je)
		return je
	}
	m.noteJournal("read", nil)
	fails := m.failures()
	responses := map[string]bool{}
	for _, key := range newest(lst["res"], "__"+m.id) {
		responses[key] = true
	}
	listed := map[string]bool{}
	for _, key := range mine {
		listed[key] = true
	}
	// A listed key may disappear from the next index while its envelope is still readable.
	// Limit direct fetches to the request age budget, measured from its last listing.
	suffix := "__" + m.id
	var pending []string
	for key, entry := range fails {
		f := obj(entry)
		seen, _ := uintValue(f["listed_at"])
		if listingErr == nil && !listed[key] && journal[key] == nil && strings.HasSuffix(key, suffix) && text(f["kind"]) == "fetch" &&
			seen > 0 && time.Since(time.Unix(int64(seen), 0)).Seconds() <= positiveEnv("DENDRA_REQUEST_MAX_AGE_S", 600) {
			pending = append(pending, key)
		}
	}
	// Pending commitments outlive both relay listings and process restarts.
	for key := range journal {
		if !listed[key] && strings.HasSuffix(key, suffix) {
			pending = append(pending, key)
		}
	}
	sort.Strings(pending)
	keys := append(pending, mine...)
	for i, key := range keys {
		if !safeKey.MatchString(key) || m.done[key] {
			continue
		}
		e := obj(journal[key])
		fe := obj(fails[key])
		if len(e) > 0 {
			expired, err := m.expireDelivery(key, e, journal, fails, time.Now())
			if err != nil {
				return err
			}
			if expired {
				continue
			}
		}
		if len(e) > 0 && (responses[key] || e["deposited"] == true || obj(e["sealed"]) != nil || obj(fe["sealed"]) != nil) {
			if err := m.deliver(key, e, journal, fails, responses[key]); err != nil {
				return err
			}
			continue
		}
		if listingErr != nil || responses[key] || !failureDue(fe) {
			continue
		}
		jid := strings.TrimSuffix(key, "__"+m.id)
		if len(e) == 0 && m.stale(jid) {
			continue
		}
		if why := m.readyForRequest(); why != "" {
			m.fail(fails, key, "serve", why, false, nil)
			continue
		}
		m.presence()
		requestSeenAt := time.Now().UnixMilli()
		if seen, err := strconv.ParseInt(fmt.Sprint(fe["request_seen_at"]), 10, 64); err == nil && seen > 0 && seen < requestSeenAt {
			requestSeenAt = seen
		}
		req, err := m.relayClient().ReadRequest(key)
		if err != nil {
			var observation object
			if listed[key] {
				observation = object{"listed_at": time.Now().Unix(), "request_seen_at": requestSeenAt}
			}
			m.fail(fails, key, "fetch", err.Error(), false, observation)
			continue
		}
		if m.model != "" && m.whash == "" && time.Since(m.weightsAt) >= 300*time.Second {
			m.readWeights()
		}
		weights := m.commitWeights()
		m.turn = m.turnOf(requestSeenAt, keys[i+1:], func(key string) bool { return responses[key] || len(obj(journal[key])) > 0 })
		body, commit, pc, ah, err := m.handle(jid, req, weights)
		if err != nil {
			stage := jobStageError{"seal", "could not seal the response"}
			errors.As(err, &stage)
			counted := (stage.stage == "generation" || stage.stage == "embedding") && m.engine.Probe()
			m.fail(fails, key, stage.stage, stage.reason, counted, nil)
			continue
		}
		e = m.journalEntry(commit, pc, weights, ah)
		e["request_seen_at"] = requestSeenAt
		e["sealed"] = body
		journal[key] = e
		if err := m.savePending(key, journal, fails); err != nil {
			return err
		}
		m.search.forget(jid)
		if err := m.deliver(key, e, journal, fails, false); err != nil {
			return err
		}
	}
	// Preserve a vanished request's last failure for incident diagnosis. Only a successful poll can retire it.
	if listingErr == nil {
		changed := false
		for key, entry := range fails {
			last, _ := strconv.ParseFloat(fmt.Sprint(obj(entry)["last_at"]), 64)
			if !listed[key] && journal[key] == nil && time.Now().Unix()-int64(last) > 86400 {
				delete(fails, key)
				changed = true
			}
		}
		if changed {
			m.writeFailures(fails)
		}
	}
	return listingErr
}
