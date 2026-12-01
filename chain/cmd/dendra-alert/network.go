package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The network command prints the state of a public network, the testnet or the mainnet (DENDRA_ALERT_NETWORK),
// from public endpoints only: the chain RPC and REST, the capacity registry and the season programme API (the
// testnet only: the mainnet has neither) and network-info.txt. It needs no webhook and no
// state directory, reads nothing on the host and writes nothing, so it runs from any machine. Its
// settings come from the environment, then from the defaults below; the settings file is not read.
//
// A field the feeds leave out is the zero of its type, as in the board. A source that cannot be read, or a
// figure a source cannot measure, shows as "?" and makes the exit code 1. So does a line that reads a defect: a
// block older than the stall limit, a decentralized seed that is absent, a VRF key that is not the expected one.

const (
	setNetwork     = "DENDRA_ALERT_NETWORK"
	setNetRPC      = "DENDRA_ALERT_NET_RPC_URL"
	setNetREST     = "DENDRA_ALERT_NET_REST_URL"
	setNetCapacity = "DENDRA_ALERT_NET_CAPACITY_URL"
	setNetInfo     = "DENDRA_ALERT_NET_INFO_URL"
	setNetWindow   = "DENDRA_ALERT_NET_WINDOW_BLOCKS"
	setNetStallS   = "DENDRA_ALERT_NET_STALL_S"
	setNetVRFOp    = "DENDRA_ALERT_NET_VRF_OPERATOR"
	setNetVRFKey   = "DENDRA_ALERT_NET_VRF_PUBKEY"
)

// The two networks the command knows. The testnet is the default.
const (
	netTestnet = "testnet"
	netMainnet = "mainnet"
)

// netSettingDefs are the settings only the network command reads, with the defaults of the testnet. It also
// reads DENDRA_ALERT_PROGRAMME_URL and DENDRA_ALERT_READ_TIMEOUT_S, whose entries are in settingDefs. The
// defaults of the mainnet are in netDefaultsOf.
var netSettingDefs = []setting{
	{setNetwork, netTestnet, "network to read: testnet or mainnet; sets the defaults of the addresses and of the stall limit below"},
	{setNetRPC, "https://testnet-api.dendranetwork.com/rpc", "public RPC of the validator, for the height and the block interval (mainnet: https://api.dendranetwork.com/rpc)"},
	{setNetREST, "https://testnet-api.dendranetwork.com/rest", "public REST of the validator, for the governance proposals, the seed health and the VRF key (mainnet: https://api.dendranetwork.com/rest)"},
	{setNetCapacity, "https://testnet-api.dendranetwork.com/capacity", "public capacity registry (mainnet: none, the lines do not apply)"},
	{setNetInfo, "https://testnet-api.dendranetwork.com/network-info.txt", "public network-info file, consensus epoch, kit version and floor (mainnet: https://api.dendranetwork.com/network-info.txt)"},
	{setNetWindow, "1000", "blocks back from the latest one over which the block interval is measured"},
	{setNetStallS, "120", "seconds the latest block may be old before the height line is a defect (mainnet: 60)"},
	{setNetVRFOp, "", "dendra1 address of the operator of the project validator, whose anchored VRF key is checked; set with DENDRA_ALERT_NET_VRF_PUBKEY or not at all"},
	{setNetVRFKey, "", "expected VRF public key of that validator, 64 lowercase hex characters; set with DENDRA_ALERT_NET_VRF_OPERATOR or not at all"},
}

// netDefaults are the defaults that depend on the network. An empty capacity or programme address means the
// network has no such source.
type netDefaults struct {
	rpc, rest, capacity, info, programme string
	stallS                               string
}

// netDefaultsOf gives the defaults of a network, and false for a name the command does not know.
func netDefaultsOf(network string) (netDefaults, bool) {
	switch network {
	case netTestnet:
		return netDefaults{
			rpc: "https://testnet-api.dendranetwork.com/rpc", rest: "https://testnet-api.dendranetwork.com/rest",
			capacity: "https://testnet-api.dendranetwork.com/capacity", info: "https://testnet-api.dendranetwork.com/network-info.txt",
			programme: defaultOf(setProgramme), stallS: "120",
		}, true
	case netMainnet:
		// The mainnet has no capacity registry and no season programme; its blocks come every 5 s.
		return netDefaults{
			rpc: "https://api.dendranetwork.com/rpc", rest: "https://api.dendranetwork.com/rest",
			info: "https://api.dendranetwork.com/network-info.txt", stallS: "60",
		}, true
	}
	return netDefaults{}, false
}

// govVoting is the status the proposals request asks for, and the only one a listed proposal may carry.
const govVoting = "PROPOSAL_STATUS_VOTING_PERIOD"

// maxProposals is the page size asked for; a longer list is reported as unread, never cut.
const maxProposals = 100

type netConfig struct {
	network                              string
	rpc, rest, capacity, info, programme string // capacity and programme are empty on a network without them
	window                               int64
	readS                                int
	stallS                               int
	vrfOperator, vrfPubkey               string // both set or both empty
}

func defaultOf(name string) string {
	for _, list := range [][]setting{netSettingDefs, settingDefs} {
		for _, s := range list {
			if s.name == name {
				return s.def
			}
		}
	}
	return ""
}

// vrfOperatorRE is a dendra1 account address: the bech32 alphabet after the prefix, 32 characters of data for
// a 20-byte address and 6 of checksum. The checksum itself is not verified here; the chain answers for an
// address it does not know.
var vrfOperatorRE = regexp.MustCompile(`^dendra1[qpzry9x8gf2tvdw0s3jn54khce6mua7l]{38}$`)

var vrfPubkeyRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

func loadNetConfig(getenv func(string) string) (netConfig, error) {
	var c netConfig
	c.network = getenv(setNetwork)
	if c.network == "" {
		c.network = defaultOf(setNetwork)
	}
	nd, ok := netDefaultsOf(c.network)
	if !ok {
		return c, fmt.Errorf("%s must be %s or %s (read %q)", setNetwork, netTestnet, netMainnet, clean(c.network, 30))
	}
	netDef := map[string]string{setNetRPC: nd.rpc, setNetREST: nd.rest, setNetCapacity: nd.capacity,
		setNetInfo: nd.info, setProgramme: nd.programme, setNetStallS: nd.stallS}
	get := func(name string) string {
		if v := getenv(name); v != "" {
			return v
		}
		if v, ok := netDef[name]; ok {
			return v
		}
		return defaultOf(name)
	}
	c.rpc = strings.TrimRight(get(setNetRPC), "/")
	c.rest = strings.TrimRight(get(setNetREST), "/")
	c.capacity = get(setNetCapacity)
	c.info = get(setNetInfo)
	c.programme = strings.TrimRight(get(setProgramme), "/")
	for _, p := range []struct {
		n, v     string
		optional bool // a network may have no such source; an empty address then means it does not apply
	}{{setNetRPC, c.rpc, false}, {setNetREST, c.rest, false}, {setNetCapacity, c.capacity, true},
		{setNetInfo, c.info, false}, {setProgramme, c.programme, true}} {
		if p.optional && p.v == "" {
			continue
		}
		if !strings.HasPrefix(p.v, "http://") && !strings.HasPrefix(p.v, "https://") {
			return c, fmt.Errorf("%s must be an http or https URL (read %q)", p.n, p.v)
		}
	}
	c.vrfOperator, c.vrfPubkey = getenv(setNetVRFOp), getenv(setNetVRFKey)
	if (c.vrfOperator == "") != (c.vrfPubkey == "") {
		return c, fmt.Errorf("%s and %s must be set together or not at all", setNetVRFOp, setNetVRFKey)
	}
	if c.vrfOperator != "" {
		if !vrfOperatorRE.MatchString(c.vrfOperator) {
			return c, fmt.Errorf("%s must be a dendra1 address of 45 bech32 characters (read %q)", setNetVRFOp, clean(c.vrfOperator, 60))
		}
		if !vrfPubkeyRE.MatchString(c.vrfPubkey) {
			return c, fmt.Errorf("%s must be 64 lowercase hex characters (read %q)", setNetVRFKey, clean(c.vrfPubkey, 70))
		}
	}
	rawStall := get(setNetStallS)
	st, err := strconv.Atoi(rawStall)
	if err != nil || st < 1 {
		return c, fmt.Errorf("%s must be a whole number of at least 1 (read %q)", setNetStallS, rawStall)
	}
	c.stallS = st
	rawWindow := get(setNetWindow)
	w, err := strconv.ParseInt(rawWindow, 10, 64)
	if err != nil || w < 1 {
		return c, fmt.Errorf("%s must be a whole number of at least 1 (read %q)", setNetWindow, rawWindow)
	}
	c.window = w
	raw := get(setReadS)
	readS, err := strconv.Atoi(raw)
	if err != nil || readS < 1 {
		return c, fmt.Errorf("%s must be a whole number of at least 1 (read %q)", setReadS, raw)
	}
	c.readS = readS
	return c, nil
}

// appConfig is the configuration the shared readers (checkBlocks, readFeed) take. They read only the
// RPC, capacity and programme addresses and the timeout; stallS is a limit these reads never apply.
func (c netConfig) appConfig() config {
	return config{rpcURL: c.rpc, capacity: c.capacity, programme: c.programme, readS: c.readS, stallS: 1}
}

// netHelp lists the settings of the network command with their defaults.
func netHelp() string {
	var b strings.Builder
	for _, s := range netSettingDefs {
		def := s.def
		if def == "" {
			def = "(not set)"
		}
		fmt.Fprintf(&b, "  %-38s %s\n      %s\n", s.name, def, s.doc)
	}
	return b.String()
}

// ------------------------------------------------------------------------------------------ state

// A section holds what one source gave. A figure that source could not give is unknown (fig.ok false) and
// the reason is in Errs, so that every "?" of the output has a reason beside it.

type chainState struct {
	Height    fig
	BlockTime time.Time // zero when the height could not be read
	// Interval is the mean time between two blocks over the Blocks blocks from FromHeight to Height.
	Interval   time.Duration
	Blocks     int64 // 0 while the interval is unknown
	FromHeight int64
	Errs       []error
}

type capacityState struct {
	// NotApplicable is set on a network that has no capacity registry: there is nothing to read, and nothing
	// is unknown.
	NotApplicable          bool
	LiveNodes, ProvenNodes fig
	Registered, Present    fig
	OnchainMeasured        bool
	Kits                   []kitCount // proven nodes by kit, highest kit first
	KitsKnown              bool
	JudgesActive           fig
	Errs                   []error
}

type proposalState struct {
	ID        string
	Title     string
	EndsAt    time.Time // zero when the proposal carries no readable end time
	Expedited bool
}

type proposalsState struct {
	Voting []proposalState
	Read   bool // the list was read in full
	Errs   []error
}

type seasonState struct {
	NotApplicable bool // the network has no season programme
	Day           fig
	Ended         jbool
	EndsAt        time.Time // zero when the programme carries no readable end time
	Ungraded      []int
	UngradedKnown bool
	Errs          []error
}

// infoState holds the lines of network-info.txt the command shows. A kit version or floor of 0 is one the
// file does not announce (the publisher leaves the line out then); the epoch is always published.
type infoState struct {
	Epoch       fig
	KitVersion  fig
	KitMin      fig
	KitDeadline time.Time // zero when none is announced
	// KitDeadlineBad is set when the file carries a KIT_DEADLINE that does not read; the deadline is then
	// unknown, where a zero KitDeadline alone means none is announced.
	KitDeadlineBad bool
	Errs           []error
}

// jobsParamsState holds the x/jobs parameter the command shows. MinKitVersion is the on-chain floor, set by
// governance; it is distinct from KIT_MIN of network-info.txt, which the relay and the faucet enforce.
type jobsParamsState struct {
	MinKitVersion fig // 0 means no floor is enforced
	Errs          []error
}

// seedState is the committee seed health of x/jobs, from the REST. Read is set when the answer was read in
// full; the figures are the zero of their type until then.
type seedState struct {
	Read                          bool
	Source                        int64 // committee_seed_source: 0 legacy, 1 decentralized VRF
	MinContributors, Contributors int64
	LatestHeight, CurrentHeight   int64
	HasRecent                     bool
	PowerBps, MinPowerBps         int64
	Errs                          []error
}

// vrfState is the VRF key anchored for the operator the settings name. Configured is false when they name none.
type vrfState struct {
	Configured bool
	Operator   string
	Expected   string // the key the settings expect
	Read       bool
	Anchored   bool
	Pubkey     string // lowercase hex, as anchored; empty when nothing is anchored
	Errs       []error
}

// networkState is the state of the network at At, as the public endpoints give it.
type networkState struct {
	At        time.Time
	Window    int64 // blocks the interval was asked over
	StallS    int   // seconds the latest block may be old before the height line is a defect
	Chain     chainState
	Capacity  capacityState
	Proposals proposalsState
	Season    seasonState
	Info      infoState
	Params    jobsParamsState
	Seed      seedState
	VRF       vrfState
}

// failures lists every source that could not be read in full, in the order of the output.
func (n networkState) failures() []sourceErr {
	var out []sourceErr
	for _, s := range []struct {
		name string
		errs []error
	}{{"chain", n.Chain.Errs}, {"network-info", n.Info.Errs}, {"jobs-params", n.Params.Errs}, {"seed", n.Seed.Errs},
		{"vrf-key", n.VRF.Errs}, {"capacity", n.Capacity.Errs}, {"proposals", n.Proposals.Errs}, {"season", n.Season.Errs}} {
		for _, err := range s.errs {
			out = append(out, sourceErr{s.name, err})
		}
	}
	return out
}

// readNetwork reads every source side by side, so that the command waits for the slowest and not for the
// sum. It writes nothing.
func (a *app) readNetwork(ctx context.Context, nc netConfig) networkState {
	n := networkState{At: a.now(), Window: nc.window, StallS: nc.stallS}
	var wg sync.WaitGroup
	wg.Add(8)
	go func() { defer wg.Done(); n.Chain = a.readChain(ctx, nc.window) }()
	go func() { defer wg.Done(); n.Info = a.readInfo(ctx, nc.info) }()
	go func() { defer wg.Done(); n.Params = a.readJobsParams(ctx, nc.rest) }()
	go func() { defer wg.Done(); n.Seed = a.readSeed(ctx, nc.rest) }()
	go func() { defer wg.Done(); n.VRF = a.readVRFKey(ctx, nc) }()
	go func() { defer wg.Done(); n.Capacity = a.readCapacity(ctx) }()
	go func() { defer wg.Done(); n.Proposals = a.readProposals(ctx, nc.rest) }()
	go func() { defer wg.Done(); n.Season = a.readSeason(ctx) }()
	wg.Wait()
	return n
}

// readChain reads the latest block as the blocks check does, then the block window blocks back (or block 1
// when the chain is younger) to measure the interval.
func (a *app) readChain(ctx context.Context, window int64) chainState {
	st := newState() // the check records what it saw here; this read keeps no record
	r := a.checkBlocks(ctx, &st)
	if r.Err != nil {
		return chainState{Errs: []error{r.Err}}
	}
	c := chainState{Height: fig{n: r.fig.height, ok: true}, BlockTime: r.fig.blockTime}
	if c.BlockTime.IsZero() {
		c.Errs = append(c.Errs, errors.New("/status latest_block_time does not parse"))
		return c
	}
	from := max(c.Height.n-window, 1)
	if from >= c.Height.n {
		c.Errs = append(c.Errs, errors.New("the chain has one block: there is no interval to measure"))
		return c
	}
	then, err := a.readBlockTime(ctx, from)
	if err != nil {
		c.Errs = append(c.Errs, err)
		return c
	}
	span := c.BlockTime.Sub(then)
	if span <= 0 {
		c.Errs = append(c.Errs, fmt.Errorf("block %d is not later than block %d: no interval can be measured", c.Height.n, from))
		return c
	}
	c.Blocks, c.FromHeight = c.Height.n-from, from
	c.Interval = span / time.Duration(c.Blocks)
	return c
}

// readBlockTime reads the time of one block from the RPC. The block it answers with must be the one asked for.
func (a *app) readBlockTime(ctx context.Context, height int64) (time.Time, error) {
	var doc struct {
		Result *struct {
			Block *struct {
				Header *struct {
					Height *string `json:"height"`
					Time   *string `json:"time"`
				} `json:"header"`
			} `json:"block"`
		} `json:"result"`
	}
	if err := a.getJSON(ctx, a.cfg.rpcURL+"/block?height="+strconv.FormatInt(height, 10), &doc); err != nil {
		return time.Time{}, err
	}
	if doc.Result == nil || doc.Result.Block == nil || doc.Result.Block.Header == nil ||
		doc.Result.Block.Header.Height == nil || doc.Result.Block.Header.Time == nil {
		return time.Time{}, fmt.Errorf("/block?height=%d lacks result.block.header.height or time", height)
	}
	h := doc.Result.Block.Header
	if *h.Height != strconv.FormatInt(height, 10) {
		return time.Time{}, fmt.Errorf("/block?height=%d answered the block %q", height, clean(*h.Height, 40))
	}
	t, err := time.Parse(time.RFC3339Nano, *h.Time)
	if err != nil {
		return time.Time{}, fmt.Errorf("/block?height=%d: the block time does not parse", height)
	}
	return t, nil
}

func (a *app) readCapacity(ctx context.Context) capacityState {
	var s capacityState
	if a.cfg.capacity == "" {
		return capacityState{NotApplicable: true}
	}
	feed, err := readFeed[capacityFeed](ctx, a, a.cfg.capacity)
	if err != nil {
		s.Errs = append(s.Errs, err)
		return s
	}
	s.LiveNodes, s.ProvenNodes, s.JudgesActive = feed.LiveNodes.fig(), feed.provenNodes(), feed.judgesActive()
	s.Registered, s.Present, s.OnchainMeasured = feed.onchainFigures()
	if !s.OnchainMeasured {
		s.Errs = append(s.Errs, errors.New("the registry did not measure the on-chain figures (registered, present)"))
	} else if !s.Registered.ok || !s.Present.ok {
		s.Errs = append(s.Errs, errors.New("the registry could not measure onchain.registered or onchain.present"))
	}
	if feed.Verified.null || feed.Verified.v.Kits.null {
		s.Errs = append(s.Errs, errors.New("the registry could not measure verified.kit_versions"))
	} else if kits, err := feed.kits(); err != nil {
		s.Errs = append(s.Errs, err)
	} else {
		s.Kits, s.KitsKnown = kits, true
		for _, k := range kits {
			if !k.n.ok {
				s.Errs = append(s.Errs, fmt.Errorf("the count of proven nodes on kit %d is null", k.kit))
			}
		}
	}
	for _, f := range []struct {
		name string
		v    fig
	}{{"live_nodes", s.LiveNodes}, {"verified.live_nodes", s.ProvenNodes}, {"verified.judge_roles.active", s.JudgesActive}} {
		if !f.v.ok {
			s.Errs = append(s.Errs, fmt.Errorf("the registry could not measure %s", f.name))
		}
	}
	return s
}

// proposalsFeed is the answer of the governance REST to a request for the proposals in their voting period.
type proposalsFeed struct {
	Proposals []struct {
		ID        string `json:"id"`
		Title     string `json:"title"`
		Status    string `json:"status"`
		EndTime   string `json:"voting_end_time"`
		Expedited bool   `json:"expedited"`
	} `json:"proposals"`
	Pagination struct {
		NextKey *string `json:"next_key"`
	} `json:"pagination"`
}

func (a *app) readProposals(ctx context.Context, rest string) proposalsState {
	var s proposalsState
	feed, err := readFeed[proposalsFeed](ctx, a, fmt.Sprintf("%s/cosmos/gov/v1/proposals?proposal_status=%s&pagination.limit=%d",
		rest, govVoting, maxProposals))
	if err != nil {
		s.Errs = append(s.Errs, err)
		return s
	}
	if k := feed.Pagination.NextKey; k != nil && *k != "" {
		s.Errs = append(s.Errs, fmt.Errorf("more than %d proposals are in their voting period: the list is not read in full", maxProposals))
		return s
	}
	for _, p := range feed.Proposals {
		if p.ID == "" {
			s.Errs = append(s.Errs, errors.New("a proposal carries no id"))
			continue
		}
		// The request filters on the status; a proposal of another status means the filter was not applied.
		if p.Status != govVoting {
			s.Errs = append(s.Errs, fmt.Errorf("proposal %s is listed with the status %q, not %s", clean(p.ID, 20), clean(p.Status, 40), govVoting))
			continue
		}
		ps := proposalState{ID: clean(p.ID, 20), Title: clean(p.Title, 80), Expedited: p.Expedited}
		if t, err := time.Parse(time.RFC3339Nano, p.EndTime); err != nil {
			s.Errs = append(s.Errs, fmt.Errorf("proposal %s carries no readable voting_end_time", ps.ID))
		} else {
			ps.EndsAt = t
		}
		s.Voting = append(s.Voting, ps)
	}
	s.Read = len(s.Errs) == 0
	return s
}

func (a *app) readSeason(ctx context.Context) seasonState {
	if a.cfg.programme == "" {
		return seasonState{NotApplicable: true}
	}
	s := seasonState{Ended: jbool{null: true}} // unknown until the status is read
	feed, err := readFeed[programmeFeed](ctx, a, a.cfg.programme+"/status")
	if err != nil {
		s.Errs = append(s.Errs, err)
		return s
	}
	s.Day, s.Ended = feed.Day.fig(), feed.Ended
	if !s.Day.ok {
		s.Errs = append(s.Errs, errors.New("the status could not measure day"))
	}
	if s.Ended.null {
		s.Errs = append(s.Errs, errors.New("the status could not measure ended"))
	}
	if t, err := time.Parse(time.RFC3339, feed.Rules.v.EndTime); err != nil || feed.Rules.null {
		s.Errs = append(s.Errs, errors.New("the status carries no readable rules.end_time"))
	} else {
		s.EndsAt = t
	}
	if feed.Ungraded == nil {
		s.Errs = append(s.Errs, errors.New("the status lacks ungraded_ranked_days"))
		return s
	}
	if s.Ungraded, err = normalizeDays(*feed.Ungraded); err != nil {
		s.Errs = append(s.Errs, err)
		return s
	}
	s.UngradedKnown = true
	return s
}

// jobsParamsFeed is the answer of the jobs module to Query/Params (GET /dendra/jobs/v1/params, from
// proto/dendra/jobs/v1/query.proto). min_kit_version is a uint64, which proto3 JSON writes as a string.
type jobsParamsFeed struct {
	Params struct {
		MinKitVersion json.RawMessage `json:"min_kit_version"`
	} `json:"params"`
}

func (a *app) readJobsParams(ctx context.Context, rest string) jobsParamsState {
	var s jobsParamsState
	feed, err := readFeed[jobsParamsFeed](ctx, a, rest+"/dendra/jobs/v1/params")
	if err != nil {
		s.Errs = append(s.Errs, err)
		return s
	}
	// An omitted field is the zero: no floor is enforced. A value that is not a whole number is not read.
	raw := strings.Trim(strings.TrimSpace(string(feed.Params.MinKitVersion)), `"`)
	if len(feed.Params.MinKitVersion) == 0 {
		raw = "0"
	}
	n, err := strconv.ParseUint(raw, 10, 63)
	if err != nil {
		s.Errs = append(s.Errs, fmt.Errorf("params.min_kit_version is not a whole number (read %q)", clean(raw, 30)))
		return s
	}
	s.MinKitVersion = fig{n: int64(n), ok: true}
	return s
}

// wholeNum is a non-negative whole number of a proto3 JSON answer, which writes a 64-bit integer as a string
// (the gateway) or as a bare number. A field the answer omits keeps the zero. A null, a fraction, a sign or any
// other form fails the read: it is not a zero.
type wholeNum int64

func (w *wholeNum) UnmarshalJSON(b []byte) error {
	raw := strings.TrimSpace(string(b))
	if strings.HasPrefix(raw, `"`) {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		raw = s
	}
	n, err := strconv.ParseUint(raw, 10, 63)
	if err != nil {
		return fmt.Errorf("%q is not a whole number", clean(raw, 30))
	}
	*w = wholeNum(n)
	return nil
}

// seedHealthFeed is the answer of the jobs module to Query/CommitteeSeedHealth (GET
// /dendra/jobs/v1/committee_seed_health, QueryCommitteeSeedHealthResponse of proto/dendra/jobs/v1/query.proto).
type seedHealthFeed struct {
	Source             wholeNum `json:"committee_seed_source"`
	MinContributors    wholeNum `json:"committee_min_vrf_contributors"`
	LatestHeight       wholeNum `json:"latest_seed_height"`
	LatestContributors wholeNum `json:"latest_contributors"`
	HasRecent          bool     `json:"has_recent_seed"`
	CurrentHeight      wholeNum `json:"current_height"`
	PowerBps           wholeNum `json:"contributor_power_bps"`
	MinPowerBps        wholeNum `json:"committee_min_vrf_power_bps"`
}

func (a *app) readSeed(ctx context.Context, rest string) seedState {
	var s seedState
	feed, err := readFeed[seedHealthFeed](ctx, a, rest+"/dendra/jobs/v1/committee_seed_health")
	if err != nil {
		s.Errs = append(s.Errs, err)
		return s
	}
	if feed.Source > 1 {
		s.Errs = append(s.Errs, fmt.Errorf("committee_seed_source is %d, which is neither 0 (legacy) nor 1 (decentralized)", int64(feed.Source)))
		return s
	}
	s = seedState{Read: true, Source: int64(feed.Source), MinContributors: int64(feed.MinContributors),
		Contributors: int64(feed.LatestContributors), LatestHeight: int64(feed.LatestHeight), CurrentHeight: int64(feed.CurrentHeight),
		HasRecent: feed.HasRecent, PowerBps: int64(feed.PowerBps), MinPowerBps: int64(feed.MinPowerBps)}
	return s
}

// vrfKeyFeed is QueryValidatorVrfKeyResponse (GET /dendra/jobs/v1/validator_vrf_key/{operator}).
type vrfKeyFeed struct {
	Operator  string `json:"operator"`
	PubkeyHex string `json:"pubkey_hex"`
	Anchored  bool   `json:"anchored"`
}

// readVRFKey reads the key anchored for the operator of the settings. Without an operator it reads nothing.
func (a *app) readVRFKey(ctx context.Context, nc netConfig) vrfState {
	s := vrfState{Configured: nc.vrfOperator != "", Operator: nc.vrfOperator, Expected: nc.vrfPubkey}
	if !s.Configured {
		return s
	}
	feed, err := readFeed[vrfKeyFeed](ctx, a, nc.rest+"/dendra/jobs/v1/validator_vrf_key/"+nc.vrfOperator)
	if err != nil {
		s.Errs = append(s.Errs, err)
		return s
	}
	if !feed.Anchored {
		s.Read = true
		return s
	}
	// An anchored answer must be about the operator asked for and carry a key that reads as one.
	if feed.Operator != nc.vrfOperator {
		s.Errs = append(s.Errs, fmt.Errorf("the key answer is for the operator %q, not the one asked for", clean(feed.Operator, 60)))
		return s
	}
	key := strings.ToLower(feed.PubkeyHex)
	if !vrfPubkeyRE.MatchString(key) {
		s.Errs = append(s.Errs, fmt.Errorf("the anchored pubkey_hex is not 64 hex characters (read %q)", clean(feed.PubkeyHex, 70)))
		return s
	}
	s.Read, s.Anchored, s.Pubkey = true, true, key
	return s
}

var epochRE = regexp.MustCompile(`^[0-9]{1,9}$`)

// parseNetworkInfo reads KEY=VALUE lines; a later line for a key replaces an earlier one, and a line that
// is not an assignment is skipped, as the joiners read the file.
func parseNetworkInfo(text string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.TrimRight(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out
}

func (a *app) readInfo(ctx context.Context, url string) infoState {
	var s infoState
	b, err := a.getBody(ctx, url)
	if err != nil {
		s.Errs = append(s.Errs, err)
		return s
	}
	kv := parseNetworkInfo(string(b))
	if raw, ok := kv["CONSENSUS_EPOCH"]; !ok || !epochRE.MatchString(raw) {
		s.Errs = append(s.Errs, fmt.Errorf("network-info.txt has no CONSENSUS_EPOCH made of digits (read %q)", clean(raw, 30)))
	} else {
		n, _ := strconv.ParseInt(raw, 10, 64)
		s.Epoch = fig{n: n, ok: true}
	}
	// Kit lines are left out while the owner announces none; a line that is there must read as a kit number.
	kit := func(key string) fig {
		raw, ok := kv[key]
		switch {
		case !ok:
			return fig{ok: true}
		case !kitMinRE.MatchString(raw):
			s.Errs = append(s.Errs, fmt.Errorf("network-info.txt %s is not a kit number (read %q)", key, clean(raw, 30)))
			return fig{}
		}
		n, _ := strconv.ParseInt(raw, 10, 64)
		return fig{n: n, ok: true}
	}
	s.KitVersion, s.KitMin = kit("KIT_VERSION"), kit("KIT_MIN")
	if raw, ok := kv["KIT_DEADLINE"]; ok {
		if t, err := time.Parse(kitDeadlineLayout, raw); err != nil {
			s.KitDeadlineBad = true
			s.Errs = append(s.Errs, fmt.Errorf("network-info.txt KIT_DEADLINE does not read YYYY-MM-DDThh:mm:ssZ (read %q)", clean(raw, 30)))
		} else {
			s.KitDeadline = t
		}
	}
	return s
}

// ----------------------------------------------------------------------------------------- output

// relTime says how far t is from now: "5 min ago", "in 6 h".
func relTime(t, now time.Time) string {
	d := t.Sub(now)
	if d <= 0 {
		return ago(-d)
	}
	s := int64(d / time.Second)
	switch {
	case s < 60:
		return fmt.Sprintf("in %d s", s)
	case s < 3600:
		return fmt.Sprintf("in %d min", s/60)
	case s < 48*3600:
		return fmt.Sprintf("in %d h", s/3600)
	}
	return "in " + thousands(s/86400) + " days"
}

func utcMinute(t time.Time) string {
	if t.IsZero() {
		return "?"
	}
	return t.UTC().Format("2006-01-02 15:04") + " UTC"
}

// row is one line of the output. source names the feed it reads, as failures() names it, and unknown tells
// whether the line holds a figure that feed could not give. A continuation line has an empty name.
//
// defect is not empty when the line reads a figure that is wrong, as opposed to one that is unknown: the
// text says what is wrong. A defect makes the exit code 1, like an unknown figure.
type row struct {
	name, source, value string
	unknown             bool
	defect              string
}

// notApplicable is the value of a line whose source the network does not have.
const notApplicable = "not applicable on this network"

// bps writes a count of basis points as a percentage: 6667 is "66.67 %".
func bps(n int64) string {
	return fmt.Sprintf("%d.%02d %%", n/100, n%100)
}

// seedRow is the line of the committee seed health. A decentralized source with no recent seed is a defect:
// the committee falls back to the legacy seed, which is what a validator running without its VRF key causes.
func (n networkState) seedRow() row {
	s := n.Seed
	r := row{name: "seed", source: "seed"}
	switch {
	case !s.Read:
		r.unknown, r.value = true, "?"
	case s.Source == 0:
		r.value = "legacy source in force (committee_seed_source 0)"
	case s.HasRecent:
		r.value = fmt.Sprintf("decentralized, latest seed at height %s, %s contributors (floor %s), %s of the power (bar %s)",
			thousands(s.LatestHeight), thousands(s.Contributors), thousands(s.MinContributors), bps(s.PowerBps), bps(s.MinPowerBps))
	default:
		r.value = fmt.Sprintf("decentralized seed absent at height %s, %s contributors (floor %s), %s of the power (bar %s), latest seed at height %s",
			thousands(s.CurrentHeight), thousands(s.Contributors), thousands(s.MinContributors), bps(s.PowerBps), bps(s.MinPowerBps), thousands(s.LatestHeight))
		r.defect = "the decentralized seed is the source in force but none exists at the current height or the one before; no committee is drawn from it (the validator may run without its VRF key)"
	}
	return r
}

// vrfRow is the line of the VRF key anchored for the operator of the settings.
func (n networkState) vrfRow() row {
	v := n.VRF
	r := row{name: "vrf key", source: "vrf-key"}
	switch {
	case !v.Configured:
		r.value = "not configured (set " + setNetVRFOp + " and " + setNetVRFKey + ")"
	case !v.Read:
		r.unknown, r.value = true, "?"
	case !v.Anchored:
		r.value = "no key anchored for " + v.Operator
		r.defect = "no VRF key is anchored for " + v.Operator + "; run host.sh anchor"
	case v.Pubkey != v.Expected:
		r.value = "anchored key " + v.Pubkey + " differs from the expected " + v.Expected
		r.defect = "the VRF key anchored for " + v.Operator + " is not the expected one"
	default:
		r.value = "anchored, equal to the expected key " + v.Pubkey[:16] + "..."
	}
	return r
}

// defects are the lines that read a wrong figure, in the order of the output.
func (n networkState) defects() []sourceErr {
	var out []sourceErr
	for _, r := range n.rows() {
		if r.defect != "" {
			out = append(out, sourceErr{r.name, errors.New(r.defect)})
		}
	}
	return out
}

// lines are the lines of the output, one per figure; "?" stands for a figure that is unknown.
func (n networkState) lines() []string {
	var out []string
	for _, r := range n.rows() {
		out = append(out, fmt.Sprintf("%-11s %s", r.name, r.value))
	}
	return out
}

// rows are the lines of the output with the source of each and whether it holds an unknown figure, so that
// the dashboard marks an unknown by the state and not by the text.
func (n networkState) rows() []row {
	var out []row
	add := func(name, source string, unknown bool, value string) {
		out = append(out, row{name: name, source: source, value: value, unknown: unknown})
	}

	c := n.Chain
	if c.Height.ok && !c.BlockTime.IsZero() {
		age := n.At.Sub(c.BlockTime)
		add("height", "chain", false, fmt.Sprintf("%s, block of %s (%s)", c.Height, c.BlockTime.UTC().Format("2006-01-02 15:04:05")+" UTC", ago(age)))
		// A block older than the limit means the chain is not producing; a block dated after the reading is not old.
		if n.StallS > 0 && age > time.Duration(n.StallS)*time.Second {
			out[len(out)-1].defect = fmt.Sprintf("the latest block dates from %s, over the limit of %d s", ago(age), n.StallS)
		}
	} else {
		add("height", "chain", true, c.Height.String())
	}
	if c.Blocks > 0 {
		add("interval", "chain", false, fmt.Sprintf("%.2f s per block over the last %s blocks (%s to %s)", c.Interval.Seconds(),
			thousands(c.Blocks), thousands(c.FromHeight), thousands(c.Height.n)))
	} else {
		add("interval", "chain", true, fmt.Sprintf("? (asked over the last %s blocks)", thousands(n.Window)))
	}

	i := n.Info
	add("epoch", "network-info", !i.Epoch.ok, i.Epoch.String())
	kitLine := func(f fig) string {
		if f.ok && f.n == 0 {
			return "none announced"
		}
		return f.String()
	}
	kit := "version " + kitLine(i.KitVersion) + ", floor " + kitLine(i.KitMin)
	if !i.KitDeadline.IsZero() {
		kit += " from " + utcMinute(i.KitDeadline)
	}
	add("kit", "network-info", !i.KitVersion.ok || !i.KitMin.ok || i.KitDeadlineBad, kit)

	switch pm := n.Params.MinKitVersion; {
	case !pm.ok:
		add("min kit", "jobs-params", true, "?")
	case pm.n == 0:
		add("min kit", "jobs-params", false, "0 (no floor enforced on chain; params.min_kit_version of x/jobs)")
	default:
		add("min kit", "jobs-params", false, pm.String()+" (on-chain params.min_kit_version of x/jobs)")
	}

	out = append(out, n.seedRow(), n.vrfRow())

	if n.Capacity.NotApplicable {
		for _, name := range []string{"on chain", "nodes", "kits", "judges"} {
			add(name, "capacity", false, notApplicable)
		}
	} else {
		out = append(out, n.capacityRows()...)
	}

	p := n.Proposals
	switch {
	case !p.Read && len(p.Voting) == 0:
		add("proposals", "proposals", true, "?")
	case len(p.Voting) == 0:
		add("proposals", "proposals", false, "none in their voting period")
	default:
		add("proposals", "proposals", false, fmt.Sprintf("%d in their voting period", len(p.Voting)))
		for _, v := range p.Voting {
			end := "ends ?"
			if !v.EndsAt.IsZero() {
				end = "ends " + utcMinute(v.EndsAt) + " (" + relTime(v.EndsAt, n.At) + ")"
			}
			if v.Expedited {
				end += ", expedited"
			}
			add("", "proposals", v.EndsAt.IsZero(), fmt.Sprintf("#%s %q, %s", v.ID, v.Title, end))
		}
		if !p.Read {
			add("", "proposals", true, "? (not every proposal is listed; see below)")
		}
	}

	s := n.Season
	if s.NotApplicable {
		add("season", "season", false, notApplicable)
		add("ungraded", "season", false, notApplicable)
		return out
	}
	switch {
	case s.Ended.null:
		add("season", "season", true, "?")
	case s.Ended.v:
		add("season", "season", !s.Day.ok, "ended (day "+s.Day.String()+")")
	default:
		end := "?"
		if !s.EndsAt.IsZero() {
			end = utcMinute(s.EndsAt) + " (" + relTime(s.EndsAt, n.At) + ")"
		}
		add("season", "season", !s.Day.ok || s.EndsAt.IsZero(), "day "+s.Day.String()+", ends "+end)
	}
	switch {
	case !s.UngradedKnown:
		add("ungraded", "season", true, "?")
	case len(s.Ungraded) == 0:
		add("ungraded", "season", false, "no ranked day without a grade")
	default:
		add("ungraded", "season", false, "ranked days "+joinDays(s.Ungraded))
	}
	return out
}

// write prints the state: one line per figure, then one line per source that could not be read in full, then one
// line per defect.
func (n networkState) write(w io.Writer) {
	fmt.Fprintf(w, "network     read at %s\n", n.At.UTC().Format("2006-01-02 15:04:05")+" UTC")
	for _, l := range n.lines() {
		fmt.Fprintln(w, l)
	}
	for _, f := range n.failures() {
		fmt.Fprintf(w, "unreadable  %s: %v\n", f.name, f.err)
	}
	for _, d := range n.defects() {
		fmt.Fprintf(w, "defect      %s: %v\n", d.name, d.err)
	}
}

// cmdNetwork reads the public endpoints and prints the state. It exits 1 when any figure is unknown or any
// line reads a defect.
func (a *app) cmdNetwork(nc netConfig) int {
	ctx, cancel := context.WithTimeout(context.Background(), boardBudget(nc.readS))
	defer cancel()
	n := a.readNetwork(ctx, nc)
	n.write(a.out)
	if len(n.failures()) > 0 || len(n.defects()) > 0 {
		return 1
	}
	return 0
}

// capacityRows are the lines of the capacity registry, which a network that has one reads in full or marks unknown.
func (n networkState) capacityRows() []row {
	var out []row
	add := func(name string, unknown bool, value string) {
		out = append(out, row{name: name, source: "capacity", value: value, unknown: unknown})
	}
	k := n.Capacity
	if k.OnchainMeasured {
		add("on chain", !k.Registered.ok || !k.Present.ok, k.Registered.String()+" registered, "+k.Present.String()+" present")
	} else {
		add("on chain", true, "?")
	}
	add("nodes", !k.LiveNodes.ok || !k.ProvenNodes.ok, k.LiveNodes.String()+" live, "+k.ProvenNodes.String()+" proven")
	if k.KitsKnown {
		known := true
		for _, kc := range k.Kits {
			known = known && kc.n.ok
		}
		add("kits", !known, kitsText(k.Kits)+" (proven nodes)")
	} else {
		add("kits", true, "?")
	}
	add("judges", !k.JudgesActive.ok, k.JudgesActive.String()+" active, declared")
	return out
}
