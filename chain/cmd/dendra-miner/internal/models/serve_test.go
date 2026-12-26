package models

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// serveWorld is one machine and one registry record that agree: a weights blob of two and a half chunks in the
// engine's store, the record naming its sha256, size and merkle root, the compute configuration of the
// chain's digest vector with speculative decoding off.
type serveWorld struct {
	t            *testing.T
	gate         *Gate
	reg          Registry
	blob, digest string
	content      []byte
	measured     int
	engineDigest string
	version      string
	versionErr   error
	weightsState string
}

const vectorOff = "dendra-compute-v1\nengine=ollama-0.34.4\nkv_cache_type=q8_0\nspeculative=0\nparallel_slots=4\ncontext_tokens=8192\n"

func newServeWorld(t *testing.T) *serveWorld {
	t.Helper()
	w := &serveWorld{t: t, version: "ollama-0.34.4", weightsState: "found"}
	w.content = make([]byte, 2*modelregistrytypes.WeightsChunkBytes+modelregistrytypes.WeightsChunkBytes/2)
	for i := range w.content {
		w.content[i] = byte(i*7 + i/4096)
	}
	sum := sha256.Sum256(w.content)
	w.digest = hex.EncodeToString(sum[:])
	w.engineDigest = w.digest
	root, err := modelregistrytypes.WeightsMerkleRoot(bytes.NewReader(w.content))
	if err != nil {
		t.Fatal(err)
	}
	store := t.TempDir()
	if err := os.MkdirAll(filepath.Join(store, "models", "blobs"), 0o755); err != nil {
		t.Fatal(err)
	}
	w.blob = filepath.Join(store, "models", "blobs", "sha256-"+w.digest)
	if err := os.WriteFile(w.blob, w.content, 0o644); err != nil {
		t.Fatal(err)
	}
	fiche := Fiche{Kind: modelregistrytypes.ModelKind_MODEL_KIND_TEXT, Engines: []string{"ollama-0.34.4"},
		Compute: modelregistrytypes.ComputeConfig{Engine: "ollama-0.34.4", KvCacheType: "q8_0", ParallelSlots: 4, ContextTokens: 8192},
		Artifacts: []Artifact{{Path: "model.gguf", Role: modelregistrytypes.ArtifactRole_ARTIFACT_ROLE_WEIGHTS, Sha256: w.digest,
			SizeBytes: uint64(len(w.content)), MerkleRoot: root}}}
	w.reg = Registry{Height: 100, Models: map[string]Model{"text-a": {ID: "text-a", ActivateHeight: 10, Fiche: fiche}}}
	w.gate = &Gate{
		Work:     Machine{Endpoint: "http://engine", ModelsDir: store, Slots: "4", KVCache: "q8_0", SlotsVar: WorkSlotsEnv, KVCacheVar: WorkKVCacheEnv, ModelsDirVar: WorkModelsDirEnv},
		Judge:    Machine{Endpoint: "http://judge", SlotsVar: JudgeSlotsEnv, KVCacheVar: JudgeKVCacheEnv, ModelsDirVar: JudgeModelsDirEnv},
		StateDir: t.TempDir(),
	}
	w.hook(w.gate)
	return w
}

// hook gives a gate the world's engine and counts the reads of the weights file.
func (w *serveWorld) hook(g *Gate) {
	g.Version = func(string) (string, error) { return w.version, w.versionErr }
	g.Weights = func(string, string) (string, string, string) {
		if w.weightsState != "found" {
			return w.weightsState, "", "text-a is not held by the engine"
		}
		return "found", w.engineDigest, ""
	}
	g.measure = func(p string) (blobFacts, error) {
		w.measured++
		return measureBlob(p)
	}
}

func (w *serveWorld) fiche() *Fiche {
	m := w.reg.Models["text-a"]
	return &m.Fiche
}

func (w *serveWorld) edit(f func(*Fiche)) {
	m := w.reg.Models["text-a"]
	f(&m.Fiche)
	w.reg.Models["text-a"] = m
}

func (w *serveWorld) check(armed bool) Verdict {
	return w.gate.CheckIn(w.reg, armed, RoleWork, "text-a", "text-a")
}

func mustRefuse(t *testing.T, name string, v Verdict, words ...string) {
	t.Helper()
	if v.Serve {
		t.Fatalf("%s: served: %+v", name, v)
	}
	why := v.Why()
	for _, w := range words {
		if !strings.Contains(why, w) {
			t.Fatalf("%s: the refusal does not say %q: %s", name, w, why)
		}
	}
}

// A weights problem of the judge's model sends the reader to the judge's engine and its download, on this card's slot.
func TestAWeightsProblemNamesItsOwnEngine(t *testing.T) {
	t.Setenv("DENDRA_MINER_CONTAINER", "dendra-miner-mainnet-g2-miner-1")
	w := newServeWorld(t)
	for _, c := range []struct {
		m                     Machine
		engine, download, not string
	}{
		{w.gate.Work, "ollama", "model-init", "judge-model-init"},
		{w.gate.Judge, "ollama-cpu", "judge-model-init", "g2-model-init"},
	} {
		w.weightsState, w.engineDigest = "found", strings.Repeat("e", 64)
		_, differs, _ := w.gate.weightsOf(*w.fiche(), c.m, "text-a")
		w.weightsState = "absent"
		_, _, unknown := w.gate.weightsOf(*w.fiche(), c.m, "text-a")
		if len(differs) != 1 || len(unknown) != 1 {
			t.Fatalf("%s: %q %q", c.engine, differs, unknown)
		}
		for text, want := range map[string]string{
			differs[0] + " ": "`docker exec dendra-miner-mainnet-g2-" + c.engine + "-1 ollama rm text-a`, then pull it again with `docker start dendra-miner-mainnet-g2-" + c.download + "-1`",
			unknown[0]:       "`docker logs dendra-miner-mainnet-g2-" + c.download + "-1`",
		} {
			if !strings.Contains(text, want) || strings.Contains(text, c.not) {
				t.Errorf("%s: %q is not said, or another service is named: %s", c.engine, want, text)
			}
		}
	}
}

// The machine that runs what the record asks is served, armed or not: config_hash is the digest of what it runs,
// written exactly as the chain's vector (x/modelregistry/types/g8_model_test.go::TestComputeDigestVector, speculative
// off), weights_hash the blob's, and the context the record's.
func TestGateServesAConformingModel(t *testing.T) {
	w := newServeWorld(t)
	sum := sha256.Sum256([]byte(vectorOff))
	for _, armed := range []bool{true, false} {
		v := w.check(armed)
		if !v.Serve || len(v.Refusals) != 0 || len(v.Warnings) != 0 {
			t.Fatalf("armed %v: %+v", armed, v)
		}
		if v.ConfigHash != hex.EncodeToString(sum[:]) || v.ConfigHash != w.fiche().Compute.Digest() {
			t.Fatalf("config hash %s, want the vector's %x", v.ConfigHash, sum)
		}
		if v.WeightsHash != w.digest || v.ContextTokens != 8192 {
			t.Fatalf("%+v", v)
		}
	}
}

// One byte changed in the file: neither its sha256 nor its merkle root is the record's; refused armed or not.
func TestGateRefusesAChangedByte(t *testing.T) {
	w := newServeWorld(t)
	b := append([]byte{}, w.content...)
	b[modelregistrytypes.WeightsChunkBytes+3] ^= 1
	if err := os.WriteFile(w.blob, b, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, armed := range []bool{true, false} {
		mustRefuse(t, "changed byte", w.check(armed), "sha256", "pull it again")
	}
}

// A record whose merkle root is not the file's refuses the file, though its sha256 and size agree.
func TestGateRefusesAWrongMerkleRoot(t *testing.T) {
	w := newServeWorld(t)
	w.edit(func(f *Fiche) { f.Artifacts[0].MerkleRoot = hexB })
	for _, armed := range []bool{true, false} {
		mustRefuse(t, "merkle", w.check(armed), "merkle root")
	}
}

// A size that is not the record's refuses the file, though its sha256 and merkle root agree.
func TestGateRefusesAWrongSize(t *testing.T) {
	w := newServeWorld(t)
	w.edit(func(f *Fiche) { f.Artifacts[0].SizeBytes++ })
	for _, armed := range []bool{true, false} {
		mustRefuse(t, "size", w.check(armed), "bytes")
	}
}

// Weights the record does not list are refused before any read, armed or not.
func TestGateRefusesWeightsTheRecordDoesNotList(t *testing.T) {
	w := newServeWorld(t)
	w.engineDigest = hexC
	for _, armed := range []bool{true, false} {
		mustRefuse(t, "other weights", w.check(armed), "not among")
	}
	if w.measured != 0 {
		t.Fatalf("read %d times a file the record does not list", w.measured)
	}
}

// A file that cannot be read (the store not mounted, the blob absent) refuses the model while the registry is
// armed; disarmed, it is served and the operator is told what to mount.
func TestGateFileUnreadableIsRefusedArmedAndToldDisarmed(t *testing.T) {
	for name, spoil := range map[string]func(*serveWorld){
		"blob absent": func(w *serveWorld) { _ = os.Remove(w.blob) },
		"not mounted": func(w *serveWorld) { w.gate.Work.ModelsDir = "" },
	} {
		w := newServeWorld(t)
		spoil(w)
		mustRefuse(t, name, w.check(true), WorkModelsDirEnv)
		v := w.check(false)
		if !v.Serve || len(v.Warnings) == 0 || !strings.Contains(v.Why(), WorkModelsDirEnv) {
			t.Fatalf("%s disarmed: %+v", name, v)
		}
	}
}

// A model the engine does not hold yet is refused armed, served with a warning disarmed.
func TestGateWeightsNotReadAreRefusedArmed(t *testing.T) {
	w := newServeWorld(t)
	w.weightsState = "absent"
	mustRefuse(t, "absent", w.check(true), "not held")
	if v := w.check(false); !v.Serve || v.WeightsHash != "" {
		t.Fatalf("disarmed: %+v", v)
	}
}

// The verdict on a file is kept, in memory and in the miner's state directory, for as long as the file keeps its
// size and its modification time: a second check, and a restarted gate, read nothing again. A cache file that
// does not parse is measured again.
func TestGateCacheSkipsTheSecondRead(t *testing.T) {
	w := newServeWorld(t)
	if v := w.check(true); !v.Serve || w.measured != 1 {
		t.Fatalf("first check: %+v, measured %d", v, w.measured)
	}
	if v := w.check(true); !v.Serve || w.measured != 1 {
		t.Fatalf("second check: %+v, measured %d", v, w.measured)
	}
	again := &Gate{Work: w.gate.Work, StateDir: w.gate.StateDir}
	w.hook(again)
	if v := again.CheckIn(w.reg, true, RoleWork, "text-a", "text-a"); !v.Serve || w.measured != 1 {
		t.Fatalf("restarted gate: %+v, measured %d", v, w.measured)
	}
	if err := os.WriteFile(filepath.Join(w.gate.StateDir, weightsCacheName), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	broken := &Gate{Work: w.gate.Work, StateDir: w.gate.StateDir}
	w.hook(broken)
	if v := broken.CheckIn(w.reg, true, RoleWork, "text-a", "text-a"); !v.Serve || w.measured != 2 {
		t.Fatalf("unreadable cache: %+v, measured %d", v, w.measured)
	}
}

// A file rewritten in place with the same size and a new modification time is measured again, in memory and
// from the state directory, and its changed byte is found.
func TestGateCacheFollowsTheModificationTime(t *testing.T) {
	w := newServeWorld(t)
	if v := w.check(true); !v.Serve {
		t.Fatalf("%+v", v)
	}
	b := append([]byte{}, w.content...)
	b[10] ^= 1
	if err := os.WriteFile(w.blob, b, 0o644); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(w.blob, later, later); err != nil {
		t.Fatal(err)
	}
	mustRefuse(t, "same gate", w.check(true), "sha256")
	if w.measured != 2 {
		t.Fatalf("measured %d times, want 2", w.measured)
	}
	fresh := &Gate{Work: w.gate.Work, StateDir: w.gate.StateDir}
	w.hook(fresh)
	mustRefuse(t, "restarted gate", fresh.CheckIn(w.reg, true, RoleWork, "text-a", "text-a"), "sha256")
}

// A file whose content changed while its size and its modification time were kept (a store restored by `tar -x`,
// `cp -p` or `rsync -a`, a `touch -r`) is measured again, in memory and from the state directory: the measure of the
// old content is never reused for the new one, and its sha256, no longer the record's, refuses it.
func TestGateCacheFollowsTheFileNotOnlyItsTime(t *testing.T) {
	for name, rewrite := range map[string]func(w *serveWorld, b []byte){
		"in place": func(w *serveWorld, b []byte) {
			if err := os.WriteFile(w.blob, b, 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"replaced": func(w *serveWorld, b []byte) {
			tmp := w.blob + ".restored"
			if err := os.WriteFile(tmp, b, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(tmp, w.blob); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newServeWorld(t)
			if v := w.check(true); !v.Serve || w.measured != 1 {
				t.Fatalf("first check: %+v, measured %d", v, w.measured)
			}
			st, err := os.Stat(w.blob)
			if err != nil {
				t.Fatal(err)
			}
			b := append([]byte{}, w.content...)
			b[modelregistrytypes.WeightsChunkBytes+7] ^= 1
			rewrite(w, b)
			if err := os.Chtimes(w.blob, st.ModTime(), st.ModTime()); err != nil {
				t.Fatal(err)
			}
			if again, err := os.Stat(w.blob); err != nil || again.Size() != st.Size() || !again.ModTime().Equal(st.ModTime()) {
				t.Fatalf("the bench did not keep the size and the time: %v", err)
			}
			mustRefuse(t, "same gate", w.check(true), "sha256")
			if w.measured != 2 {
				t.Fatalf("measured %d times, want 2", w.measured)
			}
			fresh := &Gate{Work: w.gate.Work, StateDir: w.gate.StateDir}
			w.hook(fresh)
			mustRefuse(t, "restarted gate", fresh.CheckIn(w.reg, true, RoleWork, "text-a", "text-a"), "sha256")
			mustRefuse(t, "disarmed", w.check(false), "sha256")
		})
	}
}

// A record the kit cannot read whole is refused armed or not, with its reason.
func TestGateRefusesAnUnreadableRecord(t *testing.T) {
	w := newServeWorld(t)
	w.edit(func(f *Fiche) { f.Unreadable = "artifact 1: role 7 is not one this kit knows" })
	for _, armed := range []bool{true, false} {
		mustRefuse(t, "unreadable", w.check(armed), "role 7", "update the kit")
	}
}

// A compute engine outside the record's engines is a record the chain should never have taken: refused.
func TestGateRefusesAnEngineOutsideTheEngines(t *testing.T) {
	w := newServeWorld(t)
	w.edit(func(f *Fiche) { f.Engines = []string{"llama.cpp-b4600"} })
	for _, armed := range []bool{true, false} {
		mustRefuse(t, "engines", w.check(armed), "not one of the model's engines")
	}
}

// Speculative decoding is not something Ollama runs: such a record is refused, and the operator is told why.
func TestGateRefusesSpeculativeDecoding(t *testing.T) {
	w := newServeWorld(t)
	w.edit(func(f *Fiche) { f.Compute.Speculative = true })
	for _, armed := range []bool{true, false} {
		mustRefuse(t, "speculative", w.check(armed), "speculative")
	}
}

// A machine that runs another configuration is refused, armed or not, and every field that differs is named with
// the setting that changes it.
func TestGateNamesEveryDifferingField(t *testing.T) {
	w := newServeWorld(t)
	w.gate.Work.Slots, w.gate.Work.KVCache, w.version = "1", "f16", "ollama-0.33.0"
	for _, armed := range []bool{true, false} {
		v := w.check(armed)
		mustRefuse(t, "differs", v, "parallel_slots", "the registry asks 4 ("+WorkSlotsEnv+")", "kv_cache_type", "the registry asks q8_0 ("+WorkKVCacheEnv+")",
			"engine", "ollama-0.33.0", "ollama-0.34.4")
		if v.ConfigHash != "" && v.Serve {
			t.Fatalf("%+v", v)
		}
	}
}

// A configuration the kit cannot read (a setting absent from the miner's environment, the engine's version
// unread) refuses the model armed; disarmed it is served without config_hash, and the operator is told.
func TestGateUnknownConfigurationIsRefusedArmed(t *testing.T) {
	for name, spoil := range map[string]func(*serveWorld){
		"slots unset":     func(w *serveWorld) { w.gate.Work.Slots = "" },
		"slots text":      func(w *serveWorld) { w.gate.Work.Slots = "four" },
		"cache unset":     func(w *serveWorld) { w.gate.Work.KVCache = "" },
		"version unread":  func(w *serveWorld) { w.versionErr = errors.New("connection refused") },
		"no compute read": func(w *serveWorld) { w.edit(func(f *Fiche) { f.Compute = modelregistrytypes.ComputeConfig{} }) },
	} {
		w := newServeWorld(t)
		spoil(w)
		mustRefuse(t, name, w.check(true))
		v := w.check(false)
		if !v.Serve || v.ConfigHash != "" || len(v.Warnings) == 0 {
			t.Fatalf("%s disarmed: %+v", name, v)
		}
	}
}

// A model the registry does not hold is refused armed, and served with a warning disarmed.
func TestGateModelOutsideTheRegistry(t *testing.T) {
	w := newServeWorld(t)
	mustRefuse(t, "unknown", w.gate.CheckIn(w.reg, true, RoleWork, "text-z", "text-z"), "text-z")
	if v := w.gate.CheckIn(w.reg, false, RoleWork, "text-z", "text-z"); !v.Serve || v.ConfigHash != "" {
		t.Fatalf("%+v", v)
	}
}

// The judge's role reads the judge's machine: its store and its settings.
func TestGateJudgeReadsTheJudgeMachine(t *testing.T) {
	w := newServeWorld(t)
	w.reg.Models["judge-1"] = Model{ID: "judge-1", Judge: true, Fiche: *w.fiche()}
	mustRefuse(t, "judge", w.gate.CheckIn(w.reg, true, RoleJudge, "judge-1", "judge-1"), JudgeModelsDirEnv)
	w.gate.Judge = Machine{Endpoint: "http://judge", ModelsDir: w.gate.Work.ModelsDir, Slots: "4", KVCache: "q8_0",
		SlotsVar: JudgeSlotsEnv, KVCacheVar: JudgeKVCacheEnv, ModelsDirVar: JudgeModelsDirEnv}
	if v := w.gate.CheckIn(w.reg, true, RoleJudge, "judge-1", "judge-1"); !v.Serve {
		t.Fatalf("%+v", v)
	}
}

// The gate reads the registry and enforce_model_registry itself: absent is the proto3 false, an unreadable
// parameter is taken as armed. A verdict is kept for RecheckEvery.
func TestGateVerdictReadsTheChain(t *testing.T) {
	w := newServeWorld(t)
	now := time.Unix(5000, 0)
	w.gate.Now = func() time.Time { return now }
	f := world() // text-a is registered there without a compute configuration or weights
	for name, params := range map[string]string{
		"armed":         `{"params":{"enforce_model_registry":true}}`,
		"armed camel":   `{"params":{"enforceModelRegistry":true}}`,
		"unreadable":    `{"params":{"enforce_model_registry":"yes"}}`,
		"params unread": "",
	} {
		f.params = params
		w.gate.last = nil
		v := w.gate.Verdict(f, RoleWork, "text-a", "text-a")
		if v.Serve || !v.Armed {
			t.Fatalf("%s: %+v", name, v)
		}
	}
	f.params = `{"params":{"max_served_models":"8"}}`
	w.gate.last = nil
	v := w.gate.Verdict(f, RoleWork, "text-a", "text-a")
	if !v.Serve || v.Armed {
		t.Fatalf("disarmed: %+v", v)
	}
	f.params = `{"params":{"enforce_model_registry":true}}`
	if again := w.gate.Verdict(f, RoleWork, "text-a", "text-a"); !again.Serve {
		t.Fatalf("a verdict is kept for RecheckEvery: %+v", again)
	}
	now = now.Add(RecheckEvery)
	if again := w.gate.Verdict(f, RoleWork, "text-a", "text-a"); again.Serve {
		t.Fatalf("read again after RecheckEvery: %+v", again)
	}
	// A registry that cannot be read keeps the last verdict, and is read again after RetryEvery.
	f.models = ""
	now = now.Add(RecheckEvery)
	if again := w.gate.Verdict(f, RoleWork, "text-a", "text-a"); again.Serve || !strings.Contains(again.Why(), "not served") {
		t.Fatalf("unread registry: %+v", again)
	}
	fresh := &Gate{Work: w.gate.Work, StateDir: w.gate.StateDir, Now: w.gate.Now}
	w.hook(fresh)
	mustRefuse(t, "first read unread", fresh.Verdict(f, RoleWork, "text-a", "text-a"), "registry")
	// Disarmed, a registry that cannot be read is told, and the model is served without a config_hash.
	f.params = `{"params":{"max_served_models":"8"}}`
	calm := &Gate{Work: w.gate.Work, StateDir: w.gate.StateDir, Now: w.gate.Now}
	w.hook(calm)
	if v := calm.Verdict(f, RoleWork, "text-a", "text-a"); !v.Serve || v.Armed || v.ConfigHash != "" || !strings.Contains(v.Why(), "registry") {
		t.Fatalf("disarmed, registry unread: %+v", v)
	}
}

// servedChain is the chain of a serveWorld: its record of text-a as `query modelregistry models` prints it, with
// enforce_model_registry set to armed.
func (w *serveWorld) servedChain(armed bool) *fakeChain {
	a := w.fiche().Artifacts[0]
	rec := fmt.Sprintf(`{"id":"text-a","kind":"MODEL_KIND_TEXT","activate_height":"10","engines":["ollama-0.34.4"],`+
		`"compute":{"engine":"ollama-0.34.4","kv_cache_type":"q8_0","parallel_slots":4,"context_tokens":8192},`+
		`"artifacts":[{"path":"model.gguf","role":"ARTIFACT_ROLE_WEIGHTS","sha256":%q,"size_bytes":"%d","merkle_root":%q}]}`,
		a.Sha256, a.SizeBytes, a.MerkleRoot)
	f := world()
	f.models = `{"models":[` + rec + `,{"id":"judge-1","kind":"MODEL_KIND_JUDGE","activate_height":"10"},` +
		`{"id":"nomic-embed-text","activate_height":"10"}]}`
	f.params = fmt.Sprintf(`{"params":{"enforce_model_registry":%v}}`, armed)
	return f
}

// A verdict that holds something unknown (here the engine's version, unread once: a restart, a timeout) is read
// again after RetryEvery, armed or not; a verdict without one is kept for RecheckEvery.
func TestGateRereadsAnUnknownSooner(t *testing.T) {
	for _, armed := range []bool{true, false} {
		w := newServeWorld(t)
		now := time.Unix(5000, 0)
		w.gate.Now = func() time.Time { return now }
		f := w.servedChain(armed)
		w.versionErr = errors.New("context deadline exceeded")
		v := w.gate.Verdict(f, RoleWork, "text-a", "text-a")
		if v.Serve == armed || !strings.Contains(v.Why(), "version") {
			t.Fatalf("armed %v, version unread: %+v", armed, v)
		}
		w.versionErr = nil
		now = now.Add(RetryEvery - time.Second)
		if again := w.gate.Verdict(f, RoleWork, "text-a", "text-a"); again.Why() != v.Why() {
			t.Fatalf("armed %v: read again before RetryEvery: %+v", armed, again)
		}
		now = now.Add(time.Second)
		clean := w.gate.Verdict(f, RoleWork, "text-a", "text-a")
		if !clean.Serve || clean.Why() != "" || clean.ConfigHash == "" {
			t.Fatalf("armed %v: not read again after RetryEvery: %+v", armed, clean)
		}
		w.versionErr = errors.New("connection refused")
		now = now.Add(RecheckEvery - time.Second)
		if kept := w.gate.Verdict(f, RoleWork, "text-a", "text-a"); !kept.Serve || kept.Why() != "" {
			t.Fatalf("armed %v: a verdict without an unknown is not kept for RecheckEvery: %+v", armed, kept)
		}
	}
}

// A record of a chain before G8 lists no merkle root and no compute configuration: what the kit cannot check is
// unknown, refused armed and told disarmed, while the sha256 and the size are still checked.
func TestGateRecordBeforeG8IsUnknown(t *testing.T) {
	w := newServeWorld(t)
	w.edit(func(f *Fiche) { f.Artifacts[0].MerkleRoot = "" })
	mustRefuse(t, "armed", w.check(true), "merkle root")
	if v := w.check(false); !v.Serve || v.WeightsHash != w.digest || v.ConfigHash == "" || !strings.Contains(v.Why(), "merkle root") {
		t.Fatalf("disarmed: %+v", v)
	}
	w.edit(func(f *Fiche) { f.Compute = modelregistrytypes.ComputeConfig{} })
	if v := w.check(false); !v.Serve || v.ConfigHash != "" || len(v.Warnings) != 2 {
		t.Fatalf("disarmed, no compute: %+v", v)
	}
	b := append([]byte{}, w.content...)
	b[10] ^= 1
	if err := os.WriteFile(w.blob, b, 0o644); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(w.blob, later, later); err != nil {
		t.Fatal(err)
	}
	mustRefuse(t, "disarmed, changed byte", w.check(false), "sha256")
}

// The gate measures a weights file without holding its lock: a cached verdict answers while another check
// measures, and two checks of one file measure it once, the second waiting for the first's result.
func TestGateMeasuresOutsideItsLock(t *testing.T) {
	w := newServeWorld(t)
	f := w.servedChain(true)
	if v := w.gate.Verdict(f, RoleWork, "text-a", "text-a"); !v.Serve {
		t.Fatalf("%+v", v)
	}
	// The judge on the work engine (no DENDRA_JUDGE_ENDPOINT), its file not measured yet.
	w.gate.Judge = w.gate.Work
	w.reg.Models["judge-1"] = Model{ID: "judge-1", Judge: true, Fiche: *w.fiche()}
	w.gate.facts, w.gate.disk = nil, map[string]blobFacts{}
	release := make(chan struct{})
	var mu sync.Mutex
	measures := 0
	w.gate.measure = func(p string) (blobFacts, error) {
		mu.Lock()
		measures++
		mu.Unlock()
		<-release
		return measureBlob(p)
	}
	var wg sync.WaitGroup
	verdicts := make([]Verdict, 2)
	for i := range verdicts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			verdicts[i] = w.gate.CheckIn(w.reg, true, RoleJudge, "judge-1", "judge-1")
		}()
	}
	time.Sleep(100 * time.Millisecond)
	cached := make(chan Verdict, 1)
	go func() { cached <- w.gate.Verdict(f, RoleWork, "text-a", "text-a") }()
	select {
	case v := <-cached:
		if !v.Serve {
			t.Errorf("cached verdict: %+v", v)
		}
	case <-time.After(2 * time.Second):
		t.Error("a cached verdict waited for the measure of another file")
	}
	close(release)
	wg.Wait()
	if measures != 1 || !verdicts[0].Serve || !verdicts[1].Serve {
		t.Fatalf("measured %d times: %+v", measures, verdicts)
	}
}
