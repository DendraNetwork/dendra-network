package workmodel

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// This is the decision in the released kit. Keep it independent of the catalog.
func TestReleasedCards(t *testing.T) {
	script := `. "$1"
[ "$(kit_smallest_card_mb)" = 8029 ] || exit 1
for ((i=0;i<=200000;i++)); do kit_model_for_mb "$i" || echo -; done`
	raw, err := exec.Command("bash", "-c", script, "_", "../../../../../deploy/mainnet-miner/hardware-policy.sh").Output()
	if err != nil {
		t.Fatal(err)
	}
	rows := strings.Fields(string(raw))
	if len(rows) != 200001 {
		t.Fatal(len(rows))
	}
	for i, got := range rows {
		want := ""
		switch {
		case i >= 48170:
			want = "text-48gb"
		case i >= 32113:
			want = "text-32gb"
		case i >= 24085:
			want = "text-24gb"
		case i >= 12043:
			want = "text-12gb"
		case i >= 8029:
			want = "text-8gb"
		}
		if got == "-" {
			got = ""
		}
		if modelFor(int64(i)) != want || got != want {
			t.Fatalf("%d MiB: Go %q, shell %q, want %q", i, modelFor(int64(i)), got, want)
		}
	}
}

func TestReadableCard(t *testing.T) {
	d := Decision{Pressure: true, ceiling: 13000, available: 6100}
	msg := Display(d.Notice())
	for _, part := range []string{"6100", "9000", "Gemma 4 12B", "Close"} {
		if !strings.Contains(msg, part) {
			t.Fatal(msg)
		}
	}
	if strings.Contains(msg, "text-") || strings.Contains(msg, "belongs") {
		t.Fatal(msg)
	}
}

func TestRolloutReceipt(t *testing.T) {
	old := Lookup("text-12gb")
	next := old
	next.ID = "gemma-4-12b"
	next.SHA = strings.Repeat("a", 64)
	original := catalog
	catalog = append(catalog, next)
	defer func() { catalog = original }()
	const row = "GPU-11111111-2222-3333-4444-555555555555 13000 12000"
	dir := t.TempDir()
	now := time.Unix(20000*86400, 0)
	reg := Schedule{Height: 10, Models: []Registration{{ID: old.ID, SHA: old.SHA, Activate: 1, Sunset: 110}, {ID: next.ID, SHA: next.SHA, Activate: 20, Replaces: old.ID}}}
	sample := func(installed, ready, want, fetch string) {
		t.Helper()
		d, err := (Rollout{Schedule: reg, Installed: installed, Ready: ready}).UpdateBudget(dir, strings.NewReader(row), installed == "", now, "")
		if err != nil || d.Model != want || d.Fetch != fetch || Read(dir, "", now).Model != want {
			t.Fatalf("height %d: %+v, %v, receipt %+v", reg.Height, d, err, Read(dir, "", now))
		}
	}
	// Without a registry a new card gets no model, and the cause is the registry. A working one keeps its own.
	if d, err := (Rollout{}).UpdateBudget(t.TempDir(), strings.NewReader(row), true, now, ""); !errors.Is(err, ErrRegistry) || d.Model != "" {
		t.Fatalf("a first install without a registry: %+v, %v", d, err)
	}
	sample("", "", old.ID, "")
	sample(old.ID, "", old.ID, next.ID)
	reg.Height = 79
	sample(old.ID, "", old.ID, next.ID)
	preview := Rollout{Schedule: reg, Installed: old.ID, Ready: next.ID, Preview: true}
	d, err := preview.UpdateBudget(dir, strings.NewReader(row), false, now, old.ID)
	if err != nil || d.Model != next.ID || Read(dir, "", now).Model != old.ID {
		t.Fatalf("the updater changed the receipt before the jury finished: %+v %v", d, err)
	}
	sample(old.ID, next.ID, next.ID, "")
	reg.Height = 20
	sample("", "", next.ID, "")
	reg.Height = 15
	sample(next.ID, "", next.ID, "")
	complete := reg.Models
	reg.Models = reg.Models[:1]
	sample(next.ID, "", next.ID, "")
	reg.Models = complete
	reg.Height = 0
	sample(next.ID, "", next.ID, "")
	reg.Height = 111
	sample(old.ID, next.ID, next.ID, "")
	reg.Models[1].SHA = old.SHA
	sample(next.ID, "", next.ID, "")
	if _, err := (Rollout{Schedule: reg}).UpdateBudget(t.TempDir(), strings.NewReader(row), true, now, ""); err == nil {
		t.Fatal("unmatched weights on a new install")
	}
}

func TestRolloutOrder(t *testing.T) {
	old := Lookup("text-12gb")
	next := old
	next.ID = "gemma-4-12b"
	next.SHA = strings.Repeat("a", 64)
	original := catalog
	catalog = append(catalog, next)
	defer func() { catalog = original }()
	a := Registration{ID: old.ID, SHA: old.SHA, Activate: 1, Sunset: 110}
	b := Registration{ID: next.ID, SHA: next.SHA, Activate: 20, Replaces: a.ID}
	reg := Schedule{Models: []Registration{b, a}}
	times := map[int64]bool{}
	for i := 0; i < 32; i++ {
		for h := int64(19); h < 111; h++ {
			reg.Height = h
			got, _, ok := reg.choose(old.ID, old.ID, fmt.Sprint(i), 12000)
			if !ok || h < 20 && got != a.ID || h >= 80 && got != b.ID {
				t.Fatal(i, h, got)
			}
			if got == b.ID {
				times[h] = true
				break
			}
		}
	}
	if len(times) < 2 {
		t.Fatal(times)
	}
	// A vote of its own ends a model, after the one that adds its successor. Until then the installed fleet stays and
	// only prepares the successor, whatever the height: no block may move every card at once.
	for i := range 32 {
		for _, h := range []int64{20, 21, 60, 5000} {
			open := Schedule{Height: h, Models: []Registration{{ID: old.ID, SHA: old.SHA, Activate: 1}, b}}
			if got, fetch, ok := open.choose(old.ID, old.ID, fmt.Sprint(i), 12000); !ok || got != old.ID || fetch != next.ID {
				t.Fatalf("card %d at %d without an end: %q, prepares %q, %v", i, h, got, fetch, ok)
			}
		}
	}
	// A successor that asks for more memory than this card has free is neither taken nor downloaded.
	catalog[len(catalog)-1].Need = 12001
	for _, h := range []int64{19, 20, 109} {
		reg.Height = h
		if got, fetch, ok := reg.choose(old.ID, old.ID, "x", 12000); !ok || got != old.ID || fetch != "" {
			t.Fatalf("a successor over the free memory at %d: %q, prepares %q, %v", h, got, fetch, ok)
		}
	}
	catalog[len(catalog)-1].Need = next.Need
	reg.Height = 40
	for _, bad := range [][]Registration{nil, {a, a}, {a, {ID: b.ID, SHA: b.SHA, Activate: 20}}, {{ID: "unknown", Activate: 1}}, {a, {ID: b.ID, SHA: b.SHA, Activate: 20, Replaces: a.ID, Revoked: 23}, a}} {
		reg.Models = bad
		for _, installed := range []string{"", old.ID} {
			if _, _, ok := reg.choose(old.ID, installed, "x", 12000); ok {
				t.Fatalf("installed %q accepted %v", installed, bad)
			}
		}
	}
}

func TestCatalogPins(t *testing.T) {
	for _, field := range []string{"sha256", "manifest", "index", "name", "tag", "measure", "class_mib", "threshold_mib", "disk_gib", "need_mib", "small"} {
		t.Run(field, func(t *testing.T) {
			var rows []map[string]any
			if err := json.Unmarshal(rawCatalog, &rows); err != nil {
				t.Fatal(err)
			}
			delete(rows[0], field)
			raw, err := json.Marshal(rows)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if recover() == nil {
					t.Fatalf("accepted a model without %s", field)
				}
			}()
			loadCatalog(raw)
		})
	}
}

func TestCloudRestart(t *testing.T) {
	const row = "GPU-11111111-2222-3333-4444-555555555555 13000 12000"
	dir := t.TempDir()
	now := time.Unix(20000*86400, 0)
	old := Lookup("text-12gb")
	next := old
	next.ID = "llama-12b"
	next.SHA = strings.Repeat("a", 64)
	original := catalog
	catalog = append(catalog, next)
	defer func() { catalog = original }()
	if _, err := UpdateCold(dir, strings.NewReader(row), now, Schedule{}, ""); err == nil {
		t.Fatal("new pod chose a model without the registry")
	}
	reg := Schedule{Height: 10, Models: []Registration{{ID: old.ID, SHA: old.SHA, Activate: 1, Sunset: 110}, {ID: next.ID, SHA: next.SHA, Activate: 20, Replaces: old.ID}}}
	for _, tc := range []struct {
		h               int64
		installed, want string
	}{{10, "", old.ID}, {111, old.ID, next.ID}, {0, next.ID, next.ID}} {
		reg.Height = tc.h
		d, err := UpdateCold(dir, strings.NewReader(row), now, reg, tc.installed)
		if err != nil || d.Model != tc.want || Read(dir, "", now).Model != tc.want {
			t.Fatalf("height %d got %+v %v", tc.h, d, err)
		}
	}
}

// The v1.0.8 UpdateBudget wrote this pair from the row below.
func TestReleasedReceipt(t *testing.T) {
	const row = "GPU-11111111-2222-3333-4444-555555555555 13000 12000"
	dir := t.TempDir()
	now := time.Unix(1728000001, 0)
	const data = "{\"Cards\":\"e353e71d252d5771f1186e85e533b2c6500390731b26bfb4c4676cb8b8a714d2\",\"Total\":13000,\"Confirmed\":{\"Available\":12000,\"At\":1728000000},\"Previous\":{\"Available\":0,\"At\":0},\"Last\":{\"Available\":12000,\"At\":1728000000}}"
	const receipt = "text-12gb\na 88428845dcbb8237d1baaa593925b602da5cd9d37bf8a757ded4872123e53cda\n"
	for path, body := range map[string]string{"work-memory-a.json": data, pullFile: receipt} {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	e := Lookup("text-12gb")
	if e.Class != 12288 {
		t.Fatalf("registry memory %d, want 12288 MiB", e.Class)
	}
	s := Schedule{Height: 17, Models: []Registration{{ID: e.ID, SHA: e.SHA, Activate: 1}}}
	for _, schedule := range []Schedule{s, {}} {
		d, err := (Rollout{Schedule: schedule, Installed: e.ID}).UpdateBudget(dir, strings.NewReader(row), false, now, e.ID)
		if err != nil || d.Model != e.ID || d.Fetch != "" || Read(dir, "", now).Model != e.ID || string(readFile(dir, pullFile)) != receipt {
			t.Fatal(d, err)
		}
	}
}

func TestSuccessorMemory(t *testing.T) {
	old := Lookup("text-12gb")
	next := old
	next.ID = "llama-12b"
	next.SHA = strings.Repeat("a", 64)
	next.Need = 8500
	original := catalog
	catalog = append(catalog, next)
	defer func() { catalog = original }()
	reg := Schedule{Height: 115, Models: []Registration{{ID: old.ID, SHA: old.SHA, Activate: 1, Sunset: 110}, {ID: next.ID, SHA: next.SHA, Activate: 20, Replaces: old.ID}}}
	low := Lookup("text-8gb")
	reg.Models = append(reg.Models, Registration{ID: low.ID, SHA: low.SHA, Activate: 1})
	for _, tc := range []struct {
		free int
		want string
	}{{8499, low.ID}, {8500, next.ID}} {
		row := fmt.Sprintf("GPU-11111111-2222-3333-4444-555555555555 13000 %d", tc.free)
		now := time.Unix(1728000001, 0)
		dir := t.TempDir()
		d, err := (Rollout{Schedule: reg}).UpdateBudget(dir, strings.NewReader(row), true, now, "")
		if err != nil || d.Model != tc.want || Read(dir, "", now).Model != tc.want {
			t.Fatal(tc.free, d, err)
		}
	}
}

func TestModelWords(t *testing.T) {
	for _, e := range Entries() {
		raw := e.Tag + " " + e.ID + ":latest " + e.ID + "-other " + e.ID + "."
		want := e.Name + " " + e.Name + " " + e.ID + "-other " + e.Name + "."
		if got := Display(raw); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}
