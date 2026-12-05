package mesh

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cometbft/cometbft/crypto"
	"github.com/cometbft/cometbft/crypto/ed25519"
	"github.com/cometbft/cometbft/p2p"
	bolt "go.etcd.io/bbolt"
)

type witness struct {
	verify    func(context.Context, crypto.PrivKey, string, string, string) string
	chain     string
	key       ed25519.PrivKey
	db        *bolt.DB
	mu        sync.Mutex
	active    map[string]bool
	last      map[string]time.Time
	access    map[string]bool
	sources   map[string][]time.Time
	reports   map[string]Observation
	directory map[string]Entry
}

func newWitness(chain string, key ed25519.PrivKey, db *bolt.DB) *witness {
	return &witness{
		verify: callback, chain: chain, key: key, db: db,
		active: make(map[string]bool), access: make(map[string]bool),
		sources: make(map[string][]time.Time), last: make(map[string]time.Time),
		reports: make(map[string]Observation), directory: make(map[string]Entry),
	}
}

// NewWitness serves direct TLS connections. A reverse proxy hides the address that authorizes the callback.
func NewWitness(chain string, key ed25519.PrivKey, db *bolt.DB, accessIDs ...string) http.Handler {
	w := newWitness(chain, key, db)
	for _, id := range accessIDs {
		w.access[id] = true
	}
	return w
}

const reportsPerSource = 8
const cooldownCapacity = 4096

func sourceGroup(ip netip.Addr) string {
	ip = ip.Unmap()
	if ip.Is6() {
		return netip.PrefixFrom(ip, 64).Masked().String()
	}
	return ip.String()
}

func (w *witness) admit(source, id string, now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	ip, err := netip.ParseAddr(source)
	if err != nil {
		return false
	}
	source = sourceGroup(ip)
	var oldest string
	for k, at := range w.last {
		if now.Sub(at) > time.Minute {
			delete(w.last, k)
		} else if oldest == "" || at.Before(w.last[oldest]) {
			oldest = k
		}
	}
	for host, times := range w.sources {
		for len(times) > 0 && now.Sub(times[0]) >= time.Minute {
			times = times[1:]
		}
		if len(times) == 0 {
			delete(w.sources, host)
		} else {
			w.sources[host] = times
		}
	}
	if now.Sub(w.last[id]) < 45*time.Second || len(w.sources[source]) >= 16 {
		return false
	}
	if _, exists := w.last[id]; !exists && len(w.last) >= cooldownCapacity {
		delete(w.last, oldest)
	}
	// Rate windows also have a bound when identities move between sources.
	if _, exists := w.sources[source]; !exists && len(w.sources) >= cooldownCapacity {
		var first string
		for host, times := range w.sources {
			if first == "" || times[len(times)-1].Before(w.sources[first][len(w.sources[first])-1]) {
				first = host
			}
		}
		delete(w.sources, first)
	}
	w.last[id] = now
	w.sources[source] = append(w.sources[source], now)
	return true
}

// Each source group may hold one of the sixteen callback slots.
func (w *witness) reserve(group string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.active[group] || len(w.active) >= 16 {
		return false
	}
	w.active[group] = true
	return true
}

func (w *witness) release(group string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.active, group)
}

func (w *witness) ServeHTTP(out http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" || r.URL.RawQuery != "" {
		http.Error(out, "expected POST", http.StatusMethodNotAllowed)
		return
	}
	var req request
	if json.NewDecoder(http.MaxBytesReader(out, r.Body, 32<<10)).Decode(&req) != nil || len(req.Key) != ed25519.PubKeySize {
		http.Error(out, "invalid observation", 400)
		return
	}
	o := req.Observation
	now := time.Now()
	pub := ed25519.PubKey(req.Key)
	if o.Chain != w.chain || o.ID != string(p2p.PubKeyToID(pub)) || len(o.Nonce) != 32 || len(o.Address) > 270 || o.At < now.Unix()-45 || o.At > now.Unix()+15 || len(o.Peers) > MaxPeers || !pub.VerifySignature(message("observation", o), req.Signature) {
		http.Error(out, "invalid observation", 400)
		return
	}
	for id := range o.Peers {
		if !validID(id) || id == o.ID {
			http.Error(out, "invalid peer", 400)
			return
		}
	}
	src, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || !PublicIP(src.Addr()) {
		http.Error(out, "public source required", http.StatusForbidden)
		return
	}
	if local, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr); ok && local.AddrPort().Addr().Unmap() == src.Addr().Unmap() {
		http.Error(out, "an independent witness is required", http.StatusForbidden)
		return
	}
	if !w.admit(src.Addr().Unmap().String(), o.ID, now) {
		http.Error(out, "retry later", http.StatusTooManyRequests)
		return
	}
	group := sourceGroup(src.Addr())
	if !w.reserve(group) {
		http.Error(out, "busy", http.StatusTooManyRequests)
		return
	}
	defer w.release(group)
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	target, err := callbackTarget(ctx, r.RemoteAddr, o.Address)
	state := "address not confirmed"
	if err == nil {
		state = w.verify(ctx, w.key, target, o.ID, w.chain)
	}
	p, err := w.record(o, state, target, now.Unix())
	if err != nil {
		http.Error(out, "measurement store unavailable", http.StatusServiceUnavailable)
		return
	}
	out.Header().Set("Content-Type", "application/json")
	out.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(out).Encode(signReply(w.key, p))
}

func (w *witness) record(o Observation, state, target string, now int64) (Reply, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	// A failed recheck withdraws the previous entry for the same node.
	delete(w.reports, o.ID)
	delete(w.directory, o.ID)
	var oldest, oldestFromSource string
	fromSource := 0
	endpoint, parseErr := netip.ParseAddrPort(target)
	if state == Verified && parseErr != nil {
		return Reply{}, fmt.Errorf("invalid verified endpoint")
	}
	group := sourceGroup(endpoint.Addr())
	for id, entry := range w.directory {
		if entry.Expires <= now {
			delete(w.reports, id)
			delete(w.directory, id)
			continue
		}
		if olderEntry(w.directory, id, oldest) {
			oldest = id
		}
		addr := netip.MustParseAddrPort(entry.Address)
		if sourceGroup(addr.Addr()) == group {
			fromSource++
			if olderEntry(w.directory, id, oldestFromSource) {
				oldestFromSource = id
			}
		}
	}
	if state == Verified {
		evict := ""
		if fromSource >= reportsPerSource {
			evict = oldestFromSource
		} else if len(w.directory) >= MaxPeers {
			evict = oldest
		}
		if evict != "" {
			delete(w.directory, evict)
			delete(w.reports, evict)
		}
		w.reports[o.ID] = o
		w.directory[o.ID] = Entry{o.ID, target, now + lifetime}
	}
	p := Reply{Request: o, State: state, Issued: now, Expires: now + lifetime, Version: 1}
	for _, e := range w.directory {
		if e.Expires > now {
			p.Directory = append(p.Directory, e)
		}
	}
	sort.Slice(p.Directory, func(i, j int) bool { return p.Directory[i].ID < p.Directory[j].ID })
	if w.db != nil {
		edges := confirmedEdges(w.reports, now)
		row, _ := json.Marshal(struct {
			Observation                          Observation
			State                                string
			ConfirmedEdges, Reporting, Reachable int
		}{o, state, edges, len(w.reports), len(p.Directory)})
		expected := 0
		err := w.db.Update(func(tx *bolt.Tx) error {
			b, err := tx.CreateBucketIfNotExists([]byte("mesh-v1"))
			if err != nil {
				return err
			}
			known, err := tx.CreateBucketIfNotExists([]byte("observed-ids"))
			if err != nil {
				return err
			}
			expected, err = updateObserved(known, o.ID, state == Verified, now)
			if err != nil {
				return err
			}

			// Prune detailed reports after one day. Limit catch-up work per request after a long outage.
			cutoff := []byte(fmt.Sprintf("%020d/", now-86400))
			cursor := b.Cursor()
			for removed := 0; removed < 512; removed++ {
				k, _ := cursor.First()
				if k == nil || bytes.Compare(k, cutoff) >= 0 {
					break
				}
				if err = cursor.Delete(); err != nil {
					return err
				}
			}
			if state != Verified {
				return nil
			}
			return b.Put([]byte(fmt.Sprintf("%020d/%s", now, o.ID)), row)
		})
		if err != nil {
			return Reply{}, err
		}
		totals := map[string]int64{"checked_at": now, "expected": int64(expected), "reporting": int64(len(w.reports)), "reachable": int64(len(p.Directory)), "edges": int64(edges), "isolated": 0, "with_peers": 0}
		if len(w.access) > 0 {
			totals["lateral"] = 0
			totals["access_edges"] = 0
			totals["missing_access"] = 0
			for id := range w.access {
				if _, ok := w.directory[id]; !ok {
					totals["missing_access"]++
				}
			}
		}
		for id, r := range w.reports {
			if len(r.Peers) == 0 {
				totals["isolated"]++
			} else {
				totals["with_peers"]++
			}
			if len(w.access) == 0 {
				continue
			}
			for peer, direction := range r.Peers {
				reverse, ok := w.reports[peer].Peers[id]
				if id < peer && ok && reverse != direction {
					if w.access[id] || w.access[peer] {
						totals["access_edges"]++
					} else {
						totals["lateral"]++
					}
				}
			}
		}
		if err = writeState(w.db.Path()+".summary.json", totals); err != nil {
			return Reply{}, err
		}
	}
	return p, nil
}
func olderEntry(entries map[string]Entry, id, previous string) bool {
	return previous == "" || entries[id].Expires < entries[previous].Expires || (entries[id].Expires == entries[previous].Expires && id < previous)
}

// Legacy one-byte values have no observation time and cannot establish recent membership.
func updateObserved(b *bolt.Bucket, id string, verified bool, now int64) (int, error) {
	if verified {
		if err := b.Put([]byte(id), binary.BigEndian.AppendUint64(nil, uint64(now))); err != nil {
			return 0, err
		}
	}
	type seen struct {
		id string
		at int64
	}
	var recent []seen
	c := b.Cursor()
	for k, v := c.First(); k != nil; {
		if len(v) != 8 || int64(binary.BigEndian.Uint64(v)) <= now-86400 {
			if err := c.Delete(); err != nil {
				return 0, err
			}
			k, v = c.Seek(k)
			continue
		}
		recent = append(recent, seen{string(k), int64(binary.BigEndian.Uint64(v))})
		k, v = c.Next()
	}
	if len(recent) > MaxPeers {
		sort.SliceStable(recent, func(i, j int) bool { return recent[i].at < recent[j].at })
		for _, old := range recent[:len(recent)-MaxPeers] {
			if err := b.Delete([]byte(old.id)); err != nil {
				return 0, err
			}
		}
		return MaxPeers, nil
	}
	return len(recent), nil
}

func Endpoint(value string) (string, ed25519.PubKey, error) {
	uri, hexKey, ok := strings.Cut(value, "#")
	key, err := decodeWitnessKey(hexKey)
	if !ok || err != nil || !strings.HasPrefix(uri, "https://") {
		return "", nil, fmt.Errorf("invalid witness endpoint")
	}
	return uri, key, nil
}
