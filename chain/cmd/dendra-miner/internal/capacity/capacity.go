// Package capacity sends this identity's signed capacity report from the miner: the hardware inventory the
// host checked, the readings made here (judge role and memory, kit number, slot), signed by the identity's key
// once the chain records it as its own operator, and posted to the public registry over https only.
//
// It is the port of services/capacity_sender.py and capacity_sign.py::signed_headers. Each rule names
// the Python function that decides it.
package capacity

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// The names and periods of capacity_sender.py.
const (
	InventoryName     = "capacity-inventory.json"
	StatusFileEnv     = "DENDRA_CAPACITY_STATUS_FILE"
	StatusFileDefault = "/tmp/dendra-capacity-status.json"
	Period            = 3600 * time.Second
	FirstDelay        = 60 * time.Second
	RetryFirst        = 300 * time.Second
	RetryMax          = 3600 * time.Second
	PostTimeout       = 15 * time.Second
	QueryTimeout      = 30 * time.Second
	// Kind is the relay kind a report is signed under (capacity_sign.py::CAPACITY_KIND).
	Kind = "capacity"
	// PayNote is the phrase every message about the report carries (capacity_sender.py::PAY_NOTE).
	PayNote = "the capacity report is informational and does not affect mainnet pay"
)

// Outcomes of one round (capacity_sender.py).
const (
	Sent        = "sent"
	Registered  = "registered"
	Absent      = "absent"
	Other       = "other"
	Unread      = "unread"
	NoURL       = "no-url"
	NoInventory = "no-inventory"
	BadSlot     = "bad-slot"
	NoKey       = "no-key"
	Unsigned    = "unsigned"
	Refused     = "refused"
	Unreachable = "unreachable"
	Error       = "error"
)

// Added are the fields this sender writes, in the order it appends them; an inventory that carries one is
// rewritten (capacity_sender.py::`ADDED`).
var Added = []string{"miner_ids", "host_share", "judge_role", "judge_mode", "judge_memory_abstentions", "kit_version"}

// ExitOf is capacity_sender.py::EXIT_OF: 0 sent, 2 not registered or registered for another operator, 3
// registration not read, 1 anything else.
func ExitOf(outcome string) int {
	switch outcome {
	case Sent:
		return 0
	case Absent, Other:
		return 2
	case Unread:
		return 3
	}
	return 1
}

// RetryDelay is capacity_sender.py::retry_delay: RetryFirst, doubled per round that sent nothing, at most RetryMax.
func RetryDelay(failures int) time.Duration {
	n := max(1, failures)
	d := RetryFirst << uint(min(n-1, 16))
	return min(RetryMax, d)
}

var localNames = map[string]bool{"host.docker.internal": true, "localhost": true, "0.0.0.0": true, "::1": true, "[::1]": true}

// HostOf is capacity_sender.py::host_of (publish-capacity.sh::_host_of).
func HostOf(url string) string {
	s := regexp.MustCompile(`^[a-z]+://`).ReplaceAllString(url, "")
	s = regexp.MustCompile(`:[0-9]+$`).ReplaceAllString(s, "")
	if i := strings.Index(s, "/"); i >= 0 {
		s = s[:i]
	}
	return s
}

// IsLocalHost is capacity_sender.py::is_local_host: a loopback or private address, or a name without a dot.
func IsLocalHost(host string) bool {
	if localNames[host] || strings.HasPrefix(host, "127.") || strings.HasPrefix(host, "10.") || strings.HasPrefix(host, "192.168.") {
		return true
	}
	for n := 16; n < 32; n++ {
		if strings.HasPrefix(host, fmt.Sprintf("172.%d.", n)) {
			return true
		}
	}
	return !strings.ContainsAny(host, ".:")
}

// plain strips every space and double quote (capacity_sender.py::_plain).
func plain(v string) string {
	return regexp.MustCompile(`[\s"]`).ReplaceAllString(v, "")
}

// RegistryURL is capacity_sender.py::registry_url: DENDRA_CAPACITY_URL, or one derived from DENDRA_NODE's
// host; "" and the reason when neither gives a public https one.
func RegistryURL(env map[string]string) (string, string) {
	url := plain(env["DENDRA_CAPACITY_URL"])
	node := plain(env["DENDRA_NODE"])
	if url == "" && node != "" {
		host := HostOf(node)
		if host == "" {
			return "", "DENDRA_NODE is present but carries no host"
		}
		if IsLocalHost(host) {
			return "", fmt.Sprintf("DENDRA_NODE points at a local node (%s), which cannot be the public capacity registry; set capacity_url in the signed network file", host)
		}
		url = "https://" + host + "/capacity"
	}
	if url == "" {
		return "", "no capacity registry address: no capacity_url or public node is configured"
	}
	if IsLocalHost(HostOf(url)) {
		return "", fmt.Sprintf("the capacity registry URL points at a local host (%s), which nothing outside this machine reaches", url)
	}
	if !strings.HasPrefix(strings.ToLower(url), "https://") {
		return "", fmt.Sprintf("the capacity registry URL is not https (%s): a signed report sent unencrypted can be captured and posted again; set an HTTPS capacity_url in the signed network file", url)
	}
	return url, ""
}

// Field is one top-level field of the inventory, its value kept as compact JSON.
type Field struct {
	Key   string
	Value json.RawMessage
}

// Inventory is the probe's flat JSON object, its fields in their order (a later duplicate replaces the value
// in place, as a Python dict does).
type Inventory struct{ Fields []Field }

// Get is the value of key, or nil.
func (inv *Inventory) Get(key string) json.RawMessage {
	for _, f := range inv.Fields {
		if f.Key == key {
			return f.Value
		}
	}
	return nil
}

func parseInventory(b []byte) (*Inventory, bool, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, false, err
	}
	if d, isDelim := tok.(json.Delim); !isDelim || d != '{' {
		var whole any
		if err := json.Unmarshal(b, &whole); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}
	inv := &Inventory{}
	at := map[string]int{}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, false, err
		}
		key, _ := kt.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, false, err
		}
		var c bytes.Buffer
		if err := json.Compact(&c, raw); err != nil {
			return nil, false, err
		}
		if i, seen := at[key]; seen {
			inv.Fields[i].Value = c.Bytes()
			continue
		}
		at[key] = len(inv.Fields)
		inv.Fields = append(inv.Fields, Field{key, c.Bytes()})
	}
	if _, err := dec.Token(); err != nil {
		return nil, false, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false, errors.New("trailing data")
	}
	return inv, true, nil
}

var integer = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)

// ReadInventory is capacity_sender.py::read_inventory: an inventory without a whole gpu_count or a node_id is
// refused, never read as zero cards.
func ReadInventory(path string) (*Inventory, string) {
	hint := "re-run " + hostcmd.Reinstall("--yes") + " to regenerate it"
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, fmt.Sprintf("no hardware inventory at %s; %s", path, hint)
	}
	if err != nil {
		return nil, fmt.Sprintf("the hardware inventory %s is unreadable (%s); %s", path, "OSError", hint)
	}
	if !utf8.Valid(b) {
		return nil, fmt.Sprintf("the hardware inventory %s is not JSON; %s", path, hint)
	}
	inv, isObject, err := parseInventory(b)
	if err != nil {
		return nil, fmt.Sprintf("the hardware inventory %s is not JSON; %s", path, hint)
	}
	if !isObject {
		return nil, fmt.Sprintf("the hardware inventory %s is not a JSON object; %s", path, hint)
	}
	gc := string(inv.Get("gpu_count"))
	unknown := gc == `"?"` && string(inv.Get("source")) == `"go_hardware_probe"`
	if !unknown && (!integer.MatchString(gc) || (strings.HasPrefix(gc, "-") && gc != "-0")) {
		return nil, fmt.Sprintf("the hardware inventory %s carries no readable gpu_count; %s", path, hint)
	}
	var nid any
	if raw := inv.Get("node_id"); raw != nil {
		_ = json.Unmarshal(raw, &nid)
	}
	if s, isText := nid.(string); !isText || strings.TrimSpace(s) == "" {
		return nil, fmt.Sprintf("the hardware inventory %s carries no node_id; %s", path, hint)
	}
	return inv, ""
}

// legacyIdentity is the pre-rename name of the resolved identity file (modea/keyring.py::RESOLVED_IDENTITY_BEFORE_2026_10_10).
const legacyIdentity = "\x69\x64\x65\x6e\x74\x69\x74\x65\x2d\x72\x65\x73\x6f\x6c\x75\x65"

// Identity is capacity_sender.py::identity: the dm1 identity the daemon resolved, else the name asked for.
func Identity(keydir, asked string) string {
	path := filepath.Join(keydir, "resolved-identity")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		if _, err := os.Stat(filepath.Join(keydir, legacyIdentity)); err == nil {
			path = filepath.Join(keydir, legacyIdentity)
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return asked
	}
	v := strings.Join(strings.Fields(string(b)), "")
	if strings.HasPrefix(v, "dm1") {
		return v
	}
	return asked
}

// OneLine is capacity_sender.py::one_line: the text after prefix on the one line that starts with it, false
// when no line or several do; one trailing carriage return is the only byte removed.
func OneLine(text, prefix string) (string, bool) {
	var hits []string
	for _, ln := range strings.Split(text, "\n") {
		if strings.HasPrefix(ln, prefix) {
			hits = append(hits, ln[len(prefix):])
		}
	}
	if len(hits) != 1 {
		return "", false
	}
	return strings.TrimSuffix(hits[0], "\r"), true
}

var controls = regexp.MustCompile("[\x00-\x1f\x7f]")

func whyLine(text, prefix string) string {
	for _, ln := range strings.Split(text, "\n") {
		if strings.HasPrefix(ln, prefix) {
			return clip(controls.ReplaceAllString(ln[len(prefix):], ""), 240)
		}
	}
	return ""
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}

// Answer is one command's run: its streams, its exit code, and whether it ran to one.
type Answer struct {
	Out, Err string
	Code     int
	Ran      bool
	Failure  string
}

// JudgeRole is capacity_sender.py::judge_role over the self-test's answer: anything but exactly one line with
// one of the three words is unknown, never off.
func JudgeRole(a Answer) (string, string) {
	if !a.Ran {
		return "unknown", fmt.Sprintf("the self-test could not be run (%s)", a.Failure)
	}
	if a.Code != 0 {
		return "unknown", "the self-test failed"
	}
	w, _ := OneLine(a.Out, "DENDRA_JUDGE_ROLE ")
	why := whyLine(a.Out, "DENDRA_JUDGE_ROLE_WHY ")
	if why == "" {
		why = "the self-test gave no readable answer"
	}
	if w != "active" && w != "mute" && w != "off" {
		w = "unknown"
	}
	return w, why
}

var digitsOnly = regexp.MustCompile(`^[0-9]+$`)

// JudgeMemory is capacity_sender.py::judge_memory: the mode, and the abstention count only when it is a
// whole number (an absent count is not a zero).
func JudgeMemory(a Answer) (string, *json.Number) {
	if !a.Ran || a.Code != 0 {
		return "unknown", nil
	}
	mode, _ := OneLine(a.Out, "DENDRA_JUDGE_MODE ")
	if mode != "resident" && mode != "on-demand" && mode != "none" {
		mode = "unknown"
	}
	ab, ok := OneLine(a.Out, "DENDRA_JUDGE_MEMORY_ABSTENTIONS ")
	if !ok || !digitsOnly.MatchString(ab) {
		return mode, nil
	}
	n := json.Number(strings.TrimLeft(ab, "0"))
	if n == "" {
		n = "0"
	}
	return mode, &n
}

var notFound = regexp.MustCompile(`rpc error: code = NotFound\b`)

// Registration is capacity_sender.py::registration (publish-capacity.sh's REG_PY): registered only when the
// chain's record names this key's address as its operator.
func Registration(mid, address string, a Answer) (string, string) {
	if !a.Ran {
		return Unread, fmt.Sprintf("dendrad could not be run here (%s)", a.Failure)
	}
	if a.Code != 0 {
		if a.Code == 1 && notFound.MatchString(a.Err) {
			return Absent, fmt.Sprintf("the chain records no miner %s yet", mid)
		}
		return Unread, "the miner registry query failed"
	}
	var d any
	dec := json.NewDecoder(strings.NewReader(a.Out))
	dec.UseNumber()
	if dec.Decode(&d) != nil || dec.More() {
		d = nil
	}
	doc, isObject := d.(map[string]any)
	if !isObject {
		head := a.Err
		if head == "" {
			head = a.Out
		}
		if head == "" {
			head = "no answer"
		}
		return Unread, "the miner registry gave no record: " + clip(strings.TrimSpace(head), 160)
	}
	m, isRecord := doc["miner"].(map[string]any)
	if !isRecord {
		return Unread, "the answer is not a miner record"
	}
	operator := ""
	switch v := m["operator"].(type) {
	case nil:
	case string:
		operator = v
	case bool:
		if v {
			operator = "True"
		}
	default:
		operator = fmt.Sprint(v)
	}
	if address == "" {
		return Unread, "the signing key has no address"
	}
	if operator == address {
		return Registered, fmt.Sprintf("%s is registered, operated by this key (%s)", mid, address)
	}
	shown := operator
	if shown == "" {
		shown = "(none)"
	}
	return Other, fmt.Sprintf("%s is registered for the operator %s, while this key is %s", mid, shown, address)
}

// BuildBody is capacity_sender.py::build_body: the exact bytes signed and sent, the inventory then the fields
// read here, compact and ASCII only.
func BuildBody(inv *Inventory, ident, slot, role, mode string, abstentions *json.Number, kit *uint64) []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	first := true
	put := func(key string, raw []byte) {
		if !first {
			b.WriteByte(',')
		}
		first = false
		b.WriteString(Quote(key))
		b.WriteByte(':')
		b.Write(ASCII(raw))
	}
	added := map[string]bool{}
	for _, k := range Added {
		added[k] = true
	}
	for _, f := range inv.Fields {
		if !added[f.Key] {
			put(f.Key, f.Value)
		}
	}
	put("miner_ids", []byte("["+Quote(ident)+"]"))
	if slot != "0" {
		put("host_share", []byte(`"secondary"`))
	}
	put("judge_role", []byte(Quote(role)))
	put("judge_mode", []byte(Quote(mode)))
	if abstentions != nil {
		put("judge_memory_abstentions", []byte(abstentions.String()))
	}
	if kit != nil {
		put("kit_version", []byte(fmt.Sprint(*kit)))
	}
	b.WriteByte('}')
	return b.Bytes()
}

// Quote is Python's json.dumps of a string, ensure_ascii: every character outside space to tilde is
// escaped, `DEL` (U+007F) included.
func Quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			b.WriteString(escapeRune(r))
		}
	}
	b.WriteByte('"')
	return b.String()
}

func escapeRune(r rune) string {
	switch {
	case r < 0x20:
		return fmt.Sprintf("%cu%04x", 92, r)
	case r < 0x7f:
		return string(r)
	case r < 0x10000:
		return fmt.Sprintf("%cu%04x", 92, r)
	}
	r -= 0x10000
	return fmt.Sprintf("%cu%04x%cu%04x", 92, 0xd800+(r>>10), 92, 0xdc00+(r&0x3ff))
}

// ASCII escapes every character from `DEL` (0x7f) on of a compact JSON text; the JSON syntax itself is
// ASCII without `DEL`, so only string contents change, to the escapes Python's ensure_ascii writes.
func ASCII(raw []byte) []byte {
	if utf8.Valid(raw) {
		ascii := true
		for _, c := range raw {
			if c >= 0x7f {
				ascii = false
				break
			}
		}
		if ascii {
			return raw
		}
	}
	var b bytes.Buffer
	for _, r := range string(raw) {
		if r < 0x7f {
			b.WriteRune(r)
			continue
		}
		b.WriteString(escapeRune(r))
	}
	return b.Bytes()
}
