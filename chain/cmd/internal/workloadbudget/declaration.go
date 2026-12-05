package workloadbudget

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
)

const DeclareUnserved = "/dendra.jobs.v1.MsgDeclareUnserved"

// DeclarationWindow bounds the lifetime of a declaration authorized by the workload driver.
const DeclarationWindow = 3

const MaxDeclarationAttempts = 3

// DeclarationAttempt is persisted before crossing a boundary where a transaction might be sent.
// Final blocks retries until the caller has enough evidence to allow another attempt.
type DeclarationAttempt struct {
	Height   int64 `json:"height"`
	Attempts int   `json:"attempts"`
	Final    bool  `json:"final"`
}

func (a DeclarationAttempt) CanTry(height int64) bool {
	return !a.Final && a.Attempts < MaxDeclarationAttempts && height > a.Height
}

func (a DeclarationAttempt) Start(height int64) DeclarationAttempt {
	return DeclarationAttempt{Height: height, Attempts: a.Attempts + 1, Final: true}
}

func EarlyExpiry(ctx context.Context, get ReadJSON, height int64) (uint64, bool) {
	var row struct {
		Params struct {
			Blocks json.Number `json:"job_early_expiry_blocks"`
		}
	}
	if err := get(ctx, "/dendra/jobs/v1/params", height, &row); err == nil {
		if blocks, err := strconv.ParseUint(string(row.Params.Blocks), 10, 64); err == nil {
			return blocks, true
		}
	}
	return 0, false
}

// DeclarationJob verifies the opening's identity before its state is used by a declarer.
func DeclarationJob(ctx context.Context, get ReadJSON, height int64, id, owner string, fee int64) string {
	var row struct {
		Job struct {
			ID            string `json:"job_id"`
			Client, State string
			Fee           json.Number
		}
	}
	err := get(ctx, "/dendra/jobs/v1/job/"+url.PathEscape(id), height, &row)
	amount, parseErr := row.Job.Fee.Int64()
	if err != nil || parseErr != nil || fee <= 0 || amount != fee || row.Job.Client != owner || row.Job.ID != id {
		return ""
	}
	return row.Job.State
}

// answerAnchorPrefix is the store prefix of x/jobs JobAnswerAnchorKey.
var answerAnchorPrefix = "job_answer_anchor/value/"

// DeclarationEligibility reads the keeper's actual answer anchor. The opening
// and beacon heights cannot substitute for it after a deferred reveal or import.
func DeclarationEligibility(ctx context.Context, get, rpc ReadJSON, height int64, id string, early uint64) (ready, served bool) {
	if height <= 0 || early == 0 || uint64(height) <= early {
		return false, false
	}
	key := answerAnchorPrefix + id
	query := url.Values{
		"path":   {`"/store/jobs/key"`},
		"data":   {"0x" + hex.EncodeToString([]byte(key))},
		"height": {strconv.FormatInt(height, 10)},
	}
	var reply struct {
		Result struct {
			Response struct {
				// CometBFT omits the protobuf zero code on success.
				Code   json.RawMessage
				Key    []byte
				Log    string
				Height json.Number
				Value  []byte
			}
		}
	}
	if rpc(ctx, "/abci_query?"+query.Encode(), 0, &reply) != nil {
		return false, false
	}
	row := reply.Result.Response
	at, err := row.Height.Int64()
	if (len(row.Code) != 0 && string(row.Code) != "0") || string(row.Key) != key || row.Log != "" || err != nil || at != height || len(row.Value) != 8 {
		return false, false
	}
	anchor := binary.BigEndian.Uint64(row.Value)
	if uint64(height) <= anchor || uint64(height)-anchor-1 < early {
		return false, false
	}
	var committee struct{ Members []string }
	if get(ctx, "/dendra/jobs/v1/assigned_committee/"+url.PathEscape(id), height, &committee) != nil || len(committee.Members) == 0 {
		return false, false
	}
	for _, member := range committee.Members {
		if strings.TrimSpace(member) != member || member == "" || strings.Contains(member, "__") {
			return false, false
		}
		key := id + "__" + member
		first, ok := FirstCommitAtOrAfter(ctx, get, key, height)
		if !ok {
			return false, false
		}
		if first == key {
			return false, true
		}
	}
	return true, false
}

func FirstCommitAtOrAfter(ctx context.Context, get ReadJSON, key string, height int64) (string, bool) {
	query := url.Values{"pagination.key": {base64.StdEncoding.EncodeToString([]byte(key))}, "pagination.limit": {"1"}}
	var page struct {
		Rows []struct {
			ID string `json:"job_id"`
		} `json:"commit"`
		Pagination *struct {
			Next string `json:"next_key"`
		}
	}
	if err := get(ctx, "/dendra/jobs/v1/commit?"+query.Encode(), height, &page); err != nil || page.Pagination == nil || page.Rows == nil {
		return "", false
	}
	if len(page.Rows) == 0 {
		return "", page.Pagination.Next == ""
	}
	if len(page.Rows) != 1 || page.Rows[0].ID < key {
		return "", false
	}
	return page.Rows[0].ID, true
}
