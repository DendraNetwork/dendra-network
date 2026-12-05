package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
)

// The relay supplies both deadlines. A challenge is single-use, and a relay restart
// drops all challenges and admissions. Only registered miners can allocate entries.
const (
	challengeSeconds = 60
	admissionSeconds = 30 * 60
)

type binaryPolicy struct {
	mode  string
	allow map[string]bool
}

func readBinaryPolicy(env getenv, registry string) (binaryPolicy, error) {
	p := binaryPolicy{mode: orDefault(env("DENDRA_BINARY_ADMISSION"), "observe"), allow: map[string]bool{}}
	if p.mode != "observe" && p.mode != "required" {
		return p, fmt.Errorf("DENDRA_BINARY_ADMISSION must be observe or required")
	}
	if raw := env("DENDRA_BINARY_ALLOW"); raw != "" {
		for _, field := range strings.Split(raw, ",") {
			digest := strings.ToLower(strings.TrimSpace(field))
			b, err := hex.DecodeString(digest)
			if err != nil || len(b) != sha256.Size {
				return p, fmt.Errorf("DENDRA_BINARY_ALLOW expects comma-separated SHA-256 digests of miner executables")
			}
			p.allow[digest] = true
		}
	}
	if p.mode == "required" && (len(p.allow) == 0 || registry == "") {
		return p, fmt.Errorf("required binary admission needs DENDRA_BINARY_ALLOW and DENDRA_RELAY_REGISTRY")
	}
	return p, nil
}

type binarySession struct {
	operator, challenge           string
	challengeUntil, admittedUntil float64
}

type binaryAdmissions struct {
	mu        sync.Mutex
	miners    map[string]binarySession
	nextSweep float64
}

func (s *relay) binaryChallenge(w http.ResponseWriter, mid string) {
	s.refreshRegistry(false)
	operator, state, why, _ := operatorAuthority(s.registry, mid)
	if why == reasonUnknownMiner && s.refreshRegistry(true) {
		operator, state, why, _ = operatorAuthority(s.registry, mid)
	}
	if why != "" || state != Fees {
		s.send(w, http.StatusForbidden, []byte(`{"error":"a current miner registration is required"}`))
		return
	}
	a := &s.admissions
	a.mu.Lock()
	now := s.now()
	if now >= a.nextSweep {
		for id, entry := range a.miners {
			if now >= entry.challengeUntil && now >= entry.admittedUntil {
				delete(a.miners, id)
			}
		}
		a.nextSweep = now + admissionSeconds
	}
	entry := a.miners[mid]
	if entry.operator != operator {
		entry = binarySession{operator: operator}
	}
	if entry.challenge == "" || now >= entry.challengeUntil {
		var nonce [32]byte
		rand.Read(nonce[:])
		entry.challenge = hex.EncodeToString(nonce[:])
		entry.challengeUntil = now + challengeSeconds
		a.miners[mid] = entry
	}
	a.mu.Unlock()
	s.send(w, http.StatusOK, mustJSON(map[string]string{"session": entry.challenge}), "Cache-Control", "no-store")
}

// The admission nonce is the replay guard for this kind. An offline measurement
// signs at height zero even when the same operator has sent reports at later heights.
type binaryProof struct {
	relay *relay
	miner string
	body  []byte
}

func (p binaryProof) verify(pub []byte, _ SealedHeight, _ []byte, _ *uint64) replayVerdict {
	var proof struct {
		Session string
		SHA256  string
	}
	if err := json.Unmarshal(p.body, &proof); err != nil || len(proof.Session) != 64 {
		return replayVerdict{reason: reasonNotAttested, detail: "unreadable executable measurement"}
	}
	s := p.relay
	a := &s.admissions
	a.mu.Lock()
	defer a.mu.Unlock()
	now := s.now()
	entry := a.miners[p.miner]
	if entry.challenge != proof.Session || now >= entry.challengeUntil {
		return replayVerdict{reason: reasonNotAttested, detail: "unknown, expired or consumed session"}
	}
	address, err := addressFromPubkey(pub, hrpOf(entry.operator))
	if err != nil || address != entry.operator {
		return replayVerdict{reason: reasonForeignKey, detail: "the registered operator changed during this session"}
	}
	entry.challenge = ""
	entry.admittedUntil = 0
	if !s.cfg.binary.allow[proof.SHA256] {
		a.miners[p.miner] = entry
		return replayVerdict{reason: reasonNotAttested, detail: fmt.Sprintf("unlisted executable SHA-256 %.64q", proof.SHA256)}
	}
	entry.admittedUntil = now + admissionSeconds
	a.miners[p.miner] = entry
	return replayVerdict{accepted: true, detail: "verified SHA-256 " + proof.SHA256}
}

// binaryAssignment checks a grant on both paths to a job, before the signed
// request consumes its digest or a token-authorized request reaches the store.
func (s *relay) binaryAssignment(mid string) bool {
	a := &s.admissions
	a.mu.Lock()
	entry := a.miners[mid]
	a.mu.Unlock()
	verdict := "missing"
	if entry.admittedUntil != 0 {
		verdict = "expired"
		if s.now() < entry.admittedUntil {
			s.refreshRegistry(false)
			operator, state, _, _ := operatorAuthority(s.registry, mid)
			verdict = "registration changed or unavailable"
			if state == Fees && operator == entry.operator {
				verdict = "verified"
			}
		}
	}
	fmt.Printf("[relay] binary admission mode=%s miner=%.128q assignment=%q\n", s.cfg.binary.mode, mid, verdict)
	return verdict == "verified" || s.cfg.binary.mode != "required"
}
