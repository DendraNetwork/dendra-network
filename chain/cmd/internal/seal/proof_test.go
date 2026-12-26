package seal

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

const proofSalt = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// The bytes on the wire, written once by another program with another library.
func TestTheProofOnTheWire(t *testing.T) {
	for _, c := range []struct {
		job                    string
		key, promptNonce, seal byte
		salt, ct               string
	}{
		{offerJob, 0x11, 0x21, 0x31, proofSalt, "93e004dfe30ed03a8705f5e6fc9f27a3cda87a3e93a924d335ba1d96d4d8d0a45254c443497fbf02c084945e91fca4943ad58461c917ff3e1e8ecc395dc32f2363381a2a0a9faeae152bd13e0244e2b5"},
		{"j", 0x12, 0x22, 0x32, strings.Repeat("f", 64), "29aa902946674a24e1bed5aceba147b5a16bcdb3a86313dc84f5c5df2f30522f92ff4185c62673aba64902ea3c225513ee152dea0942a44bceb97713d129b32debf4685666061b38dae22a24ff33ba1b"},
		{"d\u00e9p\u00f4t-7", 0x13, 0x23, 0x33, strings.Repeat("0", 64), "ee1994655af293920d99a2bf9ac67e3dd69c8f4486d1f56fd19bf4a0c8bdd8319d6d65ec51b2954a486bf6a9f77afa42b17348ab5f9ac63561d33cdbe7d79fdc8125e740adfb20c1b68c72342f127b76"},
	} {
		key, promptNonce, nonce := bytes.Repeat([]byte{c.key}, 32), bytes.Repeat([]byte{c.promptNonce}, 12), bytes.Repeat([]byte{c.seal}, 12)
		sealed, err := sealProof(c.job, key, promptNonce, nonce, c.salt)
		if err != nil || hex.EncodeToString(sealed.CT) != c.ct {
			t.Errorf("%s: sealed %x, %v", c.job, sealed.CT, err)
		}
		ct, _ := hex.DecodeString(c.ct)
		if got, err := OpenProof(c.job, key, promptNonce, Sealed{Nonce: nonce, CT: ct}); err != nil || got != c.salt {
			t.Errorf("%s: opened %q, %v", c.job, got, err)
		}
	}
}

func TestAProofOpensForItsOwnAnswerOnly(t *testing.T) {
	key, promptNonce := request(t, OfferText)
	otherKey, otherNonce := request(t, OfferText)
	proof, err := SealProof(offerJob, key, promptNonce, proofSalt)
	if err != nil {
		t.Fatal(err)
	}
	again, err := SealProof(offerJob, key, promptNonce, proofSalt)
	if err != nil || bytes.Equal(proof.Nonce, again.Nonce) {
		t.Fatalf("two proofs share the nonce %x, %v", proof.Nonce, err)
	}
	if got, err := OpenProof(offerJob, key, promptNonce, proof); err != nil || got != proofSalt {
		t.Fatalf("the reader opens %q, %v", got, err)
	}
	cut := func(s Sealed, n int) Sealed { return Sealed{Nonce: s.Nonce, CT: s.CT[:len(s.CT)-n]} }
	changed := Sealed{Nonce: proof.Nonce, CT: append([]byte{proof.CT[0] ^ 1}, proof.CT[1:]...)}
	for name, c := range map[string]struct {
		job              string
		key, promptNonce []byte
		proof            Sealed
	}{
		"another job":              {offerJob + "0", key, promptNonce, proof},
		"another key":              {offerJob, otherKey, promptNonce, proof},
		"another question":         {offerJob, key, otherNonce, proof},
		"another nonce":            {offerJob, key, promptNonce, Sealed{Nonce: again.Nonce, CT: proof.CT}},
		"a changed byte":           {offerJob, key, promptNonce, changed},
		"a byte less":              {offerJob, key, promptNonce, cut(proof, 1)},
		"a byte more":              {offerJob, key, promptNonce, Sealed{Nonce: proof.Nonce, CT: append(bytes.Clone(proof.CT), 0)}},
		"a short nonce":            {offerJob, key, promptNonce, Sealed{Nonce: proof.Nonce[:11], CT: proof.CT}},
		"no nonce":                 {offerJob, key, promptNonce, Sealed{CT: proof.CT}},
		"nothing":                  {offerJob, key, promptNonce, Sealed{}},
		"no nonce of the question": {offerJob, key, nil, proof},
		"a short key":              {offerJob, key[:5], promptNonce, proof},
	} {
		if got, err := OpenProof(c.job, c.key, c.promptNonce, c.proof); err == nil || got != "" {
			t.Errorf("%s: opened %q, %v", name, got, err)
		}
	}
}

// Only a salt goes in, and only a salt comes out: a miner cannot send the reader anything else under this name.
func TestOnlyASaltIsAProof(t *testing.T) {
	key, promptNonce := request(t, OfferText)
	for _, salt := range []string{"", "12", proofSalt[:63], proofSalt + "0", strings.ToUpper(proofSalt), "g" + proofSalt[1:], strings.Repeat("\x00", 64), strings.Repeat("\u00e9", 32)} {
		if _, err := SealProof(offerJob, key, promptNonce, salt); err == nil {
			t.Errorf("%q was sealed", salt)
		}
		if got, err := OpenProof(offerJob, key, promptNonce, sealAnswer(t, key, salt, proofAAD(offerJob, promptNonce))); err == nil {
			t.Errorf("%q was opened as %q", salt, got)
		}
	}
}

// The answer and its proof have the same key: each opens in its own place only, even when the text is a salt.
func TestAnAnswerIsNoProofAndAProofIsNoAnswer(t *testing.T) {
	for _, offer := range []Offer{OfferText, OfferSearch, OfferSearchAny} {
		key, promptNonce := request(t, offer)
		aead, err := AESGCM(key)
		if err != nil {
			t.Fatal(err)
		}
		proof, err := SealProof(offerJob, key, promptNonce, proofSalt)
		if err != nil {
			t.Fatal(err)
		}
		if got, _, err := OpenAnswerForm(offerJob, key, promptNonce, proof); err == nil {
			t.Errorf("offer %d: the proof was read as the answer %q", offer, got)
		}
		if got, _, err := OpenAnswerBytes(aead, offerJob, promptNonce, proof); err == nil {
			t.Errorf("offer %d: the proof was read as the bytes %q", offer, got)
		}
		if got, err := Open(offerJob, key, proof); err == nil {
			t.Errorf("offer %d: the proof was read as the prompt %q", offer, got)
		}
		for name, aad := range map[string][]byte{"text": AnswerAAD(offerJob, key, promptNonce), "envelope": answerAADv2(offerJob, promptNonce),
			"an older miner": []byte(offerJob), "text of the first form": answerAADv1(offerJob, promptNonce)} {
			if got, err := OpenProof(offerJob, key, promptNonce, sealAnswer(t, key, proofSalt, aad)); err == nil {
				t.Errorf("offer %d, %s: the answer was read as the proof %q", offer, name, got)
			}
		}
	}
}

// Each part of the domain says its length, so that no two questions share it.
func TestTheDomainOfAProofIsNotAmbiguous(t *testing.T) {
	if bytes.Equal(proofAAD("job1", []byte("2abc")), proofAAD("job12", []byte("abc"))) {
		t.Fatal("two questions share the domain of their proofs")
	}
}

// The field comes from a stranger. Whatever it holds, the result beside it is read, and only the exact form gives a proof.
func TestTheFieldOfAProof(t *testing.T) {
	key, promptNonce := request(t, OfferText)
	proof, err := SealProof(offerJob, key, promptNonce, proofSalt)
	if err != nil {
		t.Fatal(err)
	}
	written, err := json.Marshal(proof.Field())
	if err != nil {
		t.Fatal(err)
	}
	good := string(written)
	n, ct := hex.EncodeToString(proof.Nonce), hex.EncodeToString(proof.CT)
	if want := `{"ct":"` + ct + `","nonce":"` + n + `"}`; good != want {
		t.Fatalf("the field is %s, want %s", good, want)
	}
	read := func(body string) (string, error) {
		t.Helper()
		var doc struct {
			CT    string     `json:"ct"`
			Proof ProofField `json:"proof"`
		}
		if err := json.Unmarshal([]byte(body), &doc); err != nil || doc.CT != "answer" {
			t.Fatalf("the answer beside the proof is lost: %q, %v, in %.200s", doc.CT, err, body)
		}
		salt, err := doc.Proof.Open(offerJob, key, promptNonce)
		return salt, err
	}
	for _, field := range []string{good, `{"nonce":"` + n + `","ct":"` + ct + `"}`, " { \"nonce\" : \"" + n + "\",\n\"ct\":\"" + ct + "\" } "} {
		if salt, err := read(`{"ct":"answer","proof":` + field + `}`); err != nil || salt != proofSalt {
			t.Errorf("%s: %q, %v", field, salt, err)
		}
	}
	if salt, err := read(`{"ct":"answer"}`); !errors.Is(err, ErrNoProof) || salt != "" {
		t.Errorf("no field: %q, %v", salt, err)
	}
	for name, fields := range map[string]string{
		"null":            `"proof":null`,
		"a text":          `"proof":"` + ct + `"`,
		"a number":        `"proof":7`,
		"a list":          `"proof":[` + good + `]`,
		"empty":           `"proof":{}`,
		"no nonce":        `"proof":{"ct":"` + ct + `"}`,
		"no ct":           `"proof":{"nonce":"` + n + `"}`,
		"a number inside": `"proof":{"nonce":12,"ct":"` + ct + `"}`,
		"a null inside":   `"proof":{"nonce":null,"ct":"` + ct + `"}`,
		"a list inside":   `"proof":{"nonce":["` + n + `"],"ct":"` + ct + `"}`,
		"a doubled part":  `"proof":{"nonce":"` + n + `","nonce":"` + n + `","ct":"` + ct + `"}`,
		"another part":    `"proof":{"nonce":"` + n + `","ct":"` + ct + `","salt":"ab"}`,
		"another case":    `"proof":{"Nonce":"` + n + `","ct":"` + ct + `"}`,
		"no hexadecimal":  `"proof":{"nonce":"` + n + `","ct":"z` + ct[1:] + `"}`,
		"a digit less":    `"proof":{"nonce":"` + n + `","ct":"` + ct[1:] + `"}`,
		"cut":             `"proof":{"nonce":"` + n + `","ct":"` + ct[2:] + `"}`,
		"too long":        `"proof":{"nonce":"` + n + `","ct":"` + strings.Repeat(ct, 500) + `"}`,
		"doubled":         `"proof":` + good + `,"proof":` + good,
		"null, then good": `"proof":null,"proof":` + good,
		"good, then null": `"proof":` + good + `,"proof":null`,
	} {
		for _, body := range []string{`{"ct":"answer",` + fields + `}`, `{` + fields + `,"ct":"answer"}`} {
			if salt, err := read(body); !errors.Is(err, ErrProof) || salt != "" {
				t.Errorf("%s: %q, %v", name, salt, err)
			}
		}
	}
	for _, err := range []error{ErrProof, ErrNoProof} {
		if strings.Contains(err.Error(), proofSalt) {
			t.Errorf("%v tells the salt", err)
		}
	}
}

// The public vectors of the chain, which x/jobs/types/answer_hash_test.go reads too.
func TestTheHashOfAnAnswerIsTheOneOfTheChain(t *testing.T) {
	raw, err := os.ReadFile("../../../x/jobs/types/testdata/answer_hash_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Vectors []struct {
			Name    string
			Job     string `json:"job_id"`
			Miner   string `json:"miner_id"`
			Weights string `json:"weights_hash"`
			Salt    string
			Answer  string `json:"answer_hex"`
			Hash    string `json:"answer_hash"`
		}
	}
	if err := json.Unmarshal(raw, &file); err != nil || len(file.Vectors) < 10 {
		t.Fatalf("%d vectors, %v", len(file.Vectors), err)
	}
	for _, v := range file.Vectors {
		answer, err := hex.DecodeString(v.Answer)
		if err != nil {
			t.Fatal(err)
		}
		if got := AnswerHash(v.Job, v.Miner, v.Weights, v.Salt, answer); got != v.Hash || !IsAnswerHash(got) {
			t.Errorf("%s: %s, want %s", v.Name, got, v.Hash)
		}
	}
	for _, s := range []string{"", proofSalt[1:], strings.ToUpper(proofSalt), "NOT-A-HASH"} {
		if IsAnswerHash(s) {
			t.Errorf("%q is taken for the hash of an answer", s)
		}
	}
}
