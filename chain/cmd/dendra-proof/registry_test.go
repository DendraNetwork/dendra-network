package main

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func (r *recording) store(key string, value any) {
	q := url.Values{"path": {strconv.Quote("/store/jobs/key")}, "data": {"0x" + hex.EncodeToString([]byte(key))}, "height": {"2"}}
	k := base64.StdEncoding.EncodeToString([]byte(key))
	switch v := value.(type) {
	case int:
		r.put("/abci_query?"+q.Encode(), result(object{"response": object{"key": k, "height": "2", "value": base64.StdEncoding.EncodeToString(append(make([]byte, 7), byte(v)))}}))
	case nil:
		r.put("/abci_query?"+q.Encode(), result(object{"response": object{"key": k, "height": "2"}}))
	default:
		r.put("/abci_query?"+q.Encode(), nil)
	}
}

// The window is one block and the height is 2: a proof counts from epoch 1.
func network() *recording {
	r := sample()
	list := []object{}
	for _, id := range []string{"a", "b", "fresh", "gone", "old"} {
		list = append(list, object{"miner_id": id, "operator": "op-" + id, "demand": "7", "stake": "14", "served": []object{{"model_id": "m-" + id, "since_height": "2"}}})
		r.put("2 "+jobsPath+"miner_judge/"+id, object{"declared": id == "b", "declared_height": "1", "missed_draws": "3"})
	}
	r.put("2 "+jobsPath+"miner?pagination.limit=500", object{"miner": list, "pagination": object{}})
	r.put("2 "+jobsPath+"params", object{"params": object{"audit_min_quorum": "2", "avail_epoch_blocks": "1", "fee_burn_bps": "500", "protocol_fee_bps": "2000"}})
	r.store("miner_last_present_epoch/value/a", 1)
	r.store("miner_last_present_epoch/value/b", 2)
	r.store("miner_last_present_epoch/value/old", 0)
	r.store("miner_registered_height/value/old", 0)
	r.store("miner_last_present_epoch/value/fresh", nil)
	r.store("miner_registered_height/value/fresh", 1)
	for _, id := range []string{"a", "fresh", "gone", "old"} {
		r.store("miner_last_commit_height/value/"+id, nil)
	}
	r.store("miner_last_commit_height/value/b", 1)
	r.store("miner_registered_height/value/a", 1)
	r.store("miner_registered_height/value/b", "no answer")
	r.store("miner_last_present_epoch/value/gone", nil)
	r.store("miner_registered_height/value/gone", 0)
	page := r.Records["2 "+jobsPath+"job?pagination.limit=500"][0].(object)["job"].([]object)
	for i, id := range []string{"a", "gone", "pruned"} {
		page[i]["state"], page[i]["miner_id"], page[i]["fee"], page[i]["model_id"] = "open+paid+optimistic", id, "1000", "m-"+id
	}
	return r
}

func hasKey(o object, k string) bool { _, known := o[k]; return known }

func ask(t *testing.T, s *service, path string) object {
	t.Helper()
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	var doc object
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil || w.Code != 200 {
		t.Fatal(w.Code, err)
	}
	checkPrivate(t, doc)
	return doc
}

func TestMiners(t *testing.T) {
	s, _ := network().service()
	s.refreshProof(t.Context())
	doc := ask(t, s, "/proof")
	if got := fmt.Sprint(doc["miners"]); got != "map[presence_checked:true present:3 read_at_height:2 registered:5 unmeasured_reason:<nil>]" {
		t.Error("miners:", got)
	}
	if got := fmt.Sprint(obj(doc["audit_health"])["judges_declared"], obj(doc["audit_health"])["judges_present"]); got != "1 1" {
		t.Error("judges:", got)
	}
	if doc[rowsKey] != nil || doc["rows"] != nil {
		t.Error("/proof carries the list of the miners")
	}
	list := ask(t, s, "/proof?part=miners")
	if fmt.Sprint(list["generated_at"], list["miners"], list["credits"], list["refresh"]) != fmt.Sprint(doc["generated_at"], doc["miners"], doc["credits"], doc["refresh"]) {
		t.Error("the list is not of the same reading as /proof")
	}
	var ids []string
	for _, x := range list["rows"].([]any) {
		row := x.(object)
		ids = append(ids, fmt.Sprintf("%v/%v/%v/%v/%v/%v", row["id"], row["present"], row["registered"], row["judge"], row["credited_udndr"], row["models"]))
	}
	want := []string{"a/true/true/false/750/[m-a]", "b/true/true/true/0/[m-b]", "fresh/true/true/false/0/[m-fresh]", "gone/false/true/false/750/[m-gone]",
		"old/false/true/false/0/[m-old]", "pruned/false/false/false/750/[]"}
	// What the draw checks: a number, null when the chain holds none, and no field when it could not be read.
	b, _ := json.Marshal(list["rows"].([]any)[1])
	if want := `"judge_since":1,"last_commit_height":1,"last_present_epoch":2,"missed_draws":3,"models":["m-b"],"models_since":[2],"present":true,"registered":true,"reversed":0,"stake_udndr":14,`; !strings.Contains(string(b), want) {
		t.Errorf("row of b: %s", b)
	}
	if row := list["rows"].([]any)[0].(object); row["registered_height"] != 1. || row["last_commit_height"] != nil || !hasKey(row, "last_commit_height") {
		t.Errorf("row of a: %v", row)
	}
	if !slices.Equal(ids, want) {
		t.Errorf("rows\n%s\nwant\n%s", strings.Join(ids, "\n"), strings.Join(want, "\n"))
	}
}

// One reading that fails leaves the count unknown. It is never a smaller count.
func TestMinersUnread(t *testing.T) {
	r := network()
	r.store("miner_last_present_epoch/value/a", "no answer")
	s, _ := r.service()
	s.refreshProof(t.Context())
	m := obj(ask(t, s, "/proof")["miners"])
	if m["present"] != nil || m["registered"] != 5. || m["unmeasured_reason"] != "the presence of a miner could not be read" {
		t.Error("miners:", m)
	}
	r = network()
	r.put("2 "+jobsPath+"miner?pagination.limit=500", nil)
	s, _ = r.service()
	s.refreshProof(t.Context())
	m = obj(ask(t, s, "/proof")["miners"])
	if m["present"] != nil || m["registered"] != nil || m["unmeasured_reason"] != "the registered miners could not be listed" || ask(t, s, "/proof?part=miners")["rows"] != nil {
		t.Error("miners:", m)
	}
}

// A reading that fails once and answers the second time is a reading.
// The rule of x/jobs/keeper/presence.go::minerPresentAt at block 500, in windows of 61 blocks: block 500 is in window 8.
func TestPresence(t *testing.T) {
	held := func(v uint64) mark { return mark{value: v, found: true, read: true} }
	none, unread := mark{read: true}, mark{}
	for _, c := range []struct {
		name               string
		proved, registered mark
		present, read      bool
	}{
		{"proof in this window", held(8), held(1), true, true},
		{"proof in the window before", held(7), held(1), true, true},
		{"proof two windows ago", held(6), held(1), false, true},
		{"registered in the window before", none, held(427), true, true},
		{"registered two windows ago", none, held(426), false, true},
		{"nothing held", none, none, false, true},
		{"proof not read", unread, held(1), false, false},
	} {
		m := member{proved: c.proved, registered: c.registered}
		if present, read := m.presence(500, 61); present != c.present || read != c.read {
			t.Errorf("%s: present %v, read %v", c.name, present, read)
		}
	}
	if present, read := (&member{}).presence(500, 0); !present || !read {
		t.Error("a chain that checks no presence holds every miner present")
	}
}

func TestMinersReadTwice(t *testing.T) {
	r := network()
	for key, items := range r.Records {
		if strings.HasPrefix(key, "/abci_query") || strings.Contains(key, "miner_judge") {
			r.Records[key] = append([]any{nil}, items...)
		}
	}
	s, _ := r.service()
	s.refreshProof(t.Context())
	if m := obj(ask(t, s, "/proof")["miners"]); m["present"] != 3. {
		t.Error("miners:", m)
	}
}

func TestMinerRows(t *testing.T) {
	members := make([]member, minerRows+5)
	for i := range members {
		members[i] = member{id: fmt.Sprintf("m%05d", i), present: i == minerRows+4, presenceRead: true}
	}
	rows := minerList(members, nil)
	if len(rows) != minerRows || rows[0]["id"] != fmt.Sprintf("m%05d", minerRows+4) || rows[1]["judge"] != nil {
		t.Errorf("%d rows, first %v, second %v", len(rows), rows[0], rows[1])
	}
}

// Job ids are random: the last ones by name are not the most recent.
func TestRecentAudits(t *testing.T) {
	jobs := []job{}
	for i := range 14 {
		j := made(fmt.Sprintf("j%02d", i), "a", "open+paid+optimistic+disputed+resolved+clawed", 9, slash{"a", 1})
		j.opened = uint64(100 - i)
		jobs = append(jobs, j)
	}
	doc, _, _ := summarize(jobs, nil, nil, "", 5)
	for _, rows := range [][]object{doc["recent_audits"].([]object), doc["slashes"].(object)["recent"].([]object)} {
		if len(rows) != 10 || rows[0]["job_id"] != "j09" || rows[9]["job_id"] != "j00" || rows[9]["audit_height"] != uint64(100) {
			t.Error("not the last ten by height:", rows)
		}
	}
}
