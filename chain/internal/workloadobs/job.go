// Package workloadobs stores the private measurements of the project's paid jobs.
package workloadobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

type Stage struct {
	Evidence string     `json:"evidence,omitempty"`
	Height   int64      `json:"height,omitempty"`
	Time     *time.Time `json:"time,omitempty"`
}

type Debit struct {
	Hash    string    `json:"tx_hash"`
	Message string    `json:"message_type"`
	Code    uint32    `json:"code"`
	Error   string    `json:"error,omitempty"`
	Height  int64     `json:"height,omitempty"`
	Time    time.Time `json:"time"`
	Amount  int64     `json:"debited_udndr"`
}

// SettlementReopening records the pinned evidence that closed a previous signing window.
type SettlementReopening struct {
	Hash  string  `json:"tx_hash,omitempty"`
	Until int64   `json:"timeout_height"`
	Head  int64   `json:"verified_height"`
	Code  *uint32 `json:"included_code,omitempty"`
}

type Job struct {
	Reopenings []SettlementReopening `json:"settlement_reopenings,omitempty"`

	BudgetDay        string   `json:"budget_day,omitempty"`
	DebitUntil       int64    `json:"debit_until_height,omitempty"`
	OpenUntil        int64    `json:"open_until_height,omitempty"`
	OpeningUnknown   bool     `json:"opening_unknown,omitempty"`
	Interrupted      bool     `json:"interrupted,omitempty"`
	Corpus           string   `json:"corpus_sha256,omitempty"`
	Hashes           []string `json:"debit_hashes,omitempty"`
	UnknownBroadcast bool     `json:"unidentified_broadcast,omitempty"`
	Debits           []Debit  `json:"debits,omitempty"`

	Journal        string `json:"gateway_journal,omitempty"`
	NoDebit        bool   `json:"no_debit,omitempty"`
	GatewayReceipt bool   `json:"gateway_receipt,omitempty"`
	RecoveryReads  int    `json:"receipt_recovery_reads,omitempty"`
	TransportError string `json:"transport_error,omitempty"`

	MaxTokens       int64              `json:"max_tokens,omitempty"`
	FirstTokenAt    *time.Time         `json:"first_token_at,omitempty"`
	FinishedAt      *time.Time         `json:"finished_at,omitempty"`
	InputTokens     *int64             `json:"input_tokens,omitempty"`
	OutputTokens    *int64             `json:"output_tokens,omitempty"`
	JobID           string             `json:"job_id"`
	Time            time.Time          `json:"time"`
	Class           string             `json:"class"`
	Model           string             `json:"model"`
	Servers         int                `json:"serving_miners"`
	MinerID         string             `json:"miner_id,omitempty"`
	ID              string             `json:"question_id"`
	Family          string             `json:"family"`
	Seed            int64              `json:"seed"`
	Prompt          string             `json:"question"`
	Expect          string             `json:"expect"`
	Answer          *string            `json:"answer,omitempty"`
	Match           *bool              `json:"match,omitempty"`
	PromptChars     int                `json:"question_chars"`
	AnswerChars     *int               `json:"answer_chars,omitempty"`
	EndToEndRate    *float64           `json:"end_to_end_tokens_per_second,omitempty"`
	TokensPerSecond *float64           `json:"tokens_per_second,omitempty"`
	Fee             int64              `json:"quoted_fee_udndr"`
	Cost            *int64             `json:"cost_udndr,omitempty"`
	Escrow          *int64             `json:"escrow_udndr,omitempty"`
	GatewayMS       *float64           `json:"gateway_ms,omitempty"`
	RPCMS           *float64           `json:"rpc_ms,omitempty"`
	HTTPStatus      int                `json:"http_status,omitempty"`
	Error           string             `json:"error,omitempty"`
	ErrorCode       string             `json:"error_code,omitempty"`
	ChainCode       *uint32            `json:"chain_code,omitempty"`
	OpeningRefused  *bool              `json:"opening_refused,omitempty"`
	NotBroadcast    bool               `json:"not_broadcast,omitempty"`
	Retries         *int               `json:"settlement_retries,omitempty"`
	Stages          map[string]Stage   `json:"stages"`
	Durations       map[string]float64 `json:"durations_seconds,omitempty"`
	ScanError       string             `json:"stage_read_error,omitempty"`
}

// RefreshDurations keeps a missing endpoint out of the measured distribution.
func (j *Job) RefreshDurations() {
	j.EndToEndRate = nil
	if !j.Time.IsZero() && j.FinishedAt != nil && j.FinishedAt.After(j.Time) && j.OutputTokens != nil && *j.OutputTokens >= 0 {
		rate := float64(*j.OutputTokens) / j.FinishedAt.Sub(j.Time).Seconds()
		j.EndToEndRate = &rate
	}
	j.Durations = map[string]float64{}
	for _, pair := range [][2]string{{"send", "open"}, {"open", "draw"}, {"draw", "commit"}, {"commit", "reveal"}, {"reveal", "verdict"}, {"verdict", "settle"}, {"settle", "verdict"}, {"open", "settle"}, {"send", "settle"}} {
		a, b := j.Stages[pair[0]].Time, j.Stages[pair[1]].Time
		if a != nil && b != nil && !b.Before(*a) {
			j.Durations[pair[0]+"_"+pair[1]] = b.Sub(*a).Seconds()
		}
	}
}

func Save(ctx context.Context, db *sql.DB, scope telemetry.Scope, j *Job) error {
	j.RefreshDurations()
	raw, err := json.Marshal(j)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `insert into telemetry_workload_jobs (network,genesis,job_id,sent_at,body,settled_at) values($1,$2,$3,$4,$5,$6)
 on conflict(network,genesis,job_id) do update set body=excluded.body,settled_at=excluded.settled_at,sent_at=excluded.sent_at`, scope.Network, scope.Genesis, j.JobID, j.Time, string(raw), j.Stages["settle"].Time)
	if err != nil {
		return err
	}
	return ctx.Err()
}
