package jobs

import (
	autocliv1 "cosmossdk.io/api/cosmos/autocli/v1"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// AutoCLIOptions implements the autocli.HasAutoCLIConfig interface.
func (am AppModule) AutoCLIOptions() *autocliv1.ModuleOptions {
	return &autocliv1.ModuleOptions{
		Query: &autocliv1.ServiceCommandDescriptor{
			Service: types.Query_serviceDesc.ServiceName,
			RpcCommandOptions: []*autocliv1.RpcCommandOptions{
				{
					RpcMethod: "Params",
					Use:       "params",
					Short:     "Shows the parameters of the module",
				},
				{
					RpcMethod: "GetAvailChallenge",
					Use:       "get-avail-challenge",
					Short:     "Current availability challenge and its epoch",
				},
				{
					RpcMethod: "CommitteeSeedHealth",
					Use:       "committee-seed-health",
					Short:     "Health of the decentralised VRF committee randomness: source, floor, last seed, contributor count",
				},
				{
					RpcMethod: "ValidatorVrfKey",
					Use:       "validator-vrf-key [operator]",
					// The one check an operator could not run before bonding. A validator bonded without an
					// anchored key contributes nothing to the seed while every indicator says healthy.
					Short:          "VRF public key anchored for an operator; anchored=false means no key, not a failed query",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "operator"}},
				},
				{
					RpcMethod: "AssignedCommittee",
					Use:       "assigned-committee [job-id]",
					// This is not the jury. The help says so because the two names sit next to each other and
					// are easy to confuse. See `audit-committee` below.
					Short:          "Work assignment of a job, in draw order (members[0] is the primary). The audit jury is read with audit-committee",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}},
				},
				{
					RpcMethod:      "AuditCommittee",
					Use:            "audit-committee [job-id]",
					Short:          "Anchored jury of a job: the only list allowed to vote a verdict, with its seating height. --redo reads the re-adjudication jury",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}},
				},
				{
					RpcMethod: "AuditDeferred",
					Use:       "audit-deferred",
					Short:     "Audits selected but deferred: no seed yet, or a juror pool below the floor",
				},
				{
					RpcMethod: "HeldSummary",
					Use:       "held-summary",
					Short:     "Held payments (fee-hold): total, count, age of the oldest — makes \"held is not lost\" falsifiable",
				},
				{
					RpcMethod:      "RequiredStake",
					Use:            "required-stake [miner|judge|both]",
					Short:          "The stake a role must hold at a block time (--at-time, unix seconds; 0 or absent: the last block)",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "role"}},
				},
				{
					RpcMethod: "ListMiner",
					Use:       "list-miner",
					Short:     "List all miner",
				},
				{
					RpcMethod:      "GetMiner",
					Use:            "get-miner [id]",
					Short:          "Gets a miner",
					Alias:          []string{"show-miner"},
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "miner_id"}},
				},
				{
					RpcMethod: "ListJob",
					Use:       "list-job",
					Short:     "List all job",
				},
				{
					RpcMethod:      "GetJob",
					Use:            "get-job [id]",
					Short:          "Gets a job",
					Alias:          []string{"show-job"},
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}},
				},
				{
					RpcMethod: "GetPools",
					Use:       "get-pools",
					Short:     "Gets a pools",
					Alias:     []string{"show-pools"},
				},
				{
					RpcMethod: "ListCommit",
					Use:       "list-commit",
					Short:     "List all commit",
				},
				{
					RpcMethod:      "GetCommit",
					Use:            "get-commit [id]",
					Short:          "Gets a commit",
					Alias:          []string{"show-commit"},
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}},
				},
				{
					RpcMethod: "ListBeacon",
					Use:       "list-beacon",
					Short:     "List all beacon",
				},
				{
					RpcMethod:      "GetBeacon",
					Use:            "get-beacon [id]",
					Short:          "Gets a beacon",
					Alias:          []string{"show-beacon"},
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}},
				},
				{
					RpcMethod: "MinerJudge",
					Use:       "miner-judge [miner_id]",
					// Read before declaring: a second `judge = true` rewrites the declaration height and clears
					// the missed draws.
					Short:          "Judge state of a miner: declared, declaration height, last verdict height, missed draws; an id with no entry reads declared=false",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "miner_id"}},
				},
				{
					RpcMethod: "JudgeSeats",
					Use:       "judge-seats [miner_id]",
					// What a judge reads instead of the whole job list and the block results: its open seats and
					// their clocks. A walk cut by its bound answers next_key, passed back with --start-after.
					Short:          "Open jury seats of a miner, each with its jury's clock (anchoring height, round, commit and reveal end) and this seat's seal and reveal; next_key resumes with --start-after",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "miner_id"}},
				},
			},
		},
		Tx: &autocliv1.ServiceCommandDescriptor{
			Service:              types.Msg_serviceDesc.ServiceName,
			EnhanceCustomCommand: true, // only required if you want to use the custom command
			RpcCommandOptions: []*autocliv1.RpcCommandOptions{
				{
					RpcMethod: "UpdateParams",
					Skip:      true, // skipped because authority gated
				},
				{
					RpcMethod: "ProveAvailability",
					Use:       "prove-availability [miner-id] [challenge] [vrf_proof]",
					// kit_version is a flag (--kit-version): AutoCLI allows one optional positional argument,
					// and vrf_proof already holds that place. Omitted, it reads 0, which an armed
					// min_kit_version refuses.
					Short:          "Prove availability by answering the challenge of the current epoch (--kit-version: the kit number the operator runs)",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "miner_id"}, {ProtoField: "challenge"}, {ProtoField: "vrf_proof", Optional: true}},
				},
				{
					RpcMethod:      "DeclareJudge",
					Use:            "declare-judge [miner_id] [judge]",
					Short:          "Enter (true) or leave (false) the jury pool for a miner, signed by its operator",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "miner_id"}, {ProtoField: "judge"}},
				},
				{
					RpcMethod:      "SealVerdict",
					Use:            "seal-verdict [job_id] [miner_id] [jury] [round] [seal]",
					Short:          "Commit a seat's sealed verdict during the commit phase, signed by the miner's operator",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}, {ProtoField: "miner_id"}, {ProtoField: "jury"}, {ProtoField: "round"}, {ProtoField: "seal"}},
				},
				{
					RpcMethod:      "RevealVerdict",
					Use:            "reveal-verdict [job_id] [miner_id] [jury] [round] [vote] [salt]",
					Short:          "Open a seat's sealed verdict during the reveal phase, signed by the miner's operator",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}, {ProtoField: "miner_id"}, {ProtoField: "jury"}, {ProtoField: "round"}, {ProtoField: "vote"}, {ProtoField: "salt"}},
				},
				{
					RpcMethod:      "PostJudgeWeights",
					Use:            "post-judge-weights [period]",
					Short:          "Post the judges' weight list of one period (judge_weights_signer only); the list goes in --entries",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "period"}},
				},
				{
					RpcMethod:      "PostTrapRoot",
					Use:            "post-trap-root [period] [root]",
					Short:          "Publish the root of one period's traps (judge_weights_signer only)",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "period"}, {ProtoField: "root"}},
				},
				{
					RpcMethod:      "AddStake",
					Use:            "add-stake [miner_id] [amount]",
					Short:          "Add udndr to a miner's own stake, signed by its creator",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "miner_id"}, {ProtoField: "amount"}},
				},
				{
					RpcMethod:      "UnbondStake",
					Use:            "unbond-stake [miner_id] [amount]",
					Short:          "Withdraw udndr from a miner's own stake; it is paid to the creator after stake.unbonding_seconds and stays slashable until then",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "miner_id"}, {ProtoField: "amount"}},
				},
				{
					RpcMethod: "AttestCards",
					Skip:      true, // signed by the hardware registry's service, never typed by hand
				},
				{
					RpcMethod:      "RevokeCards",
					Use:            "revoke-cards [addresses]",
					Short:          "Remove the card attestation of each address, signed by card_proof.attestor",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "addresses", Varargs: true}},
				},
				{
					RpcMethod:      "DeclareUnserved",
					Use:            "declare-unserved [job-id]",
					Short:          "Declare that no committee member served a job within job_early_expiry_blocks; the end of the block judges it and returns the fee to the client",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}},
				},
				{
					RpcMethod:      "SubmitVrfBeacon",
					Use:            "submit-vrf-beacon [job_id] [vrf_proof]",
					Short:          "Post a job's committee seed through a VRF proof",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}, {ProtoField: "vrf_proof"}},
				},
				{
					RpcMethod:      "RotateMinerKeys",
					Use:            "rotate-miner-keys [miner_id]",
					Short:          "Rotate a miner's encryption and VRF keys (--new-enc-pubkey / --new-vrf-pubkey)",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "miner_id"}},
				},
				{
					RpcMethod:      "RegisterValidatorVrfKey",
					Use:            "register-validator-vrf-key [vrf_pubkey] [vrf_pop]",
					Short:          "Anchor a validator's VRF public key (32 bytes, hex) with its proof-of-possession (a VRF proof over dendra/vrf-pop/<creator>)",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "vrf_pubkey"}, {ProtoField: "vrf_pop"}},
				},
				{
					RpcMethod:      "SetServedModels",
					Use:            "set-served-models [miner_id] [model_id]...",
					Short:          "Replace the list of registered models the miner serves (no model id clears it); signed by the operator",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "miner_id"}, {ProtoField: "model_ids", Varargs: true}},
				},
				{
					RpcMethod: "CreateMiner",
					Use:       "create-miner [miner_id] [operator] [region] [stake] [enc_pubkey]",
					Short:     "Create a new miner (enc_pubkey: its X25519 key, 32 bytes hex, required by the chain)",
					// enc_pubkey is required: CreateMiner refuses a registration without it (x/jobs/types/enc_pubkey.go::ValidEncPubkey).
					// vrf_pubkey is a flag (--vrf-pubkey).
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "miner_id"}, {ProtoField: "operator"}, {ProtoField: "region"}, {ProtoField: "stake"}, {ProtoField: "enc_pubkey"}},
				},
				{
					RpcMethod:      "UpdateMiner",
					Use:            "update-miner [miner_id] [operator] [region] [stake]",
					Short:          "Update miner",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "miner_id"}, {ProtoField: "operator"}, {ProtoField: "region"}, {ProtoField: "stake"}},
				},
				{
					RpcMethod:      "DeleteMiner",
					Use:            "delete-miner [miner_id]",
					Short:          "Delete miner",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "miner_id"}},
				},
				{
					RpcMethod:      "CreateJob",
					Use:            "create-job [job_id] [client] [miner-id] [fee] [state]",
					Short:          "Create a new job",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}, {ProtoField: "client"}, {ProtoField: "miner_id"}, {ProtoField: "fee"}, {ProtoField: "state"}},
				},
				{
					RpcMethod:      "UpdateJob",
					Use:            "update-job [job_id] [client] [miner-id] [fee] [state]",
					Short:          "Update job",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}, {ProtoField: "client"}, {ProtoField: "miner_id"}, {ProtoField: "fee"}, {ProtoField: "state"}},
				},
				{
					RpcMethod:      "DeleteJob",
					Use:            "delete-job [job_id]",
					Short:          "Delete job",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}},
				},
				{
					RpcMethod:      "CreatePools",
					Use:            "create-pools [miner-paid] [validators] [team] [treasury]",
					Short:          "Create pools",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "miner_paid"}, {ProtoField: "validators"}, {ProtoField: "team"}, {ProtoField: "treasury"}},
				},
				{
					RpcMethod:      "UpdatePools",
					Use:            "update-pools [miner-paid] [validators] [team] [treasury]",
					Short:          "Update pools",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "miner_paid"}, {ProtoField: "validators"}, {ProtoField: "team"}, {ProtoField: "treasury"}},
				},
				{
					RpcMethod: "DeletePools",
					Use:       "delete-pools",
					Short:     "Delete pools",
				},
				{
					RpcMethod:      "SlashMiner",
					Use:            "slash-miner [miner-id]",
					Short:          "Send a slash-miner tx",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "miner_id"}},
				},
				{
					RpcMethod:      "ClaimSubsidy",
					Use:            "claim-subsidy [miner-id]",
					Short:          "Send a claim-subsidy tx",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "miner_id"}},
				},
				{
					RpcMethod:      "ReportDivergence",
					Use:            "report-divergence [job-id] [miner-commit] [correct-commit]",
					Short:          "Send a report-divergence tx",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}, {ProtoField: "miner_commit"}, {ProtoField: "correct_commit"}},
				},
				{
					RpcMethod: "RewardTraining",
					Skip:      true, // dormant: the handler refuses every signer (msg_server_reward_training.go)
				},
				{
					RpcMethod:      "PayReal",
					Use:            "pay-real [recipient] [amount]",
					Short:          "Send a pay-real tx",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "recipient"}, {ProtoField: "amount"}},
				},
				{
					RpcMethod:      "CreateCommit",
					Use:            "create-commit [job_id] [prompt-commit] [result-commit] [kind]",
					Short:          "Create a new commit",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}, {ProtoField: "prompt_commit"}, {ProtoField: "result_commit"}, {ProtoField: "kind"}},
				},
				{
					RpcMethod:      "UpdateCommit",
					Use:            "update-commit [job_id] [prompt-commit] [result-commit] [kind]",
					Short:          "Update commit",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}, {ProtoField: "prompt_commit"}, {ProtoField: "result_commit"}, {ProtoField: "kind"}},
				},
				{
					RpcMethod:      "DeleteCommit",
					Use:            "delete-commit [job_id]",
					Short:          "Delete commit",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}},
				},
				{
					RpcMethod:      "FinalizeJob",
					Use:            "finalize-job [job-id]",
					Short:          "Send a finalize-job tx",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}},
				},
				{
					RpcMethod:      "SettlePay",
					Use:            "settle-pay [job-id] [amount]",
					Short:          "Send a settle-pay tx",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}, {ProtoField: "amount"}},
				},
				{
					RpcMethod:      "OpenJob",
					Use:            "open-job [job-id] [fee]",
					Short:          "Open a job and escrow its fee (--model-id: the registered model, required when the registry is enforced)",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}, {ProtoField: "fee"}},
				},
				{
					RpcMethod:      "Payout",
					Use:            "payout [job-id] [amount]",
					Short:          "Send a payout tx",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}, {ProtoField: "amount"}},
				},
				{
					RpcMethod:      "VerifySemantic",
					Use:            "verify-semantic [job-id] [threshold-bps]",
					Short:          "Send a verify-semantic tx",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}, {ProtoField: "threshold_bps"}},
				},
				{
					RpcMethod:      "CreateBeacon",
					Use:            "create-beacon [job_id] [seed]",
					Short:          "Create a new beacon",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}, {ProtoField: "seed"}},
				},
				{
					RpcMethod:      "UpdateBeacon",
					Use:            "update-beacon [job_id] [seed]",
					Short:          "Update beacon",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}, {ProtoField: "seed"}},
				},
				{
					RpcMethod:      "DeleteBeacon",
					Use:            "delete-beacon [job_id]",
					Short:          "Delete beacon",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}},
				},
				{
					RpcMethod:      "SettleSemantic",
					Use:            "settle-semantic [job-id] [reward] [threshold-bps]",
					Short:          "Send a settle-semantic tx",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "job_id"}, {ProtoField: "reward"}, {ProtoField: "threshold_bps"}},
				},
			},
		},
	}
}
