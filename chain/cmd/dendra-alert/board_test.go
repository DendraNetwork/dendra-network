package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// The board: one live message rewritten at every pass and one summary every few hours, through a second
// webhook. A fake chat webhook on loopback stands for the channel; it answers POST, with or without
// wait=true, and PATCH of a message it knows.

// freshRefresh is the refresh section of a feed whose last build succeeded (the_proof.py::publish).
const freshRefresh = `"refresh":{"current":true,"attempted_at":1792821540,"failing_since":null,"reason":null,"snapshot_generated_at":1792821480}`

const proofJSON = `{` + freshRefresh + `,"jobs":{"total":17083,"settled":16378},"audit_outcomes":{"audits_opened":3304,"verified":65,"in_progress":156},"held":{"count":156,"total_udndr":1040000},"slashes":{"events":4}}`

// staleRefresh is the refresh section of a feed that serves the snapshot it built at 05:40, its builds
// failing since 05:45 (the_proof.py::publish).
const staleRefresh = `"refresh":{"current":false,"attempted_at":1792821540,"failing_since":1792820700,"reason":"refresh failed (TimeoutError)","snapshot_generated_at":1792820400}`

// notBuiltProof is what the proof feed serves until its first build completes (the_proof.py::new_cache).
const notBuiltProof = `{"refresh":{"current":false,"attempted_at":null,"failing_since":null,"reason":"first refresh not completed","snapshot_generated_at":null,"build_s":null,"gap_s":null,"slow_build":null}}`

const capacityJSON = `{"live_nodes":29,"onchain":{"measured":true,"registered":75,"present":27},"verified":{"live_nodes":26,"gpus":26,"vram_total_mb":348160,"judge_roles":{"active":15,"mute":2},"kit_versions":{"0":1,"3":25}}}`

const programmeJSON = `{"day":22,"ended":false,"rules":{"end_time":"2026-11-08T00:00:00Z"},"ungraded_ranked_days":[0,1,6]}`

func proofWith(settled, opened, verified int) string {
	return fmt.Sprintf(`{`+freshRefresh+`,"jobs":{"total":17083,"settled":%d},"audit_outcomes":{"audits_opened":%d,"verified":%d,"in_progress":156},"held":{"count":156,"total_udndr":1040000},"slashes":{"events":4}}`,
		settled, opened, verified)
}

type boardCall struct {
	method  string
	path    string
	query   string
	content string
	embeds  []embed
}

type boardFake struct {
	t         *testing.T
	mu        sync.Mutex
	srv       *httptest.Server
	base      string
	next      int
	live      map[string]bool
	calls     []boardCall
	postCode  int    // when not 0, every POST answers this status
	patchCode int    // when not 0, every PATCH answers this status
	reply     string // when set, a POST with wait=true answers 200 with this body
}

// enableBoard starts the fake channel and writes its address in the board-webhook file.
func (f *fixture) enableBoard() *boardFake {
	f.t.Helper()
	b := &boardFake{t: f.t, base: "/board/424242/SECRETBOARDTOKEN", live: map[string]bool{}}
	b.srv = httptest.NewServer(http.HandlerFunc(b.serve))
	f.t.Cleanup(b.srv.Close)
	if err := os.WriteFile(filepath.Join(f.dir, boardWebhookFile), []byte(b.srv.URL+b.base+"\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
	return b
}

func (b *boardFake) serve(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	raw, _ := io.ReadAll(r.Body)
	var body struct {
		Content *string `json:"content"`
		Embeds  []embed `json:"embeds"`
		Allowed struct {
			Parse *[]string `json:"parse"`
		} `json:"allowed_mentions"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || body.Allowed.Parse == nil || len(*body.Allowed.Parse) != 0 {
		b.t.Errorf("a board body without an empty mention list: %s", raw)
	}
	c := boardCall{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, embeds: body.Embeds}
	if body.Content != nil {
		c.content = *body.Content
	}
	if len(body.Embeds) > 0 && c.content != "" {
		b.t.Errorf("an embed message carries text content: %q", c.content)
	}
	b.calls = append(b.calls, c)
	switch {
	case r.Method == http.MethodPost && r.URL.Path == b.base:
		if b.postCode != 0 {
			w.WriteHeader(b.postCode)
			return
		}
		if r.URL.Query().Get("wait") != "true" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if b.reply != "" {
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, b.reply)
			return
		}
		b.next++
		id := fmt.Sprintf("90000000000000%04d", b.next)
		b.live[id] = true
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, `{"id":%q,"type":0,"channel_id":"5"}`, id)
	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, b.base+"/messages/"):
		if b.patchCode != 0 {
			w.WriteHeader(b.patchCode)
			return
		}
		if !b.live[strings.TrimPrefix(r.URL.Path, b.base+"/messages/")] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{}`)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (b *boardFake) all() []boardCall {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]boardCall(nil), b.calls...)
}

func (b *boardFake) forget(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.live, id)
}

// summaries are the summaries the channel received.
func (b *boardFake) summaries() []embed {
	var out []embed
	for _, c := range b.all() {
		if c.method == http.MethodPost && len(c.embeds) == 1 && c.embeds[0].Title == summaryTitle {
			out = append(out, c.embeds[0])
		}
	}
	return out
}

// lastLive is the last live board the channel received, posted or rewritten.
func (b *boardFake) lastLive() embed {
	b.t.Helper()
	calls := b.all()
	for i := len(calls) - 1; i >= 0; i-- {
		if len(calls[i].embeds) == 1 && calls[i].embeds[0].Title == boardTitle {
			return calls[i].embeds[0]
		}
	}
	b.t.Fatal("no live board was received")
	return embed{}
}

// pass runs one pass at the current clock, with the chain at height and a fresh payout log.
func (f *fixture) pass(height int) int {
	f.t.Helper()
	f.rpc = func() (int, string) {
		return 200, rpcJSON(strconv.Itoa(height), f.clock.Add(-12*time.Second).Format(time.RFC3339Nano), false)
	}
	os.Chtimes(filepath.Join(f.home, "payout", "season-payout.log"), f.clock, f.clock)
	return f.app.cmdRun()
}

// summaryPostedNow records a summary posted at the clock, so that a test about the live message sees
// no summary due during the period of the clock.
func (f *fixture) summaryPostedNow() {
	f.t.Helper()
	st := newState()
	st.Board = &boardState{SummaryDate: f.clock.UTC().Format("2006-01-02"), SummaryAt: f.clock.Unix()}
	if err := saveState(f.dir, st); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) board() boardState {
	f.t.Helper()
	st, note, err := loadState(f.dir, f.clock)
	if err != nil || note != "" {
		f.t.Fatalf("the state does not load: %v %q", err, note)
	}
	if st.Board == nil {
		return boardState{}
	}
	return *st.Board
}

func fieldValue(t *testing.T, e embed, name string) string {
	t.Helper()
	for _, f := range e.Fields {
		if f.Name == name {
			return f.Value
		}
	}
	t.Fatalf("the embed has no field %q: %+v", name, e.Fields)
	return ""
}

func TestBoardOffWithoutFile(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	var out bytes.Buffer
	f.app.out = &out
	if c := f.pass(100); c != 0 {
		t.Fatalf("a pass with the board off: exit %d", c)
	}
	contains(t, "run log", out.String(), "board: off (no board-webhook file)")
	raw, err := os.ReadFile(statePath(f.dir))
	if err != nil || strings.Contains(string(raw), `"board"`) {
		t.Errorf("a state written while the board is off must carry no board key: %v %s", err, raw)
	}
	out.Reset()
	f.app.cmdStatus()
	contains(t, "status", out.String(), "board webhook: off (no board-webhook file)")
	contains(t, "status", out.String(), "board message: none yet")
	contains(t, "status", out.String(), "summary: never")
}

func TestBoardLiveMessageLifecycle(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.summaryPostedNow()
	b := f.enableBoard()
	if c := f.pass(100); c != 0 {
		t.Fatalf("first pass: exit %d", c)
	}
	calls := b.all()
	if len(calls) != 1 || calls[0].method != http.MethodPost || calls[0].path != b.base || calls[0].query != "wait=true" {
		t.Fatalf("the first pass must POST once with wait=true: %+v", calls)
	}
	first := f.board().MessageID
	if first != "900000000000000001" {
		t.Fatalf("the id of the reply must be recorded: %q", first)
	}
	f.advance(5 * time.Minute)
	if c := f.pass(160); c != 0 {
		t.Fatalf("second pass: exit %d", c)
	}
	calls = b.all()
	if len(calls) != 2 || calls[1].method != http.MethodPatch || calls[1].path != b.base+"/messages/"+first || calls[1].query != "" {
		t.Fatalf("the next pass must PATCH the same message: %+v", calls[1:])
	}
	if f.board().MessageID != first {
		t.Errorf("a rewrite changed the id on record: %q", f.board().MessageID)
	}
	// The owner deletes the message: the PATCH gets 404, a new one is posted and recorded.
	b.forget(first)
	f.advance(5 * time.Minute)
	if c := f.pass(220); c != 0 {
		t.Fatalf("pass after the deletion: exit %d", c)
	}
	calls = b.all()
	if len(calls) != 4 || calls[2].method != http.MethodPatch || calls[3].method != http.MethodPost || calls[3].query != "wait=true" {
		t.Fatalf("a 404 must lead to one new POST: %+v", calls[2:])
	}
	if got := f.board().MessageID; got == first || got != "900000000000000002" {
		t.Errorf("the new id must replace the old one: %q", got)
	}
}

func TestBoardFailureKeepsTheIDAndNeverStopsTheAlerts(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.summaryPostedNow()
	b := f.enableBoard()
	f.pass(100)
	id := f.board().MessageID
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":[3]}` }
	var out bytes.Buffer
	f.app.out = &out
	for i, code := range []int{500, 429, 503} {
		b.patchCode = code
		f.advance(5 * time.Minute)
		if c := f.pass(200 + i); c != 1 {
			t.Errorf("a PATCH answered %d must exit 1, got %d", code, c)
		}
		if f.board().MessageID != id {
			t.Errorf("a PATCH answered %d changed the id on record", code)
		}
		contains(t, "run log", out.String(), fmt.Sprintf("board: the live message was not updated: delivery failed: HTTP %d", code))
	}
	if m := f.messages(); len(m) != 1 || !strings.Contains(m[0], "firing grading-ungraded") {
		t.Errorf("the alert must go out while the board fails: %q", m)
	}
	for _, c := range b.all()[1:] {
		if c.method != http.MethodPatch {
			t.Errorf("a failed rewrite must not post a second message: %+v", c)
		}
	}
	b.patchCode = 0
	f.advance(5 * time.Minute)
	if c := f.pass(300); c != 0 {
		t.Fatalf("the board answers again: exit %d", c)
	}
	if f.board().MessageID != id {
		t.Errorf("the same message must be rewritten once the board answers: %q", f.board().MessageID)
	}
}

func TestBoardWebhookFileProblemsFailThePassButNotTheAlerts(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":[3]}` }
	b := f.enableBoard()
	p := filepath.Join(f.dir, boardWebhookFile)
	var out bytes.Buffer
	f.app.out = &out
	os.Chmod(p, 0o644)
	if c := f.pass(100); c != 1 {
		t.Errorf("a board webhook of mode 644 must exit 1, got %d", c)
	}
	contains(t, "run log", out.String(), "has mode 0644")
	if m := f.messages(); len(m) != 1 || !strings.Contains(m[0], "firing grading-ungraded") {
		t.Errorf("the alert must go out whatever the board file: %q", m)
	}
	if len(b.all()) != 0 {
		t.Error("the board was reached through a file of the wrong mode")
	}
	os.Remove(p)
	target := filepath.Join(f.dir, "elsewhere")
	os.WriteFile(target, []byte(b.srv.URL+b.base+"\n"), 0o600)
	if err := os.Symlink(target, p); err == nil {
		f.advance(5 * time.Minute)
		if c := f.pass(160); c != 1 {
			t.Errorf("a board webhook that is a symbolic link must exit 1, got %d", c)
		}
		os.Remove(p)
	}
	os.WriteFile(p, []byte("https://example.com/SECRETBOARDTOKEN\n"), 0o600)
	f.advance(5 * time.Minute)
	if c := f.pass(220); c != 1 {
		t.Errorf("a board webhook that is not a chat webhook must exit 1, got %d", c)
	}
	if len(b.all()) != 0 {
		t.Error("the board was reached through a refused file")
	}
	if strings.Contains(out.String(), "SECRETBOARDTOKEN") {
		t.Errorf("a refusal printed the value: %s", out.String())
	}
}

func TestBoardFieldsFromSources(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.capacity = func() (int, string) { return 200, capacityJSON }
	f.status = func() (int, string) { return 200, programmeJSON }
	f.setConfig(map[string]string{setAccepted: "0,1,6"})
	f.summaryPostedNow()
	writeProc(t, f.app.procRoot, 4242, "VmRSS:\t 1263616 kB\nVmSwap:\t 0 kB\n")
	b := f.enableBoard()
	if c := f.pass(387116); c != 0 {
		t.Fatalf("exit %d", c)
	}
	e := b.lastLive()
	want := []embedField{
		{"Height", "387,116", true},
		{"Last block", "12 s ago", true},
		{"Node memory", "1,234 MiB (alert from 1,843)", true},
		{"Nodes", "29 live, 26 proven", true},
		{"GPUs proven", "26, 340 GiB VRAM", true},
		{"Judges", "15 active, declared", true},
		{"Active miners", "27", true},
		{"Kits proven", "kit 3: 25, kit 0: 1", true},
		{"Jobs", "17,083 total, 16,378 settled", true},
		{"Audits", "3,304 opened, 65 by a jury, 156 in progress", true},
		{"Held", "156 jobs, 1.04 DNDR", true},
		{"Slashes", "4", true},
		{"Season", "day 22, ends 2026-11-08 00:00 UTC", true},
		{"Ungraded days", "0,1,6 (accepted)", true},
		{"Payout cron", "ok: no alert file, log 0 min old (limit 7 h)", true},
	}
	if len(e.Fields) != len(want) {
		t.Fatalf("want %d fields, got %d: %+v", len(want), len(e.Fields), e.Fields)
	}
	for i := range want {
		if e.Fields[i] != want[i] {
			t.Errorf("field %d: want %+v, got %+v", i, want[i], e.Fields[i])
		}
	}
	if e.Title != "Dendra network" || e.Description != "No alert firing." || e.Color != colorQuiet ||
		e.Footer.Text != "Rewritten at every pass of dendra-alert" || e.Timestamp != "2026-10-24T06:00:00Z" {
		t.Errorf("title, description, color, footer or time: %+v", e)
	}
	// A check the owner left out shows that it was not checked, never a number.
	f.setConfig(map[string]string{setAccepted: "0,1,6", setSkip: "memory"})
	f.advance(5 * time.Minute)
	f.pass(387200)
	if got := fieldValue(t, b.lastLive(), "Node memory"); got != "not checked (skipped)" {
		t.Errorf("a skipped check: %q", got)
	}
}

func TestBoardMemoryThresholdFromLastReading(t *testing.T) {
	f := newMemoryFixture(t, nil)
	ctx := context.Background()
	for _, tc := range []struct {
		capMiB int64
		want   string
	}{
		{2048, "1,000 MiB (alert from 1,843)"},
		{2688, "1,000 MiB (alert from 2,419)"},
		{0, "?"},
	} {
		dockerFor(f, "abc\n", chainInspect(tc.capMiB<<20))
		results := f.app.evaluate(ctx, &alertState{})
		b := f.app.composeBoard(ctx, nil, results)
		if got := fieldValue(t, liveEmbed(b, f.clock), "Node memory"); got != tc.want {
			t.Errorf("after reading cap %d MiB, want %q, got %q", tc.capMiB, tc.want, got)
		}
	}
}

func TestBoardUnreadableAndUnmeasured(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.capacity = func() (int, string) { return 200, capacityJSON }
	f.status = func() (int, string) { return 200, programmeJSON }
	f.setConfig(map[string]string{setAccepted: "0,1,6"})
	f.summaryPostedNow()
	b := f.enableBoard()
	var out bytes.Buffer
	f.app.out = &out
	height := 1000
	step := func() embed {
		t.Helper()
		f.advance(5 * time.Minute)
		height += 60
		if c := f.pass(height); c != 0 {
			t.Fatalf("an unreadable source is not a failed pass: exit %d", c)
		}
		return b.lastLive()
	}
	// A source that cannot be read: "?" in each of its fields, its name in the description, amber.
	f.proof = func() (int, string) { return 500, "" }
	e := step()
	for _, name := range []string{"Jobs", "Audits", "Held", "Slashes"} {
		if got := fieldValue(t, e, name); got != "?" {
			t.Errorf("%s with the proof feed unreadable: %q", name, got)
		}
	}
	if e.Description != "No alert firing.\nUnreadable: proof" || e.Color != colorUnreadable {
		t.Errorf("an unreadable source must be named and amber: %q %x", e.Description, e.Color)
	}
	contains(t, "run log", out.String(), "board: proof: cannot read:")
	// A null section is not measured: "?" in place, the source stays readable. An omitted number is 0.
	f.proof = func() (int, string) {
		return 200, `{` + freshRefresh + `,"jobs":{"total":5,"settled":4},"audit_outcomes":{"audits_opened":7,"verified":null,"in_progress":null},"held":null,"slashes":{}}`
	}
	e = step()
	for name, want := range map[string]string{
		"Jobs": "5 total, 4 settled", "Audits": "7 opened, ? by a jury, ? in progress",
		"Held": "? jobs, ? DNDR", "Slashes": "0",
	} {
		if got := fieldValue(t, e, name); got != want {
			t.Errorf("%s: want %q, got %q", name, want, got)
		}
	}
	if e.Description != "No alert firing." || e.Color != colorQuiet {
		t.Errorf("a null section does not make the source unreadable: %q %x", e.Description, e.Color)
	}
	// A negative count, a fraction or a string fails the read of the source.
	const rest = `,"audit_outcomes":{},"held":{},"slashes":{}}`
	for _, body := range []string{
		`{` + freshRefresh + `,"jobs":{"total":-1}` + rest, `{` + freshRefresh + `,"jobs":{"total":1.5}` + rest,
		`{` + freshRefresh + `,"jobs":{},"audit_outcomes":{},"held":{},"slashes":{"events":"4"}}`, `null`, `[]`,
	} {
		body := body
		f.proof = func() (int, string) { return 200, body }
		if got := fieldValue(t, step(), "Jobs"); got != "?" {
			t.Errorf("proof %s must be unreadable: %q", body, got)
		}
	}
	// The same sections, every one present and empty, are a measured state of zeros.
	f.proof = func() (int, string) { return 200, `{` + freshRefresh + `,"jobs":{}` + rest }
	if e := step(); fieldValue(t, e, "Jobs") != "0 total, 0 settled" || e.Description != "No alert firing." {
		t.Errorf("present sections that omit their numbers: %q %q", fieldValue(t, e, "Jobs"), e.Description)
	}
	f.proof = func() (int, string) { return 200, proofJSON }
	// The registry could not measure the chain: no count is shown for it.
	f.capacity = func() (int, string) {
		return 200, `{"live_nodes":3,"onchain":{"measured":false,"why":"the node is catching up"},"verified":{"kit_versions":{}}}`
	}
	e = step()
	for name, want := range map[string]string{
		"Active miners": "?", "Kits proven": "none", "Nodes": "3 live, 0 proven", "Judges": "0 active, declared",
	} {
		if got := fieldValue(t, e, name); got != want {
			t.Errorf("%s: want %q, got %q", name, want, got)
		}
	}
	// A kit key that is not a kit number fails the read, and the key is never shown.
	f.capacity = func() (int, string) {
		return 200, `{"live_nodes":3,"verified":{"kit_versions":{"[x](https://e.example)":1}}}`
	}
	e = step()
	if got := fieldValue(t, e, "Kits proven"); got != "?" || !strings.Contains(e.Description, "Unreadable: capacity") {
		t.Errorf("a foreign kit key must leave the registry unreadable: %q %q", got, e.Description)
	}
	for _, c := range b.all() {
		raw, _ := json.Marshal(c.embeds)
		if strings.Contains(string(raw), "e.example") {
			t.Errorf("a declared text reached the board: %s", raw)
		}
	}
	for _, key := range []string{"03", "+3", "-1", " 3"} {
		key := key
		f.capacity = func() (int, string) { return 200, `{"verified":{"kit_versions":{"` + key + `":1}}}` }
		if got := fieldValue(t, step(), "Kits proven"); got != "?" {
			t.Errorf("the kit key %q is not a kit number written plainly: %q", key, got)
		}
	}
	f.capacity = func() (int, string) { return 200, capacityJSON }
	// Alerts firing: red, and the keys in the description.
	f.status = func() (int, string) {
		return 200, `{"day":22,"ended":false,"rules":{"end_time":"2026-11-08T00:00:00Z"},"ungraded_ranked_days":[0,1,6,9]}`
	}
	e = step()
	if e.Description != "Alerts firing: grading-ungraded" || e.Color != colorFiring {
		t.Errorf("a firing alert must be named and red: %q %x", e.Description, e.Color)
	}
	if got := fieldValue(t, e, "Ungraded days"); got != "0,1,6,9 (not accepted: 9)" {
		t.Errorf("ungraded days: %q", got)
	}
	// The season ended, then a status that does not say whether it ended.
	f.status = func() (int, string) { return 200, `{"day":31,"ended":true,"ungraded_ranked_days":[]}` }
	e = step()
	if got := fieldValue(t, e, "Season"); got != "ended" {
		t.Errorf("an ended season: %q", got)
	}
	if got := fieldValue(t, e, "Ungraded days"); got != "none" {
		t.Errorf("an empty list: %q", got)
	}
	f.status = func() (int, string) { return 200, `{"day":null,"ended":null}` }
	e = step()
	if got := fieldValue(t, e, "Season"); got != "?" {
		t.Errorf("a season whose end is not read: %q", got)
	}
	if got := fieldValue(t, e, "Ungraded days"); got != "?" {
		t.Errorf("an absent list is not an empty one: %q", got)
	}
}

// An alert stays firing while its check cannot read, as reconcile keeps it: the board says both.
func TestBoardKeepsTheAlertsOfAnUnreadableCheck(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.summaryPostedNow()
	b := f.enableBoard()
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":[3]}` }
	f.pass(100)
	f.status = func() (int, string) { return 500, "" }
	f.advance(5 * time.Minute)
	f.pass(160)
	e := b.lastLive()
	if e.Description != "Alerts firing: grading-ungraded\nUnreadable: grading, programme" || e.Color != colorFiring {
		t.Errorf("the alert on record must stay on the board beside what is unreadable: %q %x", e.Description, e.Color)
	}
}

func TestStateWithoutBoardStillDecodes(t *testing.T) {
	dir := t.TempDir()
	// A state.json as the program wrote it before the board.
	old := `{
  "blocks": {"height": 42, "moved_at": 1000, "seen": true},
  "unknown": {"grading": 1},
  "alerts": {"grading-ungraded": {"check": "grading", "fingerprint": "days=3", "since": 5, "last_sent": 6}}
}
`
	os.WriteFile(statePath(dir), []byte(old), 0o600)
	st, note, err := loadState(dir, time.Unix(1, 0))
	if err != nil || note != "" {
		t.Fatalf("a state without the board must load: %v %q", err, note)
	}
	if st.Board != nil || st.Blocks.Height != 42 || st.Alerts["grading-ungraded"].Since != 5 {
		t.Errorf("the old state lost data or grew a board: %+v", st)
	}
	h := int64(9)
	st.Board = &boardState{MessageID: "123", SummaryDate: "2026-10-24", SummaryAt: 7, Snapshot: &boardSnapshot{Height: &h}}
	if err := saveState(dir, st); err != nil {
		t.Fatal(err)
	}
	got, note, err := loadState(dir, time.Unix(1, 0))
	if err != nil || note != "" || got.Board == nil || got.Board.MessageID != "123" || *got.Board.Snapshot.Height != 9 ||
		got.Board.Snapshot.JobsSettled != nil {
		t.Errorf("the board must read back, unknown figures as nil: %v %q %+v", err, note, got.Board)
	}
	os.WriteFile(statePath(dir), []byte(`{"blocks":{},"unknown":{},"alerts":{},"board":{"message_id":"1","extra":2}}`), 0o600)
	if _, note, _ := loadState(dir, time.Unix(1, 0)); note == "" {
		t.Error("an unknown key inside the board must be refused like any other")
	}
}

func TestBoardMessageIDValidation(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.summaryPostedNow()
	b := f.enableBoard()
	height := 100
	for _, reply := range []string{`{"id":"12a"}`, `{"id":12}`, `{}`, `not json`, `{"id":""}`, `{"id":"123456789012345678901"}`} {
		b.reply = reply
		height += 10
		if c := f.pass(height); c != 1 {
			t.Errorf("a reply %s must exit 1, got %d", reply, c)
		}
		if id := f.board().MessageID; id != "" {
			t.Errorf("a reply %s recorded the id %q", reply, id)
		}
	}
	b.reply = ""
	f.pass(height + 10)
	if f.board().MessageID == "" {
		t.Fatal("a good reply must be recorded")
	}
	// A damaged id on record never goes into a URL: a new message is posted instead.
	st, _, _ := loadState(f.dir, f.clock)
	st.Board.MessageID = "1/../../x"
	saveState(f.dir, st)
	n := len(b.all())
	if c := f.pass(height + 20); c != 0 {
		t.Fatalf("exit %d", c)
	}
	calls := b.all()[n:]
	if len(calls) != 1 || calls[0].method != http.MethodPost || calls[0].path != b.base {
		t.Errorf("a damaged id must lead to a new POST only: %+v", calls)
	}
	if id := f.board().MessageID; !messageIDRE.MatchString(id) {
		t.Errorf("the damaged id stayed: %q", id)
	}
}

func TestBoardURL(t *testing.T) {
	hook := "https://chat.example" + webhookRoot + "1/tok?thread_id=9"
	got, err := boardURL(hook, "", true)
	if err != nil || got != "https://chat.example"+webhookRoot+"1/tok?thread_id=9&wait=true" {
		t.Errorf("wait must join the query: %q %v", got, err)
	}
	got, err = boardURL(hook, "123", false)
	if err != nil || got != "https://chat.example"+webhookRoot+"1/tok/messages/123?thread_id=9" {
		t.Errorf("the message path must keep the query: %q %v", got, err)
	}
	for _, id := range []string{"12/x", "..", "1 2", "-1", "1e3"} {
		if _, err := boardURL(hook, id, false); err == nil {
			t.Errorf("the id %q was put in a URL", id)
		}
	}
}

func TestBoardNoWebhookValueLeaks(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	alert := f.hook.URL + "/hook/SECRETALERTTOKEN"
	os.WriteFile(webhookPath(f.dir), []byte(alert+"\n"), 0o600)
	b := f.enableBoard()
	board := b.srv.URL + b.base
	var out bytes.Buffer
	f.app.out = &out
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":[3]}` }
	height := 100
	pass := func() {
		t.Helper()
		f.advance(5 * time.Minute)
		height += 60
		f.pass(height)
	}
	f.hookCode, b.postCode = 500, 500
	pass()
	f.hookCode, b.postCode = 204, 0
	b.reply = `{"id":"not digits"}`
	pass()
	b.reply = ""
	pass()
	b.patchCode = 503
	pass()
	b.patchCode = 0
	f.app.cmdTest()
	f.app.cmdStatus()
	// Webhooks nobody answers: the errors name the failure, not the address.
	os.WriteFile(webhookPath(f.dir), []byte("http://127.0.0.1:1/hook/SECRETALERTTOKEN\n"), 0o600)
	os.WriteFile(filepath.Join(f.dir, boardWebhookFile), []byte("http://127.0.0.1:1/board/SECRETBOARDTOKEN\n"), 0o600)
	f.status = func() (int, string) { return 200, `{"ungraded_ranked_days":[3,4]}` }
	pass()
	f.app.cmdTest()
	f.app.cmdStatus()
	contains(t, "output", out.String(), "delivery failed")
	logged, _ := os.ReadFile(filepath.Join(f.dir, "alert.log"))
	for _, secret := range []string{"SECRETALERTTOKEN", "SECRETBOARDTOKEN", alert, board} {
		if strings.Contains(out.String(), secret) {
			t.Errorf("the output carries %q", secret)
		}
		if strings.Contains(string(logged), secret) {
			t.Errorf("alert.log carries %q", secret)
		}
	}
	if _, err := boardURL("http://[::1", "", true); err == nil || strings.Contains(err.Error(), "::1") {
		t.Errorf("a webhook that does not parse must fail without its value: %v", err)
	}
	_, _, err := f.app.boardCall(context.Background(), http.MethodPost, "http://127.0.0.1:1/SECRETBOARDTOKEN", nil)
	if err == nil || strings.Contains(err.Error(), "SECRETBOARDTOKEN") {
		t.Errorf("a refused connection must fail without the address: %v", err)
	}
}

func TestBoardStatus(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.capacity = func() (int, string) { return 200, capacityJSON }
	f.status = func() (int, string) { return 200, programmeJSON }
	f.setConfig(map[string]string{setAccepted: "0,1,6"})
	f.rpc = func() (int, string) { return 200, rpcJSON("387116", f.clock.Format(time.RFC3339Nano), false) }
	b := f.enableBoard()
	var out bytes.Buffer
	f.app.out = &out
	if c := f.app.cmdStatus(); c != 0 {
		t.Fatalf("a healthy host with the board ready: exit %d\n%s", c, out.String())
	}
	for _, line := range []string{
		"board webhook: ready\n", "board message: none yet\n", "summary: never\n",
		"board    No alert firing.\n", "board    Height: 387,116\n", "board    Kits proven: kit 3: 25, kit 0: 1\n",
		"board    Payout cron: ok: no alert file, log 0 min old (limit 7 h)\n",
	} {
		contains(t, "status", out.String(), line)
	}
	if len(b.all()) != 0 {
		t.Error("status reached the board")
	}
	if _, err := os.Stat(statePath(f.dir)); err == nil {
		t.Error("status wrote state.json")
	}
	if strings.Contains(out.String(), "SECRETBOARDTOKEN") {
		t.Error("status printed the board webhook")
	}
	// After a pass: the message on record and the time of the summary.
	f.pass(387200)
	out.Reset()
	f.app.cmdStatus()
	contains(t, "status", out.String(), "board message: 900000000000000001\n")
	contains(t, "status", out.String(), "summary: last posted 2026-10-24 06:00 UTC\n")
	// A board source that cannot be read makes status exit 1, as an unreadable check does.
	f.proof = func() (int, string) { return 503, "" }
	out.Reset()
	if c := f.app.cmdStatus(); c != 1 {
		t.Errorf("an unreadable proof feed must exit 1, got %d", c)
	}
	contains(t, "status", out.String(), "board    proof unreadable")
	contains(t, "status", out.String(), "board    Jobs: ?\n")
	f.proof = func() (int, string) { return 200, proofJSON }
	// A board file that is not ready makes status exit 1; a missing one does not.
	os.Chmod(filepath.Join(f.dir, boardWebhookFile), 0o644)
	out.Reset()
	if c := f.app.cmdStatus(); c != 1 {
		t.Errorf("a board webhook of mode 644 must exit 1, got %d", c)
	}
	contains(t, "status", out.String(), "board webhook: not ready:")
	os.Chmod(filepath.Join(f.dir, boardWebhookFile), 0o600)
	// A proof feed that serves a kept snapshot fails status too, while the board is on.
	f.proof = func() (int, string) { return 200, strings.Replace(proofJSON, freshRefresh, staleRefresh, 1) }
	out.Reset()
	if c := f.app.cmdStatus(); c != 1 {
		t.Errorf("a stale proof feed with the board on must exit 1, got %d", c)
	}
	contains(t, "status", out.String(), "board    Stale: proof, figures of 2026-10-24 05:40 UTC")
	// With the board off, the board is printed but its sources are not judged.
	os.Remove(filepath.Join(f.dir, boardWebhookFile))
	for _, body := range []string{"", notBuiltProof, strings.Replace(proofJSON, freshRefresh, staleRefresh, 1)} {
		code := 503
		if body != "" {
			code = 200
		}
		f.proof = func() (int, string) { return code, body }
		out.Reset()
		if c := f.app.cmdStatus(); c != 0 {
			t.Errorf("a board that is off must not fail status (proof %d %.40s), got %d\n%s", code, body, c, out.String())
		}
		contains(t, "status", out.String(), "board webhook: off (no board-webhook file)\n")
		contains(t, "status", out.String(), "board    Jobs: ")
	}
}

func TestBoardTestCommand(t *testing.T) {
	f := newFixture(t)
	b := f.enableBoard()
	var out bytes.Buffer
	f.app.out = &out
	if c := f.app.cmdTest(); c != 0 {
		t.Fatalf("both webhooks deliver: exit %d", c)
	}
	if m := f.messages(); len(m) != 1 || !strings.Contains(m[0], "test message") {
		t.Errorf("the alert webhook: %q", m)
	}
	calls := b.all()
	if len(calls) != 1 || calls[0].method != http.MethodPost || !strings.Contains(calls[0].content, "board test message") {
		t.Errorf("the board webhook: %+v", calls)
	}
	contains(t, "test", out.String(), "test: message delivered")
	contains(t, "test", out.String(), "test: board: message delivered")
	b.postCode = 500
	if c := f.app.cmdTest(); c != 1 {
		t.Errorf("a board that does not deliver must exit 1, got %d", c)
	}
	b.postCode = 0
	f.hookCode = 500
	if c := f.app.cmdTest(); c != 1 {
		t.Errorf("an alert webhook that does not deliver must exit 1, got %d", c)
	}
	f.hookCode = 204
	os.Chmod(filepath.Join(f.dir, boardWebhookFile), 0o644)
	if c := f.app.cmdTest(); c != 1 {
		t.Errorf("a board webhook that is set but not ready must exit 1, got %d", c)
	}
	os.Remove(filepath.Join(f.dir, boardWebhookFile))
	out.Reset()
	if c := f.app.cmdTest(); c != 0 {
		t.Errorf("a board that is off is not a failure, got %d", c)
	}
	contains(t, "test", out.String(), "test: board: off (no board-webhook file)")
}

func TestBoardFormats(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 7: "7", 999: "999", 1000: "1,000", 16900: "16,900", 387116: "387,116", 1234567: "1,234,567", -1234: "-1,234"} {
		if got := thousands(n); got != want {
			t.Errorf("thousands(%d) = %q, want %q", n, got, want)
		}
	}
	for n, want := range map[int64]string{0: "0.00", 1040000: "1.04", 1045000: "1.05", 1044999: "1.04", 1234567890000: "1,234,567.89"} {
		if got := dndr(fig{n: n, ok: true}); got != want {
			t.Errorf("dndr(%d) = %q, want %q", n, got, want)
		}
	}
	if got := dndr(fig{}); got != "?" {
		t.Errorf("an unknown amount: %q", got)
	}
	for d, want := range map[time.Duration]string{
		12 * time.Second: "12 s ago", 59 * time.Second: "59 s ago", time.Minute: "1 min ago", 4 * time.Minute: "4 min ago",
		3599 * time.Second: "59 min ago", 2 * time.Hour: "2 h ago", 47 * time.Hour: "47 h ago", 48 * time.Hour: "2 days ago",
		-3 * time.Second: "3 s ahead of this host's clock",
	} {
		if got := ago(d); got != want {
			t.Errorf("ago(%v) = %q, want %q", d, got, want)
		}
	}
	then := int64(100)
	if delta(fig{n: 5, ok: true}, nil) != "?" || delta(fig{}, &then) != "?" ||
		delta(fig{n: 16999, ok: true}, &then) != "+16,899" || delta(fig{n: 97, ok: true}, &then) != "-3" {
		t.Error("delta does not give ? for an unknown side, or the sign of the change")
	}
}

func TestBoardFeedNumberForms(t *testing.T) {
	var p proofFeed
	if err := json.Unmarshal([]byte(`{"jobs":{"total":3}}`), &p); err != nil {
		t.Fatal(err)
	}
	if p.Jobs.v.Total.fig() != (fig{n: 3, ok: true}) || p.Jobs.v.Settled.fig() != (fig{n: 0, ok: true}) {
		t.Errorf("an omitted number is a known 0: %+v", p)
	}
	// A payload without a built snapshot, or without one of its sections, is refused: the feed serves
	// its refresh section alone before its first build, and that is not a feed of zeros.
	for _, body := range []string{
		`{"jobs":{"total":3}}`,
		notBuiltProof,
		`{"refresh":{"current":false,"attempted_at":1000,"failing_since":1000,"reason":"refresh failed (OSError)","snapshot_generated_at":null}}`,
		`{` + freshRefresh + `,"jobs":{},"audit_outcomes":{},"held":{}}`,
		`{"refresh":{"snapshot_generated_at":1},"jobs":{},"audit_outcomes":{},"held":{},"slashes":{}}`,
		`{"refresh":{"current":null,"snapshot_generated_at":1},"jobs":{},"audit_outcomes":{},"held":{},"slashes":{}}`,
		`{"refresh":{"current":true},"jobs":{},"audit_outcomes":{},"held":{},"slashes":{}}`,
	} {
		var q proofFeed
		if err := json.Unmarshal([]byte(body), &q); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		if q.check() == nil {
			t.Errorf("%s was taken for a built snapshot", body)
		}
	}
	// A section sent as null was measured as not measurable: it is there, unlike an omitted one.
	for _, body := range []string{proofJSON, `{` + freshRefresh + `,"jobs":{},"audit_outcomes":{},"held":null,"slashes":{}}`} {
		var q proofFeed
		if err := json.Unmarshal([]byte(body), &q); err != nil || q.check() != nil {
			t.Errorf("a built snapshot was refused: %s: %v %v", body, err, q.check())
		}
	}
	p = proofFeed{}
	if err := json.Unmarshal([]byte(`{"jobs":{"total":null},"held":null}`), &p); err != nil {
		t.Fatal(err)
	}
	if p.Jobs.v.Total.fig().ok || !p.Held.null {
		t.Errorf("null is unknown: %+v", p)
	}
	for _, bad := range []string{`{"jobs":{"total":-1}}`, `{"jobs":{"total":1.5}}`, `{"jobs":{"total":"3"}}`, `{"jobs":[]}`, `{"held":{"count":true}}`} {
		if err := json.Unmarshal([]byte(bad), &proofFeed{}); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
	var d programmeFeed
	if err := json.Unmarshal([]byte(`{"day":-2}`), &d); err != nil || d.Day.fig() != (fig{n: -2, ok: true}) {
		t.Errorf("a day before the season starts is a number: %v %+v", err, d)
	}
}

func TestFitEmbedLimits(t *testing.T) {
	e := embed{Title: boardTitle, Description: strings.Repeat("d", 5000), Footer: embedFooter{Text: boardFooter}}
	for i := range 30 {
		e.Fields = append(e.Fields, embedField{Name: fmt.Sprintf("Field %d", i), Value: strings.Repeat("v", 2000), Inline: true})
	}
	fitEmbed(&e)
	if len(e.Fields) != embedMaxFields {
		t.Errorf("fields: %d", len(e.Fields))
	}
	for _, f := range e.Fields {
		if n := utf8.RuneCountInString(f.Value); n > embedMaxValue || n < 3 {
			t.Errorf("a value of %d characters", n)
		}
	}
	if n := embedSize(e); n > embedMaxTotal {
		t.Errorf("an embed of %d characters", n)
	}
	if n := utf8.RuneCountInString(e.Description); n > embedMaxDescription {
		t.Errorf("a description of %d characters", n)
	}
	small := embed{Title: boardTitle, Description: "No alert firing.", Fields: []embedField{{"Height", "387,116", true}}}
	fitEmbed(&small)
	if small.Description != "No alert firing." || small.Fields[0].Value != "387,116" {
		t.Errorf("an embed inside the limits was cut: %+v", small)
	}
	lambda := string(rune(0x3bb)) // two bytes in UTF-8, one character
	if got := cutText(strings.Repeat(lambda, 6), 5); got != lambda+lambda+"..." {
		t.Errorf("a cut counts characters, not bytes: %q", got)
	}
}
