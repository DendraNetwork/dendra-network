package wire

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// httpSurface is what opens an HTTP exchange or weakens its TLS outside this package, the engines' JSON client
// (`HTTPJSON` and `HTTPJSONContext`) included: it holds no address to the transport rule (second review K3).
var httpSurface = regexp.MustCompile(`http\.Client\{|\.CheckRedirect\s*=|http\.DefaultClient|http\.(Get|Post|Head|PostForm)\(|InsecureSkipVerify|RootCAs|http\.DefaultTransport|http\.Transport\{|HTTPJSON(Context)?\(`)

// clientsAllowed are the files of the miner that open an HTTP exchange of their own, and why each is not a
// network address held to CheckTransport. A new file that opens one turns TestEveryHTTPClientIsNamed red: it
// goes through NetworkJSON or NetworkClient, or it is added here with its reason. A name whose file opens none any
// more turns it red too: it would let the next exchange of that file in unread.
var clientsAllowed = map[string]string{
	"internal/kit/netinfo.go":       "config_url: https only by its declaration (G33), a redirect followed only to https",
	"internal/selftest/guard.go":    "the engine's /api/generate and /api/ps: an engine is not a network address",
	"internal/selftest/readers.go":  "httpGet reads the engines; the relay read that carries the token goes through NetworkClient (checks_relay.go::c5Queue)",
	"internal/capacity/round.go":    "Post's tlsConfig is a parameter its only caller passes as nil (capacity_cli.go): the system roots",
	"internal/engine/engine.go":     "a JSON request to the engine's /api/generate and /api/embeddings: an engine is not a network address",
	"internal/engine/answer.go":     "a streamed request to the engine's /api/generate, no redirect followed, bounded in time and size: an engine is not a network address",
	"internal/engine/weights.go":    "a JSON request to the engine's /api/show: an engine is not a network address",
	"internal/engine/version.go":    "a JSON request to the engine's /api/version: an engine is not a network address",
	"internal/presence/probe.go":    "a JSON request to the engine's /api/generate: an engine is not a network address",
	"internal/judgeseat/ready.go":   "a JSON request to the judge's engine: an engine is not a network address",
	"internal/judgeseat/watcher.go": "a JSON request to the judge's engine: an engine is not a network address",
	"internal/judgerole/read.go":    "EngineAnswers, a JSON request to the judge's engine /api/version: an engine is not a network address",
	"internal/searcher/fetch.go":    "the open sources, HTTPS only, held to the certificates of the image and to the door's socket: the program has no other network; Searcher.fetch alone follows a redirect, on the same site",
	"internal/searcher/web_tool.go": "the search tool's Unix socket on this machine: dial takes a socket and nothing else, no redirect followed",
	"internal/minerapp/alerts.go":   "the miner app's HTTPS health webhook uses NetworkClient with a direct transport that checks each resolved address before connecting",
	"judge_engine.go":               "a JSON request to the judge's engine, cut at the seat's deadline: an engine is not a network address",
	"tune_kit.go":                   "a JSON request to the work engine, ended with the startup comparison: an engine is not a network address",
	"hourly_health.go":              "alert_url is an operator webhook that can be on the LAN; its payload is the alert and check counts",
	"upnp_cli.go":                   "the UPnP gateway of this machine's own network, plain HTTP as UPnP has it, held to the address that answered the search, no proxy, no redirect, no secret carried",
}

// G76: every HTTP client of the miner is either this package's (no redirect, bounded, network addresses held to
// the transport rule) or named in clientsAllowed with its reason; no file skips the certificate verification.
func TestEveryHTTPClientIsNamed(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	seen, opens := 0, map[string]bool{}
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		seen++
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, "internal/wire/") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") || !httpSurface.MatchString(line) {
				continue
			}
			if strings.Contains(line, "InsecureSkipVerify") {
				t.Errorf("%s:%d skips the certificate verification", rel, i+1)
				continue
			}
			opens[rel] = true
			if _, ok := clientsAllowed[rel]; !ok {
				t.Errorf("%s:%d opens an HTTP exchange outside wire: %s", rel, i+1, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for rel := range clientsAllowed {
		if !opens[rel] {
			t.Errorf("%s is named in clientsAllowed and opens no HTTP exchange", rel)
		}
	}
	if seen < 50 {
		t.Fatalf("only %d Go files read under %s: the walk did not reach the miner", seen, root)
	}
}
