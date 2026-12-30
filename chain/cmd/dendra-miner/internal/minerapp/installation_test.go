//go:build linux

package minerapp

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Use the shipped launcher, TLS listener, cookie exchange and Docker subprocess adapter together.
func TestBrowserOnFabricatedInstallation(t *testing.T) {
	if os.Getenv("DENDRA_TEST_APP_CHILD") == "yes" {
		if e := Serve(os.Getenv("RIG"), "127.0.0.2"); e != nil {
			t.Fatal(e)
		}
		return
	}
	s := rig(t)
	root := s.install.root
	public := filepath.Join(root, "app-public")
	if e := os.Mkdir(public, 0755); e != nil {
		t.Fatal(e)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	installer := "../../../../../deploy/app/install_app.sh"
	launcher := filepath.Join(home, ".local/bin/dendra")
	for _, display := range []string{"", ":0", ":0"} {
		c := exec.Command("bash", installer, root)
		c.Env = append(os.Environ(), "DISPLAY="+display, "WAYLAND_DISPLAY=")
		if b, e := c.CombinedOutput(); e != nil {
			t.Fatal(e, string(b))
		}
	}
	menu, _ := readSmall(filepath.Join(home, ".local/share/applications/dendra.desktop"))
	if !strings.Contains(menu, launcher) {
		t.Fatal(menu)
	}
	kit := filepath.Join(home, "clone", "deploy", "mainnet-miner")
	if e := os.MkdirAll(kit, 0700); e != nil {
		t.Fatal(e)
	}
	put(t, kit, "notice.py", "import pathlib, sys\npathlib.Path(sys.argv[1], 'app', 'notice-visit').touch()\n")
	put(t, filepath.Join(root, "app"), "kit-clone", filepath.Join(home, "clone"))
	exe, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	c := exec.Command(exe, "-test.run=^TestBrowserOnFabricatedInstallation$")
	c.Env = append(os.Environ(), "DENDRA_TEST_APP_CHILD=yes")
	c.Stderr = os.Stderr
	if e = c.Start(); e != nil {
		t.Fatal(e)
	}
	defer func() { _ = c.Process.Kill(); _ = c.Wait() }()
	stamp := filepath.Join(root, "app", "fingerprint")
	until := time.Now().Add(4 * time.Second)
	for time.Now().Before(until) {
		if _, e = os.Stat(stamp); e == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for time.Now().Before(until) {
		if _, e = os.Stat(filepath.Join(root, "app", "notice-visit")); e == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if e != nil {
		t.Fatal("the running app did not start the notice reader")
	}
	open := func(option string) string {
		b, e := exec.Command(launcher, option).Output()
		if e != nil {
			t.Fatal(option, e)
		}
		return strings.TrimSpace(string(b))
	}
	base := open("--url")
	if base != "https://127.0.0.2:47860" {
		t.Fatal(base)
	}
	pem, e := os.ReadFile(filepath.Join(root, "app", "https.pem"))
	if e != nil {
		t.Fatal(e)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		t.Fatal("missing certificate")
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13}}}
	defer client.CloseIdleConnections()
	legacy := &http.Client{Timeout: time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12}}}
	if resp, err := legacy.Get(base + "/app.css"); err == nil {
		resp.Body.Close()
		t.Fatal("older TLS version accepted")
	}
	legacy.CloseIdleConnections()
	large, _ := http.NewRequest("GET", base+"/app.css", nil)
	large.Header.Set("X-Test-Padding", strings.Repeat("a", 16<<10))
	resp, err := client.Do(large)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatal("header limit", resp.StatusCode)
	}
	info, err := os.Stat(filepath.Join(root, "app", "access-token"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("access token permissions", err)
	}
	var cookie, tab string
	call := func(method, path, data string, want int) string {
		t.Helper()
		req, e := http.NewRequest(method, base+path, strings.NewReader(data))
		if e != nil {
			t.Fatal(e)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", base)
		req.Header.Set("Cookie", cookie)
		req.Header.Set("X-Dendra-Tab", tab)
		resp, e := client.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, b)
		}
		if len(resp.Cookies()) > 0 {
			cc := resp.Cookies()[0]
			cookie = cc.Name + "=" + cc.Value
		}
		fp := sha256.Sum256(resp.TLS.PeerCertificates[0].Raw)
		if open("--fingerprint") != fmt.Sprintf("%X", fp) {
			t.Fatal("certificate fingerprint")
		}
		return string(b)
	}
	if !strings.Contains(call("GET", "/?slot=1&view=earnings&job=job7", "", 200), "12.345678 DNDR") {
		t.Fatal("chain reading missing")
	}
	call("POST", "/action", cmd("stop"), 403)
	tab = call("POST", "/session", fmt.Sprintf(`{"token":%q}`, open("--token")), 200)
	call("POST", "/action", cmd("stop"), 204)
	if !strings.Contains(call("GET", "/?slot=1", "", 200), "<dd>Stopped by request</dd>") {
		t.Fatal("stop lost")
	}
	call("POST", "/action", cmd("start"), 204)
	if !strings.Contains(call("GET", "/?slot=0", "", 200), "card-a") {
		t.Fatal("other identity lost")
	}
}
func TestHeldFeeRPC(t *testing.T) {
	key := []byte("held_fee/value/job7")
	var val [8]byte
	binary.BigEndian.PutUint64(val[:], 123456789)
	key64 := base64.StdEncoding.EncodeToString(key)
	for _, tc := range []struct {
		name, height, amount string
		ok                   bool
		want                 uint64
	}{{"confirmed", "48", fmt.Sprintf("%q", base64.StdEncoding.EncodeToString(val[:])), true, 123456789}, {"no entry", "48", "null", true, 0}, {"bad encoding", "48", `"bad"`, false, 0}, {"wrong height", "47", "null", false, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if r.URL.Path != "/rpc/abci_query" || q.Get("data") != "0x"+hex.EncodeToString(key) || q.Get("height") != "48" || q.Get("path") != `"/store/jobs/key"` {
					t.Error(r.URL)
					return
				}
				fmt.Fprintf(w, `{"result":{"response":{"height":%q,"code":0,"key":%q,"value":%s}}}`, tc.height, key64, tc.amount)
			}))
			defer node.Close()
			n, e := HeldFee(node.URL+"/rpc", "48", "job7", []byte("held_fee/value/"))
			if (e == nil) != tc.ok || n != tc.want {
				t.Fatal(n, e)
			}
		})
	}
}

// Exercise the shipped unit installer with the system service directory under the fixture.
func TestSystemServiceFromInstalledPin(t *testing.T) {
	root := t.TempDir()
	repo, err := filepath.Abs("../../../../..")
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	bin := filepath.Join(root, "bin")
	units := filepath.Join(root, "units")
	for _, dir := range []string{bin, units, filepath.Join(root, "app-public")} {
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	helper, err := os.ReadFile(filepath.Join(repo, "deploy/mainnet-miner/app-service.sh"))
	if err != nil {
		t.Fatal(err)
	}
	put(t, root, "service.sh", strings.ReplaceAll(string(helper), "/etc/systemd/system", units))
	put(t, root, ".env", "DENDRA_MINER_GO_IMAGE=fixture/miner@sha256:"+strings.Repeat("a", 64))
	put(t, bin, "docker", `#!/bin/bash
case "$1" in
 ps) printf '%064d\n' 0 ;;
 image) [[ "${!#}" = fixture/miner@sha256:* ]] && echo sha256:bench ;;
 inspect) echo "${IMAGE_ID:-sha256:bench}" ;;
 cp) printf 'fixture-miner' > "$3" ;;
 *) exit 1 ;;
esac`)
	put(t, bin, "systemctl", `#!/bin/sh
echo "$1" >> "$ROOT_DIR/systemctl.calls"
if [ "$1" = restart ];then
 stat -Lc '%d:%i' "$ROOT_DIR/app/dendra-miner" > "$ROOT_DIR/app/started"
 printf '%s\n' https://192.168.1.4:47860 > "$ROOT_DIR/app-public/url"
 echo fixture > "$ROOT_DIR/app/fingerprint"
fi`)
	for _, tool := range []string{"docker", "systemctl"} {
		if err := os.Chmod(filepath.Join(bin, tool), 0755); err != nil {
			t.Fatal(err)
		}
	}
	installer, err := os.ReadFile(filepath.Join(repo, "deploy/mainnet-miner/install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	// Read the same two validators that the entry script defines before sourcing the helper.
	var helpers strings.Builder
	for _, name := range []string{"installed_setting", "image_form"} {
		_, tail, ok := strings.Cut(string(installer), "\n"+name+"(){")
		if !ok {
			t.Fatal(name)
		}
		body, _, ok := strings.Cut(tail, "\n}")
		if !ok {
			t.Fatal(name)
		}
		helpers.WriteString(name + "(){" + body + "\n}\n")
	}
	run := func(img string) (string, error) {
		c := exec.Command("bash", "-c", helpers.String()+`
priv(){ "$@"; }
refuse(){ exit 2; }
say(){ echo "$*"; }
source "$ROOT_DIR/service.sh"
install_miner_app
`)
		c.Env = append(os.Environ(), "IMAGE_ID="+img, "HOME="+home, "ROOT_DIR="+root, "REPO="+repo, "PATH="+bin+":"+os.Getenv("PATH"))
		b, e := c.CombinedOutput()
		return string(b), e
	}
	if b, e := run("sha256:wrong"); e == nil {
		t.Fatal("unverified container accepted", b)
	}
	if _, e := os.Stat(filepath.Join(units, "dendra-miner-app.service")); !os.IsNotExist(e) {
		t.Fatal("unit installed before image check")
	}
	for n := 0; n < 2; n++ {
		if b, e := run(""); e != nil || !strings.Contains(b, "https://192.168.1.4:47860") {
			t.Fatal(e, b)
		}
	}
	calls, _ := readSmall(filepath.Join(root, "systemctl.calls"))
	if strings.Count(calls, "restart") != 1 {
		t.Fatal(calls)
	}
	unit, _ := readSmall(filepath.Join(units, "dendra-miner-app.service"))
	if !strings.Contains(unit, "ExecStart="+root+"/app/dendra-miner app --installation "+root) {
		t.Fatal(unit)
	}
	trigger, _ := readSmall(filepath.Join(units, "dendra-miner-judge.path"))
	worker, _ := readSmall(filepath.Join(units, "dendra-miner-judge.service"))
	if !strings.Contains(trigger, "PathExists="+root+"/app/judge-request.json") ||
		!strings.Contains(worker, "ExecStart="+root+"/app/dendra-miner app --installation "+root+" --judge-worker") ||
		strings.Contains(worker, "PartOf=") || strings.Contains(worker, "BindsTo=") || strings.Contains(unit, "KillMode=process") {
		t.Fatalf("the judge worker is not independent of app restarts: %q, %q", trigger, worker)
	}
}

func TestAppScheduleCoexistence(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "crontab", `#!/bin/sh
if [ "$1" = -l ];then cat "$HOME/tab";else cp "$1" "$HOME/tab";fi
`)
	if err := os.Chmod(filepath.Join(dir, "crontab"), 0755); err != nil {
		t.Fatal(err)
	}
	prior := "13 8 * * * /bin/example"
	put(t, dir, "tab", prior+"\n")
	for _, mode := range []string{"install", "install", "remove", "judge", "judge", "remove"} {
		c := exec.Command("bash", "-c", `source ../../../../../deploy/mainnet-miner/app-cron.sh; app_cron_entry "$HOME" "$1"`, "_", mode)
		c.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "HOME="+dir)
		if b, err := c.CombinedOutput(); err != nil {
			t.Fatal(err, string(b))
		}
		tab, _ := readSmall(filepath.Join(dir, "tab"))
		if !strings.Contains(tab, prior) ||
			(mode == "install" && (strings.Count(tab, "# dendra-miner-app") != 1 || strings.Count(tab, " --judge-worker ") != 1)) ||
			(mode == "judge" && (strings.Contains(tab, "# dendra-miner-app") || strings.Count(tab, " --judge-worker ") != 1)) ||
			(mode == "remove" && tab != prior) {
			t.Fatal(tab)
		}
	}
}
