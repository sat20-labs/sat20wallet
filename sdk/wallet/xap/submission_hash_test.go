package xap_test

import (
	"github.com/ethereum/go-ethereum/core/types"
	"strings"
)

func ethereumSignedHash(raw []byte) (string, error) {
	var tx types.Transaction
	if e := tx.UnmarshalBinary(raw); e != nil {
		return "", e
	}
	return strings.TrimPrefix(tx.Hash().Hex(), "0x"), nil
}
