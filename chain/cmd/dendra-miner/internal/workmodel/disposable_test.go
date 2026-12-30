//go:build disposable

package workmodel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/core/header"
	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	"github.com/cometbft/cometbft/crypto/ed25519"
	proto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmt "github.com/cometbft/cometbft/types"
	db "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	sims "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	auth "github.com/cosmos/cosmos-sdk/x/auth/types"
	bank "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/app"
	emission "github.com/DendraNetwork/dendra-network/chain/x/emission/keeper"
	et "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
	jobs "github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	jt "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	registry "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/keeper"
	mr "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// Drive the application and its message servers in memory. No validator,
// operator or client needs a signing key, a listener or a process.
func TestDisposableWorkModel(t *testing.T) {
	const chain = "work-change"
	const old = "text-12gb"
	const next = "gemma-4-12b"
	const start, sunset = 20, 110
	checked := func(err error) { t.Helper(); require.NoError(t, err) }
	a := app.New(log.NewNopLogger(), db.NewMemDB(), true, sims.AppOptionsMap{flags.FlagHome: t.TempDir()}, baseapp.SetChainID(chain))
	defer a.Close()
	validator := cmt.NewValidator(ed25519.PubKey(bytes.Repeat([]byte{7}, 32)), 1)
	validators := cmt.NewValidatorSet([]*cmt.Validator{validator})
	var accounts []auth.GenesisAccount
	var balances []bank.Balance
	for i := 1; i <= 3; i++ {
		addr := sdk.AccAddress(bytes.Repeat([]byte{byte(i)}, 20))
		accounts = append(accounts, auth.NewBaseAccountWithAddress(addr))
		coins := sdk.NewCoins(sdk.NewInt64Coin("udndr", 1000000), sdk.NewInt64Coin(sdk.DefaultBondDenom, 1000000000))
		balances = append(balances, bank.Balance{Address: addr.String(), Coins: coins})
	}
	balances = append(balances, bank.Balance{Address: auth.NewModuleAddress(et.ModuleName).String(), Coins: sdk.NewCoins(sdk.NewCoin("udndr", sdkmath.NewIntFromUint64(emission.GenesisReserveU)))})
	codec := a.AppCodec()
	genesis, err := sims.GenesisStateWithValSet(codec, a.DefaultGenesis(), validators, accounts, balances...)
	checked(err)
	var j jt.GenesisState
	codec.MustUnmarshalJSON(genesis[jt.ModuleName], &j)
	j.Params.EnforceModelRegistry = true
	j.Params.SealedVerdicts = true
	j.Params.VerdictCommitBlocks = 15
	j.Params.VerdictRevealBlocks = 15
	j.Params.AuditMaxRounds = 1
	j.Params.AuditUnwindBlocks = 240
	j.Params.AuditSampleBps = 500
	genesis[jt.ModuleName] = codec.MustMarshalJSON(&j)
	model := func(id string, kind mr.ModelKind) mr.Model {
		m := mr.Model{Id: id, Kind: kind, ParamCount: 12000000000, MinMemMb: 12288, ActivateHeight: 1, License: "apache-2.0", Engines: []string{"ollama-0.34.4"}, Compute: mr.ComputeConfig{Engine: "ollama-0.34.4", KvCacheType: "f16", ParallelSlots: 1, ContextTokens: 4096},
			Artifacts: []mr.Artifact{{Path: "model.gguf", Sha256: digest([]byte(id)), SizeBytes: 4 << 30, HfRepo: "org/model", HfRevision: strings.Repeat("a", 40), Role: mr.ArtifactRole_ARTIFACT_ROLE_WEIGHTS, Format: "gguf", MerkleRoot: digest([]byte("root" + id))}}}
		if mr.IsWorkKind(kind) {
			m.MinJobFeeUdndr, m.PriceOutPerMtokUdndr, m.PriceInPerMtokUdndr = 1, 1, 1
		}
		return m
	}
	first := model(old, mr.ModelKind_MODEL_KIND_TEXT)
	first.Artifacts[0].Sha256 = Lookup(old).SHA
	successor := model(next, first.Kind)
	successor.Replaces, successor.ActivateHeight = old, start
	entry := Lookup(old)
	entry.ID, entry.SHA = next, successor.Artifacts[0].Sha256
	original := catalog
	catalog = append(catalog, entry)
	defer func() { catalog = original }()
	genesis[mr.ModuleName] = codec.MustMarshalJSON(&mr.GenesisState{Params: mr.NewParams(10, 90), Models: []mr.Model{first, model("judge", mr.ModelKind_MODEL_KIND_JUDGE), model("embed", mr.ModelKind_MODEL_KIND_EMBEDDING)}})
	state, err := json.Marshal(genesis)
	checked(err)
	epoch := time.Unix(1800000000, 0).UTC()
	_, err = a.InitChain(&abci.RequestInitChain{ChainId: chain, InitialHeight: 1, Time: epoch, ConsensusParams: sims.DefaultConsensusParams, AppStateBytes: state})
	checked(err)
	var ctx sdk.Context
	bankOf := func(i int) int64 {
		return a.BankKeeper.GetBalance(ctx, accounts[i].GetAddress(), "udndr").Amount.Int64()
	}
	srv := jobs.NewMsgServerImpl(a.JobsKeeper)
	reg := registry.NewMsgServerImpl(a.ModelregistryKeeper)
	query := registry.NewQueryServerImpl(a.ModelregistryKeeper)
	gov := sdk.AccAddress(a.ModelregistryKeeper.GetAuthority()).String()
	dirs := []string{t.TempDir(), t.TempDir()}
	ids := [2]string{}
	served := [2]string{}
	switched := [2]int64{}
	type task struct {
		job, id string
		slot    int
		before  int64
	}
	var tasks []task
	client := accounts[2].GetAddress().String()
	for h := int64(1); h <= 130; h++ {
		at := epoch.Add(time.Duration(h) * 5 * time.Second)
		_, err = a.FinalizeBlock(&abci.RequestFinalizeBlock{Height: h, Time: at, NextValidatorsHash: validators.Hash(), ProposerAddress: validator.Address})
		checked(err)
		_, err = a.Commit()
		checked(err)
		ctx = a.NewUncachedContext(false, proto.Header{Height: h, ChainID: chain, Time: at}).WithHeaderInfo(header.Info{Height: h, ChainID: chain, Time: at})
		if h == 10 {
			_, err = reg.RegisterModel(ctx, &mr.MsgRegisterModel{Authority: gov, Model: successor})
			checked(err)
			_, err = reg.DeregisterModel(ctx, &mr.MsgDeregisterModel{Authority: gov, Id: old, SunsetHeight: sunset})
			checked(err)
		}
		cur, err := query.CurrentModels(ctx, &mr.QueryCurrentModelsRequest{})
		checked(err)
		all, err := query.Models(ctx, &mr.QueryModelsRequest{})
		checked(err)
		s := Schedule{Height: cur.Height}
		for _, m := range all.Models {
			if m.Kind == first.Kind {
				s.Models = append(s.Models, Registration{ID: m.Id, SHA: m.Artifacts[0].Sha256, Activate: m.ActivateHeight, Sunset: m.SunsetHeight, Replaces: m.Replaces, Revoked: m.RevokedHeight})
			}
		}
		for i, n := range []int{1, 6} {
			addr := accounts[i].GetAddress()
			row := fmt.Sprintf("GPU-%08d-2222-3333-4444-555555555555 13000 12000", n)
			ready := ""
			if h > 10 {
				ready = next
			}
			d, err := (Rollout{Schedule: s, Installed: served[i], Ready: ready}).UpdateBudget(dirs[i], strings.NewReader(row), h == 1, at, "")
			checked(err)
			require.Empty(t, d.Warning)
			if h == 10 {
				require.Equal(t, next, d.Fetch)
			}
			if h < start {
				require.Equal(t, old, d.Model)
			}
			if h == 1 {
				ids[i], err = jt.DeriveMinerID(addr)
				checked(err)
				_, err = srv.CreateMiner(ctx, &jt.MsgCreateMiner{Creator: addr.String(), Operator: addr.String(), MinerId: ids[i], EncPubkey: digest(addr), Stake: 100000, ServedModels: []string{old, "embed", "judge"}})
				checked(err)
			} else if served[i] != d.Model {
				require.Zero(t, switched[i])
				switched[i] = h
				_, err = srv.SetServedModels(ctx, &jt.MsgSetServedModels{Creator: addr.String(), MinerId: ids[i], ModelIds: []string{d.Model, "embed", "judge"}})
				checked(err)
			}
			served[i] = d.Model
		}
		if h == start {
			require.Len(t, cur.Work, 2)
		}
		if h == sunset {
			require.Len(t, cur.Work, 1)
			require.Equal(t, next, cur.Work[0].Model.Id)
		}
		if h == 30 || h == 111 {
			if h == 30 {
				require.Equal(t, [2]string{old, next}, served)
			} else {
				require.Equal(t, [2]string{next, next}, served)
				_, err = srv.OpenJob(ctx, &jt.MsgOpenJob{Creator: client, JobId: "expired", Fee: 100, ModelId: old})
				require.ErrorContains(t, err, "not active")
			}
			for i, id := range served {
				if h == 111 && i == 1 {
					break
				}
				job := fmt.Sprintf("job%dslot%d", h, i)
				_, err = srv.OpenJob(ctx, &jt.MsgOpenJob{Creator: client, JobId: job, Fee: 100, ModelId: id})
				checked(err)
				tasks = append(tasks, task{job: job, id: id})
			}
		}
		if h == 32 || h == 113 {
			for i, job := range tasks {
				if job.before != 0 {
					continue
				}
				members, err := jobs.NewQueryServerImpl(a.JobsKeeper).AssignedCommittee(ctx, &jt.QueryAssignedCommitteeRequest{JobId: job.job})
				checked(err)
				who := members.Members[0]
				slot := 0
				if who == ids[1] {
					slot = 1
				}
				require.Equal(t, ids[slot], who)
				require.Equal(t, job.id, served[slot])
				tasks[i].slot, tasks[i].before = slot, bankOf(slot)
				m, err := a.ModelregistryKeeper.Models.Get(ctx, job.id)
				checked(err)
				_, err = srv.CreateCommit(ctx, &jt.MsgCreateCommit{Creator: accounts[slot].GetAddress().String(), JobId: job.job + "__" + who, ModelId: m.Id, WeightsHash: m.Artifacts[0].Sha256, ConfigHash: m.Compute.Digest(), AnswerHash: jt.AnswerHash(job.job, who, "", "salt", []byte("answer")), ResultCommit: jt.EmbeddingHash(job.job, who, "", "salt", "1,2,3")})
				checked(err)
				_, err = srv.SettleSemantic(ctx, &jt.MsgSettleSemantic{Creator: client, JobId: job.job})
				checked(err)
			}
		}
		if h == 50 || h == 130 {
			for _, job := range tasks {
				if h == 130 && job.job != "job111slot0" {
					continue
				}
				stored, err := a.JobsKeeper.Job.Get(ctx, job.job)
				checked(err)
				require.Equal(t, job.id, stored.ModelId)
				require.Contains(t, stored.State, "paid")
				require.Equal(t, int64(80), bankOf(job.slot)-job.before, job.job)
			}
		}
	}
	require.Len(t, tasks, 3)
	require.NotEqual(t, switched[0], switched[1])
	for _, height := range switched {
		require.GreaterOrEqual(t, height, int64(start))
		require.Less(t, height, int64(80))
	}
	t.Logf("switches %v, paid jobs %v", switched, tasks)
}
