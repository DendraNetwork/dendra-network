package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/modelname"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netinfo"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// What the gateway knows of the web search of the miners: which of them can search, which web engines the project opens,
// and what those engines answered lately. It holds names, times and states, never a word that anyone searched.

// The values of DENDRA_WEB_SEARCH. Any other one leaves the search off.
const (
	webSearchAny     = "web"     // open sources and the web engines that the network file opens
	webSearchSources = "sources" // open sources only
)

const everyModel = "all" // the word that DENDRA_WEB_SEARCH_MODELS holds alone to open search on models without a predecessor

const (
	shareFile       = "state.json"
	maxShareFile    = 1 << 20 // 512 miners with eight 128-byte model IDs each
	maxSharedMiners = 512
	maxMinerModels  = 8              // kept for each miner, those it served last
	shareWindow     = 24 * time.Hour // the miners that answered within it are counted
	workloadEvery   = time.Minute    // between two reads of the counts of the workload gateway

	engineStates   = 20 // the last states kept for each engine
	engineEnough   = 10 // states before a warning
	engineFoundLow = 3  // the warning comes under this many found
	engineFoundOk  = 6  // the engine has recovered from this many: between the two, nothing changes
	engineFoundOf  = 10 // in this many

	networkFileEvery  = time.Hour
	networkFileRetry  = 5 * time.Minute
	networkFileLife   = 3 * time.Hour // an older read opens no engine
	networkFileWait   = 10 * time.Second
	maxNetworkFile    = 64 << 10
	networkFileHops   = 3
	webSearchFolder   = "web-search"
	shareFileVersion  = 1
	unknownEngineName = "other"
)

// webEngines are the web engines a miner can ask, in the order /v1/models lists them.
var webEngines = []string{"brave", "bing", "duckduckgo"}

var sharedMinerID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)

// envelopeProof is what the answer to an offer says of its miner.
type envelopeProof byte

const (
	noProof   envelopeProof = iota // no search was offered, or the miner does not say that it can
	goodProof                      // its envelope opened
	badProof                       // it says that it can, and sent none that opens
)

type sharedMiner struct {
	At  int64 `json:"at"`            // its last answer
	Can bool  `json:"can"`           // what it said then
	Bad int64 `json:"bad,omitempty"` // when it last sent an envelope that does not open, and not just after a good one

	Opened bool             `json:"opened,omitempty"` // its last envelope opened
	Models map[string]int64 `json:"models,omitempty"` // its last answer for each model
}

type sharedEngine struct {
	Last   string `json:"last"` // one letter for each state, the newest at the end
	Warned bool   `json:"warned,omitempty"`
}

type sharedState struct {
	Version int                     `json:"version"`
	Miners  map[string]sharedMiner  `json:"miners"`
	Engines map[string]sharedEngine `json:"engines"`
	Read    int64                   `json:"read,omitempty"` // when the network file was last read
	Open    []string                `json:"open,omitempty"` // the engines it opened then
}

type searchShare struct {
	mode   string
	models []string // those that may search (searchModels)
	url    string   // of the network file, "" when there is none to read
	dir    string

	forOthers   bool   // another user reads the file
	workloadDir string // the folder where the workload gateway leaves its counts, "" for none

	logf  func(string, ...any)
	now   func() time.Time
	fetch func(ctx context.Context, url string) (string, error)

	mu      sync.Mutex
	miners  map[string]sharedMiner
	engines map[string]sharedEngine
	read    time.Time
	open    []string
	unsaved bool // the last save failed, and the journal says so
	unread  bool // the last read of the network file failed, and the journal says so

	workload       map[string]sharedMiner // as last read in workloadDir
	workloadAt     time.Time
	workloadUnread bool // that read failed, and the journal says so
}

// searchModels reads DENDRA_WEB_SEARCH_MODELS: model ids separated by commas, or everyModel alone. A small model may obey a
// hostile page, so a value with anything wrong in it opens no model at all, and wrong is the end of the sentence that says it.
func searchModels(value string) (models []string, wrong string) {
	if value = strings.TrimSpace(value); value == "" {
		return nil, "names no model"
	}
	if strings.EqualFold(value, everyModel) {
		return []string{everyModel}, ""
	}
	for id := range strings.SplitSeq(value, ",") {
		id = strings.TrimSpace(id)
		switch {
		case !modelname.ValidID(id):
			return nil, fmt.Sprintf("holds %q, which is not a model id", id)
		case strings.EqualFold(id, everyModel):
			return nil, "holds " + everyModel + " beside a model id"
		case slices.Contains(models, id):
			return nil, "names " + id + " twice"
		}
		models = append(models, id)
	}
	return models, ""
}

func newSearchShare(mode string, models []string, address, dir string, logf func(string, ...any)) *searchShare {
	s := &searchShare{mode: mode, models: models, dir: dir, logf: logf, now: time.Now, fetch: networkFileReader(directTransport()),
		miners: map[string]sharedMiner{}, engines: map[string]sharedEngine{}}
	if mode != webSearchAny {
		return s
	}
	if u, err := url.Parse(address); err == nil && u.Scheme == "https" && u.Host != "" {
		s.url = address
	} else {
		logf("DENDRA_CONFIG_URL holds no https address: no web engine opens, and a search uses the open sources only")
	}
	return s
}

// load takes the counts of an earlier run. A file that is missing, cut or forged costs them at most: each part is checked,
// and what is wrong is left out.
func (s *searchShare) load() {
	if s.dir == "" { // no home: the current folder is not ours
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if left, err := filepath.Glob(filepath.Join(s.dir, ".writing-*")); err == nil { // a write that a stop cut
		for _, path := range left {
			os.Remove(path)
		}
	}
	now := s.now().Unix()
	kept, err := readShareFile(s.dir, now)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			s.logf("web search: the counts of the last run cannot be read, and start again")
		}
		return
	}
	s.miners = kept.Miners
	s.bound()
	for name, e := range kept.Engines {
		if slices.Contains(webEngines, name) && strings.Trim(e.Last, "fnx") == "" {
			e.Last = e.Last[max(0, len(e.Last)-engineStates):]
			s.engines[name] = e
		}
	}
	if kept.Read > 0 && kept.Read <= now {
		s.read = time.Unix(kept.Read, 0)
		for _, name := range webEngines {
			if slices.Contains(kept.Open, name) {
				s.open = append(s.open, name)
			}
		}
	}
}

// readShareFile reads the counts in a folder, and leaves out each miner that is not well formed. The folder may belong to
// another container, and the caller holds the lock of every answer: a link is not followed, and a pipe is not waited for.
func readShareFile(dir string, now int64) (sharedState, error) {
	f, err := openNoFollow(filepath.Join(dir, shareFile))
	if err != nil {
		return sharedState{}, err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return sharedState{}, errors.New("it is not a plain file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxShareFile+1))
	if err != nil {
		return sharedState{}, err
	}
	var kept sharedState
	if len(raw) > maxShareFile || json.Unmarshal(raw, &kept) != nil || kept.Version != shareFileVersion {
		return sharedState{}, errors.New("the file is damaged")
	}
	miners := map[string]sharedMiner{}
	for id, m := range kept.Miners {
		if sharedMinerID.MatchString(id) && m.At > 0 && m.At <= now && m.Bad >= 0 && m.Bad <= now {
			maps.DeleteFunc(m.Models, func(model string, at int64) bool { return !modelname.ValidID(model) || at <= 0 || at > now })
			boundModels(m.Models)
			miners[id] = m
		}
	}
	kept.Miners = miners
	return kept, nil
}

// save writes the counts. Without a disk they last as long as the process. The caller holds the lock.
func (s *searchShare) save() {
	state := sharedState{Version: shareFileVersion, Miners: s.miners, Engines: s.engines, Open: s.open}
	if !s.read.IsZero() {
		state.Read = s.read.Unix()
	}
	folder, file := os.FileMode(0700), os.FileMode(0600)
	if s.forOthers {
		folder, file = 0755, 0644
	}
	err := os.MkdirAll(s.dir, folder)
	if err == nil {
		err = storeJSON(s.dir, shareFile, state, file)
	}
	if err != nil && !s.unsaved {
		s.logf("web search: the counts cannot be saved (%v): a restart loses them", err)
	}
	s.unsaved = err != nil
}

// bound forgets the miners that answered the longest ago. The caller holds the lock.
func (s *searchShare) bound() {
	for len(s.miners) > maxSharedMiners {
		oldest := ""
		for id, m := range s.miners {
			if o := s.miners[oldest]; oldest == "" || m.At < o.At || m.At == o.At && id < oldest {
				oldest = id
			}
		}
		delete(s.miners, oldest)
	}
}

// boundModels forgets the models that a miner served the longest ago.
func boundModels(models map[string]int64) {
	for len(models) > maxMinerModels {
		oldest := ""
		for model, at := range models {
			if o := models[oldest]; oldest == "" || at < o || at == o && model < oldest {
				oldest = model
			}
		}
		delete(models, oldest)
	}
}

func recent(then, now time.Time, window time.Duration) bool {
	return !then.After(now) && now.Sub(then) <= window
}

// answered counts a miner that answered: what it says of itself, what its envelope proved, and the model it served, "" when
// that is not known.
func (s *searchShare) answered(miner string, can bool, proof envelopeProof, model string) {
	if s == nil || !sharedMinerID.MatchString(miner) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().Unix()
	m := s.miners[miner]
	m.At, m.Can = now, can
	switch {
	case proof == goodProof:
		m.Bad, m.Opened = 0, true
	case proof == badProof && m.Opened: // one bad envelope after a good one may be an accident
		m.Opened = false
	case proof == badProof:
		m.Bad = now
	}
	if modelname.ValidID(model) {
		if m.Models == nil {
			m.Models = map[string]int64{}
		}
		m.Models[model] = now
		boundModels(m.Models)
	}
	s.miners[miner] = m
	s.bound()
	s.save()
}

// asked counts what each web engine did in the rounds of one answer. An engine is known by the list of the round alone: a
// round without one says nothing of any of them.
func (s *searchShare) asked(rounds []websearch.Round) {
	if s == nil {
		return
	}
	letters := map[websearch.WebState]string{websearch.WebFound: "f", websearch.WebNothingFound: "n", websearch.WebFailed: "x"}
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for _, round := range rounds {
		for _, a := range round.Asked {
			letter := letters[a.State]
			if letter == "" || !slices.Contains(webEngines, a.Engine) {
				continue
			}
			e := s.engines[a.Engine]
			e.Last += letter
			e.Last = e.Last[max(0, len(e.Last)-engineStates):]
			found, all := strings.Count(e.Last, "f"), len(e.Last)
			switch {
			case all < engineEnough:
			case found*engineFoundOf >= engineFoundOk*all:
				e.Warned = false
			case found*engineFoundOf < engineFoundLow*all && !e.Warned:
				e.Warned = true
				s.logf("web search: %s found something in %d of its last %d searches. It may refuse the miners: see whether to close it in the network file.",
					a.Engine, found, all)
			}
			s.engines[a.Engine] = e
			changed = true
		}
	}
	if changed {
		s.save()
	}
}

// openEngines are the engines the last read of the network file opened. The caller holds the lock.
func (s *searchShare) openEngines() []string {
	if s.mode != webSearchAny || s.read.IsZero() || !recent(s.read, s.now(), networkFileLife) {
		return nil
	}
	return s.open
}

// serves is what /health says of the search a reader may ask here, and of the models that may make it. The host's tool
// compares both with what it was told to run.
func (s *searchShare) serves() (mode, models string) {
	switch {
	case s == nil || s.forOthers:
		return "off", ""
	case s.url == "": // the network file opens the web engines, and there is none to read
		return webSearchSources, strings.Join(s.models, ",")
	}
	return s.mode, strings.Join(s.models, ",")
}

// Check the serving ID literally. A named model's permission does not follow
// replaces. Measure the successor and name it before opening search on it.
func (s *searchShare) permits(model string, successor bool) bool {
	if slices.Contains(s.models, everyModel) {
		return !successor
	}
	return slices.Contains(s.models, model)
}

// offer is what a question that asks for a search offers its miner now.
func (s *searchShare) offer() seal.Offer {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.openEngines()) > 0 {
		return seal.OfferSearchAny
	}
	return seal.OfferSearch
}

// offerNames are the values of dendra.search.offered and of web_search in /v1/models.
var offerNames = map[seal.Offer]string{seal.OfferSearch: webSearchSources, seal.OfferSearchAny: webSearchAny}

// everyMiner is what is known of the miners here and in the counts of the workload gateway, whose questions reach miners that
// no reader asked. The newest answer says what a miner can do. The caller holds the lock.
func (s *searchShare) everyMiner() map[string]sharedMiner {
	if s.workloadDir == "" {
		return s.miners
	}
	if now := s.now(); s.workloadAt.IsZero() || !recent(s.workloadAt, now, workloadEvery) {
		s.workloadAt = now
		read, err := readShareFile(s.workloadDir, now.Unix())
		if err == nil {
			s.workload = read.Miners
		} else if !s.workloadUnread {
			s.logf("web search: the counts of the workload gateway cannot be read (%v): its answers are not counted", err)
		}
		s.workloadUnread = err != nil
	}
	every := maps.Clone(s.miners)
	for id, w := range s.workload {
		m, known := every[id]
		if !known {
			every[id] = w
			continue
		}
		if w.At > m.At {
			m.At, m.Can = w.At, w.Can
		}
		models := maps.Clone(w.Models)
		for model, at := range m.Models {
			if models == nil {
				models = map[string]int64{}
			}
			models[model] = max(models[model], at)
		}
		m.Models = models
		every[id] = m
	}
	return every
}

// announced is what /v1/models says of a model: the search its miners can make, and the web engines open to them. It is ""
// for a model that may not search, and while fewer than half of the miners that answered on it in the last day can. A model
// that nobody answered on is worth what all the miners are, and so is "".
func (s *searchShare) announced(model string) (kind string, engines []string) {
	if s == nil || !s.permits(model, false) {
		return "", nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now, all, can, allOn, canOn := s.now(), 0, 0, 0, 0
	for _, m := range s.everyMiner() {
		if !recent(time.Unix(m.At, 0), now, shareWindow) {
			continue
		}
		able := 0
		if m.Can && (m.Bad == 0 || !recent(time.Unix(m.Bad, 0), now, shareWindow)) {
			able = 1
		}
		all, can = all+1, can+able
		if at, served := m.Models[model]; served && recent(time.Unix(at, 0), now, shareWindow) {
			allOn, canOn = allOn+1, canOn+able
		}
	}
	if allOn > 0 {
		all, can = allOn, canOn
	}
	if all == 0 || 2*can < all {
		return "", nil
	}
	if open := s.openEngines(); len(open) > 0 {
		return webSearchAny, slices.Clone(open)
	}
	return webSearchSources, nil
}

// readNetworkFile reads which engines are open. A failed read keeps the last one for as long as it holds.
func (s *searchShare) readNetworkFile(ctx context.Context) bool {
	text, err := s.fetch(ctx, s.url)
	if ctx.Err() != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		if !s.unread {
			s.logf("web search: the network file cannot be read (%s): its last figures hold for 3 hours", errTypeName(err))
		}
		s.unread = true
		return false
	}
	s.unread = false
	var open []string
	line := netinfo.Parse(text, netinfo.WebSearchKey)[netinfo.WebSearchKey]
	for _, e := range netinfo.Engines(line, webEngines) {
		open = append(open, e.Name)
	}
	slices.SortFunc(open, func(a, b string) int { return slices.Index(webEngines, a) - slices.Index(webEngines, b) })
	for _, name := range open {
		if !s.read.IsZero() && !slices.Contains(s.open, name) { // opened again: what it did before says nothing of now
			delete(s.engines, name)
		}
	}
	s.read, s.open = s.now(), open
	s.save()
	return true
}

// follow reads the network file at the start and then each hour, sooner after a failure.
func (s *searchShare) follow(ctx context.Context) {
	if s == nil || s.url == "" {
		return
	}
	for ctx.Err() == nil {
		pause := networkFileEvery
		if !s.readNetworkFile(ctx) {
			pause = networkFileRetry
		}
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
	}
}

// networkFileReader reads a text over https, through https only: the file says where the readers' searches go.
func networkFileReader(transport http.RoundTripper) func(context.Context, string) (string, error) {
	client := &http.Client{Transport: transport, Timeout: networkFileWait, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if r.URL.Scheme != "https" || len(via) > networkFileHops {
			return errors.New("a redirect that is not followed")
		}
		return nil
	}}
	return func(ctx context.Context, address string) (string, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return "", err
		}
		if r.URL.Scheme != "https" {
			return "", errors.New("not an https address")
		}
		resp, err := client.Do(r)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("status %d", resp.StatusCode)
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxNetworkFile+1))
		if err != nil {
			return "", err
		}
		if len(raw) > maxNetworkFile {
			return "", errors.New("the file is too long")
		}
		return string(raw), nil
	}
}
