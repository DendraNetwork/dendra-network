package main

import (
	"strings"
	"time"
)

func (c *chainClient) onNetwork(network string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	want := c.chainIDv
	if want == "" {
		want = strings.TrimSpace(c.cfg.chainIDEnv)
	}
	return want == "" || network == want
}

// A settlement of the public gateway is an unordered transaction (cosmos-sdk 0.53 and later, enabled in
// app/app_config.go): it carries no account sequence, so an opening signed by the same key goes in the
// same block. Its timeout is its nonce: the chain takes it once, in a block dated no later than that,
// and refuses the same bytes from then on (x/auth/ante/sigverify.go::verifyUnorderedNonce). A job is
// paid once whatever reaches the chain: a settlement of a job already paid fails in its block.
//
// A settlement whose outcome was not read may still enter a block until its timeout. Nothing more is
// sent for its job before the chain is past that time and the job was read after it.

const (
	settleLifetime = 60 * time.Second
	signingLimit   = 120 // seconds one signing command may take

	// txTimeoutCode is the SDK's ErrTxTimeout. The ante handler gives it before it takes the fee
	// (x/auth/ante/ante.go::NewAnteHandler): a transaction that expired in its block paid nothing.
	txTimeoutCode = 42
)

func (c *chainClient) lifetime() time.Duration {
	if c.settleLife > 0 {
		return c.settleLife
	}
	return settleLifetime
}

// passed says that the chain holds a block dated after t, so that no later one can take a transaction
// that times out at t. The clock of this machine does not say it: a chain that stood still resumes
// with a block dated before its stop (the time of a block is the one of the votes on the previous).
func (c *chainClient) passed(t time.Time) bool {
	var at string
	if c.useREST() {
		block, _ := c.restJSON("/cosmos/base/tendermint/v1beta1/blocks/latest", 10)["block"].(map[string]any)
		header, _ := block["header"].(map[string]any)
		if !c.onNetwork(strField(header, "chain_id")) {
			return false
		}
		at, _ = header["time"].(string)
	} else {
		at = statusField(c.cfg, func(doc map[string]any) string {
			if !c.onNetwork(networkOfStatus(doc)) {
				return ""
			}
			sync, _ := doc["sync_info"].(map[string]any)
			head, _ := sync["latest_block_time"].(string)
			return head
		})
	}
	head, err := time.Parse(time.RFC3339Nano, at)
	return err == nil && head.After(t)
}

// outlived waits for the chain to pass t, false when it does not within half a lifetime after t or
// when the gateway stops.
func (c *chainClient) outlived(t time.Time) bool {
	for !c.passed(t) {
		if time.Now().After(t.Add(c.lifetime()/2)) || c.stopping != nil && c.stopping.Err() != nil {
			return false
		}
		time.Sleep(500 * time.Millisecond)
	}
	return true
}
