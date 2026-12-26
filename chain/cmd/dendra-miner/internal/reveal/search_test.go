package reveal

import (
	"crypto/ecdh"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// Each juror of an envelope is handed the key of its job, which opens the request and shows the offer. For any other answer
// the reveal stays byte for byte what it was.
func TestOnlyTheRevealOfAnEnvelopeHasTheKeyOfItsJob(t *testing.T) {
	const job, juror = "job1", "dm1jurora"
	jurors := []string{juror, "dm1jurorb", "dm1jurorc"}
	envelope, err := websearch.WriteEnvelope(websearch.Envelope{Answer: "Reopened \u201cat last\u201d \U0001f389,\n\ton 21 December [1].", Status: websearch.StatusSearched,
		Rounds: []websearch.Round{{Query: "phare d'Arlen \u00e0 No\u00ebl", At: time.Date(2026, 12, 22, 9, 5, 7, 0, time.UTC), Outcome: websearch.OutcomeFound,
			Results: []websearch.Result{{Number: 1, Address: "https://example.org/a", Text: "One line.\nAnother \\ line."}}}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		offer seal.Offer
		aad   func(key, nonce []byte) []byte
		has   bool
	}{
		{"envelope", seal.OfferSearch, func(key, nonce []byte) []byte { aad, _ := seal.EnvelopeAAD(job, key, nonce); return aad }, true},
		{"envelope, any search", seal.OfferSearchAny, func(key, nonce []byte) []byte { aad, _ := seal.EnvelopeAAD(job, key, nonce); return aad }, true},
		{"text", seal.OfferSearch, func(key, nonce []byte) []byte { return seal.AnswerAAD(job, key, nonce) }, false},
		{"text, no offer", seal.OfferText, func(key, nonce []byte) []byte { return seal.AnswerAAD(job, key, nonce) }, false},
		{"text of an old miner", seal.OfferSearch, func(_, _ []byte) []byte { return []byte(job) }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, []string{job}, jurors, 100, sealedParams(10, 2))
			primary, err := ecdh.X25519().NewPrivateKey(r.sk)
			if err != nil {
				t.Fatal(err)
			}
			sub, key, err := seal.PromptOffering(job, primary.PublicKey().Bytes(), prompt(job), false, c.offer)
			if err != nil {
				t.Fatal(err)
			}
			a, err := gcm(key)
			if err != nil {
				t.Fatal(err)
			}
			p := sub.SealedPrompt
			mailbox := job + "__" + primaryID
			r.relay.get["req/"+mailbox] = wire.Object{"client_eph_pk": hex.EncodeToString(sub.ClientEphPK),
				"nonce": hex.EncodeToString(p.Nonce), "ct": hex.EncodeToString(p.CT)}
			text := answer(job)
			if c.has {
				text = string(envelope)
			}
			n := []byte("answer-nonce")
			r.relay.get["res/"+mailbox] = wire.Object{"nonce": hex.EncodeToString(n),
				"ct": hex.EncodeToString(a.Seal(nil, n, []byte(text), c.aad(key, p.Nonce)))}
			r.worker("").Pass(t0)
			got := r.opened(job, juror)
			for _, other := range jurors {
				if !maps.Equal(r.opened(job, other), got) {
					t.Errorf("%s and %s were not given the same reveal", juror, other)
				}
			}
			if got["prompt"] != prompt(job) || got["answer"] != text || got["psalt"] != PromptSalt(r.sk, job) {
				t.Fatalf("revealed %q", got)
			}
			fields := slices.Sorted(maps.Keys(got))
			if !c.has {
				if !slices.Equal(fields, []string{"answer", "prompt", "psalt"}) {
					t.Fatalf("fields %v", fields)
				}
				if want := `{"prompt": "Question of job1 caf\u00e9", "answer": "Answer of job1", "psalt": "` + PromptSalt(r.sk, job) + `"}`; r.plain(job, juror) != want {
					t.Errorf("the reveal of a text changed:\n%s\n%s", r.plain(job, juror), want)
				}
				return
			}
			if got[SessionField] != hex.EncodeToString(key) || len(fields) != 4 {
				t.Fatalf("fields %v, key %q", fields, got[SessionField])
			}
			// The juror's side of it, with nothing but the reveal and the request.
			asked, err := seal.Open(job, key, p)
			if err != nil || asked != got["prompt"] || seal.OfferOf(key, p.Nonce) != c.offer {
				t.Errorf("the key opens %q, %v", asked, err)
			}
		})
	}
}

// A result that does not open under the request gives no key: the reveal of that job fails before, and says why.
func TestAResultThatDoesNotOpenGivesNoKey(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 100, sealedParams(10, 2))
	key := "job1__" + primaryID
	req, res := r.relay.get["req/"+key], r.relay.get["res/"+key]
	for name, res := range map[string]wire.Object{"none": nil, "the request": req, "a foreign one": {"nonce": res["nonce"], "ct": "00"}} {
		if got := envelopeKey(req, res, r.sk, wire.Text(req["client_eph_pk"]), "job1"); got != "" {
			t.Errorf("%s: %s", name, got)
		}
	}
	if envelopeKey(req, res, r.sk, "not a key", "job1") != "" {
		t.Error("a key without the client's")
	}
}

// plain is the text of a deposit before it is parsed.
func (r *rig) plain(job, juror string) string {
	r.t.Helper()
	var env map[string]string
	if err := json.Unmarshal(r.relay.storedAt(revealKey(job, juror)), &env); err != nil {
		r.t.Fatal(err)
	}
	part := func(name string) []byte { b, _ := hex.DecodeString(env[name]); return b }
	k, err := SessionKey(r.jurors[juror].Bytes(), part("client_eph_pk"), Info)
	if err != nil {
		r.t.Fatal(err)
	}
	a, _ := gcm(k)
	pt, err := a.Open(nil, part("nonce"), part("ct"), nil)
	if err != nil {
		r.t.Fatal(err)
	}
	return string(pt)
}
