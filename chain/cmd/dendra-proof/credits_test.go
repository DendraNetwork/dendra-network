package main

import (
	"encoding/json"
	"reflect"
	"testing"
)

func settled(id, miner, state string, fee uint64, slashes ...slash) job {
	return made(id, miner, "open+paid+optimistic"+state, fee, slashes...)
}

func made(id, miner, state string, fee uint64, slashes ...slash) job {
	return job{id: id, texts: &texts{miner: miner, state: state}, jury: &jury{slashes: slashes}, fee: fee}
}

func creditJobs() []job {
	return []job{
		settled("1", "a", "", 100000),
		settled("2", "a", "+resolved+unwound", 100000),
		settled("3", "a", "+disputed+resolved+clawed+quorum", 100000),
		settled("4", "a", "+disputed+resolved+adjudicated", 100000, slash{"b", 7}),
		settled("5", "b", "+disputed+resolved+adjudicated", 100000, slash{"b", 7}),
		settled("6", "b", "", 3601),
		settled("7", "", "", 3601),
		made("8", "b", "open+paid", 9),
		made("9", "b", "open+expired+refunded", 9),
	}
}

// The amounts are worked out by hand: 100000 minus 5 % burnt and 20 % for the protocol is 75000, a third of it held is
// 24997 at 3333 basis points and goes back to the client of job 2. 3601 loses 180 and 720.
func TestCredits(t *testing.T) {
	got, miners := credits(creditJobs(), [3]uint64{500, 2000, 3333}, true, 42)
	want := `{"amounts_unmeasured_reason":null,"credited_udndr":127704,"jobs":2,"miners":2,` +
		`"other_paths":2,"read_at_height":42,"reversed":2,"undetermined":1,"unwound":1}`
	if b, _ := json.Marshal(got); string(b) != want {
		t.Fatalf("got  %s\nwant %s", b, want)
	}
	rows := map[string]string{
		"a": `{"credited_udndr":125003,"jobs":1,"reversed":1,"undetermined":1,"unwound":1}`,
		"b": `{"credited_udndr":2701,"jobs":1,"reversed":1,"undetermined":0,"unwound":0}`,
	}
	for _, e := range miners {
		if b, _ := json.Marshal(e.object()); string(b) != rows[e.id] {
			t.Errorf("%s: got %s, want %s", e.id, b, rows[e.id])
		}
		delete(rows, e.id)
	}
	if len(rows) != 0 {
		t.Error("miners left out:", rows)
	}
}

func TestCreditsWithoutAmounts(t *testing.T) {
	const low = "a settled fee does not cover the burn and the protocol cut of today"
	for name, c := range map[string]struct {
		bps   [3]uint64
		known bool
		why   string
	}{
		"settings not read":          {[3]uint64{}, false, "the fee settings could not be read"},
		"a fee that covers nothing":  {[3]uint64{5000, 5000, 0}, true, low},
		"shares above the whole fee": {[3]uint64{9000, 9000, 0}, true, low},
	} {
		d, miners := credits(creditJobs(), c.bps, c.known, 42)
		if d["amounts_unmeasured_reason"] != c.why || d["credited_udndr"] != nil || d["jobs"] != int64(2) {
			t.Errorf("%s: read %v", name, d)
		}
		for _, row := range minerList([]member{{id: "a"}, {id: "idle"}}, miners) {
			if row["credited_udndr"] != nil {
				t.Errorf("%s: an amount was published for %s: %v", name, row["id"], row)
			}
			if row["id"] == "a" && row["jobs"] != int64(1) {
				t.Errorf("%s: the counts were lost: %v", name, row)
			}
		}
	}
}

func TestFeeSettings(t *testing.T) {
	for doc, want := range map[string]any{
		`{"fee_burn_bps":"500","protocol_fee_bps":2000,"hold_bps":"10000"}`: [3]uint64{500, 2000, 10000},
		`{}`:                       [3]uint64{},
		`{"fee_burn_bps":"10001"}`: nil, `{"hold_bps":"-1"}`: nil, `{"hold_bps":"x"}`: nil, `{"hold_bps":true}`: nil, `null`: nil,
	} {
		got, ok := feeSettings(decode([]byte(doc)))
		if ok != (want != nil) || ok && !reflect.DeepEqual(want, got) {
			t.Errorf("%s: read %v %v, want %v", doc, got, ok, want)
		}
	}
}
