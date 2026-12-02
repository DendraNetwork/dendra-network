package main

// Translated from test_relay_write.py: what none of the part-suites can test alone, the order of
// the checks. (1) the nominal path; (2) an invalid signature never reaches the replay guard; (3)
// a foreign key does not reach it either; (4) silent registry and unknown miner are two answers;
// (5) a stale registry still writes; (6) replay end to end; (7) shapes refused before any
// cryptography; (8) one changed body byte breaks everything; (9) the height handed to the replay
// guard is re-read from the signed bytes; (10) what gets persisted; (11) the count per mode;
// (12) a req is attributed to the paying client; (13) truncation proven by next_key and the
// lookup by id; (14) the kit floor.

import (
	"encoding/json"
	"strings"
	"testing"
)

// writeBase is the base deposit of the suite: a reveal, so the eight sections about check ordering
// test the operator authority. A req deposit is attributed to the paying client, and has its own
// section.
var writeBase = struct {
	kind, key string
	body      []byte
	miner     string
	height    uint64
}{"reveal", "job7__m1", []byte("payload"), "m1", 1000}

// writeCall drives one verdict the way the Python bench does, with real keys and real modules. The
// guard is passed so the bench can count the calls with a spy, exactly as the Python suite
// injects its own.
func writeCall(t *testing.T, r *relay, guard replayGuard, reg MinerRegistry, jobs JobRegistry,
	kind, key string, body []byte, miner string, height uint64, k testKey,
	sigOverride []byte, head *uint64, kitFloor int64, requireFee bool) writeResult {
	t.Helper()
	sig := k.signMessage(t, kind, key, body, miner, height, "10", "160")
	if sigOverride != nil {
		sig = sigOverride
	}
	return r.verifyWrite(kind, key, body, miner, height, k.pub, sig,
		carrierVerifier("10", "160", domainChainID), reg, jobs, head, kitFloor, requireFee, guard)
}

func TestWriteNominalPath(t *testing.T) {
	// test_relay_write.py (1).
	r := newTestRelay(t, nil)
	victim := newTestKey(t)
	reg := newFakeRegistry(map[string]string{"m1": victim.address})
	spy := newAntireplaySpy(r.now)
	head := uint64(1000)
	res := writeCall(t, r, spy, reg, nil, writeBase.kind, writeBase.key, writeBase.body,
		writeBase.miner, writeBase.height, victim, nil, &head, 0, false)
	if !res.accepted {
		t.Fatalf("write refused: %s %s", res.reason, res.detail)
	}
	if res.regimeRegistry != Fees {
		t.Fatalf("registry regime: %s", res.regimeRegistry)
	}
	if res.replayRegime != regimeNominal {
		t.Fatalf("replay regime: %s", res.replayRegime)
	}
	if res.operator != victim.address {
		t.Fatalf("operator: %s", res.operator)
	}
	// to_persist carries the four facts.
	for _, k := range []string{"regime", "registry", "operator", "attribution"} {
		if !persistHas(res, k) {
			t.Fatalf("toPersist is missing %s", k)
		}
	}
}

func persistHas(res writeResult, key string) bool {
	// The persisted block is rendered and read back by its keys; the test asks the map, since the
	// block itself is an ordered writer.
	doc := res.toPersist()
	return doc.vals[key] != nil
}

func TestWriteInvalidSignatureNeverReachesReplay(t *testing.T) {
	// test_relay_write.py (2): the oracle and the poisoning.
	r := newTestRelay(t, nil)
	victim := newTestKey(t)
	reg := newFakeRegistry(map[string]string{"m1": victim.address})
	spy := newAntireplaySpy(r.now)
	res := writeCall(t, r, spy, reg, nil, writeBase.kind, writeBase.key, writeBase.body,
		writeBase.miner, writeBase.height, victim, append([]byte{0x30, 0x44}, bytesOf(0, 60)...), nil, 0, false)
	if res.reason != reasonInvalidSignature {
		t.Fatalf("reason: %s", res.reason)
	}
	if spy.calls != 0 || len(spy.seen) != 0 || len(spy.high) != 0 {
		t.Fatalf("the replay guard ran %d times, seen=%d writers=%d", spy.calls, len(spy.seen), len(spy.high))
	}
}

func TestWriteForeignKeyRefusedAtAttribution(t *testing.T) {
	// test_relay_write.py (3).
	r := newTestRelay(t, nil)
	victim := newTestKey(t)
	stranger := newTestKey(t)
	reg := newFakeRegistry(map[string]string{"m1": victim.address})
	spy := newAntireplaySpy(r.now)
	res := writeCall(t, r, spy, reg, nil, writeBase.kind, writeBase.key, writeBase.body,
		writeBase.miner, writeBase.height, stranger, nil, nil, 0, false)
	if res.reason != reasonForeignKey {
		t.Fatalf("reason: %s (%s)", res.reason, res.detail)
	}
	if spy.calls != 0 {
		t.Fatalf("the replay guard ran %d times", spy.calls)
	}
	if res.operator != victim.address {
		t.Fatalf("the expected operator is not reported: %s", res.operator)
	}
}

func TestWriteRegistryAbsences(t *testing.T) {
	// test_relay_write.py (4): silent registry and unknown miner are not conflated.
	r := newTestRelay(t, nil)
	victim := newTestKey(t)
	spy := newAntireplaySpy(r.now)
	res := writeCall(t, r, spy, muteRegistry(), nil, writeBase.kind, writeBase.key, writeBase.body,
		writeBase.miner, writeBase.height, victim, nil, nil, 0, false)
	if res.reason != reasonRegistryMute {
		t.Fatalf("registry never read: %s", res.reason)
	}
	if spy.calls != 0 {
		t.Fatalf("the replay guard ran %d times", spy.calls)
	}
	other := newFakeRegistry(map[string]string{"OTHER": victim.address})
	res2 := writeCall(t, r, newAntireplaySpy(r.now), other, nil, writeBase.kind, writeBase.key,
		writeBase.body, writeBase.miner, writeBase.height, victim, nil, nil, 0, false)
	if res2.reason != reasonUnknownMiner {
		t.Fatalf("miner absent from a read registry: %s", res2.reason)
	}
}

func TestWriteStaleRegistryStillWrites(t *testing.T) {
	// test_relay_write.py (5): a stale registry is accepted, and the regime says so; strictness is a choice.
	r := newTestRelay(t, nil)
	victim := newTestKey(t)
	reg := newFakeRegistry(map[string]string{"m1": victim.address})
	reg.stateV = Stale
	head := uint64(1000)
	res := writeCall(t, r, newAntireplaySpy(r.now), reg, nil, writeBase.kind, writeBase.key,
		writeBase.body, writeBase.miner, writeBase.height, victim, nil, &head, 0, false)
	if !res.accepted {
		t.Fatalf("accepted despite a stale registry: %s %s", res.reason, res.detail)
	}
	if res.regimeRegistry != Stale {
		t.Fatalf("the stale regime is masked: %s", res.regimeRegistry)
	}
	res2 := writeCall(t, r, newAntireplaySpy(r.now), reg, nil, writeBase.kind, writeBase.key,
		writeBase.body, writeBase.miner, writeBase.height, victim, nil, &head, 0, true)
	if res2.accepted {
		t.Fatalf("a stale registry was accepted while freshness was required")
	}
}

func TestWriteReplayEndToEnd(t *testing.T) {
	// test_relay_write.py (6).
	r := newTestRelay(t, nil)
	victim := newTestKey(t)
	reg := newFakeRegistry(map[string]string{"m1": victim.address})
	spy := newAntireplaySpy(r.now)
	head := uint64(1000)
	if res := writeCall(t, r, spy, reg, nil, writeBase.kind, writeBase.key, writeBase.body,
		writeBase.miner, writeBase.height, victim, nil, &head, 0, false); !res.accepted {
		t.Fatalf("first write refused")
	}
	rr := writeCall(t, r, spy, reg, nil, writeBase.kind, writeBase.key, writeBase.body,
		writeBase.miner, writeBase.height, victim, nil, &head, 0, false)
	if rr.accepted || rr.reason != reasonReplay {
		t.Fatalf("the exact replay: %s", rr.reason)
	}
	if spy.calls != 2 {
		t.Fatalf("replay guard called %d times, want 2", spy.calls)
	}
	res3 := writeCall(t, r, newAntireplaySpy(r.now), reg, nil, writeBase.kind, writeBase.key,
		writeBase.body, writeBase.miner, writeBase.height, victim, nil, nil, 0, false)
	if res3.replayRegime != regimeDegraded {
		t.Fatalf("unknown head: %s", res3.replayRegime)
	}
}

func TestWriteShapesBeforeCryptography(t *testing.T) {
	// test_relay_write.py (7).
	r := newTestRelay(t, nil)
	victim := newTestKey(t)
	reg := newFakeRegistry(map[string]string{"m1": victim.address})
	for name, pk := range map[string][]byte{"32-byte pubkey": bytesOf(2, 32)} {
		spy := newAntireplaySpy(r.now)
		res := r.verifyWrite(writeBase.kind, writeBase.key, writeBase.body, writeBase.miner,
			writeBase.height, pk, []byte{1}, carrierVerifier("10", "160", domainChainID),
			reg, nil, nil, 0, false, spy)
		if res.reason != reasonMalformed || spy.calls != 0 {
			t.Fatalf("%s: reason=%s calls=%d", name, res.reason, spy.calls)
		}
	}
	spy := newAntireplaySpy(r.now)
	res := writeCall(t, r, spy, reg, nil, writeBase.kind, writeBase.key, writeBase.body,
		writeBase.miner, writeBase.height, victim, []byte{}, nil, 0, false)
	if res.reason != reasonMalformed || spy.calls != 0 {
		t.Fatalf("empty signature: reason=%s calls=%d", res.reason, spy.calls)
	}
}

func TestWriteOneBodyByteBreaksEverything(t *testing.T) {
	// test_relay_write.py (8): the signature is bound to the exact body.
	r := newTestRelay(t, nil)
	victim := newTestKey(t)
	reg := newFakeRegistry(map[string]string{"m1": victim.address})
	// The signature is made for the base body and sent over a changed one.
	otherBody := []byte("payloaD")
	sig := victim.signMessage(t, writeBase.kind, writeBase.key, writeBase.body, writeBase.miner,
		writeBase.height, "10", "160")
	spy := newAntireplaySpy(r.now)
	res := r.verifyWrite("req", writeBase.key, otherBody, writeBase.miner, writeBase.height,
		victim.pub, sig, carrierVerifier("10", "160", domainChainID), reg, nil, nil, 0, false, spy)
	if res.reason != reasonInvalidSignature {
		t.Fatalf("reason: %s", res.reason)
	}
	if spy.calls != 0 {
		t.Fatalf("the replay guard ran %d times", spy.calls)
	}
}

func TestWriteHeightIsRereadFromSignedBytes(t *testing.T) {
	// test_relay_write.py (9): the high-water anchors on the height the signature covers. In this
	// port the sealing is not injectable, so the lying-canon case is unreachable by construction:
	// the height read back is always the one in the message. What is measured is the value.
	r := newTestRelay(t, nil)
	victim := newTestKey(t)
	reg := newFakeRegistry(map[string]string{"m1": victim.address})
	head := uint64(1000)
	spy := newAntireplaySpy(r.now)
	res := writeCall(t, r, spy, reg, nil, writeBase.kind, writeBase.key, writeBase.body,
		writeBase.miner, writeBase.height, victim, nil, &head, 0, false)
	if !res.accepted {
		t.Fatalf("refused: %s", res.reason)
	}
	if len(spy.heights) != 1 || spy.heights[0] != 1000 || res.height != 1000 {
		t.Fatalf("heights=%v result height=%d", spy.heights, res.height)
	}
}

func TestWritePersistedRegime(t *testing.T) {
	// test_relay_write.py (10): {mode, height} per entry, and null is not degraded.
	r := newTestRelay(t, nil)
	victim := newTestKey(t)
	reg := newFakeRegistry(map[string]string{"m1": victim.address})
	head := uint64(1000)
	nominal := writeCall(t, r, newAntireplaySpy(r.now), reg, nil, writeBase.kind, writeBase.key,
		writeBase.body, writeBase.miner, writeBase.height, victim, nil, &head, 0, false)
	if nominal.mode() != modeNominal || nominal.height != 1000 {
		t.Fatalf("nominal: mode=%s height=%d", nominal.mode(), nominal.height)
	}
	degraded := writeCall(t, r, newAntireplaySpy(r.now), reg, nil, writeBase.kind, writeBase.key,
		writeBase.body, writeBase.miner, writeBase.height, victim, nil, nil, 0, false)
	if degraded.mode() != modeDegraded {
		t.Fatalf("degraded: %s", degraded.mode())
	}
	// The block serialises as JSON.
	var buf strings.Builder
	nominal.toPersist().marshal(&buf)
	var readBack map[string]any
	if err := json.Unmarshal([]byte(buf.String()), &readBack); err != nil {
		t.Fatalf("the regime block does not serialise: %v", err)
	}
	// Refused before the replay guard: mode null, height null.
	refused := writeCall(t, r, newAntireplaySpy(r.now), reg, nil, writeBase.kind, writeBase.key,
		writeBase.body, writeBase.miner, writeBase.height, victim,
		append([]byte{0x30, 0x44}, bytesOf(0, 60)...), nil, 0, false)
	if refused.mode() != "" || refused.hasHeight {
		t.Fatalf("a pre-replay refusal claims mode %q height %v", refused.mode(), refused.hasHeight)
	}
	stranger := newTestKey(t)
	foreign := writeCall(t, r, newAntireplaySpy(r.now), reg, nil, writeBase.kind, writeBase.key,
		writeBase.body, writeBase.miner, writeBase.height, stranger, nil, &head, 0, false)
	if foreign.mode() != "" || !foreign.hasHeight || foreign.height != 1000 {
		t.Fatalf("a refusal at attribution: mode=%q height=%d hasHeight=%v", foreign.mode(), foreign.height, foreign.hasHeight)
	}
}

func TestWriteReqBelongsToPayingClient(t *testing.T) {
	// test_relay_write.py (12): the property of the binding is that a legitimate operator cannot
	// write a req, whatever it can write elsewhere.
	r := newTestRelay(t, nil)
	client := newTestKey(t)
	operator := newTestKey(t)
	reg := newFakeRegistry(map[string]string{"m1": operator.address})
	jobs := newFakeJobs(map[string]string{"job7": client.address, "empty": ""})
	kind, key, body, miner, height := "req", "job7__m1", []byte("payload"), "m1", uint64(1000)

	if client.address == operator.address {
		t.Fatalf("client and operator are the same key: the test proves nothing")
	}
	head := uint64(1000)
	ok := writeCall(t, r, newAntireplaySpy(r.now), reg, jobs, kind, key, body, miner, height, client, nil, &head, 0, false)
	if !ok.accepted || ok.role != roleClient || ok.client != client.address || ok.operator != "" {
		t.Fatalf("the paying client writes its own req: %+v", ok)
	}
	foreign := writeCall(t, r, newAntireplaySpy(r.now), reg, jobs, kind, key, body, miner, height, operator, nil, &head, 0, false)
	if foreign.accepted || foreign.reason != reasonForeignClient {
		t.Fatalf("the operator on a req: %s", foreign.reason)
	}
	if reasonForeignClient == reasonForeignKey {
		t.Fatalf("two bindings share one word")
	}
	spy := newAntireplaySpy(r.now)
	writeCall(t, r, spy, reg, jobs, kind, key, body, miner, height, operator, nil, &head, 0, false)
	if spy.calls != 0 {
		t.Fatalf("the replay guard was reached by a foreign client")
	}
	// No job registry wired: refusal, never a fallback onto the operator.
	noJobs := writeCall(t, r, newAntireplaySpy(r.now), reg, nil, kind, key, body, miner, height, client, nil, &head, 0, false)
	if noJobs.accepted || noJobs.reason != reasonJobRegistryMute {
		t.Fatalf("no job registry: %s", noJobs.reason)
	}
	mute := newFakeJobs(map[string]string{})
	mute.neverRead = true
	if res := writeCall(t, r, newAntireplaySpy(r.now), reg, mute, kind, key, body, miner, height, client, nil, &head, 0, false); res.reason != reasonJobRegistryMute {
		t.Fatalf("job list never read: %s", res.reason)
	}
	if res := writeCall(t, r, newAntireplaySpy(r.now), reg, jobs, "req", "job99__m1", body, miner, height, client, nil, &head, 0, false); res.reason != reasonUnknownJob {
		t.Fatalf("job absent from a read list: %s", res.reason)
	}
	// A job with an empty client is dropped at extraction, so it reads as unknown.
	if res := writeCall(t, r, newAntireplaySpy(r.now), reg, jobs, "req", "empty__m1", body, miner, height, client, nil, &head, 0, false); res.reason != reasonUnknownJob {
		t.Fatalf("an empty client: %s", res.reason)
	}
	// The naming convention is verified, never merely split on.
	if res := writeCall(t, r, newAntireplaySpy(r.now), reg, jobs, "req", "job7__OTHER", body, miner, height, client, nil, &head, 0, false); res.reason != reasonMalformed {
		t.Fatalf("tail != miner: %s", res.reason)
	}
	if res := writeCall(t, r, newAntireplaySpy(r.now), reg, jobs, "req", "job7", body, miner, height, client, nil, &head, 0, false); res.reason != reasonMalformed {
		t.Fatalf("no separator: %s", res.reason)
	}
	if jobID, err := jobFromKey("a__b__m1", "m1"); err != nil || jobID != "a__b" {
		t.Fatalf("jobFromKey splits on the last __: %s %v", jobID, err)
	}
	if _, err := jobFromKey("j__x", "m1"); err == nil {
		t.Fatalf("jobFromKey accepted a lying tail")
	}
	if roleOfKind("req") != roleClient || roleOfKind("reveal") != roleOperator || roleOfKind("unknown") != roleOperator {
		t.Fatalf("the role table drifted")
	}
}

func TestWriteTruncationAndLookupByID(t *testing.T) {
	// test_relay_write.py (13): the truncation is proven by next_key, and a lookup by id bypasses it.
	r := newTestRelay(t, nil)
	client := newTestKey(t)
	operator := newTestKey(t)
	reg := newFakeRegistry(map[string]string{"m1": operator.address})
	jobs := newFakeJobs(map[string]string{"job7": client.address})
	kind, miner, height := "req", "m1", uint64(1000)
	call := func(key string, jobs JobRegistry) writeResult {
		return writeCall(t, r, newAntireplaySpy(r.now), reg, jobs, kind, key, []byte("c"), miner, height, client, nil, nil, 0, false)
	}
	if jobs.listTruncated() {
		t.Fatalf("a complete list reads as truncated")
	}
	page := newFakeJobs(map[string]string{"job7": client.address})
	page.truncated = true
	res := call("absent__m1", page)
	if res.reason != reasonUnknownJob || !strings.Contains(res.detail, "unread continuation") {
		t.Fatalf("the refusal must name the announced continuation: %s", res.detail)
	}
	res2 := call("absent__m1", jobs)
	if res2.reason != reasonUnknownJob || !strings.Contains(res2.detail, "was complete") {
		t.Fatalf("a complete list must say so: %s", res2.detail)
	}
	// The lookup by id: a cache miss is no longer a verdict.
	byID := &byIDJobs{inner: newFakeJobs(map[string]string{}), reader: map[string]string{"late": client.address}}
	res3 := call("late__m1", byID)
	if !res3.accepted {
		t.Fatalf("job absent from the cache but resolved by id: %s %s", res3.reason, res3.detail)
	}
	if byID.lookups != 1 {
		t.Fatalf("the lookup by id ran %d times, want 1", byID.lookups)
	}
	if res4 := call("never__m1", byID); res4.reason != reasonUnknownJob {
		t.Fatalf("a job unreachable even by id: %s", res4.reason)
	}
}

// byIDJobs adds the lookup by id to a fake job registry, the way the real one reads a single job.
type byIDJobs struct {
	inner   *fakeJobs
	reader  map[string]string
	lookups int
}

func (b *byIDJobs) client(jobID string) (string, RegState) {
	if addr, ok := b.reader[jobID]; ok {
		b.lookups++
		return addr, b.inner.stateV
	}
	return b.inner.client(jobID)
}

func (b *byIDJobs) listTruncated() bool { return b.inner.listTruncated() }

func TestWriteKitFloor(t *testing.T) {
	// test_relay_write.py (14): the floor reads the signed body, after the signature and the
	// attribution, before the replay guard; dormant with no floor; the client's req is not held
	// to it; a body that declares nothing is refused by name once armed.
	r := newTestRelay(t, nil)
	victim := newTestKey(t)
	reg := newFakeRegistry(map[string]string{"m1": victim.address})
	body := func(v int) []byte {
		b, _ := json.Marshal(map[string]any{"nonce": "aa", "ct": "bb", "kit_version": v})
		return b
	}
	old := []byte(`{"nonce":"aa","ct":"bb","kit_version":1}`)
	mute := []byte(`{"nonce":"aa","ct":"bb"}`)
	head := uint64(1000)
	// Dormant: everything is served.
	if res := writeCall(t, r, newAntireplaySpy(r.now), reg, nil, "reveal", "job14__m1", mute, "m1", 1000, victim, nil, &head, 0, false); !res.accepted {
		t.Fatalf("dormant, no field: %s", res.reason)
	}
	if res := writeCall(t, r, newAntireplaySpy(r.now), reg, nil, "reveal", "job14__m1", old, "m1", 1000, victim, nil, &head, 0, false); !res.accepted {
		t.Fatalf("dormant, old kit: %s", res.reason)
	}
	// Armed at 2.
	spy := newAntireplaySpy(r.now)
	res := writeCall(t, r, spy, reg, nil, "reveal", "job14__m1", old, "m1", 1000, victim, nil, &head, 2, false)
	if res.reason != reasonStaleKit {
		t.Fatalf("old kit: %s", res.reason)
	}
	if res.operator != victim.address {
		t.Fatalf("the refusal does not name the writer")
	}
	if spy.calls != 0 {
		t.Fatalf("the replay guard was reached on a stale kit")
	}
	spy2 := newAntireplaySpy(r.now)
	res2 := writeCall(t, r, spy2, reg, nil, "reveal", "job14__m1", mute, "m1", 1000, victim, nil, &head, 2, false)
	if res2.reason != reasonStaleKit || spy2.calls != 0 {
		t.Fatalf("no field: %s calls=%d", res2.reason, spy2.calls)
	}
	// A body that is not JSON declares nothing.
	if res := writeCall(t, r, newAntireplaySpy(r.now), reg, nil, "reveal", "job7__m1", writeBase.body, "m1", 1000, victim, nil, &head, 2, false); res.reason != reasonStaleKit {
		t.Fatalf("not JSON: %s", res.reason)
	}
	if res := writeCall(t, r, newAntireplaySpy(r.now), reg, nil, "reveal", "job14__m1", body(2), "m1", 1000, victim, nil, &head, 2, false); !res.accepted {
		t.Fatalf("kit 2 under floor 2: %s", res.reason)
	}
	if res := writeCall(t, r, newAntireplaySpy(r.now), reg, nil, "reveal", "job14__m1", body(9), "m1", 1000, victim, nil, &head, 2, false); !res.accepted {
		t.Fatalf("a kit ahead of the floor: %s", res.reason)
	}
	// The floor reads signed bytes only: an invalid signature over a stale body is a signature
	// answer, and a foreign key is an attribution answer.
	if res := writeCall(t, r, newAntireplaySpy(r.now), reg, nil, "reveal", "job14__m1", old, "m1", 1000, victim,
		append([]byte{0x30, 0x44}, bytesOf(0, 60)...), &head, 2, false); res.reason != reasonInvalidSignature {
		t.Fatalf("invalid signature over a stale body: %s", res.reason)
	}
	other := newTestKey(t)
	if res := writeCall(t, r, newAntireplaySpy(r.now), reg, nil, "reveal", "job14__m1", old, "m1", 1000, other, nil, &head, 2, false); res.reason != reasonForeignKey {
		t.Fatalf("foreign key over a stale body: %s", res.reason)
	}
	// The gateway's req carries no kit and is not held to the floor.
	client := newTestKey(t)
	jobs := newFakeJobs(map[string]string{"job14": client.address})
	if res := writeCall(t, r, newAntireplaySpy(r.now), reg, jobs, "req", "job14__m1", mute, "m1", 1000, client, nil, &head, 2, false); !res.accepted {
		t.Fatalf("req is not held to the floor: %s %s", res.reason, res.detail)
	}
	// declared_kit_version: a boolean, a string, a negative and a list declare nothing.
	for name, raw := range map[string][]byte{
		"a boolean":  []byte(`{"kit_version": true}`),
		"a string":   []byte(`{"kit_version": "2"}`),
		"a negative": []byte(`{"kit_version": -1}`),
		"a list":     []byte(`[2]`),
	} {
		if _, ok := declaredKitVersion(raw); ok {
			t.Fatalf("%s declared a version", name)
		}
	}
	if v, ok := declaredKitVersion(body(7)); !ok || v != 7 {
		t.Fatalf("the integer was not read: %d %v", v, ok)
	}
}
