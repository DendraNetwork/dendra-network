//go:build linux

package minerapp

import (
	"bytes"
	"context"
	"math"
	"strconv"
	"time"

	"cosmossdk.io/collections"
	jobs "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	"google.golang.org/protobuf/encoding/protowire"
)

var heldCodec = collections.TripleKeyCodec(collections.StringKey, collections.Int64Key, collections.Uint64Key)

// Releases reads the current held-pay index, separate from a historical
// block lookup. A prefix scan walks the latest tree even at a pinned height.
func Releases(status []byte) map[string]any {
	read, id := nodeFor(status, 3*time.Second)
	return read.releases(id)
}

func (read nodeReader) releases(id string) map[string]any {
	h, _ := chainTip(read("/status"))
	if h == "" || word(id) == "" {
		return nil
	}
	prefix := jobs.UnbondingHeldKey.Bytes()
	key, err := collections.EncodeKeyWithPrefix(prefix, heldCodec, collections.TriplePrefix[string, int64, uint64](id))
	if err != nil {
		return nil
	}
	pairs := read.query(h, "/store/jobs/subspace", key)
	if len(pairs) == 0 || value(read("/abci_info"), "response", "last_block_height") != h {
		return nil
	}
	var sum uint64
	due := int64(math.MaxInt64)
	seen := map[uint64]bool{}
	for len(pairs) > 0 {
		// kv.Pairs repeats a length-delimited Pair with the full key in field one.
		if pairs[0] != 10 || len(seen) >= 64 {
			return nil
		}
		pair, n := protowire.ConsumeBytes(pairs[1:])
		if n < 0 || len(pair) == 0 || pair[0] != 10 {
			return nil
		}
		pairs = pairs[n+1:]
		full, n := protowire.ConsumeBytes(pair[1:])
		if n < 0 || !bytes.HasPrefix(full, key) {
			return nil
		}
		if tail := pair[n+1:]; len(tail) > 0 && !bytes.Equal(tail, []byte{18, 0}) {
			return nil
		}
		used, k, err := heldCodec.Decode(full[len(prefix):])
		if err != nil || used != len(full)-len(prefix) || k.K1() != id || seen[k.K3()] {
			return nil
		}
		seen[k.K3()] = true
		entryKey, err := collections.EncodeKeyWithPrefix(jobs.UnbondingQueueKey.Bytes(), collections.Uint64Key, k.K3())
		var e jobs.UnbondingEntry
		if err != nil || e.Unmarshal(read.query(h, "/store/jobs/key", entryKey)) != nil || !e.Held || e.MinerId != id || e.Seq != k.K3() || e.CompletionTime != k.K2() || e.CompletionTime <= 0 || e.CompletionTime > 253402300799 || e.Amount == 0 || e.Amount > math.MaxUint64-sum || account(e.Recipient) == "" {
			return nil
		}
		sum += e.Amount
		due = min(due, e.CompletionTime)
	}
	return map[string]any{"id": id, "amount": strconv.FormatUint(sum, 10), "due": strconv.FormatInt(due, 10)}
}

func (i *installation) waiting(ctx context.Context, t target, b map[string]any) (string, string) {
	id := word(value(b, "identity", "id"))
	if id == "" || t.State != "running" {
		return "", ""
	}
	doc := i.doc(ctx, t.CID, minerBin, "app-releases")
	at, err := strconv.ParseInt(value(doc, "due"), 10, 64)
	n, e := strconv.ParseUint(value(doc, "amount"), 10, 64)
	if value(doc, "id") != id || err != nil || at <= 0 || at > 253402300799 || e != nil || n == 0 {
		return "", ""
	}
	return amount(value(doc, "amount")), time.Unix(at, 0).UTC().Format("2006-01-02 15:04:05 UTC")
}
