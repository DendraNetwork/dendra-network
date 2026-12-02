package identity

import (
	"strings"
	"testing"
)

// autocliAccount is the answer of `dendrad query auth account --output json` as the binary prints it: the SDK's
// autocli encodes the response in amino JSON (client/v2/autocli/query.go), the account under type and value.
func autocliAccount(number, sequence string) string {
	return `{"account":{"type":"/cosmos.auth.v1beta1.BaseAccount","value":{"address":"` + address +
		`","public_key":{"type":"/cosmos.crypto.secp256k1.PubKey","value":"A4h9YVhhx/DJJ3gcZup/2poTAySSDT7i37q/zvgywgsO"},` +
		`"account_number":"` + number + `","sequence":"` + sequence + `"}}}`
}

func accountChain(answer string) string {
	return `case "$*" in
  "query auth account"*) echo '` + answer + `' ;;
  *) exit 9 ;;
esac`
}

// The SDK sets the top bit of every account number it draws (x/auth/types/account_id.go::GenerateID): every
// account born after genesis carries one above the int64 range. The rehearsal of 24/11 read
// 12298626229663391879 for an owner's wallet, and the miner refused to prepare its create-miner.
func TestOwnerAccountReadsTheWholeUint64Range(t *testing.T) {
	for _, n := range []string{"12298626229663391879", "18446744073709551615", "9223372036854775808", "12", "0"} {
		fake(t, accountChain(autocliAccount(n, "1")))
		an, seq, err := OwnerAccount(address, nil)
		if err != nil || an != n || seq != "1" {
			t.Fatalf("account_number %s: got (%q, %q, %v)", n, an, seq, err)
		}
	}
}

// Amino JSON omits a zero field: a fresh account's sequence 0 is absent, and is 0.
func TestOwnerAccountOmittedSequenceIsZero(t *testing.T) {
	answer := strings.Replace(autocliAccount("12298626229663391879", "1"), `,"sequence":"1"`, "", 1)
	fake(t, accountChain(answer))
	an, seq, err := OwnerAccount(address, nil)
	if err != nil || an != "12298626229663391879" || seq != "0" {
		t.Fatalf("got (%q, %q, %v)", an, seq, err)
	}
}

// What is not an unsigned 64-bit integer is refused, never read as 0 or wrapped; a field that is there and
// null or empty is not an omitted zero (relecture 2, C3).
func TestOwnerAccountRefusesWhatIsNotAUint64(t *testing.T) {
	for _, n := range []string{"null", `""`} {
		answer := strings.Replace(autocliAccount("12", "1"), `"sequence":"1"`, `"sequence":`+n, 1)
		fake(t, accountChain(answer))
		if an, seq, err := OwnerAccount(address, nil); err == nil {
			t.Fatalf("sequence %s read as (%q, %q)", n, an, seq)
		}
		answer = strings.Replace(autocliAccount("12", "1"), `"account_number":"12"`, `"account_number":`+n, 1)
		fake(t, accountChain(answer))
		if an, seq, err := OwnerAccount(address, nil); err == nil {
			t.Fatalf("account_number %s read as (%q, %q)", n, an, seq)
		}
	}
	for _, n := range []string{"18446744073709551616", "-1", "1e3", "12a", " 12"} {
		fake(t, accountChain(autocliAccount(n, "1")))
		if an, seq, err := OwnerAccount(address, nil); err == nil {
			t.Fatalf("account_number %q read as (%q, %q)", n, an, seq)
		}
		fake(t, accountChain(autocliAccount("12", n)))
		if an, seq, err := OwnerAccount(address, nil); err == nil {
			t.Fatalf("sequence %q read as (%q, %q)", n, an, seq)
		}
	}
}
