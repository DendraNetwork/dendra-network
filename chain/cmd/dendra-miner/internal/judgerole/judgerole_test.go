package judgerole

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDecideTable(t *testing.T) {
	floor := ptr(32)
	cases := []struct {
		name string
		in   Input
		want Role
	}{
		{"gate false", Input{Gate: GateFalse, Record: RecordAbsent, DiskGB: ptr(99), FloorGB: floor, Survey: SurveyOnDemand}, Off},
		// The second declared difference with join.sh: its mute-seat guard (run_miner, "This node was a judge and
		// you are re-running without --judge") refuses to go on and asks the operator; the miner has nobody to ask,
		// and keeping the declaration without running the judge would be that mute seat. Off withdraws, as join.sh
		// does once the operator accepts (DENDRA_ACCEPT_MUTE_SEAT=1, JUDGE=0).
		{"gate false, a seat taken", Input{Gate: GateFalse, Record: RecordOn, DiskGB: ptr(99), FloorGB: floor, Survey: SurveyOnDemand}, Off},
		{"gate unknown", Input{Gate: GateUnknown, Record: RecordAbsent, DiskGB: ptr(99), FloorGB: floor, Survey: SurveyOnDemand}, Unread},
		{"gate unknown, a seat taken", Input{Gate: GateUnknown, Record: RecordOn, DiskGB: ptr(99), FloorGB: floor, Survey: SurveyOnDemand}, Unread},
		{"gate not even a word", Input{Gate: "", Record: RecordOn, DiskGB: ptr(99), FloorGB: floor, Survey: SurveyOnDemand}, Unread},
		{"everything read and enough", Input{Gate: GateTrue, Record: RecordAbsent, DiskGB: ptr(32), FloorGB: floor, Survey: SurveyOnDemand}, On},
		{"resident", Input{Gate: GateTrue, Record: RecordOff, DiskGB: ptr(40), FloorGB: floor, Survey: SurveyResident}, On},
		{"disk unread, first seat", Input{Gate: GateTrue, Record: RecordAbsent, DiskGB: nil, FloorGB: floor, Survey: SurveyOnDemand}, Unread},
		{"disk unread, a seat taken", Input{Gate: GateTrue, Record: RecordOn, DiskGB: nil, FloorGB: floor, Survey: SurveyOnDemand}, On},
		{"floor unread, first seat", Input{Gate: GateTrue, Record: RecordAbsent, DiskGB: ptr(99), FloorGB: nil, Survey: SurveyOnDemand}, Unread},
		{"disk below, first seat", Input{Gate: GateTrue, Record: RecordAbsent, DiskGB: ptr(31), FloorGB: floor, Survey: SurveyOnDemand}, Off},
		{"disk below, previously off", Input{Gate: GateTrue, Record: RecordOff, DiskGB: ptr(31), FloorGB: floor, Survey: SurveyOnDemand}, Off},
		{"disk below, a seat taken", Input{Gate: GateTrue, Record: RecordOn, DiskGB: ptr(0), FloorGB: floor, Survey: SurveyOnDemand}, On},
		{"survey impossible, first seat", Input{Gate: GateTrue, Record: RecordAbsent, DiskGB: ptr(99), FloorGB: floor, Survey: SurveyImpossible}, Off},
		{"survey impossible, a seat taken", Input{Gate: GateTrue, Record: RecordOn, DiskGB: ptr(99), FloorGB: floor, Survey: SurveyImpossible}, On},
		{"survey unknown, first seat", Input{Gate: GateTrue, Record: RecordAbsent, DiskGB: ptr(99), FloorGB: floor, Survey: SurveyUnknown}, Unread},
		{"survey unknown, a seat taken", Input{Gate: GateTrue, Record: RecordOn, DiskGB: ptr(99), FloorGB: floor, Survey: SurveyUnknown}, On},
		{"survey not even a word, first seat", Input{Gate: GateTrue, Record: RecordAbsent, DiskGB: ptr(99), FloorGB: floor, Survey: ""}, Unread},
		// The first step that does not let the seat through decides: a disk below the floor is off whatever the
		// survey could not read, and a disk that was not read is unread whatever the survey says.
		{"disk below and survey unknown", Input{Gate: GateTrue, Record: RecordAbsent, DiskGB: ptr(1), FloorGB: floor, Survey: SurveyUnknown}, Off},
		{"disk unread and survey impossible", Input{Gate: GateTrue, Record: RecordAbsent, DiskGB: nil, FloorGB: floor, Survey: SurveyImpossible}, Unread},
	}
	for _, c := range cases {
		if got, why := Decide(c.in); got != c.want || why == "" {
			t.Errorf("%s: %s (%q), want %s", c.name, got, why, c.want)
		}
	}
	// A floor that is not read says so, by its name: the disk's own reason is empty then.
	if _, why := Decide(Input{Gate: GateTrue, Record: RecordAbsent, DiskGB: ptr(99), Survey: SurveyOnDemand}); !strings.Contains(why, FloorEnv) {
		t.Errorf("an unread floor: %q does not name %s", why, FloorEnv)
	}
}

// A record that exists and cannot be read is neither a first seat nor a taken one: where the decision depends on
// it, nothing is read, so no declaration is withdrawn on a guess; where it does not, the decision stands.
func TestDecideWithAnUnreadableRecord(t *testing.T) {
	ok := Input{Gate: GateTrue, Record: RecordUnreadable, DiskGB: ptr(99), FloorGB: ptr(32), Survey: SurveyOnDemand}
	if got, _ := Decide(ok); got != On {
		t.Fatalf("everything passes, the record does not matter: %s", got)
	}
	for name, mutate := range map[string]func(*Input){
		"disk unread":       func(i *Input) { i.DiskGB = nil },
		"floor unread":      func(i *Input) { i.FloorGB = nil },
		"disk below":        func(i *Input) { i.DiskGB = ptr(1) },
		"survey impossible": func(i *Input) { i.Survey = SurveyImpossible },
		"survey unknown":    func(i *Input) { i.Survey = SurveyUnknown },
		"gate unknown":      func(i *Input) { i.Gate = GateUnknown },
	} {
		in := ok
		mutate(&in)
		if got, why := Decide(in); got != Unread || !strings.Contains(why, "unreadable") && name != "gate unknown" {
			t.Errorf("%s: %s (%s), want unread", name, got, why)
		}
	}
	in := ok
	in.Gate = GateFalse
	if got, _ := Decide(in); got != Off {
		t.Fatalf("a gate that says no is off, whatever the record: %s", got)
	}
}

func TestRecordRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := RecordPath(filepath.Join(dir, "state", "status.json"), "miner-7")
	if filepath.Base(path) != "judge-role-miner-7.json" || filepath.Dir(path) != filepath.Join(dir, "state") {
		t.Fatalf("record path %s", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if rec, _ := ReadRecord(path); rec != RecordAbsent {
		t.Fatalf("no file: %s", rec)
	}
	for _, role := range []Role{On, Off, On} {
		if err := WriteRecord(path, role, time.Unix(1700000000, 0)); err != nil {
			t.Fatal(err)
		}
		want := RecordOn
		if role == Off {
			want = RecordOff
		}
		if rec, why := ReadRecord(path); rec != want {
			t.Fatalf("wrote %s, read %s (%s)", role, rec, why)
		}
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("record mode %v (%v)", st, err)
		}
	}
	if _, err := os.Stat(path + ".tmp"); err == nil {
		t.Fatal("the temporary file of the write was left")
	}
	// An unread role is never written, and leaves the record as it was.
	if err := WriteRecord(path, Unread, time.Now()); err == nil {
		t.Fatal("an unread role was recorded")
	}
	if rec, _ := ReadRecord(path); rec != RecordOn {
		t.Fatalf("a refused write changed the record: %s", rec)
	}
}

func TestReadRecordNeverReadsAGuess(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"empty":          "",
		"not json":       "role=on\n",
		"an array":       `["on"]`,
		"a string":       `"on"`,
		"no schema":      `{"role":"on"}`,
		"other schema":   `{"schema":2,"role":"on"}`,
		"no role":        `{"schema":1}`,
		"another role":   `{"schema":1,"role":"unread"}`,
		"role is a bool": `{"schema":1,"role":true}`,
		"truncated":      `{"schema":1,"role":"o`,
		"text around":    `# judge role: on` + "\n" + `{"schema":1,"role":"on"}`,
	} {
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-")+".json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if rec, why := ReadRecord(path); rec != RecordUnreadable || why == "" {
			t.Errorf("%s: %s (%q), want unreadable", name, rec, why)
		}
	}
	// A directory where the file should be cannot be read, and is not absent.
	sub := filepath.Join(dir, "dir.json")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if rec, _ := ReadRecord(sub); rec != RecordUnreadable {
		t.Fatalf("a directory: %s", rec)
	}
}

func TestGateOptionsMatchTheirShellReading(t *testing.T) {
	ram := func(n int64) *int64 { return &n }
	cases := []struct {
		name string
		ram  *int64
		env  map[string]string
		want Gate
	}{
		{"default floor, just under", ram(25999), nil, GateFalse},
		{"default floor, at it", ram(26000), nil, GateTrue},
		{"floor raised", ram(29999), map[string]string{MinRAMEnv: "30000"}, GateFalse},
		{"floor lowered to the hard floor", ram(24000), map[string]string{MinRAMEnv: "24000"}, GateTrue},
		{"floor lowered under the hard floor", ram(23999), map[string]string{MinRAMEnv: "20000"}, GateFalse},
		{"floor lowered under the hard floor, at it", ram(24000), map[string]string{MinRAMEnv: "20000"}, GateTrue},
		{"floor that is no number is the hard floor", ram(24000), map[string]string{MinRAMEnv: "abc"}, GateTrue},
		{"empty floor is the default", ram(25999), map[string]string{MinRAMEnv: ""}, GateFalse},
		{"a model off the list", ram(30000), map[string]string{ModelEnv: "qwen3:4b"}, GateFalse},
		{"the other model of the list", ram(30000), map[string]string{ModelEnv: "mistral-nemo"}, GateTrue},
		{"an allow-list that narrows away the default", ram(30000), map[string]string{AllowlistEnv: "mistral-nemo"}, GateFalse},
		{"an allow-list that names only what the project has not validated", ram(30000), map[string]string{AllowlistEnv: "qwen3:4b," + DefaultModel + "x"}, GateFalse},
		{"an allow-list cannot widen the list", ram(30000), map[string]string{AllowlistEnv: "qwen3:4b", ModelEnv: "qwen3:4b"}, GateFalse},
	}
	for _, c := range cases {
		if got, why := ReadGate(c.ram, envGetter(c.env)); got != c.want || why == "" {
			t.Errorf("%s: %s (%s), want %s", c.name, got, why, c.want)
		}
	}
}

func TestCeilGiBRoundsUpAsDfDoes(t *testing.T) {
	for in, want := range map[uint64]int64{0: 0, 1: 1, 1<<30 - 1: 1, 1 << 30: 1, 1<<30 + 1: 2, 32 << 30: 32, 32<<30 + 1: 33} {
		if got := ceilGiB(in); got != want {
			t.Errorf("%d bytes: %d GiB, want %d", in, got, want)
		}
	}
}

// Under WSL the disk join.sh reads is the Windows drive: the container does not see it, so it is not read.
func TestDiskGBUnderWSLIsUnread(t *testing.T) {
	dir := t.TempDir()
	wsl := fakeHost(t, fullMeminfo, "Linux version 5.15.0-microsoft-standard-WSL2")
	if d, why := DiskGB(wsl, dir); d != nil || why == "" {
		t.Fatalf("under WSL the disk was read as %s", show(d))
	}
	plain := fakeHost(t, fullMeminfo, "Linux version 6.8.0")
	if d, why := DiskGB(plain, dir); d == nil || why != "" {
		t.Fatalf("off WSL the disk was not read: %s", why)
	}
	if d, _ := DiskGB(plain, ""); d != nil {
		t.Fatal("no volume named was read as a disk")
	}
	if d, _ := DiskGB(plain, filepath.Join(dir, "missing")); d != nil {
		t.Fatal("a volume that is not there was read as a disk")
	}
}

func TestEngineAnswers(t *testing.T) {
	serve := func(h http.HandlerFunc) string {
		s := httptest.NewServer(h)
		t.Cleanup(s.Close)
		return s.URL
	}
	ok := serve(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/version" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"version":"0.34.4"}`))
	})
	if up, why := EngineAnswers(ok + "/"); !up {
		t.Fatalf("a running engine: %s", why)
	}
	for name, url := range map[string]string{
		"an error": serve(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", 500) }),
		"an error that carries a version": serve(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(503)
			_, _ = w.Write([]byte(`{"version":"0.34.4"}`))
		}),
		"not json":      serve(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("<html>")) }),
		"another route": serve(http.NotFound),
		"no endpoint":   "",
		"a closed port": "http://127.0.0.1:1",
	} {
		if up, why := EngineAnswers(url); up || why == "" {
			t.Errorf("%s: read as up (%q)", name, why)
		}
	}
	// An engine that does not answer within the bound is not up.
	hang := make(chan struct{})
	slow := serve(func(w http.ResponseWriter, r *http.Request) { <-hang })
	defer close(hang)
	old := engineTimeout
	engineTimeout = 100 * time.Millisecond
	defer func() { engineTimeout = old }()
	start := time.Now()
	if up, _ := EngineAnswers(slow); up || time.Since(start) > 3*time.Second {
		t.Fatalf("a silent engine: up %v after %s", up, time.Since(start))
	}
}

func TestReaderReadsTheHost(t *testing.T) {
	dir := t.TempDir()
	rec := filepath.Join(dir, "judge-role-m.json")
	enough := strings.Replace(fullMeminfo, "32768999", "32768000", 1)
	env := map[string]string{ModelsDirEnv: dir, FloorEnv: "0"}
	engine := func(up bool) func() (bool, string) {
		return func() (bool, string) {
			if up {
				return true, ""
			}
			return false, "the judge engine at http://x did not answer /api/version"
		}
	}
	read := func(meminfo, version string, env map[string]string, e func() (bool, string)) Result {
		return (&Reader{Root: fakeHost(t, meminfo, version), Getenv: envGetter(env), RecordPath: rec, Engine: e}).Read()
	}
	// A first seat on a machine that can judge: the container does not see the judge engine's share, which join.sh
	// measures and which can leave no room, so the survey keeps it unread, never on.
	if r := read(enough, "Linux 6.8", env, engine(true)); r.Role != Unread || r.Gate != GateTrue || !strings.Contains(r.Why, EngineShareUnseen) {
		t.Fatalf("a first seat on a machine that can judge: %+v", r)
	}
	// A seat already taken goes on, as join.sh keeps it on demand.
	if err := WriteRecord(rec, On, time.Now()); err != nil {
		t.Fatal(err)
	}
	if r := read(enough, "Linux 6.8", env, engine(true)); r.Role != On || r.Gate != GateTrue {
		t.Fatalf("a seat taken on a machine that can judge: %+v", r)
	}
	// The engine does not answer: the role is unread, not off.
	if r := read(enough, "Linux 6.8", env, engine(false)); r.Role != Unread || !strings.Contains(r.Why, "judge engine") {
		t.Fatalf("a silent engine: %+v", r)
	}
	// RAM unread: the gate decides nothing.
	if r := read("-", "Linux 6.8", env, engine(true)); r.Role != Unread || r.Gate != GateUnknown {
		t.Fatalf("no meminfo: %+v", r)
	}
	os.Remove(rec)
	// Under WSL the disk is not read: a first seat is unread, a seat already taken goes on.
	wsl := "Linux version 5.15.0-microsoft-standard-WSL2"
	if r := read(enough, wsl, env, engine(true)); r.Role != Unread {
		t.Fatalf("WSL, first seat: %+v", r)
	}
	if err := WriteRecord(rec, On, time.Now()); err != nil {
		t.Fatal(err)
	}
	if r := read(enough, wsl, env, engine(true)); r.Role != On {
		t.Fatalf("WSL, seat taken: %+v", r)
	}
	// An unreadable record, where the decision depends on it: unread, and the record's own reason is given.
	if err := os.WriteFile(rec, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := read(enough, wsl, env, engine(true)); r.Role != Unread || !strings.Contains(r.Why, "record") {
		t.Fatalf("WSL, unreadable record: %+v", r)
	}
	// A gate that says no is off, a record unreadable or not.
	small := strings.Replace(fullMeminfo, "32768999", "8000000", 1)
	if r := read(small, "Linux 6.8", env, engine(true)); r.Role != Off || r.Gate != GateFalse {
		t.Fatalf("a small machine: %+v", r)
	}
	// A floor above the disk: off for a first seat.
	os.Remove(rec)
	if r := read(enough, "Linux 6.8", map[string]string{ModelsDirEnv: dir, FloorEnv: "999999999"}, engine(true)); r.Role != Off {
		t.Fatalf("a disk under the floor: %+v", r)
	}
}

// A judge seated whose gate turns false withdraws, and comes back when the gate is true again (the owner's answer
// of 21/11). The withdrawal is off even on a seat taken; the role recorded off then makes the return a first seat,
// as join.sh's .env line DENDRA_MINER_JUDGE=0 does: the disk floor and the survey are read again. In this kit the
// survey cannot see the judge engine's share yet (EngineShareUnseen), so the return is unread, never off, until
// the survey is read; once it is, the gate true seats the judge again.
func TestGateFalseWithdrawsASeatAndTheGateTrueBringsItBack(t *testing.T) {
	dir := t.TempDir()
	rec := filepath.Join(t.TempDir(), "judge-role-dm1x.json")
	// A floor of 0: the free disk of this host's temporary directory is not what the bench is about.
	env := map[string]string{ModelsDirEnv: dir, FloorEnv: "0"}
	engine := func() (bool, string) { return true, "" }
	read := func(meminfo string) Result {
		return (&Reader{Root: fakeHost(t, meminfo, "Linux 6.8"), Getenv: envGetter(env), RecordPath: rec, Engine: engine}).Read()
	}
	if err := WriteRecord(rec, On, time.Now()); err != nil {
		t.Fatal(err)
	}
	small := strings.Replace(fullMeminfo, "32768999", "8000000", 1)
	r := read(small)
	if r.Role != Off || r.Gate != GateFalse {
		t.Fatalf("a seat taken whose gate turns false: %+v", r)
	}
	if err := WriteRecord(rec, r.Role, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got, why := ReadRecord(rec); got != RecordOff {
		t.Fatalf("the withdrawal is recorded %s (%s), not off", got, why)
	}
	back := read(fullMeminfo)
	if back.Role != Unread || back.Gate != GateTrue || !strings.Contains(back.Why, EngineShareUnseen) {
		t.Fatalf("the gate true again, survey not seen: %+v", back)
	}
	floor := ptr(32)
	for _, s := range []Survey{SurveyResident, SurveyOnDemand} {
		if role, why := Decide(Input{Gate: GateTrue, Record: RecordOff, DiskGB: ptr(99), FloorGB: floor, Survey: s}); role != On {
			t.Fatalf("the gate true again, survey %s: %s (%s)", s, role, why)
		}
	}
}

// The reads of this host: MemTotal against free -m, and the free disk of two directories against df -BG.
func TestRealReadsAgreeWithTheTools(t *testing.T) {
	if _, err := exec.LookPath("free"); err == nil {
		out, err := exec.Command("sh", "-c", `LC_ALL=C free -m | awk '/^Mem:/{print $2; exit}'`).Output()
		if err != nil {
			t.Fatal(err)
		}
		got := MemTotalMB("/")
		if got == nil || show(got) != strings.TrimSpace(string(out)) {
			t.Errorf("MemTotal %s MiB, free -m says %s", show(got), strings.TrimSpace(string(out)))
		}
	} else {
		t.Log("free is not here: MemTotal not compared")
	}
	if _, err := exec.LookPath("df"); err != nil {
		t.Skip("df is not here")
	}
	for _, dir := range []string{t.TempDir(), repoRoot(t), "/", "/dev/shm"} {
		if _, err := os.Stat(dir); err != nil {
			continue
		}
		// A write between the two readings can move the figure across a GiB: read again before calling it a difference.
		var got, want string
		for try := 0; try < 3; try++ {
			out, err := exec.Command("sh", "-c", `df -BG --output=avail "$1" | tail -1 | tr -dc '0-9'`, "sh", dir).Output()
			if err != nil {
				t.Fatal(err)
			}
			free, err := statfsAvail(dir)
			if err != nil {
				t.Fatal(err)
			}
			got, want = show(ptr(ceilGiB(free))), strings.TrimSpace(string(out))
			if got == want {
				break
			}
		}
		if got != want {
			t.Errorf("%s: statfs says %s GiB, df -BG says %s", dir, got, want)
		}
	}
}
