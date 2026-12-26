//go:build linux

package minerapp

import (
	"strings"
	"testing"
	"time"
)

// The cards that could work with a miner of their own, as deploy/mainnet-miner/card-slots.sh::offer_cards leaves them.
func TestCardOffer(t *testing.T) {
	s := rig(t)
	read := func() string {
		s.install.monitor.invalidate()
		return exchange(s, "GET", "/?view=updates", "", "", "", nil).Body.String()
	}
	updateRecord(t, s.install.root, "cron", "ok", "current", "", time.Now().Add(-time.Hour), 0)
	if body := read(); strings.Contains(body, "Cards without a miner") {
		t.Error("a machine whose cards all work gets an offer")
	}
	const yes = "bash /srv/kit/deploy/mainnet-miner/install.sh --network mainnet --wallet dendra1x --gpus all --yes"
	put(t, s.install.root, ".cards-offered", "cards=GPU-b GPU-c\nmore=2\nstake=Each card locks up to 20 DNDR, the full stake of a miner.\nyes="+yes+"\n")
	body := read()
	for _, want := range []string{"Cards without a miner", "2, each with a miner of its own", "free then decide how many start", "up to 20 DNDR", yes} {
		if !strings.Contains(body, want) {
			t.Errorf("the offer lacks %q", want)
		}
	}
	for _, text := range []string{"more=0\nstake=a\nyes=b\n", "more=-1\nstake=a\nyes=b\n", "more=many\nstake=a\nyes=b\n", "more=65\nstake=a\nyes=b\n", "more=2\nstake=a\n", "more=2\nstake=a\nyes=b\x1b[31m\n"} {
		put(t, s.install.root, ".cards-offered", text)
		if body := read(); strings.Contains(body, "Cards without a miner") {
			t.Errorf("%q is shown as an offer", text)
		}
	}
	find := func(offered int) (card, bool) {
		for _, c := range dashboardCards(dashInput{Now: time.Now(), Update: "current", Offered: offered}) {
			if c.Title == "Other cards" {
				return c, true
			}
		}
		return card{}, false
	}
	if c, ok := find(1); !ok || c.Level != levelWarn || !strings.HasPrefix(c.Text, "One more card is supported") {
		t.Errorf("one card offered: %+v", c)
	}
	if c, ok := find(7); !ok || !strings.HasPrefix(c.Text, "7 more cards are supported") || !strings.Contains(c.Text, "Updates page") {
		t.Errorf("seven cards offered: %+v", c)
	}
	if c, ok := find(0); ok {
		t.Errorf("no card offered: %+v", c)
	}
}
