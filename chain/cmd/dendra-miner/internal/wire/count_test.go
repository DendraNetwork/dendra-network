package wire

import (
	"encoding/json"
	"testing"
)

func TestCountRequiresDecimalDigits(t *testing.T) {
	for _, v := range []any{nil, false, true, "", "-1", " 42", "1_2", 1.5, json.Number("12.0"), json.Number("1e3"), "9223372036854775808"} {
		if _, err := Count(Object{"max_out": v}, "max_out"); err == nil {
			t.Errorf("accepted %v", v)
		}
	}
	if n, err := Count(Object{}, "max_out"); err != nil || n != 0 {
		t.Errorf("omitted cap = %d, %v", n, err)
	}
	for _, v := range []any{42, "42", json.Number("42")} {
		if n, err := Count(Object{"max_out": v}, "max_out"); err != nil || n != 42 {
			t.Errorf("cap = %d, %v", n, err)
		}
	}
}

func TestInvalidStatusNeverSuppliesAHeight(t *testing.T) {
	for _, raw := range []any{true, nil, "-1", "0", "9223372036854775808", json.Number("4.1")} {
		d := Object{"sync_info": Object{"latest_block_height": raw}, "SyncInfo": Object{"latest_block_height": "9"}}
		if StatusHeight(d) != nil {
			t.Errorf("read height for %v", raw)
		}
	}
}

func TestStatusDuringSync(t *testing.T) {
	d, err := Parse([]byte(`{"sync_info":{"latest_block_height":"9007199254740993","earliest_block_height":"9007199254740000","catching_up":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	if h := StatusHeight(d); h == nil || *h != 9007199254740993 {
		t.Fatal("lost committed height while syncing")
	}
}

func TestGatewayOutputLimit(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int
	}{
		{`{"max_out":128}`, 128}, {`{"max_out":"512"}`, 512}, {`{}`, 0},
	} {
		d, err := Parse([]byte(tc.raw))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := Count(d, "max_out"); err != nil || got != tc.want {
			t.Errorf("%s gave %d, %v", tc.raw, got, err)
		}
	}
}
