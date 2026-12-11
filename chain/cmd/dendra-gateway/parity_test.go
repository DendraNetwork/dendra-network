package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestAuditChainRecovers(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	bin := filepath.Join(dir, "dendrad")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write("exit 1")
	c := newChainClient(&config{chainRead: "cli"}, t.Logf)
	if id, err := c.chainID(); id != "" || err == nil {
		t.Fatal("expected an unreadable chain")
	}
	write(`echo '{"node_info":{"network":"audit-chain"}}'`)
	if id, err := c.chainID(); id != "audit-chain" || err != nil {
		t.Fatalf("recovered node still has chain ID %q", id)
	}
}

func TestAuditModelReceipt(t *testing.T) {
	g, engine := freeGateway(t, nil)
	const peer = "192.0.2.7:1234"
	token := takeToken(t, g, peer)
	status, doc := askFree(g, token, "text-8gb", peer)
	if status != 200 || !slices.Equal(engine.models, []string{"text-8gb"}) || doc["model"] != "text-8gb" {
		t.Fatalf("expected a successful job on the requested model: %v", doc)
	}
	meta := doc["dendra"].(map[string]any)
	for _, contract := range []map[string]any{meta, meta["served_as"].(map[string]any)} {
		if slices.Contains(contract["ignored_params"].([]any), any("model")) {
			t.Fatal("receipt labels the served model as ignored")
		}
	}
}

func TestAuditPrivateQuota(t *testing.T) {
	g, _ := freeGateway(t, nil)
	const address = "192.0.2.17"
	token := takeToken(t, g, address+":1")
	if status, _ := askFree(g, token, "text-8gb", address+":1"); status != 200 {
		t.Fatalf("expected a local fixture answer, got %d", status)
	}
	doc, err := os.ReadFile(g.cfg.quotaFile)
	if err != nil || len(doc) == 0 {
		t.Fatal("missing quota checkpoint", err)
	}
	if bytes.Contains(doc, []byte(address)) {
		t.Fatal("quota checkpoint contains the client address")
	}
}

func TestLegacyQuotaMigration(t *testing.T) {
	const address = "192.0.2.17"
	const network = "v6:2001:db8::/48"
	const account = "acct:0123456789ab|"
	const token = "tok:0123456789abcdef0123456789abcdef"
	salt := bytes.Repeat([]byte{7}, 32)
	path := filepath.Join(t.TempDir(), "quota.json")
	open := func() *quotaState {
		q := newQuotaState(path, 100, 50, t.Logf)
		q.salt = salt
		return q
	}
	day := today()
	total, spent := int64(11), int64(3)
	legacy := quotaFileDoc{Day: &day, Glob: &total, Spent: &spent,
		IP:       map[string]int64{address: 6, account + address: 5, "ip:v4:" + address: 2, token: 2},
		Open:     map[string]int64{account + address: 5},
		Issued:   map[string]int64{"b:v4:" + address: 2, "n:" + network: 1},
		Inflight: map[string]inflightRec{"q1": {Day: day, Udndr: 7}},
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	// An unwritable replacement cannot open a new budget or destroy the original.
	if err := os.Mkdir(path+".tmp", 0700); err != nil {
		t.Fatal(err)
	}
	if err := open().load(); err == nil {
		t.Fatal("failed migration was accepted")
	}
	read := func() []byte {
		doc, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}
	if !bytes.Equal(raw, read()) {
		t.Fatal("original checkpoint changed on failure")
	}
	if err := os.Remove(path + ".tmp"); err != nil {
		t.Fatal(err)
	}
	var first []byte
	for n := 0; n < 2; n++ {
		q := open()
		if err := q.load(); err != nil {
			t.Fatal(err)
		}
		key := q.privateKey(address)
		if q.glob != 100 || q.ip[key] != 6 || q.ip[account+key] != 50 || q.spent != 10 ||
			q.ip["ip:"+q.privateKey("v4:"+address)] != 2 || q.ip[token] != 2 ||
			q.issued["b:"+q.privateKey("v4:"+address)] != 2 || q.issued["n:"+q.privateKey(network)] != 1 {
			t.Fatal("migration lost counters or settled the reservation twice")
		}
		doc := read()
		if bytes.Contains(doc, []byte(address)) || bytes.Contains(doc, []byte("2001:db8")) {
			t.Fatal("the migrated quota contains an address")
		}
		if n == 1 && !bytes.Equal(doc, first) {
			t.Fatal("migration rewrote the tagged checkpoint")
		}
		first = doc
	}
	q := open()
	q.salt = bytes.Repeat([]byte{8}, 32)
	if err := q.load(); err == nil || !bytes.Equal(read(), first) {
		t.Fatal("a different salt reopened the quota")
	}
}

func TestAuditFailedStatusOutput(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	writeStatus := func(id, exit string) {
		t.Helper()
		status := "#!/bin/sh\necho '{\"node_info\":{\"network\":\"" + id + "\"}}'\nexit " + exit + "\n"
		if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(status), 0700); err != nil {
			t.Fatal(err)
		}
	}
	client := newChainClient(&config{chainRead: "cli"}, t.Logf)
	writeStatus("stale", "1")
	if id, err := client.chainID(); id != "" || err == nil {
		t.Errorf("failed status supplied chain ID %q (%v)", id, err)
	}
	if id, _, err := resolveChainID(&config{chainIDEnv: "declared"}, networkFromStatus(&config{})); err != nil || id != "declared" {
		t.Errorf("failed status overrode the declared chain: %q, %v", id, err)
	}
	writeStatus("recovered", "0")
	if id, err := client.chainID(); id != "recovered" || err != nil {
		t.Fatalf("recovered status returned %q, %v", id, err)
	}
	if _, _, err := resolveChainID(&config{chainIDEnv: "declared"}, networkFromStatus(&config{})); err == nil {
		t.Fatal("declared chain disagrees with a successful status")
	}
}

func TestAuditDeclaredChainRecovery(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	writeStatus := func(id, exit string) {
		t.Helper()
		script := "#!/bin/sh\necho '{\"node_info\":{\"network\":\"" + id + "\"}}'\nexit " + exit + "\n"
		if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	c := newChainClient(&config{chainIDEnv: "expected", chainRead: "cli"}, t.Logf)
	writeStatus("other", "1")
	if id, err := c.chainID(); id != "expected" || err != nil {
		t.Fatal("declaration unavailable during outage", id, err)
	}
	writeStatus("other", "0")
	if id, err := c.chainID(); id != "" || err == nil {
		t.Fatalf("recovered node disagrees with cached declaration: %q, %v", id, err)
	}
	writeStatus("expected", "0")
	if id, err := c.chainID(); id != "expected" || err != nil {
		t.Fatal("confirmed chain unavailable", id, err)
	}
	writeStatus("other", "0")
	if id, err := c.chainID(); id != "expected" || err != nil {
		t.Fatal("confirmed identity was not cached", id, err)
	}
}
