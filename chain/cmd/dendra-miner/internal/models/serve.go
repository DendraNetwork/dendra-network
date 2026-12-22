package models

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/engine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/workmodel"
)

// The serve gate (G8). Once the registry is enforced, a commit names model_id, weights_hash and config_hash, and
// x/jobs/keeper/job_models.go::commitModelAllowed refuses it unless weights_hash is the sha256 of a weights or
// adapter artifact of the model and config_hash is exactly the digest of its compute configuration
// (x/modelregistry/types/model.go::ComputeConfig.Digest). The gate decides, before a model is declared
// (Declarer), its jobs taken or a commit sent on it, whether this machine runs that model:
//
//   - the weights: the blob the engine serves (internal/engine::ReadWeights) is a weights or adapter artifact of
//     the record, and one pass over the file gives its sha256, its size and its merkle root
//     (x/modelregistry/types/merkle.go::WeightsMerkleRoot, the one construction of the tree), each equal to the
//     record's;
//   - the configuration: the engine and its version (GET /api/version), the context the kit imposes on every
//     inference (num_ctx), and the two server settings Ollama does not report, read from the variables the
//     compose file gives both the engine and the miner. Ollama has no speculative decoding.
//
// A file that differs from the record, or a configuration that differs from it, is never served, whether the
// registry is enforced or not. What cannot be read (a store not mounted, a setting absent from the miner's
// environment, an engine that does not answer, a record of a chain before G8, without compute configuration nor
// merkle root) refuses the model while
// the registry is enforced, and is served with a warning while it is not. An unreadable enforcement parameter is
// taken as enforced.

// The variables of the machine: the engine's store mounted read-only in the miner, and the two server settings
// of each engine (deploy/mainnet-miner/docker-compose.yml gives the same values to the engine and the miner).
const (
	WorkModelsDirEnv  = "DENDRA_ENGINE_MODELS_DIR"
	WorkSlotsEnv      = "DENDRA_ENGINE_PARALLEL_SLOTS"
	WorkKVCacheEnv    = "DENDRA_ENGINE_KV_CACHE_TYPE"
	JudgeModelsDirEnv = "DENDRA_JUDGE_MODELS_DIR"
	JudgeSlotsEnv     = "DENDRA_JUDGE_PARALLEL_SLOTS"
	JudgeKVCacheEnv   = "DENDRA_JUDGE_KV_CACHE_TYPE"
)

// Role is the engine a model runs on: the work engine, or the judge's.
type Role string

const (
	RoleWork  Role = "work"
	RoleJudge Role = "judge"
)

// RecheckEvery is how long a verdict read from the chain is kept: a revocation, a new record or a model pulled
// again is seen within it. A verdict that holds something unknown (an engine that did not answer, a file not
// read, a registry not read) is read again after RetryEvery, so that a passing failure costs a minute.
const RecheckEvery = 5 * time.Minute

// Machine is one engine as the miner sees it.
type Machine struct {
	// Endpoint is the engine's API.
	Endpoint string
	// ModelsDir is the engine's store, mounted read-only ("" when it is not mounted).
	ModelsDir string
	// Slots and KVCache are the raw values of the engine's two server settings in the miner's environment.
	Slots, KVCache string
	// The names of those variables, for the messages.
	SlotsVar, KVCacheVar, ModelsDirVar string
}

// Verdict is the gate's answer for one model on one role.
type Verdict struct {
	CardNotice string `json:"card_notice,omitempty"`
	CardReason string `json:"card_reason,omitempty"`
	Model      string `json:"model"`
	Role       Role   `json:"role"`
	Serve      bool   `json:"serve"`
	Armed      bool   `json:"armed"`
	// WeightsHash is the digest of the blob the engine serves, "" when it was not read or differs.
	WeightsHash string `json:"weights_hash,omitempty"`
	// ConfigHash is the digest of the configuration this machine runs, "" when a part of it is unknown or differs.
	ConfigHash string `json:"config_hash,omitempty"`
	// ContextTokens is the context every inference on the model is asked to run with (num_ctx), 0 for none.
	ContextTokens uint32 `json:"context_tokens,omitempty"`
	// Refusals stop the model; Warnings are what could not be checked while the registry is not enforced.
	Refusals []string `json:"refusals,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	next     time.Time
	// uncertain: something could not be read, refused or only told; the verdict is read again after RetryEvery.
	uncertain bool
}

// Why is the line for the operator: "" for a model served with every check passed.
func (v Verdict) Why() string {
	switch {
	case v.CardReason != "":
		return v.CardReason
	case !v.Serve:
		return fmt.Sprintf("%s (%s model) is not served: %s. A download or update may be incomplete. Run dendra-miner selftest --quick in the miner and check the model settings against the signed release.", v.Model, v.Role, strings.Join(v.Refusals, "; "))
	case len(v.Warnings) > 0:
		return fmt.Sprintf("%s (%s model) is served without the registry's checks, which the chain does not enforce yet: %s",
			v.Model, v.Role, strings.Join(v.Warnings, "; "))
	}
	return v.CardNotice
}

// Gate checks the models of one process; its verdicts and its measures of the weights files are shared by every
// caller (the daemon, the declaration, the judge and the reveal of one `run`).
type Gate struct {
	cardDir, slot, initializer, repairDir string
	cardPaused                            bool
	placementMu                           sync.Mutex
	// DeferredPlacement completes the startup GPU check if the card was unread at startup.
	DeferredPlacement func() bool
	retryPlacement    time.Time
	placementRunning  bool
	Work, Judge       Machine
	// StateDir keeps the measures of the weights files across restarts ("" keeps them in memory only).
	StateDir string
	// Version reads an engine's name and version ("ollama-<version>"); Weights reads the blob it serves for a
	// model. Nil reads the engine (internal/engine). Now is the clock (nil: time.Now).
	Version func(endpoint string) (string, error)
	Weights func(endpoint, model string) (state, digest, detail string)
	Now     func() time.Time
	measure func(path string) (blobFacts, error)

	// mu guards the maps below and nothing else: a registry read or a file measured never holds it, so that a
	// cached verdict answers while another check reads. measuring holds the file being measured, whose
	// result the other checks of it wait for.
	mu        sync.Mutex
	last      map[string]Verdict
	facts     map[string]blobFacts
	disk      map[string]blobFacts
	measuring map[string]chan struct{}
}

var process struct {
	once sync.Once
	gate *Gate
}

// ProcessGate is the gate of this process, built from its environment at the first call: run sets the
// engine's endpoint before any task starts (run_verb.go::legacyEnv).
func ProcessGate() *Gate {
	process.once.Do(func() { process.gate = GateFromEnv(os.Getenv) })
	return process.gate
}

// GateFromEnv reads the two machines from the environment. The judge's engine is DENDRA_JUDGE_ENDPOINT, or the
// work engine when it is not set (judge_engine.go::newJudgeEngine), and then the judge machine is the work one.
func GateFromEnv(get func(string) string) *Gate {
	work := Machine{Endpoint: strings.TrimRight(strings.TrimSpace(get("OLLAMA_ENDPOINT")), "/"), ModelsDir: get(WorkModelsDirEnv),
		Slots: get(WorkSlotsEnv), KVCache: get(WorkKVCacheEnv), SlotsVar: WorkSlotsEnv, KVCacheVar: WorkKVCacheEnv, ModelsDirVar: WorkModelsDirEnv}
	if work.Endpoint == "" {
		work.Endpoint = "http://localhost:11434"
	}
	judge := work
	if ep := strings.TrimRight(strings.TrimSpace(get("DENDRA_JUDGE_ENDPOINT")), "/"); ep != "" {
		judge = Machine{Endpoint: ep, ModelsDir: get(JudgeModelsDirEnv), Slots: get(JudgeSlotsEnv), KVCache: get(JudgeKVCacheEnv),
			SlotsVar: JudgeSlotsEnv, KVCacheVar: JudgeKVCacheEnv, ModelsDirVar: JudgeModelsDirEnv}
	}
	g := &Gate{Work: work, Judge: judge, StateDir: filepath.Dir(status.DefaultPath)}
	if get("DENDRA_CHAIN_ID") == "dendra" {
		g.cardDir = workmodel.Directory
		g.slot = get("DENDRA_GPU_UUID")
		g.cardPaused = get("DENDRA_CARD_PAUSED") == "1"
		g.initializer = get("DENDRA_INIT_MODEL")
		// Only a directory validated as a plain installer argument reaches the command in status.
		if m := hostSettings.FindStringSubmatch(get("DENDRA_HOST_SETTINGS")); m != nil {
			g.repairDir = m[1]
		}
	}
	return g
}

var hostSettings = regexp.MustCompile(`^(/[A-Za-z0-9._/-]+)/dendra(/gpu/[0-9]+)?/dendra-miner[.]conf$`)

func (g *Gate) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

func (g *Gate) machine(role Role) Machine {
	if role == RoleJudge {
		return g.Judge
	}
	return g.Work
}

// ReadArmed reads the jobs parameter enforce_model_registry: absent is the proto3 false; a parameter that cannot
// be read is taken as enforced, the side on which a commit is never sent unchecked.
func ReadArmed(c Chain) bool {
	d, err := c.Query("params")
	if err != nil {
		return true
	}
	p := wire.Obj(d["params"])
	if p == nil {
		return true
	}
	switch v := field(p, "enforce_model_registry", "enforceModelRegistry").(type) {
	case nil:
		return false
	case bool:
		return v
	}
	return true
}

func (g *Gate) WorkReport(id string) (string, string) {
	p := workmodel.Read(g.cardDir, g.slot, g.now())
	if g.cardPaused || p.State == "unread" {
		return "", "unread"
	}
	if p.Model != id || p.Model != g.initializer || p.Model == "" {
		return p.Model, "different"
	}
	return p.Model, "decided"
}

// A delayed placement check may wait for the engine. A judge that asks about
// its reference model must remain free to judge while that check runs.
func (g *Gate) placementReady() bool {
	g.placementMu.Lock()
	defer g.placementMu.Unlock()
	check := g.DeferredPlacement
	if check == nil {
		return true
	}
	if !g.placementRunning && !g.now().Before(g.retryPlacement) {
		g.placementRunning = true
		go func() {
			ready := check()
			g.placementMu.Lock()
			defer g.placementMu.Unlock()
			g.placementRunning = false
			if ready {
				g.DeferredPlacement = nil
			} else {
				g.retryPlacement = g.now().Add(RetryEvery)
			}
		}()
	}
	return false
}

// CardVerdict is the hardware part of the serve gate, including the model handed to model-init.
func (g *Gate) CardVerdict(role Role, id, engineModel string) Verdict {
	v := Verdict{Role: role, Model: id, Serve: true}
	if role == RoleWork && g.cardDir != "" {
		policy := workmodel.Read(g.cardDir, g.slot, g.now())
		v.CardReason = policy.Refusal(id, g.initializer)
		if g.cardPaused {
			v.CardReason = "Work is paused until the bound card returns. Check the connection and driver with nvidia-smi -L. When the original card appears, run bash deploy/mainnet-miner/kit_update.sh and check the selected model."
		}
		if v.CardReason == "" && engineModel != id {
			v.CardReason = policy.Refusal(engineModel, g.initializer)
		}
		v.CardNotice = policy.Notice()
		if g.repairDir != "" {
			v.CardNotice = strings.Replace(v.CardNotice, "kit_update.sh", "kit_update.sh --dir "+g.repairDir, 1)
		}
		if v.CardReason == "" && !g.placementReady() {
			v.CardReason = "The work engine has not confirmed GPU placement. The model must use the card. Check the driver with nvidia-smi and run bash deploy/mainnet-miner/kit_update.sh. Check that the model appears on the card."
		}
		if v.CardReason != "" {
			if g.repairDir != "" {
				v.CardReason = strings.Replace(v.CardReason, "kit_update.sh", "kit_update.sh --dir "+g.repairDir, 1)
			}
			v.Serve = false
			v.Refusals = []string{v.CardReason}
		}
	}
	return v
}

// Verdict is the verdict on model id for role, engineModel being the name the engine serves it under; it reads
// the registry and enforce_model_registry, and is kept for RecheckEvery. A registry that cannot be read keeps the
// last verdict, or when there is none refuses the model if enforce_model_registry is (or may be) set and serves it
// with a warning otherwise, and is read again after RetryEvery.
func (g *Gate) Verdict(c Chain, role Role, id, engineModel string) Verdict {
	card := g.CardVerdict(role, id, engineModel)
	if !card.Serve {
		return card
	}
	key := string(role) + "\x00" + id + "\x00" + engineModel
	now := g.now()
	g.mu.Lock()
	last, ok := g.last[key]
	g.mu.Unlock()
	if ok && now.Before(last.next) {
		last.CardNotice = card.CardNotice
		return last
	}
	v := g.read(c, role, id, engineModel, last, ok, now)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.last == nil {
		g.last = map[string]Verdict{}
	}
	v.CardNotice = card.CardNotice
	g.last[key] = v
	return v
}

// read is a verdict read from the chain, last being the one kept (when had), without the gate's lock.
func (g *Gate) read(c Chain, role Role, id, engineModel string, last Verdict, had bool, now time.Time) Verdict {
	reg, err := ReadRegistry(c)
	if err != nil {
		v := last
		if !had {
			// Nothing is known of the model: refused when enforced, served with the warning otherwise.
			why := "the model registry could not be read (" + bounded(err.Error()) + "): it is read again in a minute"
			v = Verdict{Model: id, Role: role, Armed: ReadArmed(c)}
			if v.Armed {
				v.Refusals = []string{why}
			} else {
				v.Serve, v.Warnings = true, []string{why}
			}
		}
		v.next = now.Add(RetryEvery)
		return v
	}
	v := g.check(reg, ReadArmed(c), role, id, engineModel)
	v.next = now.Add(RecheckEvery)
	if v.uncertain {
		v.next = now.Add(RetryEvery)
	}
	return v
}

// CheckIn is the verdict on model id for role in a registry already read, armed or not.
func (g *Gate) CheckIn(reg Registry, armed bool, role Role, id, engineModel string) Verdict {
	card := g.CardVerdict(role, id, engineModel)
	if !card.Serve {
		return card
	}
	v := g.check(reg, armed, role, id, engineModel)
	v.CardNotice = card.CardNotice
	return v
}

func (g *Gate) check(reg Registry, armed bool, role Role, id, engineModel string) Verdict {
	v := Verdict{Model: id, Role: role, Armed: armed}
	var differs, unknown []string
	rec, known := reg.Models[id]
	switch {
	case !known:
		unknown = append(unknown, fmt.Sprintf("the model registry holds no model %q: name a registered model in the models= line "+
			"of the settings file (dendrad query modelregistry models)", id))
	case rec.Fiche.Unreadable != "":
		differs = append(differs, "its registry record is unreadable by this kit ("+rec.Fiche.Unreadable+
			"): update the kit (install.sh), whose reader is older than the chain's records")
	default:
		m := g.machine(role)
		var d, u []string
		v.ConfigHash, d, u = g.configuration(rec.Fiche, m)
		differs, unknown = append(differs, d...), append(unknown, u...)
		v.WeightsHash, d, u = g.weightsOf(rec.Fiche, m, engineModel)
		differs, unknown = append(differs, d...), append(unknown, u...)
		if rec.Fiche.HasCompute() {
			v.ContextTokens = rec.Fiche.Compute.ContextTokens
		}
	}
	v.Refusals, v.uncertain = differs, len(unknown) > 0
	if armed {
		v.Refusals = append(v.Refusals, unknown...)
	} else {
		v.Warnings = unknown
	}
	v.Serve = len(v.Refusals) == 0
	if !v.Serve {
		v.ConfigHash, v.WeightsHash = "", ""
	}
	return v
}

// kvCacheType is the form of a cache type the chain accepts (model.go::kvCacheTypeRe).
var kvCacheType = regexp.MustCompile(`^[a-z0-9][a-z0-9_]{0,15}$`)

// configuration is the digest of the configuration machine m runs for record f, "" unless every field is read and
// equal to the record's, with what differs and what could not be read.
func (g *Gate) configuration(f Fiche, m Machine) (digest string, differs, unknown []string) {
	if !f.HasCompute() {
		return "", nil, []string{"its registry record names no compute configuration, so no config_hash can be sent"}
	}
	want := f.Compute
	if err := want.ValidateBasic(f.Engines); err != nil {
		return "", []string{"its registry record holds an invalid compute configuration (" + err.Error() + ")"}, nil
	}
	if want.Speculative {
		return "", []string{"its registry record asks for speculative decoding, which Ollama, the engine of this kit, does not run: " +
			"this machine cannot serve it"}, nil
	}
	// The kit imposes the context on every inference (num_ctx), and Ollama runs no speculative decoding.
	run := modelregistrytypes.ComputeConfig{ContextTokens: want.ContextTokens}
	version := g.Version
	if version == nil {
		version = engine.Version
	}
	if name, err := version(m.Endpoint); err != nil {
		unknown = append(unknown, fmt.Sprintf("engine: the version of the engine at %s could not be read (%v): start the engine "+
			"(docker compose up -d) and check the engine= line of the settings file", m.Endpoint, err))
	} else if run.Engine = name; name != want.Engine {
		differs = append(differs, fmt.Sprintf("engine: this machine runs %s, the registry asks %s: update the kit (install.sh), "+
			"whose compose file pins the engine", name, want.Engine))
	}
	slots, err := strconv.ParseUint(strings.TrimSpace(m.Slots), 10, 32)
	switch {
	case strings.TrimSpace(m.Slots) == "":
		unknown = append(unknown, fmt.Sprintf("parallel_slots: %s is not set in the miner's environment: update the kit's compose "+
			"file (install.sh), which gives it to the engine and the miner (the registry asks %d)", m.SlotsVar, want.ParallelSlots))
	case err != nil:
		unknown = append(unknown, fmt.Sprintf("parallel_slots: %s=%q is not a whole number: set %s=%d in the .env beside the settings "+
			"file, then restart (docker compose up -d)", m.SlotsVar, m.Slots, m.SlotsVar, want.ParallelSlots))
	default:
		if run.ParallelSlots = uint32(slots); run.ParallelSlots != want.ParallelSlots {
			differs = append(differs, fmt.Sprintf("parallel_slots: the engine runs %d, the registry asks %d: set %s=%d in the .env "+
				"beside the settings file, then restart (docker compose up -d)", slots, want.ParallelSlots, m.SlotsVar, want.ParallelSlots))
		}
	}
	kv := strings.TrimSpace(m.KVCache)
	switch {
	case kv == "":
		unknown = append(unknown, fmt.Sprintf("kv_cache_type: %s is not set in the miner's environment: update the kit's compose "+
			"file (install.sh), which gives it to the engine and the miner (the registry asks %s)", m.KVCacheVar, want.KvCacheType))
	case !kvCacheType.MatchString(kv):
		unknown = append(unknown, fmt.Sprintf("kv_cache_type: %s=%q is not a cache type: set %s=%s in the .env beside the settings "+
			"file, then restart (docker compose up -d)", m.KVCacheVar, m.KVCache, m.KVCacheVar, want.KvCacheType))
	default:
		if run.KvCacheType = kv; kv != want.KvCacheType {
			differs = append(differs, fmt.Sprintf("kv_cache_type: the engine runs %s, the registry asks %s: set %s=%s in the .env "+
				"beside the settings file, then restart (docker compose up -d)", kv, want.KvCacheType, m.KVCacheVar, want.KvCacheType))
		}
	}
	if len(differs) > 0 || len(unknown) > 0 {
		return "", differs, unknown
	}
	return run.Digest(), nil, nil
}

// weightsOf is the digest of the blob machine m serves for engineModel when it is a weights or adapter artifact of
// f whose file reads equal to the record, with what differs and what could not be read. A digest that could not
// be checked against the file is still returned: the registry is then not enforced, and the commit names it.
func (g *Gate) weightsOf(f Fiche, m Machine, engineModel string) (digest string, differs, unknown []string) {
	read := g.Weights
	if read == nil {
		read = engine.ReadWeights
	}
	state, d, detail := read(m.Endpoint, engineModel)
	if state != engine.WeightsFound {
		return "", nil, []string{"its weights could not be read on the engine (" + detail + "): wait for the download to finish " +
			"(docker compose logs model-init), or pull the model again"}
	}
	d = strings.ToLower(d)
	var want *Artifact
	payload := f.Payload()
	for i := range payload {
		if payload[i].Sha256 == d {
			want = &payload[i]
		}
	}
	pullAgain := fmt.Sprintf("remove the model from the engine and pull it again (docker compose exec ollama ollama rm %s, then "+
		"docker compose up -d)", engineModel)
	switch {
	case len(payload) == 0:
		return d, nil, []string{"its registry record names no weights file to check the engine's against"}
	case want == nil:
		return "", []string{fmt.Sprintf("the engine serves weights %s, which are not among the files the registry lists for it: %s",
			d, pullAgain)}, nil
	case strings.TrimSpace(m.ModelsDir) == "":
		return d, nil, []string{fmt.Sprintf("the engine's model store is not mounted in the miner (%s is not set): update the kit's "+
			"compose file (install.sh), which mounts it read-only", m.ModelsDirVar)}
	}
	path := filepath.Join(m.ModelsDir, "models", "blobs", "sha256-"+d)
	st, err := os.Stat(path)
	if err == nil && !st.Mode().IsRegular() {
		err = errors.New("not a regular file")
	}
	if err != nil {
		return d, nil, []string{fmt.Sprintf("its weights file %s could not be read (%v): check that %s names the engine's store, "+
			"mounted read-only", path, err, m.ModelsDirVar)}
	}
	if size, ok := fileSize(st); !ok || size != want.SizeBytes {
		return "", []string{fmt.Sprintf("its weights file is %d bytes, the registry lists %d bytes: %s", st.Size(), want.SizeBytes, pullAgain)}, nil
	}
	facts, err := g.factsOf(path, st)
	if err != nil {
		return d, nil, []string{fmt.Sprintf("its weights file %s could not be read whole (%v): it is read again at the next check", path, err)}
	}
	if facts.Sha256 != d {
		differs = append(differs, fmt.Sprintf("its weights file has sha256 %s, not the %s its name and the registry say: the download is "+
			"damaged; %s", facts.Sha256, d, pullAgain))
	}
	if want.MerkleRoot == "" {
		unknown = append(unknown, "its registry record lists no merkle root for its weights file (a chain without that field): "+
			"the file is checked by its sha256 and its size only")
	} else if facts.MerkleRoot != want.MerkleRoot {
		differs = append(differs, fmt.Sprintf("its weights file has merkle root %s, the registry lists %s: %s", facts.MerkleRoot,
			want.MerkleRoot, pullAgain))
	}
	if len(differs) > 0 {
		return "", differs, nil
	}
	return d, nil, unknown
}

// blobFacts is what one pass over a weights file measured. They are kept by path for as long as the file keeps
// its size, its modification time, its inode and its change time (fileStamp): a modification time alone is set back
// by any copy that keeps it (tar -x, cp -p, rsync -a, touch -r), and the measure of the old content would then pass
// for the new one. The change time no program sets back. A measure kept before Inode and CtimeNS were recorded has
// them at zero, and is measured again once. The record they are compared with is read again at every check, so a
// record that changes never reuses an old verdict.
type blobFacts struct {
	Size       uint64 `json:"size"`
	MtimeNS    int64  `json:"mtime_ns"`
	Inode      uint64 `json:"inode,omitempty"`
	CtimeNS    int64  `json:"ctime_ns,omitempty"`
	Sha256     string `json:"sha256"`
	MerkleRoot string `json:"merkle_root"`
}

// weightsCacheName is the file of the measures in the state directory.
const weightsCacheName = "weights-checks.json"

// measureBlob reads the file once, in a stream (the miner's memory is bounded, the file is gigabytes), for its
// sha256, its size and its merkle root.
func measureBlob(path string) (blobFacts, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return blobFacts{}, err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		return blobFacts{}, err
	}
	h := sha256.New()
	var n countWriter
	root, err := modelregistrytypes.WeightsMerkleRoot(io.TeeReader(f, io.MultiWriter(h, &n)))
	if err != nil {
		return blobFacts{}, err
	}
	after, err := f.Stat()
	if err != nil {
		return blobFacts{}, err
	}
	size, ok := fileSize(before)
	ino, ctime := fileStamp(before)
	afterIno, afterCtime := fileStamp(after)
	if !ok || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) || size != uint64(n) ||
		afterIno != ino || afterCtime != ctime {
		return blobFacts{}, errors.New("the file changed while it was read")
	}
	return blobFacts{Size: uint64(n), MtimeNS: before.ModTime().UnixNano(), Inode: ino, CtimeNS: ctime,
		Sha256: hex.EncodeToString(h.Sum(nil)), MerkleRoot: root}, nil
}

// fileSize is the size a stat reports, read only when it is not negative (never converted with its sign).
func fileSize(st os.FileInfo) (uint64, bool) {
	n := st.Size()
	if n < 0 {
		return 0, false
	}
	return uint64(n), true
}

type countWriter uint64

func (c *countWriter) Write(p []byte) (int, error) {
	*c += countWriter(len(p))
	return len(p), nil
}

// factsOf is the measure of the file at path, whose stat is st: kept in memory or in the state directory while
// the file keeps its size, modification time, inode and change time, measured again otherwise. A cache that cannot
// be read is measured again; one that cannot be written only costs a measure at the next start.
func (g *Gate) factsOf(path string, st os.FileInfo) (blobFacts, error) {
	size, ok := fileSize(st)
	if !ok {
		return blobFacts{}, errors.New("its size reads negative")
	}
	mtime := st.ModTime().UnixNano()
	ino, ctime := fileStamp(st)
	fresh := func(f blobFacts) bool {
		return f.Size == size && f.MtimeNS == mtime && f.Inode == ino && f.CtimeNS == ctime
	}
	g.mu.Lock()
	for {
		if f, ok := g.facts[path]; ok && fresh(f) {
			g.mu.Unlock()
			return f, nil
		}
		if g.disk == nil {
			g.disk = g.loadCache()
		}
		if f, ok := g.disk[path]; ok && fresh(f) {
			g.remember(path, f)
			g.mu.Unlock()
			return f, nil
		}
		wait, busy := g.measuring[path]
		if !busy {
			break
		}
		// Another check measures this file: its result is waited for, then read from the cache (a measure that
		// failed leaves none, and this check measures in its turn).
		g.mu.Unlock()
		<-wait
		g.mu.Lock()
	}
	if g.measuring == nil {
		g.measuring = map[string]chan struct{}{}
	}
	done := make(chan struct{})
	g.measuring[path] = done
	measure := g.measure
	g.mu.Unlock()
	if measure == nil {
		measure = measureBlob
	}
	f, err := measure(path)
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.measuring, path)
	close(done)
	if err != nil {
		return blobFacts{}, err
	}
	if !fresh(f) {
		return blobFacts{}, errors.New("the file changed since it was listed")
	}
	g.remember(path, f)
	g.disk[path] = f
	if g.StateDir != "" {
		if b, err := json.Marshal(g.disk); err == nil {
			_ = wire.PrivateWrite(filepath.Join(g.StateDir, weightsCacheName), b)
		}
	}
	return f, nil
}

func (g *Gate) remember(path string, f blobFacts) {
	if g.facts == nil {
		g.facts = map[string]blobFacts{}
	}
	g.facts[path] = f
}

// loadCache reads the measures of the state directory; a file absent or unreadable is an empty cache. The caller
// holds the gate's lock (remember too).
func (g *Gate) loadCache() map[string]blobFacts {
	out := map[string]blobFacts{}
	if g.StateDir == "" {
		return out
	}
	b, err := os.ReadFile(filepath.Join(g.StateDir, weightsCacheName))
	if err != nil {
		return out
	}
	if json.Unmarshal(b, &out) != nil {
		return map[string]blobFacts{}
	}
	for k, f := range out {
		if !lowerHex64.MatchString(f.Sha256) || !lowerHex64.MatchString(f.MerkleRoot) {
			delete(out, k)
		}
	}
	return out
}
