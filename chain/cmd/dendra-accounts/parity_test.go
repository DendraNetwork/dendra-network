package main

import "testing"

func TestAuditBalanceUnit(t *testing.T) {
	n, err := parseBalance(`{"balance":{"denom":"udndr","amount":"100000"}}`)
	if err != nil || n != 100000 {
		t.Fatal("valid balance failed", err)
	}
	n, err = parseBalance(`{"balance":{"amount":"100000"}}`)
	if err == nil {
		t.Fatalf("unitless amount accepted as %d udndr", n)
	}
}

func TestAuditDayFloor(t *testing.T) {
	const fee = int64(250)
	want := fee*maxBroadcastsPerDay + openAmountUdndr*dailyCap
	if got := dayCost(fee); got < want {
		t.Fatalf("minimum day coverage %d udndr, want %d", got, want)
	}
}
