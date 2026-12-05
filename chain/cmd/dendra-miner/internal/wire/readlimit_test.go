package wire_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/capacity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/cardattest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/kit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

func TestClientReadLimits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
		read  func(string) (bool, string)
	}{
		{"hardware", 65536, func(url string) (bool, string) {
			code, why := hwsend.Post(url, nil, nil)
			return code == 200, why
		}},
		{"hardware-get", 65536, func(url string) (bool, string) {
			code, text, _ := hwsend.Get(url, time.Second)
			if code == 0 {
				return false, text
			}
			return code == 200, ""
		}},
		{"card-get", 4096, func(url string) (bool, string) {
			code, text := cardattest.Get(url, time.Second)
			if code == 0 {
				return false, text
			}
			return code == 200, ""
		}},
		{"card", 4096, func(url string) (bool, string) {
			code, text, ok := cardattest.Post(url, nil, nil, time.Second)
			if ok {
				return code == 200, ""
			}
			return false, text
		}},
		{"capacity", 4096, func(url string) (bool, string) {
			code, why, _ := capacity.Post(nil)(url, nil, nil)
			return code == 200, why
		}},
		{"network-info", 65536, func(url string) (bool, string) {
			body, err := kit.Fetch(url)
			if err != nil {
				return body != "", err.Error()
			}
			return body != "", ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, extra := range []int{0, 1} {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.(http.Flusher).Flush() // Chunked, without a size hint.
					fmt.Fprint(w, "{}"+strings.Repeat(" ", tc.limit-2+extra))
				}))
				ok, why := tc.read(srv.URL)
				srv.Close()
				if extra == 0 && !ok {
					t.Fatalf("exact limit refused: %s", why)
				}
				if extra == 1 && (ok || !strings.Contains(why, wire.ErrBodyBound.Error())) {
					t.Fatalf("%d bytes: success=%t, reason=%q", tc.limit+1, ok, why)
				}
			}
		})
	}
}
