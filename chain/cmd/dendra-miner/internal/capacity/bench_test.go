package capacity

import "testing"

func TestSignedCapacityBytes(t *testing.T) {
	dir := writeInventory(t, `{"node_id":"n", "gpu_count":1, "cpu":"A`+"\x7f"+`<&Ω", "cards":[{"x":1.0e2,"id":"\u0041"}], "kit_version":0}`)
	env := map[string]string{"DENDRA_CAPACITY_URL": "https://capacity.example/capacity", "DENDRA_SLOT": "1"}
	const want = `{"node_id":"n","gpu_count":1,"cpu":"A\u007f<&\u03a9","cards":[{"x":1.0e2,"id":"\u0041"}],"miner_ids":["dm1x"],"host_share":"secondary","judge_role":"off","judge_mode":"none"}`
	var signed, posted string
	d := deps(t, nil)
	d.Sign = func(body []byte, _, _, _ string) (map[string]string, error) {
		signed = string(body)
		return map[string]string{"signature": "s"}, nil
	}
	d.Post = func(_ string, body []byte, _ map[string]string) (int, string, string) {
		posted = string(body)
		return 200, "", "{}"
	}
	r := OneRound("dm1x", dir, env, d)
	if signed != want || posted != want || r.Outcome() != Sent {
		t.Fatalf("signed %s, posted %s, result %v", signed, posted, r)
	}
}

func TestRegistryRequiresTextOperator(t *testing.T) {
	a := Answer{Ran: true, Out: `{"miner":{"miner_id":"dm1x","operator":123}}`}
	if state, _ := Registration("dm1x", "123", a); state == Registered {
		t.Fatal("numeric operator authorized signing")
	}
}

func TestCapacityChecksMinerID(t *testing.T) {
	a := Answer{Ran: true, Out: `{"miner":{"miner_id":"other","operator":"a"}}`}
	if state, _ := Registration("m", "a", a); state != Unread {
		t.Errorf("unrelated registration gave %s", state)
	}
}

func TestCapacityWithoutOptionalFields(t *testing.T) {
	a := Answer{Ran: true, Out: `{"miner":{"miner_id":"dm1bench","operator":"dendra1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc599hjs2","creator":"dendra1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc599hjs2","enc_pubkey":"0900000000000000000000000000000000000000000000000000000000000000"}}`}
	if got, why := Registration("dm1bench", "dendra1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc599hjs2", a); got != Registered {
		t.Fatal(got, why)
	}
}
