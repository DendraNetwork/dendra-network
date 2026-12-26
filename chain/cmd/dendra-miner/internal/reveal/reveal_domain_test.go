package reveal

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"strconv"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
)

func TestRevealAnswerDomain(t *testing.T) {
	const job = "reveal-job"
	miner, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sub, key, err := seal.Prompt(job, miner.PublicKey().Bytes(), "question")
	if err != nil {
		t.Fatal(err)
	}
	a, err := gcm(key)
	if err != nil {
		t.Fatal(err)
	}
	eph := hex.EncodeToString(sub.ClientEphPK)
	p := sub.SealedPrompt
	req := requestEnvelope{"nonce": hex.EncodeToString(p.Nonce), "ct": hex.EncodeToString(p.CT), "client_eph_pk": eph}
	for i, tc := range []struct {
		name string
		aad  []byte
	}{
		{"versioned", append([]byte("dendra/answer/v1\x00"+job), p.Nonce...)},
		{"legacy", []byte(job)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := bytes.Repeat([]byte{byte(i + 1)}, a.NonceSize())
			ct := a.Seal(nil, n, []byte("answer"), tc.aad)
			result := wire.Object{"nonce": hex.EncodeToString(n), "ct": hex.EncodeToString(ct)}
			got, err := req.Open(result, miner.Bytes(), eph, job)
			if err != nil || got != "answer" {
				t.Fatalf("reveal opened %q, %v", got, err)
			}
		})
	}
	t.Run("answer_nonce_16", func(t *testing.T) {
		block, err := aes.NewCipher(key)
		if err != nil {
			t.Fatal(err)
		}
		wide, err := cipher.NewGCMWithNonceSize(block, 16)
		if err != nil {
			t.Fatal(err)
		}
		n := bytes.Repeat([]byte{5}, 16)
		answer := seal.Sealed{Nonce: n, CT: wide.Seal(nil, n, []byte("answer16"), []byte(job))}
		if _, err := seal.OpenAnswer(job, key, p.Nonce, answer); err == nil {
			t.Error("the client opened an answer with a 16-byte nonce")
		}
		if _, _, err := seal.OpenAnswerBytes(wide, job, p.Nonce, answer); err == nil {
			t.Error("the answer reader accepted the nonce size of a nonstandard cipher")
		}
		result := wire.Object{"nonce": hex.EncodeToString(n), "ct": hex.EncodeToString(answer.CT)}
		if _, err := req.Open(result, miner.Bytes(), eph, job); err == nil {
			t.Error("the reveal opened an answer with a 16-byte nonce")
		}
	})
	t.Run("prompt_nonce_13", func(t *testing.T) {
		block, err := aes.NewCipher(key)
		if err != nil {
			t.Fatal(err)
		}
		wide, err := cipher.NewGCMWithNonceSize(block, 13)
		if err != nil {
			t.Fatal(err)
		}
		nonce := make([]byte, wide.NonceSize())
		ct := wide.Seal(nil, nonce, []byte("question"), []byte(job))
		request := wire.Object{"nonce": hex.EncodeToString(nonce), "ct": hex.EncodeToString(ct), "client_eph_pk": eph}
		if _, err := openEnvelope(request, miner.Bytes(), eph, job, nil); err == nil || err.Error() != "invalid request nonce" {
			t.Fatalf("expected invalid request nonce, got %v", err)
		}
	})
	for _, size := range []int{0, 13} {
		t.Run("request_nonce_"+strconv.Itoa(size), func(t *testing.T) {
			request := requestEnvelope{"nonce": hex.EncodeToString(make([]byte, size))}
			n := bytes.Repeat([]byte{9}, a.NonceSize())
			ct := a.Seal(nil, n, []byte("answer"), []byte(job))
			result := wire.Object{"nonce": hex.EncodeToString(n), "ct": hex.EncodeToString(ct)}
			if _, err := request.Open(result, miner.Bytes(), eph, job); err == nil || err.Error() != "invalid request nonce" {
				t.Fatalf("expected invalid request nonce, got %v", err)
			}
		})
	}
	t.Run("reflection", func(t *testing.T) {
		if _, err := req.Open(wire.Object(req), miner.Bytes(), eph, job); err == nil {
			t.Fatal("the reveal accepted its prompt as the answer")
		}
	})
}

func TestWorkerRevealsVersionedAnswer(t *testing.T) {
	const job, juror = "job1", "dm1jurora"
	r := newRig(t, []string{job}, []string{juror}, 100, sealedParams(10, 2))
	primary, err := ecdh.X25519().NewPrivateKey(r.sk)
	if err != nil {
		t.Fatal(err)
	}
	sub, key, err := seal.Prompt(job, primary.PublicKey().Bytes(), prompt(job))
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
	n := bytes.Repeat([]byte{7}, a.NonceSize())
	ct := a.Seal(nil, n, []byte(answer(job)), append([]byte("dendra/answer/v1\x00"+job), p.Nonce...))
	r.relay.get["res/"+mailbox] = wire.Object{"nonce": hex.EncodeToString(n), "ct": hex.EncodeToString(ct)}
	r.worker("").Pass(t0)
	r.wantReveal(job, juror)
}
