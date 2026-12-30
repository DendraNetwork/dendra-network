package hwsend

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/kit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// maxAnswer caps the bytes read from one response.
const maxAnswer = 65536

// Only successful replies supply a body. Keep elapsed time for the registry report.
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

// HTTP responses use one replacement per malformed UTF-8 subsequence.
func decodeReplace(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var text strings.Builder
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		if r == utf8.RuneError && n == 1 {
			for n < len(b) && !utf8.FullRune(b[:n+1]) {
				n++
			}
		}
		text.WriteRune(r)
		b = b[n:]
	}
	return text.String()
}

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

func Post(rawURL string, body []byte, headers map[string]string) (int, string) {
	req, err := http.NewRequest("POST", rawURL, bytes.NewReader(body))
	if err != nil {
		return 0, wire.Clip(err.Error(), 200)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	code, _, _, err := do(req, PostTimeout)
	if err != nil {
		return 0, wire.Clip(err.Error(), 200)
	}
	return code, ""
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
			p := strings.TrimFunc(env["DENDRA_KIT_VERSION_FILE"], space)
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
// with its own key. Each round reads the account sequence again and signs only for that identity.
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
