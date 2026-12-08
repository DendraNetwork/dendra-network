package workloadbudget

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestAuditSocketClientUsesUnix(t *testing.T) {
	const socket = "/proof-rpc/rpc.sock"
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	client := auditSocketClient(socket, func(_ context.Context, network, addr string) (net.Conn, error) {
		if network != "unix" || addr != socket {
			return nil, fmt.Errorf("dialed %s at %s", network, addr)
		}
		local, peer := net.Pipe()
		go func() {
			defer peer.Close()
			req, err := http.ReadRequest(bufio.NewReader(peer))
			if err != nil || req.Method != http.MethodGet || req.URL.RequestURI() != "/block_results?height=50" {
				t.Error("did not read the requested block results on the Unix transport")
				return
			}
			const body = `{"result":{"height":"50"}}`
			_, _ = fmt.Fprintf(peer, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
		}()
		return local, nil
	})
	defer client.CloseIdleConnections()
	var body json.RawMessage
	if err := GetAt(ctx, client, "http://localhost", "/block_results?height=50", 0, &body); err != nil ||
		string(body) != `{"result":{"height":"50"}}` {
		t.Fatalf("private block results: %s, %v", body, err)
	}
}

func TestAuditRefundAfterIndexedSettlement(t *testing.T) {
	at := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, job, height, amount string
		dayOffset                 int
		want                      int64
	}{
		{"partial", "job", "50", "80", 0, 80},
		{"unavailable_private_socket", "job", "50", "80", 0, 0},
		{"clawback", "job", "50", "80", 0, 80},
		{"previous_day", "job", "50", "80", -1, 80},
		{"unrelated", "other", "50", "80", 0, 0},
		{"future", "job", "61", "80", 0, 0},
		{"beyond_escrow", "job", "50", "101", 0, 0},
		{"missing_amount", "job", "50", "", 0, 0},
		{"zero_amount", "job", "50", "0", 0, 0},
		{"negative_amount", "job", "50", "-1", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var o Receipt
			if err := json.Unmarshal([]byte(`{"height":"40","code":0,"txhash":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA","tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgOpenJob","creator":"owner","job_id":"job","fee":"100"}]}}}`), &o); err != nil {
				t.Fatal(err)
			}
			o.Time = at.AddDate(0, 0, tc.dayOffset)
			h := History{Head: 60, Time: at, Total: 110, Today: 110, Network: "fixture"}
			if err := h.recordOpening(o, "owner", 105); err != nil {
				t.Fatal(err)
			}
			delete(h.Openings, "job") // The signer's successful settlement removed the active opening.
			event := "audit_retention_unwound"
			if tc.name == "clawback" {
				event = "audit_clawback"
			}
			get := func(_ context.Context, path string, _ int64, out any) error {
				switch {
				case strings.HasPrefix(path, "/block_search?"):
					if !strings.Contains(path, event) {
						return json.Unmarshal([]byte(`{"result":{"total_count":"0","blocks":[]}}`), out)
					}
					return json.Unmarshal([]byte(fmt.Sprintf(`{"result":{"total_count":"1","blocks":[{"block":{"header":{"height":%q,"chain_id":"fixture"}}}]}}`, tc.height)), out)
				case path == "/block_results?height=50":
					return json.Unmarshal([]byte(fmt.Sprintf(`{"result":{"height":"50","finalize_block_events":[{"type":%q,"attributes":[{"key":"job_id","value":%q},{"key":"refunded","value":%q}]}]}}`, event, tc.job, tc.amount)), out)
				default:
					t.Fatalf("unexpected refund read %s", path)
					return nil
				}
			}
			if tc.name == "unavailable_private_socket" {
				t.Setenv("DENDRA_WORKLOAD_AUDIT_SOCKET", filepath.Join(t.TempDir(), "missing.sock"))
			}
			proofs := AuditRefunds{}
			for i := range 3 {
				rpc := ReadJSON(get)
				if i == 2 {
					rpc = nil
					raw, _ := json.Marshal(proofs)
					proofs = AuditRefunds{}
					if err := json.Unmarshal(raw, &proofs); err != nil {
						t.Fatal(err)
					}
				}
				reader := AuditRefundReader{}
				if err := reader.Inspect(t.Context(), rpc, &h, Refunds{}, proofs); err != nil {
					t.Fatal(err)
				}
				today := tc.want
				if tc.dayOffset < 0 {
					today = 0
				}
				if h.Refunded != tc.want || h.RefundedToday != today {
					t.Fatalf("pass %d: refund %d/%d, want %d/%d", i, h.Refunded, h.RefundedToday, tc.want, today)
				}
			}
		})
	}
}

func TestAuditRefundPagesSkipCreditedHeights(t *testing.T) {
	at := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	h := History{Head: 20, Time: at, Network: "fixture", Total: 300, Today: 300, allOpenings: map[string]Opening{}}
	for _, id := range []string{"credited", "early", "tail"} {
		h.allOpenings[id] = Opening{Hash: id, Height: 10, Day: at.Format(time.DateOnly), Fee: 100}
	}
	proofs := AuditRefunds{"credited": {Height: 11, Amount: 80}}
	reader := AuditRefundReader{}
	var pages, blocks []int
	partial := true
	get := func(_ context.Context, path string, _ int64, out any) error {
		u, err := url.Parse(path)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		switch u.Path {
		case "/block_search":
			if !strings.Contains(q.Get("query"), unwindEvent) {
				return json.Unmarshal([]byte(`{"result":{"total_count":"0","blocks":[]}}`), out)
			}
			page, err := strconv.Atoi(q.Get("page"))
			if err != nil || page < 1 || page > 2 {
				t.Fatalf("unexpected page in %s", path)
			}
			pages = append(pages, page)
			heights := []int{11, 12, 13, 14, 15}
			if page == 2 {
				heights = []int{16}
			}
			var rows []string
			for _, height := range heights {
				if !partial || height != 13 {
					rows = append(rows, fmt.Sprintf(`{"block":{"header":{"height":"%d","chain_id":"fixture"}}}`, height))
				}
			}
			return json.Unmarshal(fmt.Appendf(nil, `{"result":{"total_count":"6","blocks":[%s]}}`, strings.Join(rows, ",")), out)
		case "/block_results":
			height, err := strconv.Atoi(q.Get("height"))
			if err != nil {
				t.Fatal(err)
			}
			blocks = append(blocks, height)
			id := map[int]string{11: "credited", 13: "early", 16: "tail"}[height]
			return json.Unmarshal(fmt.Appendf(nil, `{"result":{"height":"%d","finalize_block_events":[{"type":%q,"attributes":[{"key":"job_id","value":%q},{"key":"refunded","value":"80"}]}]}}`, height, unwindEvent, id), out)
		default:
			t.Fatalf("unexpected refund read %s", path)
			return nil
		}
	}
	for i, tc := range []struct {
		page   int
		blocks []int
		refund int64
	}{
		{1, []int{12, 14, 15}, 80},
		{2, []int{16}, 160},
		{1, []int{12, 13, 14, 15}, 240},
		{2, nil, 240},
	} {
		if i == 2 {
			partial = false
			raw, err := json.Marshal(proofs)
			if err != nil {
				t.Fatal(err)
			}
			proofs = nil
			if err := json.Unmarshal(raw, &proofs); err != nil {
				t.Fatal(err)
			}
			reader = AuditRefundReader{}
		}
		h.Head++
		pages, blocks = nil, nil
		if err := reader.Inspect(t.Context(), get, &h, Refunds{}, proofs); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(pages, []int{tc.page}) || !slices.Equal(blocks, tc.blocks) || h.Refunded != tc.refund || h.RefundedToday != tc.refund {
			t.Fatalf("pass %d: pages %v, blocks %v, refund %d/%d, want page %d, blocks %v, refund %d", i, pages, blocks, h.Refunded, h.RefundedToday, tc.page, tc.blocks, tc.refund)
		}
	}
}
