package main

import (
	"github.com/cosmos/cosmos-sdk/types/bech32"
)

// addressPrefix is the human part of every account address of the chain (dendra1...).
const addressPrefix = "dendra"

// addressBytes is the length of an account address made from a secp256k1 key, the only kind a kit holds. A 32-byte
// address is a module or a derived account: nobody installs a miner on one, and the service never opens it.
const addressBytes = 20

// maxAddressLen bounds what is decoded at all: a dendra1 address of 20 bytes is 45 characters.
const maxAddressLen = 90

// validAddress accepts one canonical account address: the dendra prefix, a valid checksum, 20 bytes, and the exact
// lowercase text the encoder gives back. bech32 also accepts an all-uppercase spelling of the same address; two
// spellings of one account would be two lines of the ledger, so only the canonical one is taken.
func validAddress(s string) bool {
	if s == "" || len(s) > maxAddressLen {
		return false
	}
	hrp, data, err := bech32.DecodeAndConvert(s)
	if err != nil || hrp != addressPrefix || len(data) != addressBytes {
		return false
	}
	again, err := bech32.ConvertAndEncode(addressPrefix, data)
	return err == nil && again == s
}
