package main

// The two registries a signed write is attributed against.
//
// The miner registry maps a miner id to the operator address the chain records. The job registry
// maps a job id to the paying client, and answers whether the list it read announced an unread
// continuation, so a refusal states what the read actually covered.
//
// Each cache carries its state with every answer, and the three states are the point:
//   NEVER_READ — the read never succeeded, so nothing can be attributed to anyone, and the verdict
//                refuses by name (a guard that cannot identify must refuse, never open);
//   FEES       — a read succeeded within the expiry, the answer is fresh;
//   STALE      — a read succeeded once, the copy is past its expiry, and the write is still
//                accepted (a halted chain must not destroy audit evidence).
//
// refresh() never panics and never reports success it does not have: a failed read is a fact the
// cache counts, and the state says which fact.

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"sync"
	"time"
)

// RegState is the freshness state a registry answer carries.
type RegState string

// The three states of a cache, named as the refusal reasons and /stats publish them.
const (
	NeverRead RegState = "NEVER_READ"
	Fees      RegState = "FEES"
	Stale     RegState = "STALE"
)

// MinerRegistry answers who operates a miner. A missing miner and a never-read registry are two
// different facts and stay two different answers.
type MinerRegistry interface {
	operator(minerID string) (string, RegState)
}

// JobRegistry answers who pays for a job, and whether the list the answer came from announced a
// continuation it did not follow.
type JobRegistry interface {
	client(jobID string) (string, RegState)
	listTruncated() bool
}

// registryCache is the shared machinery of both registries: one fetch, an expiry, and a state. The
// parser of the payload is a field, since an embedded method could not be specialised by the job
// registry: the two lists carry different shapes, and a parse that never ran would silently empty
// every registry.
type registryCache struct {
	mu            sync.Mutex
	fetch         func() ([]byte, error)
	parseBody     func(body []byte) (registryCopy, error)
	now           func() float64
	expiry        float64
	lastRead      float64
	read          bool
	entries       map[string]string
	truncated     bool
	lookupsDone   int
	lookupsFailed int
	// readsBegun numbers the reads of the source in the order they began, and copyFrom is the
	// number of the read the copy in place came from, so a slower, older read never replaces it.
	readsBegun uint64
	copyFrom   uint64
	// pending is closed when the latest read that began is over, landed or not; nil when no read
	// is in flight. A lookup the copy in place would answer wrong waits on it.
	pending chan struct{}
}

// registryCopy is what one read of the source yields. It is built without the lock and swapped in
// whole under it, so a lookup never sees half of a read.
type registryCopy struct {
	entries   map[string]string
	truncated bool
}

func newRegistryCache(fetch func() ([]byte, error), now func() float64, expiry float64) *registryCache {
	return &registryCache{fetch: fetch, now: now, expiry: expiry, entries: map[string]string{}}
}

// state is the freshness of the copy, named for the refusal reasons and /stats.
func (c *registryCache) state() RegState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stateLocked()
}

func (c *registryCache) stateLocked() RegState {
	if !c.read {
		return NeverRead
	}
	if c.now()-c.lastRead > c.expiry {
		return Stale
	}
	return Fees
}

// settleLocked waits for the read in flight when the copy in place would answer this lookup wrong:
// never read, past its expiry, or without the entry asked for. Each of those would refuse a caller
// the read may accept, or accept one it may refuse (an operator the chain has replaced). A lookup
// the current copy can answer does not wait: that is the point of reading the source without the
// lock. The wait lasts at most the read, which the gateway client bounds (registryTimeout). The
// caller holds c.mu, and holds it again on return.
func (c *registryCache) settleLocked(id string) {
	for c.pending != nil {
		if _, known := c.entries[id]; known && c.stateLocked() == Fees {
			return
		}
		wait := c.pending
		c.mu.Unlock()
		<-wait
		c.mu.Lock()
	}
}

// refresh reads the source once. A failed read changes nothing but the counters: the copy, if any,
// stays what it was, and the state says so. The source is read without the lock: every signed
// deposit looks the copy up, and one slow gateway read must not hold them all until its timeout;
// only the lookups the copy in place cannot answer wait for it (settleLocked). The read is
// numbered before it starts and swapped in only if no later read has landed first.
func (c *registryCache) refresh() bool {
	c.mu.Lock()
	c.readsBegun++
	ticket := c.readsBegun
	done := make(chan struct{})
	c.pending = done
	c.mu.Unlock()
	defer func() {
		// Over, landed or not: the lookups waiting for this read decide on what is in place now.
		c.mu.Lock()
		if c.pending == done {
			c.pending = nil
		}
		c.mu.Unlock()
		close(done)
	}()
	body, err := c.fetch()
	if err != nil {
		return false
	}
	parse := c.parseBody
	if parse == nil {
		parse = parseMinerList
	}
	fresh, err := parse(body)
	if err != nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if ticket < c.copyFrom {
		// A read that began before the one in place carries an older registry: swapping it in
		// would bring back an operator the chain has replaced. The read itself succeeded, and the
		// copy is at least as fresh as it.
		return true
	}
	c.copyFrom = ticket
	c.entries = fresh.entries
	c.truncated = fresh.truncated
	c.read = true
	c.lastRead = c.now()
	return true
}

// parseMinerList reads the payload of the miner registry. An entry without its id or its operator
// is dropped, so an empty string can never be read back as an operator.
func parseMinerList(body []byte) (registryCopy, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return registryCopy{}, err
	}
	var rows []json.RawMessage
	for _, key := range []string{"miner", "Miner", "miners"} {
		if raw, ok := doc[key]; ok && len(raw) > 0 && raw[0] == '[' && json.Unmarshal(raw, &rows) == nil {
			break
		}
	}
	entries := make(map[string]string)
	for _, row := range rows {
		var m map[string]any
		if json.Unmarshal(row, &m) != nil {
			continue
		}
		id, _ := m["miner_id"].(string)
		op, _ := m["operator"].(string)
		if id != "" && op != "" {
			entries[id] = op
		}
	}
	if len(entries) == 0 {
		return registryCopy{}, fmt.Errorf("no usable miner entries")
	}
	return registryCopy{entries: entries}, nil
}

// minerRegistry is the registry cache as the write verdict consumes it.
type minerRegistry struct{ *registryCache }

// newJobRegistry builds the job registry. The reader of one job by id is optional; without it a
// job absent from the page stays absent, which is the state the truncation refusal names.
func newJobRegistry(fetch func() ([]byte, error), now func() float64, expiry float64,
	reader func(jobID string) ([]byte, error)) *jobRegistry {
	j := &jobRegistry{registryCache: newRegistryCache(fetch, now, expiry), reader: reader, byID: map[string]jobEntry{}}
	j.parseBody = parseJobList
	return j
}

func (m minerRegistry) operator(minerID string) (string, RegState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.settleLocked(minerID)
	return m.entries[minerID], m.stateLocked()
}

// jobRegistry adds the payer lookup, the truncation proof and the lookup by id, the path a paginated
// list cannot truncate.
type jobEntry struct {
	client string
	at     float64
}
type jobRegistry struct {
	*registryCache
	reader func(string) ([]byte, error)
	byID   map[string]jobEntry
	order  []string
}

func jobPair(v any) (string, string) {
	m, ok := v.(map[string]any)
	if !ok {
		return "", ""
	}
	id := ""
	for _, k := range []string{"job_id", "jobId", "id"} {
		if x, ok := m[k].(string); ok && x != "" {
			id = x
			break
		}
	}
	client, _ := m["client"].(string)
	return id, client
}

func parseJobList(body []byte) (registryCopy, error) {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil || doc == nil {
		return registryCopy{}, fmt.Errorf("invalid job list")
	}
	var rows []any
	for _, name := range []string{"job", "Job", "jobs"} {
		if list, ok := doc[name].([]any); ok {
			rows = list
			break
		}
	}
	entries := map[string]string{}
	for _, row := range rows {
		id, client := jobPair(row)
		if id != "" && client != "" {
			entries[id] = client
		}
	}
	if len(entries) == 0 {
		return registryCopy{}, fmt.Errorf("no usable job entries")
	}
	var truncated bool
	if v, ok := doc["pagination"]; ok && v != nil {
		p, ok := v.(map[string]any)
		if !ok {
			return registryCopy{}, fmt.Errorf("invalid pagination")
		}
		switch x := p["next_key"].(type) {
		case string:
			truncated = x != ""
		case nil:
		default:
			truncated = true
		}
	}
	return registryCopy{entries: entries, truncated: truncated}, nil
}

func (j *jobRegistry) touch(id string) {
	for i, k := range j.order {
		if k == id {
			j.order = append(j.order[:i], j.order[i+1:]...)
			break
		}
	}
	j.order = append(j.order, id)
}

func (j *jobRegistry) client(jobID string) (string, RegState) {
	j.mu.Lock()
	j.settleLocked(jobID)
	if v, ok := j.entries[jobID]; ok {
		state := j.stateLocked()
		j.mu.Unlock()
		return v, state
	}
	held, has := j.byID[jobID]
	if has && j.now()-held.at <= j.expiry {
		j.touch(jobID)
		state := j.stateLocked()
		j.mu.Unlock()
		return held.client, state
	}
	j.mu.Unlock()
	if jobID == "" || j.reader == nil {
		return held.client, j.state()
	}
	raw, err := j.reader(jobID)
	var doc map[string]any
	if err == nil {
		err = json.Unmarshal(raw, &doc)
		if doc == nil {
			err = fmt.Errorf("invalid job document")
		}
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.lookupsDone++
	if err != nil {
		j.lookupsFailed++
		return held.client, j.stateLocked()
	}
	id, client := jobPair(doc["job"])
	if id != jobID || client == "" {
		delete(j.byID, jobID)
		for i, k := range j.order {
			if k == jobID {
				j.order = append(j.order[:i], j.order[i+1:]...)
				break
			}
		}
		return "", j.stateLocked()
	}
	j.byID[jobID] = jobEntry{client, j.now()}
	j.touch(jobID)
	for len(j.order) > 4096 {
		delete(j.byID, j.order[0])
		j.order = j.order[1:]
	}
	return client, j.stateLocked()
}

func (j *jobRegistry) listTruncated() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.truncated
}

// jobFromKey is the naming convention of a deposit key for a job: the job id is everything before
// the last "__", and the tail must be the miner the header names. A jobId may itself contain "__",
// so the split is from the right, and a lying tail is a malformed key.
func jobFromKey(key, minerID string) (string, error) {
	i := -1
	for k := len(key) - 2; k >= 0; k-- {
		if key[k] == '_' && key[k+1] == '_' {
			i = k
			break
		}
	}
	if i < 0 {
		return "", fmt.Errorf("key %s: expected the form `<jobId>__<minerId>`", pyRepr(key, 40))
	}
	jobID, tail := key[:i], key[i+2:]
	if jobID == "" {
		return "", fmt.Errorf("key %s: empty jobId", pyRepr(key, 40))
	}
	if tail != minerID {
		return "", fmt.Errorf("key %s: tail %s does not match the announced miner_id %s", pyRepr(key, 40), pyRepr(tail, 0), pyRepr(minerID, 0))
	}
	return jobID, nil
}

// sortedKeys orders a counter map, so a rendered summary is stable across runs.
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// b64Strict decodes a header value the way the reference does: padding required, no tolerance.
func b64Strict(s string) ([]byte, error) {
	return base64.StdEncoding.Strict().DecodeString(s)
}

// restGet reads one path of the chain's REST gateway. A request thread must not hang on a dead
// gateway, so the client carries the registry timeout and follows nothing: a redirect would carry
// the query to a host nobody checked.
func restGet(client *http.Client, base, path string) func() ([]byte, error) {
	return func() ([]byte, error) {
		resp, err := client.Get(base + path)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("gateway answered %d", resp.StatusCode)
		}
		return io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	}
}

// restGetByID reads one path built with an identifier the gateway quoted, so a job id cannot
// escape its segment.
func restGetByID(client *http.Client, base, segment string) func(string) ([]byte, error) {
	return func(id string) ([]byte, error) {
		resp, err := client.Get(base + segment + url.PathEscape(id))
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("gateway answered %d", resp.StatusCode)
		}
		return io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	}
}

// wireRegistries builds the two registries and the two readers a signed write is attributed and
// priced against, against the chain's REST gateway. The page of the job list holds the last jobs
// in key order, which for the ids the client mints are the newest, the ones a deposit names; a job
// outside the page is resolved by id and held across refreshes.
func wireRegistries(base string) (MinerRegistry, JobRegistry, func(string) ([]byte, error), func(string) ([]byte, error)) {
	client := &http.Client{
		Timeout: registryTimeout * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	miners := minerRegistry{newRegistryCache(
		restGet(client, base, "/dendra/jobs/v1/miner?pagination.limit=1000"),
		timeNowSeconds, registryExpiry)}
	jobs := newJobRegistry(
		restGet(client, base, "/dendra/jobs/v1/job?pagination.limit=1000&pagination.reverse=true"),
		timeNowSeconds, registryExpiry,
		restGetByID(client, base, "/dendra/jobs/v1/job/"))
	jobDocReader := restGetByID(client, base, "/dendra/jobs/v1/job/")
	committeeReader := restGetByID(client, base, "/dendra/jobs/v1/assigned_committee/")
	return miners, jobs, jobDocReader, committeeReader
}

// pyRepr renders a string the way the reference renders one inside a refusal detail: quoted, and
// cut to n characters of the quoted form when n is positive.
func pyRepr(s string, n int) string {
	if n > 0 && len(s) > n {
		r := []rune(s)
		if len(r) > n {
			s = string(r[:n])
		}
	}
	return "'" + s + "'"
}
