package judgeseat

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofrs/flock"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
)

type recoveryNode struct {
	declared         uint64
	down             bool
	eligible         bool
	sends            []string
	declarationReads int
}

func (n *recoveryNode) NodeFlags() []string { return nil }
func (n *recoveryNode) Run(args ...string) presence.Answer {
	if args[len(args)-1] == "--help" {
		return runner(nil)(args...)
	}
	if len(args) > 2 && args[2] == ReadVerb {
		n.declarationReads++
	}
	if n.down {
		return presence.Answer{Ran: true, Code: 1}
	}
	var out string
	switch {
	case args[0] == "status":
		out = `{"sync_info":{"latest_block_height":"300"}}`
	case args[2] == "params":
		out = `{"params":{"judge_missed_draws_max":"1"}}`
	case n.eligible:
		out = fmt.Sprintf(`{"declared":true,"declared_height":"%d"}`, n.declared)
	case n.declared > 0:
		out = fmt.Sprintf(`{"declared":true,"declared_height":"%d","missed_draws":"1"}`, n.declared)
	default:
		out = "{}"
	}
	return presence.Answer{Out: out, Ran: true}
}
func (n *recoveryNode) Tx(_ string, pos, _ []string) (string, error) {
	n.sends = append(n.sends, pos[1])
	n.declared++
	return "sent", nil
}
func (n *recoveryNode) Fate(string) (uint64, bool) { return n.declared, true }

func TestHeldSeatNeedsObservedRecovery(t *testing.T) {
	for _, cause := range []string{"relay", "node"} {
		t.Run(cause, func(t *testing.T) {
			n := &recoveryNode{declared: 100}
			ready := ReadyYes
			reads := 0
			s := Seat{ID: "juror", Chain: n, CLI: &presence.KitCLI{Run: n.Run}, Relay: func() (Ready, string) { reads++; return ready, "probe" }, Ready: func() (Ready, string) { return ReadyYes, "ready" }}
			now := time.Unix(100, 0)
			turn := func(d time.Duration) string {
				now = now.Add(d)
				return s.Turn(now, presence.EpochApplied, true, false, true)
			}
			if turn(0) != "true" {
				t.Fatal("the first exclusion was not recovered")
			}
			if turn(TurnEvery) != "" {
				t.Fatal("a repeated miss cleared itself")
			}
			if cause == "relay" {
				ready = ReadyUnknown
			} else {
				n.down = true
			}
			if turn(TurnEvery) != "" {
				t.Fatal("declared during outage")
			}
			if turn(2*TurnEvery) != "" {
				t.Fatal("declared during continuing outage")
			}
			before := reads
			n.down = false
			ready = ReadyYes
			if turn(time.Second) != "" || reads != before {
				t.Fatal("ignored the retry delay")
			}
			if turn(6*TurnEvery) != "true" || len(n.sends) != 2 {
				t.Fatalf("still held after %s recovered: sends %v", cause, n.sends)
			}
			if turn(6*TurnEvery) != "" {
				t.Fatal("old outage cleared a new missed draw")
			}
		})
	}
}

func TestHeldProbeBacksOff(t *testing.T) {
	n := &recoveryNode{declared: 100}
	count := 0
	s := Seat{ID: "juror", Chain: n, CLI: &presence.KitCLI{Run: n.Run}, Relay: func() (Ready, string) { return ReadyYes, "relay" }, Ready: func() (Ready, string) { count++; return ReadyYes, "ready" }}
	start := time.Unix(100, 0)
	for i := 0; i <= 4; i++ {
		s.Turn(start.Add(time.Duration(i)*TurnEvery), presence.EpochApplied, true, false, true)
	}
	if count != 4 {
		t.Fatalf("readiness probes = %d, want 4 at turns 0, 1, 2 and 4", count)
	}
}

func TestDeclarationRequiresReadableRelay(t *testing.T) {
	n := &recoveryNode{}
	ready := ReadyUnknown
	s := Seat{ID: "juror", Chain: n, CLI: &presence.KitCLI{Run: n.Run}, Relay: func() (Ready, string) { return ready, "relay" },
		Ready: func() (Ready, string) { return ReadyYes, "model ready" }}
	turn := func(i int, drain bool) string {
		return s.Turn(time.Unix(100, 0).Add(time.Duration(i)*TurnEvery), presence.EpochApplied, true, drain, true)
	}
	if turn(0, false) != "" {
		t.Fatal("declared before the relay was readable")
	}
	ready = ReadyYes
	if turn(1, false) != "true" {
		t.Fatal("did not declare after recovery")
	}
	ready = ReadyNo
	if turn(2, true) != "false" || strings.Join(n.sends, ",") != "true,false" {
		t.Fatalf("drain sends %v", n.sends)
	}
}

// A relay that cannot be read holds every declaration, whatever the reading of its route: the seat reads the relay
// itself, over HTTP (RelayReady), not through a stub. The two cases are a first declaration (the chain holds none)
// and the return of an excluded judge (the chain holds one the draws no longer pick).
func TestRelayOutageOnTheWireHoldsEveryDeclaration(t *testing.T) {
	const (
		unavailable = iota
		refused
		garbage
		statusPage
		served
	)
	for _, start := range []struct {
		name     string
		declared uint64
	}{{"first declaration", 0}, {"excluded judge returns", 100}} {
		t.Run(start.name, func(t *testing.T) {
			var mode, probes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/reveal/judge-readiness" {
					t.Errorf("the seat read %s, not the reveal route", r.URL.Path)
				}
				probes.Add(1)
				switch mode.Load() {
				case unavailable:
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"error":"unavailable"}`))
				case refused:
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"error":"forbidden"}`))
				case garbage:
					_, _ = w.Write([]byte("not JSON"))
				case statusPage:
					_, _ = w.Write([]byte(`{"status":"ok"}`))
				default:
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"error":"not found"}`))
				}
			}))
			defer srv.Close()
			n := &recoveryNode{declared: start.declared}
			s := Seat{ID: "juror", Chain: n, CLI: &presence.KitCLI{Run: n.Run},
				Relay: func() (Ready, string) { return RelayReady(srv.URL) },
				Ready: func() (Ready, string) { return ReadyYes, "the judge answers" }}
			now := time.Unix(100, 0)
			turn := func() string {
				now = now.Add(TurnEvery)
				return s.Turn(now, presence.EpochApplied, true, false, true)
			}
			for _, outage := range []struct {
				mode int32
				name string
			}{{unavailable, "HTTP 503"}, {refused, "HTTP 403"}, {garbage, "an answer that is not JSON"},
				{statusPage, "a status page on an unknown route"}} {
				mode.Store(outage.mode)
				before := probes.Load()
				if got := turn(); got != "" || len(n.sends) != 0 {
					t.Fatalf("%s: declared (%q, sends %v) over a relay that cannot be read", outage.name, got, n.sends)
				}
				if probes.Load() == before {
					t.Fatalf("%s: the relay was not read this turn", outage.name)
				}
			}
			mode.Store(served)
			if got := turn(); got != "true" || strings.Join(n.sends, ",") != "true" {
				t.Fatalf("the relay reads again and nothing was declared: %q, sends %v", got, n.sends)
			}
		})
	}
}

func TestFirstDeclarationWaitsForJudgeReadiness(t *testing.T) {
	n := &recoveryNode{}
	ready := ReadyNo
	s := Seat{ID: "juror", Chain: n, CLI: &presence.KitCLI{Run: n.Run},
		Relay: func() (Ready, string) { return ReadyYes, "relay ready" },
		Ready: func() (Ready, string) { return ready, "judge model readiness" }}
	start := time.Unix(100, 0)
	s.Turn(start, presence.EpochApplied, true, false, true)
	if len(n.sends) != 0 {
		t.Fatalf("declared before the judge could answer: %v", n.sends)
	}
	ready = ReadyYes
	s.Turn(start.Add(10*time.Second), presence.EpochApplied, true, false, true)
	if strings.Join(n.sends, ",") != "true" {
		t.Fatalf("the ready judge did not declare: %v", n.sends)
	}
	n.declared = 0
	s.Wake()
	for i, reading := range []Ready{ReadyNo, ReadyYes, ReadyNo, ReadyYes} {
		ready = reading
		s.Turn(start.Add(time.Duration(i+2)*10*time.Second), presence.EpochApplied, true, false, true)
	}
	if len(n.sends) != 1 {
		t.Fatalf("readiness changes repeated the declaration too early: %v", n.sends)
	}
	ready = ReadyYes
	s.Turn(start.Add(20*time.Second+TurnEvery), presence.EpochApplied, true, false, true)
	if strings.Join(n.sends, ",") != "true,true" {
		t.Fatalf("the ready judge did not retry at the usual interval: %v", n.sends)
	}
}

func TestFirstDeclarationRechecksReadinessOnWake(t *testing.T) {
	n := &recoveryNode{}
	wake := false
	yes := func() (Ready, string) { return ReadyYes, "ready" }
	s := Seat{ID: "juror", Chain: n, CLI: &presence.KitCLI{Run: n.Run}, Relay: yes,
		Ready: func() (Ready, string) {
			if wake && n.declarationReads == 1 {
				return ReadyYes, "ready"
			}
			return ReadyNo, "judge stopped"
		}}
	start := time.Unix(100, 0)
	s.Turn(start, presence.EpochApplied, true, false, true)
	wake = true
	s.Turn(start.Add(10*time.Second), presence.EpochApplied, true, false, true)
	if n.declarationReads != 2 || len(n.sends) != 0 {
		t.Fatalf("after the judge stopped during the wake, saw %d declaration reads and sends %v", n.declarationReads, n.sends)
	}
}

func TestHeldNodeProbeBacksOffAndCaps(t *testing.T) {
	n := &recoveryNode{declared: 100}
	yes := func() (Ready, string) { return ReadyYes, "ready" }
	s := Seat{ID: "juror", Chain: n, CLI: &presence.KitCLI{Run: n.Run}, Relay: yes, Ready: yes}
	now := time.Unix(100, 0)
	turn := func(i int) { s.Turn(now.Add(time.Duration(i)*TurnEvery), presence.EpochApplied, true, false, true) }
	turn(0)
	turn(1)
	n.down = true
	before := n.declarationReads
	for i := 2; i <= 20; i++ {
		turn(i)
	}
	if got := n.declarationReads - before; got != 5 {
		t.Fatalf("unavailable node probed %d times, want 5 at turns 2, 4, 8, 14 and 20", got)
	}
}

func TestHealthyDeclarationEndsAnEarlierNodeOutage(t *testing.T) {
	n := &recoveryNode{declared: 100}
	yes := func() (Ready, string) { return ReadyYes, "ready" }
	s := Seat{ID: "juror", Chain: n, CLI: &presence.KitCLI{Run: n.Run}, Relay: yes, Ready: yes}
	turn := func(i int) string {
		return s.Turn(time.Unix(100, 0).Add(time.Duration(i)*TurnEvery), presence.EpochApplied, true, false, true)
	}
	if turn(0) != "true" {
		t.Fatal("initial exclusion was not recovered")
	}
	n.down = true
	turn(1)
	n.down, n.eligible = false, true
	turn(2)
	n.eligible = false
	if turn(3) != "" {
		t.Fatal("an old node outage cleared a later missed draw")
	}
}

func TestHeldSeatRecoversWhenRegistrationAlsoGoesUnread(t *testing.T) {
	for _, down := range []bool{false, true} {
		t.Run(fmt.Sprintf("node_down_%t", down), func(t *testing.T) {
			n := &recoveryNode{declared: 100}
			yes := func() (Ready, string) { return ReadyYes, "ready" }
			s := Seat{ID: "juror", Chain: n, CLI: &presence.KitCLI{Run: n.Run}, Relay: yes, Ready: yes}
			turn := func(i int, registered bool) string {
				return s.Turn(time.Unix(100, 0).Add(time.Duration(i)*TurnEvery), presence.EpochApplied, true, false, registered)
			}
			if turn(0, true) != "true" || turn(1, true) != "" {
				t.Fatal("initial declarations do not establish a held seat")
			}
			n.down = down
			if turn(2, false) != "" {
				t.Fatal("declared without registration")
			}
			n.down = false
			if got := turn(6, true); (got == "true") != down {
				t.Fatalf("return after registration recovered = %q, node outage = %t", got, down)
			}
		})
	}
}

func TestRecoveryBetweenProbes(t *testing.T) {
	n := &recoveryNode{declared: 100}
	yes := func() (Ready, string) { return ReadyYes, "ready" }
	s := Seat{ID: "juror", Chain: n, CLI: &presence.KitCLI{Run: n.Run}, Relay: yes, Ready: yes}
	start := time.Unix(100, 0)
	turn := func(i int) string {
		return s.Turn(start.Add(time.Duration(i)*TurnEvery), presence.EpochApplied, true, false, true)
	}
	if turn(0) != "true" {
		t.Fatal("first exclusion was not recovered")
	}
	n.eligible = true
	if turn(1) != "" {
		t.Fatal("fresh declaration was sent twice")
	}
	// A draw closes unanswered during an outage entirely between two probes.
	n.eligible = false
	for i := 2; i <= 20; i++ {
		if turn(i) == "true" {
			if i < 6 {
				t.Fatalf("retried a repeated exclusion too soon at turn %d", i)
			}
			return
		}
	}
	t.Fatal("second exclusion persists after twenty healthy turns")
}

func TestUpdateWithdrawsUntilInstallerUnlocks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jury-lock")
	const token = "12345678-1234-1234-1234-123456789012"
	if err := os.WriteFile(path, []byte(token), 0644); err != nil {
		t.Fatal(err)
	}
	lock := flock.New(path)
	if err := lock.Lock(); err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	n := &recoveryNode{declared: 100}
	yes := func() (Ready, string) { return ReadyYes, "ready" }
	s := Seat{ID: "juror", Chain: n, CLI: &presence.KitCLI{Run: n.Run}, Relay: yes, Ready: yes}
	task := Task{Seat: &s, Epoch: &presence.Epoch{Acting: presence.EpochApplied}, Drain: &Drain{Dir: dir}, Role: true}
	t.Setenv("DENDRA_JUDGE_UPDATE_LOCK", path)
	now := time.Now()
	task.Pass(now, true)
	task.Pass(now.Add(TurnEvery), true)
	if strings.Join(n.sends, ",") != "false" {
		t.Fatalf("declarations during install = %v", n.sends)
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	n.declared = 0
	if task.Pass(now.Add(2*TurnEvery), true) != "true" {
		t.Fatal("judge did not return after unlock")
	}
}
