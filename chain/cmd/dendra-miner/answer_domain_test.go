package main

import (
	"bytes"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
)

func TestAnswerDomain(t *testing.T) {
	const job = "job-A"
	minerKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	m := miner{id: "dm1test", sk: minerKey.Bytes(), engine: engine{Name: "mock", EmbedMode: "hash"}}
	sub, key, err := seal.Prompt(job, minerKey.PublicKey().Bytes(), "a local question")
	if err != nil {
		t.Fatal(err)
	}
	a, err := gcm(key)
	if err != nil {
		t.Fatal(err)
	}
	prompt := sub.SealedPrompt
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("dendra/accept-answer/v1"))
	offer := mac.Sum(nil)[:12]
	data := append([]byte("dendra/answer/v1\x00"+job), offer...)
	serve := func(t *testing.T, p seal.Sealed) seal.Sealed {
		t.Helper()
		req := object{"client_eph_pk": hex.EncodeToString(sub.ClientEphPK), "nonce": hex.EncodeToString(p.Nonce),
			"ct": hex.EncodeToString(p.CT), "max_out": json.Number("1")}
		body, _, _, _, err := m.handle(job, req, "")
		if err != nil {
			t.Fatal(err)
		}
		n, err := hex.DecodeString(text(body["nonce"]))
		if err != nil {
			t.Fatal(err)
		}
		ct, err := hex.DecodeString(text(body["ct"]))
		if err != nil {
			t.Fatal(err)
		}
		return seal.Sealed{Nonce: n, CT: ct}
	}
	t.Run("offer", func(t *testing.T) {
		if !bytes.Equal(prompt.Nonce, offer) {
			t.Fatal("the requester did not advertise the answer domain")
		}
	})
	t.Run("rollback_v105", func(t *testing.T) {
		req := object{"client_eph_pk": hex.EncodeToString(sub.ClientEphPK), "nonce": hex.EncodeToString(prompt.Nonce),
			"ct": hex.EncodeToString(prompt.CT), "max_out": json.Number("1")}
		result, _, _, _, err := m.handle(job, req, "")
		if err != nil {
			t.Fatal(err)
		}
		question, eph, err := v105Open(req, m.sk, "", job)
		if err != nil || question != "a local question" {
			t.Fatalf("v1.0.5 opened prompt %q, %v", question, err)
		}
		want, _, _, err := m.engine.Answer(question, 1, 0)
		if err != nil {
			t.Fatal(err)
		}
		got, _, err := v105Open(result, m.sk, eph, job)
		if err != nil || got != want {
			t.Fatalf("v1.0.5 opened answer %q, %v", got, err)
		}
	})
	t.Run("gateway_pending_v105", func(t *testing.T) {
		answer := serve(t, prompt)
		// v1.0.5 pendingResult retains the job and key. Its openResult uses only the job as AAD.
		got, err := a.Open(nil, answer.Nonce, answer.CT, []byte(job))
		want, _, _, engineErr := m.engine.Answer("a local question", 1, 0)
		if engineErr != nil || err != nil || string(got) != want {
			t.Fatalf("gateway rollback opened %q, want %q (open %v, engine %v)", got, want, err, engineErr)
		}
	})
	t.Run("device_rollback", func(t *testing.T) {
		answer := serve(t, prompt)
		// The pre-v1 device checks for reflection and then calls seal.Open.
		if bytes.Equal(answer.Nonce, prompt.Nonce) {
			t.Fatal("the device received its prompt nonce")
		}
		if _, err := seal.Open(job, key, answer); err != nil {
			t.Fatal("the device could not resume its request", err)
		}
	})
	t.Run("miner", func(t *testing.T) {
		answer := serve(t, prompt)
		_, versionedErr := a.Open(nil, answer.Nonce, answer.CT, data)
		_, legacyErr := a.Open(nil, answer.Nonce, answer.CT, []byte(job))
		if (versionedErr == nil) != writeAnswerV1 || (legacyErr == nil) == writeAnswerV1 {
			t.Fatalf("v1 writes %t: versioned open: %v, legacy open: %v", writeAnswerV1, versionedErr, legacyErr)
		}
		want, _, _, err := m.engine.Answer("a local question", 1, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := seal.OpenAnswer(job, key, prompt.Nonce, answer); err != nil || got != want {
			t.Fatalf("the current reader opened %q, %v", got, err)
		}
	})
	answerNonce := bytes.Repeat([]byte{7}, 12)
	newAnswer := seal.Sealed{Nonce: answerNonce, CT: a.Seal(nil, answerNonce, []byte("answer"), data)}
	t.Run("open", func(t *testing.T) {
		if got, err := seal.OpenAnswer(job, key, offer, newAnswer); err != nil || got != "answer" {
			t.Fatalf("opening the answer returned %q, %v", got, err)
		}
	})
	t.Run("other_job", func(t *testing.T) {
		answer := serve(t, prompt)
		if _, err := seal.OpenAnswer("job-B", key, offer, answer); err == nil {
			t.Fatal("an answer opened for a different job under the same key")
		}
	})
	t.Run("other_prompt", func(t *testing.T) {
		answer := serve(t, prompt)
		second, secondKey, err := seal.PromptPadded(job, minerKey.PublicKey().Bytes(), "a local question", false)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(sub.ClientEphPK, second.ClientEphPK) || bytes.Equal(key, secondKey) || bytes.Equal(prompt.Nonce, second.SealedPrompt.Nonce) {
			t.Fatal("sealing the same prompt twice reused an ephemeral key, session key or nonce")
		}
		if _, err := seal.OpenAnswer(job, secondKey, second.SealedPrompt.Nonce, answer); err == nil {
			t.Fatal("an answer opened in a second session for the same job")
		}
	})
	t.Run("reflection", func(t *testing.T) {
		if _, err := a.Open(nil, prompt.Nonce, prompt.CT, seal.AnswerAAD(job, key, prompt.Nonce)); err == nil {
			t.Fatal("the negotiated answer domain authenticated a prompt")
		}
		if _, err := seal.OpenAnswer(job, key, prompt.Nonce, prompt); err == nil {
			t.Fatal("the client opened its own prompt as an answer")
		}
	})
	t.Run("old_miner", func(t *testing.T) {
		if got, err := a.Open(nil, prompt.Nonce, prompt.CT, []byte(job)); err != nil || string(got) != "a local question" {
			t.Fatalf("legacy prompt opening returned %q, %v", got, err)
		}
		n := bytes.Repeat([]byte{8}, 12)
		ans := seal.Sealed{Nonce: n, CT: a.Seal(nil, n, []byte("old answer"), []byte(job))}
		if got, err := seal.OpenAnswer(job, key, prompt.Nonce, ans); err != nil || got != "old answer" {
			t.Fatalf("legacy answer opening returned %q, %v", got, err)
		}
	})
	t.Run("old_requester", func(t *testing.T) {
		n := bytes.Repeat([]byte{4}, 12)
		p := seal.Sealed{Nonce: n, CT: a.Seal(nil, n, []byte("legacy question"), []byte(job))}
		answer := serve(t, p)
		if _, err := a.Open(nil, answer.Nonce, answer.CT, []byte(job)); err != nil {
			t.Fatal("the legacy requester could not read the answer", err)
		}
	})
}
