package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestTheVerbsOfTheWebSearch(t *testing.T) {
	for _, name := range []string{"searcher", "search-door", "search-tool", "search-pod"} {
		if verbs[name] == nil || !verbsWithoutNetwork[name] {
			t.Errorf("%s is not a verb, or wants the network of a miner", name)
		}
	}
	var out, said bytes.Buffer
	for _, args := range [][]string{{"--card", "2"}, {"something"}, {"status", "something"}} {
		if code := searcherCLI(args, &out, &said); code != exitRefused {
			t.Errorf("%v: code %d", args, code)
		}
	}
	if code := searchDoorCLI([]string{"something"}, &out, &said); code != exitRefused {
		t.Error("search-door with an argument: code", code)
	}
	if code := searcherCLI([]string{"--help"}, &out, &said); code != 0 {
		t.Error("--help: code", code)
	}
	for _, want := range []string{"-machines", "GeoNames", "https://creativecommons.org/licenses/by/4.0/"} {
		if !strings.Contains(said.String(), want) {
			t.Errorf("the help lacks %s: %s", want, said.String())
		}
	}
	if strings.Contains(said.String(), "something") {
		t.Error("an argument is printed:", said.String())
	}
	dir := t.TempDir()
	said.Reset()
	if code := searcherCLI([]string{"--cards", "0", "--state", dir}, &out, &said); code != exitUnproven || !strings.Contains(said.String(), "--cards is 0") {
		t.Error("no card:", code, said.String())
	}
	if code := searcherCLI([]string{"status", "--ask", filepath.Join(dir, "none")}, &out, &said); code != exitUnproven {
		t.Error("the status of a searcher that does not run: code", code)
	}
}

// The two programs run as the kit starts them, then stop when they are told to.
func TestTheSearcherStartsAndStops(t *testing.T) {
	dir, err := os.MkdirTemp("", "search")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	at := func(name string) string { return filepath.Join(dir, name) }
	var doorOut, doorSaid, out, said bytes.Buffer
	codes := make(chan int, 2)
	go func() {
		codes <- searchDoorCLI([]string{"--open", at("open"), "--lease", at("lease"), "--engines", at("engines")}, &doorOut, &doorSaid)
	}()
	go func() {
		codes <- searcherCLI([]string{"--ask", at("ask"), "--door", at("open"), "--state", dir, "--cards", "3", "--machines", "7"}, &out, &said)
	}()
	var status bytes.Buffer
	for end := time.Now().Add(5 * time.Second); searcherCLI([]string{"status", "--ask", at("ask")}, &status, &bytes.Buffer{}) != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no status within 5 s")
		}
		status.Reset()
	}
	for _, want := range []string{`"cards": 3`, `"machines": 7`, `"name": "wikipedia"`} {
		if !strings.Contains(status.String(), want) {
			t.Errorf("the status lacks %s: %s", want, status.String())
		}
	}
	for _, name := range []string{"open", "lease", "engines"} {
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(at(name)); err == nil {
				break
			} else if time.Now().After(end) {
				t.Fatal("the door has no", name)
			}
		}
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		select {
		case code := <-codes:
			if code != 0 {
				t.Error("stopped with code", code, said.String(), doorSaid.String())
			}
		case <-time.After(5 * time.Second):
			t.Fatal("still running after it was told to stop")
		}
	}
	if code := searcherCLI([]string{"receipts", "--state", dir}, &out, &said); code != 0 {
		t.Error("receipts: code", code, said.String())
	}
}
