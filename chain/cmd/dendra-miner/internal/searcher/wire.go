package searcher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// The socket carries one request and one reply, each a JSON object on one line, then closes.
const (
	DoSearch = "search"
	DoStatus = "status"

	requestMax  = 16 << 10
	replyMax    = 64 << 10
	requestTime = 5 * time.Second

	enginesMax = 8
	offMax     = 32
	WordMax    = 200 // of an account or a job number
)

// Request asks for one search, or for the status, which takes no other field.
type Request struct {
	Do         string         `json:"do"`
	Query      string         `json:"query,omitempty"`
	Kind       websearch.Kind `json:"kind,omitempty"`
	Lang       string         `json:"lang,omitempty"`
	SourcesOff []string       `json:"sources_off,omitempty"` // open sources that the network file leaves out
	Engines    []Engine       `json:"engines,omitempty"`     // web engines that it allows; none: open sources only

	PayeeMiners int    `json:"payee_miners,omitempty"` // miners that the chain pays to the same account, 0 if that was not read
	Account     string `json:"account,omitempty"`      // who pays for the question
	Site        bool   `json:"site,omitempty"`         // that account is the public site's
	NoSite      bool   `json:"no_site,omitempty"`      // the network file names no account as the site's: nothing is kept for it
	Job         string `json:"job,omitempty"`
}

// Reply is what a search gave. Its fields go as they are in a websearch.Round.
type Reply struct {
	Outcome websearch.Outcome  `json:"outcome"`
	Reason  websearch.Reason   `json:"reason,omitempty"` // with "failed" only
	At      time.Time          `json:"at"`
	Web     websearch.WebState `json:"web,omitempty"`
	Asked   []websearch.Asked  `json:"asked,omitempty"`
	Results []websearch.Result `json:"results,omitempty"`
	Error   string             `json:"error,omitempty"` // the request was not one the searcher takes
}

// Status says how the search goes on this machine, without a word of any query.
type Status struct {
	At               time.Time      `json:"at"`
	Cards            int            `json:"cards"`
	Machines         int            `json:"machines"` // as the miner said, 0 if he said nothing
	Pod              bool           `json:"pod"`
	SearchesLastHour int            `json:"searches_last_hour"`
	WebSearchesToday int            `json:"web_searches_today"`
	Sources          []SourceStatus `json:"sources"`
	Engines          []EngineStatus `json:"engines,omitempty"`
	RecordLost       *time.Time     `json:"record_lost_rest_until,omitempty"` // the record could not be read: the engines rest until then
	Tool             string         `json:"tool"`                             // the search tool: one of ToolReady, ToolAbsent and the others
	ToolStopped      string         `json:"tool_stopped,omitempty"`           // the digest of a search tool that sent too much and is not used
	Error            string         `json:"error,omitempty"`
}

// ErrRefused is an answer of the searcher: it is there, and does not take this request.
var ErrRefused = errors.New("the searcher refused the request")

var (
	errNotRequest = errors.New("the request is not one JSON object with the fields that this searcher knows")
	errDo         = errors.New(`"do" must be "search" or "status"`)
	errStatus     = errors.New(`"status" takes no other field`)
	errField      = errors.New("a field of the request has a value that this searcher does not take: see searcher.Request")
)

func readRequest(from io.Reader) (Request, error) {
	var r Request
	d := json.NewDecoder(io.LimitReader(from, requestMax))
	d.DisallowUnknownFields()
	if d.Decode(&r) != nil {
		return r, errNotRequest
	}
	return r, r.check()
}

func (r Request) check() error {
	switch r.Do {
	case DoSearch:
	case DoStatus:
		if !reflect.DeepEqual(r, Request{Do: DoStatus}) {
			return errStatus
		}
		return nil
	default:
		return errDo
	}
	if !r.Kind.Valid() || !websearch.ValidLang(r.Lang) || len(r.SourcesOff) > offMax || len(r.Engines) > enginesMax || r.PayeeMiners < 0 ||
		len(r.Account) > WordMax || len(r.Job) > WordMax {
		return errField
	}
	for i, e := range r.Engines {
		if !engineName(e.Name) || e.Figure < 0 || slices.ContainsFunc(r.Engines[:i], func(o Engine) bool { return o.Name == e.Name }) {
			return errField
		}
	}
	return nil
}

// engineName accepts the names that can be a Via and an Asked of an envelope.
func engineName(name string) bool {
	return name != "" && len(name) <= websearch.MaxViaBytes && strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789-") == ""
}

func writeLine(to io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = to.Write(append(b, '\n'))
	return err
}

func exchange(ctx context.Context, socket string, r Request, into any) error {
	c, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return err
	}
	defer c.Close()
	defer context.AfterFunc(ctx, func() { c.Close() })()
	if err := writeLine(c, r); err != nil {
		return err
	}
	b, err := io.ReadAll(io.LimitReader(c, replyMax+1))
	if err != nil {
		return err
	}
	if len(b) > replyMax || json.Unmarshal(b, into) != nil {
		return errors.New("the searcher's answer cannot be read")
	}
	return nil
}

// Ask sends one search to the searcher of this machine. The caller sets the time it waits: 12 s are enough. An error other than
// ErrRefused means that the searcher is not there.
func Ask(ctx context.Context, socket string, r Request) (Reply, error) {
	var reply Reply
	r.Do = DoSearch
	err := exchange(ctx, socket, r, &reply)
	if err == nil && reply.Error != "" {
		err = fmt.Errorf("%w: %s", ErrRefused, reply.Error)
	}
	return reply, err
}

// AskStatus reads the status of the searcher of this machine.
func AskStatus(ctx context.Context, socket string) (Status, error) {
	var st Status
	err := exchange(ctx, socket, Request{Do: DoStatus}, &st)
	return st, err
}
