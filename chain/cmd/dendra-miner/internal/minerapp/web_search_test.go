//go:build linux

package minerapp

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

var searcherID = strings.Repeat("d", 64)

// searchWorld is what Docker and the searcher answer the app about the web search.
type searchWorld struct {
	id, status string
	fails      bool
	calls      []string
}

func (w *searchWorld) in(s *server) {
	run := s.install.run
	s.install.run = func(ctx context.Context, a ...string) ([]byte, error) {
		args := strings.Join(a, " ")
		if a[0] == "ps" && strings.Contains(args, "service=searcher") {
			w.calls = append(w.calls, args)
			if w.fails {
				return nil, errors.New("no answer")
			}
			return []byte(w.id + "\n"), nil
		}
		if a[0] == "exec" && a[1] == searcherID {
			w.calls = append(w.calls, args)
			if w.status == "" {
				return nil, errors.New("exit status 1")
			}
			return []byte(w.status), nil
		}
		return run(ctx, a...)
	}
}

// searchBox is the place of the Rig page that shows the web search, as a reader sees it.
func searchBox(t *testing.T, s *server) string {
	t.Helper()
	s.install.monitor.invalidate()
	body := exchange(s, "GET", "/", "", "", "", nil).Body.String()
	_, rest, ok := strings.Cut(body, `<section id="web-search"`)
	box, _, end := strings.Cut(rest, "</section>")
	if !ok || !end || strings.Contains(rest, `<section id="web-search"`) {
		t.Fatal("the Rig page has no single place for the web search")
	}
	return html.UnescapeString(box)
}

var boxCommand = regexp.MustCompile(`<code>(.*?)</code><button type="button" class="copy" hidden>Copy</button>`)

func boxCommands(box string) []string {
	var out []string
	for _, m := range boxCommand.FindAllStringSubmatch(box, -1) {
		out = append(out, m[1])
	}
	return out
}

// lastSearch is the file that search.sh leaves, in its own words.
func lastSearch(state, why, said string) string {
	return fmt.Sprintf("at=%s\nstate=%s\nwhy=%s\nsaid=%s\n", time.Now().UTC().Format("2006-01-02T15:04:05Z"), state, why, said)
}

const (
	typedSearch   = "bash /srv/kit/deploy/mainnet-miner/control.sh --dir /srv/miner search "
	answering     = `{"tool":"ready","machines":0,"web_searches_today":37,"searches_last_hour":4}`
	todayLabel    = "Searches with the web engine today (UTC)</dt><dd>"
	lastHourLabel = "Searches in the last hour, open sources included</dt><dd>"
	leaves        = "They contain a few words of the conversation. Nothing is added about who asks."
)

func TestWebSearchStates(t *testing.T) {
	on := lastSearch("on", "", "Web search: on. To turn it off: "+typedSearch+"off")
	again := ". The next daily visit tries again. To try now: " + typedSearch + "retry"
	for _, tc := range []struct {
		name, last  string
		world       searchWorld
		level, word string
		says, not   []string
		commands    string // the words after search, in the order of the page
	}{
		{"on", on, searchWorld{id: searcherID, status: answering}, "ok", "On",
			[]string{todayLabel + "37<", lastHourLabel + "4<", leaves, "Last check</dt><dd>" + time.Now().UTC().Format("2006-01-02")},
			[]string{"Not measured", "To turn it off: ", "On.", "<p></p>"}, "off, sources, machines 5"},
		{"on with a number of machines", on, searchWorld{id: searcherID, status: strings.Replace(answering, `"machines":0`, `"machines":6`, 1)}, "ok", "On",
			[]string{"Machines on this connection</dt><dd>6<"}, nil, "off, sources"},
		{"on and the searcher is gone", on, searchWorld{}, "warn", "Not running",
			[]string{"The kit turned it on, and its searcher does not run now.", todayLabel + "Not measured<"}, []string{"<p>On.", ">0<"}, "retry, off"},
		{"on and Docker does not answer", on, searchWorld{fails: true}, "unread", "On at the last check",
			[]string{"Docker did not say whether the searcher runs now.", todayLabel + "Not measured<"}, []string{">0<"}, "off, sources"},
		{"on and the searcher is silent", on, searchWorld{id: searcherID}, "warn", "On",
			[]string{"The searcher runs and gives no answer now.", todayLabel + "Not measured<", lastHourLabel + "Not measured<"}, []string{">0<"}, "off, sources"},
		{"on and the web engine is gone", on, searchWorld{id: searcherID, status: strings.Replace(answering, "ready", "absent", 1)}, "warn", "Open sources only",
			[]string{"The web engine does not answer now, so only the open sources are searched.", todayLabel + "37<"}, []string{"<p>On."}, "retry, off, machines 5"},
		{"open sources chosen", lastSearch("sources", "", "Web search: on, open sources only, as you chose. To use the web engine too: "+typedSearch+"on"),
			searchWorld{id: searcherID, status: strings.Replace(answering, "ready", "absent", 1)}, "ok", "Open sources only",
			[]string{"On, open sources only, as you chose.", "Use the web engine too"}, []string{"does not answer"}, "on, off, machines 5"},
		{"open sources for a cause", lastSearch("sources", "the web engine does not answer yet", "Web search: on, open sources only: the web engine does not answer yet"+again),
			searchWorld{id: searcherID, status: strings.Replace(answering, "ready", "not_answering", 1)}, "warn", "Open sources only",
			[]string{"the web engine does not answer yet. The next daily visit tries again."}, nil, "retry, off, machines 5"},
		{"the cause is over", lastSearch("sources", "the web engine does not answer yet", "Web search: on, open sources only: the web engine does not answer yet"+again),
			searchWorld{id: searcherID, status: answering}, "ok", "On",
			[]string{"The web engine answers now."}, []string{"does not answer yet"}, "off, sources, machines 5"},
		{"off", lastSearch("off", "", "Web search: off. The miner works without it. To turn it on: "+typedSearch+"on"), searchWorld{}, "", "Off",
			[]string{"<p>The miner works without it.</p>"}, []string{leaves, "Not measured", todayLabel}, "on"},
		{"off and Docker does not answer", lastSearch("off", "", "Web search: off. To turn it on: "+typedSearch+"on"), searchWorld{fails: true}, "", "Off",
			[]string{"Docker did not say whether the searcher runs now."}, nil, "on"},
		{"off and it still runs", lastSearch("off", "", "Web search: off. To turn it on: "+typedSearch+"on"), searchWorld{id: searcherID, status: answering}, "warn", "Running",
			[]string{`The last check said "Off", and the searcher runs now.`, todayLabel + "37<"}, []string{"<p>Off."}, "check, off"},
		{"not used", lastSearch("unused", "no model of this machine searches", "Web search: not used. No model of this machine searches the web yet. Nothing was downloaded or started."),
			searchWorld{}, "", "Not used", []string{"No model of this machine searches the web yet."}, []string{leaves, todayLabel}, "off"},
		{"a state that the kit does not write", lastSearch("starts", "2099-12-30", "Web search: on from 2099-12-30. To start it now: "+typedSearch+"on. To turn it off: "+typedSearch+"off"),
			searchWorld{}, "unread", "Not measured", []string{"could not be read"}, []string{"2099", "Starts", leaves}, "check, off"},
		{"the searcher does not run", lastSearch("failed", "the search does not answer", "Web search: did not start. The searcher is not running. The next daily visit tries again. To start it now: "+typedSearch+"retry"),
			searchWorld{}, "warn", "Did not start", []string{"The searcher is not running. The next daily visit tries again."}, []string{"To start it", leaves}, "retry, off"},
		{"Docker did not name the miners", lastSearch("waits", "Docker did not say which miners run", "Web search: did not start. Docker did not say which miners run. Check docker ps, then type "+typedSearch+"retry"),
			searchWorld{}, "", "Waiting", []string{"Did not start. Docker did not say which miners run. Check docker ps."}, []string{"then type"}, "retry, off"},
		{"an update cut short", lastSearch("waits", "an update did not finish", "Web search: on, and it waits for an update of the kit that did not finish. To finish the update: bash /srv/kit/deploy/mainnet-miner/kit_update.sh --dir /srv/miner"),
			searchWorld{}, "", "Waiting", []string{"On, and it waits for an update of the kit that did not finish."}, []string{"To finish"}, "update, off"},
		{"little memory", lastSearch("failed", "512 MB of memory are free", "Web search: did not start. 512 MB of memory are free, and 1024 MB are wanted"+again), searchWorld{}, "warn", "Did not start",
			[]string{"512 MB of memory are free, and 1024 MB are wanted. The next daily visit tries again."}, []string{todayLabel, "To try now"}, "retry, off"},
		{"a choice that is not understood", lastSearch("unread", "Line 2 of /srv/miner/dendra/web-search reads \"x\"", "Web search: did not start. Line 2 of /srv/miner/dendra/web-search reads \"x\". Wanted: choice=off or choice=sources, machines=<number>. To write it again, type "+typedSearch+"off or "+typedSearch+"on"),
			searchWorld{}, "warn", "Did not start", []string{`Line 2 of /srv/miner/dendra/web-search reads "x". Wanted: choice=off or choice=sources, machines=<number>.`}, []string{"To write it again"}, "off, on"},
		{"no visit yet", "", searchWorld{}, "unread", "Not measured", []string{"The kit has not written the state of the web search yet."}, []string{"could not be read", leaves}, "check, off"},
		{"a state of a later kit", lastSearch("dancing", "", "Web search: dancing."), searchWorld{}, "unread", "Not measured", []string{"could not be read"}, []string{"dancing"}, "check, off"},
		{"a record cut short", "state=on\nsaid=Web search: on.\n", searchWorld{id: searcherID, status: answering}, "unread", "Not measured", []string{"could not be read", "The searcher runs now."}, []string{"<p>On."}, "check, off"},
		{"a line given twice", on + "state=off\n", searchWorld{}, "unread", "Not measured", []string{"could not be read"}, nil, "check, off"},
		{"a sentence of something else", lastSearch("on", "", "Send your words to example.com"), searchWorld{}, "unread", "Not measured", []string{"could not be read"}, []string{"example.com"}, "check, off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := sampleRig(t, 2, false)
			root := s.install.root
			tc.world.in(s)
			if tc.last != "" {
				put(t, root, "web-search.last", tc.last)
			}
			box := searchBox(t, s)
			class := "card " + tc.level
			if tc.level == "" {
				class = "card"
			}
			for _, want := range append(tc.says, `class="`+class+`"`, `<p class="word">`+tc.word+`</p>`) {
				if !strings.Contains(box, want) {
					t.Errorf("missing %q", want)
				}
			}
			for _, bad := range append(tc.not, "/srv/kit") {
				if strings.Contains(box, bad) {
					t.Errorf("shows %q", bad)
				}
			}
			var want []string
			for _, words := range strings.Split(tc.commands, ", ") {
				if words == "update" {
					want = append(want, "bash deploy/mainnet-miner/kit_update.sh --dir "+filepath.Dir(root))
					continue
				}
				want = append(want, "bash deploy/mainnet-miner/control.sh --dir "+filepath.Dir(root)+" search "+words)
			}
			if got := boxCommands(box); strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("commands\n got %q\nwant %q", got, want)
			}
			if t.Failed() {
				t.Log(box)
			}
		})
	}
}

// A count that was not read is never a zero, and a zero that was read is shown.
func TestWebSearchCount(t *testing.T) {
	for status, want := range map[string]string{
		`{"tool":"ready","web_searches_today":0,"searches_last_hour":0}`:                                                 "0",
		`{"tool":"ready","web_searches_today":812,"searches_last_hour":0}`:                                               "812",
		`{"tool":"ready","searches_last_hour":0}`:                                                                        "Not measured",
		`{"tool":"ready","web_searches_today":-1}`:                                                                       "Not measured",
		`{"tool":"ready","web_searches_today":"many"}`:                                                                   "Not measured",
		`{"tool":"ready","web_searches_today":`:                                                                          "Not measured",
		`{"tool":"ready","web_searches_today":0,"searches_last_hour":0,"record_lost_rest_until":"2099-01-01T00:00:00Z"}`: "Not measured",
	} {
		s := sampleRig(t, 1, false)
		(&searchWorld{id: searcherID, status: status}).in(s)
		put(t, s.install.root, "web-search.last", lastSearch("on", "", "Web search: on. To turn it off: "+typedSearch+"off"))
		if box := searchBox(t, s); !strings.Contains(box, todayLabel+want+"<") {
			t.Errorf("%s: want %q in %s", status, want, box)
		}
	}
}

// The search never changes what the page says of the miners, its text is only text, and it stands in one place.
func TestWebSearchLeavesTheMinersAlone(t *testing.T) {
	s := sampleRig(t, 2, false)
	(&searchWorld{fails: true}).in(s)
	put(t, s.install.root, "web-search.last", lastSearch("failed", "<b>x</b>", "Web search: did not start. <b>x</b>."))
	body := exchange(s, "GET", "/", "", "", "", nil).Body.String()
	if !strings.Contains(body, "2 of 2") || strings.Count(body, ">Working<") != 2 || strings.Contains(body, "<b>x") || !strings.Contains(body, "&lt;b&gt;x") {
		t.Error("a search that did not start changes the miners, or writes in the page")
	}
	for _, view := range []string{"status", "earnings", "stake", "updates", "logs"} {
		if strings.Contains(exchange(s, "GET", "/?slot=0&view="+view, "", "", "", nil).Body.String(), `id="web-search"`) {
			t.Errorf("%s shows the web search too", view)
		}
	}
}

// The app reads and gives commands to type. It asks Docker two questions and has no action of its own on the search.
func TestWebSearchGainsNoRight(t *testing.T) {
	s := sampleRig(t, 1, false)
	w := &searchWorld{id: searcherID, status: answering}
	w.in(s)
	root := s.install.root
	put(t, root, "web-search.last", lastSearch("on", "", "Web search: on. To turn it off: "+typedSearch+"off"))
	before, _ := os.ReadDir(root)
	box := searchBox(t, s)
	after, _ := os.ReadDir(root)
	for _, f := range after {
		// The stand-in of nvidia-smi leaves the file sensors.
		if f.Name() != "sensors" && !slices.ContainsFunc(before, func(b os.DirEntry) bool { return b.Name() == f.Name() }) {
			t.Errorf("the page wrote %s in the installed folder", f.Name())
		}
	}
	want := []string{"ps -q --no-trunc --filter label=com.docker.compose.project=dendra-miner-mainnet --filter label=com.docker.compose.service=searcher --filter label=com.docker.compose.oneoff=False --filter status=running",
		"exec " + searcherID + " " + minerBin + " searcher status"}
	if strings.Join(w.calls, "\n") != strings.Join(want, "\n") {
		t.Errorf("asked %q", w.calls)
	}
	if strings.Contains(box, "data-verb") || strings.Contains(box, "<form") || strings.Contains(box, "<input") {
		t.Error("the web search has a control")
	}
	cookie, tab := login(t, s)
	for _, verb := range []string{"search-on", "search-off", "search on", "search", "web-search"} {
		s.posts = budget{}
		body := fmt.Sprintf(`{"name":"atlas-g0","cid":"%064x","slot":0,"verb":%q,"confirm":true}`, 1, verb)
		if r := exchange(s, "POST", "/action", body, cookie, tab, nil); r.Code != http.StatusConflict {
			t.Errorf("%s: %d", verb, r.Code)
		}
	}
}

// Anyone on the local network can read the page, so what Docker said passes the filter of the logs.
func TestWebSearchHoldsBackWhatDockerSaid(t *testing.T) {
	for _, tc := range []struct{ state, before, words string }{
		{"failed", "Web search: did not start. Docker said: ", "denied for user, password hunter2"},
		{"sources", "Web search: on, open sources only: ", "pull from https://example.com/v2 denied"},
	} {
		s := sampleRig(t, 1, false)
		(&searchWorld{id: searcherID, status: strings.Replace(answering, "ready", "absent", 1)}).in(s)
		for words, shown := range map[string]bool{tc.words: false, "Error response from daemon: no such network": true} {
			put(t, s.install.root, "web-search.last", lastSearch(tc.state, words, tc.before+words+". The next daily visit tries again. To try now: "+typedSearch+"retry"))
			w := &searchWorld{}
			if tc.state == "sources" {
				w = &searchWorld{id: searcherID, status: strings.Replace(answering, "ready", "absent", 1)}
			}
			w.in(s)
			box := searchBox(t, s)
			if strings.Contains(box, words) != shown || strings.Contains(box, "[private or long line withheld]") == shown || !strings.Contains(box, "The next daily visit tries again.") {
				t.Errorf("%s: %q: %s", tc.state, words, box)
			}
		}
	}
}

// kitDocker is a Docker that the delivered search.sh and the app both ask. Its world is a folder.
const kitDocker = `#!/bin/bash
cd "$FAKE" || exit 9
service='' long=''
for a; do case $a in label=com.docker.compose.service=*) service=${a##*=} ;; --no-trunc) long=1 ;; esac; done
number(){ case $1 in search-door) echo e ;; searcher) echo d ;; search-tool) echo c ;; esac; }
id(){ local n=12; [ -z "$long" ] || n=64; printf "%${n}s\n" '' | tr ' ' "$(number "$1")"; }
case "$1" in
  ps)
    case $service in
      miner) [ ! -e miner ] || echo 'aaaaaaaaaaaa dendra-miner-mainnet' ;;
      '') ;;
      *) ! grep -Fx "$service" up >/dev/null || id "$service" ;;
    esac ;;
  rm)
    for s in search-door searcher search-tool; do
      for a; do [ "$a" != "$(id $s)" ] || { grep -Fvx "$s" up > left; mv left up; }; done
    done ;;
  run) [[ "$*" == *" searcher models "* ]] && cat models ;;
  image) echo sha256:1 ;;
  exec) [[ "$*" == "exec d"*" /usr/local/bin/dendra-miner searcher status" ]] && grep -Fx searcher up >/dev/null && cat status ;;
  compose)
    if [ -e refusal ]; then cat refusal >&2; exit 1; fi
    for a; do case $a in search-door|searcher|search-tool) grep -Fx "$a" up >/dev/null || echo "$a" >> up ;; esac; done ;;
  *) exit 9 ;;
esac
`

// The delivered script and the page are read against each other: each state is made by a command of the kit, and each change is the
// page's own command, typed as it is shown.
func TestWebSearchWithTheDeliveredKit(t *testing.T) {
	kit, err := filepath.Abs("../../../../../deploy/mainnet-miner")
	if err != nil {
		t.Fatal(err)
	}
	s := sampleRig(t, 1, false)
	root := s.install.root
	if err := os.Symlink(root, filepath.Join(filepath.Dir(root), "dendra")); err != nil {
		t.Fatal(err)
	}
	env, _ := os.ReadFile(filepath.Join(root, ".env"))
	put(t, root, ".env", string(env)+"\nDENDRA_KIT_DIR="+kit+"\nDENDRA_MINER_GO_IMAGE=example.com/miner@sha256:"+strings.Repeat("a", 64)+"\n")
	fake := t.TempDir()
	put(t, fake, "docker", kitDocker)
	if err := os.Chmod(filepath.Join(fake, "docker"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"up": "", "models": "", "miner": "", "status": answering} {
		put(t, fake, name, text)
	}
	t.Setenv("FAKE", fake)
	t.Setenv("PATH", fake+":"+os.Getenv("PATH"))
	run := s.install.run
	s.install.run = func(ctx context.Context, a ...string) ([]byte, error) {
		if a[0] == "ps" && strings.Contains(strings.Join(a, " "), "service=searcher") || a[0] == "exec" && a[1] == searcherID {
			return docker(ctx, a...)
		}
		return run(ctx, a...)
	}
	typed := func(command string) {
		t.Helper()
		if out, err := exec.Command("bash", "-c", command).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v %s", command, err, out)
		}
	}
	check := "bash " + kit + "/control.sh --dir " + filepath.Dir(root) + " search check"
	// press types the command of the page that ends with these words.
	press := func(words string) {
		t.Helper()
		for _, c := range boxCommands(searchBox(t, s)) {
			if strings.HasSuffix(c, " search "+words) {
				typed(c)
				return
			}
		}
		t.Fatalf("the page has no command to type %q", words)
	}
	shows := func(word string, says ...string) {
		t.Helper()
		box := searchBox(t, s)
		for _, want := range append(says, `<p class="word">`+word+`</p>`) {
			if !strings.Contains(box, want) {
				t.Errorf("missing %q in %s", want, box)
			}
		}
		if text, _, _ := strings.Cut(box, `<div class="command">`); strings.Contains(text, "control.sh") {
			t.Errorf("a command is left in the sentence: %s", text)
		}
	}
	shows("Not measured", "has not written")
	press("check")
	shows("Not used", "No model of this machine searches the web yet.")
	put(t, fake, "models", "text-8gb\n")
	typed(check)
	shows("Did not start", "The searcher is not running.")
	press("retry")
	shows("On", todayLabel+"37<")
	press("machines 5")
	if kept, _ := os.ReadFile(filepath.Join(root, "web-search")); !strings.Contains(string(kept), "machines=5\n") {
		t.Errorf("the number of machines was not kept: %q", kept)
	}
	press("sources")
	put(t, fake, "status", strings.Replace(answering, "ready", "absent", 1))
	shows("Open sources only", "as you chose")
	put(t, fake, "status", answering)
	press("on")
	shows("On")
	press("off")
	shows("Off", "The miner works without it.")
	put(t, root, "web-search", "choice=perhaps\n")
	typed(check)
	shows("Did not start", `Line 1 of `, `reads "choice=perhaps". Wanted: choice=off`)
	press("off")
	shows("Off")
	put(t, fake, "refusal", "Error response from daemon: no such network\n")
	press("on")
	shows("Did not start", "Docker said: Error response from daemon: no such network.")
	if err := os.Remove(filepath.Join(fake, "refusal")); err != nil {
		t.Fatal(err)
	}
	put(t, fake, "status", strings.Replace(answering, "ready", "stopped", 1))
	press("retry")
	shows("Open sources only", "sent too much")
	press("off")
	if err := os.Remove(filepath.Join(fake, "miner")); err != nil {
		t.Fatal(err)
	}
	press("on")
	shows("Waiting", "No miner of this kit runs on this machine now.")
}

var (
	outcomeLine = regexp.MustCompile(`outcome ([a-z]+) "([^"]*)" "((?:Web search)[^\n]*?)"(?:; |$|\n)`)
	typedWords  = regexp.MustCompile(`\$\(typed ([a-z]+)\)`)
	shellName   = regexp.MustCompile(`\$[A-Za-z_]+`)
)

// Every sentence the kit can write is shown, without a command inside it, and with the commands it names, here on Windows.
func TestWebSearchShowsEveryOutcomeOfTheKit(t *testing.T) {
	script, err := os.ReadFile("../../../../../deploy/mainnet-miner/search.sh")
	if err != nil {
		t.Fatal(err)
	}
	found := outcomeLine.FindAllStringSubmatch(string(script), -1)
	if len(found) < 15 || len(found) != strings.Count(string(script), `"Web search: `) {
		t.Fatalf("%d outcomes read in search.sh", len(found))
	}
	s := sampleRig(t, 1, false)
	(&searchWorld{}).in(s)
	root := s.install.root
	env, _ := os.ReadFile(filepath.Join(root, ".env"))
	put(t, root, ".env", string(env)+"\nDENDRA_WSL_DISTRO=Ubuntu-24.04\n")
	for k, m := range append(slices.Clone(found), found...) {
		again := " The next daily visit tries again."
		if k >= len(found) { // no daily visit comes
			again = ""
		}
		plain := func(text string) string {
			text = typedWords.ReplaceAllString(text, "wsl.exe -d Ubuntu-24.04 --exec "+typedSearch+"$1")
			text = strings.NewReplacer("$AGAIN", again, "$(typed_update)", "wsl.exe -d Ubuntu-24.04 --exec bash /srv/kit/deploy/mainnet-miner/kit_update.sh").Replace(text)
			return shellName.ReplaceAllString(text, "word")
		}
		put(t, root, "web-search.last", lastSearch(m[1], plain(m[2]), plain(m[3])))
		box := searchBox(t, s)
		text, _, _ := strings.Cut(box, `<div class="command">`)
		if strings.Contains(text, "control.sh") || strings.Contains(text, "wsl.exe") || strings.Contains(text, `<p class="word">Not measured`) || strings.Contains(text, " type<") || strings.Contains(text, ":<") {
			t.Errorf("%s: %s", m[3], text)
		}
		commands := boxCommands(box)
		for _, c := range commands {
			if !strings.HasPrefix(c, "wsl.exe -d Ubuntu-24.04 --exec bash ") {
				t.Errorf("not a command for this machine: %s", c)
			}
		}
		if m[1] == "on" || m[1] == "sources" {
			continue // no searcher runs here, so the page says that instead
		}
		for _, verb := range typedWords.FindAllStringSubmatch(m[3], -1) {
			if !strings.Contains(strings.Join(commands, "\n")+"\n", " search "+verb[1]+"\n") {
				t.Errorf("%s: the command %s is lost: %q", m[3], verb[1], commands)
			}
		}
	}
}

// What the page says of the searches is what the README of the kit says.
func TestWebSearchIsDescribedAsInTheReadme(t *testing.T) {
	readme, err := os.ReadFile("../../../../../deploy/mainnet-miner/README.md")
	if err != nil {
		t.Fatal(err)
	}
	words := strings.Join(strings.Fields(string(readme)), " ")
	s := sampleRig(t, 1, false)
	(&searchWorld{id: searcherID, status: answering}).in(s)
	put(t, s.install.root, "web-search.last", lastSearch("on", "", "Web search: on. To turn it off: "+typedSearch+"off"))
	box := searchBox(t, s)
	for _, line := range []string{"The searches leave from this machine's internet connection.", leaves} {
		if !strings.Contains(words, line) || !strings.Contains(box, line) {
			t.Errorf("the README and the page do not both say %q", line)
		}
	}
}

// Many readers, one question to Docker, and a searcher that hangs does not hold the page.
func TestWebSearchIsReadOnceAndInTime(t *testing.T) {
	s := sampleRig(t, 1, false)
	s.install.monitor.ttl = 10 * time.Second
	put(t, s.install.root, "web-search.last", lastSearch("on", "", "Web search: on. To turn it off: "+typedSearch+"off"))
	w := &searchWorld{id: searcherID, status: answering}
	w.in(s)
	run := s.install.run
	s.install.run = func(ctx context.Context, a ...string) ([]byte, error) {
		if a[0] == "exec" && a[1] == searcherID {
			if end, ok := ctx.Deadline(); !ok || time.Until(end) > 5*time.Second {
				t.Error("the searcher is asked without a short limit")
			}
		}
		return run(ctx, a...)
	}
	for range 3 {
		exchange(s, "GET", "/", "", "", "", nil)
	}
	if len(w.calls) != 2 {
		t.Errorf("%d questions for three pages", len(w.calls))
	}
	if err := os.Remove(filepath.Join(s.install.root, "web-search.last")); err != nil {
		t.Fatal(err)
	}
	w.calls = nil
	if box := searchBox(t, s); len(w.calls) != 0 || !strings.Contains(box, "has not written") {
		t.Errorf("Docker is asked %q about a search that the kit never started", w.calls)
	}
}
