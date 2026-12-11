package keeper

import (
	"context"
	"errors"
	"strings"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// judgeSeatsScanLimit bounds the anchors one JudgeSeats call reads. No store indexes the seats by miner, and
// adding one would change the state machine, so the query walks `AuditCommittee`. That store holds the juries
// in progress: every conclusion purges its jury (miner_vitality.go::clearAuditCommittee), so it grows with the
// audits open at one time, not with the jobs ever made. A call reads at most this many anchors, then the
// seats it found: at most five point reads each (the job, the anchoring height, the clock, the seal and the
// reveal of the seat). Past the bound the answer carries `next_key` and the caller reads on from there.
const judgeSeatsScanLimit = 500

// judgeSeatAnchor is one anchor the walk found the miner seated on.
type judgeSeatAnchor struct {
	key, jobId string
	jury       types.JuryKind
}

// JudgeSeats answers the seats one miner holds on the juries anchored now, with the clock of each sealed jury,
// in the order of the anchor keys. A read-only handler: Walk, Get and Has, nothing else, so a query leaves the
// store as it found it.
//
// The anchor of a human dispute (`<jobId>__humandispute`) names the disputer and seats nobody: it is read
// past. A seat on a job that is gone or resolved is left out: that audit is over, and the anchor only outlived
// the purge its conclusion runs. Any store error fails the whole answer: a partial list would read as "no
// other seat".
func (q queryServer) JudgeSeats(ctx context.Context, req *types.QueryJudgeSeatsRequest) (*types.QueryJudgeSeatsResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "invalid request")
	}
	// An empty id names no miner: the request is malformed, and answering no seat would hide it.
	mid := strings.TrimSpace(req.MinerId)
	if mid == "" {
		return nil, status.Error(codes.InvalidArgument, "miner_id is required")
	}
	resp := &types.QueryJudgeSeatsResponse{Height: sdk.UnwrapSDKContext(ctx).BlockHeight()}
	rng := new(collections.Range[string])
	if req.StartAfter != "" {
		rng = rng.StartExclusive(req.StartAfter)
	}
	var found []judgeSeatAnchor
	scanned, last := 0, ""
	if err := q.k.AuditCommittee.Walk(ctx, rng, func(key, members string) (bool, error) {
		if scanned == judgeSeatsScanLimit {
			// One anchor beyond the bound: there is more to read, from the last anchor read.
			resp.NextKey = last
			return true, nil
		}
		scanned++
		last = key
		jobId := baseJobIdFromCommitteeKey(key)
		var jury types.JuryKind
		switch key {
		case jobId:
			jury = types.JuryKind_JURY_KIND_AUDIT
		case redoAnchorKey(jobId):
			jury = types.JuryKind_JURY_KIND_REDO
		default:
			return false, nil // the human dispute mark: no seat
		}
		// The membership test of the seal and reveal handlers (judge.go::anchoredOn), so a seat listed here
		// is a seat those handlers accept.
		if committeeContains(members, mid) {
			found = append(found, judgeSeatAnchor{key: key, jobId: jobId, jury: jury})
		}
		return false, nil
	}); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	for _, a := range found {
		seat, open, err := q.k.judgeSeatOf(ctx, a, mid)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		if open {
			resp.Seats = append(resp.Seats, seat)
		}
	}
	return resp, nil
}

// judgeSeatOf reads the clock of one jury and the miner's seal and reveal on it. open=false: the job is gone or
// resolved, and the seat belongs to an audit that is over.
func (k Keeper) judgeSeatOf(ctx context.Context, a judgeSeatAnchor, mid string) (types.JudgeSeat, bool, error) {
	job, err := k.Job.Get(ctx, a.jobId)
	if errors.Is(err, collections.ErrNotFound) {
		return types.JudgeSeat{}, false, nil
	}
	if err != nil {
		return types.JudgeSeat{}, false, err
	}
	if jobIsResolved(job.State) {
		return types.JudgeSeat{}, false, nil
	}
	seat := types.JudgeSeat{JobId: a.jobId, Jury: a.jury}
	// Absent, the anchoring height reads 0, as the AuditCommittee query reports it: an anchor written before
	// its twin existed is old state, not a failed read.
	since, err := k.CommitteeSince.Get(ctx, a.key)
	switch {
	case err == nil:
		seat.AnchoredHeight = since
	case !errors.Is(err, collections.ErrNotFound):
		return types.JudgeSeat{}, false, err
	}
	round, sealed, err := k.sealedRound(ctx, a.key)
	if err != nil {
		return types.JudgeSeat{}, false, err
	}
	if sealed {
		seat.SealedJury = true
		seat.Round = round.Round
		seat.CommitEnd = round.CommitEnd
		seat.RevealEnd = round.RevealEnd
		seat.MaxRounds = round.MaxRounds
		seat.CommitBlocks = round.CommitBlocks
		seat.RevealBlocks = round.RevealBlocks
		if seat.SealPosted, err = k.VerdictSeals.Has(ctx, collections.Join(a.key, mid)); err != nil {
			return types.JudgeSeat{}, false, err
		}
		if seat.RevealPosted, err = k.VerdictReveals.Has(ctx, collections.Join(a.key, mid)); err != nil {
			return types.JudgeSeat{}, false, err
		}
	}
	return seat, true, nil
}
