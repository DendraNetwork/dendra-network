package main

import (
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgerole"
)

func TestJudgeSwitchChecks(t *testing.T) {
	for _, tc := range []struct {
		name         string
		ram          int64
		node, listed bool
		model        string
		want         bool
	}{
		{"ready", 32000, true, true, "", true},
		{"unread RAM", -1, false, true, "", false},
		{"below floor", 23000, false, true, "", false},
		{"node shares memory", 27000, true, true, "", false},
		{"without node", 27000, false, true, "", true},
		{"wrong model", 32000, false, true, "unknown", false},
		{"missing weights", 32000, false, false, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ram *int64
			if tc.ram >= 0 {
				ram = &tc.ram
			}
			get := func(k string) string {
				if k == judgerole.ModelEnv {
					return tc.model
				}
				return ""
			}
			ready := func(endpoint, model string) (bool, string) {
				if endpoint != "http://cpu:11434" || model != judgerole.DefaultModel {
					t.Fatal("wrong engine or model")
				}
				return tc.listed, "missing weights"
			}
			err := checkJudgeSwitch(ram, get, tc.node, "http://cpu:11434", ready)
			if (err == nil) != tc.want {
				t.Fatalf("gate returned %v, want ready=%t", err, tc.want)
			}
		})
	}
}

func TestJudgeSwitchChecksRegistry(t *testing.T) {
	for _, tc := range []struct {
		name, model, source string
		pass                bool
	}{
		{"registry", judgerole.DefaultModel, "chain", true}, {"different", "other", "chain", false}, {"absent", judgerole.DefaultModel, "default", false}, {"unread", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := switchModelReady(func() (string, string, error) { return tc.model, tc.source, nil }, func(ep, model string) (bool, string) { return true, "" })
			if ok, why := probe("engine", judgerole.DefaultModel); ok != tc.pass {
				t.Fatalf("model gate returned %v: %s", ok, why)
			}
		})
	}
}
