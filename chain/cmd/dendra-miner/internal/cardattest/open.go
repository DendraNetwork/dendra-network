package cardattest

import (
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Open uses the active identity and reads a fresh account sequence for each signature.
func Open(env map[string]string, chain *chaincli.Chain, address, keydir string) *Client {
	u := URLOf(env)
	if u == "" || chain == nil || address == "" || chain.ID == "" || chain.ChainID == "" {
		return &Client{}
	}
	c := *chain
	dir := env[hwsend.DetailDirEnv]
	if dir == "" {
		dir = hwsend.DetailDirDefault
	}
	kit := hwsend.NewDeps(env, nil).Kit
	return &Client{URL: u, Address: address, Deps: Deps{
		Get:  Get,
		Post: Post,
		Head: func() (Head, bool) { return HeadOf(c.Status()) },
		Sign: func(body []byte, height uint64) (map[string]string, error) {
			s := &relay.Signer{Chain: &c, Address: address, Dir: keydir}
			return s.SignAt(KindPrefix+c.ChainID, c.ID, body, height)
		},
		Body: func() []byte {
			b, _ := hwsend.BuildBody(hwsend.ReadDetail(dir, time.Now()), []any{}, nil, kit())
			return b
		},
		Tx: func(hash string) (wire.Object, bool) {
			if !wire.HashPattern.MatchString(hash) {
				return nil, false
			}
			d, err := c.Read("query", "tx", hash, "--output", "json")
			return d, err == nil
		},
		Sleep: time.Sleep,
	}}
}

// HeadOf reads the sync information of `dendrad status` (chaincli.Chain.Status): the height, the block time and
// whether the node is catching up; ok false when the height or the time is not read, or catching_up is not a boolean.
func HeadOf(sync wire.Object) (Head, bool) {
	if sync == nil {
		return Head{}, false
	}
	h, ok := wire.UintValue(sync["latest_block_height"])
	if !ok || h == 0 {
		return Head{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, wire.Text(sync["latest_block_time"]))
	if err != nil || at.Unix() <= 0 {
		return Head{}, false
	}
	catching := false
	if v, present := sync["catching_up"]; present {
		b, isBool := v.(bool)
		if !isBool {
			return Head{}, false
		}
		catching = b
	}
	return Head{Height: h, Time: at.Unix(), CatchingUp: catching}, true
}
