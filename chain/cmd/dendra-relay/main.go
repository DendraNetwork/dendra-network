// Command dendra-relay carries encrypted messages and public keys over HTTP between the clients
// and the miners. It never sees cleartext, only ciphertext and public keys: the relay is assumed
// hostile, and everything it holds is sealed to a key anchored on chain.
//
// Endpoints (JSON bodies):
//
//	POST /pub/<mid>            {"pub": hex}                   a miner publishes its public key
//	GET  /pub/<mid>            -> {"pub": hex}                the client fetches it
//	POST /req/<jid>__<mid>     {"client_eph_pk","nonce","ct"} a sealed request client -> miner
//	GET  /req/<jid>__<mid>     -> same
//	POST /res/<jid>__<mid>     {"nonce","ct"}                 a sealed response miner -> client
//	GET  /res/<jid>__<mid>     -> same
//	POST /reveal/<key>         a sealed reveal of an audited job
//	POST /attest/<mid>         a signed software attestation of a miner
//	GET  /list                 -> {kind: [keys...]}           the work queue, open, keys only
//	GET  /list?suffix=<s>      the keys ending with <s>, with an ETag and 304 revalidation
//	GET  /request-price       the active signed request price, open
//	GET  /stats                aggregate counters, on the token
//	POST /live/<jid>__<mid>    one sealed piece of an answer being written, on the token of the stream
//	GET  /live/<jid>__<mid>    the pieces so far, in memory for a few minutes, on the same token
//
// A read of /list?suffix=, /res or /live that sends `Prefer: wait=N` is held up to N seconds (wait.go).
//
// Persistence is not optional: every deposit is written, the store is reloaded at startup, and the
// relay refuses to start when the store is not writable, since starting without persistence would
// hide the problem. Usage: dendra-relay [port] (default 8645, on 127.0.0.1).
package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/internal/pseudonym"
)

// defaultPort is the port the relay listens on without an argument.
const defaultPort = "8645"

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr, os.LookupEnv))
}

// exeDir locates the default store relative to the running binary.
func exeDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	return filepath.Dir(exe)
}

// run is the whole startup, returnable for the tests: the environment reader, the writers and the
// port are arguments, so the banner is read from buffers where the tests hold them. Every refusal
// names what to change, on stderr, and exits 2: a guard the operator meant to arm is better off
// refusing to start than starting disarmed.
func run(args []string, env getenv, stdout, stderr io.Writer, lookup ...func(string) (string, bool)) int {
	cfg := loadConfig(env, exeDir(), lookup...)
	if cfg.startErr != "" {
		fmt.Fprintf(stderr, "[relay] refused: %s\n", cfg.startErr)
		if cfg.startErrCode != 0 {
			return cfg.startErrCode
		}
		return 2
	}
	r := newRelay(cfg)

	// Persistence first, before any other guard: a relay serving without a store would keep the
	// audit evidence in the memory of one process.
	bootStats, bootErr := r.bootStore()
	if bootErr != nil {
		fmt.Fprintf(stderr, "[relay] refused: store not writable -> %s\n"+
			"[relay] The relay cannot start without persistence: the sealed reveal is the only\n"+
			"[relay] artifact that makes an audit judgeable, and losing it freezes the held fee for good.\n"+
			"[relay] Fix the permissions, or pick another location with DENDRA_RELAY_STORE=<dir>.\n", bootErr)
		return 2
	}
	if cfg.publicErr != "" {
		// An unrecognised value of the public flag is a refusal, never a fallback that would
		// expose the relay with its guards disarmed because of a typo.
		fmt.Fprintf(stderr, "[relay] refused: %s\n", cfg.publicErr)
		return 2
	}
	port := defaultPort
	if len(args) > 0 {
		port = args[0]
	}
	if _, err := strconv.Atoi(port); err != nil {
		fmt.Fprintf(stderr, "[relay] refused: %q is not a port.\n", port)
		return 2
	}
	host := orDefault(env("DENDRA_RELAY_HOST"), "127.0.0.1")
	if len(lookup) > 0 {
		if value, present := lookup[0]("DENDRA_RELAY_HOST"); present {
			host = value
		}
	}
	// The registries a signed write is attributed and priced against exist only when a gateway is
	// configured; without one, every signature is verified and attributed to nobody, and the
	// startup banner says so.
	if cfg.registryURL != "" {
		r.registry, r.jobs, r.jobDocReader, r.committeeReader = wireRegistries(cfg.registryURL)
	}
	for _, v := range []verdict{
		verdictExposure(cfg.token, cfg.tokenPrev, host, cfg.public),
		verdictAttestation(cfg.public, cfg.attestRequire, cfg.attestAllow),
		verdictSignature(cfg.signMode, cfg.registryURL, cfg.token),
		verdictKitPolicy(cfg.kit, r.now()),
		verdictRequestPrice(cfg.requestPrice, cfg.requestPriceErr),
	} {
		// An ok that carries a message still has something to say, so the branch keys on the
		// message: a notice would otherwise lose its text.
		if v.outcome == "REFUSE" {
			fmt.Fprintln(stderr, v.message)
			return 2
		}
		if v.message != "" {
			fmt.Fprintln(stderr, v.message)
		}
	}

	r.reportStore(stdout, stderr, bootStats)
	r.reportAccess(stdout, host, port)

	// The read timeout keeps a silent socket from holding its handler: a client that sends nothing
	// would otherwise pin a connection, unseen by the rate limiter, which counts requests.
	timeout := time.Duration(cfg.timeout * float64(time.Second))
	srv := &http.Server{
		Addr:              netAddr(host, port),
		Handler:           r,
		ReadTimeout:       timeout,
		WriteTimeout:      timeout,
		IdleTimeout:       timeout,
		ReadHeaderTimeout: timeout,
		// The server's own diagnostics name the peer; they are reduced to a fixed class.
		ErrorLog: pseudonym.ServerErrorLog(stderr, "relay"),
	}
	// ListenAndServe always returns an error, including on shutdown.
	err := srv.ListenAndServe()
	fmt.Fprintf(stderr, "[relay] cannot serve on %s:%s: %v\n", host, port, err)
	return 1
}

func (r *relay) reportStore(stdout, stderr io.Writer, bootStats map[string]int) {
	cfg := r.cfg
	total := 0
	var parts []string
	for _, kind := range storeKinds {
		if n := bootStats[kind]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s=%d", kind, n))
			total += n
		}
	}
	summary := "empty"
	if len(parts) > 0 {
		summary = strings.Join(parts, " ")
	}
	line := fmt.Sprintf("[relay] store %s - %d record(s) reloaded (%s)", cfg.storeDir, total, summary)
	if r.disk.lastLoadCorrupt > 0 {
		line += fmt.Sprintf("  %d unreadable ignored", r.disk.lastLoadCorrupt)
	}
	if r.disk.lastLoadExpired > 0 {
		line += fmt.Sprintf("  %d expired purged", r.disk.lastLoadExpired)
	}
	fmt.Fprintln(stdout, line)
	fmt.Fprintf(stdout, "[relay] eviction by age only - retention %gs (%.1f d); budget %d MiB/kind "+
		"(%d bytes charged per entry on top of key and body) is a guard rail, beyond it deposits are "+
		"refused (507) instead of erasing evidence; alarm at %.0f%% in /stats\n",
		cfg.retention, cfg.retention/86400, cfg.kindBudget>>20, entryOverhead, fillAlarm*100)
	if cfg.kindBudgetNote != "" {
		fmt.Fprintf(stderr, "[relay] WARNING: %s\n", cfg.kindBudgetNote)
	}
	limit, limitKnown, limitSet := cgroupMemoryLimit("/")
	if v := verdictBudgetMemory(cfg.kindBudget, len(storeKinds), limit, limitKnown, limitSet); v.message != "" {
		fmt.Fprintln(stderr, v.message)
	}
	for _, l := range r.startupAlarmLines() {
		fmt.Fprintln(stdout, l)
	}
}

func (r *relay) reportAccess(stdout io.Writer, host, port string) {
	cfg := r.cfg
	auth := "OFF(local)"
	if cfg.token != "" {
		auth = "ON"
	}
	fmt.Fprintf(stdout, "[relay] binary admission mode=%s, %d approved executable digest(s)\n", cfg.binary.mode, len(cfg.binary.allow))
	digestCount := len(cfg.attestAllow)
	required := "not required"
	if cfg.attestRequire {
		required = "required"
	}
	fmt.Fprintf(stdout, "[relay] attestation %s - %d recognized digest(s) (deterrence: a signed measured client, "+
		"not a proof of execution)\n", required, digestCount)
	registryWord := cfg.registryURL
	if registryWord == "" {
		registryWord = "not configured (a signature attributes to nobody)"
	}
	fmt.Fprintf(stdout, "[relay] signed writes %s - attribution registry %s - write-once on %s "+
		"(a second, different content is refused 409)\n",
		cfg.signMode, registryWord, strings.Join([]string{"req", "res", "reveal"}, "/"))
	fmt.Fprintf(stdout, "[relay] listening on http://%s:%s  auth=%s  rate=%d/%gs/IP  (encrypted transport)\n",
		host, port, auth, cfg.rateMax, cfg.rateWindow)
}

// netAddr joins a host and a port for the listener.
func netAddr(host, port string) string { return host + ":" + port }

// cgroupMemoryLimit answers this process's memory limit in bytes, with three answers and never
// two: a number, 0 for no limit, and -1 when it cannot be read. An unreadable limit is not "no
// limit". The process's own cgroup is read first: on a host the root of the hierarchy carries no
// limit at all, and inside a container the own cgroup is the root, so both land on the file that
// applies. The root is a parameter so the tests can fabricate the two trees.
func cgroupMemoryLimit(root string) (limit float64, known bool, set bool) {
	var paths []string
	if raw, err := os.ReadFile(filepath.Join(root, "proc/self/cgroup")); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if own, ok := strings.CutPrefix(line, "0::"); ok {
				own = strings.Trim(strings.TrimSpace(own), "/")
				if own != "" {
					paths = append(paths, filepath.Join(root, "sys/fs/cgroup", own, "memory.max"))
				}
			}
		}
	}
	paths = append(paths,
		filepath.Join(root, "sys/fs/cgroup/memory.max"),
		filepath.Join(root, "sys/fs/cgroup/memory/memory.limit_in_bytes"))
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		v := strings.TrimSpace(string(raw))
		if v == "max" {
			return 0, true, false
		}
		n, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return 0, false, false
		}
		if n >= 1<<60 {
			// cgroup v1 writes a huge number for unlimited.
			return 0, true, false
		}
		return n, true, true
	}
	return 0, false, false
}
