//go:build pwa

package e2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"net/url"
	"testing"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/satoshinet/btcjson"
	"github.com/sat20-labs/satoshinet/btcutil"
	spsbt "github.com/sat20-labs/satoshinet/btcutil/psbt"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/stretchr/testify/require"
)

type pwaDappSatsPSBT struct {
	PSBT        string `json:"psbt"`
	TxID        string `json:"txid"`
	PeerIndexer string `json:"peerIndexer"`
}

type pwaDappBootCoin struct {
	tx    *wire.MsgTx
	block chainhash.Hash
	h, j  int
}

func dappSatsBootCoins(t *testing.T, net *realSatoshiNet, script []byte) ([2]chainhash.Hash, []pwaDappBootCoin) {
	t.Helper()
	block := func(h int32) *wire.MsgBlock {
		p := blockAtHeight(t, net.Bootstrap, h)
		q := blockAtHeight(t, net.Core, h)
		require.Equal(t, p.BlockHash(), q.BlockHash(), "both original nodes must attest the boot block")
		return p
	}
	b1, b2 := block(1), block(2)
	h1 := findAnchorTx(t, b1)
	h2 := findAnchorSpend(t, b2, h1)
	require.Len(t, h1.TxOut, 3)
	require.Len(t, h2.TxIn, 1)
	require.Len(t, h2.TxIn[0].Witness, 4)
	require.Len(t, h2.TxOut, 1)
	parent := h1.TxOut[0]
	require.True(t, bytes.Equal(h2.TxOut[0].PkScript, script) && h2.TxOut[0].Value == parent.Value-1000 &&
		len(h2.TxOut[0].Assets) == 0, "the original H2 recipient must be the exact A0 plain-sat owner")
	fetcher := txscript.NewCannedPrevOutputFetcher(parent.PkScript, parent.Value, parent.Assets)
	engine, err := txscript.NewEngine(parent.PkScript, h2, 0, txscript.StandardVerifyFlags, nil,
		txscript.NewTxSigHashes(h2, fetcher), parent.Value, parent.Assets, fetcher)
	require.NoError(t, err)
	require.NoError(t, engine.Execute(), "original H2 must spend the real two-signature anchor")

	// Boot's real H3 self-send consumes H2:0; its H4 scheduled self-send
	// may consume H3 change. Only select a real, still-unspent vout 0
	// from these two same-root, exact 10,000-sat self-sends.
	lineage := map[wire.OutPoint]int64{{Hash: h2.TxHash(), Index: 0}: h2.TxOut[0].Value}
	coins := make([]pwaDappBootCoin, 0, 2)
	for h := int32(3); h <= 4; h++ {
		b := block(h)
		var lane pwaDappBootCoin
		for j, tx := range b.Transactions {
			if j == 0 || len(tx.TxIn) == 0 || len(tx.TxOut) == 0 || tx.TxOut[0].Value != 10_000 {
				continue
			}
			var input, output int64
			match := true
			for _, in := range tx.TxIn {
				value := lineage[in.PreviousOutPoint]
				input += value
				match = match && value > 0
			}
			for _, out := range tx.TxOut {
				output += out.Value
				match = match && out.Value > 0 && len(out.Assets) == 0 && bytes.Equal(out.PkScript, script)
			}
			if match && input-output == wallet.DEFAULT_FEE_SATSNET {
				require.Nil(t, lane.tx, "the original boot self-send must be unambiguous")
				lane = pwaDappBootCoin{tx, b.BlockHash(), int(h), j}
			}
		}
		require.NotNil(t, lane.tx, "original H3/H4 A0 self-send with H2-only ancestry was not found")
		for i, out := range lane.tx.TxOut {
			lineage[wire.OutPoint{Hash: lane.tx.TxHash(), Index: uint32(i)}] = out.Value
		}
		coins = append(coins, lane)
	}
	return [2]chainhash.Hash{b1.BlockHash(), b2.BlockHash()}, coins
}

// Build only an unsigned test request from the original, already owned
// shared chain. The caller gives the resulting descriptor to dappSatsPSBT,
// uses A0's ordinary browser identity and only B0's public address/script,
// and calls the returned checker after the real browser has closed cleanly.
// No new services, funding, private signing, reservations, or broadcasts.
func prepPWADappSatsPSBT(t *testing.T, net *realSatoshiNet, owner, recipient *wallet.Manager) (pwaDappSatsPSBT, func()) {
	t.Helper()
	require.True(t, pwaPOSFromFirst(t), "only the original owned shared Regtest with v2 at H1 is supported")
	require.NotNil(t, net)
	require.NotNil(t, net.Bootstrap)
	require.NotNil(t, net.Core)
	nodes := []*testHarness{net.Bootstrap, net.Core}
	require.Equal(t, nodes, net.Nodes, "the fixture must use the two original owned roles")
	require.Equal(t, "bootstrap", net.Bootstrap.role)
	require.Equal(t, "core", net.Core.role)
	bases := make([]string, len(nodes))
	for i, node := range nodes {
		require.Positive(t, node.NodePID())
		raw, err := node.IndexerURL("regtest")
		require.NoError(t, err)
		u, err := url.Parse(raw)
		require.NoError(t, err)
		require.True(t, u.Scheme == "http" && u.Hostname() == "127.0.0.1" && u.Port() != "" &&
			u.User == nil && u.Path == "/regtest" && u.RawQuery == "" && u.Fragment == "")
		bases[i] = raw
	}
	require.NotEqual(t, bases[0], bases[1])
	require.NotEqual(t, net.Bootstrap.NodePID(), net.Core.NodePID())
	pubScript := func(m *wallet.Manager) []byte {
		t.Helper()
		require.NotNil(t, m)
		require.NotNil(t, m.GetWallet())
		require.Zero(t, m.GetCurrentAccountId(), "no other subaccount is selected")
		raw, err := wallet.GetPkScriptFromAddress(m.GetWallet().GetAddress())
		require.NoError(t, err)
		require.True(t, txscript.IsPayToTaproot(raw), "the normal root keys must back the two P2TR scripts")
		return raw
	}
	from, to := pubScript(owner), pubScript(recipient)
	require.False(t, bytes.Equal(from, to), "DApp signing uses a distinct recipient")
	anchors, coins := dappSatsBootCoins(t, net, from)
	var coin pwaDappBootCoin
	for i := len(coins) - 1; i >= 0; i-- {
		id := coins[i].tx.TxHash()
		a, err := net.Bootstrap.Client.GetTxOut(&id, 0, true)
		require.NoError(t, err)
		b, err := net.Core.Client.GetTxOut(&id, 0, true)
		require.NoError(t, err)
		require.Equal(t, a == nil, b == nil, "the original nodes disagree about the exact A0 output")
		if a != nil {
			coin = coins[i]
			break
		}
	}
	require.NotNil(t, coin.tx, "no original A0 boot vout 0 remains spendable; do not create replacement funding")
	previous := coin.tx.TxOut[0]
	const payment int64 = 2000
	change := previous.Value - payment - wallet.DEFAULT_FEE_SATSNET
	require.Positive(t, change)
	parentID := coin.tx.TxHash()
	point := wire.OutPoint{Hash: parentID, Index: 0}
	require.False(t, owner.IsLocked_SatsNet(owner.GetWallet().GetAddress(), point.String()),
		"the existing wallet must not have reserved the selected output")
	tx := wire.NewMsgTx(wire.TxVersion)
	tx.AddTxIn(wire.NewTxIn(&point, nil, nil))
	tx.AddTxOut(wire.NewTxOut(payment, nil, to))
	tx.AddTxOut(wire.NewTxOut(change, nil, from))
	packet, err := spsbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)
	packet.Inputs[0].NonWitnessUtxo = coin.tx.Copy()
	packet.Inputs[0].WitnessUtxo = packet.Inputs[0].NonWitnessUtxo.TxOut[0]
	var buf bytes.Buffer
	require.NoError(t, packet.Serialize(&buf))
	require.LessOrEqual(t, buf.Len(), 32768)
	encoded := hex.EncodeToString(buf.Bytes())
	_, err = posPWAInspectPSBT(encoded, false)
	require.NoError(t, err)
	_, err = posPWAInspectPSBT(encoded, true)
	require.Error(t, err, "the original PSBT must not already be signed")

	txid := tx.TxHash()
	parentHex, err := wallet.EncodeMsgTx_SatsNet(coin.tx)
	require.NoError(t, err)
	proofBlocks := []struct {
		Height int64
		Hash   chainhash.Hash
	}{{1, anchors[0]}, {2, anchors[1]}, {int64(coin.h), coin.block}}
	type tip struct {
		Hash   chainhash.Hash
		Height int32
	}
	sample := func() tip {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), rpcReadyTimeout)
		defer cancel()
		var shared tip
		for i, node := range nodes {
			best, height, err := node.Client.GetBestBlock()
			require.NoError(t, err)
			require.NotNil(t, best)
			require.GreaterOrEqual(t, height, int32(coin.h))
			if i == 0 {
				shared = tip{*best, height}
			} else {
				require.Equal(t, shared, tip{*best, height})
			}
			for _, want := range proofBlocks {
				got, err := node.Client.GetBlockHash(want.Height)
				require.True(t, err == nil && got != nil && *got == want.Hash, "canonical ancestry proof changed")
			}
			source, err := node.Client.GetRawTransactionVerbose(&parentID)
			require.True(t, err == nil && source != nil && source.Txid == parentID.String() &&
				source.Confirmations == uint64(height-int32(coin.h)+1) &&
				source.BlockHash == coin.block.String() && source.Hex == parentHex,
				"the real node must prove the exact confirmed original transaction bytes")
			unspent, err := node.Client.GetTxOut(&parentID, 0, true)
			require.True(t, err == nil && unspent != nil && unspent.BestBlock == best.String() &&
				unspent.Confirmations == int64(height-int32(coin.h)+1) && !unspent.Coinbase &&
				unspent.ScriptPubKey.Hex == hex.EncodeToString(from) && len(unspent.Assets) == 0)
			amount, err := btcutil.NewAmount(unspent.Value)
			require.True(t, err == nil && int64(amount) == previous.Value)
			indexHeight, err := pwaSharedIndexHeight(ctx, bases[i])
			require.True(t, err == nil && indexHeight == height, "both original indexers must reach the proved tip")
			out, err := crossExpandIndexedOutput(ctx, bases[i], point.String())
			require.True(t, err == nil && out != nil && out.ID == indexer.ToUtxoId(coin.h, coin.j, 0) &&
				out.Value == previous.Value && bytes.Equal(out.PkScript, from) && len(out.Assets) == 0,
				"both independent indexes must attest the exact unspent plain owner output")
			pool, err := node.Client.GetRawMempool()
			require.NoError(t, err)
			require.Empty(t, pool, "the signing-only fixture cannot share an active SatoshiNet mempool")
			seen, err := node.Client.GetRawTransactionVerbose(&txid)
			var absent *btcjson.RPCError
			require.True(t, seen == nil && errors.As(err, &absent) && absent.Code == btcjson.ErrRPCNoTxInfo &&
				absent.Message == "No information available about transaction "+txid.String(),
				"the candidate must be absent in this specific node, not hidden by a transport error")
		}
		for _, node := range nodes {
			hash, height, err := node.Client.GetBestBlock()
			require.True(t, err == nil && hash != nil && shared == (tip{*hash, height}), "the tip must stay fixed through this readback")
		}
		return shared
	}
	before := sample()
	return pwaDappSatsPSBT{encoded, txid.String(), bases[0]}, func() {
		t.Helper()
		require.Equal(t, before, sample(), "DApp signing must not change the original SatoshiNet tip or spend the live input")
	}
}
