//go:build pwa

package e2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	btctx "github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/satoshinet/btcjson"
	"github.com/sat20-labs/satoshinet/btcutil"
	spsbt "github.com/sat20-labs/satoshinet/btcutil/psbt"
	scfg "github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	swire "github.com/sat20-labs/satoshinet/wire"
	"github.com/stretchr/testify/require"
)

const (
	pwaDappFundJourney       = "dapp-sats"
	pwaDappFundValue   int64 = 10_000
	pwaDappAnchorFee   int64 = 1000 // Same dual-sign spend fee as the original H2 fixture.
	pwaDappBTCTestFee  int64 = 1000 // Bounded synthetic one-input/two-output BTC funding.
)

type pwaDappFundPoint struct {
	TxID      string `json:"txid"`
	Vout      uint32 `json:"vout"`
	Sats      int64  `json:"sats"`
	Height    int64  `json:"height"`
	BlockHash string `json:"blockHash"`
	Script    string `json:"script"`
}

// The round owner designates this exact B0 output in a previously sealed
// Bitcoin epoch. This helper never searches the wallet for a substitute.
type pwaDappB0Budget struct {
	RoundID, OwnerID, RunNonce string
	Coin                       pwaDappFundPoint
}

// Source predates this fixture; Deposit, Anchor and Credit are the three
// real fixture transactions. None is the DApp's signing-only transaction.
type pwaDappFunding struct {
	Source  pwaDappFundPoint `json:"source"`
	Deposit pwaDappFundPoint `json:"deposit"`
	Anchor  pwaDappFundPoint `json:"anchor"`
	Credit  pwaDappFundPoint `json:"credit"`
	H1      string           `json:"h1"`
	H2      string           `json:"h2"`
}

func pwaDappFundActor(t *testing.T, req *pwaSharedSmokeReq) map[string]string {
	t.Helper()
	require.NotNil(t, req)
	require.Equal(t, pwaDappFundJourney, req.Journey)
	require.Equal(t, req.Journey, req.Header.StageID)
	require.True(t, pwaSharedValidHash(req.Header.RunNonce))
	return sdkPWARegtestSyntheticIdentity(t, "shared-dapp-sats-payer-"+req.Header.RunNonce)
}

func readPWADappBTCCoin(t *testing.T, b0 *wallet.Manager, txid string, vout uint32,
	value int64, script []byte) (pwaDappFundPoint, *btcwire.MsgTx) {
	t.Helper()
	var core struct {
		TxID          string
		Hex           string
		BlockHash     string
		Confirmations int
	}
	require.NoError(t, json.Unmarshal(pwaSharedActorBTC(t, "getrawtransaction", txid, "true"), &core))
	require.True(t, core.TxID == txid && core.Confirmations > 0 && pwaSharedValidHash(core.BlockHash),
		"Bitcoin Core must return the exact confirmed funding transaction")
	tx, err := wallet.DecodeMsgTx(core.Hex)
	require.True(t, err == nil && tx != nil && tx.TxID() == txid && uint64(vout) < uint64(len(tx.TxOut)))
	require.True(t, tx.TxOut[vout].Value == value && bytes.Equal(tx.TxOut[vout].PkScript, script))
	index := b0.GetIndexerClient()
	txInfo, err := index.GetTxInfo(txid)
	require.True(t, err == nil && txInfo != nil && txInfo.TxID == txid && txInfo.Confirmations > 0 && txInfo.BlockHeight > 0)
	canonical := strings.TrimSpace(string(pwaSharedActorBTC(t, "getblockhash", strconv.FormatInt(txInfo.BlockHeight, 10))))
	indexedHash, err := index.GetBlockHash(int(txInfo.BlockHeight))
	require.True(t, err == nil && indexedHash == canonical && canonical == core.BlockHash)
	raw, err := index.GetRawTx(txid)
	require.True(t, err == nil && raw == core.Hex, "real Bitcoin indexer must attest the same transaction bytes")
	point := txid + ":" + strconv.FormatUint(uint64(vout), 10)
	found, err := index.GetTxOutput(point)
	require.True(t, err == nil && found != nil && found.OutPointStr == point &&
		found.OutValue.Value == value && bytes.Equal(found.OutValue.PkScript, script) && len(found.Assets) == 0,
		"the exact Bitcoin output must carry only plain sats")
	gotValue, gotScript, unspent := bitcoinUnspentAt(t, txid, vout)
	require.True(t, unspent && gotValue == value && bytes.Equal(gotScript, script))
	return pwaDappFundPoint{txid, vout, value, txInfo.BlockHeight, canonical, hex.EncodeToString(script)}, tx
}

func proofPWADappL2Coin(t *testing.T, net *realSatoshiNet, tx *swire.MsgTx,
	h int32, blockHash string) pwaDappFundPoint {
	t.Helper()
	raw, err := wallet.EncodeMsgTx_SatsNet(tx)
	require.NoError(t, err)
	id := tx.TxHash()
	out := tx.TxOut[0]
	require.True(t, h > 0 && pwaSharedValidHash(blockHash) && out.Value > 0 && len(out.Assets) == 0)
	ctx, cancel := context.WithTimeout(t.Context(), rpcReadyTimeout)
	defer cancel()
	for _, node := range []*testHarness{net.Core, net.Bootstrap} {
		block := blockAtHeight(t, node, h)
		require.Equal(t, blockHash, block.BlockHash().String())
		position := -1
		for i, candidate := range block.Transactions {
			if candidate.TxHash() == id {
				require.Equal(t, -1, position)
				position = i
			}
		}
		require.Positive(t, position, "fixture credit is not a coinbase and must be in this canonical block")
		proof, err := node.Client.GetRawTransactionVerbose(&id)
		require.True(t, err == nil && proof != nil && proof.Txid == id.String() && proof.BlockHash == blockHash &&
			proof.Confirmations > 0 && proof.Hex == raw, "both real nodes must return the same confirmed bytes")
		requireSDKPWARegtestTxIndexed(t, node, id.String(), h)
		base, err := node.IndexerURL("regtest")
		require.NoError(t, err)
		point := swire.OutPoint{Hash: id, Index: 0}
		indexed, err := crossExpandIndexedOutput(ctx, base, point.String())
		require.True(t, err == nil && indexed != nil && indexed.ID == indexer.ToUtxoId(int(h), position, 0) &&
			indexed.Value == out.Value && bytes.Equal(indexed.PkScript, out.PkScript) && len(indexed.Assets) == 0)
		u, err := node.Client.GetTxOut(&id, 0, true)
		require.True(t, err == nil && u != nil && u.Confirmations > 0 && !u.Coinbase &&
			u.ScriptPubKey.Hex == hex.EncodeToString(out.PkScript) && len(u.Assets) == 0)
		amount, err := btcutil.NewAmount(u.Value)
		require.True(t, err == nil && int64(amount) == out.Value)
	}
	return pwaDappFundPoint{id.String(), 0, out.Value, int64(h), blockHash, hex.EncodeToString(out.PkScript)}
}

// Prepare the independent signer using one already confirmed B0 plain L1
// output. It deliberately does not replace prepPWADappSatsPSBT (A0 probe)
// or implement signing/browser dispatch. Call only from a future exact DApp
// Prepare stage after the original topology has independently proved prior.
func prepPWADappSatsFunds(t *testing.T, req *pwaSharedSmokeReq, net *realSatoshiNet,
	b0 *wallet.Manager, budget pwaDappB0Budget, mine func(string, int)) pwaDappFunding {
	t.Helper()
	actor := pwaDappFundActor(t, req)
	require.Equal(t, "prepare", req.Header.Mode)
	require.True(t, pwaPOSFromFirst(t), "fund only on the existing owned H1 V2 Regtest")
	require.NotNil(t, req.Baseline)
	require.NotNil(t, req.Prior)
	require.NotNil(t, mine)
	req.verifyPrior(t, pwaSharedNodes(t, req, net))
	requireRGBMarketQuiet(t, net)
	anchors := func() (string, string) {
		t.Helper()
		h1, h2 := blockAtHeight(t, net.Bootstrap, 1).BlockHash(), blockAtHeight(t, net.Bootstrap, 2).BlockHash()
		require.Equal(t, h1, blockAtHeight(t, net.Core, 1).BlockHash())
		require.Equal(t, h2, blockAtHeight(t, net.Core, 2).BlockHash())
		require.Equal(t, req.Baseline.SatsAnchorHash, h1.String())
		return h1.String(), h2.String()
	}
	h1, h2 := anchors()
	original := findAnchorTx(t, blockAtHeight(t, net.Bootstrap, 1))
	a0Credit := findAnchorSpend(t, blockAtHeight(t, net.Bootstrap, 2), original)
	require.Len(t, a0Credit.TxOut, 1)
	originalInvoice, err := wallet.ParseStandardAnchorScript(original.TxIn[0].SignatureScript)
	require.NoError(t, err)
	to, err := wallet.GetPkScriptFromAddress_SatsNet(actor["address"])
	require.True(t, err == nil && hex.EncodeToString(to) == actor["pk_script"] && txscript.IsPayToTaproot(to) &&
		!bytes.Equal(to, a0Credit.TxOut[0].PkScript), "the DApp payer cannot be the original A0")
	require.NotNil(t, b0)
	b0Actor := pwaSharedFixedActor(t, b0, "ordinary-2")
	from, err := wallet.GetPkScriptFromAddress(b0Actor["address"])
	require.True(t, err == nil && hex.EncodeToString(from) == b0Actor["pk_script"] &&
		!bytes.Equal(from, to) && !bytes.Equal(from, a0Credit.TxOut[0].PkScript))

	// The independent round-derived address must not already have spendable
	// outputs. The index returns literal "not found" for a never-seen address.
	ctx, cancel := context.WithTimeout(t.Context(), rpcReadyTimeout)
	defer cancel()
	for _, node := range []*testHarness{net.Core, net.Bootstrap} {
		base, err := node.IndexerURL("regtest")
		require.NoError(t, err)
		var row struct {
			Code *int
			Msg  string
			Data json.RawMessage
		}
		err = crossExpandRead(ctx, base, "/v3/address/utxos/"+url.PathEscape(actor["address"]), &row, true)
		require.True(t, err == nil && row.Code != nil && ((*row.Code == -1 && row.Msg == "not found" &&
			string(row.Data) == "null") || (*row.Code == 0 && row.Msg == "ok" && string(row.Data) == "[]")),
			"the independent DApp address must have no already-indexed outputs")
	}
	attachRGB11RegtestWallet(t, b0, net)
	requireE2EAccountWrite(t, b0)
	const depositValue = pwaDappFundValue + pwaDappAnchorFee
	index := b0.GetIndexerClient()
	lookup, ok := index.(interface {
		GetBitcoinUTXOStatus(string) (*indexerwire.BitcoinUTXOStatus, error)
	})
	require.True(t, ok)
	want := budget.Coin
	if budget.RoundID != req.Header.RoundID || budget.OwnerID != req.Header.OwnerID ||
		budget.RunNonce != req.Header.RunNonce || !pwaSharedValidHash(want.TxID) ||
		!pwaSharedValidHash(want.BlockHash) || want.Height <= 0 || want.Height > int64(req.Prior.BTC.Height) ||
		want.Sats < depositValue+pwaDappBTCTestFee+330 || want.Script != b0Actor["pk_script"] {
		t.Skip("DApp NOT_RUN: no adequate designated B0 budget from this round's prior confirmed chain")
	}
	sourcePoint := want.TxID + ":" + strconv.FormatUint(uint64(want.Vout), 10)
	state, err := lookup.GetBitcoinUTXOStatus(sourcePoint)
	if err != nil || state == nil || !state.Exists || !state.Unspent || state.Confirmations <= 0 ||
		state.Outpoint != sourcePoint || state.Value != want.Sats || state.PkScript != want.Script ||
		state.BlockHash != want.BlockHash || b0.IsLocked(b0Actor["address"], sourcePoint) {
		t.Skip("DApp NOT_RUN: the designated B0 budget is not independently available")
	}
	source, sourceTx := readPWADappBTCCoin(t, b0, want.TxID, want.Vout, want.Sats, from)
	require.Equal(t, want, source, "never replace the designated B0 output")
	coinbase := len(sourceTx.TxIn) == 1 && sourceTx.TxIn[0].PreviousOutPoint.Index == btcwire.MaxPrevOutIndex
	if coinbase && state.Confirmations <= 100 {
		t.Skip("DApp NOT_RUN: the designated B0 Bitcoin coinbase is not mature")
	}
	seeds := readSDKPWARegtestMnemonics(t)
	bKey := keyFromMnemonic(t, seeds["bootstrap"], 0)
	cKey := keyFromMnemonic(t, seeds["core"], 0)
	require.True(t, net.Bootstrap.nodePubKey == hex.EncodeToString(bKey.PubKey().SerializeCompressed()) &&
		net.Core.nodePubKey == hex.EncodeToString(cKey.PubKey().SerializeCompressed()))
	witness, locked, err := wallet.GetP2WSHscript(bKey.PubKey().SerializeCompressed(), cKey.PubKey().SerializeCompressed())
	require.NoError(t, err)
	require.True(t, bytes.Equal(witness, originalInvoice.WitnessScript) && bytes.Equal(locked, original.TxOut[0].PkScript))
	bind, err := b0.AnchorOutputsActive()
	require.True(t, err == nil && bind)
	ticker := b0.GetTickerInfo(wallet.ParseAssetString(wallet.PLAIN_ASSET.String()))
	require.NotNil(t, ticker)
	require.Equal(t, int32(1), scfg.RegressionNetParams.POSV2Height)

	// A persistent exclusive claim prevents a partially completed Prepare
	// from silently paying again. Only the outer owned round removes it.
	pwaSharedPath(t, req.Runtime, 0700, true)
	dir := filepath.Join(req.Runtime, "shared-dapp-funding")
	require.NoError(t, os.Mkdir(dir, 0700), "the original round may fund the independent DApp payer only once")
	pwaSharedPath(t, dir, 0700, true)
	startHash, startHeight, err := net.Bootstrap.Client.GetBestBlock()
	require.NoError(t, err)
	require.NotNil(t, startHash)

	// 1: Ordinary B0 BTC transfer with exact original input and B0 change.
	output := indexer.NewTxOutput(source.Sats)
	output.OutPointStr = source.TxID + ":" + strconv.FormatUint(uint64(source.Vout), 10)
	output.OutValue.PkScript = from
	require.False(t, b0.IsLocked(b0Actor["address"], output.OutPointStr))
	deposit := btcwire.NewMsgTx(2)
	deposit.AddTxIn(btcwire.NewTxIn(output.OutPoint(), nil, nil))
	deposit.AddTxOut(btcwire.NewTxOut(depositValue, locked))
	deposit.AddTxOut(btcwire.NewTxOut(source.Sats-depositValue-pwaDappBTCTestFee, from))
	deposit, err = b0.SignTx(deposit, btctx.NewCannedPrevOutputFetcher(from, source.Sats))
	require.NoError(t, err)
	id, err := b0.BroadcastTx(deposit)
	require.True(t, err == nil && id == deposit.TxID(), "the original Bitcoin service must accept the exact fixture transfer")
	confirmSDKPWARegtestL1SDKTransaction(t, b0, id, mine)
	l1, confirmed := readPWADappBTCCoin(t, b0, id, 0, depositValue, locked)
	require.True(t, len(confirmed.TxIn) == 1 && confirmed.TxIn[0].PreviousOutPoint == *output.OutPoint())
	point := id + ":0"
	require.NotEqual(t, originalInvoice.Utxo, point)
	requireRGBMarketQuiet(t, net)
	tip, h, err := net.Bootstrap.Client.GetBestBlock()
	require.True(t, err == nil && tip != nil && h == startHeight && *tip == *startHash,
		"no pre-existing or automatic SatoshiNet Anchor may race fixture submission")
	lock := indexer.NewTxOutput(depositValue)
	lock.OutPointStr, lock.OutValue.PkScript = point, locked

	confirmL2 := func(tx *swire.MsgTx) pwaDappFundPoint {
		t.Helper()
		before, height, err := net.Bootstrap.Client.GetBestBlock()
		require.NoError(t, err)
		require.NotNil(t, before)
		parent := blockAtHeight(t, net.Bootstrap, height)
		require.Equal(t, *before, parent.BlockHash())
		sent := time.Now()
		hash, err := net.Bootstrap.Client.SendRawTransaction(tx, true)
		require.True(t, err == nil && hash != nil && *hash == tx.TxHash(), "the original SatoshiNet service must accept the exact fixture transaction")
		block, at, _, _ := waitForScheduledSatsNetTx(t, net, tx.TxID(), sent, height, before, parent.Header.Timestamp)
		return proofPWADappL2Coin(t, net, tx, at, block)
	}
	// 2: Normal output-bound V2 Anchor on the confirmed new BTC outpoint.
	anchor, err := wallet.CreateAnchorTx(lock, &wallet.PLAIN_ASSET, ticker, witness, nil, nil, bind)
	require.NoError(t, err)
	bootstrap := wallet.NewInternalWalletWithMnemonic(seeds["bootstrap"], "", wallet.GetChainParam())
	require.NotNil(t, bootstrap)
	require.Equal(t, bKey.PubKey().SerializeCompressed(), bootstrap.GetPaymentPubKey().SerializeCompressed())
	_, err = b0.SignAnchorTx(anchor, bootstrap.SignMessage)
	require.NoError(t, err)
	require.NoError(t, sindexer.CheckAnchorTxEncoding(anchor))
	data, err := wallet.ParseStandardAnchorScript(anchor.TxIn[0].SignatureScript)
	require.True(t, err == nil && data.Utxo == point && data.Value == depositValue && len(data.Assets) == 0)
	anchored := confirmL2(anchor)
	// 3: Spend only this new Anchor:0 using the original two operator
	// signatures and existing H2 helper; A0 and original H1/H2 aren't spent.
	credit := buildRealAnchorSpend(t, anchor, witness, to, bKey, cKey)
	require.Len(t, credit.TxOut, 1)
	require.True(t, credit.TxOut[0].Value == pwaDappFundValue && bytes.Equal(credit.TxOut[0].PkScript, to))
	funded := confirmL2(credit)
	require.Greater(t, funded.Height, anchored.Height)
	stillLocked, _ := readPWADappBTCCoin(t, b0, l1.TxID, l1.Vout, l1.Sats, locked)
	require.Equal(t, l1, stillLocked, "L2 credit must leave the original 11,000-sat Bitcoin P2WSH unspent")
	for _, node := range []*testHarness{net.Core, net.Bootstrap} {
		ascend, err := sdkPWARegtestL2Indexer(t, node).GetAscendData(point)
		require.True(t, err == nil && ascend != nil && ascend.FundingUtxo == point &&
			ascend.AnchorTxId == anchored.TxID && int64(ascend.Height) == anchored.Height && ascend.Value == depositValue)
		old, err := sdkPWARegtestL2Indexer(t, node).GetAscendData(originalInvoice.Utxo)
		require.True(t, err == nil && old != nil && old.AnchorTxId == original.TxID() && old.Height == 1)
	}
	afterH1, afterH2 := anchors()
	require.Equal(t, h1, afterH1)
	require.Equal(t, h2, afterH2)
	for _, prior := range []pwaDappFundPoint{source, l1} {
		observed := strings.TrimSpace(string(pwaSharedActorBTC(t, "getblockhash", strconv.FormatInt(prior.Height, 10))))
		require.Equal(t, prior.BlockHash, observed, "original Bitcoin fixture blocks must remain canonical")
	}
	requireRGBMarketQuiet(t, net)
	return pwaDappFunding{source, l1, anchored, funded, h1, h2}
}

// Prepare the existing real browser authorization leaf for the independent
// DApp signer. Nothing here signs or broadcasts its ordinary PSBT. The
// caller uses the actual PWA leaf and calls the returned observer only after
// a clean browser exit; pass the reopened original SDK actor, not A0.
func prepPWADappFundedPSBT(t *testing.T, req *pwaSharedSmokeReq, net *realSatoshiNet,
	payer, b0 *wallet.Manager, funds pwaDappFunding) (pwaDappSatsPSBT, func(*wallet.Manager) json.RawMessage) {
	t.Helper()
	actor := pwaDappFundActor(t, req)
	require.Equal(t, "case", req.Header.Mode)
	require.True(t, pwaPOSFromFirst(t))
	require.NotNil(t, req.Baseline)
	require.NotNil(t, req.Prior)
	req.verifyPrior(t, pwaSharedNodes(t, req, net))
	coin := funds.Credit
	if coin.Vout != 0 || coin.Sats != pwaDappFundValue || coin.Script != actor["pk_script"] ||
		!pwaSharedValidHash(coin.TxID) || !pwaSharedValidHash(coin.BlockHash) ||
		!pwaSharedValidHash(funds.Anchor.TxID) || !pwaSharedValidHash(funds.Anchor.BlockHash) ||
		!pwaSharedValidHash(funds.Deposit.TxID) || !pwaSharedValidHash(funds.Deposit.BlockHash) ||
		funds.Anchor.Vout != 0 || funds.Anchor.Height <= 2 || coin.Height <= funds.Anchor.Height ||
		coin.Height > int64(req.Prior.Sats.Height) || funds.H1 != req.Baseline.SatsAnchorHash ||
		!pwaSharedValidHash(funds.H2) || funds.Deposit.Vout != 0 || funds.Deposit.Height <= 0 ||
		funds.Deposit.Height > int64(req.Prior.BTC.Height) || funds.Deposit.Sats != pwaDappFundValue+pwaDappAnchorFee ||
		funds.Anchor.Sats != funds.Deposit.Sats || funds.Anchor.Script != funds.Deposit.Script {
		t.Skip("DApp NOT_RUN: no exact independently prepared same-round credit")
	}
	require.NotNil(t, b0)
	peer := pwaSharedFixedActor(t, b0, "ordinary-2")
	from, err := hex.DecodeString(actor["pk_script"])
	require.True(t, err == nil && txscript.IsPayToTaproot(from))
	to, err := hex.DecodeString(peer["pk_script"])
	require.True(t, err == nil && txscript.IsPayToTaproot(to) && !bytes.Equal(from, to))
	locked, err := hex.DecodeString(funds.Deposit.Script)
	require.True(t, err == nil && txscript.IsPayToWitnessScriptHash(locked))
	pwaSharedPath(t, filepath.Join(req.Runtime, "shared-dapp-funding"), 0700, true)
	actorStore := filepath.Join(req.Runtime, "shared-smoke-actors", pwaDappFundJourney, "payer")
	require.NotNil(t, payer)
	require.NotNil(t, payer.GetWallet())
	require.True(t, payer.GetWallet().GetAddress() == actor["address"] && payer.GetCurrentAccountId() == 0,
		"only the exact independent synthetic signer can enter this browser case")

	creditID, err := chainhash.NewHashFromStr(coin.TxID)
	require.NoError(t, err)
	anchorID, err := chainhash.NewHashFromStr(funds.Anchor.TxID)
	require.NoError(t, err)
	point := swire.OutPoint{Hash: *creditID, Index: coin.Vout}
	for _, node := range []*testHarness{net.Core, net.Bootstrap} {
		out, err := node.Client.GetTxOut(creditID, coin.Vout, true)
		if err != nil || out == nil || out.Confirmations <= 0 || out.Coinbase || out.ScriptPubKey.Hex != coin.Script ||
			len(out.Assets) != 0 || payer.IsLocked_SatsNet(actor["address"], point.String()) {
			t.Skip("DApp NOT_RUN: the exact independent credit is unavailable or reserved")
		}
	}
	plain := wallet.ParseAssetString(wallet.PLAIN_ASSET.String())
	require.NotNil(t, plain)
	if balance := payer.GetAssetBalance_SatsNet(actor["address"], plain); balance == nil || balance.Int64() != coin.Sats {
		t.Skip("DApp NOT_RUN: the exact independent plain balance is no longer present")
	}
	confirmed, err := net.Bootstrap.Client.GetRawTransaction(creditID)
	require.NoError(t, err)
	require.NotNil(t, confirmed)
	parent := confirmed.MsgTx()
	require.True(t, parent.TxHash() == *creditID && len(parent.TxIn) == 1 && len(parent.TxOut) == 1 &&
		parent.TxIn[0].PreviousOutPoint == (swire.OutPoint{Hash: *anchorID, Index: 0}))
	require.True(t, parent.TxOut[0].Value == coin.Sats && bytes.Equal(parent.TxOut[0].PkScript, from) &&
		len(parent.TxOut[0].Assets) == 0)
	const send int64 = 2000
	change := coin.Sats - send - wallet.DEFAULT_FEE_SATSNET
	require.True(t, wallet.DEFAULT_FEE_SATSNET == 10 && change > 0)
	tx := swire.NewMsgTx(swire.TxVersion)
	tx.AddTxIn(swire.NewTxIn(&point, nil, nil))
	tx.AddTxOut(swire.NewTxOut(send, nil, to))
	tx.AddTxOut(swire.NewTxOut(change, nil, from))
	packet, err := spsbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)
	packet.Inputs[0].NonWitnessUtxo = parent.Copy()
	packet.Inputs[0].WitnessUtxo = packet.Inputs[0].NonWitnessUtxo.TxOut[0]
	var buf bytes.Buffer
	require.NoError(t, packet.Serialize(&buf))
	require.LessOrEqual(t, buf.Len(), 32768)
	encoded := hex.EncodeToString(buf.Bytes())
	_, err = posPWAInspectPSBT(encoded, false)
	require.NoError(t, err)
	_, err = posPWAInspectPSBT(encoded, true)
	require.Error(t, err, "no signature may precede real browser approval")
	txid := tx.TxHash()
	peerIndex, err := net.Bootstrap.IndexerURL("regtest")
	require.NoError(t, err)

	var prepared pwaSharedActorRef
	decoder := json.NewDecoder(bytes.NewReader(req.Actor))
	decoder.DisallowUnknownFields()
	require.True(t, decoder.Decode(&prepared) == nil && decoder.Decode(new(json.RawMessage)) == io.EOF,
		"the original shared request must bind the exact scoped actor proof")
	type sample struct {
		btc        crossExpandTip
		satsHash   chainhash.Hash
		satsHeight int32
		native     pwaSharedActorRef
	}
	observe := func(m *wallet.Manager) (sample, json.RawMessage) {
		t.Helper()
		requireRGBMarketQuiet(t, net)
		ctx, cancel := context.WithTimeout(t.Context(), rpcReadyTimeout)
		defer cancel()
		btc, err := crossExpandCoreTip(ctx)
		require.NoError(t, err)
		sats, h, err := net.Core.Client.GetBestBlock()
		require.NoError(t, err)
		require.NotNil(t, sats)
		require.Equal(t, coin, proofPWADappL2Coin(t, net, parent, int32(coin.Height), coin.BlockHash))
		deposit, _ := readPWADappBTCCoin(t, m, funds.Deposit.TxID, 0, funds.Deposit.Sats, locked)
		require.Equal(t, funds.Deposit, deposit)
		for _, node := range []*testHarness{net.Core, net.Bootstrap} {
			require.Equal(t, funds.H1, blockAtHeight(t, node, 1).BlockHash().String())
			require.Equal(t, funds.H2, blockAtHeight(t, node, 2).BlockHash().String())
			confirmedAnchor := blockAtHeight(t, node, int32(funds.Anchor.Height))
			require.Equal(t, funds.Anchor.BlockHash, confirmedAnchor.BlockHash().String())
			var found bool
			for _, tx := range confirmedAnchor.Transactions {
				if tx.TxHash() == *anchorID {
					require.Len(t, tx.TxIn, 1)
					require.NotEmpty(t, tx.TxOut)
					data, err := wallet.ParseStandardAnchorScript(tx.TxIn[0].SignatureScript)
					require.True(t, err == nil && data != nil && data.Utxo == funds.Deposit.TxID+":0" &&
						data.Value == funds.Deposit.Sats && len(data.Assets) == 0 &&
						tx.TxOut[0].Value == data.Value && bytes.Equal(tx.TxOut[0].PkScript, locked))
					found = true
				}
			}
			require.True(t, found, "the exact prepared Anchor must link the retained Bitcoin deposit to this credit")
			hash, height, err := node.Client.GetBestBlock()
			require.True(t, err == nil && hash != nil && *hash == *sats && height == h)
			seen, err := node.Client.GetRawTransactionVerbose(&txid)
			var absent *btcjson.RPCError
			require.True(t, seen == nil && errors.As(err, &absent) && absent.Code == btcjson.ErrRPCNoTxInfo &&
				absent.Message == "No information available about transaction "+txid.String(),
				"the DApp signing candidate must remain absent from both nodes")
		}
		p := pwaSharedActorProofOf(req)
		w := pwaSharedWalletProof(t, m, actorStore, actor)
		locks, err := m.GetLockedUtxoList_SatsNet(actor["address"])
		require.True(t, err == nil && len(locks) == 0, "signing may not alter the actor's native lock view")
		balance := m.GetAssetBalance_SatsNet(actor["address"], plain)
		require.True(t, balance != nil && balance.Int64() == coin.Sats, "the independent signer must retain its exact current plain balance")
		p.Wallets = append(p.Wallets, w)
		p.OriginalFunding = append(p.OriginalFunding, pwaSharedActorFund{"sats", coin.TxID, 0, coin.Sats, coin.BlockHash, w.IdentityHash})
		ref := pwaSharedActorSummary(t, p)
		require.Equal(t, prepared, ref, "the signer, reopened native catalog and original funding must match")
		return sample{btc, *sats, h, ref}, pwaSharedActorJSON(t, p)
	}
	before, _ := observe(payer)
	return pwaDappSatsPSBT{encoded, txid.String(), peerIndex}, func(reopened *wallet.Manager) json.RawMessage {
		t.Helper()
		require.NotNil(t, reopened)
		require.NotSame(t, payer, reopened, "read back the same durable actor through a newly opened native manager")
		after, proof := observe(reopened)
		require.Equal(t, before, after, "the approved browser signature must leave both chains and native actor state unchanged")
		return proof
	}
}
