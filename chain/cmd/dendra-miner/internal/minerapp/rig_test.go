//go:build linux

package minerapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Simulate the installed slots without a Docker daemon or a chain.
func sampleRig(t *testing.T, n int, mixed bool) *server {
	s := rig(t)
	s.install.monitor.ttl = 10 * time.Second
	tip, _ := os.ReadFile(filepath.Join(s.install.root, "tip"))
	_, at := chainTip(decode(tip))
	root := s.install.root
	ids := make([]string, n)
	dirs := make(map[string]string)
	for k := range ids {
		ids[k] = fmt.Sprintf("GPU-%x", k)
	}
	for k, uuid := range ids {
		dir := root
		if k > 0 {
			dir = filepath.Join(root, "gpu", strconv.Itoa(k))
		}
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		name := fmt.Sprintf("atlas-g%d", k)
		dirs[fmt.Sprintf("%064x", k+1)] = dir
		put(t, dir, ".env", "DENDRA_SLOT_CARDS="+strings.Join(ids, ",")+"\nDENDRA_NETWORK=mainnet\nDENDRA_GPU_UUID="+uuid+"\nDENDRA_MINER_ID="+name+"\nDENDRA_MODEL_ENGINE=ollama\nDENDRA_APP_RELEASE=v1.0.7\nDENDRA_AUTO_UPDATE=1")
		judge, role := "off", "off"
		if k == 0 {
			judge, role = "on", "on"
		}
		put(t, dir, "dendra-miner.conf", "network=mainnet\nmodels=text-8gb\njudge="+judge)
		state, reg := "running", "registered"
		if mixed {
			switch k {
			case 1:
				reg = "deferred"
			case 2:
				state = "exited"
			case 3:
				state = "unreadable"
			}
		}
		put(t, dir, "inspect", fmt.Sprintf(`[{"Source":%q,"Destination":"/data/config/dendra-miner.conf"}]|["run","--id",%q]|%s`, filepath.Join(dir, "dendra-miner.conf"), name, state))
		now := time.Now().UTC()
		put(t, dir, "status", fmt.Sprintf(`{"schema":1,"written_at":%q,"blocks":{"identity":{"id":%q,"address":%q,"active_node":"https://node.invalid/rpc"},"registration":{"state":%q},"presence":{"result":"proven","at":%d},"judge":{"role":%q,"judge_declaration":{"read":{"declared":true}}},"models":{"state":"declared","declared":["text-8gb"]},"disk":[{"name":"miner state disk","state":"ok","measured":"28.00 GiB free (30064771072 bytes), 4 GiB required"}]}}`, now.Format(time.RFC3339), name, operator, reg, now.Unix(), role))
		put(t, dir, "hourly", fmt.Sprintf(`{"miner_id":%q,"generated_epoch":%d,"rc":0,"summary":{"ko":0,"unmeasured":0}}`, name, now.Unix()))
		put(t, dir, "record", fmt.Sprintf(`{"miner":{"miner_id":%q,"creator":%q,"operator":%q,"stake":"12345678"}}`, name, operator, operator))
	}
	put(t, filepath.Join(root, "bin"), "nvidia-smi", `#!/bin/sh
echo read >> "$RIG/sensors"
case "$*" in
 *uuid,name,temperature.gpu,power.draw,power.limit,utilization.gpu,memory.used,memory.total*)
 for id in $(sed -n 's/^DENDRA_SLOT_CARDS=//p' "$RIG/.env" | tr ',' ' '); do echo "$id, NVIDIA Atlas, 54, 100.25, 220, 0, 1111, 16384"; done;;
 *name,memory.total*) echo 'NVIDIA Atlas, 16384';;
 *temperature.gpu,power.draw,utilization.gpu*) echo '54, 100.25, 0, 1111, 16384';;
 *) exit 1;;
esac
`)
	s.install.run = func(ctx context.Context, a ...string) ([]byte, error) {
		args := strings.Join(a, " ")
		switch a[0] {
		case "ps":
			if a[len(a)-1] == listFormat {
				var lines []string
				for k := range ids {
					project := "dendra-miner-mainnet"
					if k > 0 {
						project += fmt.Sprintf("-g%d", k)
					}
					lines = append(lines, fmt.Sprintf("%064x|%s", k+1, project))
				}
				return []byte(strings.Join(lines, "\n")), nil
			}
			var k int
			if _, suffix, ok := strings.Cut(args, "project=dendra-miner-mainnet-g"); ok {
				fmt.Sscanf(suffix, "%d", &k)
			}
			return fmt.Appendf(nil, "%064x", k+1), nil
		case "inspect":
			if a[1] == "--type" {
				var lines []string
				for _, id := range a[5:] {
					raw, err := os.ReadFile(filepath.Join(dirs[id], "inspect"))
					if err != nil {
						return nil, err
					}
					name := settings(filepath.Join(dirs[id], ".env"))["DENDRA_MINER_ID"]
					lines = append(lines, id+"|/"+name+"-miner-1|2020-01-01T00:00:00Z|"+string(raw))
				}
				return []byte(strings.Join(lines, "\n")), nil
			}
			raw, err := os.ReadFile(filepath.Join(dirs[a[len(a)-1]], "inspect"))
			if err == nil && strings.Contains(a[2], "StartedAt") {
				raw = append(raw, "|2000-01-01T00:00:00Z"...)
			}
			return raw, err
		case "logs":
			return []byte("2026-01-01T10:00:00Z [daemon] starting\n2026-01-01T10:00:01Z job example refused after 3 counted failures: engine busy\n2026-01-01T10:00:03Z [kit-update] current\n"), nil
		case "exec":
			dir := dirs[a[1]]
			switch {
			case strings.Contains(args, "status --json"):
				return os.ReadFile(filepath.Join(dir, "status"))
			case strings.HasSuffix(args, " app-monitor"):
				hourly, err := os.ReadFile(filepath.Join(dir, "hourly"))
				role := "miner"
				if dir == root {
					role = "both"
				}
				status, _ := os.ReadFile(filepath.Join(dir, "status"))
				record, _ := os.ReadFile(filepath.Join(dir, "record"))
				miner, _ := json.Marshal(decode(record)["miner"])
				return fmt.Appendf(nil, `{"schema":1,"role":%q,"loaded":["atlas:8b"],"hourly":%s,"status":%s,"tip":%s,"miner":%s,"required":{"at_time":%d,"required_stake_udndr":"1000000"}}`, role, hourly, status, tip, miner, at.Unix()), err
			case strings.Contains(args, "status --hourly"):
				return os.ReadFile(filepath.Join(dir, "hourly"))
			case strings.Contains(args, "stake read"):
				return os.ReadFile(filepath.Join(dir, "stake-read"))
			case strings.Contains(args, "dendrad status"):
				return os.ReadFile(filepath.Join(root, "tip"))
			case strings.Contains(args, "get-miner"):
				return os.ReadFile(filepath.Join(dir, "record"))
			case strings.Contains(args, "required-stake"):
				return fmt.Appendf(nil, `{"at_time":%d,"required_stake_udndr":"1000000"}`, at.Unix()), nil
			case strings.Contains(args, "block-results"):
				return []byte(fmt.Sprintf(`{"height":"48","txs_results":null,"finalize_block_events":[{"type":"held_pay_paid","attributes":[{"key":"miner_id","value":"atlas-g0"},{"key":"recipient","value":%q},{"key":"amount_udndr","value":"9007199254740993"}]}]}`, operator)), nil
			}
		}
		return nil, errUnavailable
	}
	return s
}

func TestCardMemoryAdvice(t *testing.T) {
	s := sampleRig(t, 2, false)
	file := filepath.Join(s.install.root, "gpu", "1", "status")
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	doc := decode(raw)
	message := "Card 1 failed twice after reading 123456 bytes. Check cooling."
	doc["blocks"].(map[string]any)["card_memory"] = map[string]any{"message": message}
	raw, err = json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Dir(file), "status", string(raw))
	for _, path := range []string{"/", "/?slot=1", "/?slot=0"} {
		body := exchange(s, "GET", path, "", "", "", nil).Body.String()
		if strings.Contains(body, message) != (path != "/?slot=0") {
			t.Errorf("unexpected memory advice on %s", path)
		}
	}
}

func TestRigOverview(t *testing.T) {
	s := sampleRig(t, 4, true)
	body := exchange(s, "GET", "/", "", "", "", nil).Body.String()
	for _, want := range []string{"<h1>Rig</h1>", "1 of 4", "Working", "Warming", "Stopped", "Not read", "NVIDIA Atlas", "100 W", "220 W", "54 °C", "0%", "1.1 / 16 GB", "12.345678 DNDR", "1 DNDR", "301 W of 660 W</span><small>3 of 4 cards read", "/?view=status&amp;slot=3", "The miner is stopped."} {
		if !strings.Contains(body, want) {
			t.Errorf("rig missing %q", want)
		}
	}
	if strings.Contains(body, "300.75 W") {
		t.Error("partial watts shown as total")
	}
	detail := exchange(s, "GET", "/?slot=0", "", "", "", nil).Body.String()
	for _, want := range []string{"220 W", "12.345678 DNDR", "28.00 GiB free", "Judge role", "Miner controls", "First steps", "<summary>Presence</summary>"} {
		if !strings.Contains(detail, want) {
			t.Errorf("card missing %q", want)
		}
	}
}

func TestRigReaders(t *testing.T) {
	for _, n := range []int{1, 16} {
		s := sampleRig(t, n, false)
		run := s.install.run
		var active, peak, calls, slots atomic.Int32
		s.install.run = func(ctx context.Context, a ...string) ([]byte, error) {
			calls.Add(1)
			if a[0] == "exec" && a[len(a)-1] == "app-monitor" {
				slots.Add(1)
				if end, ok := ctx.Deadline(); !ok || time.Until(end) > 5*time.Second {
					t.Error("no card deadline")
				}
				x := active.Add(1)
				defer active.Add(-1)
				for old := peak.Load(); x > old && !peak.CompareAndSwap(old, x); old = peak.Load() {
				}
				time.Sleep(5 * time.Millisecond)
			}
			return run(ctx, a...)
		}
		start := time.Now()
		results := make(chan string, 2)
		for range 2 {
			go func() { results <- exchange(s, "GET", "/", "", "", "", nil).Body.String() }()
		}
		body, other := <-results, <-results
		elapsed := time.Since(start)
		sensors, _ := os.ReadFile(filepath.Join(s.install.root, "sensors"))
		size := len(body)
		for _, file := range []string{"app.js", "app.css"} {
			size += exchange(s, "GET", "/"+file, "", "", "", nil).Body.Len()
		}
		t.Logf("%d installed, two concurrent tabs: %v, %d bytes/page with assets, %d Docker calls and %d sensor calls", n, elapsed, size, calls.Load(), strings.Count(string(sensors), "read"))
		if slots.Load() != int32(n) || peak.Load() > 4 || n > 1 && peak.Load() < 2 || strings.Count(string(sensors), "read") != 1 || size > 80000 || !strings.Contains(body, fmt.Sprintf("%d of %d", n, n)) || !strings.Contains(other, fmt.Sprintf("%.0f W", float64(n)*100.25)) {
			t.Errorf("read %d slots, peak %d", slots.Load(), peak.Load())
		}
	}
}

func TestRepairCommands(t *testing.T) {
	s := sampleRig(t, 4, true)
	for _, tc := range []struct {
		slot          int
		command, need string
	}{
		{2, "docker start atlas-g2-miner-1", "running"},
		{3, "docker ps -a --filter label=com.docker.compose.project=dendra-miner-mainnet-g3", "one verified miner"},
		{1, "docker exec atlas-g1-miner-1 dendra-miner status --json", "registered"},
	} {
		body := exchange(s, "GET", fmt.Sprintf("/?slot=%d", tc.slot), "", "", "", nil).Body.String()
		for _, want := range []string{"<code>" + tc.command + "</code>", "Copy", "Read", "Needed", tc.need, "How to check"} {
			if !strings.Contains(body, want) {
				t.Errorf("g%d lacks %q", tc.slot, want)
			}
		}
	}
	s = rig(t)
	body := exchange(s, "GET", "/?slot=1", "", "", "", nil).Body.String()
	if !strings.Contains(body, "docker exec miner-b dendra-miner status --hourly") {
		t.Fatal("missing hourly check")
	}
}

func TestPayWindow(t *testing.T) {
	s := rig(t)
	credit(&s.install.history, 1, "dm1card-b", "3", map[int]uint64{0: 9007199254740993})
	body := exchange(s, "GET", "/?slot=1&view=earnings", "", "", "", nil).Body.String()
	for _, want := range []string{"Block 48", "Received</dt><dd>4.100001 DNDR", "Queued</dt><dd>0.600001 DNDR", "Credited to stake</dt><dd>3.200001 DNDR", "Returned to clients</dt><dd>0.800001 DNDR", "Pay forfeited</dt><dd>0.700001 DNDR", "Stake slashed</dt><dd>0.900001 DNDR", "<meter", "Mining rewards", "9007199254.740993 DNDR", "UTC"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Index(body, "<meter") > strings.Index(body, "Read block") {
		t.Error("chart after lookup")
	}
}

func TestExplainedLog(t *testing.T) {
	s := sampleRig(t, 1, false)
	orig := s.install.run
	s.install.run = func(ctx context.Context, a ...string) ([]byte, error) {
		if a[0] != "logs" {
			return orig(ctx, a...)
		}
		return []byte("2026-01-01T10:00:00Z job example refused after 3 counted failures: engine busy\n2026-01-01T10:00:01Z <script>hello</script>\n2026-01-01T10:00:02Z [kit-update] current\n2026-01-01T10:00:03Z Bearer abcD1234\n2026-01-01T10:00:04Z " + strings.Repeat("a", 64) + "\n2026-01-01T10:00:05Z " + strings.Repeat("z", 512)), nil
	}
	cookie, tab := login(t, s)
	for _, half := range [][2]string{{"", ""}, {cookie, ""}, {"", tab}, {cookie, strings.Repeat("0", 64)}} {
		b := exchange(s, "GET", "/?view=logs", "", half[0], half[1], nil).Body.String()
		if strings.Contains(b, "engine busy") || strings.Contains(b, "hello") || !strings.Contains(b, "data-locked") || !strings.Contains(b, "The miner stopped retrying this job") || !strings.Contains(b, "Service message.") {
			t.Error("original lines shown to a locked page")
		}
	}
	for filter, want := range map[string]string{"all": "&lt;script&gt;hello&lt;/script&gt;", "warnings": "The miner stopped retrying this job", "jobs": "refused after 3 counted failures", "updates": "[kit-update] current"} {
		b := exchange(s, "GET", "/?view=logs&filter="+filter, "", cookie, tab, nil).Body.String()
		if !strings.Contains(b, want) || strings.Contains(b, "abcD1234") || strings.Contains(b, strings.Repeat("a", 64)) || strings.Contains(b, strings.Repeat("z", 256)) || strings.Contains(b, "<script>hello") || filter != "all" && strings.Contains(b, "hello") || filter == "updates" && strings.Contains(b, "counted failures") {
			t.Errorf("unsafe or incomplete %s log", filter)
		}
	}
}

func TestBlockPayments(t *testing.T) {
	s := rig(t)
	root := s.install.root
	raw, _ := os.ReadFile(filepath.Join(root, "block"))
	d := decode(raw)
	for _, r := range d["finalize_block_events"].([]any) {
		e := r.(map[string]any)
		if e["type"] == "held_pay_queued" {
			e["attributes"] = append(e["attributes"].([]any), map[string]any{"key": "completion_time", "value": "1924992000"})
		}
	}
	raw, _ = json.Marshal(d)
	put(t, root, "block", string(raw))
	for range 2 {
		b := exchange(s, "GET", "/?slot=1&view=earnings", "", "", "", nil).Body.String()
		if !strings.Contains(b, "2031-01-01 00:00:00 UTC") || strings.Count(b, "Received</dt><dd>4.100001 DNDR") != 1 || strings.Contains(b, "8.200002 DNDR") {
			t.Error("wrong due date or repeated height counted twice")
		}
	}
	put(t, root, "block", strings.Replace(string(raw), "4100001", "18446744073709551616", 1))
	b := exchange(s, "GET", "/?slot=1&view=earnings", "", "", "", nil).Body.String()
	if !strings.Contains(b, "Received</dt><dd>Not read</dd>") || strings.Contains(b, "18446744073709.551616") {
		t.Error("out of range payment accepted")
	}
}

func TestConnectFromPhone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := rig(t).install.root
	if err := os.Mkdir(filepath.Join(root, "app-public"), 0700); err != nil {
		t.Fatal(err)
	}
	put(t, root, "app/fingerprint", strings.Repeat("AB", 32))
	put(t, root, "app/access-token", "private-value")
	if out, err := exec.Command("bash", "../../../../../deploy/app/install_app.sh", root).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	for _, url := range []string{"https://[fd01::42]:47860", "https://192.0.2.4:47860", "https://127.0.0.1:47860"} {
		put(t, root, "app-public/url", url)
		out, err := exec.Command(filepath.Join(home, ".local/bin/dendra"), "--connect").CombinedOutput()
		if err != nil || strings.Contains(string(out), "private-value") {
			t.Fatal("unsafe or unavailable connection guide")
		}
		for _, want := range []string{url, "SHA-256", strings.Repeat("AB", 32), "--token", "WSL", "loopback"} {
			if !strings.Contains(string(out), want) {
				t.Errorf("guide missing %q", want)
			}
		}
	}
}

func TestRigSamplesAndGaps(t *testing.T) {
	s := sampleRig(t, 1, false)
	put(t, s.install.root, "hourly", fmt.Sprintf(`{"miner_id":"atlas-g0","generated_epoch":%d,"rc":0,"checks":[{"id":"C2","state":"ok","measured":"caught up (its own flag), 3 block(s) behind the network (within 7)"}]}`, time.Now().Unix()))
	put(t, filepath.Join(s.install.root, "bin"), "nvidia-smi", "#!/bin/sh\necho 'GPU-0, Atlas, 50, N/A, 120, 0, 0, 2048'\n")
	b := exchange(s, "GET", "/?slot=0", "", "", "", nil).Body.String()
	for _, want := range []string{"3 block(s) behind the network", "Not read / 120 W", "0 / 2 GB"} {
		if !strings.Contains(b, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(b, ">Working<") {
		t.Error("missing sensor marked working")
	}

}

func TestRigChecksAndRecovery(t *testing.T) {
	s := sampleRig(t, 1, false)
	root := s.install.root
	run := s.install.run
	s.install.run = func(ctx context.Context, a ...string) ([]byte, error) {
		if a[len(a)-1] == "app-monitor" {
			raw, err := run(ctx, a...)
			if err != nil {
				return nil, err
			}
			doc := decode(raw)
			doc["required"] = map[string]int{"at_time": 1}
			return json.Marshal(doc)
		}
		if strings.Contains(strings.Join(a, " "), "required-stake") {
			return []byte(`{"at_time":1}`), nil
		}
		return run(ctx, a...)
	}
	if b := exchange(s, "GET", "/", "", "", "", nil).Body.String(); strings.Contains(b, "/ 0 DNDR") || strings.Contains(b, ">Working<") {
		t.Error("wrong time treated as a zero stake requirement")
	}
	raw, _ := os.ReadFile(filepath.Join(root, "status"))
	d := decode(raw)
	blocks := d["blocks"].(map[string]any)
	blocks["kit"] = map[string]any{"status": map[string]any{"kit_version": 7, "kit_read_at": time.Now().Unix()}, "floor": map[string]any{"below_floor": true, "floor_in_force": 10}}
	blocks["judge"].(map[string]any)["judge_memory"] = map[string]any{"resident": false}
	raw, _ = json.Marshal(d)
	put(t, root, "status", string(raw))
	s.install.monitor.invalidate()
	body := exchange(s, "GET", "/?slot=0", "", "", "", nil).Body.String()
	for _, want := range []string{"Judge model loaded</dt><dd>false", "Kit version</dt><dd>7", "Needed</dt><dd>10", "bash deploy/mainnet-miner/kit_update.sh --dir ", " --plan</code>"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, tc := range []struct{ state, cmd string }{{"paused", "docker unpause "}, {"dead", "docker inspect --format &#39;{{.State.Status}}&#39; "}} {
		put(t, root, "inspect", fmt.Sprintf(`[{"Source":%q,"Destination":"/data/config/dendra-miner.conf"}]|["run","--id","atlas-g0"]|%s`, filepath.Join(root, "dendra-miner.conf"), tc.state))
		s.install.monitor.invalidate()
		b := exchange(s, "GET", "/?slot=0", "", "", "", nil).Body.String()
		if !strings.Contains(b, "<code>"+tc.cmd+"atlas-g0-miner-1</code>") {
			t.Errorf("missing %s", tc.cmd)
		}
	}
}

func TestLogContinuations(t *testing.T) {
	s := sampleRig(t, 1, false)
	run := s.install.run
	s.install.run = func(ctx context.Context, a ...string) ([]byte, error) {
		if a[0] == "logs" {
			return []byte("2026-01-01T10:00:00Z recovery phrase:\n2026-01-01T10:00:01Z never repeat this\n2026-01-01T10:00:02Z [node] connected\n2026-01-01T10:00:03Z api_key=hidden\n2026-01-01T10:00:04Z [node] pwd=hunter\n"), nil
		}
		return run(ctx, a...)
	}
	cookie, tab := login(t, s)
	body := exchange(s, "GET", "/?view=logs", "", cookie, tab, nil).Body.String()
	if strings.Contains(body, "never repeat") || strings.Contains(body, "hunter") || strings.Contains(body, "api_key") || !strings.Contains(body, "[node] connected") {
		t.Error("private continuation exposed or next event lost")
	}
}

func TestLoadedModels(t *testing.T) {
	for _, tc := range []struct{ list, want string }{
		{`["atlas:8b"]`, "atlas:8b"}, {`[]`, "None"}, {`null`, "Not read"}, {`["good","<script>"]`, "Not read"},
	} {
		s := sampleRig(t, 1, false)
		orig := s.install.run
		s.install.run = func(ctx context.Context, a ...string) ([]byte, error) {
			if strings.Join(a, " ") == fmt.Sprintf("exec %064x %s app-monitor", 1, minerBin) {
				return []byte(fmt.Sprintf(`{"schema":1,"loaded":%s,"hourly":{"miner_id":"atlas-g0","rc":2}}`, tc.list)), nil
			}
			return orig(ctx, a...)
		}
		body := exchange(s, "GET", "/?slot=0", "", "", "", nil).Body.String()
		if !strings.Contains(body, "Models in engine memory</dt><dd>"+tc.want+"</dd>") || !strings.Contains(body, "Result</dt><dd>Incomplete</dd>") {
			t.Errorf("missing load state for %s", tc.list)
		}
	}
}

func TestFirstStepsAndStakeRepair(t *testing.T) {
	s := sampleRig(t, 2, false)
	dir := slotDir(s)
	put(t, dir, "record", fmt.Sprintf(`{"miner":{"miner_id":"atlas-g1","creator":%q,"operator":%q}}`, operator, operator))
	b := exchange(s, "GET", "/?slot=1", "", "", "", nil).Body.String()
	for _, want := range []string{"For your first payment", "Stake is below", "Read</dt><dd>0 DNDR", "Needed</dt><dd>1 DNDR", "docker exec atlas-g1-miner-1 dendra-miner stake read"} {
		if !strings.Contains(b, want) {
			t.Errorf("missing %q", want)
		}
	}
	put(t, filepath.Join(s.install.root, "bin"), "nvidia-smi", "#!/bin/sh\necho 'GPU-0, Atlas, 50, N/A, 120, 0, 0, 2048'\n")
	b = exchange(s, "GET", "/?slot=0", "", "", "", nil).Body.String()
	if strings.Contains(b, "No release in block") || !strings.Contains(b, "<code>nvidia-smi -L</code>") {
		t.Error("wrong first steps or missing GPU check")
	}
}

func TestRigFreshness(t *testing.T) {
	unread := sampleRig(t, 1, false)
	put(t, unread.install.root, "inspect", "unreadable")
	if got := exchange(unread, "GET", "/", "", "", "", nil).Body.String(); !strings.Contains(got, "Not read · 1 installed") {
		t.Error("unread rig counted as zero working cards")
	}
	s := sampleRig(t, 1, false)
	root := s.install.root
	raw, _ := os.ReadFile(filepath.Join(root, "status"))
	d := decode(raw)
	b := d["blocks"].(map[string]any)
	b["presence"].(map[string]any)["at"] = time.Now().Add(24 * time.Hour).Unix()
	raw, _ = json.Marshal(d)
	put(t, root, "status", string(raw))
	page := exchange(s, "GET", "/", "", "", "", nil).Body.String()
	if strings.Contains(page, ">Working<") || !strings.Contains(page, "clock") {
		t.Fatal("future proof accepted")
	}
}

func TestRigRegistrationRole(t *testing.T) {
	s := sampleRig(t, 1, false)
	run := s.install.run
	for _, role := range []string{"judge", "both", "", "other"} {
		var asked string
		s.install.run = func(ctx context.Context, args ...string) ([]byte, error) {
			line := strings.Join(args, " ")
			if strings.Contains(line, "required-stake") {
				asked = line
			}
			out, err := run(ctx, args...)
			if strings.HasSuffix(line, " app-monitor") {
				doc := decode(out)
				doc["role"] = role
				delete(doc, "status")
				return json.Marshal(doc)
			}
			return out, err
		}
		s.install.monitor.invalidate()
		for _, path := range []string{"/", "/?view=earnings"} {
			asked = ""
			b := exchange(s, "GET", path, "", "", "", nil).Body.String()
			if role == "judge" || role == "both" {
				if !strings.Contains(asked, "required-stake "+role+" ") {
					t.Errorf("wrong query for %s", role)
				}
			} else if asked != "" || strings.Contains(b, ">Working<") {
				t.Error(path, "assumed role")
			}
		}
	}
}

// The reading serves everybody, so the first reader may leave early.
func TestReaderHangsUp(t *testing.T) {
	s := sampleRig(t, 2, false)
	run := s.install.run
	s.install.run = func(ctx context.Context, a ...string) ([]byte, error) {
		select {
		case <-time.After(20 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return run(ctx, a...)
	}
	exchange(s, "GET", "/", "", "", "", func(r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		time.AfterFunc(5*time.Millisecond, cancel)
		*r = *r.WithContext(ctx)
	})
	if body := exchange(s, "GET", "/", "", "", "", nil).Body.String(); !strings.Contains(body, "2 of 2") {
		t.Fatal("a reader who left emptied the page of the next one")
	}
}

func TestLostCard(t *testing.T) {
	line := func(k int) string {
		return fmt.Sprintf("echo 'GPU-%d, NVIDIA Atlas, 54, 100.25, 220, 0, 1111, 16384'\n", k)
	}
	const lost = "echo 'Unable to determine the device handle for GPU0000:0B:00.0: GPU is lost.'\n"
	for script, want := range map[string]string{line(0) + lost + "exit 15\n": "1 of 2", line(0) + lost: "1 of 2", lost + "exit 15\n": "Not read"} {
		s := sampleRig(t, 2, false)
		put(t, filepath.Join(s.install.root, "bin"), "nvidia-smi", "#!/bin/sh\n"+script)
		body := exchange(s, "GET", "/", "", "", "", nil).Body.String()
		if !strings.Contains(body, want) || strings.Contains(body, "The installed graphics card was not seen") != (want == "1 of 2") || want == "1 of 2" && !strings.Contains(body, "1 of 2 cards read") {
			t.Errorf("wrong reading beside a lost card, want %s", want)
		}
	}
}

func TestSameMinerTwice(t *testing.T) {
	s := sampleRig(t, 2, false)
	dir := filepath.Join(s.install.root, "gpu", "1")
	raw, _ := os.ReadFile(filepath.Join(dir, "status"))
	put(t, dir, "status", strings.ReplaceAll(string(raw), "atlas-g1", "atlas-g0"))
	for slot := range 2 {
		credit(&s.install.history, slot, "atlas-g0", "0", map[int]uint64{0: 1000000})
	}
	r := s.install.rigView(context.Background()).Rig
	if r.Tiles[0].ID != "atlas-g0" || r.Tiles[1].ID != "atlas-g0" || r.Total != "1000000" || r.TotalRead != 1 {
		t.Fatalf("%s read from %d cards", r.Total, r.TotalRead)
	}
}

func TestReadAfterAction(t *testing.T) {
	s := sampleRig(t, 1, false)
	run := s.install.run
	reads := 0
	s.install.run = func(ctx context.Context, a ...string) ([]byte, error) {
		if a[0] == "ps" && a[len(a)-1] == listFormat {
			reads++
		}
		return run(ctx, a...)
	}
	cookie, tab := login(t, s)
	get := func() { exchange(s, "GET", "/", "", "", "", nil) }
	get()
	get()
	if reads != 1 {
		t.Fatalf("%d readings for two pages", reads)
	}
	exchange(s, "POST", "/action", `{"Verb":"restart","Slot":0,"CID":"x","Name":"atlas-g0","Confirm":true}`, cookie, tab, nil)
	reads = 0
	get()
	if reads != 1 {
		t.Fatal("the page shows the state before the action")
	}
}

func TestAbsentSlotAndUpdateRecord(t *testing.T) {
	s := sampleRig(t, 1, false)
	if err := os.Remove(filepath.Join(s.install.root, "kit-update.result")); err != nil {
		t.Fatal(err)
	}
	if b := exchange(s, "GET", "/", "", "", "", nil).Body.String(); !strings.Contains(b, "1 of 1") {
		t.Fatal("a rig without an update record reads as unread")
	}
	s.install.monitor.invalidate()
	put(t, s.install.root, "kit-update.result", "bad")
	if b := exchange(s, "GET", "/", "", "", "", nil).Body.String(); !strings.Contains(b, "Not read") {
		t.Fatal("an unreadable update record was taken for none")
	}
	s.install.run = func(_ context.Context, a ...string) ([]byte, error) {
		t.Errorf("command for an absent slot: %v", a)
		return nil, errUnavailable
	}
	for _, view := range []string{"earnings", "logs", "stake", "updates"} {
		if b := exchange(s, "GET", "/?slot=9&view="+view, "", "", "", nil).Body.String(); !strings.Contains(b, "No card is installed in this slot.") {
			t.Errorf("%s: absent slot not said", view)
		}
	}
}

// The kit's recovery after a Docker restart must not start a miner its owner stopped here.
func TestStopRequestIsKept(t *testing.T) {
	s := rig(t)
	c, tab := login(t, s)
	mark := filepath.Join(s.install.root, "app", "stopped-1")
	put(t, slotDir(s), ".env", "DENDRA_NETWORK=mainnet\nDENDRA_GPU=on\nDENDRA_GPU_UUID=GPU-b\nDENDRA_MINER_ID=card-b")
	put(t, slotDir(s), "dendra-miner.conf", "network=mainnet\njudge=off")
	for _, step := range []struct {
		state, verb string
		kept        bool
	}{
		{"running", "stop", true}, {"exited", "start", false}, {"running", "gpu-off", true}, {"exited", "gpu-on", false},
		{"exited", "gpu-off", true}, {"running", "gpu-on", false}, {"running", "stop", true}, {"exited", "restart", false},
	} {
		s.posts = budget{}
		put(t, slotDir(s), "state", step.state)
		r := exchange(s, "POST", "/action", cmd(step.verb), c, tab, nil)
		_, err := os.Lstat(mark)
		if r.Code != http.StatusNoContent || (err == nil) != step.kept {
			t.Fatalf("%s from %s: %d %q, kept %v", step.verb, step.state, r.Code, r.Body, err == nil)
		}
	}
	// Docker refuses the start: the owner's request stands.
	put(t, slotDir(s), "state", "running")
	if r := exchange(s, "POST", "/action", cmd("stop"), c, tab, nil); r.Code != http.StatusNoContent {
		t.Fatal(r.Code, r.Body)
	}
	docker := s.install.run
	s.install.run = func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] == "start" {
			return nil, errors.New("no")
		}
		return docker(ctx, args...)
	}
	s.posts = budget{}
	if r := exchange(s, "POST", "/action", cmd("start"), c, tab, nil); r.Code != http.StatusConflict {
		t.Fatal(r.Code)
	}
	if _, err := os.Lstat(mark); err != nil {
		t.Fatal("a refused start dropped the stop request")
	}
}

// The app reads the slot's settings for the kit's folder and, on a Windows PC, for the distribution: its commands
// run from any folder, and from PowerShell.
func TestPageCommandsNameTheKitAndTheDistribution(t *testing.T) {
	s := sampleRig(t, 4, true)
	dir := filepath.Join(s.install.root, "gpu", "2")
	raw, err := os.ReadFile(filepath.Join(dir, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	put(t, dir, ".env", string(raw)+"\nDENDRA_KIT_DIR=/srv/kit/deploy/mainnet-miner\nDENDRA_WSL_DISTRO=Ubuntu-24.04")
	target, err := s.install.target(context.Background(), 2)
	if err != nil {
		t.Fatal(err)
	}
	on := s.install.commands(target)
	for got, want := range map[string]string{
		on.Miner("stake read"): "wsl.exe -d Ubuntu-24.04 --exec docker exec dendra-miner-mainnet-g2-miner-1 dendra-miner stake read",
		on.Update("--plan"): "wsl.exe -d Ubuntu-24.04 --exec bash /srv/kit/deploy/mainnet-miner/kit_update.sh --dir " +
			filepath.Dir(s.install.root) + " --plan",
	} {
		if got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	}
	body := exchange(s, "GET", "/?slot=2", "", "", "", nil).Body.String()
	if want := "<code>wsl.exe -d Ubuntu-24.04 --exec docker start atlas-g2-miner-1</code>"; !strings.Contains(body, want) {
		t.Errorf("the page lacks %s", want)
	}
}

func TestRigShowsNodeDelay(t *testing.T) {
	s := sampleRig(t, 1, false)
	root := s.install.root
	data, err := os.ReadFile(filepath.Join(root, "status"))
	if err != nil {
		t.Fatal(err)
	}
	put(t, root, "status", strings.Replace(string(data), `"blocks":{`, `"blocks":{"local_node_sync":{"lag_blocks":"300000","age_seconds":"301","eta_seconds":"?"},`, 1))
	body := exchange(s, "GET", "/?slot=0", "", "", "", nil).Body.String()
	if !strings.Contains(body, "300000 blocks behind, last block 5 min old, estimated time left ?") {
		t.Fatal("node delay missing from the card")
	}
	for in, want := range map[string]string{"0": "0 s", "119": "119 s", "7199": "119 min", "7260": "2 h 1 min", "172800": "2 days 0 h", "?": "?", "": "?", "-4": "?"} {
		if got := readableSeconds(in); got != want {
			t.Errorf("%q reads %q, want %q", in, got, want)
		}
	}
}
