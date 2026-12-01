package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
)

// The settings of the arrival (R273, R275): stake_max is auto by default (the stake of the role), a number caps it;
// auto_stake is on by default and off only when written so.
func TestSettingsStakeMaxAutoAndAutoStake(t *testing.T) {
	cases := []struct {
		text                 string
		max                  uint64
		stakeAuto, autoStake bool
	}{
		{"", 0, true, true},
		{"stake_max=auto\n", 0, true, true},
		{"stake_max=5000000\n", 5000000, false, true},
		{"auto_stake=off\n", 0, true, false},
		{"auto_stake=on\nstake_max=0\n", 0, false, true},
	}
	for _, c := range cases {
		s, err := Parse("dendra-miner.conf", []byte(c.text))
		if err != nil {
			t.Fatalf("%q: %v", c.text, err)
		}
		if s.StakeMax != c.max || s.StakeAuto != c.stakeAuto || s.AutoStake != c.autoStake {
			t.Fatalf("%q: stake_max %d auto %v, auto_stake %v", c.text, s.StakeMax, s.StakeAuto, s.AutoStake)
		}
	}
	for _, bad := range []string{"stake_max=Auto\n", "stake_max=auto5\n", "auto_stake=yes\n", "auto_stake=\n", "auto_stake=OFF\n"} {
		refusal(t, bad, strings.SplitN(bad, "=", 2)[0])
	}
}

// The network file names the servers a node takes its state sync trust point from, https only and four at most, and
// the account service of a new key; neither is required.
func TestNetworkFileStateSyncAndAccountService(t *testing.T) {
	dir := t.TempDir()
	write := func(text string) {
		if err := os.WriteFile(filepath.Join(dir, "mainnet.conf"), []byte(text), 0644); err != nil {
			t.Fatal(err)
		}
		netsigtest.Sign(t, dir, "mainnet")
	}
	base := "chain_id=dendra-mainnet-1\nnode=https://api.example/rpc\nrelay=https://relay.example\n"
	write(base)
	n, err := LoadNetwork(dir, "mainnet")
	if err != nil || n.StateSyncRPC != nil || n.AccountURL != "" {
		t.Fatal(n, err)
	}
	write(base + "statesync_rpc=https://api.example/rpc/, https://b.example/rpc\naccount_url=https://api.example/account/v1/open\n")
	n, err = LoadNetwork(dir, "mainnet")
	if err != nil || strings.Join(n.StateSyncRPC, "|") != "https://api.example/rpc|https://b.example/rpc" ||
		n.AccountURL != "https://api.example/account/v1/open" {
		t.Fatal(n, err)
	}
	for _, bad := range []string{
		"statesync_rpc=http://api.example/rpc\n",
		// Clear to a local host passes networkURL; a trust point is read over TLS only.
		"statesync_rpc=http://127.0.0.1:26657\n",
		"statesync_rpc=https://a.example,\n",
		"statesync_rpc=https://a.example,https://b.example,https://c.example,https://d.example,https://e.example\n",
		"account_url=ftp://api.example/open\n",
		"account_url=http://api.example/open\n",
	} {
		write(base + bad)
		if _, err := LoadNetwork(dir, "mainnet"); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}
