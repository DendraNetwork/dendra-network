package main

import (
	"context"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

type slash struct {
	miner  string
	amount uint64
}

// A million jobs are held in memory, so a job keeps what is its own and shares the rest: the texts that many jobs repeat,
// and the empty jury of a job that no audit drew.
type job struct {
	id string
	*texts
	*jury
	fee, opened uint64 // opened is the height of its audit
}
type texts struct{ state, miner, model, judge, embed string }
type jury struct {
	voters, distinct, largest uint64
	slashes                   []slash
}

var noJury jury

type history struct {
	jobs   []job
	height int64
	chain  string
	rounds int
}

func parseJob(v object) (job, bool) {
	j := job{id: str(field(v, "jobId", "job_id")), jury: &jury{}, texts: &texts{state: str(v["state"]), miner: str(field(v, "minerId", "miner_id")),
		model: str(field(v, "modelId", "model_id")), judge: str(field(v, "judgeModelId", "judge_model_id")), embed: str(field(v, "embedModelId", "embed_model_id"))}}
	ok := true
	unsigned := func(x any) uint64 {
		if x == nil || x == "" {
			return 0
		}
		n, err := strconv.ParseUint(digits(x), 10, 64)
		if err != nil {
			ok = false
		}
		return n
	}
	j.fee = unsigned(v["fee"])
	j.voters = unsigned(field(v, "auditVoters", "audit_voters"))
	j.distinct = unsigned(field(v, "auditDistinctVoters", "audit_distinct_voters"))
	j.opened = unsigned(field(v, "disputeHeight", "dispute_height"))
	j.largest = unsigned(field(v, "auditMaxOperatorVotes", "audit_max_operator_votes"))
	list, valid := rows(field(v, "slashRecords", "slash_records"))
	for _, x := range list {
		row := obj(x)
		if n := unsigned(row["amount"]); n > 0 {
			j.slashes = append(j.slashes, slash{str(field(row, "minerId", "miner_id")), n})
		}
	}
	return j, ok && valid && len(j.id) <= 4096 && len(j.state) <= 4096 && len(j.miner) <= 4096 && len(j.judge)+len(j.embed)+len(j.model) <= 512
}

// share replaces the texts of the job by the copy that other jobs already hold, and an empty jury by the common one.
func (j *job) share(kept map[texts]*texts) {
	if one := kept[*j.texts]; one != nil {
		j.texts = one
	} else {
		kept[*j.texts] = j.texts
	}
	if j.voters|j.distinct|j.largest == 0 && len(j.slashes) == 0 {
		j.jury = &noJury
	}
}

func jobSize(j job) int {
	n := len(j.id)
	for _, x := range j.slashes {
		n += 32 + len(x.miner)
	}
	return n
}

func (s *service) listJobs(ctx context.Context, h int64) []job {
	old := s.history
	var chain string
	if h > 0 && s.socket != "" {
		status := s.reader.rpcDoc(ctx, "/status", nil, true)
		info := obj(status["sync_info"])
		tip, ok := number(info["latest_block_height"])
		if ok && tip >= h && obj(status["node_info"])["network"] == "dendra" {
			chain = str(info["earliest_block_hash"])
		}
	}
	if h > old.height && old.height > 0 && h-old.height <= 128 && old.rounds < 15 && chain != "" && chain == old.chain {
		if jobs := s.increment(ctx, old, h); jobs != nil {
			s.history = history{jobs, h, chain, old.rounds + 1}
			return jobs
		}
	}
	// The old table is no longer needed. Release it before walking a large listing, and give the new one its size at once.
	room := len(old.jobs) + len(old.jobs)/50
	old, s.history = history{}, history{}
	jobs := make([]job, 0, room)
	size, kept := 0, map[texts]*texts{}
	ok := s.reader.walk(ctx, "job", h, func(row object) bool {
		j, ok := parseJob(row)
		size += jobSize(j)
		if !ok || size > jobText {
			return false
		}
		j.share(kept)
		jobs = append(jobs, j)
		return true
	})
	if !ok {
		return nil
	}
	if chain != "" && slices.IsSortedFunc(jobs, compareJobs) {
		for i, j := range jobs {
			if j.id == "" || i > 0 && jobs[i-1].id == j.id {
				return jobs
			}
		}
		s.history = history{jobs, h, chain, 0}
	}
	return jobs
}

func compareJobs(a, b job) int { return strings.Compare(a.id, b.id) }

func heightQuery(h int64) url.Values { return url.Values{"height": {decimal(h)}} }

// Job ids sort by key, not creation time. Read every intervening block, including
// end-block expiry, audit and pruning events. A gap requires a fresh listing.
func (s *service) increment(ctx context.Context, old history, h int64) []job {
	changes := map[string]bool{}
	for at := old.height; at < h; {
		at++
		block := s.reader.rpcDoc(ctx, "/block_results", heightQuery(at), true)
		got, ok := number(block["height"])
		events, evOK := rows(block["finalize_block_events"])
		txs, txOK := rows(block["txs_results"])
		_, haveEvents := block["finalize_block_events"]
		_, haveTx := block["txs_results"]
		if !ok || got != at || !evOK || !txOK || !haveEvents || !haveTx {
			return nil
		}
		if len(txs) > 0 && !s.changedByTx(ctx, at, txs, changes) {
			return nil
		}
		for _, raw := range events {
			e := obj(raw)
			kind := str(e["type"])
			if kind == "" || strings.Contains(kind, "upgrade") {
				return nil
			}
			attrs, ok := attributes(e)
			if !ok {
				return nil
			}
			if id := attrs["job_id"]; id != "" {
				changes[id] = kind == "job_deleted" || changes[id]
			} else if slices.Contains([]string{"job_deleted", "audit_requested", "audit_expired", "audit_retention_unwound",
				"job_expired_refunded", "audit_rejudged", "audit_closed_judge_revoked", "dispute_committee_silent", "dispute_unfounded"}, kind) {
				return nil
			}
		}
		if len(changes) > 256 {
			return nil
		}
	}
	// Assemble a new table only after every changed row was read at the same height.
	updated := make([]job, 0, len(changes))
	size := 0
	for id, deleted := range changes {
		if deleted {
			continue
		}
		if id == "." || id == ".." || strings.ContainsAny(id, "/?#") {
			return nil
		}
		d := s.reader.restDoc(ctx, jobsPath+"job/"+url.PathEscape(id), h, 5)
		j, ok := parseJob(obj(field(d, "job", "Job")))
		if !ok || j.id != id {
			return nil
		}
		size += jobSize(j)
		updated = append(updated, j)
	}
	if len(changes) == 0 {
		return old.jobs
	}
	if len(old.jobs)+len(updated) > maxRows || size > jobText {
		return nil
	}
	// Every change has been read: the table is changed in place, because two of them would not fit in memory.
	out := slices.DeleteFunc(old.jobs, func(j job) bool { _, changed := changes[j.id]; return changed })
	out = append(out, updated...)
	slices.SortFunc(out, compareJobs)
	return out
}

func (s *service) changedByTx(ctx context.Context, h int64, results []any, changes map[string]bool) bool {
	if len(results) > pageSize {
		return false
	}
	d := s.reader.restDoc(ctx, "/cosmos/tx/v1beta1/txs/block/"+decimal(h)+"?pagination.limit=500", 0, 5)
	b := obj(d["block"])
	height, _, _, network, err := blockHeader(obj(b["header"]))
	txs, ok := rows(d["txs"])
	raw, _ := rows(obj(b["data"])["txs"])
	pg := obj(d["pagination"])
	total, _ := number(pg["total"])
	if err != nil || height != h || network != "dendra" || !ok || len(txs) != len(results) || len(raw) != len(txs) || total != int64(len(txs)) || str(pg["next_key"]) != "" {
		return false
	}
	for i, tx := range txs {
		result := obj(results[i])
		if result == nil {
			return false
		}
		if code, exists := result["code"]; exists {
			n, valid := number(code)
			if !valid {
				return false
			}
			if n != 0 {
				continue
			}
		}
		msgs, ok := rows(obj(obj(tx)["body"])["messages"])
		if !ok || len(msgs) == 0 {
			return false
		}
		for _, raw := range msgs {
			m := obj(raw)
			kind := str(m["@type"])
			switch kind {
			case "/dendra.jobs.v1.MsgOpenJob", "/dendra.jobs.v1.MsgSettlePay", "/dendra.jobs.v1.MsgSettleSemantic",
				"/dendra.jobs.v1.MsgPayout", "/dendra.jobs.v1.MsgFinalizeJob", "/dendra.jobs.v1.MsgDisputeVerdict",
				"/dendra.jobs.v1.MsgResolveDispute", "/dendra.jobs.v1.MsgAdjudicateDispute", "/dendra.jobs.v1.MsgDeclareUnserved":
				id := str(field(m, "job_id", "jobId"))
				if id == "" {
					return false
				}
				changes[id] = false
			case "/dendra.jobs.v1.MsgCreateCommit", "/dendra.jobs.v1.MsgProveAvailability", "/dendra.jobs.v1.MsgSealVerdict",
				"/dendra.jobs.v1.MsgRevealVerdict", "/dendra.jobs.v1.MsgSubmitVrfBeacon", "/cosmos.bank.v1beta1.MsgSend":
			default:
				return false
			}
		}
	}
	return true
}
