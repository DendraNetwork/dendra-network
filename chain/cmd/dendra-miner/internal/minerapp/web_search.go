//go:build linux

package minerapp

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The web search of the machine, on the Rig page. The kit decides and says it: deploy/mainnet-miner/search.sh leaves its last
// outcome in web-search.last, with the sentence to show. The searcher counts. This file reads both and changes nothing: the page
// gives the commands of the kit to type. Nothing here touches the state of a miner or its alerts.

const notMeasured = "Not measured"

type searchPanel struct {
	Level, Word, Text string // no level: nothing to do and nothing to praise
	Leaves            bool   // this machine sends the searches it is asked for
	Readings          []field
	Commands          []field
}

// searcherNow is what Docker and the searcher answer now. A status without a running searcher does not exist.
type searcherNow struct {
	read, running bool
	status        map[string]any
}

var searchWords = map[string]string{"on": "On", "sources": "Open sources only", "off": "Off",
	"unused": "Not used", "waits": "Waiting", "failed": "Did not start", "unread": "Did not start"}

var searchVerb = regexp.MustCompile(`control\.sh (?:--dir \S+ )?search (on|off|sources|retry|check)\b|/kit_update\.sh\b`)

// webSearch serves every reader of the page from one reading, like the other readings of the machine.
func (i *installation) webSearch(ctx context.Context) *searchPanel {
	m := &i.monitor
	m.searching.Lock()
	defer m.searching.Unlock()
	m.mu.Lock()
	gen := m.generation
	m.mu.Unlock()
	if m.search == nil || m.searchGeneration != gen || !time.Now().Before(m.searchExpires) {
		limited, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
		defer cancel()
		m.search = i.readSearch(limited)
		m.searchGeneration, m.searchExpires = gen, time.Now().Add(m.ttl)
	}
	return m.search
}

func (i *installation) searcher(ctx context.Context) searcherNow {
	raw, err := i.run(ctx, "ps", "-q", "--no-trunc", "--filter", "label=com.docker.compose.project=dendra-miner-mainnet",
		"--filter", "label=com.docker.compose.service=searcher", "--filter", "label=com.docker.compose.oneoff=False", "--filter", "status=running")
	id := strings.TrimSpace(string(raw))
	if err != nil || id != "" && !cidRE.MatchString(id) {
		return searcherNow{}
	}
	if id == "" {
		return searcherNow{read: true}
	}
	return searcherNow{read: true, running: true, status: i.doc(ctx, id, minerBin, "searcher", "status")}
}

func (i *installation) readSearch(ctx context.Context) *searchPanel {
	path := filepath.Join(i.root, "web-search.last")
	last := settings(path)
	state, why := last["state"], last["why"]
	at, badTime := time.Parse(time.RFC3339, last["at"])
	said, commands, ok := kitSaid(last["said"])
	word := searchWords[state]
	p := &searchPanel{Level: levelUnread, Word: notMeasured}
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		// The kit writes this file before it starts anything, so there is no searcher to ask Docker about.
		p.Text = "The kit has not written the state of the web search yet."
		p.Commands = i.searchCommands([]string{"check", "off"}, "")
		return p
	}
	live := i.searcher(ctx)
	if word == "" || badTime != nil || !ok {
		p.Text = "The state that the kit wrote could not be read."
		if live.running {
			p.Text += " The searcher runs now."
		}
		state, commands = "", []string{"check"}
	} else {
		p.Word, p.Text = word, said
		// A cause can end with the last line of Docker. This page is open to the local network, so it follows the rule of the logs.
		if (state == "failed" || state == "sources") && why != "" && privateLog.MatchString(why) {
			p.Text = strings.ReplaceAll(said, why, "[private or long line withheld]")
		}
		p.Level = map[string]string{"on": levelOK, "sources": levelOK, "failed": levelWarn, "unread": levelWarn}[state]
		if state == "sources" && why != "" {
			p.Level = levelWarn
		}
	}
	searches := state == "on" || state == "sources"
	p.Leaves = searches
	tool := value(live.status, "tool")
	switch {
	case state == "":
	case !live.read:
		p.Text += " Docker did not say whether the searcher runs now."
		if searches {
			p.Level, p.Word = levelUnread, word+" at the last check"
		}
	case searches && !live.running:
		p.Level, p.Word, p.Text = levelWarn, "Not running", "The kit turned it on, and its searcher does not run now."
		commands = []string{"retry"}
	case searches && live.status == nil:
		p.Level = levelWarn
		p.Text += " The searcher runs and gives no answer now."
	case state == "on" && tool != "ready":
		p.Level, p.Word, p.Text = levelWarn, searchWords["sources"], "The web engine does not answer now, so only the open sources are searched."
		commands = []string{"retry"}
	case state == "sources" && why != "" && tool == "ready":
		state = "on"
		p.Level, p.Word, p.Text = levelOK, searchWords[state], "The web engine answers now."
		commands = nil
	case live.running && !searches && state != "waits":
		p.Level, p.Word, p.Text = levelWarn, "Running", `The last check said "`+word+`", and the searcher runs now.`
		commands = []string{"check"}
		state = ""
	}
	p.Text = strings.TrimSpace(strings.TrimPrefix(p.Text, p.Word+".")) // the word stands just above
	if state != "off" {
		commands = append(commands, "off")
	}
	if p.Word == "On" || p.Word == "On at the last check" {
		commands = append(commands, "sources")
	}
	machines := count(value(live.status, "machines"))
	if searches && machines == "0" {
		commands = append(commands, "machines")
	}
	p.Commands = i.searchCommands(commands, state)

	if searches || live.running {
		read := func(key string) string {
			// A searcher that lost its record counts again from zero.
			n := count(value(live.status, key))
			if n == "" || value(live.status, "record_lost_rest_until") != "" {
				return notMeasured
			}
			return n
		}
		p.Readings = append(p.Readings, field{"Searches with the web engine today (UTC)", read("web_searches_today")},
			field{"Searches in the last hour, open sources included", read("searches_last_hour")})
		if machines != "" && machines != "0" {
			p.Readings = append(p.Readings, field{"Machines on this connection", machines})
		}
	}
	if p.Word != notMeasured {
		p.Readings = append(p.Readings, field{"Last check", dated(at, 48*time.Hour)})
	}
	return p
}

// kitSaid takes the commands out of the sentence of the kit, because the page writes them apart, and names them in their order.
func kitSaid(said string) (text string, verbs []string, ok bool) {
	said, ok = strings.CutPrefix(said, "Web search: ")
	if !ok || said == "" || len(said) > 1200 {
		return "", nil, false
	}
	for _, m := range searchVerb.FindAllStringSubmatch(said, -1) {
		verbs = append(verbs, cmp.Or(m[1], "update"))
	}
	var kept []string
	for part := range strings.SplitSeq(said, ". ") {
		if searchVerb.MatchString(part) {
			// "Check docker ps, then type ..." keeps its first half.
			if part, _, ok = strings.Cut(part, ", then type "); !ok {
				continue
			}
		}
		kept = append(kept, strings.TrimSuffix(part, "."))
	}
	if len(kept) == 0 || kept[0] == "" {
		return "", nil, false
	}
	return sentence(errors.New(strings.Join(kept, ". "))), verbs, true
}

// searchCommands writes each command from fixed words and from the installed path. The text of the kit only chooses among them.
func (i *installation) searchCommands(asked []string, state string) []field {
	on := i.commands(target{Env: settings(filepath.Join(i.root, ".env"))})
	start := "Turn it on now"
	if state == "sources" {
		start = "Use the web engine too"
	}
	all := map[string]field{
		"on":       {start, on.Search("on")},
		"off":      {"Turn it off", on.Search("off")},
		"sources":  {"Search the open sources only", on.Search("sources")},
		"retry":    {"Try again now", on.Search("retry")},
		"check":    {"Check it now", on.Search("check")},
		"update":   {"Finish the update of the kit", on.Update("")},
		"machines": {"Several machines on this connection? Tell each one, with your number", on.Search("machines 5")},
	}
	var out []field
	for k, verb := range asked {
		if !slices.Contains(asked[:k], verb) {
			out = append(out, all[verb])
		}
	}
	return out
}
