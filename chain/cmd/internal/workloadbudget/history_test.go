package workloadbudget

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

type historyTransport func(*http.Request) (*http.Response, error)

func (f historyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestGetAtRetriesHTTP500Once(t *testing.T) {
	for _, tc := range []struct {
		name      string
		statuses  []int
		wantReads int
		wantError string
	}{
		{"recovers", []int{500, 200}, 2, ""},
		{"still_fails", []int{500, 500}, 2, "history query returned HTTP 500"},
		{"other_status", []int{503}, 1, "history query returned HTTP 503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads int
			client := &http.Client{Transport: historyTransport(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.Header.Get("x-cosmos-block-height") != "60" {
					t.Fatalf("unexpected request %s %s at %s", req.Method, req.URL, req.Header.Get("x-cosmos-block-height"))
				}
				index := reads
				reads++
				if index >= len(tc.statuses) {
					t.Fatalf("unexpected HTTP attempt %d", reads)
				}
				if index == 1 {
					if deadline, ok := req.Context().Deadline(); !ok || time.Until(deadline) > time.Second {
						t.Fatal("HTTP retry has no short deadline")
					}
				}
				out := httptest.NewRecorder()
				out.Header().Set("x-cosmos-block-height", "60")
				out.WriteHeader(tc.statuses[index])
				fmt.Fprint(out, `{"value":42}`)
				return out.Result(), nil
			})}
			var row struct{ Value int }
			err := GetAt(t.Context(), client, "http://chain.invalid", "/fixture", 60, &row)
			if tc.wantError == "" {
				if err != nil || row.Value != 42 {
					t.Fatalf("value %d, error %v", row.Value, err)
				}
			} else if err == nil || err.Error() != tc.wantError || row.Value != 0 {
				t.Fatalf("value %d, error %v, want %q", row.Value, err, tc.wantError)
			}
			if reads != tc.wantReads {
				t.Fatalf("read %d times, want %d", reads, tc.wantReads)
			}
		})
	}
}

func TestHistoryRetriesIncompletePageAtPinnedHeight(t *testing.T) {
	const day = "2026-12-07"
	for _, tc := range []struct {
		name        string
		badFrom     int
		total, rows int
		persistent  bool
		from        []int
		wantError   string
	}{
		{"delayed_index", 1, 51, 51, false, []int{1, 1, 60}, ""},
		{"short_page", 1, 52, 51, false, []int{1, 1, 60}, ""},
		{"wrong_total", 60, 2, 1, true, []int{1, 60, 60}, "incomplete indexed workload history"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var from []int
			var headReads, accountReads, badPageReads int
			get := func(_ context.Context, path string, height int64, out any) error {
				u, err := url.Parse(path)
				if err != nil {
					t.Fatal(err)
				}
				switch u.Path {
				case "/cosmos/base/tendermint/v1beta1/blocks/latest":
					headReads++
					return json.Unmarshal(fmt.Appendf(nil, `{"block":{"header":{"time":%q,"height":"%d","chain_id":"fixture"}}}`, day+"T00:01:00Z", 59+headReads), out)
				case "/cosmos/auth/v1beta1/account_info/owner":
					accountReads++
					if height != 60 {
						t.Fatalf("account read at %d", height)
					}
					return json.Unmarshal([]byte(`{"info":{"address":"owner","sequence":"52","pub_key":{"@type":"/cosmos.crypto.secp256k1.PubKey","key":"fixture-key"}}}`), out)
				case "/cosmos/tx/v1beta1/txs":
					q := u.Query()
					var low, high int
					if _, err := fmt.Sscanf(q.Get("query"), "coin_spent.spender='owner' AND tx.height >= %d AND tx.height <= %d", &low, &high); err != nil || high != 60 || height != 60 || q.Get("order_by") != "ORDER_BY_ASC" || q.Get("page") != "1" {
						t.Fatalf("unbound history query %s at %d", path, height)
					}
					from = append(from, low)
					// Receipts 0 to 51 are in blocks 9 to 60.
					total, first, count := 52, 0, 52
					switch low {
					case 1:
					case 60:
						total, first, count = 1, 51, 1
					default:
						t.Fatalf("unexpected search from block %d", low)
					}
					if low == tc.badFrom {
						badPageReads++
						if tc.persistent || badPageReads == 1 {
							total, count = tc.total, tc.rows
						}
					}
					var rows []string
					for i := first; i < first+count; i++ {
						rows = append(rows, fmt.Sprintf(`{"txhash":"%064X","height":"%d","timestamp":%q,"code":0,"events":[{"type":"coin_spent","attributes":[{"key":"spender","value":"owner"},{"key":"amount","value":"1udndr"}]}],"tx":{"auth_info":{"signer_infos":[{"sequence":"%d","public_key":{"@type":"/cosmos.crypto.secp256k1.PubKey","key":"fixture-key"}}]}}}`, i+1, i+9, day+"T00:01:00Z", i))
					}
					return json.Unmarshal(fmt.Appendf(nil, `{"total":"%d","tx_responses":[%s]}`, total, strings.Join(rows, ",")), out)
				default:
					t.Fatalf("unexpected history read %s", path)
					return nil
				}
			}
			got, err := new(Reader).Read(t.Context(), get, "owner", "fixture", day, "")
			if tc.wantError == "" {
				if err != nil || got.Head != 60 || got.Total != 52 || got.Today != 52 {
					t.Fatalf("head %d, total %d/%d, error %v", got.Head, got.Total, got.Today, err)
				}
			} else if err == nil || err.Error() != tc.wantError {
				t.Fatalf("error %v, want %q", err, tc.wantError)
			}
			if headReads != 1 || accountReads != 1 || !slices.Equal(from, tc.from) {
				t.Fatalf("read head %d times, account %d times, searches from %v", headReads, accountReads, from)
			}
		})
	}
}
