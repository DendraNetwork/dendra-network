package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"strings"

	txtypes "github.com/cosmos/cosmos-sdk/types/tx"
	signing "github.com/cosmos/cosmos-sdk/types/tx/signing"
	"github.com/cosmos/gogoproto/proto"
)

// The account index locates a candidate. Ante commits the sequence before
// message execution, so a failed message still leaves a sequence event.
// The receipt must agree with the index, and the block must supply the signed bytes.
func (d *device) sequenceOccupant(ctx context.Context, chain string, sequence, accountNumber uint64) (txResult, error) {
	id, err := d.node.chainID(ctx)
	if err != nil {
		return txResult{}, err
	}
	if id != chain {
		return txResult{}, errors.New("the node serves another chain")
	}
	r, err := d.node.sequenceReceipt(ctx, d.addr, sequence)
	if err != nil {
		return txResult{}, err
	}
	result, err := d.openingReceipt(ctx, r.Hash, sequence, true)
	if err != nil {
		return txResult{}, err
	}
	if result.Code != r.Code || result.Height != r.Height {
		return txResult{}, errors.New("the receipt disagrees with the sequence index")
	}
	raw, err := d.node.indexedTx(ctx, r.Height, r.Hash)
	if err != nil {
		return txResult{}, err
	}
	if err := d.verifySequenceTx(raw, id, accountNumber, sequence); err != nil {
		return txResult{}, err
	}
	again, err := d.node.sequenceReceipt(ctx, d.addr, sequence)
	if err != nil {
		return txResult{}, err
	}
	if !strings.EqualFold(again.Hash, r.Hash) || again.Height != r.Height || again.Code != r.Code {
		return txResult{}, errors.New("the sequence index changed between reads")
	}
	return result, nil
}

// A receipt found by its signed hash can omit the decoded transaction. When the
// node supplies it, its signer must agree. The sequence index always needs both.
func (d *device) openingReceipt(ctx context.Context, hash string, sequence uint64, requireSigner bool) (txResult, error) {
	var doc struct {
		Receipt txResponse `json:"tx_response"`
		Tx      *struct {
			Auth struct {
				Signers []struct {
					Key struct {
						Type  string `json:"@type"`
						Bytes []byte `json:"key"`
					} `json:"public_key"`
					Seq *uintString `json:"sequence"`
				} `json:"signer_infos"`
			} `json:"auth_info"`
		} `json:"tx"`
	}
	if err := d.node.get(ctx, "/cosmos/tx/v1beta1/txs/"+hash, &doc); err != nil {
		return txResult{}, err
	}
	result, err := doc.Receipt.result(hash)
	if err != nil {
		return txResult{}, err
	}
	if doc.Tx == nil && !requireSigner {
		return result, nil
	}
	if doc.Tx == nil || len(doc.Tx.Auth.Signers) != 1 {
		return txResult{}, errors.New("expected one signer in the transaction receipt")
	}
	s := doc.Tx.Auth.Signers[0]
	if d.key == nil || s.Key.Type != "/cosmos.crypto.secp256k1.PubKey" || !bytes.Equal(s.Key.Bytes, d.key.PubKey().Bytes()) || s.Seq == nil || uint64(*s.Seq) != sequence {
		return txResult{}, errors.New("the transaction did not use this key at this sequence")
	}
	return result, nil
}

func (n *node) sequenceReceipt(ctx context.Context, addr string, sequence uint64) (txResult, error) {
	var index struct {
		Total *uintString  `json:"total"`
		Rows  []txResponse `json:"tx_responses"`
	}
	query := fmt.Sprintf("tx.acc_seq='%s/%d'", addr, sequence)
	if err := n.get(ctx, "/cosmos/tx/v1beta1/txs?limit=2&query="+url.QueryEscape(query), &index); err != nil {
		return txResult{}, err
	}
	if index.Total == nil || *index.Total != 1 || len(index.Rows) != 1 {
		return txResult{}, errors.New("the index did not identify one transaction")
	}
	if index.Rows[0].Height == 0 {
		return txResult{}, errors.New("the sequence index did not name a block")
	}
	return index.Rows[0].result("")
}

func (n *node) indexedTx(ctx context.Context, height uintString, hash string) ([]byte, error) {
	var doc struct {
		Block struct {
			Header struct {
				Height uintString `json:"height"`
			} `json:"header"`
			Data struct {
				Txs [][]byte `json:"txs"`
			} `json:"data"`
		} `json:"block"`
	}
	if err := n.get(ctx, fmt.Sprintf("/cosmos/base/tendermint/v1beta1/blocks/%d", height), &doc); err != nil {
		return nil, fmt.Errorf("the indexed block could not be read: %w", err)
	}
	if doc.Block.Header.Height != height {
		return nil, errors.New("the node did not return the indexed block height")
	}
	for _, raw := range doc.Block.Data.Txs {
		if strings.EqualFold(fmt.Sprintf("%X", sha256.Sum256(raw)), hash) {
			return raw, nil
		}
	}
	return nil, errors.New("the indexed block has no transaction matching the hash")
}

func (d *device) verifySequenceTx(raw []byte, chainID string, accountNumber, sequence uint64) error {
	var tx txtypes.TxRaw
	if err := proto.Unmarshal(raw, &tx); err != nil {
		return errors.New("the indexed transaction bytes could not be decoded")
	}
	// The signature covers the body and auth info. Rewriting the unsigned
	// envelope must not give the pending opening another hash.
	canonical, err := proto.Marshal(&txtypes.TxRaw{BodyBytes: tx.BodyBytes, AuthInfoBytes: tx.AuthInfoBytes, Signatures: tx.Signatures})
	if err != nil || !bytes.Equal(raw, canonical) {
		return errors.New("the indexed transaction bytes are not canonical")
	}
	var body txtypes.TxBody
	if err := proto.Unmarshal(tx.BodyBytes, &body); err != nil {
		return errors.New("the indexed transaction body could not be decoded")
	}
	if body.Unordered {
		return errors.New("an unordered transaction does not use an account sequence")
	}
	var auth txtypes.AuthInfo
	if err := proto.Unmarshal(tx.AuthInfoBytes, &auth); err != nil {
		return errors.New("the indexed transaction signer info could not be decoded")
	}
	if len(tx.Signatures) != 1 || len(auth.SignerInfos) != 1 {
		return errors.New("the indexed transaction must have one signer and one signature")
	}
	signer := auth.SignerInfos[0]
	if signer.Sequence != sequence || signer.ModeInfo.GetSingle().GetMode() != signing.SignMode_SIGN_MODE_DIRECT {
		return errors.New("the indexed transaction did not sign directly at this sequence")
	}
	signed, err := proto.Marshal(&txtypes.SignDoc{
		BodyBytes: tx.BodyBytes, AuthInfoBytes: tx.AuthInfoBytes, ChainId: chainID, AccountNumber: accountNumber,
	})
	if err != nil {
		return errors.New("the indexed transaction sign document could not be encoded")
	}
	if !d.key.PubKey().VerifySignature(signed, tx.Signatures[0]) {
		return errors.New("the indexed transaction signature is invalid for this account")
	}
	return nil
}
