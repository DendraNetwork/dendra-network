package main

// The price of a signed request: the second way in.
//
// A client with its own wallet opens the job on chain, then deposits the sealed request on req
// signed with the key that paid. The signature names the payer; the checks here say whether what
// it escrowed is enough, whether the job still waits for its request, and whether the key files
// the request under a miner the chain assigned to that job. One price per request, whatever the
// model. All of it runs inside the replay stage, before the digest is recorded, so a request
// refused here can be sent again unchanged, and a stranger never makes the relay read the chain
// gateway: this stage is reached only after attribution, by the payer of the job.

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"strings"
)

// Refusal reasons of a signed request, named as the 401 body and the /stats table publish them.
const (
	reasonPriceUnset      = "PRICE_UNSET"
	reasonUnderpaid       = "UNDERPAID"
	reasonFeeUnreadable   = "FEE_UNREADABLE"
	reasonUnassignedMiner = "UNASSIGNED_MINER"
	reasonCommitteeUnread = "COMMITTEE_UNREADABLE"
	reasonNotAttested     = "NOT_ATTESTED"
	reasonJobNotOpen      = "JOB_NOT_OPEN"
	reasonJobStateUnread  = "JOB_STATE_UNREADABLE"
)

// requestPriceVar is the variable the price is published under.
const requestPriceVar = "DENDRA_REQUEST_PRICE_UDNDR"

// jobOpenState is the one state in which a job waits for its request. The chain writes it on open
// and every later transition appends a marker, so the comparison is exact: a state holding this
// word and a marker has moved on.
const jobOpenState = "open"

// requestRefusals gathers the refusals of a req attributed to its payer: counted as
// request_refused, neither as a bad signature nor as an unattributed write.
var requestRefusals = map[string]bool{
	reasonPriceUnset: true, reasonUnderpaid: true, reasonFeeUnreadable: true,
	reasonUnassignedMiner: true, reasonCommitteeUnread: true, reasonNotAttested: true,
	reasonJobNotOpen: true, reasonJobStateUnread: true,
}

// requestPriceFromEnv reads the price from its raw value. Unset: no price, no error. Otherwise a
// positive integer in udndr, ASCII digits, no leading zero; a price of 0 would accept a job that
// escrowed nothing. Anything else is a configuration error, and the service refuses to start on
// it rather than open the route at a price nobody chose. Nothing is trimmed: a value with spaces
// around it is a configuration error, never a price.
func requestPriceFromEnv(raw string) (int64, string) {
	if raw == "" {
		return 0, ""
	}
	ok := true
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			ok = false
			break
		}
	}
	if !ok || raw[0] == '0' {
		return 0, fmt.Sprintf("%s must be a positive integer in udndr, in ASCII digits (got %q)", requestPriceVar, raw)
	}
	return parsePositive(raw), ""
}

// parsePositive keeps old int64 fixtures usable; large prices keep their exact value in config.
func parsePositive(s string) int64 {
	n, _ := new(big.Int).SetString(s, 10)
	if !n.IsInt64() {
		return math.MaxInt64
	}
	return n.Int64()
}

func (c config) requestPriceValue() *big.Int {
	if c.requestPriceLarge != "" {
		n, _ := new(big.Int).SetString(c.requestPriceLarge, 10)
		return n
	}
	return big.NewInt(c.requestPrice)
}

// jobFeeFromDoc reads the fee the chain escrowed for a job, from the JSON of the job read by id.
// A document about another job, a fee that is not an unsigned integer, or no job object, reads as
// nothing: the caller refuses on that under its own name. An absent field reads 0, the form proto3
// gives a zero, and no price accepts it.
func jobFeeFromDoc(raw []byte, jobID string) (*big.Int, bool) {
	var doc struct {
		Job *struct {
			JobID string          `json:"job_id"`
			Fee   json.RawMessage `json:"fee"`
		} `json:"job"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, false
	}
	if doc.Job == nil || doc.Job.JobID != jobID {
		return nil, false
	}
	if len(doc.Job.Fee) == 0 {
		return new(big.Int), true
	}
	if string(doc.Job.Fee) == "-0" {
		return new(big.Int), true
	}
	if isDigits(string(doc.Job.Fee)) {
		n, ok := new(big.Int).SetString(string(doc.Job.Fee), 10)
		return n, ok
	}
	var asStr string
	if err := json.Unmarshal(doc.Job.Fee, &asStr); err == nil && isDigits(asStr) {
		n, ok := new(big.Int).SetString(asStr, 10)
		return n, ok
	}
	return nil, false
}

// jobStateFromDoc reads the state the chain records for a job, from the same document. An absent
// field reads "", the form proto3 gives an empty string, which is not the open state and is
// refused as a job that does not wait for its request. A state that is not a string reads as
// nothing.
func jobStateFromDoc(raw []byte, jobID string) (string, bool) {
	var doc struct {
		Job *struct {
			JobID string          `json:"job_id"`
			State json.RawMessage `json:"state"`
		} `json:"job"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", false
	}
	if doc.Job == nil || doc.Job.JobID != jobID {
		return "", false
	}
	if len(doc.Job.State) == 0 {
		return "", true
	}
	if string(doc.Job.State) == "null" {
		return "", false
	}
	var state string
	if err := json.Unmarshal(doc.Job.State, &state); err != nil {
		return "", false
	}
	return state, true
}

// committeeFromDoc reads the miners the chain assigned to a job, primary first. An absent members
// field reads as an empty list, the form proto3 gives an empty list, which names no miner. A
// members that is not a list of non-empty strings reads as nothing.
func committeeFromDoc(raw []byte) ([]string, bool) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, false
	}
	membersRaw, ok := doc["members"]
	if !ok {
		return []string{}, true
	}
	var members []string
	if err := json.Unmarshal(membersRaw, &members); err != nil {
		return nil, false
	}
	for _, m := range members {
		if m == "" {
			return nil, false
		}
	}
	return members, true
}

// preReplayGuard is the replay guard of a signed req, preceded by the checks of the price. The
// replay stage runs last because it records the digest; these checks can refuse too, so they run
// just before it, and a refused deposit leaves its digest unrecorded: the client sends the same
// signed message again once the fee or the committee reads.
type preReplayGuard struct {
	relay      *relay
	antireplay *Antireplay
	key        string
}

// verify answers the replay question, after the price question. The head stays nil: the relay has
// no chain head, so the replay guard runs in its degraded mode on purpose.
func (g preReplayGuard) verify(writingKey []byte, height SealedHeight, digest []byte, head *uint64) replayVerdict {
	if reason, detail := g.relay.requestRefusal(g.key); reason != "" {
		return replayVerdict{false, "", reason, detail}
	}
	return g.antireplay.verify(writingKey, height, digest, head)
}

// requestRefusal answers whether a req deposit attributed to the job's paying client may be
// written. It reads one job document for the fee and the state, so the two cannot describe
// different moments, then the assigned committee. Everything here runs after attribution, so only
// the payer of a job makes the relay read that job.
func (s *relay) requestRefusal(key string) (string, string) {
	if s.cfg.requestPrice == 0 {
		return reasonPriceUnset, fmt.Sprintf("%s is unset on this relay", requestPriceVar)
	}
	// The shape <jid>__<mid> was checked by attribution.
	i := strings.LastIndex(key, "__")
	jid, mid := key[:i], key[i+2:]
	doc, err := s.readJobDoc(jid)
	if err != nil {
		return reasonFeeUnreadable, fmt.Sprintf("the fee of job %s could not be read", pyRepr(jid, 40))
	}
	fee, feeOK := jobFeeFromDoc(doc, jid)
	state, stateOK := jobStateFromDoc(doc, jid)
	if !feeOK {
		return reasonFeeUnreadable, fmt.Sprintf("the fee of job %s could not be read", pyRepr(jid, 40))
	}
	if !stateOK {
		return reasonJobStateUnread, fmt.Sprintf("the state of job %s could not be read", pyRepr(jid, 40))
	}
	if state != jobOpenState {
		return reasonJobNotOpen, fmt.Sprintf("job %s is %s, it no longer waits for its request",
			pyRepr(jid, 40), pyRepr(state, 60))
	}
	price := s.cfg.requestPriceValue()
	if fee.Cmp(price) < 0 {
		return reasonUnderpaid, fmt.Sprintf("job escrowed %s udndr, the price is %s udndr", fee, price)
	}
	members, err := s.readCommittee(jid)
	if err != nil {
		return reasonCommitteeUnread, fmt.Sprintf("the committee of job %s could not be read", pyRepr(jid, 40))
	}
	found := false
	for _, m := range members {
		if m == mid {
			found = true
			break
		}
	}
	if !found {
		return reasonUnassignedMiner, fmt.Sprintf("%s is not in the committee the chain assigned to %s",
			pyRepr(mid, 40), pyRepr(jid, 40))
	}
	// The attestation gate of a deposit runs after the write is authorised, which for a signature
	// is after the digest is recorded; checked here as well, so an unattested miner leaves the
	// message reusable.
	if !s.binaryAssignment(mid) {
		return reasonNotAttested, "binary admission required"
	}
	if s.cfg.attestRequire && !s.attestOK(mid) {
		return reasonNotAttested, "miner not attested (DENDRA_ATTEST_REQUIRE)"
	}
	return "", ""
}

// readJobDoc fetches the job by id, the path pagination cannot truncate. Without a registry
// nothing is read, and a signed request is refused on that: no fee can be read.
func (s *relay) readJobDoc(jid string) ([]byte, error) {
	if s.jobDocReader == nil {
		return nil, fmt.Errorf("no job reader configured")
	}
	return s.jobDocReader(jid)
}

// readCommittee fetches the assigned committee of a job.
func (s *relay) readCommittee(jid string) ([]string, error) {
	if s.committeeReader == nil {
		return nil, fmt.Errorf("no committee reader configured")
	}
	raw, err := s.committeeReader(jid)
	if err != nil {
		return nil, err
	}
	members, ok := committeeFromDoc(raw)
	if !ok {
		return nil, fmt.Errorf("unreadable committee document")
	}
	return members, nil
}
