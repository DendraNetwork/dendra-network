package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	neturl "net/url"
	"path/filepath"
	"regexp"
	"strings"
)

// The front check probes the public https front of the host (Caddy, in front of the RPC gate, the REST, the
// network-info file and the accounts service) from the host itself, through the same address the world uses.
// DENDRA_ALERT_FRONT_URL names the URL to read, in practice https://api.dendranetwork.com/rpc/status. When the
// front dies, or answers something that is not a CometBFT /status, every other check still reads the node on
// loopback and stays green, so this is the only one that sees it.
//
// The check is off while the setting is empty. When it is set, the read is OK only with HTTP 200 and a JSON body
// that holds result.sync_info.latest_block_height as a string of digits. Anything else is an error of the check,
// not a finding: it goes the way checkBlocks takes when the RPC does not answer, so the unreadable alert follows
// after DENDRA_ALERT_UNKNOWN_PASSES passes, and one failed read (a reload of the front) does not page anybody.
const setFrontURL = "DENDRA_ALERT_FRONT_URL"

// frontHeightRE is a block height as /status writes it: a string of digits.
var frontHeightRE = regexp.MustCompile(`^[0-9]{1,19}$`)

// loadFrontConfig reads the front URL. Empty means the check is off; anything else must be an absolute https URL
// with a host, because the point is the public front, and a plain http read would not go through its TLS.
func loadFrontConfig(get func(string) string, c *config) error {
	raw := get(setFrontURL)
	c.frontURL = raw
	c.checkpoint = get(setCheckpoint)
	if c.checkpoint != "" && (!filepath.IsAbs(c.checkpoint) || !strings.HasSuffix(raw, "/status")) {
		return fmt.Errorf("read checkpoint path %q, set %s to an absolute path and use a front URL ending in /status", c.checkpoint, setCheckpoint)
	}
	if raw == "" {
		return nil
	}
	u, err := neturl.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Hostname() == "" || u.User != nil {
		shown := clean(raw, 100)
		if strings.Contains(raw, "@") {
			shown = "a value with a user name or a password, not shown" // a refusal must not print a credential
		}
		return fmt.Errorf("%s must be an absolute https:// URL with a host and no credentials, or empty to leave the check off (read %q)",
			setFrontURL, shown)
	}
	return nil
}

// frontCause turns the error of a read into a short cause in plain English. The URL is dropped: the alert names it.
func (a *app) frontCause(err error) string {
	msg := strings.TrimPrefix(err.Error(), "GET "+a.cfg.frontURL+": ")
	switch {
	case strings.Contains(msg, "connection refused") || strings.Contains(msg, "actively refused"):
		return "connection refused"
	case strings.Contains(msg, "Client.Timeout") || strings.Contains(msg, "deadline exceeded") || strings.Contains(msg, "timeout"):
		return fmt.Sprintf("no answer within %d s", a.cfg.readS)
	case strings.Contains(msg, "x509") || strings.Contains(msg, "tls:"):
		return "TLS error (" + clean(msg, 120) + ")"
	case errors.Is(err, errTooLarge):
		return "the answer is larger than the 4 MiB limit"
	}
	return clean(msg, 150)
}

// checkFront reads the public front and checks that a node answers behind it.
func (a *app) checkFront(ctx context.Context) checkResult {
	url := a.cfg.frontURL
	if url == "" {
		return checkResult{Note: "dormant: " + setFrontURL + " is unset"}
	}
	fail := func(cause string) checkResult {
		return checkResult{Err: fmt.Errorf("the public front %s is not healthy: %s", clean(url, 150), cause)}
	}
	body, err := a.getBody(ctx, url)
	if err != nil {
		var status httpStatus
		if errors.As(err, &status) {
			return checkResult{Err: fmt.Errorf("the public front %s is not healthy: %w", clean(url, 150), status)}
		}
		return fail(a.frontCause(err))
	}
	var doc struct {
		Result *struct {
			NodeInfo struct {
				Network string `json:"network"`
			} `json:"node_info"`
			SyncInfo *struct {
				Height any `json:"latest_block_height"`
			} `json:"sync_info"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return fail("the answer is not JSON")
	}
	if doc.Result == nil || doc.Result.SyncInfo == nil || doc.Result.SyncInfo.Height == nil {
		return fail("the answer lacks result.sync_info.latest_block_height")
	}
	h, ok := doc.Result.SyncInfo.Height.(string)
	if !ok || !frontHeightRE.MatchString(h) {
		return fail(fmt.Sprintf("latest_block_height is not a string of digits (read %v)", clean(fmt.Sprint(doc.Result.SyncInfo.Height), 40)))
	}
	if doc.Result.NodeInfo.Network != chainID {
		return fail("the node did not identify the configured chain")
	}
	result := checkResult{Note: fmt.Sprintf("the front answers with a node at height %s", h)}
	if a.cfg.checkpoint != "" {
		a.checkCheckpoint(ctx, &result)
	}
	return result
}
