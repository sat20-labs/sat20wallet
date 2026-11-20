package wallet

import (
	"bytes"
	"errors"

	"github.com/btcsuite/btcd/btcutil/hdkeychain"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

// derivePersonalPath derives an exact path from a detached private master. It
// neither uses the legacy purpose cache (whose coin type is Bitcoin) nor calls
// Derive on the master shared by wallet clones. In particular, HD public-key
// memoization and clearing temporary keys must not mutate another wallet view.
// The caller holds its wallet read/write lock while copying the master.
func derivePersonalPath(master *hdkeychain.ExtendedKey, path []uint32) (*secp256k1.PrivateKey, error) {
	if master == nil || !master.IsPrivate() || master.Depth() != 0 || len(path) == 0 {
		return nil, errors.New("personal derivation requires a private HD master")
	}
	key, err := master.ECPrivKey()
	if err != nil {
		return nil, err
	}
	if key.Key.IsZero() {
		key.Zero()
		return nil, errors.New("invalid HD master")
	}
	material := key.Serialize()
	key.Zero()
	node := hdkeychain.NewExtendedKey(bytes.Clone(master.Version()), material,
		bytes.Clone(master.ChainCode()), make([]byte, 4), 0, 0, true)
	owned := []*hdkeychain.ExtendedKey{node}
	defer func() {
		for i := len(owned) - 1; i >= 0; i-- {
			owned[i].Zero()
		}
	}()
	for _, child := range path {
		next, err := node.Derive(child)
		if err != nil {
			return nil, err
		} // never silently choose a different path
		owned = append(owned, next)
		node = next
	}
	return node.ECPrivKey()
}
