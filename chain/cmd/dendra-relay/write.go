package main

// The verdict on a signed write: the composition of four stages, in an order that is itself the
// security decision.
//
//   (1) shape       — sizes and types, before any cryptography;
//   (2) signature   — the expensive check, and nothing is believed before it;
//   (2bis) sealing  — the height is read back from the bytes the signature covers;
//   (3) attribution — the address derived from the key must be the authority this kind requires;
//   (3bis) kit      — once armed, the floor reads the signed body, after the signature;
//   (4) replay      — cheap, and it writes, so it runs last.
//
// The signature runs before the replay guard for two measured reasons: a guard that ran first
// would offer anyone a "have I seen this digest" oracle, and it would let an unauthenticated
// caller fill the digest set with noise. The kit floor runs between attribution and the replay
// guard, so a stale-kit refusal names an identified writer and records no digest.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
)

// Refusal reasons of a write. The words travel in the 401 body and the /stats refusal table.
const (
	reasonMalformed        = "MALFORMED"
	reasonInvalidSignature = "INVALID_SIGNATURE"
	reasonForeignKey       = "FOREIGN_KEY"
	reasonUnknownMiner     = "UNKNOWN_MINER"
	reasonRegistryMute     = "REGISTRY_MUTE"
	reasonUnreadableHeight = "UNREADABLE_HEIGHT"
	reasonUnknownJob       = "UNKNOWN_JOB"
	reasonForeignClient    = "FOREIGN_CLIENT"
	reasonJobRegistryMute  = "JOB_REGISTRY_MUTE"
	reasonStaleKit         = "STALE_KIT"
)

// The field a deposit declares its kit version under. It sits in the body, so the signature covers
// it: a header could be rewritten on the way and make a relay refuse an honest miner.
const kitVersionField = "kit_version"

// Roles: a request belongs to the client that pays for the job; every other kind is produced by
// the miner. A kind absent from the table takes the default role explicitly.
const (
	roleClient   = "client"
	roleOperator = "operator"
)

// roleOfKind reads the authority table. A kind the table does not name takes the operator role.
func roleOfKind(kind string) string {
	if kind == "req" {
		return roleClient
	}
	return roleOperator
}

// The persisted vocabulary of the replay regime. Deliberately different from the guard's internal
// constants: this one is a store format, those are a module detail.
const (
	modeNominal  = "nominal"
	modeDegraded = "degraded"
)

// Where a refusal is explained: the address of a section of the public site, sent in the field
// help of the refusal. The reason word keeps starting the why field, which the miner side reads.
const (
	siteURL           = "https://dendranetwork.com"
	helpField         = "help"
	helpUpdateKit     = siteURL + "/update/#update"
	helpRelayRefusals = siteURL + "/docs/#relay-refusals"
)

// refusalHelp maps every reason this layer and the replay guard return to the page that settles
// it. A reason absent from the table gets no link, and the test of the table fails on the gap
// instead of the relay inventing an address.
var refusalHelp = map[string]string{
	reasonMalformed:        helpRelayRefusals,
	reasonInvalidSignature: helpRelayRefusals,
	reasonForeignKey:       helpRelayRefusals,
	reasonUnknownMiner:     helpRelayRefusals,
	reasonRegistryMute:     helpRelayRefusals,
	reasonUnreadableHeight: helpRelayRefusals,
	reasonUnknownJob:       helpRelayRefusals,
	reasonForeignClient:    helpRelayRefusals,
	reasonJobRegistryMute:  helpRelayRefusals,
	reasonReplay:           helpRelayRefusals,
	reasonHeightRegression: helpRelayRefusals,
	reasonTooOld:           helpRelayRefusals,
	reasonTooFarAhead:      helpRelayRefusals,
	reasonUnsealedHeight:   helpRelayRefusals,
	reasonStaleKit:         helpUpdateKit,
}

// helpFor is the address that explains a reason, or "" when none is listed. The caller extends the
// table with the reasons it adds itself.
func helpFor(reason string, table map[string]string) string {
	return table[reason]
}

// writeResult is the verdict and everything the relay records with it. The height is the sealed
// one, and hasHeight says whether the replay stage was reached: an entry refused before it has no
// mode at all, and a default of degraded would testify falsely.
type writeResult struct {
	accepted       bool
	reason         string
	regimeRegistry RegState
	hasRegime      bool
	replayRegime   string // "", regimeNominal or regimeDegraded
	operator       string
	detail         string
	height         uint64
	hasHeight      bool
	client         string
	role           string
	digest         []byte // of the message, on an accepted write only
}

// attributedTo is the address this write is attributed to, by the role the kind requires. Operator
// and client are two different authorities read from two different registries; merging them would
// lose, when a log is read back, which one was verified.
func (r writeResult) attributedTo() string {
	if r.role == roleClient {
		return r.client
	}
	return r.operator
}

// mode is the persisted regime: nominal, degraded, or "" when the replay guard never ran.
func (r writeResult) mode() string {
	switch r.replayRegime {
	case regimeNominal:
		return modeNominal
	case regimeDegraded:
		return modeDegraded
	}
	return ""
}

// toPersist is the block the relay would store with an entry, so a post-mortem can say which
// regime accepted it and on which height. The height is a bare number: a store format must not
// depend on a type of the implementation.
func (r writeResult) toPersist() *orderedMap {
	om := newOrderedMap()
	regime := newOrderedMap()
	regime.set("mode", jsonOrNull(r.mode()))
	if r.hasHeight {
		regime.set("height", jsonRaw(fmt.Sprintf("%d", r.height)))
	} else {
		regime.set("height", jsonRaw("null"))
	}
	om.set("regime", regime)
	if r.hasRegime {
		om.set("registry", string(r.regimeRegistry))
	} else {
		om.set("registry", jsonRaw("null"))
	}
	if r.operator != "" {
		om.set("operator", r.operator)
	} else {
		om.set("operator", jsonRaw("null"))
	}
	attr := newOrderedMap()
	attr.set("role", r.role)
	if r.attributedTo() != "" {
		attr.set("address", r.attributedTo())
	} else {
		attr.set("address", jsonRaw("null"))
	}
	om.set("attribution", attr)
	return om
}

// declaredKitVersion reads the kit version a deposit body declares, or 0 with ok=false when it
// declares none. A body that is not an object, without the field, or with a field that is not a
// non-negative integer declares nothing. Zero is never a reading: once the floor is armed the
// caller refuses silence by name, and a reading of 0 would dress that refusal up as a kit of
// version 0.
func declaredKitVersion(body []byte) (int64, bool) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return 0, false
	}
	raw := bytes.TrimSpace(doc[kitVersionField])
	if string(raw) == "-0" {
		raw = []byte("0")
	}
	if !isDigits(string(raw)) {
		return 0, false
	}
	n, ok := new(big.Int).SetString(string(raw), 10)
	if !ok {
		return 0, false
	}
	if !n.IsInt64() {
		// The configured floor has at most nine digits, so this value is always current.
		return math.MaxInt64, true
	}
	return n.Int64(), true
}

// The two authority resolutions. Each answers who should have signed this, with the registry state,
// and a refusal when the answer is nobody. They compare nothing and write nothing; the decision
// stays in the main flow, in one place.

func operatorAuthority(registry MinerRegistry, minerID string) (string, RegState, string, string) {
	if registry == nil {
		return "", NeverRead, reasonRegistryMute, "registry never read - no attribution possible"
	}
	operator, state := registry.operator(minerID)
	if operator == "" {
		if state == NeverRead {
			return "", state, reasonRegistryMute, "registry never read - no attribution possible"
		}
		return "", state, reasonUnknownMiner, fmt.Sprintf("%s absent from the registry", minerID)
	}
	return operator, state, "", ""
}

func clientAuthority(jobs JobRegistry, key, minerID string) (string, RegState, string, string) {
	if jobs == nil {
		return "", "", reasonJobRegistryMute,
			"no job registry wired - impossible to know who pays for this job; refused rather than falling back to the miner authority"
	}
	jobID, err := jobFromKey(key, minerID)
	if err != nil {
		return "", "", reasonMalformed, fmt.Sprintf("key not readable as a job: %v", err)
	}
	client, state := jobs.client(jobID)
	if client == "" {
		if state == NeverRead {
			return "", state, reasonJobRegistryMute, "job list never read - the payer is unknown"
		}
		// An unknown job means refusal: losing a legitimate write is repairable, accepting an
		// illegitimate one is not. The refusal states what the read announced.
		why := fmt.Sprintf("job %s absent", pyRepr(jobID, 40))
		if jobs.listTruncated() {
			why += " - the list read announced an unread continuation (next_key): the consumer did not paginate"
		} else {
			why += " from the list read, which was complete (no continuation announced)"
		}
		return "", state, reasonUnknownJob, why
	}
	return client, state, "", ""
}

// writeVerdict is what the relay asks for: the four stages over one signed write. The pieces are
// injected so the composition is testable on its own, with real keys and real signatures.
type writeVerdict func(kind, key string, body []byte, minerID string, height uint64,
	pub, sig []byte, registry MinerRegistry, jobs JobRegistry, head *uint64,
	kitFloor int64, requireFreshRegistry bool) writeResult

// verifyWrite is that verdict. The signature verifier comes from the headers of the request (the
// account and sequence it carries enter the rebuilt document). kitFloor of 0 means the floor is
// dormant. Binary admission requires a fresh registry. Ordinary deposits can use the last known
// registration while the chain is halted to preserve audit evidence. A registry never read is refused either way:
// nothing can be attributed to anyone, and accepting then would mean running a relay without
// attribution that nothing distinguishes from a healthy one. The pre guard, when given, stands
// between attribution and the replay stage: it is where a signed request meets the checks of its
// price, before any digest is recorded.
func (s *relay) verifyWrite(kind, key string, body []byte, minerID string, height uint64,
	pub, sig []byte, verifySig func(pub, message, sigb []byte) bool,
	registry MinerRegistry, jobs JobRegistry, head *uint64,
	kitFloor int64, requireFreshRegistry bool, pre replayGuard) writeResult {

	// (1) shape, before any cryptography.
	if len(pub) != 33 {
		return writeResult{reason: reasonMalformed,
			detail: fmt.Sprintf("pubkey of %d bytes, 33 expected", len(pub))}
	}
	if len(sig) == 0 {
		return writeResult{reason: reasonMalformed, detail: "empty signature"}
	}
	message, digest, err := messageDigest(kind, key, body, minerID, height)
	if err != nil {
		return writeResult{reason: reasonMalformed, detail: fmt.Sprintf("canonical message impossible: %v", err)}
	}

	// (2) signature: nothing is believed before it.
	if !verifySig(pub, message, sig) {
		return writeResult{reason: reasonInvalidSignature, detail: "signature does not cover this message"}
	}

	// (2bis) sealing: the height read back from the signed bytes, and from here on only that value
	// is used. A height read from unauthenticated bytes is no better than one from the caller.
	sealed, err := sealHeight(message)
	if err != nil {
		return writeResult{reason: reasonUnreadableHeight,
			detail: fmt.Sprintf("height not readable back from the signed message: %v", err)}
	}
	res := writeResult{height: uint64(sealed), hasHeight: true}

	// (3) attribution: does the key sign for the authority this kind requires? One branch decides
	// who had to sign, and everything after it is shared, so no stage can go missing on one path.
	role := roleOfKind(kind)
	var expected string
	var regState RegState
	if role == roleClient {
		var why, detail string
		expected, regState, why, detail = clientAuthority(jobs, key, minerID)
		res.client = expected
		if why != "" {
			res.reason, res.detail, res.role = why, detail, role
			res.regimeRegistry, res.hasRegime = regState, regState != ""
			return res
		}
	} else {
		var why, detail string
		expected, regState, why, detail = operatorAuthority(registry, minerID)
		res.operator = expected
		if why != "" {
			res.reason, res.detail, res.role = why, detail, role
			res.regimeRegistry, res.hasRegime = regState, regState != ""
			return res
		}
	}
	res.role = role
	res.regimeRegistry, res.hasRegime = regState, true
	if requireFreshRegistry && regState != Fees {
		res.reason = reasonRegistryMute
		res.detail = "registry not fresh while freshness is required by configuration"
		return res
	}

	hrp := hrpOf(expected)
	calc, err := addressFromPubkey(pub, hrp)
	if err != nil {
		res.reason = reasonMalformed
		res.detail = fmt.Sprintf("address derivation impossible: %v", err)
		return res
	}
	if calc != expected {
		// The signature was valid; the binding refuses. A signature proves possession of a key, so
		// the reason names which binding failed: a foreign key and a foreign client do not call for
		// the same investigation.
		res.reason = reasonForeignKey
		if role == roleClient {
			res.reason = reasonForeignClient
		}
		res.detail = fmt.Sprintf("valid signature but address != %s", role)
		return res
	}

	// (3bis) the kit floor, once armed: read from the signed body, after the signature and the
	// attribution, before the replay guard. A body that declares nothing is refused by name: once
	// the floor is armed, silence is the signature of a kit older than the field.
	if kitFloor != 0 && role == roleOperator {
		declared, ok := declaredKitVersion(body)
		if !ok {
			res.reason = reasonStaleKit
			res.detail = fmt.Sprintf("the signed body declares no %s; the floor is %d: update the kit", kitVersionField, kitFloor)
			return res
		}
		if declared < kitFloor {
			res.reason = reasonStaleKit
			res.detail = fmt.Sprintf("%s %d is below the floor %d: update the kit", kitVersionField, declared, kitFloor)
			return res
		}
	}

	// (4) the replay guard last: it writes, so it never runs on an unauthenticated entry, and the
	// high-water anchors on the sealed height, the value the signature covers. With a pre guard the
	// price of a signed request is read just before the replay stage, so a refused deposit leaves
	// its digest unrecorded and can be sent again unchanged.
	v := pre.verify(pub, sealed, digest, head)
	if !v.accepted {
		res.reason, res.detail, res.replayRegime = v.reason, v.detail, v.regime
		return res
	}
	res.accepted = true
	res.digest = digest
	res.replayRegime, res.detail = v.regime, v.detail
	return res
}
