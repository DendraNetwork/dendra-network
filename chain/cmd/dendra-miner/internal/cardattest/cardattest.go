// Package cardattest requests a card statement using the reader's file. The signer never probes hardware.
package cardattest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

const (
	// URLEnv is the attestor's address: http(s), no credentials, no trailing slash (URLOf). Unset, empty or
	// malformed is no attestor, and the registration stays on min_stake.
	URLEnv = "DENDRA_CARD_ATTEST_URL"
	// KindPrefix is the signed kind of a request, the network appended: the attestor accepts no other.
	KindPrefix = "card-attest/"
	Route      = "/card-attest"
	// Period keeps the attestation current while the miner relies on the lower stake requirement.
	Period = 6 * time.Hour
	// ExpiryMargin is how long past the latest block a statement must still hold to count, in seconds: the
	// registration it allows lands a few blocks later.
	ExpiryMargin = 600

	healthTimeout = 10 * time.Second
	postTimeout   = 15 * time.Second
	maxAnswer     = 4096
	// maxConflicts is how many times a 409 is met with one block more before the request is left unread.
	maxConflicts = 3
	blockPolls   = 30
	blockPoll    = 2 * time.Second
	fatePolls    = 24
	fatePoll     = 2 * time.Second
	healthMark   = "dendra-attestor"
	msgAttest    = "/dendra.jobs.v1.MsgAttestCards"
)

// The outcomes of Ask.
const (
	Attested     = "attested"
	NotAttested  = "not-attested"
	Unread       = "unread"
	Unconfigured = "unconfigured"
)

// Result is one request's outcome, with the expiry of the statement read on the chain when it is Attested. Why never
// names the attestor's address, a fingerprint or the body.
type Result struct {
	Outcome, Why string
	ExpiresAt    int64
}

type Head struct {
	Height     uint64
	Time       int64
	CatchingUp bool
}

type Deps struct {
	// Get reads the health marker: the code (0 when nothing answered) and the answer, bounded.
	Get func(url string, timeout time.Duration) (code int, text string)
	// Post sends the request and follows no redirect: the code and the answer, bounded; answered false when
	// nothing answered.
	Post func(url string, body []byte, headers map[string]string, timeout time.Duration) (code int, text string, answered bool)
	// Head reads the node's latest block; ok false when it is not read.
	Head func() (Head, bool)
	// Sign returns the signature headers of body at height, by the Creator's key.
	Sign func(body []byte, height uint64) (map[string]string, error)
	Body func() []byte
	// Tx reads a transaction by its hash; found false when the node does not show it (yet) or did not answer.
	Tx    func(hash string) (doc wire.Object, found bool)
	Sleep func(time.Duration)
}

// Client signs requests for one registered identity.
type Client struct {
	URL, Address string
	Deps         Deps

	mu     sync.Mutex
	signed uint64
}

// URLOf is the attestor's address in env, or "" when env names none or names something that is not an http(s) URL
// without credentials (the check of hwsend.ReportURLOf).
func URLOf(env map[string]string) string {
	v := strings.TrimRight(strings.TrimSpace(env[URLEnv]), "/")
	u, err := url.Parse(v)
	if v == "" || err != nil || u.Host == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return v
}

func (c *Client) Configured() bool { return c != nil && c.URL != "" }

// Attest checks whether the card statement has reached the chain.
func (c *Client) Attest() bool { return c.Ask().Outcome == Attested }

func unread(format string, a ...any) Result {
	return Result{Outcome: Unread, Why: fmt.Sprintf(format, a...)}
}

// Ask makes one request and reads its fate.
func (c *Client) Ask() Result {
	if !c.Configured() {
		return Result{Outcome: Unconfigured, Why: "no card attestor is set: nothing is asked"}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	code, text := c.Deps.Get(c.URL+"/health", healthTimeout)
	if code == 0 && text != "" {
		return unread("cannot read card attestor health: %s", text)
	}
	if !isHealth(code, text) {
		return unread("the card attestor does not answer its health marker: nothing is asked")
	}
	for try := 0; try <= maxConflicts; try++ {
		head, why := c.nextHead()
		if why != "" {
			return unread("%s", why)
		}
		body := c.Deps.Body()
		if len(body) == 0 {
			return unread("no hardware report to send: nothing is asked")
		}
		headers, err := c.Deps.Sign(body, head.Height)
		if err != nil || len(headers) == 0 {
			return unread("the request could not be signed: nothing is asked")
		}
		c.signed = head.Height
		code, text, answered := c.Deps.Post(c.URL+Route, body, headers, postTimeout)
		switch {
		case !answered && text != "":
			return unread("the card attestor response could not be read: %s", text)
		case !answered:
			return unread("the card attestor did not answer")
		case code == http.StatusConflict:
			continue // an older order, or a height outside its window: one block more
		case code != http.StatusOK:
			return unread("the card attestor answered HTTP %d", code)
		}
		status, hash, ok := answerOf(text)
		switch {
		case !ok:
			return unread("the card attestor's answer is none of its words")
		case status == "not attested":
			return Result{Outcome: NotAttested, Why: "the card attestor does not attest this identity's card"}
		}
		return c.fate(hash)
	}
	return unread("the card attestor answered 409 at %d new blocks", maxConflicts+1)
}

// nextHead reads a head above the last height a request was signed at, waiting for a block when there is none yet.
func (c *Client) nextHead() (Head, string) {
	for poll := 0; poll <= blockPolls; poll++ {
		if poll > 0 {
			c.Deps.Sleep(blockPoll)
		}
		h, ok := c.Deps.Head()
		switch {
		case !ok || h.Height == 0:
			return Head{}, "the node's latest block could not be read: nothing is asked"
		case h.CatchingUp:
			return Head{}, "the node is catching up: a request signed now would be refused"
		case h.Height > c.signed:
			return h, ""
		}
	}
	return Head{}, "no new block to sign a request at"
}

// fate reads the statement the attestor named on the chain, waiting for a sent one to land in a block.
func (c *Client) fate(hash string) Result {
	for poll := 0; poll < fatePolls; poll++ {
		if poll > 0 {
			c.Deps.Sleep(fatePoll)
		}
		tx, found := c.Deps.Tx(hash)
		if !found {
			continue
		}
		head, ok := c.Deps.Head()
		if !ok || head.Time <= 0 {
			return unread("the latest block could not be read: the statement is not taken")
		}
		expires, why := statementOf(tx, hash, c.Address, head.Time)
		if why != "" {
			return unread("%s", why)
		}
		return Result{Outcome: Attested, Why: "a statement of this identity's card is on the chain", ExpiresAt: expires}
	}
	return unread("the statement the card attestor named is not on the chain")
}

// statementOf accepts only a successful transaction recorded on chain.
func statementOf(tx wire.Object, hash, address string, now int64) (int64, string) {
	if !strings.EqualFold(wire.Text(tx["txhash"]), hash) {
		return 0, "the chain answered another transaction"
	}
	code, ok := wire.ZeroUint(tx, "code")
	if !ok || code != 0 {
		return 0, "the chain refused the statement"
	}
	if h, ok := wire.ZeroUint(tx, "height"); !ok || h == 0 {
		return 0, "the statement is in no block"
	}
	msgs, _ := wire.Obj(wire.Obj(tx["tx"])["body"])["messages"].([]any)
	var attestations []any
	n := 0
	for _, m := range msgs {
		if o := wire.Obj(m); o != nil && wire.Text(o["@type"]) == msgAttest {
			n++
			attestations, _ = o["attestations"].([]any)
		}
	}
	if n != 1 || len(attestations) == 0 {
		return 0, "the transaction is not one statement of cards"
	}
	var expires uint64
	mine := 0
	for _, a := range attestations {
		o := wire.Obj(a)
		if o == nil || !strings.EqualFold(wire.Text(o["address"]), address) {
			continue
		}
		mine++
		e, ok := wire.UintValue(o["expires_at"])
		if !ok {
			return 0, "the statement's expiry is not read"
		}
		expires = e
	}
	if mine != 1 {
		return 0, "the statement does not name this identity"
	}
	var recorded uint64
	counted := false
	events, _ := tx["events"].([]any)
	for _, e := range events {
		ev := wire.Obj(e)
		if ev == nil || wire.Text(ev["type"]) != "cards_attested" {
			continue
		}
		attrs, _ := ev["attributes"].([]any)
		for _, at := range attrs {
			kv := wire.Obj(at)
			if kv == nil || wire.Text(kv["key"]) != "recorded" {
				continue
			}
			v, ok := wire.UintValue(kv["value"])
			if !ok {
				return 0, "the statement's record is not read"
			}
			recorded += v
			counted = true
		}
	}
	if !counted || recorded != uint64(len(attestations)) {
		return 0, "the chain did not record every attestation of the statement"
	}
	if now < 0 || expires > 1<<62 || int64(expires) <= now+ExpiryMargin {
		return 0, "the statement ends too soon to count"
	}
	return int64(expires), ""
}

// isHealth says whether the answer is exactly {"service":"dendra-attestor","status":"ok"}.
func isHealth(code int, text string) bool {
	if code != http.StatusOK {
		return false
	}
	var doc map[string]any
	if json.Unmarshal([]byte(text), &doc) != nil || len(doc) != 2 {
		return false
	}
	return doc["service"] == healthMark && doc["status"] == "ok"
}

// answerOf reads a 200 answer: the status, and the transaction hash a statement names; ok false for anything that is
// not one of the attestor's words.
func answerOf(text string) (status, hash string, ok bool) {
	d, err := wire.Parse([]byte(text))
	if err != nil {
		return "", "", false
	}
	status, hash = wire.Text(d["status"]), wire.Text(d["txhash"])
	switch {
	case status == "not attested" && len(d) == 1:
		return status, "", true
	case (status == "attested" || status == "sent") && len(d) == 2 && wire.HashPattern.MatchString(hash):
		return status, hash, true
	}
	return "", "", false
}

// Get reads url with no redirect followed: the code (0 when nothing answered) and at most maxAnswer bytes of it.
func Get(rawURL string, timeout time.Duration) (int, string) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, ""
	}
	code, text, _ := do(req, timeout)
	return code, text
}

// Post sends body as JSON with headers, no redirect followed: the code and at most maxAnswer bytes of the answer.
func Post(rawURL string, body []byte, headers map[string]string, timeout time.Duration) (int, string, bool) {
	req, err := http.NewRequest(http.MethodPost, rawURL, bytes.NewReader(body))
	if err != nil {
		return 0, "", false
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return do(req, timeout)
}

// Validate the destination before dialing and return redirects without following them.
func do(req *http.Request, timeout time.Duration) (int, string, bool) {
	client := wire.NetworkClient(timeout, nil)
	r, err := client.Do(req)
	if err != nil {
		return 0, "", false
	}
	defer r.Body.Close()
	b, err := wire.ReadBounded(r.Body, maxAnswer)
	if err != nil {
		return 0, err.Error(), false
	}
	return r.StatusCode, string(b), true
}
