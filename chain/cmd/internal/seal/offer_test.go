package seal

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
)

const offerJob = "job1797902728781x516ff8af"

var searchOffers = []Offer{OfferSearch, OfferSearchAny}

// request seals a prompt for a fresh miner with an offer, and gives back what the requester keeps.
func request(t *testing.T, offer Offer) (key, promptNonce []byte) {
	t.Helper()
	miner, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sub, key, err := PromptOffering(offerJob, miner.PublicKey().Bytes(), "a question", false, offer)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Open(offerJob, minerSession(t, miner, sub.ClientEphPK, offerJob), sub.SealedPrompt); err != nil || got != "a question" {
		t.Fatalf("offer %d: the miner reads %q, %v", offer, got, err)
	}
	return key, sub.SealedPrompt.Nonce
}

func sealAnswer(t *testing.T, key []byte, text string, aad []byte) Sealed {
	t.Helper()
	aead, err := AESGCM(key)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	return Sealed{Nonce: nonce, CT: aead.Seal(nil, nonce, []byte(text), aad)}
}

// The hashes come from the code before the envelope: a request that asks for nothing new leaves as it did, byte for byte.
func TestARequestWithoutASearchIsUnchanged(t *testing.T) {
	for _, c := range []struct {
		prompt string
		pad    bool
		want   string
	}{
		{"", false, "e0bf2cf4dba5736ebf20cab344f16ff93df4fd2001087f12707c921a4c1a0aa3"},
		{"a question", false, "88a37f7d10fdc5ea221faa7bb200aeeecadd8e4d1354f3fdf2ac6c413da45328"},
		{"a question", true, "92f572b9ee9a7c55b618781e2c77f0575a09ad0e2f60a25adbb54cd1c5404e06"},
	} {
		miner, eph, _ := fixedKeys(t, 1)
		sub, key, err := sealWith(offerJob, miner.PublicKey().Bytes(), eph, nil, c.prompt, c.pad, OfferText)
		if err != nil {
			t.Fatal(err)
		}
		all := append(append(append(bytes.Clone(sub.ClientEphPK), sub.SealedPrompt.Nonce...), sub.SealedPrompt.CT...), key...)
		if sum := sha256.Sum256(all); hex.EncodeToString(sum[:]) != c.want {
			t.Errorf("%q, pad %t: other bytes: %x", c.prompt, c.pad, sum)
		}
		for name, want := range map[string]string{
			string(sub.SealedPrompt.Nonce):  "48a41783305ef4126521c2a6b61ee88b0304182e192735a9006704c3525b2d51",
			string(make([]byte, nonceSize)): "ed21652ebc366b058b0517470a6f4b9a0f4955dabcf696f97e305baee46b1517",
		} {
			if sum := sha256.Sum256(AnswerAAD(offerJob, key, []byte(name))); hex.EncodeToString(sum[:]) != want {
				t.Errorf("nonce %x: the answer has another domain: %x", name, sum)
			}
		}
	}
}

func TestTheUsualRequestsOfferTextOnly(t *testing.T) {
	miner, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for name, ask := range map[string]func() (*Submission, []byte, error){
		"Prompt": func() (*Submission, []byte, error) { return Prompt(offerJob, miner.PublicKey().Bytes(), "q") },
		"PromptPadded": func() (*Submission, []byte, error) {
			return PromptPadded(offerJob, miner.PublicKey().Bytes(), "q", true)
		},
	} {
		sub, key, err := ask()
		if err != nil {
			t.Fatal(err)
		}
		if got := OfferOf(key, sub.SealedPrompt.Nonce); got != OfferText {
			t.Errorf("%s offers %d", name, got)
		}
	}
}

func TestOfferOfReadsTheOfferOfThisKeyOnly(t *testing.T) {
	for _, offer := range []Offer{OfferText, OfferSearch, OfferSearchAny} {
		key, nonce := request(t, offer)
		if got := OfferOf(key, nonce); got != offer {
			t.Errorf("offer %d is read as %d", offer, got)
		}
		changed := bytes.Clone(nonce)
		changed[11] ^= 1
		for name, got := range map[string]Offer{
			"other key":     OfferOf(bytes.Repeat([]byte{9}, 32), nonce),
			"changed nonce": OfferOf(key, changed),
			"cut nonce":     OfferOf(key, nonce[:11]),
			"no nonce":      OfferOf(key, nil),
			"random nonce":  OfferOf(key, make([]byte, nonceSize)),
		} {
			if got != OfferNone {
				t.Errorf("offer %d, %s: read as %d", offer, name, got)
			}
		}
	}
	if OfferNone.Envelope() || OfferText.Envelope() || !OfferSearch.Envelope() || !OfferSearchAny.Envelope() {
		t.Error("only the two search offers ask for an envelope")
	}
}

func TestAnOfferThatDoesNotExistIsRefused(t *testing.T) {
	miner, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, offer := range []Offer{OfferNone, OfferSearchAny + 1} {
		if _, _, err := PromptOffering(offerJob, miner.PublicKey().Bytes(), "q", false, offer); err == nil {
			t.Errorf("offer %d was sealed", offer)
		}
	}
}

// A miner that knows no search offer takes it for a random nonce and answers in the domain of the job.
func TestAnOlderMinerAnswersASearchOfferAsText(t *testing.T) {
	for _, offer := range searchOffers {
		key, nonce := request(t, offer)
		if aad := AnswerAAD(offerJob, key, nonce); string(aad) != offerJob {
			t.Errorf("offer %d: the domain of a text answer is %q", offer, aad)
		}
		text, form, err := OpenAnswerForm(offerJob, key, nonce, sealAnswer(t, key, "from memory", []byte(offerJob)))
		if err != nil || form != FormText || text != "from memory" {
			t.Errorf("offer %d: %q, form %d, %v", offer, text, form, err)
		}
	}
}

func TestAnEnvelopeOpensInItsOwnDomainOnly(t *testing.T) {
	for _, offer := range searchOffers {
		key, nonce := request(t, offer)
		aad, err := EnvelopeAAD(offerJob, key, nonce)
		if err != nil {
			t.Fatal(err)
		}
		if want := "dendra/answer/v2\x00" + offerJob + string(nonce); string(aad) != want {
			t.Fatalf("domain %q, want %q", aad, want)
		}
		answer := sealAnswer(t, key, "an envelope", aad)
		if text, form, err := OpenAnswerForm(offerJob, key, nonce, answer); err != nil || form != FormEnvelope || text != "an envelope" {
			t.Fatalf("%q, form %d, %v", text, form, err)
		}
		// Shown as text, an envelope would put its own writing on the page.
		if text, err := OpenAnswer(offerJob, key, nonce, answer); !errors.Is(err, ErrEnvelope) || text != "" {
			t.Errorf("OpenAnswer gave an envelope as text: %q, %v", text, err)
		}
		// The same words sealed as text stay text, whatever they look like.
		if _, form, err := OpenAnswerForm(offerJob, key, nonce, sealAnswer(t, key, "an envelope", []byte(offerJob))); err != nil || form != FormText {
			t.Errorf("form %d, %v", form, err)
		}
		for i := range answer.CT {
			changed := Sealed{Nonce: answer.Nonce, CT: bytes.Clone(answer.CT)}
			changed.CT[i] ^= 1
			if text, form, err := OpenAnswerForm(offerJob, key, nonce, changed); err == nil || form != 0 || text != "" {
				t.Fatalf("byte %d changed, and it opened as %q, form %d", i, text, form)
			}
		}
		if _, _, err := OpenAnswerForm("job1797902728781x516ff8b0", key, nonce, answer); err == nil {
			t.Error("the envelope of one job opened for another")
		}
	}
}

func TestAnEnvelopeNobodyOfferedDoesNotOpen(t *testing.T) {
	key, nonce := request(t, OfferText)
	if aad, err := EnvelopeAAD(offerJob, key, nonce); !errors.Is(err, ErrNotOffered) || aad != nil {
		t.Errorf("a domain without an offer: %q, %v", aad, err)
	}
	forged := sealAnswer(t, key, "an envelope", append([]byte("dendra/answer/v2\x00"+offerJob), nonce...))
	if text, form, err := OpenAnswerForm(offerJob, key, nonce, forged); !errors.Is(err, ErrNotOffered) || form != 0 || text != "" {
		t.Errorf("%q, form %d, %v", text, form, err)
	}
	if text, err := OpenAnswer(offerJob, key, nonce, forged); err == nil || text != "" {
		t.Errorf("%q, %v", text, err)
	}
}

// The reveal worker has the cipher and not the offer: it is told which form it opened.
func TestOpenAnswerBytesSaysWhichFormOpened(t *testing.T) {
	key, nonce := request(t, OfferSearch)
	aead, err := AESGCM(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		aad  []byte
		want Form
	}{
		{"text of an older miner", []byte(offerJob), FormText},
		{"text in its own domain", append([]byte("dendra/answer/v1\x00"+offerJob), nonce...), FormText},
		{"envelope", append([]byte("dendra/answer/v2\x00"+offerJob), nonce...), FormEnvelope},
		{"unknown domain", append([]byte("dendra/answer/v3\x00"+offerJob), nonce...), 0},
	} {
		got, form, err := OpenAnswerBytes(aead, offerJob, nonce, sealAnswer(t, key, "words", c.aad))
		if form != c.want || (err == nil) != (c.want != 0) || (err == nil && string(got) != "words") {
			t.Errorf("%s: %q, form %d, %v", c.name, got, form, err)
		}
	}
}
