//go:build rgb11repair && !wasm

// One-time repair for testnet bootstrap order 2. Run with the node stopped.
// The database lock must be available. Never alter a transaction or settlement.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/cockroachdb/pebble"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
)

type reader struct {
	indexer.KVDB
	db *pebble.DB
}

func (r reader) Read(key []byte) ([]byte, error) {
	value, closer, err := r.db.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, indexer.ErrKeyNotFound
	}
	if err != nil {
		return nil, err
	}
	return bytes.Clone(value), closer.Close()
}

func run(apply bool) (err error) {
	const path = "/data/satoshinet_testnet/data/db/stp/testnet"
	db, err := pebble.Open(path, &pebble.Options{ReadOnly: !apply, ErrorIfNotExists: true})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	view := reader{db: db}
	key, value, err := wallet.TestnetPoolInput(view)
	if err != nil {
		return err
	}
	old, err := view.Read(key)
	if err == nil {
		if !bytes.Equal(old, value) {
			return errors.New("refuse to overwrite conflicting input reference")
		}
		fmt.Println("order 2 already has the verified reference")
		return nil
	}
	if !errors.Is(err, indexer.ErrKeyNotFound) {
		return err
	}
	if !apply {
		fmt.Println("verified missing order 2 input reference, dry run")
		return nil
	}
	if err := db.Set(key, value, pebble.Sync); err != nil {
		return err
	}
	got, err := view.Read(key)
	if err != nil || !bytes.Equal(got, value) {
		return errors.New("reference readback failed")
	}
	fmt.Println("verified one order 2 input reference after write")
	return nil
}

func main() {
	apply := flag.Bool("apply", false, "insert the single verified input reference")
	flag.Parse()
	if err := run(*apply); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
