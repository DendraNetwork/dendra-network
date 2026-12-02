package main

import (
	"crypto/ecdh"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/kit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/models"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

const journalName = "pending-commitments.json"
const legacyJournal = "\x65\x6e\x67\x61\x67\x65\x6d\x65\x6e\x74\x73\x2d\x65\x6e\x2d\x61\x74\x74\x65\x6e\x74\x65\x2e\x6a\x73\x6f\x6e"
const failuresName = "job-failures.json"

type miner struct {
	id, relay, dir, address, model, whash   string
	sk, vsk                                 []byte
	chain                                   chain
	engine                                  engine
	kit                                     *uint64
	kitCLI                                  *bool
	signer                                  *relay.Signer
	done                                    map[string]bool
	epochApplied, epochUnknown              bool
	epochAt, weightsAt                      time.Time
	prover                                  *presence.Prover
	blockTime, blockReadAt, blockMeasuredAt time.Time
	draining                                atomic.Bool // read by the daemon and the registration tasks
	// journalNote hears every read and write of the commitment journal a pass makes: e is nil when it
	// succeeded (run_verb.go writes the failures into the state document, as jobs.journal_error).
	journalNote func(kind string, e *journalError)
	// serving is the serve gate's verdict on the work model (serve_gate.go): a job is taken only on a model served.
	serving serving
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
	m := &miner{id: id, relay: strings.TrimRight(relay, "/"), dir: dir, address: address, sk: sk, vsk: vsk, chain: c, done: map[string]bool{}, model: os.Getenv("DENDRA_MODEL_ID")}
	m.engine = engine{Name: backend, Endpoint: env("OLLAMA_ENDPOINT", "http://localhost:11434"), Model: env("OLLAMA_MODEL", "llama3.1:8b-instruct-q4_K_M"), EmbedMode: strings.ToLower(env("DENDRA_EMBED_MODE", "hash")), EmbedModel: os.Getenv("DENDRA_EMBED_API_MODEL")}
	if m.engine.EmbedMode == "st" {
		clear(sk)
		clear(vsk)
		return nil, errors.New("sentence-transformers embedding is outside this port")
	}
	judgeEndpoint := strings.TrimRight(strings.TrimSpace(os.Getenv("DENDRA_JUDGE_ENDPOINT")), "/")
	if judgeEndpoint != "" && strings.TrimRight(strings.TrimSpace(m.engine.Endpoint), "/") == judgeEndpoint {
		clear(sk)
		clear(vsk)
		return nil, errors.New("a judge engine requires the later memory guard port")
	}
	m.kit = kit.Version(env("DENDRA_KIT_VERSION_FILE", kit.VersionFile))
	if m.kit == nil {
		fmt.Fprintln(os.Stderr, "kit version unreadable; deposits carry no kit_version")
	}
	// The mock backend serves no weights file: the gate checks the engine's, and names them in every commit.
	if backend == "ollama" {
		m.serving.gate = models.ProcessGate()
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
func (m *miner) writeFailures(d object) {
	b, _ := json.Marshal(d)
	if err := privateWrite(filepath.Join(m.dir, failuresName), append(b, '\n')); err != nil {
		fmt.Fprintln(os.Stderr, "failure schedule not saved")
	}
}
func failureDue(d object) bool {
	if d["abandoned"] == true {
		return false
	}
	n, err := strconv.ParseFloat(fmt.Sprint(d["next_at"]), 64)
	return err != nil || float64(time.Now().UnixMilli())/1000 >= n
}
func (m *miner) fail(d object, key, kind, why string, counted bool, sealed object) {
	e := obj(d[key])
	if text(e["kind"]) != kind {
		e = object{"kind": kind, "failures": 0, "counted": 0}
	}
	n, _ := pythonInt(e["failures"])
	n++
	e["failures"] = n
	count, _ := pythonInt(e["counted"])
	if counted {
		count++
	}
	e["counted"] = count
	pauses := []float64{60, 300, 1800}
	pause := pauses[min(n-1, 2)]
	now := float64(time.Now().UnixMilli()) / 1000
	e["last_at"] = now
	e["next_at"] = now + pause
	e["why"] = why
	if sealed != nil {
		e["sealed"] = sealed
	}
	if kind == "inference" && count >= int(positiveEnv("DENDRA_JOB_MAX_ATTEMPTS", 3)) {
		e["abandoned"] = true
	}
	d[key] = e
	m.writeFailures(d)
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

var jobMS = regexp.MustCompile(`^job([0-9]{13})$`)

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
		p := jobMS.FindStringSubmatch(strings.TrimSuffix(k, suffix))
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
	p := jobMS.FindStringSubmatch(jid)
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
	// G154: the hash of the embedding on a chain that reads the answer hash, nothing when no answer flag can go there
	// (crypto.go::miner.anchoredResult). The result and the flag come from one reading.
	commit, answer := m.anchoredNow(key, e)
	if commit == "" {
		return false
	}
	pc := text(e["pcommit"])
	if pc == "" {
		pc = commit
	}
	if m.chain.matches(key, commit) {
		return true
	}
	for n := 0; n < tries; n++ {
		// The kit is this process's, never the journal's: a replay after an update declares the new kit.
		out, _ := m.chain.tx("create-commit", []string{key, pc, commit, "infer"}, append(journalFlagsWith(e, answer), presence.CommitKitFlags(m.kit)...))
		height, accepted := m.chain.fate(out)
		if tries > 1 {
			time.Sleep(2 * time.Second)
		}
		if (tries > 1 || (accepted && height > 0)) && m.chain.matches(key, commit) {
			return true
		}
	}
	return false
}
func (m *miner) pass() error {
	m.epochTick()
	m.presence()
	lst := m.listing()
	journal, err := m.journal()
	if err != nil {
		je := &journalError{Kind: "read", Path: m.journalPath(), Err: err}
		m.noteJournal("read", je)
		return je
	}
	m.noteJournal("read", nil)
	fails := m.failures()
	mine := newest(lst["req"], "__"+m.id)
	if len(lst) > 0 {
		listed := map[string]bool{}
		for _, k := range mine {
			listed[k] = true
		}
		changed := false
		for k := range fails {
			if !listed[k] {
				delete(fails, k)
				changed = true
			}
		}
		if changed {
			m.writeFailures(fails)
		}
	}
	ress := map[string]bool{}
	rs, _ := lst["res"].([]any)
	for _, v := range rs {
		if s, ok := v.(string); ok {
			ress[s] = true
		}
	}
	for _, key := range mine {
		e := obj(journal[key])
		fe := obj(fails[key])
		if m.done[key] || (ress[key] && len(e) == 0) {
			continue
		}
		if len(e) > 0 && ress[key] {
			if text(fe["kind"]) == "anchor" && !failureDue(fe) {
				if anchored, _ := m.anchoredNow(key, e); !m.chain.matches(key, anchored) {
					continue
				}
			}
			if m.anchor(key, e, 1) {
				delete(journal, key)
				_ = m.writeJournal(journal)
				if _, ok := fails[key]; ok {
					delete(fails, key)
					m.writeFailures(fails)
				}
				m.done[key] = true
			} else {
				m.fail(fails, key, "anchor", "transaction not confirmed", false, nil)
			}
			continue
		}
		if len(e) > 0 && text(fe["kind"]) == "deposit" && obj(fe["sealed"]) != nil {
			if !failureDue(fe) {
				continue
			}
			sealed := obj(fe["sealed"])
			if m.put(key, sealed) {
				delete(fails, key)
				m.writeFailures(fails)
			} else {
				m.fail(fails, key, "deposit", "the relay refused the sealed response", false, sealed)
			}
			continue
		}
		if !safeKey.MatchString(key) || !failureDue(fe) {
			continue
		}
		jid := strings.TrimSuffix(key, "__"+m.id)
		if len(e) == 0 && m.stale(jid) {
			continue
		}
		if m.drain() || !m.serves() {
			continue
		}
		m.presence()
		req := m.get(key)
		if len(req) == 0 {
			continue
		}
		// Bad relay envelopes are isolated before inference, so another job can still run.
		valid := true
		for _, f := range []string{"client_eph_pk", "nonce", "ct"} {
			if _, err := hex.DecodeString(text(req[f])); err != nil || text(req[f]) == "" {
				valid = false
			}
		}
		if !valid {
			continue
		}
		// The weights are read before the inference: the answer hash and the commit's --weights-hash name the same.
		if m.model != "" && m.whash == "" && time.Since(m.weightsAt) >= 300*time.Second {
			m.readWeights()
		}
		whash := m.commitWeights()
		body, commit, pc, ah, err := m.handle(jid, req, whash)
		if err != nil {
			counted := m.engine.Probe()
			m.fail(fails, key, "inference", "inference failed", counted, nil)
			continue
		}
		if _, ok := fails[key]; ok {
			delete(fails, key)
			m.writeFailures(fails)
		}
		e = m.journalEntry(commit, pc, whash, ah)
		journal[key] = e
		if err := m.writeJournal(journal); err != nil {
			je := &journalError{Kind: "write", Path: filepath.Join(m.dir, journalName), Err: err}
			m.noteJournal("write", je)
			return je
		}
		m.noteJournal("write", nil)
		if !m.put(key, body) {
			m.fail(fails, key, "deposit", "the relay refused the sealed response", false, body)
			continue
		}
		if m.anchor(key, e, 3) {
			m.done[key] = true
			delete(journal, key)
			_ = m.writeJournal(journal)
		}
	}
	return nil
}
