package wallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/stretchr/testify/require"
)

// Exercise the real IndexerClient JSON requests without a listening port or
// external dependencies. The fixture verifies and accepts actual signed bytes.
type rgb11VisibilityFixtureHTTP struct {
	chain           *coreE2EChain
	mu              sync.Mutex
	calls           []string
	outputBatches   [][]string
	loseBroadcast   bool
	ignoreWitness   string
	transformOutput func([]*indexerwire.BitcoinUTXOStatus) []*indexerwire.BitcoinUTXOStatus
}

const (
	rgb11VisibilityUTXOs = "/v3/bitcoin/utxos/status"
	rgb11VisibilityTx    = "/v3/bitcoin/tx/status/batch"
	rgb11VisibilitySend  = "/v3/bitcoin/tx/broadcast"
	rgb11VisibilityTxOut = "/v3/utxo/info/"
	rgb11VisibilityTip   = "/v3/bitcoin/tip"
	rgb11VisibilityHash  = "/btc/block/blockhash/"
)

func (e *rgb11VisibilityFixtureHTTP) SendGetRequest(url *URL) ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	path := strings.TrimPrefix(url.Path, "/fixture")
	e.calls = append(e.calls, path)
	switch {
	case path == rgb11VisibilityTip:
		tip, err := e.chain.GetTip()
		if err != nil {
			return nil, err
		}
		return json.Marshal(indexerwire.BitcoinTipResp{
			Data: &indexerwire.BitcoinTip{Height: tip.Height, BlockHash: tip.BlockHash},
		})
	case strings.HasPrefix(path, rgb11VisibilityHash):
		height, err := strconv.Atoi(strings.TrimPrefix(path, rgb11VisibilityHash))
		if err != nil {
			return nil, err
		}
		hash, err := (&coreE2EL1Indexer{chain: e.chain}).GetBlockHash(height)
		if err != nil {
			return nil, err
		}
		return json.Marshal(indexerwire.BlockHashResp{Data: hash})
	case strings.HasPrefix(path, rgb11VisibilityTxOut):
		output, err := (&coreE2EL1Indexer{chain: e.chain}).GetTxOutput(strings.TrimPrefix(path, rgb11VisibilityTxOut))
		if err != nil {
			return nil, err
		}
		return json.Marshal(indexerwire.TxOutputRespV3{Data: output.ToAssetsInUtxo()})
	case strings.HasPrefix(path, "/v3/address/asset/"):
		// The initial asset, not the transfer under observation, needs a
		// carrier from the controlled address's plain UTXO list.
		address := strings.Split(strings.TrimPrefix(path, "/v3/address/asset/"), "/")[0]
		var result indexerwire.UtxosWithAssetRespV3
		for _, item := range (&coreE2EL1Indexer{chain: e.chain}).GetUtxoListWithTicker(address, nil) {
			output, err := (&coreE2EL1Indexer{chain: e.chain}).GetTxOutput(item.OutPoint)
			if err != nil {
				return nil, err
			}
			result.Data = append(result.Data, output.ToAssetsInUtxo())
		}
		return json.Marshal(result)
	}
	return nil, fmt.Errorf("unexpected Bitcoin fixture GET %s", path)
}

func (e *rgb11VisibilityFixtureHTTP) SendPostRequest(url *URL, raw []byte) ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	path := strings.TrimPrefix(url.Path, "/fixture")
	e.calls = append(e.calls, path)
	switch path {
	case rgb11VisibilityUTXOs:
		var req indexerwire.BitcoinOutpointsReq
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		e.outputBatches = append(e.outputBatches, req.Outpoints)
		result := indexerwire.BitcoinUTXOStatusResp{}
		for _, point := range req.Outpoints {
			output, err := e.chain.GetUTXO(point)
			item := &indexerwire.BitcoinUTXOStatus{Outpoint: point}
			if err != nil {
				item.Error = err.Error()
			} else if output != nil {
				item.Exists, item.Unspent = true, true
				item.Value, item.PkScript = output.Value, hex.EncodeToString(output.PkScript)
				item.Confirmations = output.Confirmations
			}
			result.Data = append(result.Data, item)
		}
		if e.transformOutput != nil {
			result.Data = e.transformOutput(result.Data)
		}
		return json.Marshal(result)
	case rgb11VisibilityTx:
		var req indexerwire.BitcoinTxIDsReq
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		result := indexerwire.BitcoinTxStatusResp{}
		for _, id := range req.TxIDs {
			status, _ := e.chain.GetTxStatus(id)
			item := &indexerwire.BitcoinTxStatus{TxID: id}
			if id != e.ignoreWitness && status != nil {
				item.InMempool, item.Confirmed = status.InMempool, status.Confirmed
				item.Exists = status.InMempool || status.Confirmed
				item.Confirmations = status.Confirmations
			}
			result.Data = append(result.Data, item)
		}
		return json.Marshal(result)
	case rgb11VisibilitySend:
		var req indexerwire.BitcoinBroadcastReq
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		txBytes, err := hex.DecodeString(req.RawTx)
		if err != nil {
			return nil, err
		}
		txID, err := e.chain.Broadcast(txBytes)
		if err != nil {
			return nil, err
		}
		if e.loseBroadcast {
			return nil, context.DeadlineExceeded
		}
		return json.Marshal(indexerwire.BitcoinBroadcastResp{Data: &indexerwire.BitcoinBroadcastResult{Accepted: true, TxID: txID}})
	}
	return nil, fmt.Errorf("unexpected Bitcoin fixture POST %s", path)
}

func TestRGB11OutOfBandBatchesVisibilityQueries(t *testing.T) {
	previousChain := _chain
	_chain = "testnet"
	t.Cleanup(func() { _chain = previousChain })
	for _, tc := range []struct {
		name   string
		legacy bool
		lost   bool
	}{
		{name: "legacy-scalar-first-broadcast", legacy: true},
		{name: "first-broadcast"},
		{name: "response-lost-output-proves-broadcast", lost: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			chain := newCoreE2EChain()
			transport := &rgb11VisibilityFixtureHTTP{chain: chain}
			backend := NewIndexerClient("http", "fixture.invalid", "/fixture", transport)
			evidence := newIndexerBitcoinEvidenceProvider(backend)
			if tc.legacy {
				// The original provider interface only exposed scalar reads.
				evidence = struct {
					rgb11wallet.BitcoinEvidenceProvider
				}{evidence}
			}
			senderWallet := NewInternalWalletWithMnemonic(coreE2ESenderMnemonic, "", GetChainParam())
			recipientWallet := NewInternalWalletWithMnemonic(coreE2EReceiverMnemonic, "", GetChainParam())
			chain.fund(t, senderWallet.GetAddress(), 2)
			sender := newRGB11FlowManager(t, senderWallet, backend, evidence, 950)
			recipient := newRGB11FlowManager(t, recipientWallet, backend, evidence, 951)
			// Count the synchronous operation, not its background reconciler.
			sender.rgbManager.scopeStates.stopReconciliations()
			recipient.rgbManager.scopeStates.stopReconciliations()
			issued, err := sender.IssueRGB11Asset(ctx, RGB11IssueRequest{Schema: "NIA", Ticker: "BATCH", Name: "Visibility batch", Amounts: []uint64{100}})
			require.NoError(t, err)
			invoice, err := recipient.rgbManager.CreateRGB11Invoice(RGB11InvoiceRequest{Mode: "witness", TransportMode: "out-of-band", ContractID: issued.ContractID, AmountRaw: "30", WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix()})
			require.NoError(t, err)
			transport.mu.Lock()
			transport.calls = nil
			transport.outputBatches = nil
			transport.mu.Unlock()

			prepared, err := sender.PrepareRGB11Transfer(ctx, RGB11SendRequest{Invoice: invoice.Invoice, FeeRate: 2, MinConfirmations: 1})
			require.NoError(t, err)
			transport.mu.Lock()
			if tc.lost {
				// The tx index is lagging even when gettxout can see the new
				// outputs. Reconciliation must make a fresh read and never re-pay.
				transport.ignoreWitness = prepared.State.WitnessTxID
				transport.loseBroadcast = true
			}
			transport.mu.Unlock()

			txID, err := sender.BroadcastRGB11OutOfBand([]string{prepared.State.TransferID})
			require.NoError(t, err)
			require.Equal(t, prepared.State.WitnessTxID, txID)
			require.Equal(t, 1, chain.broadcastCount())

			want := []string{rgb11VisibilityUTXOs, rgb11VisibilityTxOut + issued.OutPoints[0],
				rgb11VisibilityTx, rgb11VisibilityUTXOs, rgb11VisibilitySend}
			wantBatches := [][]string{{issued.OutPoints[0]}, {txID + ":1", txID + ":2"}}
			if tc.legacy {
				want = []string{rgb11VisibilityUTXOs, rgb11VisibilityTxOut + issued.OutPoints[0],
					rgb11VisibilityTx, rgb11VisibilityUTXOs, rgb11VisibilityUTXOs, rgb11VisibilitySend}
				wantBatches = [][]string{{issued.OutPoints[0]}, {txID + ":1"}, {txID + ":2"}}
			}
			if tc.lost {
				want = append(want, rgb11VisibilityTx, rgb11VisibilityUTXOs)
				wantBatches = append(wantBatches, []string{txID + ":1", txID + ":2"})
			}
			transport.mu.Lock()
			got, batches := append([]string(nil), transport.calls...), append([][]string(nil), transport.outputBatches...)
			transport.mu.Unlock()
			require.Equal(t, want, got)
			require.Equal(t, wantBatches, batches)
			t.Logf("real IndexerClient transport calls: %d (broadcasts: %d)", len(got), chain.broadcastCount())
		})
	}
}

func TestRGB11BatchedVisibilityRejectsWrongOutput(t *testing.T) {
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{}, nil, nil))
	tx.AddTxOut(wire.NewTxOut(1000, []byte{0x51}))
	tx.AddTxOut(wire.NewTxOut(2000, []byte{0x52}))
	var raw bytes.Buffer
	require.NoError(t, tx.Serialize(&raw))
	txid := tx.TxID()
	points := []string{txid + ":0", txid + ":1"}
	pending := &rgb11wallet.PendingTransfer{
		State: rgb11wallet.TransferState{WitnessTxID: txid, OutputOutPoints: points}, SignedTx: raw.Bytes(),
	}

	for _, tc := range []struct {
		name      string
		transform func([]*indexerwire.BitcoinUTXOStatus) []*indexerwire.BitcoinUTXOStatus
		visible   bool
	}{
		{name: "unavailable-row-does-not-hide-exact-positive", transform: func(rows []*indexerwire.BitcoinUTXOStatus) []*indexerwire.BitcoinUTXOStatus {
			rows[0].Error = "temporary indexer problem"
			return rows
		}, visible: true},
		{name: "wrong-value-and-script", transform: func(rows []*indexerwire.BitcoinUTXOStatus) []*indexerwire.BitcoinUTXOStatus {
			rows[0].Value++
			rows[1].PkScript = "51"
			return rows
		}},
		{name: "duplicate-key-does-not-yield-visibility", transform: func(rows []*indexerwire.BitcoinUTXOStatus) []*indexerwire.BitcoinUTXOStatus {
			return []*indexerwire.BitcoinUTXOStatus{rows[0], rows[0]}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := newCoreE2EChain()
			for vout, point := range points {
				output := &TxOutput{OutPointStr: point, OutValue: *tx.TxOut[vout]}
				chain.outputs[point] = output
			}
			transport := &rgb11VisibilityFixtureHTTP{chain: chain, transformOutput: tc.transform}
			evidence := newIndexerBitcoinEvidenceProvider(NewIndexerClient("http", "fixture.invalid", "/fixture", transport))
			manager := &Manager{}
			manager.rgbManager = &rgb11Manager{Manager: manager, evidence: evidence}
			got, visible := manager.rgbManager.expectedRGB11TransactionStatus(pending)
			require.Equal(t, tc.visible, visible)
			require.Equal(t, txid, got.TxID)
			require.Equal(t, tc.visible, got.InMempool)
			require.Equal(t, []string{rgb11VisibilityTx, rgb11VisibilityUTXOs}, transport.calls)
		})
	}
}
