package models

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/workmodel"
	mr "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

type scheduleChain struct{ fakeChain }

func (c *scheduleChain) Read(args ...string) (wire.Object, error) {
	if strings.Join(args, " ") == "query modelregistry models --height 17 --output json" {
		return parse(c.models)
	}
	return c.fakeChain.Read(args...)
}
func TestScheduleFromRegistry(t *testing.T) {
	sha := workmodel.Lookup("text-12gb").SHA
	entry := `{"id":"text-12gb","kind":"MODEL_KIND_TEXT","min_mem_mb":"12288","activate_height":"5","sunset_height":"75","replaces":"earlier","artifacts":[{"path":"file","role":1,"sha256":"` + sha + `","size_bytes":"4096","merkle_root":"` + hexB + `"}]}`
	c := &scheduleChain{fakeChain{current: `{"height":"17","work":[{"model":` + entry + `}]}`, models: `{"models":[` + entry + `]}`}}
	s, err := ReadSchedule(c)
	if err != nil || s.Height != 17 || len(s.Models) != 1 || s.Models[0].Replaces != "earlier" || s.Models[0].SHA != sha || s.Models[0].Sunset != 75 {
		t.Fatal(s, err)
	}
	for _, bad := range []string{"", strings.Replace(entry, "12288", "8192", 1), strings.Replace(entry, sha, hexC, 1), entry + "," + entry, strings.Replace(entry, `"5"`, `"18"`, 1)} {
		c.models = `{"models":[` + bad + `]}`
		if _, err := ReadSchedule(c); err == nil {
			t.Fatal(bad)
		}
	}
}

// A working declaration needs no transaction during the last ten blocks.
func TestKeepServingUntilSunset(t *testing.T) {
	f := world()
	f.miner = miner("text-a", "nomic-embed-text")
	f.models = strings.Replace(registry, `"id":"text-a"`, `"id":"text-a","sunset_height":"101"`, 1)
	d := &Declarer{Chain: f, ID: "dm1miner", Wish: kit, Gate: admitAll{}}
	r := d.Pass(time.Now())
	if len(f.sent) != 0 || r.State != StateAgreed {
		t.Fatalf("dropped a live model: %+v", r)
	}
	f.current = strings.Replace(current, `"100"`, `"101"`, 1)
	d.Pass(time.Now())
	if len(f.sent) != 1 || strings.Join(f.sent[0], " ") != "set-served-models dm1miner nomic-embed-text" {
		t.Fatal(f.sent)
	}
}

func TestScheduleFromRPC(t *testing.T) {
	entry := workmodel.Lookup("text-12gb")
	m := mr.Model{Id: entry.ID, Kind: mr.ModelKind_MODEL_KIND_TEXT, MinMemMb: uint64(entry.Class), ActivateHeight: 5, SunsetHeight: 75, Replaces: "previous", Artifacts: []mr.Artifact{{Path: "file", Role: mr.ArtifactRole_ARTIFACT_ROLE_WEIGHTS, Sha256: entry.SHA, SizeBytes: 4096, MerkleRoot: hexB}}}
	raw, err := (&mr.QueryModelsResponse{Models: []mr.Model{m}}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	reply := `{"result":{"response":{"code":0,"height":"17","value":"` + base64.StdEncoding.EncodeToString(raw) + `"}}}`
	s, err := ScheduleFromRPC(reply)
	if err != nil || s.Height != 17 || len(s.Models) != 1 || s.Models[0].Replaces != "previous" || s.Models[0].SHA != entry.SHA {
		t.Fatal(s, err)
	}
	for _, bad := range []string{"", reply[:len(reply)-1], strings.Replace(reply, `"17"`, `"0"`, 1), strings.Replace(reply, `"code":0`, `"code":1`, 1), strings.Replace(reply, `"code":0,`, "", 1), strings.Replace(reply, `"value":"`, `"value":"!`, 1)} {
		if _, err := ScheduleFromRPC(bad); err == nil {
			t.Fatal("accepted a damaged registry response")
		}
	}
}
