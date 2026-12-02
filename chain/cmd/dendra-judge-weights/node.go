package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	rpcclient "github.com/cometbft/cometbft/rpc/client"
	rpchttp "github.com/cometbft/cometbft/rpc/client/http"
)

// What the service asks of one CometBFT node, over its RPC (the local node of the mainnet machine,
// http://127.0.0.1:26657). Every read is a query at an explicit height, or says why it cannot be.

type nodeStatus struct {
	chainID        string
	latestHeight   int64
	latestTime     time.Time
	earliestHeight int64
	earliestTime   time.Time
	catchingUp     bool
}

type txEvent struct {
	kind  string
	attrs map[string]string
}

// txFate is a transaction as a block recorded it.
type txFate struct {
	height int64
	code   uint32
	log    string
	events []txEvent
}

type node interface {
	Status(ctx context.Context) (nodeStatus, error)
	// AppHeight is the last height the application committed (abci_info): the height every store read is made at.
	AppHeight(ctx context.Context) (int64, error)
	// HeaderTime is the time of the block at height.
	HeaderTime(ctx context.Context, height int64) (time.Time, error)
	// Query is an ABCI query. An answer with a code, a log, or a height other than the one asked is an error: the
	// iavl store answers a height it no longer holds with an empty value, code 0 and a log
	// (cosmos-sdk/store/v2/iavl/store.go::Query), which must never read as "absent".
	Query(ctx context.Context, path string, data []byte, height int64) ([]byte, error)
	// Broadcast hands a signed transaction to the node's mempool check; code 0 means it was taken.
	Broadcast(ctx context.Context, tx []byte) (hash []byte, code uint32, log string, err error)
	// Tx reads a transaction once a block holds it: found false while none does.
	Tx(ctx context.Context, hash []byte) (txFate, bool, error)
}

type cometNode struct {
	c *rpchttp.HTTP
}

const rpcTimeout = 10 * time.Second

func newCometNode(remote string) (*cometNode, error) {
	c, err := rpchttp.NewWithClient(remote, "/websocket", &http.Client{Timeout: rpcTimeout})
	if err != nil {
		return nil, errors.New("rpc address unusable")
	}
	return &cometNode{c: c}, nil
}

func (n *cometNode) Status(ctx context.Context) (nodeStatus, error) {
	s, err := n.c.Status(ctx)
	if err != nil || s == nil {
		return nodeStatus{}, errors.New("status unread")
	}
	return nodeStatus{
		chainID:        s.NodeInfo.Network,
		latestHeight:   s.SyncInfo.LatestBlockHeight,
		latestTime:     s.SyncInfo.LatestBlockTime,
		earliestHeight: s.SyncInfo.EarliestBlockHeight,
		earliestTime:   s.SyncInfo.EarliestBlockTime,
		catchingUp:     s.SyncInfo.CatchingUp,
	}, nil
}

func (n *cometNode) AppHeight(ctx context.Context) (int64, error) {
	r, err := n.c.ABCIInfo(ctx)
	if err != nil || r == nil || r.Response.LastBlockHeight <= 0 {
		return 0, errors.New("app height unread")
	}
	return r.Response.LastBlockHeight, nil
}

func (n *cometNode) HeaderTime(ctx context.Context, height int64) (time.Time, error) {
	h := height
	r, err := n.c.Header(ctx, &h)
	if err != nil || r == nil || r.Header == nil || r.Header.Height != height || r.Header.Time.IsZero() {
		return time.Time{}, errors.New("header unread")
	}
	return r.Header.Time, nil
}

func (n *cometNode) Query(ctx context.Context, path string, data []byte, height int64) ([]byte, error) {
	r, err := n.c.ABCIQueryWithOptions(ctx, path, data, rpcclient.ABCIQueryOptions{Height: height})
	if err != nil || r == nil {
		return nil, fmt.Errorf("query %s unread", path)
	}
	q := r.Response
	return checkAnswer(path, height, q.Code, q.Log, q.Height, q.Value)
}

// checkAnswer is the one reading of an ABCI query answer: a code or a log refuses, and so does a height other than
// the one asked (a store asked a height it no longer holds answers code 0, no value, and a log).
func checkAnswer(path string, asked int64, code uint32, log string, got int64, value []byte) ([]byte, error) {
	if code != 0 || log != "" {
		return nil, fmt.Errorf("query %s refused (code %d): %s", path, code, clip(log))
	}
	if asked > 0 && got != asked {
		return nil, fmt.Errorf("query %s answered height %d, not %d", path, got, asked)
	}
	return value, nil
}

func (n *cometNode) Broadcast(ctx context.Context, tx []byte) ([]byte, uint32, string, error) {
	r, err := n.c.BroadcastTxSync(ctx, tx)
	if err != nil || r == nil {
		return nil, 0, "", errors.New("broadcast answer lost")
	}
	return r.Hash, r.Code, r.Log, nil
}

func (n *cometNode) Tx(ctx context.Context, hash []byte) (txFate, bool, error) {
	r, err := n.c.Tx(ctx, hash, false)
	if err != nil {
		// CometBFT answers an unknown hash with an error, as it answers a node that is down: the caller tells
		// them apart only by waiting, and never reads either as a refusal.
		return txFate{}, false, nil
	}
	if r == nil || r.Height <= 0 {
		return txFate{}, false, errors.New("tx answer unreadable")
	}
	f := txFate{height: r.Height, code: r.TxResult.Code, log: r.TxResult.Log}
	for _, e := range r.TxResult.Events {
		ev := txEvent{kind: e.Type, attrs: map[string]string{}}
		for _, a := range e.Attributes {
			ev.attrs[a.Key] = a.Value
		}
		f.events = append(f.events, ev)
	}
	return f, true, nil
}
