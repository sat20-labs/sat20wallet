//go:build rgb11repair && !wasm

package wallet

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// TestnetPoolInput plans the single missing reference for the reviewed
// testnet withdrawal. No wallet is unlocked and the caller owns the write.
func TestnetPoolInput(db indexer.KVDB) ([]byte, []byte, error) {
	const (
		txid    = "18a34c11a8c43362ac658d6bfce25bc06b90dbd8db5d7067a27330100710aa50"
		point   = "8569e4b41d927c5cbaa01e11ec838de632dab05eaa64cc47da950baa5c76eaf6:2"
		archive = "e732b341c9d97f70e9919f7af02f9b71247278c97d9f0ca704de0040886370a0"
	)
	_chain, _mode = "testnet", BOOTSTRAP_NODE
	raw, err := db.Read(rgb11ContractWithdrawKey("signed", txid))
	if err != nil {
		return nil, nil, err
	}
	var pair rgb11ContractBroadcastPair
	if rgb11ContractDealID(raw) != archive || json.Unmarshal(raw, &pair) != nil ||
		pair.Version != 1 || pair.Proof == nil {
		return nil, nil, fmt.Errorf("signed pair differs from the verified backup")
	}
	channel, _, _, err := ParseContractURL(pair.ContractURL)
	if err != nil || channel == "" {
		return nil, nil, ErrRGB11Inconsistent
	}
	if _, err := db.Read(rgb11ContractWithdrawKey("settled", txid)); !errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, nil, fmt.Errorf("cannot establish that order 2 is still unsettled")
	}
	raw, err = db.Read(rgb11ContractWithdrawKey("pending", rgb11ContractDealID([]byte(pair.ContractURL))))
	if err != nil {
		return nil, nil, err
	}
	var pending rgb11ContractPendingWithdrawal
	if json.Unmarshal(raw, &pending) != nil || pending.Version != 1 || pending.Settled ||
		pending.ContractURL != pair.ContractURL || pending.Deal == nil || pending.Deal.TxId != txid ||
		pending.Deal.Reason != INVOKE_RESULT_WITHDRAW || len(pending.Deal.ItemIDs) != 1 || pending.Deal.ItemIDs[0] != 2 {
		return nil, nil, fmt.Errorf("withdrawal journal differs from order 2")
	}
	tx, err := decodeRGB11BroadcastTx(pair.Bitcoin)
	if err != nil || tx.TxID() != txid {
		return nil, nil, ErrRGB11Inconsistent
	}
	client := NewIndexerClient("http", "127.0.0.1:8019", "btc/testnet", NewHTTPClient())
	manager := &rgb11Manager{
		Manager:         &Manager{db: db},
		account:         &localRGB11Account{WalletID: 1752719623764658, AccountIndex: 0},
		projectionStore: rgb11wallet.NewProjectionStore(db, nil),
		evidence:        newIndexerBitcoinEvidenceProvider(client),
	}
	if err := manager.projectionStore.SetScope(manager.rgb11ScopeKey()); err != nil {
		return nil, nil, err
	}
	observed, err := manager.evidence.GetRawTx(txid)
	if err != nil || !bytes.Equal(observed, pair.Bitcoin) {
		return nil, nil, fmt.Errorf("local testnet indexer did not return the exact signed transaction")
	}
	refs, err := manager.poolInputRefs(channel, pair.Proof, tx)
	if err != nil {
		return nil, nil, err
	}
	key := rgbPoolSpendKey(manager.rgb11ScopeKey(), channel, point)
	if len(refs) != 1 || len(refs[string(key)]) != 64 {
		return nil, nil, fmt.Errorf("unexpected public pool inputs")
	}
	return key, refs[string(key)], nil
}
