package reveal

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/jobwalk"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

func TestMerkleRootOfDistinctJobsAndEmptyEpoch(t *testing.T) {
	if got := MerkleRoot([]string{"job-c", "job-a", "job-b", "job-a"}); got != "cf52c7bd963bb6e1af95fa42f70b3117202c6a51a2f813fe554a8c01ea36dd19" {
		t.Fatal("three leaves:", got)
	}
	if got := MerkleRoot([]string{"job-a"}); got != "29b2fbb1ab54824e89f989ae88c6f5ab404eb89931f2698546c8f499eff57ab4" {
		t.Fatal("one leaf:", got)
	}
	if MerkleRoot(nil) != "" {
		t.Fatal("an empty epoch has a root")
	}
}

func TestRevealJSONKeepsFieldOrderAndASCIIEscapes(t *testing.T) {
	got := string(revealPlaintext("caf\u00e9 \"q\"\n\U0001f30d\x7f\x01", "a\\b", "ab", ""))
	want := `{"prompt": "caf\u00e9 \"q\"\n\ud83c\udf0d\u007f\u0001", "answer": "a\\b", "psalt": "ab"}`
	if got != want {
		t.Fatalf("%s\n%s", got, want)
	}
}

func TestRecheckDelay(t *testing.T) {
	for i, want := range []float64{4, 8, 32, 60, 60} {
		if got := RecheckDelay([]int{0, 1, 3, 4, 40}[i], 4); got != want {
			t.Fatal(i, got)
		}
	}
	if RecheckDelay(0, 0) != 0.5 {
		t.Fatal("poll floor")
	}
}

func TestDecide(t *testing.T) {
	read := Jury{State: JuryRead, Members: []string{"me", "a"}}
	if p := Decide(read, nil, "me"); p.Action != Seal || len(p.Members) != 1 || p.Members[0] != "a" {
		t.Fatal(p)
	}
	if p := Decide(Jury{State: JuryRead, Members: []string{"me"}}, nil, "me"); p.Action != NoRevealEmptyJury {
		t.Fatal(p)
	}
	absent := Jury{State: JuryAbsent}
	redo := Jury{State: JuryRead, Members: []string{"a"}}
	if p := Decide(absent, &redo, "me"); p.Action != NoRevealHumanDispute || len(p.Members) != 0 {
		t.Fatal("a re-adjudication jury was sealed to", p)
	}
	if p := Decide(absent, &absent, "me"); p.Action != WaitNoJury {
		t.Fatal(p)
	}
	if p := Decide(absent, nil, "me"); p.Action != WaitUnreadable {
		t.Fatal(p)
	}
	if p := Decide(Jury{State: JuryUnknown}, nil, "me"); p.Action != WaitUnreadable {
		t.Fatal(p)
	}
}

func TestSealOpensForTheJurorOnly(t *testing.T) {
	juror, _ := ecdh.X25519().GenerateKey(rand.Reader)
	other, _ := ecdh.X25519().GenerateKey(rand.Reader)
	env, err := SealTo(hex.EncodeToString(juror.PublicKey().Bytes()), []byte(`{"prompt": "p"}`))
	if err != nil {
		t.Fatal(err)
	}
	eph, _ := hex.DecodeString(env["client_eph_pk"].(string))
	for _, c := range []struct {
		sk []byte
		ok bool
	}{{juror.Bytes(), true}, {other.Bytes(), false}} {
		k, err := SessionKey(c.sk, eph, Info)
		if err != nil {
			t.Fatal(err)
		}
		a, _ := gcm(k)
		nonce, _ := hex.DecodeString(env["nonce"].(string))
		ct, _ := hex.DecodeString(env["ct"].(string))
		_, err = a.Open(nil, nonce, ct, nil)
		if (err == nil) != c.ok {
			t.Fatal("opened by", c.ok, err)
		}
	}
	if UsablePub(hex.EncodeToString(make([]byte, 32))) || UsablePub("zz") || !UsablePub(hex.EncodeToString(juror.PublicKey().Bytes())) {
		t.Fatal("usable key rule")
	}
}

func TestRevealOptionalFields(t *testing.T) {
	for _, tc := range []struct{ salt, key, want string }{
		{"", "", `{"prompt": "<&>", "answer": "\b\f"}`},
		{"", "ef", `{"prompt": "<&>", "answer": "\b\f", "session_key": "ef"}`},
		{"ab", "ef", `{"prompt": "<&>", "answer": "\b\f", "psalt": "ab", "session_key": "ef"}`},
	} {
		if got := string(revealPlaintext("<&>", "\b\f", tc.salt, tc.key)); got != tc.want {
			t.Errorf("reveal = %s", got)
		}
	}
}

func TestMalformedJobListIsUnreadable(t *testing.T) {
	shared := jobwalk.NewShared()
	shared.Now = func() time.Time { return time.Unix(100, 0) }
	_, err := shared.Pages("", func() ([]wire.Object, error) {
		return []wire.Object{{"job": false, "Job": []any{}}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ListJobs(&chaincli.Chain{}, shared); err == nil {
		t.Fatal("accepted a boolean job list")
	}
}

func TestJurorRequiresAnchoredKey(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 10, nil)
	const pub = "0900000000000000000000000000000000000000000000000000000000000000"
	r.relay.get["pub/dm1jurora"] = wire.Object{"pub": pub}
	w := r.worker("")
	for _, key := range []string{"", " ", "wrong"} {
		order, keys := w.CommitteePubs([]Miner{{"dm1jurora", key}}, []string{"dm1jurora"})
		if len(order) != 0 || len(keys) != 0 {
			t.Errorf("used a key without an anchor for %q", key)
		}
	}
	order, keys := w.CommitteePubs([]Miner{{"dm1jurora", pub}}, []string{"dm1jurora"})
	if len(order) != 1 || keys["dm1jurora"] != pub {
		t.Fatal("lost the registered key")
	}
}

func TestUnreadableJuryHeight(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 10, nil)
	r.edit(func(w *fakeWorld) { w.Juries["job1"]["anchored_height"] = false })
	if j := ReadJury(r.worker("").Chain, "job1", false); j.State != JuryUnknown {
		t.Errorf("malformed height gave %+v", j)
	}
}

func TestUnreadablePayout(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 10, nil)
	r.edit(func(w *fakeWorld) {
		w.Miners = []map[string]any{{"miner_id": "m", "operator": "a", "payout_address": false}}
	})
	if n := PayeeMiners(r.worker("").Chain, "m"); n != 0 {
		t.Errorf("attributed malformed payout to %d miners", n)
	}
}

func TestJuryNeedsOneBlockHeight(t *testing.T) {
	r := newRig(t, []string{"job1"}, []string{"dm1jurora"}, 10, nil)
	for _, doc := range []map[string]any{
		{"anchored_height": "0", "anchoredHeight": "10"},
		{"anchoredHeight": "18446744073709551615"},
	} {
		r.edit(func(w *fakeWorld) { w.Juries["job1"] = doc })
		if j := ReadJury(r.worker("").Chain, "job1", false); j.State != JuryUnknown {
			t.Errorf("accepted jury height %v", doc)
		}
	}
}

func TestAmbiguousJurorKey(t *testing.T) {
	w := Worker{ID: "self"}
	miners := []Miner{
		{"a", "0900000000000000000000000000000000000000000000000000000000000000"},
		{"a", "0a00000000000000000000000000000000000000000000000000000000000000"},
	}
	if ids, keys := w.CommitteePubs(miners, []string{"a"}); len(ids) != 0 || len(keys) != 0 {
		t.Fatal("selected a key from conflicting registrations")
	}
}
