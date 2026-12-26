package main

import (
	"crypto/ecdh"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/internal/pseudonym"
)

// Padding of what is sealed: with the option on, two prompts of different lengths in one step give
// ciphertexts of one length, and the miner side (Unpad after opening) reads the prompt back.
func Test_seal_padding_hides_prompt_length(t *testing.T) {
	miner, err := ecdh.X25519().GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	pub := miner.PublicKey().Bytes()
	short, long := "hi", strings.Repeat("a long question ", 40) // 2 and 640 bytes

	ctLen := func(prompt string, pad bool) int {
		sub, _, err := sealPromptPadded("job1", pub, prompt, pad)
		if err != nil {
			t.Fatal(err)
		}
		return len(sub.sealedPrompt.ct)
	}
	if ctLen(short, false) == ctLen(long, false) {
		t.Fatal("the control is blind: unpadded ciphertexts of different prompts have one length")
	}
	if a, b := ctLen(short, true), ctLen(long, true); a != b || a != pseudonym.MinStep+16 {
		t.Fatalf("padded ciphertext lengths %d and %d, want both %d (one step plus the GCM tag)", a, b, pseudonym.MinStep+16)
	}

	// What the miner does: open, then strip the frame.
	sub, key, err := sealPromptPadded("job1", pub, long, true)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := openResult("job1", key, []byte("not the nonce"), sub.sealedPrompt) // the same AEAD and the same Unpad
	if err != nil || opened != long {
		t.Fatalf("a padded prompt did not come back: %v", err)
	}
}

// An answer padded by a miner is stripped by the gateway; an unpadded one is untouched.
func Test_open_result_strips_a_padded_answer(t *testing.T) {
	key := make([]byte, 32)
	for _, framed := range []bool{false, true} {
		aead, err := aesGCM(key)
		if err != nil {
			t.Fatal(err)
		}
		plain := []byte("the answer")
		if framed {
			if plain, err = pseudonym.Pad(plain); err != nil {
				t.Fatal(err)
			}
		}
		nonce := make([]byte, aead.NonceSize())
		ct := aead.Seal(nil, nonce, plain, []byte("job1"))
		got, err := openResult("job1", key, []byte("prompt-nonce"), sealed{nonce: nonce, ct: ct})
		if err != nil || got != "the answer" {
			t.Errorf("framed=%v: %q %v", framed, got, err)
		}
	}
}

func Test_seal_padding_is_off_unless_asked(t *testing.T) {
	off, err := loadConfig(envReader(map[string]string{}))
	if err != nil {
		t.Fatal(err)
	}
	on, err := loadConfig(envReader(map[string]string{"DENDRA_SEAL_PAD": "1"}))
	if err != nil {
		t.Fatal(err)
	}
	if off.sealPad || !on.sealPad {
		t.Fatalf("sealPad off=%v on=%v", off.sealPad, on.sealPad)
	}
}

// The job path seals through sealPromptOffering or sealPromptPadded with the configured option, and nothing in the
// service calls the unpadded sealPrompt: a call added later would skip the padding silently.
func Test_every_seal_in_the_service_honours_the_padding_option(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	for _, e := range entries {
		n := e.Name()
		if !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), n, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			id, ok := call.Fun.(*ast.Ident)
			if !ok {
				return true
			}
			switch id.Name {
			case "sealPrompt":
				if n != "seal.go" {
					t.Errorf("%s calls the unpadded sealPrompt", n)
				}
			case "sealPromptPadded", "sealPromptOffering":
				if n == "seal.go" {
					return true
				}
				calls++
				const pad = 3 // its place in the arguments of both
				if sel, ok := call.Args[pad].(*ast.SelectorExpr); !ok || sel.Sel.Name != "sealPad" {
					t.Errorf("%s seals without the cfg.sealPad option", n)
				}
			}
			return true
		})
	}
	if calls == 0 {
		t.Error("no call of either outside seal.go: the job path no longer pads")
	}
}
