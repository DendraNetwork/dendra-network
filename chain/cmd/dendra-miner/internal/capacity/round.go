package capacity

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Deps is what a round reaches outside this process (capacity_sender.py::Deps).
type Deps struct {
	// Registry runs `dendrad query jobs get-miner <id> --output json [--node <node>]`.
	Registry func(id, node string) Answer
	// Selftest runs the self-test with one of its flags (--judge-role, --judge-memory).
	Selftest func(flag string) Answer
	// Address is the address of the signing key, or an error.
	Address func(key string) (string, error)
	// Sign returns the signature headers of body (capacity_sign.py::signed_headers).
	Sign func(body []byte, key, ident, node string) (map[string]string, error)
	// Post sends the report: the HTTP code (0 when nothing answered), why, and the registry's answer.
	Post func(url string, body []byte, headers map[string]string) (int, string, string)
	Kit  func() *uint64
	Now  func() time.Time
}

// Result is the outcome of one round, the fields capacity_sender.py::one_round writes.
type Result map[string]any

// Outcome is the round's outcome word.
func (r Result) Outcome() string { s, _ := r["outcome"].(string); return s }

var slotPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

// OneRound is capacity_sender.py::one_round. Nothing is posted unless the inventory is readable, the key
// resolves, the chain records this identity with that key as its operator, and the body is signed: never an
// unsigned report.
func OneRound(asked, keydir string, env map[string]string, d Deps) Result {
	ident := Identity(keydir, asked)
	out := Result{"identity": ident, "at": d.Now().Unix()}
	done := func(outcome, why string, more ...any) Result {
		for i := 0; i+1 < len(more); i += 2 {
			out[more[i].(string)] = more[i+1]
		}
		out["outcome"], out["why"] = outcome, why
		return out
	}
	url, why := RegistryURL(env)
	if url == "" {
		return done(NoURL, why)
	}
	out["url"] = url
	inv, why := ReadInventory(filepath.Join(keydir, InventoryName))
	if inv == nil {
		return done(NoInventory, why)
	}
	slot := strings.TrimSpace(env["DENDRA_SLOT"])
	if slot == "" {
		slot = "0"
	}
	if !slotPattern.MatchString(slot) {
		return done(BadSlot, fmt.Sprintf("DENDRA_SLOT=%s is not a slot number: host_share cannot be declared", pyRepr(slot)))
	}
	key := ident
	address, err := d.Address(key)
	reason := "it has no address"
	if err != nil {
		address, reason = "", clip(err.Error(), 160)
	}
	if address == "" {
		return done(NoKey, fmt.Sprintf("the signing key %s does not resolve in this container's keyring (%s): nothing is signed, so nothing is sent", key, reason))
	}
	node := plain(env["DENDRA_NODE"])
	reg, why := Registration(ident, address, d.Registry(ident, node))
	if reg != Registered {
		return done(reg, why)
	}
	role, roleWhy := JudgeRole(d.Selftest("--judge-role"))
	mode, abstentions := JudgeMemory(d.Selftest("--judge-memory"))
	kit := d.Kit()
	body := BuildBody(inv, ident, slot, role, mode, abstentions, kit)
	var kitValue any
	if kit != nil {
		kitValue = *kit
	}
	out["judge_role"], out["judge_role_why"], out["judge_mode"], out["kit_version"], out["slot"] = role, roleWhy, mode, kitValue, slot
	headers, err := d.Sign(body, key, ident, node)
	if err != nil {
		return done(Unsigned, fmt.Sprintf("signing returned nothing (%s): nothing is sent", clip(err.Error(), 160)))
	}
	if len(headers) == 0 {
		return done(Unsigned, "signing returned nothing: nothing is sent")
	}
	code, pwhy, answer := d.Post(url, body, headers)
	if code == 200 {
		return done(Sent, fmt.Sprintf("signed report of %s accepted by %s", ident, url), "http_code", 200, "proven", ProvenOf(answer))
	}
	if code == 0 {
		return done(Unreachable, fmt.Sprintf("%s did not answer (%s)", url, pwhy))
	}
	if code == http.StatusNotFound {
		return done(Refused, "the network's capacity registry is unavailable (HTTP 404)", "http_code", code)
	}
	return done(Refused, fmt.Sprintf("%s refused the report (HTTP %d)", url, code), "http_code", code)
}

// pyRepr is Python's repr() of a plain string.
func pyRepr(s string) string {
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		return `"` + s + `"`
	}
	return "'" + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), "'", `\'`) + "'"
}

// ProvenOf is capacity_sender.py::proven_of: the registry's own word on whether it proved the signature.
func ProvenOf(answer string) any {
	d, err := wire.Parse([]byte(answer))
	if err != nil {
		return nil
	}
	if v, isBool := d["proven"].(bool); isBool {
		return v
	}
	return nil
}

// Post is capacity_sender.py::_post_default: a POST that never follows a redirect (the registry's answer is
// read as it is), bounded by PostTimeout, the answer read up to 4096 bytes. tlsConfig nil uses the system roots.
func Post(tlsConfig *tls.Config) func(string, []byte, map[string]string) (int, string, string) {
	return func(url string, body []byte, headers map[string]string) (int, string, string) {
		req, err := http.NewRequest("POST", url, bytes.NewReader(body))
		if err != nil {
			return 0, clip(err.Error(), 200), ""
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		// The registry is a network address: held to the transport rule before it is dialled (G76).
		var base http.RoundTripper
		if tlsConfig != nil {
			base = &http.Transport{TLSClientConfig: tlsConfig}
		}
		client := wire.NetworkClient(PostTimeout, base)
		r, err := client.Do(req)
		if err != nil {
			return 0, clip(err.Error(), 200), ""
		}
		defer r.Body.Close()
		if r.StatusCode != 200 {
			return r.StatusCode, "", ""
		}
		b, err := wire.ReadBounded(r.Body, 4096)
		if err != nil {
			return 0, clip(err.Error(), 200), ""
		}
		return 200, "", strings.ToValidUTF8(string(b), string(utf8.RuneError))
	}
}

// LineOf formats the log line of one round.
func LineOf(r Result, next time.Duration) string {
	pay := strings.ToUpper(PayNote[:1]) + PayNote[1:]
	if r["http_code"] == http.StatusNotFound {
		return fmt.Sprintf("Capacity report paused: %s. %s.", r["why"], pay)
	}
	nxt := fmt.Sprintf("next round in %d min", max(1, int(math.RoundToEven(next.Seconds()/60))))
	if r.Outcome() == Sent {
		return fmt.Sprintf("sent: %s (kit %s, judge role %s); %s", r["why"], pyValue(r["kit_version"]), pyValue(r["judge_role"]), nxt)
	}
	return fmt.Sprintf("not sent (%s): %s. %s; %s", r.Outcome(), r["why"], pay, nxt)
}

func pyValue(v any) string {
	if v == nil {
		return "None"
	}
	return fmt.Sprint(v)
}

// WriteStatus is capacity_sender.py::write_status: the round, when the last report was sent and what the
// registry said of it, and the next round. The file is replaced whole.
func WriteStatus(path string, r Result, sentAt any, nextAt int64, proven any) error {
	doc := map[string]any{}
	for k, v := range r {
		doc[k] = v
	}
	doc["sent_at"], doc["next_at"], doc["pay_note"], doc["proven"] = sentAt, nextAt, PayNote, proven
	b, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return wire.PrivateWrite(path, b)
}

// Sender is capacity_sender.py::run_forever: a round after FirstDelay, then after Period once sent, or after
// RetryDelay of the rounds in a row that sent nothing. Round makes one round and says how long to wait.
type Sender struct {
	Asked, Keydir, Status string
	Env                   map[string]string
	Deps                  Deps
	Log                   func(string)
	failures              int
	sentAt, proven        any
	registryUnavailable   bool
}

// First is the wait before the first round.
func (s *Sender) First() time.Duration { return FirstDelay }

// Round makes one round, writes the status file and the line, and returns the result and the next wait.
func (s *Sender) Round() (Result, time.Duration) {
	var res Result
	func() {
		defer func() {
			if p := recover(); p != nil {
				res = Result{"identity": s.Asked, "at": s.Deps.Now().Unix(), "outcome": Error, "why": clip(fmt.Sprintf("the round raised %v", p), 200)}
			}
		}()
		res = OneRound(s.Asked, s.Keydir, s.Env, s.Deps)
	}()
	var delay time.Duration
	if res.Outcome() == Sent {
		s.failures, s.sentAt, s.proven, delay = 0, res["at"], res["proven"], Period
	} else {
		s.failures++
		delay = RetryDelay(s.failures)
	}
	if s.Status != "" {
		if err := WriteStatus(s.Status, res, s.sentAt, s.Deps.Now().Unix()+int64(delay.Seconds()), s.proven); err != nil && s.Log != nil {
			s.Log(fmt.Sprintf("the status file %s could not be written (%s): check C8 will not see this round", s.Status, "write refused"))
		}
	}
	unavailable := res.Outcome() == NoURL || res["http_code"] == http.StatusNotFound
	if s.Log != nil && (!unavailable || !s.registryUnavailable) {
		s.Log(LineOf(res, delay))
	}
	s.registryUnavailable = unavailable
	return res, delay
}
