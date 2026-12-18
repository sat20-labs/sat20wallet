package e2e

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	indexercommon "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/stretchr/testify/require"
)

func TestSDKPWARealRegtestRGBDerivedSpliceAndSiblingRecipient(t *testing.T) {
	configureSDKPWARegtestPOSV2(t)
	network := prepareSDKPWARegtestNodes(t)
	a, peerRecipient, mine, closeBoth := prepareSDKPWARegtestAssetsWithClose(t, true)
	attachRGB11RegtestWallet(t, a, network)
	attachRGB11RegtestWallet(t, peerRecipient, network)
	for _, manager := range []*wallet.Manager{a, peerRecipient} {
		ensureRGB11RegtestAccountManagement(t, manager)
		if !manager.GetAccountManagementStatus().RecoveryConfigured {
			auth, err := manager.ConfirmAccountStorage(wallet.AccountStorageTemporary, 0)
			require.NoError(t, err)
			ensureRGB11RegtestRecoveryPackage(t, manager, auth)
			requireE2EFirstBackup(t, manager)
		}
		requireE2EAccountWrite(t, manager)
	}
	channel := ensureRGB11RegtestChannel(t, a, network, mine)
	id := channel.ChannelId
	active := a.GetWallet().GetAddress()
	require.Equal(t, active, channel.LocalWallet().GetAddress())
	miner := a.GetWallet().GetAddressByIndex(1)
	issue, err := a.IssueRGB11Asset(t.Context(), wallet.RGB11IssueRequest{
		Schema: "NIA", Ticker: "SPLCWIT", Name: "Regtest derived splice receipt", Amounts: []uint64{100}})
	require.NoError(t, err)
	require.NotNil(t, issue)
	require.Len(t, issue.OutPoints, 1)
	issuePoint, err := wallet.UtxoToWireOutpoint(issue.OutPoints[0])
	require.NoError(t, err)
	issueTxID := issuePoint.Hash.String()
	// Read the new durable marker before any explicit refresh or use. The
	// value reference is the exact confirmed Bitcoin Core output.
	lockDB := a.GetDB()
	issueLock, err := lockDB.Read([]byte(wallet.GetLockedUtxoKey(wallet.L1_NETWORK_BITCOIN, issue.OutPoints[0])))
	require.NoError(t, err)
	var issueRow wallet.LockedUtxo
	require.NoError(t, wallet.DecodeFromBytes(issueLock, &issueRow))
	var issueStatus struct {
		Confirmations int64 `json:"confirmations"`
	}
	require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getrawtransaction", issueTxID, "true"), &issueStatus))
	require.Positive(t, issueStatus.Confirmations)
	issueTx, err := wallet.DecodeMsgTx(strings.TrimSpace(string(realRegtestBitcoinCLI(t, "getrawtransaction", issueTxID, "false"))))
	require.NoError(t, err)
	require.Equal(t, issueTxID, issueTx.TxID())
	require.Less(t, uint64(issuePoint.Index), uint64(len(issueTx.TxOut)))
	require.Positive(t, issueTx.TxOut[issuePoint.Index].Value)
	require.Equal(t, issueTx.TxOut[issuePoint.Index].Value, issueRow.Value, "first issued marker must contain the exact confirmed BTC face value")
	chainAsset, err := a.RGB11ChainAsset(&issue.AssetName, true)
	require.NoError(t, err)
	asset := &wallet.AssetName{AssetName: *chainAsset}
	ctx := t.Context()
	toWitness, err := a.CreateRGB11Invoice(wallet.RGB11InvoiceRequest{Mode: "witness", TransportMode: "out-of-band",
		ContractID: issue.ContractID, AmountRaw: "100", WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix()})
	require.NoError(t, err)
	transfer, err := a.PrepareRGB11Transfer(ctx, wallet.RGB11SendRequest{Invoice: toWitness.Invoice, FeeRate: 2, MinConfirmations: 1})
	require.NoError(t, err)
	txid, err := a.BroadcastRGB11OutOfBand([]string{transfer.State.TransferID})
	require.NoError(t, err)
	require.Equal(t, transfer.TxID, txid)
	confirmRGB11RegtestL1Tx(t, a, txid, miner, mine)
	receipt, err := a.AcceptRGB11Consignment(ctx, toWitness.RequestID, []byte(transfer.RecipientConsignment))
	require.NoError(t, err)
	require.Len(t, receipt.Allocations, 1)
	derived := receipt.Allocations[0].OutPoint
	require.Eventually(t, func() bool {
		points, err := a.GetUtxosWithAssetForJS(active, "100", issue.AssetName.String())
		return err == nil && len(points) == 1 && points[0] == derived
	}, rpcReadyTimeout, 200*time.Millisecond, "the confirmed self-receipt must supply its exact splice input")
	raw, err := a.GetIndexerRPCClient().GetRawTx(txid)
	require.NoError(t, err)
	witnessTx, err := wallet.DecodeMsgTx(raw)
	require.NoError(t, err)
	require.Greater(t, len(witnessTx.TxOut), 1)
	primary, err := wallet.GetPkScriptFromAddress(active)
	require.NoError(t, err)
	require.NotEqual(t, primary, witnessTx.TxOut[1].PkScript)

	waitSplice := func(manager *wallet.Manager, rid int64, want, activeL2 string) {
		t.Helper()
		require.Eventually(t, func() bool {
			reservation, found := manager.GetSplicingReservation(rid)
			if found && reservation != nil && reservation.GetStatus() != wallet.RS_CLOSED {
				return false
			}
			channel := manager.GetChannel(id)
			if channel == nil {
				return false
			}
			channel.Mutex.RLock()
			defer channel.Mutex.RUnlock()
			balance := channel.GetCommitLocalValue(asset)
			return channel.Status == wallet.CS_READY && balance != nil && balance.String() == want
		}, rpcReadyTimeout, 200*time.Millisecond, "actual channel splice must settle")
		waitRGB11RegtestPeerChannelReady(t, manager, network, id, activeL2)
	}
	sendSplice := func(manager *wallet.Manager, amount string, carrier []string) string {
		t.Helper()
		txid, rid, err := manager.SplicingIn(id, chainAsset.String(), amount, carrier, nil, nil, nil, 2, wallet.SPLICING_REASON_LOCAL)
		require.NoError(t, err)
		want, activeL2 := "60", ""
		if amount == "40" {
			want = "100"
			reservation, found := manager.GetSplicingReservation(rid)
			require.True(t, found)
			require.NotNil(t, reservation)
			anchorID := reservation.AnchorTxId()
			require.NotEmpty(t, anchorID)
			activeL2 = anchorID + ":0"
		}
		confirmRGB11RegtestL1Tx(t, manager, txid, miner, mine)
		waitSplice(manager, rid, want, activeL2)
		return txid
	}
	first := sendSplice(a, "60", nil)
	raw, err = a.GetIndexerRPCClient().GetRawTx(first)
	require.NoError(t, err)
	actual, err := wallet.DecodeMsgTx(raw)
	require.NoError(t, err)
	derivedSigned := false
	for _, vin := range actual.TxIn {
		if vin.PreviousOutPoint.String() == derived {
			require.Len(t, vin.Witness, 1)
			derivedSigned = true
		}
	}
	require.True(t, derivedSigned, "automatic splice must actually spend/sign its standard non-primary RGB witness")

	// Close both SDK/DB handles, keeping the actual chain and private wallet
	// files. The remainder must be recoverable on a fresh manager.
	reopen := func() {
		t.Helper()
		closeBoth(a)
		closeBoth(peerRecipient)
		a, peerRecipient, mine, closeBoth = prepareSDKPWARegtestAssetsWithClose(t, true)
		attachRGB11RegtestWallet(t, a, network)
		attachRGB11RegtestWallet(t, peerRecipient, network)
		requireE2EAccountWrite(t, a)
		requireE2EAccountWrite(t, peerRecipient)
	}
	reopen()
	var change string
	require.Eventually(t, func() bool {
		outputs, err := a.GetUtxosWithAssetForJS(active, "40", issue.AssetName.String())
		if err != nil || len(outputs) != 1 {
			return false
		}
		change = outputs[0]
		return true
	}, rpcReadyTimeout, 200*time.Millisecond, "partial splice change must be spendable after physical restart")
	require.NotEqual(t, derived, change)
	sendSplice(a, "40", []string{change})

	l2Address := wallet.PublicKeyToP2TRAddress_SatsNet(a.GetWallet().GetPubKey())
	toL2, _, err := a.UnlockFromChannel(id, l2Address, chainAsset.String(), "20", nil, nil)
	require.NoError(t, err)
	waitRGB11RegtestL2Transaction(t, a, network, toL2)
	l2Receiver := wallet.PublicKeyToP2TRAddress_SatsNet(peerRecipient.GetWallet().GetPubKey())
	require.Eventually(t, func() bool {
		balance := a.GetAssetBalance_SatsNet(l2Address, chainAsset)
		return balance != nil && balance.Int64() == 20
	}, rpcReadyTimeout, 200*time.Millisecond)
	l2, err := a.SendAssets_SatsNet(l2Receiver, chainAsset.String(), "5", nil)
	require.NoError(t, err)
	require.NotNil(t, l2)
	waitRGB11RegtestL2Transaction(t, a, network, l2.TxID())
	require.Eventually(t, func() bool {
		balance := peerRecipient.GetAssetBalance_SatsNet(l2Receiver, chainAsset)
		return balance != nil && balance.Int64() == 5
	}, rpcReadyTimeout, 200*time.Millisecond)

	require.NoError(t, a.SwitchAccount(1))
	sibling := a.GetWallet().GetAddress()
	require.NotEqual(t, active, sibling)
	require.NoError(t, a.SwitchAccount(0))
	requireE2EAccountWrite(t, a)
	rejected, rejectedID, err := a.SplicingOut(id, sibling, chainAsset.String(), "10", nil, nil, nil, 2, wallet.SPLICING_REASON_LOCAL, nil)
	require.ErrorContains(t, err, "this channel's linked local wallet account")
	require.Empty(t, rejected)
	require.Zero(t, rejectedID)
	out, rid, err := a.SplicingOut(id, "", chainAsset.String(), "10", nil, nil, nil, 2, wallet.SPLICING_REASON_LOCAL, nil)
	require.NoError(t, err)
	reservation, exists := a.GetSplicingReservation(rid)
	require.True(t, exists)
	require.NotNil(t, reservation)
	require.NotNil(t, reservation.AnchorTx)
	waitRGB11RegtestL2Transaction(t, a, network, reservation.AnchorTx.TxID())
	// A pending L2 deanchor precedes the normal monitor's Bitcoin submission.
	// Observe its exact admission; the fixture must never broadcast for it.
	require.Eventually(t, func() bool {
		height, _ := a.GetIndexerRPCClient().GetTxHeight(out)
		if height > 0 {
			return true
		}
		var pending []string
		require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getrawmempool"), &pending))
		for _, txid := range pending {
			if txid == out {
				return true
			}
		}
		return false
	}, rpcReadyTimeout, 200*time.Millisecond, "the normal splice-out monitor must submit its exact BTC transaction after the real deanchor")
	confirmRGB11RegtestL1Tx(t, a, out, miner, mine)
	waitSplice(a, rid, "70", "")
	require.Equal(t, active, a.GetWallet().GetAddress())
	require.Eventually(t, func() bool {
		balance, _, err := a.GetAssetAmountForJS(active, issue.AssetName.String())
		return err == nil && balance != nil && balance.Int64() == 10
	}, rpcReadyTimeout, 200*time.Millisecond, "the linked wallet must recognize the confirmed splice-out receipt")
	points, err := a.GetUtxosWithAssetForJS(active, "10", issue.AssetName.String())
	require.NoError(t, err)
	require.Len(t, points, 1)
	linkedPoint := points[0]
	point, err := wallet.UtxoToWireOutpoint(linkedPoint)
	require.NoError(t, err)
	require.Equal(t, out, point.Hash.String())
	rawOut, err := a.GetIndexerRPCClient().GetRawTx(out)
	require.NoError(t, err)
	spliceTx, err := wallet.DecodeMsgTx(rawOut)
	require.NoError(t, err)
	require.Less(t, uint64(point.Index), uint64(len(spliceTx.TxOut)))
	require.Equal(t, primary, spliceTx.TxOut[point.Index].PkScript, "the exact RGB output must pay the linked BTC account")
	rawLock, err := a.GetDB().Read([]byte(wallet.GetLockedUtxoKey(wallet.L1_NETWORK_BITCOIN, linkedPoint)))
	require.NoError(t, err)
	var row wallet.LockedUtxo
	require.NoError(t, wallet.DecodeFromBytes(rawLock, &row))
	require.Positive(t, spliceTx.TxOut[point.Index].Value)
	require.Equal(t, spliceTx.TxOut[point.Index].Value, row.Value, "first stored splice lock must carry the exact BTC face value")

	checkSpliceReceiptFork(t, a, issue.AssetName, linkedPoint, out, miner)
	reopen()
	require.Equal(t, active, a.GetWallet().GetAddress())
	requireE2EAccountWrite(t, a)
	require.Eventually(t, func() bool {
		amount, _, err := a.GetAssetAmountForJS(active, issue.AssetName.String())
		return err == nil && amount != nil && amount.Int64() == 10
	}, rpcReadyTimeout, 200*time.Millisecond, "the exact confirmed receipt must be usable after reopening the linked wallet")
	again, err := peerRecipient.CreateRGB11Invoice(wallet.RGB11InvoiceRequest{Mode: "witness", TransportMode: "out-of-band",
		ContractID: issue.ContractID, AmountRaw: "10", WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix()})
	require.NoError(t, err)
	reSpend, err := a.PrepareRGB11Transfer(ctx, wallet.RGB11SendRequest{Invoice: again.Invoice, FeeRate: 2, MinConfirmations: 1})
	require.NoError(t, err)
	require.Contains(t, reSpend.State.InputOutPoints, linkedPoint, "verify the exact splice carrier rather than a replacement")
	reSpent, err := a.BroadcastRGB11OutOfBand([]string{reSpend.State.TransferID})
	require.NoError(t, err)
	confirmRGB11RegtestL1Tx(t, a, reSpent, miner, mine)
	_, err = peerRecipient.AcceptRGB11Consignment(ctx, again.RequestID, []byte(reSpend.RecipientConsignment))
	require.NoError(t, err)
	require.Equal(t, uint64(10), rgb11RegtestBalance(t, peerRecipient, issue.AssetName))
}

// Disconnect only the just-confirmed splice in the runner's private Regtest.
// Let the wallet observe the competing branch before mining the receipt again.
func checkSpliceReceiptFork(t *testing.T, a *wallet.Manager, asset indexercommon.AssetName, point, txid, miner string) {
	t.Helper()
	endpoint, err := urlForRGB11RegtestIndexer("http://" + a.GetIndexerClient().Host() + "/btc/regtest")
	require.NoError(t, err)
	core := proxyForkRequireOwned(t, endpoint)
	index := wallet.NewIndexerClient(endpoint.Scheme, endpoint.Host, "btc/regtest",
		&wallet.NetClient{Client: &http.Client{Timeout: 10 * time.Second}})
	core.awaitTip(t, index)
	old := core.confirmedTx(t, txid)
	h := core.height(t)
	require.Greater(t, h, int64(1))
	require.Equal(t, 1, old.Confirmations)
	require.Equal(t, old.BlockHash, core.hash(t, h))
	parent := core.hash(t, h-1)
	proxyForkAwaitAnchor(t, a, h, old.BlockHash)
	require.Equal(t, h, core.height(t))
	require.Equal(t, old.BlockHash, core.hash(t, h))
	core.rpc(t, "invalidateblock", old.BlockHash)
	require.Equal(t, h-1, core.height(t))
	require.Equal(t, parent, core.hash(t, h-1))
	sibling := core.mineBlock(t, "raw(51)", nil)
	require.NotEqual(t, old.BlockHash, sibling)
	tip := core.mineBlock(t, miner, nil)
	core.awaitTip(t, index)
	requireLuckyIndexedBTCHash(t, a, int(h-1), parent)
	requireLuckyIndexedBTCHash(t, a, int(h), sibling)
	t.Logf("splice fork depth=1 ancestor=%s old=%s replacement=%s tip=%s", parent, old.BlockHash, sibling, tip)
	var pool []string
	require.NoError(t, json.Unmarshal(core.rpc(t, "getrawmempool"), &pool))
	require.Contains(t, pool, txid)
	status, err := index.GetBitcoinTxStatus(txid)
	require.NoError(t, err)
	require.True(t, status != nil && status.InMempool && !status.Confirmed)
	// The fork stays open while the receipt is only in the mempool.
	// Observe the downgraded proof before asking the miner to confirm it.
	store := proxyColdStore(t, a)
	require.Eventually(t, func() bool {
		proof, err := store.LoadProof(point, asset)
		return err == nil && proof != nil && proof.Status == "valid" && proof.Confirmations == 0
	}, rpcReadyTimeout, 200*time.Millisecond, "the original receipt must lose its confirmation")
	address := a.GetWallet().GetAddress()
	view, err := a.GetL1AssetDisplay(address, true)
	require.NoError(t, err)
	require.NotNil(t, view)
	require.Equal(t, "known", view.LocalStatus)
	found := false
	for _, row := range view.Assets {
		if row.AssetName == asset {
			require.Equal(t, "0", row.AvailableAmount)
			require.Equal(t, "10", row.LockedAmount)
			found = true
		}
	}
	require.True(t, found && a.IsLocked(address, point), "the mempool receipt must remain visible and protected")

	core.mine(t, index, miner, 1)
	again := core.confirmedTx(t, txid)
	require.Equal(t, core.hash(t, h+2), again.BlockHash)
	require.Equal(t, old.WitnessHash, again.WitnessHash)
	require.True(t, old.Hex == again.Hex, "the original signed splice must be mined intact")
	proxyForkAssertCarrier(t, core, index, again, txid, point)
	anchor, _ := proxyForkAwaitAnchor(t, a, h+2, again.BlockHash)
	require.Contains(t, anchor.Blocks, wallet.RGB11L1ChainPoint{Height: h, Hash: sibling})
	require.Contains(t, anchor.Blocks, wallet.RGB11L1ChainPoint{Height: h + 1, Hash: tip})
	require.Eventually(t, func() bool {
		points, err := a.GetUtxosWithAssetForJS(address, "10", asset.String())
		return err == nil && len(points) == 1 && points[0] == point
	}, rpcReadyTimeout, 200*time.Millisecond, "only the re-mined receipt may become spendable")
}
