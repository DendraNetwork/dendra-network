package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgeseat"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

type withdrawalSigner interface {
	Tx(string, []string, []string) (string, error)
	Fate(string) (uint64, bool)
}

type judgeWithdrawal struct {
	dir, last string
	read      func(string) bool
}
type withdrawalReceipt struct {
	Request, Miner string
	Height         uint64
}

// The request lives on this container's tmpfs. The seat goroutine has exclusive
// access to declarations. Its worker continues to vote until the host recreates it.
func (w *judgeWithdrawal) turn(id string, registered bool, c withdrawalSigner) bool {
	path := filepath.Join(w.dir, "judge-withdraw")
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return false
	}
	if err != nil || !registered || !wire.HashPattern.Match(b) || string(b) == w.last || !w.read(id) {
		return true
	}
	w.last = string(b)
	// Inclusion orders the withdrawal after any previously submitted declaration,
	// including a declaration whose broadcast outcome was unavailable.
	out, err := c.Tx("declare-judge", []string{id, "false"}, nil)
	if err != nil {
		return true
	}
	h, ok := c.Fate(out)
	if ok && h > 0 {
		receipt, _ := json.Marshal(withdrawalReceipt{w.last, id, h})
		_ = wire.PrivateWrite(path+".ack", receipt)
	}
	return true
}

func includedWithdrawal(path, token string) (withdrawalReceipt, bool) {
	var receipt withdrawalReceipt
	data, err := os.ReadFile(path + ".ack")
	ok := err == nil && json.Unmarshal(data, &receipt) == nil && receipt.Request == token &&
		wire.HashPattern.MatchString(token) && safeKey.MatchString(receipt.Miner) && receipt.Height > 0
	return receipt, ok
}

func requestWithdrawal(path string) (withdrawalReceipt, error) {
	previous, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return withdrawalReceipt{}, err
	}
	if receipt, ok := includedWithdrawal(path, string(previous)); ok {
		return receipt, nil
	}
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return withdrawalReceipt{}, err
	}
	token := fmt.Sprintf("%x", nonce)
	if err := wire.PrivateWrite(path, []byte(token)); err != nil {
		return withdrawalReceipt{}, err
	}
	deadline := time.Now().Add(3 * time.Minute)
	for {
		if receipt, ok := includedWithdrawal(path, token); ok {
			return receipt, nil
		}
		if time.Now().After(deadline) {
			return withdrawalReceipt{}, errors.New("the running judge has not confirmed withdrawal; keep the worker running and repeat judge off")
		}
		time.Sleep(time.Second)
	}
}

func withdrawJudge(c *chain) error {
	receipt, err := requestWithdrawal(filepath.Join(os.TempDir(), "judge-withdraw"))
	if err != nil {
		return err
	}
	// A later committed block can clear the jury that kept the worker running
	// at withdrawal. The same receipt covers each subsequent check.
	latest, ok := wire.UintValue(c.Status()["latest_block_height"])
	if !ok || latest < receipt.Height {
		return errors.New("the node has not confirmed a height at or after withdrawal")
	}
	height := strconv.FormatUint(latest, 10)
	flags := append(c.NodeFlags(), "--height", height)
	state, _, why := judgeseat.ReadDeclaration(runAnswer, &presence.KitCLI{Run: runAnswer}, flags, receipt.Miner)
	if state != judgeseat.NotDeclared {
		return fmt.Errorf("judge withdrawal is unconfirmed: %s %s", state, why)
	}
	held, err := c.read("query", "jobs", "held-summary", "--height", height, "--output", "json")
	if err != nil {
		return err
	}
	return c.clearedJuries(held, receipt.Miner, height)
}

// The aggregate counts distinct jurors on unresolved anchors. At the same height,
// a union of that size accounts for every held identity, including redo jurors.
func (c *chain) clearedJuries(held object, id, height string) error {
	pockets, pok := wire.ZeroUint(held, "pockets_measured")
	locked, lok := wire.ZeroUint(held, "jurors_locked_count")
	if !pok || pockets < 3 || !lok {
		return errors.New("unreadable anchored jury count")
	}
	if locked == 0 {
		return nil
	}
	jobs, err := c.judgeJobs("--height", height)
	if err != nil {
		return err
	}
	members := map[string]bool{}
	for _, job := range jobs {
		if !job.disputed || strings.Contains(job.state, "resolved") {
			continue
		}
		for _, redo := range []bool{false, true} {
			flags := []string{"--height", height}
			if redo {
				flags = append(flags, "--redo")
			}
			seat, absent, err := c.judgeRead("audit-committee", job.id, flags...)
			if err != nil {
				return err
			}
			if absent {
				continue
			}
			raw, ok := seat["members"].([]any)
			if !ok {
				return errors.New("unreadable anchored committee")
			}
			for _, v := range raw {
				juror, ok := v.(string)
				if !ok || !safeKey.MatchString(juror) {
					return errors.New("unreadable juror identity")
				}
				if juror == id {
					return fmt.Errorf("the worker still holds a jury seat for %s", job.id)
				}
				members[juror] = true
			}
		}
	}
	if uint64(len(members)) != locked {
		return errors.New("the open committees do not account for all locked jurors")
	}
	return nil
}
