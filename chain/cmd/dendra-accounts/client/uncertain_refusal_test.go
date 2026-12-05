package main

import (
	"context"
	"path/filepath"
	"testing"
)

// Ambiguous or non-terminal refusals must keep the worker reservation.
func TestUncertainRefusalKeepsReservation(t *testing.T) {
	h := "ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789"
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"unknown_broadcast", `{"workload":{"opening_refused":true,"not_broadcast":true,"unidentified_broadcast":true}}`, 409},
		{"hash_present", `{"workload":{"opening_refused":true,"no_debit":true,"debit_hashes":["` + h + `"]}}`, 409},
		{"not_refused", `{"workload":{"not_broadcast":true}}`, 409},
		{"status_502", `{"workload":{"opening_refused":true,"not_broadcast":true}}`, 502},
		{"status_410", `{"workload":{"opening_refused":true,"no_debit":true}}`, 410},
		{"status_202", `{"workload":{"opening_refused":true,"no_debit":true}}`, 202},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _, dir := stepSetup(t, "10000", tc.body, tc.status)
			if _, err := w.step(context.Background()); err != nil {
				t.Fatal(err)
			}
			s, err := loadState(filepath.Join(dir, "state.json"))
			if err != nil || s.Pending == "" || s.Reservation == 0 {
				t.Fatalf("released an uncertain refusal: pending=%q reservation=%d err=%v", s.Pending, s.Reservation, err)
			}
		})
	}
}
