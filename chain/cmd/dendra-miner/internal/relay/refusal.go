package relay

import (
	"encoding/json"
	"fmt"
	"strings"
)

// The relay can append private details to a reason. Only its first word
// selects advice. Neither the prose nor links in the reply are trusted.
const refusalLimit = 4096

func refusal(operation string, code int, body []byte) error {
	var reason string
	if len(body) <= refusalLimit {
		var reply struct{ Why, Error string }
		if json.Unmarshal(body, &reply) == nil {
			reason = reply.Why
			if reason == "" {
				reason = reply.Error
				if reason == "a current miner registration is required" {
					reason = "UNKNOWN_MINER"
				}
			}
		}
	}
	reason, _, _ = strings.Cut(reason, " ")
	page := "https://dendranetwork.com/docs/#relay-refusals"
	var advice string
	switch reason {
	case "STALE_KIT":
		advice = "This version is too old. The relay needs a current kit. Update the kit and check its version."
		page = "https://dendranetwork.com/update/#update"
	case "FOREIGN_KEY", "KEY_MISMATCH", "EMPTY_ATTRIBUTION":
		advice = "The signing key could not be matched to the registered operator. Check the miner identity and its original key backup."
	case "UNKNOWN_MINER":
		advice = "The relay could not confirm a current miner registration. Check registration in the miner app."
	case "NOT_ATTESTED":
		advice = "The relay needs a verified miner executable. Check that the signed kit is current and let the miner request a fresh session."
	case "MALFORMED", "malformed", "INVALID_SIGNATURE", "unsigned", "UNSEALED_HEIGHT":
		advice = "The relay needs a valid signed request. Check that the installed kit and its signing settings match the signed release."
	case "REGISTRY_MUTE", "JOB_REGISTRY_MUTE", "COMMITTEE_UNREADABLE", "JOB_STATE_UNREADABLE", "FEE_UNREADABLE":
		advice = "The relay could not read the required chain records. Wait for the next attempt and ask the relay operator to check its node if this persists."
	case "REPLAY", "HEIGHT_REGRESSION", "TOO_OLD", "TOO_FAR_AHEAD", "UNREADABLE_HEIGHT":
		advice = "The relay needs a fresh request at a valid block height. Check that the node is in sync before retrying."
	case "UNKNOWN_JOB", "JOB_NOT_OPEN", "UNASSIGNED_MINER", "FOREIGN_CLIENT":
		advice = "The relay needs an open job with the correct payer and assigned miner. Check the job and its assignments on chain."
	case "PRICE_UNSET", "UNDERPAID":
		advice = "The relay could not confirm the required job fee. Check the job price with the relay operator."
	case "off":
		advice = "The relay has disabled signed writes. Ask the relay operator to check its signing policy."
	default:
		advice = "The relay did not confirm a successful request. Check the relay status and ask its operator about this HTTP code if it persists."
		reason = ""
	}
	if reason != "" {
		reason = " (" + reason + ")"
	}
	return fmt.Errorf("%s returned HTTP %d%s. %s See %s", operation, code, reason, advice, page)
}
