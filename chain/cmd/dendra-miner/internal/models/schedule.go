package models

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/workmodel"
	mr "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

var errSchedule = errors.New("the registry did not return consistent work models at one positive height")

// ScheduleFromRPC uses the query height because a separate status call could reach a different node.
func ScheduleFromRPC(raw string) (workmodel.Schedule, error) {
	var s workmodel.Schedule
	if len(raw) > 65536 {
		return s, errSchedule
	}
	doc, err := wire.Parse([]byte(raw))
	r := wire.Obj(wire.Obj(doc["result"])["response"])
	code, ok := wire.UintValue(r["code"])
	h, issue := height(r, "height", "height")
	if err != nil || doc["error"] != nil || !ok || code != 0 || issue != nil || h < 1 {
		return s, errSchedule
	}
	data, err := base64.StdEncoding.DecodeString(wire.Text(r["value"]))
	var reply mr.QueryModelsResponse
	if err != nil || len(data) == 0 || reply.Unmarshal(data) != nil {
		return s, errSchedule
	}
	// Share the CLI reader's checks for artifacts, heights and class memory.
	b, err := json.Marshal(&reply)
	if err != nil {
		return s, err
	}
	all, err := wire.Parse(b)
	if err != nil {
		return s, err
	}
	return scheduleAt(h, all, nil)
}

// ReadSchedule asks for all registrations at the same height as current-models.
// Only the signed catalog can supply a tag or a pin to the initializer.
func ReadSchedule(c Chain) (workmodel.Schedule, error) {
	var s workmodel.Schedule
	cur, err := c.Read("query", "modelregistry", "current-models", "0", "--output", "json")
	if err != nil {
		return s, err
	}
	h, err := height(cur, "height", "height")
	if err != nil || h < 1 {
		return s, errSchedule
	}
	active, err := workInForce(cur)
	if err != nil {
		return s, err
	}
	all, err := c.Read("query", "modelregistry", "models", "--height", strconv.FormatInt(h, 10), "--output", "json")
	if err != nil {
		return s, err
	}
	current := map[string]bool{}
	for _, id := range active {
		if current[id] {
			return s, errSchedule
		}
		current[id] = true
	}
	return scheduleAt(h, all, current)
}

func scheduleAt(h int64, all wire.Object, current map[string]bool) (workmodel.Schedule, error) {
	var s workmodel.Schedule
	rows, ok := all["models"].([]any)
	if !ok {
		return s, errSchedule
	}
	seen := map[string]bool{}
	for _, row := range rows {
		m := wire.Obj(row)
		id := wire.Text(m["id"])
		if id == "" || seen[id] {
			return s, errSchedule
		}
		seen[id] = true
		e := workmodel.Lookup(id)
		if e.ID == "" {
			continue
		}
		f := ReadFiche(m)
		start, a := height(m, "activate_height", "activateHeight")
		end, b := height(m, "sunset_height", "sunsetHeight")
		revoked, r := height(m, "revoked_height", "revokedHeight")
		prev, valid := textOf(m, "replaces", "replaces")
		if a != nil || b != nil || r != nil || !valid || start < 1 || f.Unreadable != "" || f.Kind != mr.ModelKind_MODEL_KIND_TEXT || f.MinMemMB != uint64(e.Class) {
			return s, errSchedule
		}
		model := mr.Model{ActivateHeight: start, SunsetHeight: end, RevokedHeight: revoked}
		if current != nil && model.ActiveAt(h) != current[id] {
			return s, errSchedule
		}
		found := false
		for _, file := range f.Artifacts {
			if file.Role == mr.ArtifactRole_ARTIFACT_ROLE_WEIGHTS && file.Sha256 == e.SHA {
				found = true
			}
		}
		if !found {
			return s, errSchedule
		}
		s.Models = append(s.Models, workmodel.Registration{ID: id, SHA: e.SHA, Replaces: prev, Activate: start, Sunset: end, Revoked: revoked})
	}
	for id := range current {
		if !seen[id] {
			return s, errSchedule
		}
	}
	s.Height = h
	return s, nil
}
