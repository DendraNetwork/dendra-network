package identity

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

func TestRecoveryFileBytes(t *testing.T) {
	dir := t.TempDir()
	const created = `{"name":"a\b\f\\b\\f\u007f\uD801\uDC00","address":"` + "\u00e9" + `<&>","mnem` + `onic":"one two   three four five six seven eight nine ten eleven twelve"}`
	const want = `{"address": "\u00e9<&>", "name": "a\u0008\u000c\\b\\f\u007f\ud801\udc00", "mnem` + `onic": "one two three four five six seven eight nine ten eleven twelve"}`
	if err := KeepRecoveryPhrase(dir, created, "", nil); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, RecoveryName))
	if err != nil || string(b) != want {
		t.Fatal("recovery file did not match the fixed vector")
	}
}

func TestRecoveryConfirmationNeedsAnAddress(t *testing.T) {
	for _, tc := range []struct{ settings, want string }{
		{`{"recovery_confirmed_address":true}`, "confirmed_address=\n"},
		{`{"recovery_confirmed_address":7}`, "confirmed_address=\n"},
		{`{"recovery_confirmed_address":"addr"}`, "confirmed_address=addr\n"},
		{`{"recovery_confirmed_address":"addr"}{}`, "confirmed_address=\n"},
	} {
		var out bytes.Buffer
		Plan(t.TempDir(), &tc.settings, &out)
		if !strings.HasSuffix(out.String(), tc.want) {
			t.Errorf("unexpected confirmation for %s", tc.settings)
		}
	}
}

func TestStakeAndBalanceRequireWholeAmounts(t *testing.T) {
	for _, raw := range []any{nil, true, false, "", " 5 ", "1_0", "-1", "+1", json.Number("1.5"), json.Number("1e3"), "9223372036854775808", json.Number("18446744073709551616")} {
		if r := RegistrationOf(map[string]any{"miner_id": "m", "creator": "a", "operator": "b", "stake": raw}, "m"); r.State != RegistryUnread {
			t.Errorf("read stake %v", raw)
		}
		if n, ok := wire.ZeroUint63(map[string]any{"min_stake": raw}, "min_stake"); ok || n != 0 {
			t.Errorf("read minimum %v", raw)
		}
		if n, ok := balanceOf(map[string]any{"balances": []any{map[string]any{"denom": "udndr", "amount": raw}}}); ok || n != 0 {
			t.Errorf("read balance %v", raw)
		}
	}
	if r := RegistrationOf(map[string]any{"miner_id": "m", "creator": "a", "operator": "b"}, "m"); r.State != RegistryPresent || r.Stake != 0 {
		t.Fatal("omitted proto3 stake")
	}
	if r := RegistrationOf(map[string]any{"miner_id": "m", "creator": "a", "operator": "b", "stake": "9223372036854775807"}, "m"); r.State != RegistryPresent || r.Stake != 9223372036854775807 {
		t.Fatal("largest local stake")
	}
	if n, ok := balanceOf(map[string]any{"balances": []any{map[string]any{"denom": "udndr", "amount": json.Number("9007199254740993")}}}); !ok || n != 9007199254740993 {
		t.Fatal("lost precision in balance")
	}
}

func TestMalformedPayeeOrSignerStopsTheRead(t *testing.T) {
	for _, field := range []string{"creator", "operator", "enc_pubkey", "vrf_pubkey", "payout_address"} {
		row := map[string]any{"miner_id": "m", "operator": "a", "creator": "a"}
		row[field] = false
		if r := RegistrationOf(row, "m"); r.State != RegistryUnread {
			t.Errorf("accepted a boolean %s", field)
		}
	}
	const tx = `{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgDeleteMiner","creator":123,"miner_id":"m"}]}}`
	if CheckOwnerTx(tx, "delete-miner", "123", "m", false) == "" {
		t.Fatal("accepted a numeric signer")
	}
}

func TestRegistryNeedsBothAccounts(t *testing.T) {
	for _, row := range []map[string]any{
		{}, {"miner_id": "m", "creator": "a"}, {"miner_id": "m", "operator": "a"},
		{"miner_id": "m", "creator": "a", "operator": " "},
		{"miner_id": "m", "creator": "a", "operator": "b", "payout_address": " w "},
	} {
		if got := RegistrationOf(row, "m"); got.State != RegistryUnread {
			t.Errorf("accepted incomplete registration %v", row)
		}
	}
}

func TestBalanceRequiresACompletePage(t *testing.T) {
	for _, raw := range []string{`{}`, `{"pagination":null}`, `{"pagination":{"total":"2"}}`, `{"balances":[],"pagination":{"next_key":"eA=="}}`, `{"balances":[{"denom":"udndr","amount":"2"}],"pagination":{"total":2}}`, `{"balances":[],"pagination":{"next_key":false}}`} {
		d, err := wire.Parse([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := balanceOf(d); ok {
			t.Errorf("accepted partial balance %s", raw)
		}
	}
	if v, ok := balanceOf(map[string]any{"pagination": map[string]any{}}); !ok || v != 0 {
		t.Fatal("empty bank page")
	}
}

func TestRecoveryRequiresKeyMetadata(t *testing.T) {
	for _, prefix := range []string{`"address":"a",`, `"name":"n",`, `"address":null,"name":"n",`, `"address":"a","name":false,`, "\"address\":\"a\",\"name\":\"\xff\","} {
		dir := t.TempDir()
		data := `{` + prefix + `"mnem` + `onic":"one two three four five six seven eight nine ten eleven twelve"}`
		if err := KeepRecoveryPhrase(dir, data, "", nil); err == nil || strings.Contains(err.Error(), "twelve") {
			t.Fatal("invalid key metadata was accepted or leaked the phrase")
		}
		if _, err := os.Stat(filepath.Join(dir, RecoveryName)); !os.IsNotExist(err) {
			t.Fatal("unexpected recovery file")
		}
	}
}

func TestOwnerSignatureShape(t *testing.T) {
	const prefix = `{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgDeleteMiner","creator":"a","miner_id":"m"}]},"signatures":`
	for _, raw := range []string{`false`, `null`, `[null]`, `[""]`, `[true]`, `["abc","abc"]`} {
		if CheckOwnerTx(prefix+raw+"}", "delete-miner", "a", "m", true) == "" || CheckOwnerTx(prefix+raw+"}", "delete-miner", "a", "m", false) == "" {
			t.Errorf("accepted signatures %s", raw)
		}
	}
}

func TestRegistryBindsRequestedMiner(t *testing.T) {
	fake(t, `echo '{"miner":{"miner_id":"other","operator":"a","creator":"b","stake":"100"}}'`)
	if r := Registry(&chaincli.Chain{}, "m"); r.State != RegistryUnread {
		t.Errorf("unrelated miner supplied %s", r.State)
	}
}

func TestConfirmationDoesNotTrimAnAddress(t *testing.T) {
	s := `{"recovery_confirmed_address":" addr "}`
	var out bytes.Buffer
	Plan(t.TempDir(), &s, &out)
	if !strings.HasSuffix(out.String(), "confirmed_address=\n") {
		t.Fatal(out.String())
	}
}

func TestGasNeedsAPositiveEstimate(t *testing.T) {
	for _, raw := range []string{`{"gas_info":{}}`, `{"gas_info":{"gas_used":0}}`, `{"gas_info":{"gas_used":"18446744073709551615"}}`} {
		if _, ok := GasFromSimulation(raw); ok {
			t.Errorf("accepted gas estimate %s", raw)
		}
	}
	if got, ok := GasFromSimulation(`{"gas_info":{"gas_used":"9007199254740993"}}`); !ok || got != 14411518807585589 {
		t.Errorf("gas limit %d, valid %t", got, ok)
	}
}

func TestKeyListRequiresUniqueNames(t *testing.T) {
	k := testKeyring(t)
	for _, raw := range []string{`[{"name":" "}]`, `[{"name":"key"},{"name":"key"}]`, "[{\"name\":\"\xff\"}]"} {
		fake(t, "echo '"+raw+"'")
		if _, err := k.ListKeys(); CauseOf(err) != CauseUnreadable {
			t.Errorf("read ambiguous key list %q", raw)
		}
	}
}

func TestBankDenominationAndPage(t *testing.T) {
	for _, raw := range []string{
		`{"balances":[{"denom":" udndr","amount":"1"}]}`,
		`{"balances":[{"denom":"other"}]}`,
		`{"balances":[],"pagination":{"nextKey":"eA=="}}`,
	} {
		d, err := wire.Parse([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := balanceOf(d); ok {
			t.Errorf("read zero balance from %s", raw)
		}
	}
}

func TestBankReplies(t *testing.T) {
	for _, tc := range []struct {
		reply string
		want  int64
	}{
		{`{"balances":[],"pagination":{}}`, 0},
		{`{"balances":[{"denom":"uatom","amount":"125"},{"denom":"udndr","amount":"25"}],"pagination":{"total":"2"}}`, 25},
		{`{"balances":[{"denom":"uatom","amount":"18446744073709551616"}],"pagination":{"next_key":null,"total":"1"}}`, 0},
	} {
		fake(t, "echo '"+tc.reply+"'")
		if got, ok := Balance(&chaincli.Chain{}, address); !ok || got != tc.want {
			t.Errorf("%s gave %d, valid %t", tc.reply, got, ok)
		}
	}
}

func TestBankContinuation(t *testing.T) {
	for _, tc := range []struct {
		reply string
		want  int64
		ok    bool
	}{
		{`{"balance":{"denom":"udndr","amount":"9007199254740993"}}`, 9007199254740993, true},
		{`{"balance":{"denom":"udndr","amount":"0"}}`, 0, true},
		{`{"balance":{"denom":"uatom","amount":"9"}}`, 0, false},
		{`{"balance":{"denom":"udndr"}}`, 0, false},
		{`{}`, 0, false},
	} {
		fake(t, `case "$1 $2 $3 $4 $5" in
  "query bank balances `+address+` --output") echo '{"balances":[{"denom":"uatom","amount":"70"}],"pagination":{"next_key":"dWRuZHI=","total":"2"}}' ;;
  "query bank balance `+address+` udndr") echo '`+tc.reply+`' ;;
  *) exit 1 ;;
esac`)
		if got, ok := Balance(&chaincli.Chain{}, address); ok != tc.ok || got != tc.want {
			t.Errorf("%s gave %d, valid %t", tc.reply, got, ok)
		}
	}
}

func TestZeroStakeRegistration(t *testing.T) {
	fake(t, `echo '{"miner":{"miner_id":"dm1bench","operator":"dendra1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc599hjs2","creator":"dendra1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc599hjs2","enc_pubkey":"0900000000000000000000000000000000000000000000000000000000000000"}}'`)
	r := Registry(&chaincli.Chain{}, "dm1bench")
	if r.State != RegistryPresent || r.Stake != 0 || r.VRFPubkey != "" || r.Payee() != "dendra1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc599hjs2" {
		t.Fatalf("registration = %+v", r)
	}
	fake(t, `echo '{"params":{}}'`)
	if min, ok := MinStake(&chaincli.Chain{}); !ok || min != 0 {
		t.Errorf("minimum = %d, valid %t", min, ok)
	}
}

func TestOwnerDraftAndEmptyKeyring(t *testing.T) {
	fake(t, `echo '[]'`)
	if keys, err := testKeyring(t).ListKeys(); err != nil || len(keys) != 0 {
		t.Fatalf("keys = %v, %v", keys, err)
	}
	const draft = `{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgDeleteMiner","creator":"dendra1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc599hjs2","miner_id":"dm1bench"}],"memo":"","timeout_height":"0","unordered":false,"timeout_timestamp":null,"extension_options":[],"non_critical_extension_options":[]},"auth_info":{"signer_infos":[],"fee":{"amount":[],"gas_limit":"1601","payer":"","granter":""},"tip":null},"signatures":[]}`
	if why := CheckOwnerTx(draft, "delete-miner", "dendra1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc599hjs2", "dm1bench", false); why != "" {
		t.Fatal(why)
	}
}
