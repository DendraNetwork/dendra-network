package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/capacity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/kit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
)

func init() { verbs["capacity"] = capacityCLI }

var addressPattern = regexp.MustCompile(`^dendra1[0-9a-z]+$`)

// capacityDeps are the readings and the signer of one identity's capacity report, over the chain CLI.
// selftest is the executable that answers --judge-role and --judge-memory; "" asks this binary's own
// `selftest` verb, which arrives with step 3 of G73 (until then the role and the memory read "unknown").
// postTo, when set, delivers every report to that loopback address instead, for the equivalence bench.
func capacityDeps(keydir, selftest, postTo string) (capacity.Deps, error) {
	runner, err := chaincli.NewRunner()
	if err != nil {
		return capacity.Deps{}, err
	}
	chaincli.Use(runner)
	keyring := os.Getenv("DENDRA_KEYRING_DIR")
	if keyring == "" {
		keyring = env("DENDRA_HOME", keydir)
	}
	identity := func(key, node string) (*chaincli.Chain, error) {
		backend, pass, err := resolveKeyring(keyring)
		if err != nil {
			return nil, err
		}
		return &chaincli.Chain{ID: key, KeyDir: keyring, Backend: backend, Pass: pass, Node: node}, nil
	}
	d := capacity.Deps{Now: time.Now, Kit: func() *uint64 { return kit.Version(env("DENDRA_KIT_VERSION_FILE", kit.VersionFile)) }}
	d.Registry = func(id, node string) capacity.Answer {
		args := []string{"query", "jobs", "get-miner", id, "--output", "json"}
		if node != "" {
			args = append(args, "--node", node)
		}
		out, stderr, err := command("", args...)
		a := capacity.Answer{Out: out, Err: stderr, Ran: true}
		if err != nil {
			a.Code, a.Ran = exitCode(err)
			a.Failure = "the call did not end"
		}
		return a
	}
	d.Selftest = func(flag string) capacity.Answer {
		argv := []string{selftest, flag}
		if selftest == "" {
			self, err := os.Executable()
			if err != nil {
				return capacity.Answer{Failure: "the binary is not found"}
			}
			argv = []string{self, "selftest", flag}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		c := exec.CommandContext(ctx, argv[0], argv[1:]...)
		var out, stderr bytes.Buffer
		c.Stdout, c.Stderr = &out, &stderr
		err := c.Run()
		a := capacity.Answer{Out: out.String(), Err: stderr.String(), Ran: true}
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) && ctx.Err() == nil {
				a.Code = exit.ExitCode()
			} else {
				a.Ran, a.Failure = false, "not run"
			}
		}
		return a
	}
	d.Address = func(key string) (string, error) {
		c, err := identity(key, "")
		if err != nil {
			return "", err
		}
		o, _, err := command(c.Input(), append([]string{"keys", "show", key, "-a"}, c.KeyFlags()...)...)
		if err != nil {
			return "", fmt.Errorf("the key is not readable: %w", err)
		}
		a := strings.TrimSpace(o)
		if !addressPattern.MatchString(a) {
			return "", errors.New("the key show answer is not an address")
		}
		return a, nil
	}
	d.Sign = func(body []byte, key, ident, node string) (map[string]string, error) {
		c, err := identity(ident, node)
		if err != nil {
			return nil, err
		}
		address, err := d.Address(key)
		if err != nil {
			return nil, err
		}
		// A signer per round: the account sequence the registry orders reports by is read again each time.
		s := &relay.Signer{Chain: c, Address: address, Dir: keydir}
		return s.Sign(capacity.Kind, ident, body)
	}
	d.Post = capacity.Post(nil)
	if postTo != "" {
		post := capacity.Post(nil)
		d.Post = func(url string, body []byte, headers map[string]string) (int, string, string) {
			return post(postTo, body, headers)
		}
	}
	return d, nil
}

func environment() map[string]string {
	m := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

// capacityCLI is capacity_sender.py::main: one round with --once (exit 0 sent, 2 not registered or for another
// operator, 3 registration not read, 1 anything else), else rounds until stopped.
func capacityCLI(args []string) int {
	flags := flag.NewFlagSet("dendra-miner capacity", flag.ContinueOnError)
	id := flags.String("id", "", "the identity (the one the daemon resolved wins)")
	keydir := flags.String("keydir", "/data/keys", "identity keys directory")
	once := flags.Bool("once", false, "one round, then exit")
	statusPath := flags.String("status", "", "status file (default: DENDRA_CAPACITY_STATUS_FILE, else "+capacity.StatusFileDefault+")")
	selftest := flags.String("selftest", "", "executable answering --judge-role and --judge-memory")
	postTo := flags.String("post-to", "", "deliver to this address instead (bench only, needs DENDRA_ALLOW_MOCK=1)")
	if err := flags.Parse(args); err != nil {
		return exitRefused
	}
	if !safeKey.MatchString(*id) || flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "invalid capacity arguments")
		return exitRefused
	}
	if verbSettings == nil && *postTo == "" {
		fmt.Fprintln(os.Stderr, "the report requires a signed network declaration")
		return exitRefused
	}
	if *postTo != "" && (os.Getenv("DENDRA_ALLOW_MOCK") != "1" || !capacity.BenchTarget(*postTo)) {
		fmt.Fprintln(os.Stderr, "--post-to is a bench option: a loopback address, with DENDRA_ALLOW_MOCK=1")
		return exitRefused
	}
	if *statusPath == "" {
		*statusPath = env(capacity.StatusFileEnv, capacity.StatusFileDefault)
	}
	d, err := capacityDeps(*keydir, *selftest, *postTo)
	if err != nil {
		fmt.Fprintln(os.Stderr, "capacity startup:", err)
		return exitRefused
	}
	if *once {
		res := capacity.OneRound(*id, *keydir, environment(), d)
		sent := res.Outcome() == capacity.Sent
		var sentAt, proven any
		next := capacity.RetryFirst
		if sent {
			sentAt, proven, next = res["at"], res["proven"], capacity.Period
		}
		at, _ := res["at"].(int64)
		if err := capacity.WriteStatus(*statusPath, res, sentAt, at, proven); err != nil {
			fmt.Printf("the status file %s could not be written (%s): check C8 will not see this round\n", *statusPath, "write refused")
		}
		fmt.Println(capacity.LineOf(res, next))
		return capacity.ExitOf(res.Outcome())
	}
	fmt.Printf("signed capacity report of %s: first round in %d s, then hourly once sent (%s)\n", capacity.Identity(*keydir, *id), int(capacity.FirstDelay.Seconds()), capacity.PayNote)
	s := &capacity.Sender{Asked: *id, Keydir: *keydir, Status: *statusPath, Env: environment(), Deps: d, Log: func(l string) { fmt.Println(l) }}
	delay := s.First()
	for {
		time.Sleep(delay)
		_, delay = s.Round()
	}
}
