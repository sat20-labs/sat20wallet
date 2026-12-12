package wallet

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"

	db "github.com/sat20-labs/indexer/common"
)

// These immutable, content-addressed bytes are owned by RGB, not by any
// particular prepared, committed, or punishment journal. The caller binds
// the references to the exact authorized transaction/scope before use.
type rgbSTPProofLeaves map[[32]byte][]byte

type rgbSTPProofTransform func([]byte) ([]byte, error)

func rgbSTPLeafKey(hash [32]byte) []byte {
	return []byte(fmt.Sprintf("%srgb11-stp-proof-%x", GetDBKeyPrefix(), hash))
}

func (p rgbSTPProofLeaves) pack(raw []byte) ([]byte, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	sum := sha256.Sum256(raw)
	p[sum] = raw
	return sum[:], nil
}

func (p rgbSTPProofLeaves) stage(kv db.KVDB, batch db.WriteBatch) error {
	for sum, proof := range p {
		key := rgbSTPLeafKey(sum)
		stored, err := kv.Read(key)
		switch {
		case err == nil:
			if !bytes.Equal(stored, proof) {
				return fmt.Errorf("RGB commitment recovery proof leaf differs")
			}
		case errors.Is(err, db.ErrKeyNotFound):
			if err := batch.Put(key, proof); err != nil {
				return err
			}
		default:
			return err
		}
	}
	return nil
}

func loadRGBSTPLeaves(kv db.KVDB) rgbSTPProofTransform {
	cache := make(rgbSTPProofLeaves)
	return func(ref []byte) ([]byte, error) {
		if len(ref) == 0 {
			return nil, nil
		}
		if len(ref) != sha256.Size {
			return nil, fmt.Errorf("invalid RGB commitment recovery proof reference")
		}
		sum := [32]byte(ref)
		if raw, ok := cache[sum]; ok {
			return raw, nil
		}
		raw, err := kv.Read(rgbSTPLeafKey(sum))
		if err != nil || sha256.Sum256(raw) != sum {
			return nil, fmt.Errorf("RGB commitment recovery proof leaf is missing or invalid")
		}
		cache[sum] = raw
		return raw, nil
	}
}

func mapRGBSTPProofs(f rgbSTPProofTransform, fields ...*[]byte) error {
	for _, field := range fields {
		value, err := f(*field)
		if err != nil {
			return err
		}
		*field = value
	}
	return nil
}

func (branch *rgbSTPRecoveryBranch) mapProofs(f rgbSTPProofTransform) error {
	if err := mapRGBSTPProofs(f, &branch.Asset, &branch.Recovery); err != nil {
		return err
	}
	for i := range branch.Other {
		if err := branch.Other[i].mapProofs(f); err != nil {
			return err
		}
	}
	for i := range branch.Aux {
		if err := branch.Aux[i].mapProofs(f); err != nil {
			return err
		}
	}
	return nil
}

func (r *rgbSTPRecovery) mapProofs(f rgbSTPProofTransform) error {
	if err := mapRGBSTPProofs(f, &r.Funding, &r.Snapshot, &r.Closing); err != nil {
		return err
	}
	for _, branch := range []*rgbSTPRecoveryBranch{&r.Commitment, &r.Local, &r.Remote} {
		if err := branch.mapProofs(f); err != nil {
			return err
		}
	}
	return nil
}
