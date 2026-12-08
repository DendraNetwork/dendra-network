package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const freeTestAddress = "203.0.113.7:4000"
const freeTestChat = `{"model":"text-8gb","messages":[{"role":"user","content":"hi"}]}`

func freeProof(t *testing.T, g *gateway, remote string) string {
	t.Helper()
	status, doc := serveFree(g, "GET", "/v1/free/challenge", "", remote, nil)
	if status != 200 {
		t.Fatalf("challenge status: %d", status)
	}
	challenge := doc["challenge"].(string)
	return fmt.Sprintf(`{"challenge":%q,"nonce":%q}`, challenge, solve(t, challenge, int(doc["bits"].(float64))))
}

func issueFreeKey(t *testing.T, g *gateway, remote string) (int, map[string]any) {
	t.Helper()
	return serveFree(g, "POST", "/v1/free/key", freeProof(t, g, remote), remote, nil)
}

func takeFreeKey(t *testing.T, g *gateway, remote string) string {
	t.Helper()
	status, doc := issueFreeKey(t, g, remote)
	key, _ := doc["key"].(string)
	if status != 200 || !strings.HasPrefix(key, "sk-dendra-") {
		t.Fatalf("key issuance status %d, code %s", status, errCode(doc))
	}
	return key
}

func freeBearer(g *gateway, key, remote, body string) (int, map[string]any) {
	return serveFree(g, "POST", "/v1/chat/completions", body, remote, map[string]string{"Authorization": "Bearer " + key})
}

func restartFreeGateway(t *testing.T, g *gateway) *gateway {
	t.Helper()
	next := newGateway(g.cfg, g.logf)
	next.jobs, next.filter, next.gwAddr = g.jobs, g.filter, g.gwAddr
	next.quota.now = g.quota.now
	if err := next.quota.load(); err != nil {
		t.Fatal(err)
	}
	return next
}

func TestLongFreeKeyLifecycle(t *testing.T) {
	g, _ := freeGateway(t, nil)
	now := time.Now()
	status, doc := issueFreeKey(t, g, freeTestAddress)
	key, _ := doc["key"].(string)
	if status != 200 || !strings.HasPrefix(key, "sk-dendra-") {
		t.Fatalf("key issuance status %d, code %s", status, errCode(doc))
	}
	expiry, err := time.Parse(time.RFC3339, doc["expires_at"].(string))
	wantExpiry := now.Add(90 * 24 * time.Hour)
	if err != nil || expiry.Before(wantExpiry.Add(-time.Second)) || expiry.After(wantExpiry.Add(5*time.Second)) {
		t.Fatalf("key expiry %v, want 90 days", expiry)
	}
	trial := takeToken(t, g, freeTestAddress)
	g = restartFreeGateway(t, g)
	if status, _ := freeBearer(g, key, freeTestAddress, freeTestChat); status != 200 {
		t.Fatalf("key after restart: %d", status)
	}
	for label, invalid := range map[string]string{
		"trial from the previous process": trial,
		"oversize":                        key + strings.Repeat("x", 8000),
		"forged expiry":                   strings.Replace(key, fmt.Sprint(expiry.Unix()), fmt.Sprint(expiry.Unix()-86400), 1),
	} {
		if status, _ := freeBearer(g, invalid, freeTestAddress, freeTestChat); status != 401 {
			t.Errorf("%s status %d, want 401", label, status)
		}
	}
	g.trial.now = func() time.Time { return expiry }
	if status, _ := freeBearer(g, key, freeTestAddress, freeTestChat); status != 401 {
		t.Fatalf("key at expiry: %d", status)
	}
	g.trial.now = time.Now
	path := filepath.Join(filepath.Dir(g.cfg.quotaFile), "free-key.seal")
	info, err := os.Stat(path)
	if err != nil || info.Size() != 32 || info.Mode().Perm() != 0600 {
		t.Fatalf("seal metadata: %v, %v", info, err)
	}
	seal, err := readFreeKeySeal(path)
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Split(strings.TrimPrefix(key, freeKeyPrefix), ".")[0]
	paddedExpiry := strings.Repeat("0", 200) + fmt.Sprint(expiry.Unix())
	oversize := freeKeyPrefix + id + "." + paddedExpiry + "." + freeKeyMAC(seal, id, paddedExpiry)
	if status, _ := freeBearer(g, oversize, freeTestAddress, freeTestChat); status != 401 {
		t.Errorf("oversize key with a valid seal: %d", status)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if status, _ := freeBearer(g, key, freeTestAddress, freeTestChat); status != 401 {
		t.Fatalf("key after seal deletion: %d", status)
	}
	g = restartFreeGateway(t, g)
	if status, _ := freeBearer(g, key, freeTestAddress, freeTestChat); status != 401 {
		t.Fatalf("key after seal replacement: %d", status)
	}
	newKey := takeFreeKey(t, g, freeTestAddress)
	if status, _ := freeBearer(g, newKey, freeTestAddress, freeTestChat); status != 200 {
		t.Fatalf("key under the replacement seal: %d", status)
	}
}

func TestLongFreeKeyIssuanceRequiresBothCaps(t *testing.T) {
	for _, missing := range []string{"DENDRA_FREE_KEYS_IP", "DENDRA_FREE_KEYS_NET48"} {
		t.Run(missing, func(t *testing.T) {
			env := map[string]string{"DENDRA_FREE_KEYS_IP": "1", "DENDRA_FREE_KEYS_NET48": "1"}
			env[missing] = ""
			g, _ := freeGateway(t, env)
			if msg := checkFreeBudget(g.cfg); msg != "" {
				t.Fatalf("the trial budget refused to start: %s", msg)
			}
			trial := takeToken(t, g, freeTestAddress)
			if status, doc := issueFreeKey(t, g, freeTestAddress); status != 503 || errCode(doc) != "free_key_unavailable" {
				t.Errorf("missing %s: key issuance returned %d, code %s", missing, status, errCode(doc))
			}
			if status, _ := freeBearer(g, trial, freeTestAddress, freeTestChat); status != 200 {
				t.Errorf("existing trial token returned %d", status)
			}
		})
	}
}

func TestLongFreeKeyCapsRejectInvalidValues(t *testing.T) {
	for _, name := range []string{"DENDRA_FREE_KEYS_IP", "DENDRA_FREE_KEYS_NET48"} {
		for _, raw := range []string{"0", "-1", "many", "9223372036854775808"} {
			cfg := config{}
			if err := loadFreeBudget(&cfg, envReader(map[string]string{"DENDRA_FREE_UDNDR_DAY": "100", name: raw})); err == nil {
				t.Errorf("accepted %s=%s", name, raw)
			}
		}
	}
}

func TestLongFreeKeySealRejectsExistingBadFiles(t *testing.T) {
	for _, kind := range []string{"wrong-size", "unreadable", "shared", "symlink", "dangling"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path, target := filepath.Join(dir, "seal"), filepath.Join(dir, "target")
			switch kind {
			case "wrong-size":
				if err := os.WriteFile(path, []byte("short"), 0600); err != nil {
					t.Fatal(err)
				}
			case "unreadable":
				if err := os.WriteFile(path, make([]byte, 32), 0000); err != nil {
					t.Fatal(err)
				}
			case "shared":
				if err := os.WriteFile(path, make([]byte, 32), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0640); err != nil {
					t.Fatal(err)
				}
			case "symlink", "dangling":
				if kind == "symlink" {
					if err := os.WriteFile(target, make([]byte, 32), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			g, _ := freeGateway(t, map[string]string{"DENDRA_FREE_KEY_SEAL_FILE": path})
			if status, doc := issueFreeKey(t, g, freeTestAddress); status != 503 || errCode(doc) != "free_key_unavailable" {
				t.Errorf("issuance status %d, code %s", status, errCode(doc))
			}
			if status, _ := askFree(g, takeToken(t, g, freeTestAddress), "text-8gb", freeTestAddress); status != 200 {
				t.Errorf("trial chat status %d", status)
			}
			after, err := os.Lstat(path)
			if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() || before.Size() != after.Size() {
				t.Fatal("the gateway changed the invalid seal")
			}
		})
	}
}

func TestLongFreeKeyConcurrentFirstStart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "seal")
	base, _ := freeGateway(t, nil)
	const starts = 12
	var gateways [starts]*gateway
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range gateways {
		go func() {
			defer wg.Done()
			cfg := *base.cfg
			cfg.env = envReader(map[string]string{"DENDRA_FREE_KEY_SEAL_FILE": path})
			cfg.quotaFile = filepath.Join(dir, fmt.Sprintf("quota-%d.json", i))
			<-start
			g := newGateway(&cfg, base.logf)
			g.jobs, g.filter, g.gwAddr = base.jobs, nil, base.gwAddr
			gateways[i] = g
		}()
	}
	wg.Add(starts)
	close(start)
	wg.Wait()
	key := takeFreeKey(t, gateways[0], freeTestAddress)
	for i, g := range gateways {
		if status, _ := freeBearer(g, key, freeTestAddress, freeTestChat); status != 200 {
			t.Errorf("gateway %d uses a different seal: status %d", i, status)
		}
	}
	// A process that observed an absent seal before the winner linked it must keep the winner's file.
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := createFreeKeySeal(path); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("late publication replaced the first seal")
	}
}

func TestLongFreeKeyProofCannotCrossRoutes(t *testing.T) {
	for _, first := range []string{"key", "token"} {
		t.Run(first, func(t *testing.T) {
			g, _ := freeGateway(t, nil)
			second := "key"
			if first == second {
				second = "token"
			}
			body := freeProof(t, g, freeTestAddress)
			if status, doc := serveFree(g, "POST", "/v1/free/"+first, body, freeTestAddress, nil); status != 200 {
				t.Fatalf("first redemption: %d, code %s", status, errCode(doc))
			}
			for _, route := range []string{second, first} {
				if status, doc := serveFree(g, "POST", "/v1/free/"+route, body, freeTestAddress, nil); status != 400 || errCode(doc) != "invalid_proof" {
					t.Errorf("replay on /%s: %d, code %s", route, status, errCode(doc))
				}
			}
		})
	}
}

func TestLongFreeKeyIssuanceQuotas(t *testing.T) {
	g, _ := freeGateway(t, map[string]string{"DENDRA_FREE_KEYS_IP": "1", "DENDRA_FREE_KEYS_NET48": "2"})
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(time.Hour)
	g.quota.now = func() time.Time { return now }
	ip := "[2001:db8:20:1::1]:4000"
	takeFreeKey(t, g, ip)
	takeToken(t, g, ip)
	g = restartFreeGateway(t, g)
	for _, remote := range []string{"[2001:db8:20:1::9]:4000", "[2001:db8:20:3::1]:4000"} {
		if remote == "[2001:db8:20:3::1]:4000" {
			takeFreeKey(t, g, "[2001:db8:20:2::1]:4000")
		}
		if status, doc := issueFreeKey(t, g, remote); status != 429 || errCode(doc) != "free_keys_exhausted" {
			t.Errorf("issuance from %s: %d, code %s", remote, status, errCode(doc))
		}
	}
	takeFreeKey(t, g, "[2001:db8:21:1::1]:4000")
	now = now.Add(24 * time.Hour)
	takeFreeKey(t, g, ip)
}

func TestLongFreeKeyAllowanceAcrossAddresses(t *testing.T) {
	g, stub := freeGateway(t, map[string]string{"DENDRA_FREE_TOK_IP": "40"})
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(time.Hour)
	g.quota.now = func() time.Time { return now }
	key := takeFreeKey(t, g, freeTestAddress)
	if status, _ := freeBearer(g, key, freeTestAddress, freeTestChat); status != 200 {
		t.Fatalf("first question status %d", status)
	}
	raw, err := os.ReadFile(g.cfg.quotaFile)
	id := strings.Split(strings.TrimPrefix(key, "sk-dendra-"), ".")[0]
	if err != nil || strings.Contains(string(raw), id) || strings.Contains(string(raw), "203.0.113.7") ||
		!strings.Contains(string(raw), freeKeyUsagePrefix+g.quota.privateKey(id)) {
		t.Fatal("quota checkpoint contains a clear credential or address, or could not be read")
	}
	g = restartFreeGateway(t, g)
	const other = "203.0.113.8:4000"
	if status, doc := freeBearer(g, key, other, freeTestChat); status != 429 || errCode(doc) != "quota_exhausted" || stub.callCount() != 1 {
		t.Fatalf("shared key across addresses: %d, code %s, %d jobs", status, errCode(doc), stub.callCount())
	}
	second := takeFreeKey(t, g, other)
	if status, _ := freeBearer(g, second, freeTestAddress, freeTestChat); status != 429 {
		t.Errorf("second key bypassed address quota: status %d", status)
	}
	now = now.Add(24 * time.Hour)
	if status, _ := freeBearer(g, key, other, freeTestChat); status != 200 {
		t.Errorf("next day's key allowance: status %d", status)
	}
}

func TestLongFreeKeyQuotaCapacityAndPreviousCheckpoint(t *testing.T) {
	g, stub := freeGateway(t, map[string]string{"DENDRA_FREE_TOKENS_IP": "1"})
	day := g.quota.today()
	bucket, _ := addressBucket(freeTestAddress)
	prior := fmt.Sprintf(`{"key_id":%q,"day":%q,"glob":0,"ip":{},"open":{},"spent_udndr":731,"issued":{%q:1}}`,
		g.quota.keyID(), day, "b:"+g.quota.privateKey(bucket))
	if err := os.WriteFile(g.cfg.quotaFile, []byte(prior), 0600); err != nil {
		t.Fatal(err)
	}
	g = restartFreeGateway(t, g)
	if spent, _, _, _ := g.quota.budgetState(); spent != 731 {
		t.Fatalf("old checkpoint spending: %d", spent)
	}
	if status, doc := serveFree(g, "POST", "/v1/free/token", freeProof(t, g, freeTestAddress), freeTestAddress, nil); status != 429 || errCode(doc) != "trial_tokens_exhausted" {
		t.Fatalf("old checkpoint trial issuance: %d, code %s", status, errCode(doc))
	}
	key := takeFreeKey(t, g, freeTestAddress)
	existing := takeFreeKey(t, g, freeTestAddress)
	existingID := strings.Split(strings.TrimPrefix(existing, freeKeyPrefix), ".")[0]
	g.quota.ip[freeKeyUsagePrefix+g.quota.privateKey(existingID)] = 1
	for i := range maxFreeKeyUsage - 1 {
		g.quota.ip[freeKeyUsagePrefix+g.quota.privateKey(fmt.Sprint(i))] = 1
	}
	if !g.quota.save() {
		t.Fatal("could not save the full checkpoint")
	}
	g = restartFreeGateway(t, g)
	if status, doc := freeBearer(g, key, freeTestAddress, freeTestChat); status != 429 || errCode(doc) != "quota_exhausted" || stub.callCount() != 0 {
		t.Fatalf("full key allowance table: %d, code %s, %d jobs", status, errCode(doc), stub.callCount())
	}
	if status, _ := freeBearer(g, existing, freeTestAddress, freeTestChat); status != 200 {
		t.Errorf("existing counter in a full table: %d", status)
	}
	nextDay := nextUTCMidnight(g.quota.now())
	g.quota.now = func() time.Time { return nextDay }
	if status, _ := freeBearer(g, key, freeTestAddress, freeTestChat); status != 200 {
		t.Errorf("key allowance table after rollover: %d", status)
	}
}

// The key table counts a key once its question is admitted, and gives the place back when the question
// cost nothing. The counter's prefix stays one the previous gateway reads.
func TestLongFreeKeyTableCount(t *testing.T) {
	if !strings.HasPrefix(freeKeyUsagePrefix, "tok:") {
		t.Errorf("an older gateway does not read %q and would close the free tier for the day", freeKeyUsagePrefix)
	}
	g, stub := freeGateway(t, nil)
	first, second := takeFreeKey(t, g, freeTestAddress), takeFreeKey(t, g, freeTestAddress)
	for range 2 {
		if status, _ := freeBearer(g, first, freeTestAddress, freeTestChat); status != 200 || g.quota.keyUsage != 1 {
			t.Fatalf("answered question: status %d, %d keys counted", status, g.quota.keyUsage)
		}
	}
	g.jobs = freeClientStub{stub, func(_, _ string, _ int64, meter *txMeter) (*jobResult, error) {
		meter.add(txRecord{sub: "open-job", class: txNotSent})
		return nil, &openJobRefusal{errors.New("opening refused"), "no_covering_miner", "opening refused"}
	}}
	if status, _ := freeBearer(g, second, freeTestAddress, freeTestChat); status != 502 || g.quota.keyUsage != 1 {
		t.Fatalf("question refused at no cost: status %d, %d keys counted", status, g.quota.keyUsage)
	}
}
