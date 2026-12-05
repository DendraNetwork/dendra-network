// Command dendra-accounts opens the account of a newcomer: it sends 1 udndr to an address the chain does not know yet,
// so that the address becomes an account and can sign its first transaction (decision R273 e).
//
// Why: the SDK reads the signer's account before any fee is looked at (cosmos-sdk x/auth/ante/sigverify.go,
// GetSignerAcc: "account %s does not exist"), so a fresh key with 0 DNDR cannot sign anything, not even a free
// registration. The kit asks this service once for its machine key, then registers.
//
// What it holds:
//   - one route, POST /account/v1/open (server.go::openPath); every other path is 404;
//   - 1 udndr per opening, a constant (config.go::openAmountUdndr), never a value of the request;
//   - an address is opened once, for ever, and only if the chain has no account for it;
//   - at most 50 openings a UTC day (config.go::dailyCap) and 2 per client bucket (config.go::perSourceCap), counted
//     in a ledger on disk that a restart reads back (ledger.go);
//   - one send at a time, settled before the next (server.go::service.open), so concurrent requests for one address
//     send once;
//   - the key is a keyring folder mounted read-only, never an environment variable; the service refuses to start
//     without it, or with a balance below its floor (boot).
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"
)

// Exit codes, so the operator reads why the service did not start from `docker ps` alone.
const (
	exitConfig     = 2
	exitKey        = 3
	exitLowBalance = 4
	exitChain      = 5
	exitLedger     = 6
)

type bootError struct {
	code int
	err  error
}

func (e *bootError) Error() string { return e.err.Error() }

func bootFail(code int, format string, a ...any) *bootError {
	return &bootError{code: code, err: fmt.Errorf(format, a...)}
}

// boot runs every check of the start, in order, and returns the service ready to serve. Each refusal names its
// cause; none is retried here: the container's restart policy retries, and every retry says the same line.
func boot(cfg config, ch chain, now func() time.Time, logf func(string, ...any)) (*service, error) {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	addr, err := ch.keyAddress(ctx)
	if err != nil {
		return nil, bootFail(exitKey, "%v", err)
	}
	st, err := ch.status(ctx)
	if err != nil {
		return nil, bootFail(exitChain, "%v", err)
	}
	if st.chainID != cfg.chainID {
		return nil, bootFail(exitChain, "the node serves chain %q, the service is set for %q", st.chainID, cfg.chainID)
	}
	bal, err := ch.balance(ctx, addr)
	if err != nil {
		return nil, bootFail(exitChain, "%v", err)
	}
	if bal < cfg.minBalance {
		return nil, bootFail(exitLowBalance, "alert: the service key %s holds %s, below its floor of %s: fund it "+
			"before the service starts", addr, dndr(bal), dndr(cfg.minBalance))
	}
	if err := os.MkdirAll(cfg.dataDir, 0o700); err != nil {
		return nil, bootFail(exitLedger, "the data folder %s cannot be made: %v", cfg.dataDir, err)
	}
	if err := holdDataDir(cfg.dataDir); err != nil {
		return nil, bootFail(exitLedger, "%v", err)
	}
	l, err := openLedger(cfg.dataDir)
	if err != nil {
		return nil, bootFail(exitLedger, "%v", err)
	}
	s := newService(cfg, ch, l, now, logf)
	s.keyAddr = addr
	if !s.settlePending() {
		logf("a send of the last run is not settled yet: the first request settles it before anything else is sent")
	}
	logf("service key %s, %s (floor %s); %s per opening, fee %s, at most %d a day, %d already today",
		addr, dndr(bal), dndr(cfg.minBalance), dndr(openAmountUdndr), dndr(cfg.feeUdndr), dailyCap, l.countDay(s.today()))
	return s, nil
}

// version is stamped by the release build.
var version = "dev"

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println("dendra-accounts", version)
		return
	}
	logger := log.New(os.Stderr, "dendra-accounts ", log.LstdFlags|log.LUTC)
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		logger.Printf("refusing to start: %v", err)
		os.Exit(exitConfig)
	}
	ch := &cliChain{dendrad: cfg.dendrad, keyName: cfg.keyName, keyringDir: cfg.keyringDir, node: cfg.node,
		chainID: cfg.chainID, gas: sendGas, feeUdndr: cfg.feeUdndr, run: execRunner}
	s, err := boot(cfg, ch, time.Now, logger.Printf)
	if err != nil {
		code := 1
		var be *bootError
		if errors.As(err, &be) {
			code = be.code
		}
		logger.Printf("refusing to start: %v", err)
		os.Exit(code)
	}
	srv := &http.Server{
		Addr:              cfg.listen,
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      lockWait + 2*callTimeout,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
	logger.Printf("listening on %s, route POST %s", cfg.listen, openPath)
	if err := srv.ListenAndServe(); err != nil {
		logger.Printf("stopped: %v", err)
		os.Exit(1)
	}
}
