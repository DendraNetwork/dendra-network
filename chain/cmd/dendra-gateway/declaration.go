package main

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
)

const declarationCommand = "declare-unserved"

var errDeclarationDeferred = errors.New("declaration signing authorization unavailable")

type publicDeclaration struct {
	Client  string
	Fee     int64
	Attempt workloadbudget.DeclarationAttempt
}

func (c *chainClient) declarationDir() string {
	home := c.cfg.homeDir
	if home == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		home = filepath.Join(user, ".dendra")
	}
	return filepath.Join(home, "unserved-declarations")
}

// Only openings sent by this gateway enter the queue. An unknown broadcast can
// enter too, but the worker still requires an on-chain opening with the same owner and fee.
func (c *chainClient) trackDeclaration(id, client string, fee int64) {
	if c.cfg.gasReserve <= 0 || c.cfg.gasPriceRaw == "" || client == "" || fee <= 0 || !reJID.MatchString(id) {
		return
	}
	dir := c.declarationDir()
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return
	}
	if err := storeJournalJSON(dir, id, publicDeclaration{Client: client, Fee: fee}); err != nil {
		c.logf("job %s: could not record opening for unserved declaration", id)
	}
}

func (c *chainClient) declarationReads() (workloadbudget.ReadJSON, workloadbudget.ReadJSON) {
	get := func(ctx context.Context, path string, height int64, out any) error {
		return workloadbudget.GetAt(ctx, c.http, c.restBase(), path, height, out)
	}
	rpc := func(ctx context.Context, path string, _ int64, out any) error {
		return workloadbudget.GetAt(ctx, c.http, c.rpcBase(), path, 0, out)
	}
	return get, rpc
}

// dendrad tx simulate reads an unsigned draft and returns the node's gas usage
// as JSON. The actual transaction uses the existing fixed-gas signing path.
func (c *chainClient) simulateDeclaration(id, address, chainID, price string, flags []string) (int64, error) {
	message, err := json.Marshal(map[string]string{
		"@type": workloadbudget.DeclareUnserved, "creator": address, "job_id": id,
	})
	if err != nil {
		return 0, err
	}
	draft := `{"body":{"messages":[` + string(message) + `]},"auth_info":{"fee":{"amount":[],"gas_limit":"0"}},"signatures":[]}` + "\n"
	argv := []string{"dendrad", "tx", "simulate", "-", "--from", address, "--chain-id", chainID,
		"--gas-prices", price, "--dry-run", "--output", "json"}
	argv = append(append(append(argv, flags...), keyFlags(c.cfg)...), nodeFlags(c.cfg)...)
	out, stderr, err := runCommandStreams(argv, 20, draft)
	if reSeqMismatch.MatchString(out) || reSeqMismatch.MatchString(stderr) {
		return 0, errDeclarationDeferred
	}
	var simulation struct {
		GasInfo struct {
			Used json.Number `json:"gas_used"`
		} `json:"gas_info"`
	}
	if err != nil || json.Unmarshal([]byte(out), &simulation) != nil {
		return 0, errors.New("declaration simulation refused or unreadable")
	}
	used, err := simulation.GasInfo.Used.Int64()
	if err != nil || used <= 0 || used > math.MaxInt64/8 {
		return 0, errors.New("declaration simulation gas unreadable")
	}
	return used * 8 / 5, nil // The gateway's existing 1.6 adjustment.
}

func (c *chainClient) declareUnserved(id, signer string, until int64, authorize func(string, int64) error) (txRecord, error) {
	meter := &txMeter{authorizeDeclaration: authorize, declarationUntil: until}
	flags := []string{"--timeout-height", strconv.FormatInt(until, 10)}
	out, err := c.txFrom(signer, declarationCommand, []string{id}, flags, meter)
	if err != nil {
		return failedRunRecord(declarationCommand, out, err), err
	}
	// A cached transaction may already have reached the mempool.
	if doc := parseTxDoc(out); doc != nil && doc.code != nil &&
		(*doc.code == 19 && doc.codespace == "sdk" || strings.Contains(strings.ToLower(doc.rawLog), "already in mempool cache")) {
		return txRecord{class: txUnknown, hash: doc.txhash, fee: -1}, nil
	}
	record, _ := c.txVerdict(out, 24)
	return record, nil
}

func declarationRefused(rec txRecord) bool {
	return rec.class == txNotSent || rec.class == txCheckRefused || rec.class == txIncludedFailed
}

func (g *gateway) runDeclarations(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		g.pollDeclarations(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (g *gateway) pollDeclarations(ctx context.Context) {
	c := g.payer
	dir := c.declarationDir()
	if dir == "" {
		return
	}
	if _, err := os.Stat(dir); err != nil {
		return
	}
	lock, busy, err := lockWorkloadJournal(dir)
	if err != nil || busy {
		return
	}
	defer lock.Close()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return
	}
	read, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	head, err := c.latestHeight(read)
	if err != nil || head < 1 || head > math.MaxInt64-workloadbudget.DeclarationWindow {
		return
	}
	get, rpc := c.declarationReads()
	early, known := workloadbudget.EarlyExpiry(read, get, head)
	start := sort.Search(len(entries), func(i int) bool { return entries[i].Name() > c.declarationCursor })
	for i := range min(8, len(entries)) {
		id := entries[(start+i)%len(entries)].Name()
		c.declarationCursor = id
		if read.Err() != nil {
			break
		}
		if !reJID.MatchString(id) || entries[(start+i)%len(entries)].IsDir() {
			continue
		}
		path := filepath.Join(dir, id)
		var job publicDeclaration
		raw, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(raw, &job) != nil ||
			(job.Client != c.cfg.paidClient && job.Client != c.cfg.subsidyClient) {
			continue
		}
		if job.Attempt.Final || job.Attempt.Attempts >= workloadbudget.MaxDeclarationAttempts {
			_ = os.Remove(path)
			continue
		}
		addr, err := c.fromAddress(job.Client)
		if err != nil {
			continue
		}
		state := workloadbudget.DeclarationJob(read, get, head, id, addr, job.Fee)
		if state != "" && state != "open" {
			_ = os.Remove(path)
			continue
		}
		if state != "open" || !known || early == 0 || !job.Attempt.CanTry(head) {
			continue
		}
		ready, served := workloadbudget.DeclarationEligibility(read, get, rpc, head, id, early)
		if served {
			_ = os.Remove(path)
		}
		if ready {
			g.declarePublic(read, dir, id, job, head)
		}
	}
}

func (g *gateway) declarePublic(ctx context.Context, dir, id string, job publicDeclaration, head int64) {
	c := g.payer
	job.Attempt = job.Attempt.Start(head)
	if err := storeJournalJSON(dir, id, job); err != nil {
		return
	}
	ask := questionAsk{id: id + "-declaration", udndr: c.cfg.gasReserve}
	held := false
	rec, err := c.declareUnserved(id, job.Client, head+workloadbudget.DeclarationWindow, func(addr string, gas int64) error {
		if ctx.Err() != nil || (c.stopping != nil && c.stopping.Err() != nil) {
			return errDeclarationDeferred
		}
		balance := func() (int64, error) { return c.balanceUdndr(addr) }
		if c.cfg.freeBudget && job.Client == c.cfg.subsidyClient {
			if fail, _ := g.quota.admitExpense(ask, freeLimits{maxInflight: c.cfg.freeMaxInflight}, balance, true); fail != nil {
				return errDeclarationDeferred
			}
			held = true
			return nil
		}
		if bal, err := balance(); err != nil || bal < gas {
			return errDeclarationDeferred
		}
		return nil
	})
	if held {
		spent := int64(0)
		switch rec.class {
		case txIncludedOK, txIncludedFailed:
			spent = rec.fee
			if spent < 0 {
				spent = ask.udndr
			}
		case txUnknown:
			spent = ask.udndr
		}
		g.quota.release(ask, spent, false)
	}
	if declarationRefused(rec) {
		job.Attempt.Final = false
		if errors.Is(err, errDeclarationDeferred) {
			job.Attempt.Attempts--
		} else {
			g.logf("job %s: unserved declaration refused at height %d", id, head)
		}
		_ = storeJournalJSON(dir, id, job)
	}
}

func readDeclaration(dir string) (workloadbudget.DeclarationAttempt, error) {
	var attempt workloadbudget.DeclarationAttempt
	raw, err := os.ReadFile(filepath.Join(dir, "declaration"))
	if os.IsNotExist(err) {
		return attempt, nil
	}
	if err != nil {
		return attempt, err
	}
	if json.Unmarshal(raw, &attempt) != nil || attempt.Height < 1 || attempt.Height > math.MaxInt64-workloadbudget.DeclarationWindow ||
		attempt.Attempts < 0 || attempt.Attempts > workloadbudget.MaxDeclarationAttempts {
		return attempt, errors.New("invalid declaration checkpoint")
	}
	return attempt, nil
}

func declarationWindow(dir string, head int64) error {
	a, err := readDeclaration(dir)
	if err != nil {
		return err
	}
	if a.Height > 0 && a.Final && head <= a.Height+workloadbudget.DeclarationWindow {
		return errDeclarationDeferred
	}
	return nil
}

// The private workload driver holds its own spending reservation. The signer
// independently verifies the same opening, height and caps before paying any gas.
func (g *gateway) workloadDeclaration(w http.ResponseWriter, r *http.Request, root, dir, id string) {
	c := g.payer
	height, err := strconv.ParseInt(r.Header.Get("X-Dendra-Height"), 10, 64)
	if err != nil || height < 1 || height > math.MaxInt64-workloadbudget.DeclarationWindow ||
		c.cfg.gasReserve <= 0 || r.Header.Get("X-Dendra-Gas") != strconv.FormatInt(c.cfg.gasReserve, 10) {
		g.writeJSON(w, http.StatusAccepted, map[string]string{"status": "declaration authorization unavailable"})
		return
	}
	attempt, err := readDeclaration(dir)
	if err != nil {
		g.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "declaration checkpoint unavailable"})
		return
	}
	if attempt.Done {
		g.writeJSON(w, http.StatusOK, map[string]string{"status": "declaration already attempted"})
		return
	}
	until := height + workloadbudget.DeclarationWindow
	addr, err := c.fromAddress(c.cfg.paidClient)
	if err != nil {
		g.writeJSON(w, http.StatusAccepted, map[string]string{"status": "signing address unavailable"})
		return
	}
	h, err := c.budgetSnapshot(addr, id)
	if err == nil && attempt.Final && h.Head-attempt.Height <= workloadbudget.DeclarationWindow {
		g.writeJSON(w, http.StatusOK, map[string]string{"status": "declaration already attempted"})
		return
	}
	if err != nil || !attempt.CanTry(h.Head) || height <= attempt.Height || h.Head < height || h.Head >= until || h.Openings[id].Hash == "" || h.Declared() || settlementWindow(dir, h.Head) != nil {
		g.writeJSON(w, http.StatusAccepted, map[string]string{"status": "declaration deferred"})
		return
	}
	ctx, stop := context.WithTimeout(r.Context(), 5*time.Second)
	defer stop()
	get, rpc := c.declarationReads()
	fee := h.Openings[id].Fee
	early, known := workloadbudget.EarlyExpiry(ctx, get, h.Head)
	ready := false
	if known && early > 0 && workloadbudget.DeclarationJob(ctx, get, h.Head, id, addr, fee) == "open" {
		ready, _ = workloadbudget.DeclarationEligibility(ctx, get, rpc, h.Head, id, early)
	}
	if !ready {
		g.writeJSON(w, http.StatusAccepted, map[string]string{"status": "declaration deferred"})
		return
	}
	attempt = attempt.Start(height)
	if err := storeJournalJSON(dir, "declaration", attempt); err != nil {
		g.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "declaration checkpoint unavailable"})
		return
	}
	rec, sendErr := c.declareUnserved(id, c.cfg.paidClient, until, func(signer string, _ int64) error {
		if signer != addr || r.Context().Err() != nil || (c.stopping != nil && c.stopping.Err() != nil) {
			return errDeclarationDeferred
		}
		if err := c.reserveDeclaration(root, id, addr, fee, until); err != nil {
			return errDeclarationDeferred
		}
		return nil
	})
	if rec.class == txNotSent {
		attempt.Final = false
		status := http.StatusConflict
		if errors.Is(sendErr, errDeclarationDeferred) {
			attempt.Attempts--
			status = http.StatusAccepted
		}
		if err := storeJournalJSON(dir, "declaration", attempt); err == nil {
			g.writeJSON(w, status, map[string]string{"status": http.StatusText(status)})
			return
		}
	}
	if rec.class == txIncludedOK || rec.class == txCheckRefused || rec.class == txIncludedFailed {
		attempt.Done = true
		if err := storeJournalJSON(dir, "declaration", attempt); err != nil {
			g.writeJSON(w, http.StatusOK, map[string]string{"status": "declaration attempted"})
			return
		}
	}
	if rec.class == txCheckRefused || rec.class == txIncludedFailed {
		g.writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"status": "declaration refused by chain"})
		return
	}
	g.writeJSON(w, http.StatusOK, map[string]string{"status": "declaration attempted"})
}

func (c *chainClient) reserveDeclaration(root, id, address string, fee, until int64) error {
	lock, err := lockWorkloadBudget(root)
	if err != nil {
		return err
	}
	defer lock.Close()
	book, err := readBook(root)
	if err != nil {
		return err
	}
	h, err := c.budgetSnapshot(address, id)
	if err != nil {
		return err
	}
	o := h.Openings[id]
	if h.Head >= until || until-h.Head > workloadbudget.DeclarationWindow || o.Hash == "" || o.Fee != fee || h.Declared() {
		return errors.New("declaration opening or signing height changed")
	}
	prior, exists := book.Jobs[id]
	if exists && (prior.Until >= h.Head || prior.Address != address || prior.Fee != fee || prior.checkHistory(h) != nil) {
		return errors.New("previous signer authorization still held or unreadable")
	}
	gas := c.cfg.gasReserve
	if fee < 1 || fee > workloadbudget.LifetimeLimit || gas < 1 || gas > workloadbudget.LifetimeLimit || gas > (math.MaxInt64-fee)/(1+workloadbudget.PricedSettlements) {
		return errors.New("unbounded declaration gas")
	}
	if err := c.available(root, book, h, address, id, gas); err != nil {
		return err
	}
	if !exists && len(book.Jobs) >= workloadbudget.MaxConcurrency {
		return errors.New("signer concurrency limit reached")
	}
	reservation := signerReservation{
		Address: address, Job: id, Fee: fee, Gas: gas, Head: h.Head, Until: until, Calls: 1, SettlementOnly: true,
		Spent: h.Total, Today: h.Today, Day: h.Time.UTC().Format(time.DateOnly),
	}
	if reservation.Day != time.Now().UTC().Format(time.DateOnly) {
		return errors.New("UTC day changed before declaration signing")
	}
	return book.save(root, reservation)
}
