package reveal

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
)

func TestJuryReadRequiresRecognizableMembers(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for _, tc := range []struct {
		reply, state string
		members      []string
	}{
		{`echo '{}'`, JuryRead, nil},
		{`echo '{"anchored_height":"7"}'`, JuryRead, nil},
		{`echo '{"members":["a","a","b"]}'`, JuryRead, []string{"a", "b"}},
		{`echo '{"members":["a","-x"]}'`, JuryUnknown, nil},
		{`echo '{"jurors":["a"]}'`, JuryUnknown, nil},
		{`echo '{"members":null}'`, JuryUnknown, nil},
		{`echo broken`, JuryUnknown, nil},
		{`echo 'Error: unknown flag: --output' >&2; exit 1`, JuryUnknown, nil},
		{`echo 'rpc error: code = NotFound desc = absent' >&2; exit 1`, JuryAbsent, nil},
		{`echo 'rpc error: code = NotFound desc = absent'; exit 1`, JuryUnknown, nil},
	} {
		if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte("#!/bin/sh\n"+tc.reply+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		got := ReadJury(&chaincli.Chain{}, "job", false)
		if got.State != tc.state || !slices.Equal(got.Members, tc.members) {
			t.Errorf("%s gave %+v, want %s with members %v", tc.reply, got, tc.state, tc.members)
		}
	}
}

func TestRegistryPagesWithOperatorPayout(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	const script = `#!/bin/sh
case "$*" in
  *"--page-key ZG0xYg==") echo '{"miner":[{"miner_id":"dm1b","operator":"op2","payout_address":"op1"}],"pagination":{}}' ;;
  *"--page-key"*) exit 1 ;;
  *) echo '{"miner":[{"miner_id":"dm1a","operator":"op1","enc_pubkey":"0900000000000000000000000000000000000000000000000000000000000000"}],"pagination":{"next_key":"ZG0xYg==","total":"2"}}' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	c := &chaincli.Chain{}
	if got := PayeeMiners(c, "dm1a"); got != 2 {
		t.Fatalf("payee count = %d", got)
	}
	miners := ListMiners(c)
	if len(miners) != 2 || miners[0].ID != "dm1a" || miners[1].ID != "dm1b" {
		t.Fatal(miners)
	}
}
