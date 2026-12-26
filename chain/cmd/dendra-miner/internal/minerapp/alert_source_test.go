//go:build linux

package minerapp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	envHook = "https://alerts.example/env-token?key=a"
	appHook = "https://alerts.example/app-token"
)

func withEnvAlert(t *testing.T, s *server, lines string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(s.install.root, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	put(t, s.install.root, ".env", string(raw)+"\n"+lines)
}

// The kit's .env gives the address until the app has a setting of its own. After that the app decides, "off" included.
func TestAlertAddressSources(t *testing.T) {
	line := alertSetting + "=" + envHook + "\n"
	for _, c := range []struct {
		name, env, app, want string
		saved, refused       bool
	}{
		{name: "neither"},
		{name: "kit only", env: line, want: envHook},
		{name: "kit line edited on Windows", env: alertSetting + "=" + envHook + "\r\n", want: envHook},
		{name: "kit line with export", env: "export " + line, want: envHook},
		{name: "kit line left empty", env: alertSetting + "= \n"},
		{name: "commented kit line", env: "#" + line + "# " + line},
		{name: "longer setting names", env: "OTHER_" + line + alertSetting + "_OLD=" + envHook + "\n"},
		{name: "corrected beside the refused comment", env: alertAside + alertSetting + "=\"x\n" + line, want: envHook},
		{name: "refused comment, address corrected in it", env: alertAside + line, refused: true},
		{name: "app only", app: alertSetting + "=" + appHook, saved: true, want: appHook},
		{name: "both", env: line, app: alertSetting + "=" + appHook, saved: true, want: appHook},
		{name: "turned off in the app", env: line, app: alertSetting + "=", saved: true},
		{name: "damaged app setting", env: line, app: "x", saved: true, refused: true},
		{name: "refused app setting", env: line, app: alertSetting + "=http://alerts.example", saved: true, refused: true},
	} {
		s := rig(t)
		withEnvAlert(t, s, c.env)
		if c.saved {
			put(t, s.access, "alerts.env", c.app)
		}
		if got := s.alertURL(); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
		if page := exchange(s, "GET", "/", "", "", "", nil).Body.String(); strings.Contains(page, "so no alert is sent") != c.refused {
			t.Errorf("%s: refusal on the page: %v, want %v", c.name, !c.refused, c.refused)
		}
		sent := ""
		code := forwardNotice(s.install.root, strings.NewReader(`{"serial":8,"severity":"info","text":"Planned work."}`),
			func(_ context.Context, dest string, _ alertEvent) error { sent = dest; return nil })
		if sent != c.want || (code == 0) != (c.want != "") {
			t.Errorf("%s: the notice went to %q (exit %d)", c.name, sent, code)
		}
	}
}

// An app setting that is there but cannot be read never hands the choice back to the kit's .env.
func TestUnreadableAppAlertSettingStopsAlerts(t *testing.T) {
	for name, damage := range map[string]func(s *server) error{
		"folder": func(s *server) error { return os.Mkdir(filepath.Join(s.access, "alerts.env"), 0700) },
		"broken link": func(s *server) error {
			return os.Symlink(filepath.Join(s.access, "absent"), filepath.Join(s.access, "alerts.env"))
		},
		"app folder replaced by a file": func(s *server) error {
			if err := os.RemoveAll(s.access); err != nil {
				return err
			}
			return os.WriteFile(s.access, nil, 0600)
		},
	} {
		s := rig(t)
		withEnvAlert(t, s, alertSetting+"="+envHook+"\n")
		if err := damage(s); err != nil {
			t.Fatal(err)
		}
		if got := s.alertSource(); got.dest != "" || !strings.Contains(got.issue, "so no alert is sent") {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestHealthAlertUsesKitAddress(t *testing.T) {
	s := rig(t)
	withEnvAlert(t, s, alertSetting+"="+envHook+"\n")
	var sent []string
	s.checkAlerts(context.Background(), func(_ context.Context, dest string, _ alertEvent) error {
		sent = append(sent, dest)
		return nil
	})
	if len(sent) != 2 || sent[0] != envHook || sent[1] != envHook {
		t.Fatalf("two failing cards sent their alerts to %q, want %q twice", sent, envHook)
	}
}

func TestAlertAddressSavedInAppReplacesKitLine(t *testing.T) {
	s := rig(t)
	withEnvAlert(t, s, alertSetting+"="+envHook+"\n")
	page := exchange(s, "GET", "/?slot=0", "", "", "", nil).Body.String()
	if !strings.Contains(page, "Webhook configured in the kit’s .env.") || strings.Contains(page, "env-token") {
		t.Fatal("the page hides where the address comes from, or shows it")
	}
	for _, dest := range []string{appHook, ""} {
		if _, err := s.setAlerts(&dest); err != nil || s.alertURL() != dest {
			t.Fatalf("saved %q, read %q: %v", dest, s.alertURL(), err)
		}
	}
	if page = exchange(s, "GET", "/?slot=0", "", "", "", nil).Body.String(); !strings.Contains(page, "Alerts are off.") {
		t.Fatal("alerts turned off in the app are not shown as off")
	}
}

// The .env passes the same check as the app's own field, and a refusal never shows the address itself.
func TestKitAlertAddressIsCheckedAndExplained(t *testing.T) {
	for _, bad := range []string{"http://alerts.example/env-token", `"https://alerts.example/env-token"`, "https://user:env-token@example.com/",
		"https://alerts.example/#env-token", "https://alerts.example/env token", "https://localhost./env-token", "https://127.0.0.2/env-token",
		"https://169.254.169.254/env-token", "https://alerts.example/env-token?a=${b", "https://alerts.example/env-token?a=$env",
		`https://alerts.example/env-token"`, "https://alerts.example/'env-token", "env-token", "env-token://a", "https://alerts.example/" + strings.Repeat("a", 700)} {
		s := rig(t)
		withEnvAlert(t, s, alertSetting+"="+bad+"\n")
		if got := s.alertURL(); got != "" {
			t.Errorf("accepted %q", got)
		}
		for _, path := range []string{"/", "/?slot=0"} {
			page := exchange(s, "GET", path, "", "", "", nil).Body.String()
			for _, want := range []string{alertSetting, fmt.Sprintf("%d characters", len(bad)), "Expected one HTTPS address", "Correct that line"} {
				if !strings.Contains(page, want) {
					t.Errorf("%s with %q does not say %q", path, bad, want)
				}
			}
			// Beyond the scheme, no part of the address is shown: not even the start of its host.
			for _, part := range []string{"env-token", "env token", "https://a", "https://u", "https://l", "https://1", "http://a"} {
				if strings.Contains(page, part) {
					t.Errorf("%s shows %q of the address %q", path, part, bad)
				}
			}
		}
	}
	// The installer keeps a line that Compose would refuse as a comment. The page still says why nothing is sent.
	s := rig(t)
	withEnvAlert(t, s, alertAside+alertSetting+`="https://alerts.example/env-token`+"\n")
	page := exchange(s, "GET", "/", "", "", "", nil).Body.String()
	for _, want := range []string{"33 characters starting with a quote", "Expected one HTTPS address", "in place of the comment", "# Refused alert address:"} {
		if !strings.Contains(page, want) {
			t.Errorf("the refused comment does not say %q", want)
		}
	}
	if s.alertURL() != "" || strings.Contains(page, "env-token") {
		t.Error("the refused comment is used or shown")
	}
	s = rig(t)
	withEnvAlert(t, s, alertSetting+"="+envHook+"\n"+alertSetting+"="+envHook+"\n")
	page = exchange(s, "GET", "/", "", "", "", nil).Body.String()
	if s.alertURL() != "" || !strings.Contains(page, "appears 2 times") || !strings.Contains(page, "Keep one line") {
		t.Fatal("two lines for one setting are not explained")
	}
}
