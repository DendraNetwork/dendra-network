package main

import (
	"os"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgeseat"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
)

type judgeSeatOptions struct {
	id, dir, relay string
	chain          *chaincli.Chain
	role           bool
	epoch          *presence.Epoch
	cli            *presence.KitCLI
	memory         *judgeseat.Memory
	judge          *judgeseat.Judge
	note           func(string, map[string]any)
	log            func(string)
}

func openJudgeSeat(o judgeSeatOptions) (*judgeseat.Task, *judgeseat.Watcher) {
	getenv := os.Getenv
	state := func() map[string]any { return judgeseat.ReadJudgeState(getenv) }
	named := judgeseat.ModelNamed(getenv, state, o.judge)
	mw := judgeseat.For(o.role, &judgeseat.Watcher{Getenv: getenv, Model: named, State: state, Log: o.log,
		Publish: func(d map[string]any) error {
			if o.note != nil {
				o.note("judge_memory", d)
			}
			if o.memory == nil {
				return nil
			}
			return o.memory.Publish(d)
		}})
	var gate func() (bool, string)
	if mw != nil {
		gate = mw.LoadGate
	}
	seat := &judgeseat.Seat{ID: o.id, Chain: cliChain{o.chain}, CLI: o.cli, Note: o.note, Log: o.log,
		Relay: func() (judgeseat.Ready, string) { return judgeseat.RelayReady(o.relay) },
		Ready: func() (judgeseat.Ready, string) {
			return judgeseat.AnswerReady(gate, o.judge.Model, named, judgeseat.JudgeEndpoint(getenv))
		}}
	drain := &judgeseat.Drain{ID: o.id, Dir: o.dir, Log: o.log}
	return &judgeseat.Task{Seat: seat, Epoch: o.epoch, Drain: drain, Role: o.role}, mw
}
