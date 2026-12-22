//go:build linux

package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNoticeStatus(t *testing.T) {
	old := appPublicDir
	appPublicDir = t.TempDir()
	defer func() { appPublicDir = old }()
	now := time.Now().UTC()
	data := fmt.Sprintf(`{"checked":%q,"body":{"serial":1,"severity":"info","issued":%q,"expires":%q,"text":"Fixes are being deployed."}}`, now.Format(time.RFC3339), now.Add(-time.Hour).Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(appPublicDir, "notice.json"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--file", filepath.Join(appPublicDir, "missing")}
	for _, jsonOnly := range []bool{false, true} {
		if jsonOnly {
			args = append(args, "--json")
		}
		if got := captureMinerStdout(t, statusCLI, args); strings.Contains(got, "Fixes are being deployed.") == jsonOnly {
			t.Fatal(got)
		}
	}
}

// Exercise the installed verb and the real webhook encoder with an in-memory peer.
func TestNoticeWebhook(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "app"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app", "alerts.env"), []byte("DENDRA_MINER_ALERT_URL=https://example.invalid/private-destination\n"), 0600); err != nil {
		t.Fatal(err)
	}
	old, stdin := http.DefaultTransport, os.Stdin
	defer func() { http.DefaultTransport, os.Stdin = old, stdin }()
	for _, response := range []int{503, 200} {
		client, server := net.Pipe()
		http.DefaultTransport = &http.Transport{DialTLSContext: func(context.Context, string, string) (net.Conn, error) { return client, nil }}
		received := make(chan string, 1)
		go func() {
			defer server.Close()
			req, err := http.ReadRequest(bufio.NewReader(server))
			if err != nil {
				received <- ""
				return
			}
			body, _ := io.ReadAll(req.Body)
			req.Body.Close()
			received <- req.Header.Get("Idempotency-Key") + " " + string(body)
			fmt.Fprintf(server, "HTTP/1.1 %d reply\r\nContent-Length: 0\r\n\r\n", response)
		}()
		input, err := os.CreateTemp(root, "input")
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(input, `{"serial":8,"severity":"warning","text":"Fixes are being deployed."}`)
		input.Seek(0, 0)
		os.Stdin = input
		code := verbs["app-notice"]([]string{root})
		input.Close()
		client.Close()
		got := <-received
		if (code == 0) != (response == 200) || !strings.HasPrefix(got, "dendra-notice-8 ") || !strings.Contains(got, `"message":"Fixes are being deployed."`) || !strings.Contains(got, `"content":"Fixes are being deployed."`) || strings.Contains(got, "private-destination") {
			t.Fatalf("wrong delivery for HTTP %d", response)
		}
	}
}
