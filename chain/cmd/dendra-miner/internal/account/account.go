// Package account asks the project's account service to open this machine's account on the chain (R273 e, R276).
//
// A new key has no account: the chain refuses every transaction of a signer it does not know, even one exempt from
// fees (the audit of the genesis, finding B1). The service sends 1 udndr to an address
// the chain does not know yet, at most 50 a day (UTC) for the whole network and 2 per client, and the account then
// exists. The kit asks for the machine's own key only: the key that signs the registration and the work. The wallet
// that is paid becomes an account with its first pay.
//
// The service's contract (the account service, behind the https front of the mainnet host): POST <url> with the body
// {"address":"dendra1..."}; 200 and {"txhash":"...","amount_udndr":1} once the account exists (the answer can take
// up to 150 s), or one of four errors, {"error":"already_exists"} with 409, "daily_cap" with 429, "bad_address" with
// 400, "unavailable" with 503. Each answer has its own message and its own next step (State).
package account

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The states of one request.
const (
	Opened      = "opened"         // the service sent the transfer: the account exists once it lands
	Exists      = "already_exists" // the chain already knows this address
	DailyCap    = "daily_cap"      // the service opened its accounts of the day: ask again after 00:00 UTC
	BadAddress  = "bad_address"    // the service refused the address: nothing to retry
	Unavailable = "unavailable"    // the service is down or out of funds: ask again later
	Unread      = "unread"         // no answer the contract names: ask again later
)

// Timeout bounds one request: the service answers once its transfer is in a block, up to 150 s.
const Timeout = 160 * time.Second

// RetryLater is the pause after an unavailable service or an answer that was not read.
const RetryLater = 10 * time.Minute

// maxBody bounds the answer read.
const maxBody = 4 << 10

var txHash = regexp.MustCompile(`^[0-9A-Fa-f]{64}$`)

// Result is one answer: its state, the transaction hash when the service sent one, the time the next request is due
// (zero when none is), and the line the log prints.
type Result struct {
	State   string
	TxHash  string
	RetryAt time.Time
	Line    string
}

// NextUTCDay is the first second of the UTC day after now: when the daily cap of the service starts again.
func NextUTCDay(now time.Time) time.Time {
	u := now.UTC()
	return time.Date(u.Year(), u.Month(), u.Day()+1, 0, 0, 0, 0, time.UTC)
}

// Client asks one service. URL is the network file's account_url; HTTP is nil for the default client.
type Client struct {
	URL  string
	HTTP *http.Client
	Now  func() time.Time
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Configured says whether the network names a service.
func (c *Client) Configured() bool { return c != nil && c.URL != "" }

// Open asks the service to open addr's account. Every way out is a Result with its line; nothing panics and nothing
// is retried here: the caller holds the next attempt until RetryAt.
func (c *Client) Open(ctx context.Context, addr string) Result {
	now := c.now()
	later := func(state, line string) Result {
		return Result{State: state, RetryAt: now.Add(RetryLater), Line: line}
	}
	if err := wire.CheckTransport(c.URL); err != nil {
		return Result{State: BadAddress, Line: "the account service address is refused: " + err.Error()}
	}
	body, _ := json.Marshal(map[string]string{"address": addr})
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(body))
	if err != nil {
		return Result{State: BadAddress, Line: "the account service address is not a URL: " + err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	hc := c.HTTP
	if hc == nil {
		hc = wire.NetworkClient(Timeout, nil)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return later(Unread, fmt.Sprintf("the account service could not be reached (%s): this machine asks again in %d minutes", oneLine(err), int(RetryLater.Minutes())))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		return later(Unread, fmt.Sprintf("the answer of the account service was not read (HTTP %d): this machine asks again in %d minutes", resp.StatusCode, int(RetryLater.Minutes())))
	}
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&doc) != nil || doc == nil {
		return later(Unread, fmt.Sprintf("the account service answered HTTP %d without the JSON its contract names: this machine asks again in %d minutes", resp.StatusCode, int(RetryLater.Minutes())))
	}
	if resp.StatusCode == http.StatusOK {
		h, _ := doc["txhash"].(string)
		if !txHash.MatchString(h) {
			return later(Unread, fmt.Sprintf("the account service answered without a transaction hash: this machine asks again in %d minutes", int(RetryLater.Minutes())))
		}
		return Result{State: Opened, TxHash: strings.ToUpper(h), Line: "the account service opened this machine's account (transaction " + strings.ToUpper(h) + ")"}
	}
	code, _ := doc["error"].(string)
	want := map[string]int{Exists: http.StatusConflict, DailyCap: http.StatusTooManyRequests, BadAddress: http.StatusBadRequest, Unavailable: http.StatusServiceUnavailable}
	if st, ok := want[code]; !ok || st != resp.StatusCode {
		return later(Unread, fmt.Sprintf("the account service answered HTTP %d with an error its contract does not name: this machine asks again in %d minutes", resp.StatusCode, int(RetryLater.Minutes())))
	}
	switch code {
	case Exists:
		return Result{State: Exists, Line: "the chain already knows this machine's account"}
	case DailyCap:
		at := NextUTCDay(now)
		left := at.Sub(now).Round(time.Minute)
		return Result{State: DailyCap, RetryAt: at, Line: fmt.Sprintf("the account service has opened all its accounts for today (a daily limit for the whole network): this machine asks again at 00:00 UTC, in %dh%02dm, with nothing to do on your side", int(left.Hours()), int(left.Minutes())%60)}
	case BadAddress:
		return Result{State: BadAddress, Line: "the account service refused this machine's address " + addr + ": no account is opened for it, and the miner does not register"}
	default:
		return later(Unavailable, fmt.Sprintf("the account service is unavailable for now: this machine asks again in %d minutes", int(RetryLater.Minutes())))
	}
}

func oneLine(err error) string {
	var u interface{ Unwrap() error }
	if errors.As(err, &u) && u.Unwrap() != nil {
		err = u.Unwrap()
	}
	s := strings.ReplaceAll(err.Error(), "\n", " ")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
