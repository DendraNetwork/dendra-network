//go:build linux

package minerapp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDumpPagesForTheBrowserCheck writes the rendered pages and the two assets under DENDRA_PAGES_DIR, for the
// six-width browser check run from outside the repository. It does nothing when the variable is unset.
func TestDumpPagesForTheBrowserCheck(t *testing.T) {
	dir := os.Getenv("DENDRA_PAGES_DIR")
	if dir == "" {
		t.Skip("DENDRA_PAGES_DIR is not set")
	}
	s := captureRig(t, 4)
	doc := fmt.Sprintf(stakeDoc, operator, operator, true, "99980000", "500000000")
	doc = strings.Replace(doc, "dm1card-b", "atlas-g1", 1)
	put(t, slotDir(s), "stake-read", `{"auto_stake":{"mode":"target","target_udndr":625000000},`+doc[1:])
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	for _, tc := range []struct {
		name    string
		offsets []int
		restart bool
	}{
		{"empty", nil, false}, {"two", []int{-1, 0}, false}, {"gap", []int{-7, -6, -2, -1, 0}, false}, {"reset", []int{-1, 0}, true}, {"30-days", nil, false},
	} {
		c := captureRig(t, 1)
		if tc.name == "30-days" {
			for n := -30; n <= 0; n++ {
				tc.offsets = append(tc.offsets, n)
			}
		}
		pay := map[int]uint64{}
		for k, offset := range tc.offsets {
			pay[-offset] = uint64(1230000 + k*k*13121)
		}
		if len(pay) > 0 {
			credit(&c.install.history, 0, "atlas-g0", "23450000", pay)
		}
		if tc.restart {
			c.install.history.Slots[0].MissedFrom, c.install.history.Slots[0].MissedTo = now.Unix()-50000, now.Unix()-40000
		}
		write("earnings-"+tc.name+".html", exchange(c, "GET", "/?view=earnings", "", "", "", nil).Body.String())
	}
	partial := sampleRig(t, 4, false)
	put(t, filepath.Join(partial.install.root, "gpu", "3"), "inspect", "unreadable")
	for _, srv := range []*server{s, partial} {
		for slot := range 4 {
			id := fmt.Sprintf("atlas-g%d", slot)
			pay := map[int]uint64{}
			for k := range 9 {
				pay[8-k] = uint64(123421*(slot+1) + k*k*30017)
			}
			credit(&srv.install.history, slot, id, "12835678", pay)
		}
	}
	joint := captureRig(t, 4)
	now = time.Now().UTC()
	for slot := range 4 {
		named := &ledger{From: 1, To: 9, Start: now.Unix() - 3*day, At: now.Unix()}
		if slot == 0 {
			named.Days = []ledgerDay{{now.Unix()/day - 1, 509976, 81}}
		}
		joint.install.history.add(slot, fmt.Sprintf("atlas-g%d", slot), paid{Balance: "9611913", Wallet: payee, Miners: 4, Ledger: named})
	}
	joint.install.history.addWallet(payee, &ledger{From: 1, To: 9, Start: now.Unix() - 3*day, At: now.Unix(), Days: []ledgerDay{{now.Unix()/day - 1, 48000, 4}, {now.Unix() / day, 36000, 3}}})
	write("rig-shared.html", exchange(joint, "GET", "/", "", "", "", nil).Body.String())
	write("earnings-shared.html", exchange(joint, "GET", "/?slot=1&view=earnings", "", "", "", nil).Body.String())
	cookie, tab := login(t, joint)
	write("logs-unlocked.html", exchange(joint, "GET", "/?view=logs", "", cookie, tab, nil).Body.String())
	write("rig-unread.html", exchange(partial, "GET", "/", "", "", "", nil).Body.String())
	write("rig.html", exchange(s, "GET", "/", "", "", "", nil).Body.String())
	for k := range 4 {
		write(fmt.Sprintf("g%d.html", k), exchange(s, "GET", fmt.Sprintf("/?slot=%d", k), "", "", "", nil).Body.String())
	}
	for _, view := range []string{"status", "earnings", "logs", "updates", "stake"} {
		slot := "0"
		if view == "stake" {
			slot = "1"
		}
		write(view+".html", exchange(s, "GET", "/?slot="+slot+"&view="+view, "", "", "", nil).Body.String())
	}
	put(t, slotDir(s), "stake-read", strings.Replace(fmt.Sprintf(stakeDoc, owner, operator, false, "0", "0"), "dm1card-b", "atlas-g1", 1))
	write("stake-owner.html", exchange(s, "GET", "/?slot=1&view=stake", "", "", "", nil).Body.String())
	for _, filter := range []string{"jobs", "warnings", "updates"} {
		write("logs-"+filter+".html", exchange(s, "GET", "/?view=logs&filter="+filter, "", "", "", nil).Body.String())
	}
	for _, n := range []int{1, 16} {
		write(fmt.Sprintf("rig-%d.html", n), exchange(captureRig(t, n), "GET", "/", "", "", "", nil).Body.String())
	}
	for name, last := range map[string]string{
		"on":      lastSearch("on", "", "Web search: on. To turn it off: "+typedSearch+"off"),
		"failed":  lastSearch("failed", "a", "Web search: did not start. Docker said: failed to register layer: write /var/lib/docker/overlay2/"+strings.Repeat("0123456789abcdef", 4)+"/diff: no space left on device. The next daily visit tries again. To try now: "+typedSearch+"retry"),
		"missing": "",
	} {
		c := captureRig(t, 1)
		w := &searchWorld{}
		if name == "on" {
			w = &searchWorld{id: searcherID, status: answering}
		}
		w.in(c)
		env, _ := os.ReadFile(filepath.Join(c.install.root, ".env"))
		put(t, c.install.root, ".env", string(env)+"\nDENDRA_WSL_DISTRO=Ubuntu-24.04\nDENDRA_KIT_DIR=/srv/miner/dendra-miner/releases/v1.1.0/deploy/mainnet-miner\n")
		if last != "" {
			put(t, c.install.root, "web-search.last", last)
		}
		write("search-"+name+".html", exchange(c, "GET", "/", "", "", "", nil).Body.String())
	}
	for _, name := range []string{"app.css", "app.js"} {
		write(name, exchange(s, "GET", "/"+name, "", "", "", nil).Body.String())
	}
}

// Keep the large integer stress case out of the screenshots.
func captureRig(t *testing.T, n int) *server {
	s := sampleRig(t, n, n == 4)
	run := s.install.run
	s.install.run = func(ctx context.Context, a ...string) ([]byte, error) {
		if a[len(a)-1] == "app-releases" {
			return fmt.Appendf(nil, `{"id":"atlas-g0","amount":"827412","due":%d}`, time.Now().Add(24*time.Hour).Unix()), nil
		}
		if strings.Contains(strings.Join(a, " "), "block-results") {
			return fmt.Appendf(nil, `{"height":"48","txs_results":null,"finalize_block_events":[
 {"type":"held_pay_paid","attributes":[{"key":"miner_id","value":"atlas-g0"},{"key":"recipient","value":%q},{"key":"amount_udndr","value":"314251"}]},
 {"type":"held_pay_queued","attributes":[{"key":"miner_id","value":"atlas-g0"},{"key":"amount_udndr","value":"112000"},{"key":"completion_time","value":"%d"}]}]}`, operator, time.Now().Add(48*time.Hour).Unix()), nil
		}
		return run(ctx, a...)
	}
	return s
}
