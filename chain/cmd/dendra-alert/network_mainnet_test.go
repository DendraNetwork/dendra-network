package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The mainnet setting, the seed line, the VRF key line and the stall limit of the network command, against the
// fake of the public endpoints on loopback (network_test.go). Nothing here reaches the network.

const (
	vrfTestOperator = "dendra1qpzry9x8gf2tvdw0s3jn54khce6mua7lqpzry9"
	vrfTestPubKey   = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	vrfOtherPubKey  = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	seedPath        = "/rest/dendra/jobs/v1/committee_seed_health"
	vrfPath         = "/rest/dendra/jobs/v1/validator_vrf_key/" + vrfTestOperator
)

// vrfEnv are the two settings that turn the key line on.
var vrfEnv = map[string]string{setNetVRFOp: vrfTestOperator, setNetVRFKey: vrfTestPubKey}

func merge(maps ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range maps {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

// mainnetEnv points the mainnet at the fake: the three addresses the mainnet has, and none for the capacity
// registry and the programme, which it does not have.
func (f *netFake) mainnetEnv(extra map[string]string) func(string) string {
	m := merge(map[string]string{
		setNetwork: "mainnet", setNetRPC: f.srv.URL + "/rpc", setNetREST: f.srv.URL + "/rest", setNetInfo: f.srv.URL + "/network-info.txt",
	}, extra)
	return func(k string) string { return m[k] }
}

func (f *netFake) runWith(env func(string) string) (string, int) {
	f.t.Helper()
	nc, err := loadNetConfig(env)
	if err != nil {
		f.t.Fatal(err)
	}
	var out bytes.Buffer
	a := newApp(nc.appConfig(), &out)
	a.now = func() time.Time { return netNow }
	code := a.cmdNetwork(nc)
	return out.String(), code
}

func (f *netFake) setBlockAge(age time.Duration) {
	f.body("/rpc/status", rpcJSON("480000", netNow.Add(-age).Format(time.RFC3339Nano), false))
}

func (f *netFake) called(prefix string) bool {
	for _, c := range f.calls {
		if strings.HasPrefix(c, "GET "+prefix) {
			return true
		}
	}
	return false
}

// ------------------------------------------------------------------------------- the network setting

func TestNetworkSettingDefaultsPerNetwork(t *testing.T) {
	test, err := loadNetConfig(func(k string) string { return map[string]string{setNetwork: "testnet"}[k] })
	if err != nil {
		t.Fatal(err)
	}
	unset, err := loadNetConfig(func(string) string { return "" })
	if err != nil || unset != test {
		t.Errorf("an unset network must read as the testnet:\n got %+v %v\nwant %+v", unset, err, test)
	}
	main, err := loadNetConfig(func(k string) string { return map[string]string{setNetwork: "mainnet"}[k] })
	if err != nil {
		t.Fatal(err)
	}
	want := netConfig{
		network: "mainnet", rpc: "https://api.dendranetwork.com/rpc", rest: "https://api.dendranetwork.com/rest",
		info: "https://api.dendranetwork.com/network-info.txt", window: 1000, readS: 20, stallS: 60,
	}
	if main != want {
		t.Errorf("mainnet defaults\n got %+v\nwant %+v", main, want)
	}
}

func TestNetworkSettingRefusesUnknownNetwork(t *testing.T) {
	for _, v := range []string{"Mainnet", "main", "devnet", "testnet ", "mainnet\n"} {
		_, err := loadNetConfig(func(k string) string { return map[string]string{setNetwork: v}[k] })
		if err == nil || !strings.Contains(err.Error(), setNetwork) || !strings.Contains(err.Error(), "testnet or mainnet") {
			t.Errorf("%s=%q: error %v, want a message naming the setting and the two networks", setNetwork, v, err)
		}
	}
}

// An address the environment gives wins on the mainnet as on the testnet, and the testnet keeps its own
// capacity and programme addresses when the environment gives none.
func TestNetworkExplicitAddressWinsOnMainnet(t *testing.T) {
	env := map[string]string{setNetwork: "mainnet", setNetRPC: "http://127.0.0.1:26657/", setNetCapacity: "http://127.0.0.1:8092/capacity",
		setProgramme: "http://127.0.0.1:9/final-season/v1/"}
	nc, err := loadNetConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if nc.rpc != "http://127.0.0.1:26657" || nc.capacity != "http://127.0.0.1:8092/capacity" || nc.programme != "http://127.0.0.1:9/final-season/v1" {
		t.Errorf("explicit addresses lost on the mainnet: %+v", nc)
	}
	if nc.rest != "https://api.dendranetwork.com/rest" {
		t.Errorf("an address not given must stay the mainnet default: %q", nc.rest)
	}
	env = map[string]string{setNetwork: "mainnet", setNetCapacity: "ftp://x"}
	if _, err := loadNetConfig(func(k string) string { return env[k] }); err == nil {
		t.Error("an explicit capacity address that is not http or https was accepted on the mainnet")
	}
}

func TestNetworkMainnetCapacityAndProgrammeDoNotApply(t *testing.T) {
	f := newNetFake(t)
	out, code := f.runWith(f.mainnetEnv(nil))
	if code != 0 {
		t.Errorf("a mainnet read in full must exit 0, got %d:\n%s", code, out)
	}
	for _, name := range []string{"on chain   ", "nodes      ", "kits       ", "judges     ", "season     ", "ungraded   "} {
		contains(t, name, out, name+" not applicable on this network\n")
	}
	if strings.Contains(out, "?") || strings.Contains(out, "unreadable") || strings.Contains(out, "defect") {
		t.Errorf("a line that does not apply must show no question mark, no unreadable line and no defect:\n%s", out)
	}
	if f.called("/capacity") || f.called("/final-season") {
		t.Errorf("a source the network does not have was requested: %v", f.calls)
	}
	// The sources the mainnet has are read as before.
	contains(t, "height", out, "height      480,000, block of")
	contains(t, "epoch", out, "epoch       15\n")
	contains(t, "seed", out, "seed        decentralized, latest seed")
}

// The same fake read as the testnet reads the capacity and the programme, with their lines.
func TestNetworkTestnetStillReadsCapacityAndProgramme(t *testing.T) {
	f := newNetFake(t)
	out, _ := f.run(map[string]string{setNetwork: "testnet"})
	contains(t, "capacity", out, "nodes       72 live, 68 proven\n")
	contains(t, "season", out, "season      day 27")
	if strings.Contains(out, "not applicable") {
		t.Errorf("the testnet has both sources:\n%s", out)
	}
}

func TestNetworkExplicitCapacityIsReadOnMainnet(t *testing.T) {
	f := newNetFake(t)
	out, code := f.runWith(f.mainnetEnv(map[string]string{setNetCapacity: f.srv.URL + "/capacity"}))
	if code != 0 {
		t.Errorf("exit %d:\n%s", code, out)
	}
	contains(t, "capacity", out, "nodes       72 live, 68 proven\n")
	contains(t, "season", out, "season      not applicable on this network\n")
}

// A source the mainnet has that cannot be read still shows "?" and exits 1.
func TestNetworkMainnetUnreadableSourceStillFails(t *testing.T) {
	f := newNetFake(t)
	f.fail("/rpc/status", 503)
	out, code := f.runWith(f.mainnetEnv(nil))
	if code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	contains(t, "height", out, "height      ?\n")
	contains(t, "reason", out, "unreadable  chain: GET ")
}

// ------------------------------------------------------------------------------------------ seed line

func TestNetworkSeedAbsentIsADefect(t *testing.T) {
	f := newNetFake(t)
	// A validator that runs without its VRF key: the decentralized source is in force and no committee is drawn.
	f.body(seedPath, `{"committee_seed_source":"1","committee_min_vrf_contributors":"3","latest_seed_height":"0",`+
		`"latest_contributors":"0","has_recent_seed":false,"current_height":"480000","contributor_power_bps":"0",`+
		`"committee_min_vrf_power_bps":"6667"}`)
	for name, env := range map[string]func(string) string{"testnet": f.env(nil), "mainnet": f.mainnetEnv(nil)} {
		out, code := f.runWith(env)
		if code != 1 {
			t.Errorf("%s: a missing seed must exit 1, got %d", name, code)
		}
		contains(t, name, out, "seed        decentralized seed absent at height 480,000, 0 contributors (floor 3), 0.00 % of the power (bar 66.67 %), latest seed at height 0\n")
		contains(t, name, out, "defect      seed: ")
		contains(t, name, out, "VRF key")
		if strings.Contains(out, "unreadable") || strings.Contains(out, "?") {
			t.Errorf("%s: a seed that was read is a defect, not an unreadable source:\n%s", name, out)
		}
	}
}

func TestNetworkSeedHealthyAndLegacyAreNotDefects(t *testing.T) {
	cases := map[string]struct{ body, line string }{
		"healthy": {netSeedJSON, "seed        decentralized, latest seed at height 480,000, 5 contributors (floor 3), 100.00 % of the power (bar 66.67 %)\n"},
		"bare numbers": {`{"committee_seed_source":1,"committee_min_vrf_contributors":3,"latest_seed_height":479999,"latest_contributors":4,"has_recent_seed":true,"current_height":480000,"contributor_power_bps":7000,"committee_min_vrf_power_bps":6667}`,
			"seed        decentralized, latest seed at height 479,999, 4 contributors (floor 3), 70.00 % of the power (bar 66.67 %)\n"},
		// Legacy source: no decentralized seed is expected, and an omitted field is the zero of its type.
		"legacy":       {`{"committee_seed_source":"0","has_recent_seed":false}`, "seed        legacy source in force (committee_seed_source 0)\n"},
		"empty answer": {`{}`, "seed        legacy source in force (committee_seed_source 0)\n"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newNetFake(t)
			f.body(seedPath, c.body)
			out, code := f.run(nil)
			if code != 0 {
				t.Errorf("exit %d, want 0:\n%s", code, out)
			}
			contains(t, name, out, c.line)
		})
	}
}

func TestNetworkSeedUnreadableIsAQuestionMark(t *testing.T) {
	for name, set := range map[string]func(*netFake){
		"HTTP error":       func(f *netFake) { f.fail(seedPath, 503) },
		"not JSON":         func(f *netFake) { f.body(seedPath, "<html>") },
		"null answer":      func(f *netFake) { f.body(seedPath, "null") },
		"null field":       func(f *netFake) { f.body(seedPath, `{"committee_seed_source":null,"has_recent_seed":true}`) },
		"negative":         func(f *netFake) { f.body(seedPath, `{"committee_seed_source":"1","latest_seed_height":"-5"}`) },
		"fraction":         func(f *netFake) { f.body(seedPath, `{"committee_seed_source":"1","latest_contributors":"2.5"}`) },
		"unknown source":   func(f *netFake) { f.body(seedPath, `{"committee_seed_source":"2","has_recent_seed":true}`) },
		"flag as a string": func(f *netFake) { f.body(seedPath, `{"committee_seed_source":"1","has_recent_seed":"true"}`) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newNetFake(t)
			set(f)
			out, code := f.run(nil)
			if code != 1 {
				t.Errorf("exit %d, want 1", code)
			}
			contains(t, name, out, "seed        ?\n")
			contains(t, name, out, "unreadable  seed: ")
			contains(t, name, out, "height      480,000") // the other sources are still read
		})
	}
}

// ---------------------------------------------------------------------------------------- vrf key line

func TestNetworkVRFNotConfiguredIsNotADefect(t *testing.T) {
	f := newNetFake(t)
	out, code := f.run(nil)
	if code != 0 {
		t.Errorf("exit %d", code)
	}
	contains(t, "vrf", out, "vrf key     not configured (set DENDRA_ALERT_NET_VRF_OPERATOR and DENDRA_ALERT_NET_VRF_PUBKEY)\n")
	if f.called("/rest/dendra/jobs/v1/validator_vrf_key") {
		t.Errorf("the key was requested with no operator set: %v", f.calls)
	}
}

func (f *netFake) vrfBody(operator, key string, anchored bool) {
	b, _ := json.Marshal(map[string]any{"operator": operator, "pubkey_hex": key, "anchored": anchored})
	f.body(vrfPath, string(b))
}

func TestNetworkVRFAnchoredAndEqualIsOK(t *testing.T) {
	f := newNetFake(t)
	f.vrfBody(vrfTestOperator, vrfTestPubKey, true)
	out, code := f.run(vrfEnv)
	if code != 0 {
		t.Errorf("exit %d, want 0:\n%s", code, out)
	}
	contains(t, "vrf", out, "vrf key     anchored, equal to the expected key 0123456789abcdef...\n")
	if !f.called("/rest/dendra/jobs/v1/validator_vrf_key/" + vrfTestOperator) {
		t.Errorf("the key of the operator was not requested: %v", f.calls)
	}
	// The chain may write the key in capitals; it is the same key.
	f2 := newNetFake(t)
	f2.vrfBody(vrfTestOperator, strings.ToUpper(vrfTestPubKey), true)
	if out, code := f2.run(vrfEnv); code != 0 {
		t.Errorf("a key in capitals is the same key: exit %d:\n%s", code, out)
	}
}

func TestNetworkVRFDifferentKeyIsADefect(t *testing.T) {
	f := newNetFake(t)
	f.vrfBody(vrfTestOperator, vrfOtherPubKey, true)
	out, code := f.run(vrfEnv)
	if code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	contains(t, "vrf", out, "vrf key     anchored key "+vrfOtherPubKey+" differs from the expected "+vrfTestPubKey+"\n")
	contains(t, "defect", out, "defect      vrf key: ")
	if strings.Contains(out, "unreadable") || strings.Contains(out, "?") {
		t.Errorf("a key that was read is a defect, not an unreadable source:\n%s", out)
	}
}

func TestNetworkVRFNotAnchoredIsADefect(t *testing.T) {
	f := newNetFake(t)
	f.body(vrfPath, `{"operator":"`+vrfTestOperator+`","pubkey_hex":"","anchored":false}`)
	out, code := f.run(vrfEnv)
	if code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	contains(t, "vrf", out, "vrf key     no key anchored for "+vrfTestOperator+"\n")
	contains(t, "defect", out, "defect      vrf key: no VRF key is anchored for "+vrfTestOperator+"; run host.sh anchor\n")
	// An answer with no field at all is the zero: not anchored.
	f.body(vrfPath, `{}`)
	if _, code := f.run(vrfEnv); code != 1 {
		t.Errorf("an empty answer is a key that is not anchored: exit %d, want 1", code)
	}
}

func TestNetworkVRFUnreadableIsAQuestionMark(t *testing.T) {
	for name, set := range map[string]func(*netFake){
		"HTTP error":        func(f *netFake) { f.fail(vrfPath, 500) },
		"not JSON":          func(f *netFake) { f.body(vrfPath, "oops") },
		"other operator":    func(f *netFake) { f.vrfBody("dendra1other", vrfTestPubKey, true) },
		"no operator":       func(f *netFake) { f.vrfBody("", vrfTestPubKey, true) },
		"anchored, no key":  func(f *netFake) { f.vrfBody(vrfTestOperator, "", true) },
		"anchored, short":   func(f *netFake) { f.vrfBody(vrfTestOperator, vrfTestPubKey[:60], true) },
		"anchored, not hex": func(f *netFake) { f.vrfBody(vrfTestOperator, strings.Repeat("zz", 32), true) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newNetFake(t)
			set(f)
			out, code := f.run(vrfEnv)
			if code != 1 {
				t.Errorf("exit %d, want 1", code)
			}
			contains(t, name, out, "vrf key     ?\n")
			contains(t, name, out, "unreadable  vrf-key: ")
			if strings.Contains(out, "defect") {
				t.Errorf("an answer that cannot be read is not a defect:\n%s", out)
			}
		})
	}
}

func TestNetworkVRFSettingsRefusals(t *testing.T) {
	good := map[string]string{setNetVRFOp: vrfTestOperator, setNetVRFKey: vrfTestPubKey}
	if _, err := loadNetConfig(func(k string) string { return good[k] }); err != nil {
		t.Fatalf("a valid pair was refused: %v", err)
	}
	for name, env := range map[string]map[string]string{
		"operator only":          {setNetVRFOp: vrfTestOperator},
		"key only":               {setNetVRFKey: vrfTestPubKey},
		"no dendra1 prefix":      {setNetVRFOp: "cosmos1qpzry9x8gf2tvdw0s3jn54khce6mua7lqpzry9", setNetVRFKey: vrfTestPubKey},
		"valoper address":        {setNetVRFOp: "dendravaloper1qpzry9x8gf2tvdw0s3jn54khce6mua7lqpzry9", setNetVRFKey: vrfTestPubKey},
		"short address":          {setNetVRFOp: vrfTestOperator[:44], setNetVRFKey: vrfTestPubKey},
		"long address":           {setNetVRFOp: vrfTestOperator + "q", setNetVRFKey: vrfTestPubKey},
		"letter outside bech32":  {setNetVRFOp: "dendra1bpzry9x8gf2tvdw0s3jn54khce6mua7lqpzry9", setNetVRFKey: vrfTestPubKey},
		"capitals in address":    {setNetVRFOp: strings.ToUpper(vrfTestOperator), setNetVRFKey: vrfTestPubKey},
		"address with a path":    {setNetVRFOp: vrfTestOperator[:40] + "/../", setNetVRFKey: vrfTestPubKey},
		"key in capitals":        {setNetVRFOp: vrfTestOperator, setNetVRFKey: strings.ToUpper(vrfTestPubKey)},
		"key of 63 characters":   {setNetVRFOp: vrfTestOperator, setNetVRFKey: vrfTestPubKey[:63]},
		"key of 65 characters":   {setNetVRFOp: vrfTestOperator, setNetVRFKey: vrfTestPubKey + "0"},
		"key that is not hex":    {setNetVRFOp: vrfTestOperator, setNetVRFKey: strings.Repeat("g", 64)},
		"key with 0x":            {setNetVRFOp: vrfTestOperator, setNetVRFKey: "0x" + vrfTestPubKey[2:]},
		"key with a trailing nl": {setNetVRFOp: vrfTestOperator, setNetVRFKey: vrfTestPubKey + "\n"},
	} {
		if _, err := loadNetConfig(func(k string) string { return env[k] }); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	// The refusal names the setting that is wrong.
	_, err := loadNetConfig(func(k string) string { return map[string]string{setNetVRFOp: vrfTestOperator}[k] })
	if err == nil || !strings.Contains(err.Error(), setNetVRFKey) {
		t.Errorf("a missing key must be named: %v", err)
	}
}

// -------------------------------------------------------------------------------------- stall limit

func TestNetworkStallLimitMakesTheHeightLineADefect(t *testing.T) {
	cases := []struct {
		name   string
		age    time.Duration
		env    map[string]string
		defect bool
	}{
		{"testnet default holds at 120 s", 120 * time.Second, nil, false},
		{"testnet default fails past 120 s", 121 * time.Second, nil, true},
		{"limit given, age at the limit", 30 * time.Second, map[string]string{setNetStallS: "30"}, false},
		{"limit given, one second over", 31 * time.Second, map[string]string{setNetStallS: "30"}, true},
		{"a block ahead of the clock is not old", -300 * time.Second, map[string]string{setNetStallS: "30"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newNetFake(t)
			f.setBlockAge(c.age)
			out, code := f.run(c.env)
			if got := code == 1; got != c.defect {
				t.Errorf("exit %d, want defect=%v:\n%s", code, c.defect, out)
			}
			if got := strings.Contains(out, "defect      height: "); got != c.defect {
				t.Errorf("defect line present %v, want %v:\n%s", got, c.defect, out)
			}
			if strings.Contains(out, "?") && c.defect {
				t.Errorf("a stale block was read: no question mark:\n%s", out)
			}
		})
	}
}

func TestNetworkMainnetStallDefaultIs60Seconds(t *testing.T) {
	f := newNetFake(t)
	f.setBlockAge(60 * time.Second)
	if out, code := f.runWith(f.mainnetEnv(nil)); code != 0 {
		t.Errorf("a block of 60 s is within the mainnet limit: exit %d:\n%s", code, out)
	}
	f.setBlockAge(61 * time.Second)
	out, code := f.runWith(f.mainnetEnv(nil))
	if code != 1 {
		t.Errorf("a block of 61 s is past the mainnet limit: exit %d:\n%s", code, out)
	}
	contains(t, "defect", out, "defect      height: the latest block dates from 1 min ago, over the limit of 60 s\n")
	// The limit can be set on the mainnet too.
	if _, code := f.runWith(f.mainnetEnv(map[string]string{setNetStallS: "90"})); code != 0 {
		t.Errorf("a limit of 90 s must hold a block of 61 s: exit %d", code)
	}
}

func TestNetworkStallSettingRefusals(t *testing.T) {
	for _, v := range []string{"0", "-1", "soon", "1.5", "60s"} {
		if _, err := loadNetConfig(func(k string) string { return map[string]string{setNetStallS: v}[k] }); err == nil {
			t.Errorf("%s=%q was accepted", setNetStallS, v)
		}
	}
}

// ----------------------------------------------------------------------------------- the dashboard

func TestDashboardShowsDefectsAndMainnetNotApplicable(t *testing.T) {
	f := newNetFake(t)
	f.setBlockAge(300 * time.Second)
	f.body(seedPath, `{"committee_seed_source":"1","committee_min_vrf_contributors":"3","has_recent_seed":false,"current_height":"480000"}`)
	f.vrfBody(vrfTestOperator, vrfOtherPubKey, true)
	nc, err := loadNetConfig(f.mainnetEnv(vrfEnv))
	if err != nil {
		t.Fatal(err)
	}
	a := newApp(nc.appConfig(), &bytes.Buffer{})
	a.now = func() time.Time { return netNow }
	n := a.readNetwork(t.Context(), nc)
	if len(n.failures()) != 0 {
		t.Fatalf("every source answered: %v", n.failures())
	}
	v := dashView(n)
	if v.Complete {
		t.Error("complete must be false while a line is a defect")
	}
	got := map[string]bool{}
	for _, d := range v.Defects {
		got[d.Source] = d.Reason != ""
	}
	if len(v.Defects) != 3 || !got["height"] || !got["seed"] || !got["vrf key"] {
		t.Errorf("defects: %+v", v.Defects)
	}
	for _, l := range v.Lines {
		marked := l.Defect != ""
		want := l.Name == "height" || l.Name == "seed" || l.Name == "vrf key"
		if marked != want {
			t.Errorf("line %q: defect %q", l.Name, l.Defect)
		}
		if l.Unknown {
			t.Errorf("line %q is unknown on a network where every source answered: %q", l.Name, l.Value)
		}
	}
	// A healthy mainnet is complete although two sources do not apply.
	f2 := newNetFake(t)
	nc2, _ := loadNetConfig(f2.mainnetEnv(nil))
	a2 := newApp(nc2.appConfig(), &bytes.Buffer{})
	a2.now = func() time.Time { return netNow }
	if v := dashView(a2.readNetwork(t.Context(), nc2)); !v.Complete || len(v.Defects) != 0 || len(v.Unreadable) != 0 {
		t.Errorf("a healthy mainnet must be complete: %+v %+v", v.Defects, v.Unreadable)
	}
}

// Every request of the new lines is a GET.
func TestNetworkNewRequestsAreReads(t *testing.T) {
	f := newNetFake(t)
	f.vrfBody(vrfTestOperator, vrfTestPubKey, true)
	f.run(vrfEnv)
	seen := map[string]bool{}
	for _, c := range f.calls {
		if !strings.HasPrefix(c, http.MethodGet+" ") {
			t.Errorf("a request that is not a GET: %s", c)
		}
		seen[c] = true
	}
	if !seen["GET "+seedPath] || !seen["GET "+vrfPath] {
		t.Errorf("the seed and key requests are missing: %v", f.calls)
	}
}
