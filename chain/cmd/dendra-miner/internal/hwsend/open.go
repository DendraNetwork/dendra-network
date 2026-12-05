package hwsend

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/kit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// maxAnswer is how much of an answer is read (hw_sender.py::_open, r.read(65536)).
const maxAnswer = 65536

// do is hw_sender.py::_open: the code, the answer of a 2xx, the milliseconds; err when nothing answered.
// The registry is a network address: its client (wire.NetworkClient) holds the request to the transport rule
// before it is dialled (G76), and returns a redirect as its answer, never followed (hw_sender.py::_NoRedirect):
// a GET replayed elsewhere could read as the registry's marker, a POST would carry the signed headers to another host.
func do(req *http.Request, timeout time.Duration) (int, string, int, error) {
	t0 := time.Now()
	client := wire.NetworkClient(timeout, nil)
	r, err := client.Do(req)
	if err != nil {
		return 0, "", 0, err
	}
	defer r.Body.Close()
	if r.StatusCode < 200 || r.StatusCode > 299 {
		return r.StatusCode, "", int(time.Since(t0).Milliseconds()), nil
	}
	b, err := wire.ReadBounded(r.Body, maxAnswer)
	if err != nil {
		return 0, "", 0, err
	}
	return r.StatusCode, decodeReplace(b), int(time.Since(t0).Milliseconds()), nil
}

// Get is hw_sender.py::_get_default.
func Get(rawURL string, timeout time.Duration) (int, string, int) {
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		return 0, "", 0
	}
	code, text, ms, err := do(req, timeout)
	if errors.Is(err, wire.ErrBodyBound) {
		return 0, err.Error(), 0
	}
	if err != nil {
		return 0, "", 0
	}
	return code, text, ms
}

// Post is hw_sender.py::_post_default: the report as JSON, bounded by PostTimeout. It carries the signed
// headers and nothing else: no relay token (DENDRA_RELAY_TOKEN) travels with a hardware report.
func Post(rawURL string, body []byte, headers map[string]string) (int, string) {
	req, err := http.NewRequest("POST", rawURL, bytes.NewReader(body))
	if err != nil {
		return 0, clip(err.Error(), 200)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	code, _, _, err := do(req, PostTimeout)
	if err != nil {
		return 0, clip(err.Error(), 200)
	}
	return code, ""
}

// BenchTarget says whether raw may stand in for the registry (the hwsend verb's --registry-to, for the
// equivalence bench): plain http to 127.0.0.1 itself, on a numbered port, nothing else in the authority.
// Copied from internal/capacity/bench.go::BenchTarget, as the two senders share no code.
func BenchTarget(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Opaque != "" || u.Hostname() != "127.0.0.1" {
		return false
	}
	port, err := strconv.Atoi(u.Port())
	return err == nil && port > 0 && port <= 65535 && u.Host == "127.0.0.1:"+u.Port() && (u.Path == "" || u.Path == "/")
}

// Bench sends the health read and the report meant for the registry at report to base instead
// (base/hw-report/health, base/hw-report); every other request, the engines' included, is unchanged.
func Bench(d Deps, report, base string) Deps {
	get, post := d.Get, d.Post
	d.Get = func(u string, timeout time.Duration) (int, string, int) {
		if report != "" && u == HealthOf(report) {
			u = base + "/hw-report/health"
		}
		return get(u, timeout)
	}
	d.Post = func(u string, body []byte, headers map[string]string) (int, string) {
		if report != "" && u == report {
			u = base + "/hw-report"
		}
		return post(u, body, headers)
	}
	return d
}

// StatusOf runs `dendrad status --output json [--node <node>]` through the chain CLI runner.
func StatusOf(node string) Answer {
	args := []string{"status", "--output", "json"}
	if node != "" {
		args = append(args, "--node", node)
	}
	out, stderr, err := chaincli.Command("", args...)
	a := Answer{Out: out, Err: stderr, Ran: true}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			a.Code = exit.ExitCode()
		} else {
			a.Ran = false
		}
	}
	return a
}

// NewDeps are the deps of a round over the network, the chain CLI and the files env names, signing with sign.
func NewDeps(env map[string]string, sign func([]byte, string, string, uint64, string) (map[string]string, error)) Deps {
	return Deps{Get: Get, Post: Post, Status: StatusOf, Sign: sign, Now: time.Now,
		Kit: func() *uint64 {
			p := pyStrip(env["DENDRA_KIT_VERSION_FILE"])
			if p == "" {
				p = kit.VersionFile
			}
			return kit.Version(p)
		},
		Speeds: func() Speeds {
			p := env[SpeedFileEnv]
			if p == "" {
				p = SpeedFileDefault
			}
			return ReadSpeeds(p, time.Now())
		}}
}

// Open is the sender of an identity already opened (run's identity.Open): its chain view signs every report
// with its own key, a signer per round so that the account sequence is read again each time, as
// hw_sender.py::_sign_default reads it. The round signs only for that identity.
func Open(asked, keydir string, chain *chaincli.Chain, address string, env map[string]string, log func(string)) *Sender {
	sign := func(body []byte, ident, kind string, height uint64, node string) (map[string]string, error) {
		if chain == nil || address == "" {
			return nil, errors.New("no identity is open")
		}
		if ident != chain.ID {
			return nil, fmt.Errorf("the resolved identity %s is not the open identity %s", ident, chain.ID)
		}
		c := *chain
		c.Node = node
		s := &relay.Signer{Chain: &c, Address: address, Dir: keydir}
		return s.SignAt(kind, ident, body, height)
	}
	status := env[StatusFileEnv]
	if status == "" {
		status = StatusFileDefault
	}
	return &Sender{Asked: asked, Keydir: keydir, Status: status, Env: env, Deps: NewDeps(env, sign), Log: log}
}
