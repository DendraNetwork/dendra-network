package reveal

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"testing"
)

// The vectors are what the Python reference computes for the same inputs (reveal_marker.py::merkle_root,
// json.dumps, reveal_helpers.py::recheck_delay), printed by the bench author on 2026-11-08.
func TestMerkleRootMatchesPython(t *testing.T) {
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

func TestPythonJSON(t *testing.T) {
	got := string(pythonJSON([][2]string{{"prompt", "caf\u00e9 \"q\"\n\U0001f30d\x7f\x01"}, {"answer", "a\\b"}, {"psalt", "ab"}}))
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
