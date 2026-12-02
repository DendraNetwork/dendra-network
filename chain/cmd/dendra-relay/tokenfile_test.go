package main

// The token read from a file (G77): on the mainnet host the shared token is a file mounted as a secret
// (dendra/ops/hote/mainnet-host/compose/relay.yml), never an environment variable that `docker inspect` shows.
// DENDRA_RELAY_TOKEN_FILE and DENDRA_RELAY_TOKEN_PREV_FILE name the files; whatever is wrong with one refuses the
// start, and no refusal ever prints what the file holds.

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const fileToken = "0123456789abcdef0123456789abcdef0123456789abcdef"

// mapEnv is an environment read from a table, nothing from the process.
func mapEnv(m map[string]string) getenv { return func(k string) string { return m[k] } }

func writeTokenFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "relay-token")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTokenFileIsRead(t *testing.T) {
	for name, content := range map[string]string{
		"bare":                 fileToken,
		"final newline":        fileToken + "\n",
		"final carriage break": fileToken + "\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			cfg := loadConfig(mapEnv(map[string]string{"DENDRA_RELAY_TOKEN_FILE": writeTokenFile(t, content)}), t.TempDir())
			if cfg.startErr != "" || cfg.token != fileToken {
				t.Fatalf("token=%q startErr=%q", cfg.token, cfg.startErr)
			}
		})
	}
	cfg := loadConfig(mapEnv(map[string]string{
		"DENDRA_RELAY_TOKEN_FILE":      writeTokenFile(t, fileToken),
		"DENDRA_RELAY_TOKEN_PREV_FILE": writeTokenFile(t, strings.Repeat("p", 32)+"\n"),
	}), t.TempDir())
	if cfg.startErr != "" || cfg.token != fileToken || cfg.tokenPrev != strings.Repeat("p", 32) {
		t.Fatalf("token=%q prev=%q startErr=%q", cfg.token, cfg.tokenPrev, cfg.startErr)
	}
	// Without the file variables nothing changes: the environment's token stays the token.
	cfg = loadConfig(mapEnv(map[string]string{"DENDRA_RELAY_TOKEN": "from-env-0123456789"}), t.TempDir())
	if cfg.startErr != "" || cfg.token != "from-env-0123456789" || cfg.tokenPrev != "" {
		t.Fatalf("token=%q prev=%q startErr=%q", cfg.token, cfg.tokenPrev, cfg.startErr)
	}
}

func TestTokenFileRefusals(t *testing.T) {
	big := strings.Repeat("a", maxTokenFile+1)
	missing := filepath.Join(t.TempDir(), "absent")
	for _, c := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"both the value and the file", map[string]string{"DENDRA_RELAY_TOKEN": fileToken, "DENDRA_RELAY_TOKEN_FILE": writeTokenFile(t, fileToken)}, "both set"},
		{"both the previous token and its file", map[string]string{"DENDRA_RELAY_TOKEN_PREV": fileToken, "DENDRA_RELAY_TOKEN_PREV_FILE": writeTokenFile(t, fileToken)}, "both set"},
		{"a missing file", map[string]string{"DENDRA_RELAY_TOKEN_FILE": missing}, "cannot be read"},
		{"a directory", map[string]string{"DENDRA_RELAY_TOKEN_FILE": t.TempDir()}, "cannot be read"},
		{"an empty file", map[string]string{"DENDRA_RELAY_TOKEN_FILE": writeTokenFile(t, "\n")}, "empty"},
		{"two lines", map[string]string{"DENDRA_RELAY_TOKEN_FILE": writeTokenFile(t, fileToken+"\n"+fileToken+"\n")}, "one token"},
		{"a space inside", map[string]string{"DENDRA_RELAY_TOKEN_FILE": writeTokenFile(t, fileToken[:8]+" "+fileToken[8:])}, "one token"},
		{"a leading space", map[string]string{"DENDRA_RELAY_TOKEN_FILE": writeTokenFile(t, " "+fileToken)}, "one token"},
		{"a file too large", map[string]string{"DENDRA_RELAY_TOKEN_FILE": writeTokenFile(t, big)}, "larger than"},
		{"a byte order mark", map[string]string{"DENDRA_RELAY_TOKEN_FILE": writeTokenFile(t, "\ufeff"+fileToken)}, "printable ASCII"},
		{"a no-break space inside", map[string]string{"DENDRA_RELAY_TOKEN_FILE": writeTokenFile(t, fileToken[:8]+"\u00a0"+fileToken[8:])}, "printable ASCII"},
		{"a DEL", map[string]string{"DENDRA_RELAY_TOKEN_FILE": writeTokenFile(t, fileToken+"\x7f")}, "printable ASCII"},
		{"a byte 0xff", map[string]string{"DENDRA_RELAY_TOKEN_FILE": writeTokenFile(t, fileToken+"\xff")}, "printable ASCII"},
		{"a next line character", map[string]string{"DENDRA_RELAY_TOKEN_FILE": writeTokenFile(t, fileToken+"\u0085")}, "printable ASCII"},
		{"the token written where its path belongs", map[string]string{"DENDRA_RELAY_TOKEN_FILE": fileToken}, "cannot be read"},
		{"a broken previous file", map[string]string{"DENDRA_RELAY_TOKEN_FILE": writeTokenFile(t, fileToken), "DENDRA_RELAY_TOKEN_PREV_FILE": missing}, "DENDRA_RELAY_TOKEN_PREV_FILE"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := loadConfig(mapEnv(c.env), t.TempDir())
			if cfg.startErr == "" || !strings.Contains(cfg.startErr, c.want) {
				t.Fatalf("startErr=%q, want it to say %q", cfg.startErr, c.want)
			}
			if cfg.token != "" || cfg.tokenPrev != "" {
				t.Fatalf("a refused start kept a token: %q %q", cfg.token, cfg.tokenPrev)
			}
			// The refusal names the variable, never what the file holds.
			if strings.Contains(cfg.startErr, fileToken[:16]) || strings.Contains(cfg.startErr, big[:64]) {
				t.Fatalf("the refusal prints the file's content: %q", cfg.startErr)
			}
			// And the process refuses to start, exit 2, before any store or listener.
			var stdout, stderr bytes.Buffer
			if code := run(nil, mapEnv(c.env), &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "[relay] refused:") || stdout.Len() != 0 {
				t.Fatalf("run: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
			if strings.Contains(stderr.String(), fileToken[:16]) {
				t.Fatalf("the start refusal prints the file's content: %q", stderr.String())
			}
		})
	}
}

func TestTokenFileGuardsTheRoutes(t *testing.T) {
	// The token from the file is the one the routes compare: a token write passes with it, and not with the
	// environment's value of another relay or with nothing.
	loaded := loadConfig(mapEnv(map[string]string{"DENDRA_RELAY_TOKEN_FILE": writeTokenFile(t, fileToken+"\n")}), t.TempDir())
	if loaded.startErr != "" {
		t.Fatal(loaded.startErr)
	}
	r := newTestRelay(t, func(c *config) { c.token = loaded.token })
	srv := testServer(t, r)
	body := []byte(`{"pub":"aa"}`)
	for _, c := range []struct {
		name  string
		token string
		code  int
	}{
		{"the file's token", fileToken, http.StatusOK},
		{"the file's token cut short", fileToken[:47], http.StatusUnauthorized},
		{"another token", strings.Repeat("x", 48), http.StatusUnauthorized},
		{"no token", "", http.StatusUnauthorized},
	} {
		h := map[string]string{}
		if c.token != "" {
			h["X-Dendra-Token"] = c.token
		}
		if code, data, _ := postBody(t, srv.URL, "pub/m1", body, h); code != c.code {
			t.Errorf("%s: %d %s, want %d", c.name, code, data, c.code)
		}
	}
}
