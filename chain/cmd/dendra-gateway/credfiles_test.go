package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The gateway's two secrets as files (G77): the API key and the relay's shared token can be files mounted as
// secrets rather than environment variables that `docker inspect` shows. DENDRA_API_KEY_FILE and
// DENDRA_RELAY_TOKEN_FILE name them; whatever is wrong with one refuses the start, and no refusal prints what a
// file holds.

const secretSample = "0123456789abcdef0123456789abcdef0123456789abcdef"

func secretFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSecretsAreReadFromFiles(t *testing.T) {
	cfg, err := loadConfig(envReader(map[string]string{
		"DENDRA_API_KEY_FILE":     secretFile(t, secretSample+"\n"),
		"DENDRA_RELAY_TOKEN_FILE": secretFile(t, strings.Repeat("r", 32)+"\r\n"),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.apiKey != secretSample || cfg.relayToken != strings.Repeat("r", 32) {
		t.Fatalf("apiKey=%q relayToken=%q", cfg.apiKey, cfg.relayToken)
	}
	// Without the file variables the environment's values stay the values.
	cfg, err = loadConfig(envReader(map[string]string{"DENDRA_API_KEY": "from-env", "DENDRA_RELAY_TOKEN": "tok-env"}))
	if err != nil || cfg.apiKey != "from-env" || cfg.relayToken != "tok-env" {
		t.Fatalf("apiKey=%q relayToken=%q err=%v", cfg.apiKey, cfg.relayToken, err)
	}
}

func TestSecretFileRefusalsStopTheStart(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent")
	for _, c := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"the key twice", map[string]string{"DENDRA_API_KEY": secretSample, "DENDRA_API_KEY_FILE": secretFile(t, secretSample)}, "DENDRA_API_KEY and DENDRA_API_KEY_FILE are both set"},
		{"the token twice", map[string]string{"DENDRA_RELAY_TOKEN": secretSample, "DENDRA_RELAY_TOKEN_FILE": secretFile(t, secretSample)}, "DENDRA_RELAY_TOKEN and DENDRA_RELAY_TOKEN_FILE are both set"},
		{"a missing key file", map[string]string{"DENDRA_API_KEY_FILE": missing}, "DENDRA_API_KEY_FILE"},
		{"a missing token file", map[string]string{"DENDRA_RELAY_TOKEN_FILE": missing}, "DENDRA_RELAY_TOKEN_FILE"},
		{"an empty key file", map[string]string{"DENDRA_API_KEY_FILE": secretFile(t, "\n")}, "empty"},
		{"a key of two lines", map[string]string{"DENDRA_API_KEY_FILE": secretFile(t, secretSample+"\n"+secretSample)}, "one line"},
		{"a token with a space", map[string]string{"DENDRA_RELAY_TOKEN_FILE": secretFile(t, secretSample[:5]+" "+secretSample[5:])}, "one line"},
		{"a token with a byte order mark", map[string]string{"DENDRA_RELAY_TOKEN_FILE": secretFile(t, ""+string(rune(0xFEFF))+""+secretSample)}, "printable ASCII"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := loadConfig(envReader(c.env))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err=%v, want it to say %q", err, c.want)
			}
			if cfg != nil {
				t.Fatalf("a refused configuration was returned: %+v", cfg)
			}
			if strings.Contains(err.Error(), secretSample[:16]) {
				t.Fatalf("the refusal prints the file's content: %q", err)
			}
		})
	}
}

// A public gateway whose key file holds a weak value refuses to boot exactly like one whose environment holds it:
// the file is a way to carry the key, not a way around the guards on it.
func TestKeyFileMeetsTheBootGuards(t *testing.T) {
	for _, c := range []struct {
		name, key string
		code      int
	}{
		{"a weak key in a file", "changeme", 2},
		{"a short key in a file", "abcdef12345", 2},
		{"a strong key in a file", secretSample, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := loadConfig(envReader(map[string]string{
				"DENDRA_PUBLIC": "1", "DENDRA_GW_HOST": "0.0.0.0", "DENDRA_QUOTA_FILE": filepath.Join(t.TempDir(), "q.json"),
				"DENDRA_API_KEY_FILE": secretFile(t, c.key),
			}))
			if err != nil {
				t.Fatal(err)
			}
			if code, msg := checkBoot(cfg); code != c.code {
				t.Fatalf("checkBoot=%d %q, want %d", code, msg, c.code)
			}
		})
	}
	// The key from the file is the one the door compares.
	g, url := bootGateway(t, map[string]string{"DENDRA_API_KEY_FILE": secretFile(t, secretSample+"\n")})
	g.jobs = &stubJobs{} // /v1/models asks the engine; this bench is about the door
	if code, _, _ := request(t, url, "GET", "/v1/models", map[string]string{"Authorization": "Bearer " + secretSample}, nil); code != 200 {
		t.Errorf("the file's key: %d, want 200", code)
	}
	for name, h := range map[string]map[string]string{
		"no key":          nil,
		"the key cut":     {"Authorization": "Bearer " + secretSample[:47]},
		"another key":     {"Authorization": "Bearer " + strings.Repeat("x", 48)},
		"the file's path": {"Authorization": "Bearer /run/secrets/api_key"},
	} {
		if code, _, _ := request(t, url, "GET", "/v1/models", h, nil); code != 401 {
			t.Errorf("%s: %d, want 401", name, code)
		}
	}
}

// The relay call carries the shared token, and the node calls carry the chain's answers: neither goes through a proxy
// a container inherits from the Docker client's configuration (HTTP_PROXY in its environment, as `docker inspect`
// shows it), whoever the proxy is.
func TestRelayAndNodeClientsNeverUseAProxy(t *testing.T) {
	cfg, err := loadConfig(envReader(map[string]string{}))
	if err != nil {
		t.Fatal(err)
	}
	g := newGateway(cfg, func(string, ...any) {})
	jobs, ok := g.jobs.(*networkJobs)
	if !ok {
		t.Fatalf("the engine is %T", g.jobs)
	}
	for name, c := range map[string]*http.Client{"relay": jobs.relay.http, "node": jobs.chain.http} {
		tr, ok := c.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("%s: the transport is %T, not the one directTransport builds", name, c.Transport)
		}
		if tr.Proxy != nil {
			t.Errorf("%s client follows a proxy", name)
		}
	}
}
