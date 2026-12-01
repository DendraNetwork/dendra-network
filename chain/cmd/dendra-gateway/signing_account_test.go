package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const accountTestAddress = "dendra1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc599hjs2"

// signerOnAccount is a relay signer whose dendrad answers `query auth account` with answer.
func signerOnAccount(t *testing.T, answer string) *relaySigner {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\ncase \"$*\" in\n  \"query auth account\"*) cat <<'JSON'\n" + answer + "\nJSON\n  ;;\n  *) exit 9 ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return &relaySigner{}
}

// aminoAccount is the answer as the binary prints it (amino JSON of the SDK's autocli).
func aminoAccount(number, sequence string) string {
	return `{"account":{"type":"/cosmos.auth.v1beta1.BaseAccount","value":{"address":"` + accountTestAddress +
		`","account_number":"` + number + `","sequence":"` + sequence + `"}}}`
}

// The SDK sets the top bit of every account number it draws (x/auth/types/account_id.go::GenerateID): every
// account born after genesis, the gateway's own key among them, carries a number of 2^63 or more. The
// rehearsal of 24/11 read 12298626229663391879 for an owner's wallet.
func TestGatewayReadsAccountNumbersAboveInt64(t *testing.T) {
	for _, n := range []string{"12298626229663391879", "18446744073709551615", "9223372036854775808", "7"} {
		an, seq, err := signerOnAccount(t, aminoAccount(n, "4")).accountNumberAndSequence(accountTestAddress)
		if err != nil || an != n || seq != "4" {
			t.Fatalf("account_number %s: got (%q, %q, %v)", n, an, seq, err)
		}
	}
}

// A module account is encoded flat, its number a bare JSON number (aminojson/encoder.go::moduleAccountEncoder):
// read exactly, never through a float.
func TestGatewayReadsABareNumberExactly(t *testing.T) {
	answer := `{"account":{"type":"/cosmos.auth.v1beta1.ModuleAccount","value":{"account_number":18446744073709551615,"address":"` +
		accountTestAddress + `","name":"x","permissions":null,"public_key":"","sequence":0}}}`
	an, seq, err := signerOnAccount(t, answer).accountNumberAndSequence(accountTestAddress)
	if err != nil || an != "18446744073709551615" || seq != "0" {
		t.Fatalf("got (%q, %q, %v)", an, seq, err)
	}
}

// A sequence that is there but unreadable is refused: it enters the signed document, so 0 in its place
// would sign for a sequence the chain does not hold. An absent sequence is 0 (amino omits a zero).
func TestGatewaySequencePresentButUnreadableIsRefused(t *testing.T) {
	for _, s := range []string{"18446744073709551616", "-1", "x"} {
		if an, seq, err := signerOnAccount(t, aminoAccount("12", s)).accountNumberAndSequence(accountTestAddress); err == nil {
			t.Fatalf("sequence %q read as (%q, %q)", s, an, seq)
		}
	}
	answer := strings.Replace(aminoAccount("12298626229663391879", "1"), `,"sequence":"1"`, "", 1)
	an, seq, err := signerOnAccount(t, answer).accountNumberAndSequence(accountTestAddress)
	if err != nil || an != "12298626229663391879" || seq != "0" {
		t.Fatalf("omitted sequence: got (%q, %q, %v)", an, seq, err)
	}
}
