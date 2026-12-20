package workloadbudget

import (
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

// SettlementBlocks is the maximum signed lifetime of a private settlement.
const SettlementBlocks = 2

// LateSettlementBlocks is the window a driver authorizes for a late settlement
// (X-Dendra-Settlement-Until). The gateway still signs no later than that height.
// Eight blocks, about 40 s at 5 s a block, cover the head moving during one full
// signer history snapshot (dendra-gateway budgetSnapshotWithHash), the reads and
// the dry run. The inclusion wait of dendra-gateway settleMetered (24 polls of at
// least 2 s) outlasts the window only while blocks stay under 6 s; past that the
// outcome is unconfirmed and the next turn reconciles it from the journal.
const LateSettlementBlocks = 8

const DeferredSettlement = "private settlement deferred before signing: "

const AcknowledgedSettlementNotSent = "acknowledged settlement not sent"

const RejectedAtCheckTx = "private settlement refused at CheckTx: "

const WaitingForPrimary = "waiting for primary commit"

// SettlementAttempts returns the count to carry into an eligible retry. A
// version-five receipt could count dry runs even though no transaction was sent.
func SettlementAttempts(message string, retries *int) (int, bool) {
	if retries == nil || *retries < 0 || *retries > PricedSettlements {
		return 0, false
	}
	if strings.HasPrefix(message, "the dry run of settle-semantic gave no gas estimate, nothing was sent:") ||
		strings.HasPrefix(message, DeferredSettlement) || message == WaitingForPrimary && *retries == 0 {
		return 0, true
	}
	return *retries, false
}

// A sync broadcast can return an SDK sequence refusal before it enters the
// mempool. Reconcile its closed receipt against the index after the timeout.
func SettlementRefusedAtCheckTx(message string) bool {
	return strings.HasPrefix(message, RejectedAtCheckTx) || message == "incorrect account sequence" ||
		strings.HasPrefix(message, "account sequence mismatch,") && strings.HasSuffix(message, "incorrect account sequence")
}

func MissingPrimary(message string) bool {
	return strings.HasPrefix(message, "the dry run of settle-semantic gave no gas estimate, nothing was sent:") &&
		strings.Contains(message, "primary commit missing -> optimistic settlement impossible")
}

const UnconfirmedSettlement = "unconfirmed settlement broadcast: "
const FailedSettlement = "included settlement failed: "
const LegacySettlementLimit = "private settlement reopening limit reached"
const SettlementLimitReached = "private settlement limit reached after indexed failures"

func SettlementBroadcast(message string) bool {
	return strings.HasPrefix(message, UnconfirmedSettlement) || strings.HasPrefix(message, FailedSettlement)
}

// MatchesUnpaid requires every indexed fee to agree with the journal before signing.
func (h History) MatchesUnpaid(job string, hashes []string, openUntil int64, reopened []workloadobs.SettlementReopening) bool {
	if len(hashes) != 1 || h.Settled {
		return false
	}
	tail, ok := h.SettlementTail(job, hashes[0], openUntil, reopened)
	return ok && len(tail) == 0
}

// SettlementTail checks the opening and all previously reconciled failures against
// this signer's complete sequence. Any remaining rows belong to the current window.
func (h History) SettlementTail(job, opening string, openUntil int64, reopened []workloadobs.SettlementReopening) ([]Receipt, bool) {
	if len(h.Receipts) == 0 || h.OpenFees[job] <= 0 || h.FailedOpen {
		return nil, false
	}
	first := h.Receipts[0]
	at, err := first.Height.Int64()
	if err != nil || at > openUntil || !strings.EqualFold(first.Hash, opening) || len(first.Tx.Body.Messages) != 1 || first.Tx.Body.Messages[0].Type != "/dendra.jobs.v1.MsgOpenJob" {
		return nil, false
	}
	var rows []Receipt
	for _, r := range h.Receipts[1:] {
		if !r.IsDeclaration() {
			rows = append(rows, r)
		}
	}
	settlementRows := len(rows)
	var lastHead int64
	for _, event := range reopened {
		if event.Head <= event.Until || event.Head > h.Head || event.Until < lastHead || event.Until < openUntil {
			return nil, false
		}
		start := max(at, lastHead)
		lastHead = event.Head
		if event.Code == nil {
			continue
		}
		if *event.Code == 0 || len(rows) == 0 || rows[0].Code == nil || *rows[0].Code != *event.Code ||
			!strings.EqualFold(rows[0].Hash, event.Hash) || !rows[0].IsSettlementBetween(start, event.Until) {
			return nil, false
		}
		rows = rows[1:]
	}
	// The opening and at most two prior indexed failures leave a priced slot.
	return rows, 1+settlementRows-len(rows) <= PricedSettlements
}

func (r Receipt) IsSettlementBetween(start, end int64) bool {
	at, err := r.Height.Int64()
	return err == nil && at >= start && at <= end && r.Code != nil && len(r.Tx.Body.Messages) == 1 &&
		r.Tx.Body.Messages[0].Type == "/dendra.jobs.v1.MsgSettleSemantic"
}
