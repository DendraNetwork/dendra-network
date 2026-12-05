//go:build linux

package minerapp

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// HeldFee is a point query against the jobs store at the same height as GetJob.
// The key codec for a terminal collections.StringKey is the string's bytes.
func HeldFee(node, height, job string, prefix []byte) (uint64, error) {
	n, err := strconv.ParseInt(height, 10, 64)
	if err != nil || n <= 0 || !nameRE.MatchString(job) {
		return 0, errUnavailable
	}
	u, err := url.Parse(endpoint(node))
	if err != nil || u.Host == "" {
		return 0, errUnavailable
	}
	if u.Scheme == "tcp" {
		u.Scheme = "http"
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/abci_query"
	key := append([]byte(string(prefix)), job...)
	q := u.Query()
	q.Set("path", `"/store/jobs/key"`)
	q.Set("data", "0x"+hex.EncodeToString(key))
	q.Set("height", height)
	u.RawQuery = q.Encode()
	raw, status, err := wire.NetworkJSON("GET", u.String(), nil, nil, 4*time.Second, 8192)
	if err != nil {
		return 0, err
	}
	if status != 200 {
		return 0, errUnavailable
	}
	d := decode(raw)
	r, _ := item(d, "result", "response").(map[string]any)
	if value(r, "height") != height || (r["code"] != nil && value(r, "code") != "0") || value(r, "key") != base64.StdEncoding.EncodeToString(key) {
		return 0, errUnavailable
	}
	v, exists := r["value"]
	if !exists {
		return 0, errUnavailable
	}
	if v == nil {
		return 0, nil
	}
	b, e := base64.StdEncoding.DecodeString(value(r, "value"))
	if e != nil || len(b) != 8 {
		return 0, errUnavailable
	}
	return binary.BigEndian.Uint64(b), nil
}
func heldAmount(d map[string]any) string {
	if v, ok := d["amount"].(json.Number); ok {
		return amount(v.String())
	}
	return ""
}
