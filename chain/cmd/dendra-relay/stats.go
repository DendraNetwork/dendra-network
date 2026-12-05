package main

// Aggregate counters, the byte budget with its alarms, the /stats document and the /list cache.
//
// The access log is silent by design: a request path is an identifier. What replaces it is numbers
// only, counted in one place (the send of a response), so a new refusal code is counted without
// anyone thinking about it. The budget is a memory guard rail in bytes, never an eviction: only
// age evicts, since a reveal may still serve an open audit, and a deposit beyond the budget is
// refused instead of erasing it.
//
// The /list cache keeps the body and its validator of every suffix together with the store version
// they were built at, and serves them only while that version is current. A mutation of the keys
// that missed the bump would serve a stale queue, so every path that changes the keys bumps the
// version in the same critical section.

import (
	"crypto/sha256"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
)

// The kinds the relay holds. Three of them carry a per-job sealed artifact that exists in one
// copy: the request, the response and the reveal. The chain keeps only hashes of those, so
// replacing one destroys what an audit concludes on; they are write-once. pub and attest carry an
// identity, which rotates, and stay replaceable.
var storeKinds = []string{"pub", "req", "res", "reveal", "attest"}

func isWriteOnce(kind string) bool {
	return kind == "req" || kind == "res" || kind == "reveal"
}

// The kinds a signature may write on its own. Every other kind, and every unknown route, takes
// the token.
var signedKinds = map[string]bool{
	"pub": true, "res": true, "reveal": true, "attest": true, "req": true,
}

// The kinds whose key names its miner directly; the others name it after their last "__".
var keyIsTheMiner = map[string]bool{"pub": true, "attest": true, "admission": true}

// minerNamedByKey is the miner the key files this deposit under, or "" when the key names none.
// An empty answer is a refusal upstream, never a pass: a binding that cannot be read cannot be
// enforced, and reporting it as enforced would be the worst of the answers.
func minerNamedByKey(kind, key string) string {
	if keyIsTheMiner[kind] {
		return key
	}
	i := strings.LastIndex(key, "__")
	if i < 0 {
		return ""
	}
	return key[i+2:]
}

// counterSet is the aggregate counters of the responses. Only numbers live here. The insertion
// order is kept, so the /stats document renders the counters in the order they first appeared,
// the way the reference's mapping does.
type counterSet struct {
	mu    sync.Mutex
	m     map[string]int64
	order []string
}

func newCounterSet() *counterSet {
	return &counterSet{m: map[string]int64{"evictions_age": 0}, order: []string{"evictions_age"}}
}

func (c *counterSet) add(name string, n int64) {
	c.mu.Lock()
	if _, ok := c.m[name]; !ok {
		c.order = append(c.order, name)
	}
	c.m[name] += n
	c.mu.Unlock()
}

func (c *counterSet) get(name string) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[name]
}

// doc renders the counters in first-use order.
func (c *counterSet) doc() *orderedMap {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := newOrderedMap()
	for _, k := range c.order {
		d.set(k, c.m[k])
	}
	return d
}

// entry is one stored deposit: its body and its deposit time. Insertion order is the age order.
type entry struct {
	key  string
	data []byte
	ts   float64
}

// storeSet is the RAM half of the store: the hot cache, the disk being the truth. One ordered
// structure per kind, the byte totals per kind, and the kinds whose alarm is sounding.
type storeSet struct {
	mu      sync.Mutex
	kinds   map[string]*kindStore // keyed by kind
	used    map[string]int64
	alarmed map[string]bool
	version uint64 // bumped on every change of any key set, under the same lock
}

// kindStore keeps insertion order exactly: eviction walks from the oldest, and /list serves the
// keys in deposit order.
type kindStore struct {
	entries map[string]*entry
	order   []string // keys, oldest first; an index map keeps removal O(1)
	index   map[string]int
}

func newKindStore() *kindStore {
	return &kindStore{entries: map[string]*entry{}, index: map[string]int{}}
}

func (k *kindStore) get(key string) ([]byte, bool) {
	e, ok := k.entries[key]
	if !ok {
		return nil, false
	}
	return e.data, true
}

func (k *kindStore) len() int { return len(k.entries) }

func (k *kindStore) keys() []string {
	out := make([]string, len(k.order))
	copy(out, k.order)
	return out
}

// set inserts or replaces. A replacement moves to the end, so its age restarts: a rotated key
// costs what it adds and is never counted twice.
func (k *kindStore) set(key string, data []byte, ts float64) {
	if e, ok := k.entries[key]; ok {
		e.data = data
		e.ts = ts
		k.moveToEnd(key)
		return
	}
	k.entries[key] = &entry{key: key, data: data, ts: ts}
	k.order = append(k.order, key)
	k.index[key] = len(k.order) - 1
}

func (k *kindStore) moveToEnd(key string) {
	i, ok := k.index[key]
	if !ok {
		return
	}
	for j := i; j < len(k.order)-1; j++ {
		k.order[j] = k.order[j+1]
		k.index[k.order[j]] = j
	}
	k.order[len(k.order)-1] = key
	k.index[key] = len(k.order) - 1
}

func (k *kindStore) delete(key string) {
	if _, ok := k.entries[key]; !ok {
		return
	}
	delete(k.entries, key)
	i := k.index[key]
	delete(k.index, key)
	for j := i; j < len(k.order)-1; j++ {
		k.order[j] = k.order[j+1]
		k.index[k.order[j]] = j
	}
	k.order = k.order[:len(k.order)-1]
}

func newStoreSet() *storeSet {
	s := &storeSet{kinds: map[string]*kindStore{}, used: map[string]int64{}, alarmed: map[string]bool{}}
	for _, k := range storeKinds {
		s.kinds[k] = newKindStore()
		s.used[k] = 0
	}
	return s
}

// costOf is the bytes one entry is charged: its key, its body, and the fixed overhead that stands
// for the objects and the file holding it. Without that charge, ten thousand empty deposits would
// weigh nothing.
func costOf(key string, data []byte) int64 {
	return int64(len(key)) + int64(len(data)) + entryOverhead
}

// fill is the fraction of the budget used represents. A budget of zero is full: a broken budget
// must read as the careful answer, never as room.
func fill(used, budget int64) float64 {
	if budget > 0 {
		return float64(used) / float64(budget)
	}
	return 1.0
}

// bump marks the keys of the store as changed. The caller holds the store lock. A /list body is
// served only while the version it was built at is still current, so a missed bump serves a stale
// queue and a miner never sees its job.
func (s *storeSet) bump() {
	s.version++
}

// etag is the strong validator of the exact bytes served: a validator that matched different bytes
// would answer 304 over a changed queue, and a miner would never see the job that changed it.
func etag(body []byte) string {
	sum := sha256.Sum256(body)
	return "\"" + fmt.Sprintf("%x", sum[:])[:32] + "\""
}

// etagMatches answers whether an If-None-Match header names the validator. A weak prefix compares
// on the opaque tag. The star is not honoured: on a queue it would answer 304 to a changed slice.
func etagMatches(header, tag string) bool {
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		part = strings.TrimPrefix(part, "W/")
		if part == tag {
			return true
		}
	}
	return false
}

// listCacheSlot is one cached /list body: the store version it was built at, the bytes, the tag.
type listCacheSlot struct {
	version uint64
	body    []byte
	tag     string
}

// listCache is bounded in entries and in bytes: the suffix is chosen by the caller, so a stream of
// distinct suffixes must evict old slots, never grow the map.
type listCache struct {
	mu         sync.Mutex
	slots      map[string]listCacheSlot
	order      []string
	bytes      int
	maxEntries int
	maxBytes   int
	hits       int64
	builds     int64
}

func newListCache() *listCache {
	return &listCache{slots: map[string]listCacheSlot{}, maxEntries: 256, maxBytes: 8 << 20}
}

func (c *listCache) stats() (hits, builds, entries int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.builds, int64(len(c.slots))
}

func (c *listCache) touch(slot string) {
	for i, key := range c.order {
		if key == slot {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
	c.order = append(c.order, slot)
}

// answer returns the body and validator of /list for the suffix, from the cache while the store
// version is unchanged. The keys are copied in the same critical section that reads the version,
// so a mutation landing while the body serialises makes a miss, never a stale hit.
func (c *listCache) answer(s *storeSet, suffix string) ([]byte, string) {
	slot := suffix
	s.mu.Lock()
	version := s.version
	c.mu.Lock()
	if hit, ok := c.slots[slot]; ok && hit.version == version {
		c.hits++
		c.touch(slot)
		c.mu.Unlock()
		s.mu.Unlock()
		return hit.body, hit.tag
	}
	c.mu.Unlock()
	keys := make(map[string][]string, len(s.kinds))
	for kind, ks := range s.kinds {
		keys[kind] = []string{}
		for _, key := range ks.keys() {
			if suffix == "" || strings.HasSuffix(key, suffix) {
				keys[kind] = append(keys[kind], key)
			}
		}
	}
	s.mu.Unlock()
	c.mu.Lock()
	c.builds++
	c.mu.Unlock()

	body := marshalKeysDoc(keys)
	tag := etag(body)
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(body) > c.maxBytes {
		return body, tag
	}
	old, ok := c.slots[slot]
	if !ok || old.version < version {
		// Never replace a body built at a later version by one built at an earlier one.
		if ok {
			c.bytes -= len(old.body)
		}
		c.slots[slot] = listCacheSlot{version, body, tag}
		c.bytes += len(body)
		c.touch(slot)
		for len(c.slots) > c.maxEntries || c.bytes > c.maxBytes {
			oldest := c.order[0]
			c.order = c.order[1:]
			if gone, ok := c.slots[oldest]; ok {
				c.bytes -= len(gone.body)
				delete(c.slots, oldest)
			}
		}
	}
	return body, tag
}

// legacyEntryCap is the count that keeps the readers of the old field honest: they compute
// saturation as the fullest kind's entry count over this cap. Derived at each read from the
// snapshot the caller took under the store lock.
func legacyEntryCap(occupation map[string]int, used map[string]int64, budget int64) int64 {
	bound := budget / entryOverhead
	fmax := 0.0
	for _, u := range used {
		f := fill(u, budget)
		if f > fmax {
			fmax = f
		}
	}
	nmax := int64(0)
	for _, n := range occupation {
		if int64(n) > nmax {
			nmax = int64(n)
		}
	}
	if fmax <= 0 || nmax <= 0 {
		return bound
	}
	cap := int64(float64(nmax) / fmax)
	if cap < 1 {
		cap = 1
	}
	if cap > bound {
		cap = bound
	}
	return cap
}

// pyRound rounds like the reference rounds for /stats, to n decimals.
func pyRound(f float64, n int) float64 {
	v, err := strconv.ParseFloat(strconv.FormatFloat(f, 'f', n, 64), 64)
	if err != nil {
		return f
	}
	return v
}

// pyFloat renders a float the way the reference's JSON writer does: integral values keep a .0.
func pyFloat(f float64) string {
	if math.IsNaN(f) {
		return "NaN"
	}
	if math.IsInf(f, 1) {
		return "Infinity"
	}
	if math.IsInf(f, -1) {
		return "-Infinity"
	}
	if f == math.Trunc(f) && math.Abs(f) < 1e16 {
		return strconv.FormatFloat(f, 'f', 0, 64) + ".0"
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// jsonRaw is a value emitted into the document exactly as written.
type jsonRaw string

// jsonOrNull is a string or the null the reference emits for an absent one.
func jsonOrNull(s string) any {
	if s == "" {
		return jsonRaw("null")
	}
	return s
}

// orderedMap is a JSON object in the key order the document is read in. The reference builds its
// documents as ordered mappings; an equivalence bench that compares bytes needs the same order.
type orderedMap struct {
	keys []string
	vals map[string]any
}

func newOrderedMap() *orderedMap {
	return &orderedMap{vals: map[string]any{}}
}

func (m *orderedMap) set(key string, v any) {
	if _, ok := m.vals[key]; !ok {
		m.keys = append(m.keys, key)
	}
	m.vals[key] = v
}

func (m *orderedMap) marshal(buf *strings.Builder) {
	buf.WriteByte('{')
	for i, k := range m.keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, _ := marshalJSONString(k)
		buf.Write(kb)
		buf.WriteByte(':')
		marshalValue(buf, m.vals[k])
	}
	buf.WriteByte('}')
}

// marshalValue writes one value: objects in order, arrays, strings, numbers, booleans, raw.
func marshalValue(buf *strings.Builder, v any) {
	switch t := v.(type) {
	case *orderedMap:
		t.marshal(buf)
	case jsonRaw:
		buf.WriteString(string(t))
	case string:
		b, _ := marshalJSONString(t)
		buf.Write(b)
	case int:
		buf.WriteString(strconv.Itoa(t))
	case int64:
		buf.WriteString(strconv.FormatInt(t, 10))
	case uint64:
		buf.WriteString(strconv.FormatUint(t, 10))
	case float64:
		buf.WriteString(pyFloat(t))
	case bool:
		if t {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case []string:
		buf.WriteByte('[')
		for i, s := range t {
			if i > 0 {
				buf.WriteByte(',')
			}
			b, _ := marshalJSONString(s)
			buf.Write(b)
		}
		buf.WriteByte(']')
	case nil:
		buf.WriteString("null")
	default:
		buf.WriteString("null")
	}
}

// marshalJSONString quotes one string.
func marshalJSONString(s string) ([]byte, error) {
	var buf strings.Builder
	buf.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			buf.WriteString("\\\"")
		case '\\':
			buf.WriteString("\\\\")
		case '\n':
			buf.WriteString("\\n")
		case '\r':
			buf.WriteString("\\r")
		case '\t':
			buf.WriteString("\\t")
		default:
			if r < 0x20 {
				fmt.Fprintf(&buf, "\\u%04x", r)
			} else {
				buf.WriteRune(r)
			}
		}
	}
	buf.WriteByte('"')
	return []byte(buf.String()), nil
}

// marshalKeysDoc writes the /list document: every kind, in fixed order, each with its keys in
// deposit order.
func marshalKeysDoc(keys map[string][]string) []byte {
	var buf strings.Builder
	buf.WriteByte('{')
	for i, kind := range storeKinds {
		if i > 0 {
			buf.WriteString(", ")
		}
		name, _ := pythonJSON(kind)
		buf.Write(name)
		buf.WriteString(": [")
		for j, key := range keys[kind] {
			if j > 0 {
				buf.WriteString(", ")
			}
			encoded, _ := pythonJSON(key)
			buf.Write(encoded)
		}
		buf.WriteByte(']')
	}
	buf.WriteByte('}')
	return []byte(buf.String())
}

// statsDoc builds the /stats document. Nothing here ever carries a key: the kind names are fixed
// protocol categories, never identifiers.
func (s *relay) statsDoc() *orderedMap {
	s.store.mu.Lock()
	occupationMap := map[string]int{}
	occupation := newOrderedMap()
	for _, kind := range storeKinds {
		n := s.store.kinds[kind].len()
		occupationMap[kind] = n
		occupation.set(kind, n)
	}
	used := map[string]int64{}
	for k, v := range s.store.used {
		used[k] = v
	}
	s.store.mu.Unlock()

	prevUses := s.prevUses()
	hits, builds, cacheEntries := s.listCache.stats()
	signStats := s.signStatsSnapshot()
	regState := "NOT_CONFIGURED"
	if c, ok := s.registry.(interface{ state() RegState }); ok {
		regState = string(c.state())
	}
	jobsState := "NOT_CONFIGURED"
	if c, ok := s.jobs.(interface{ state() RegState }); ok {
		jobsState = string(c.state())
	}
	fillDoc := newOrderedMap()
	fmax := 0.0
	for _, kind := range storeKinds {
		f := pyRound(fill(used[kind], s.cfg.kindBudget), 4)
		fillDoc.set(kind, f)
		if f > fmax {
			fmax = f
		}
	}
	var alarm []string
	for _, kind := range storeKinds {
		if fill(used[kind], s.cfg.kindBudget) >= fillAlarm {
			alarm = append(alarm, kind)
		}
	}
	floorNow, _ := floorInForce(s.cfg.kit.floor, s.cfg.kit.deadlineTS, s.now())

	doc := newOrderedMap()
	doc.set("counters", s.counters.doc())
	doc.set("occupation", occupation)
	doc.set("legacy_entry_cap", legacyEntryCap(occupationMap, used, s.cfg.kindBudget))
	doc.set("entries_max_per_kind", s.cfg.kindBudget/entryOverhead)
	doc.set("budget_bytes_per_kind", s.cfg.kindBudget)
	doc.set("entry_overhead_bytes", int64(entryOverhead))
	bytesDoc := newOrderedMap()
	for _, kind := range storeKinds {
		bytesDoc.set(kind, used[kind])
	}
	doc.set("bytes", bytesDoc)
	doc.set("fill", fillDoc)
	doc.set("fill_max", fmax)
	doc.set("alarm_threshold", fillAlarm)
	doc.set("alarm", alarm)
	doc.set("retention_s", s.cfg.retention)
	doc.set("prev_token_uses", prevUses)

	sig := newOrderedMap()
	sig.set("mode", s.cfg.signMode)
	sig.set("signed_ok", signStats.signedOK)
	sig.set("signed_ko", signStats.signedKO)
	sig.set("unsigned", signStats.unsigned)
	sig.set("attributed", signStats.attributed)
	sig.set("unattributed", signStats.unattributed)
	sig.set("stale_kit", signStats.staleKit)
	sig.set("request_refused", signStats.requestRefused)
	sig.set("registry", jsonOrNull(regState))
	sig.set("jobs", jsonOrNull(jobsState))
	if s.cfg.requestPrice != 0 {
		sig.set("request_price_udndr", jsonRaw(s.cfg.requestPriceValue().String()))
	} else {
		sig.set("request_price_udndr", jsonRaw("null"))
	}
	s.mu.Lock()
	refusals := newOrderedMap()
	for _, key := range s.signRefusalOrder {
		refusals.set(key, s.signRefusals[key])
	}
	s.mu.Unlock()
	sig.set("refusals", refusals)
	doc.set("signature", sig)

	kit := newOrderedMap()
	if s.cfg.kit.floor != 0 {
		kit.set("kit_min", s.cfg.kit.floor)
	} else {
		kit.set("kit_min", jsonRaw("null"))
	}
	if s.cfg.kit.deadlineTS != 0 {
		kit.set("deadline_ts", s.cfg.kit.deadlineTS)
	} else {
		kit.set("deadline_ts", jsonRaw("null"))
	}
	kit.set("armed", floorNow != 0)
	doc.set("kit_floor", kit)

	lc := newOrderedMap()
	lc.set("hits", hits)
	lc.set("builds", builds)
	lc.set("entries", cacheEntries)
	doc.set("list_cache", lc)

	doc.set("rate_max", s.cfg.rateMax)
	doc.set("rate_window_s", s.cfg.rateWindow)
	doc.set("tracked_ips", s.trackedIPs())
	doc.set("uptime_s", pyRound(s.now()-s.t0, 1))
	return doc
}

// refusalsDoc renders the refusal table by its codes.
func refusalsDoc(m map[string]int64) *orderedMap {
	doc := newOrderedMap()
	for _, k := range sortedKeys(m) {
		doc.set(k, m[k])
	}
	return doc
}
