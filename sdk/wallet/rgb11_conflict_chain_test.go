package wallet

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/gin-gonic/gin"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/indexer/rpcserver/bitcoind"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/sat20-labs/indexer/share/bitcoin_rpc"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/stretchr/testify/require"
)

// The Bitcoin evidence router has no address index. Limit plain coin discovery
// to this wallet's funding transactions and check each against Core at read time.
type conflictCoins struct {
	*IndexerClient
	t      *testing.T
	call   func(...string) string
	miner  string
	funded []string
}

func (c *conflictCoins) GetTxOutput(point string) (*TxOutput, error) {
	op, err := wire.NewOutPointFromString(point)
	if err != nil {
		return nil, err
	}
	u, err := (&indexerBitcoinEvidenceProvider{client: c}).GetUTXO(point)
	if err != nil || u == nil {
		return nil, err
	}
	out := indexer.NewTxOutput(u.Value)
	out.OutPointStr, out.OutValue.PkScript = point, u.PkScript
	if u.Confirmations > 0 {
		status, err := c.GetBitcoinTxStatus(op.Hash.String())
		if err != nil {
			return nil, err
		}
		// Each payment is the sole non-coinbase transaction in its block.
		out.UtxoId = indexer.ToUtxoId(int(status.BlockHeight), 1, int(op.Index))
	}
	return out, nil
}

func (c *conflictCoins) GetUtxoListWithTicker(address string, ticker *indexer.AssetName) []*indexerwire.TxOutputInfo {
	script, err := GetPkScriptFromAddress(address)
	if err != nil || ticker == nil || *ticker != indexer.ASSET_PLAIN_SAT {
		return nil
	}
	var coins []*indexerwire.TxOutputInfo
	for _, point := range c.funded {
		out, err := c.GetTxOutput(point)
		if err != nil {
			c.t.Errorf("read funding output %s: %v", point, err)
			return nil
		}
		if out != nil && bytes.Equal(out.OutValue.PkScript, script) {
			coins = append(coins, &indexerwire.TxOutputInfo{OutPoint: point, Value: out.Value(), PkScript: script})
		}
	}
	return coins
}

func newConflictCore(t *testing.T) *conflictCoins {
	t.Helper()
	previousChain, previousNetwork, previousRPC := _chain, indexer.CHAIN, bitcoin_rpc.ShareBitconRpc
	t.Cleanup(func() {
		_chain, indexer.CHAIN, bitcoin_rpc.ShareBitconRpc = previousChain, previousNetwork, previousRPC
	})
	_chain, indexer.CHAIN = "regtest", "regtest"
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())
	dir := t.TempDir()
	args := []string{"-regtest", "-datadir=" + dir, fmt.Sprintf("-rpcport=%d", port)}
	core := exec.Command("bitcoind", append(args, "-server=1", "-listen=0", "-connect=0", "-dnsseed=0",
		"-rpcbind=127.0.0.1", "-rpcallowip=127.0.0.1", "-txindex=1", "-fallbackfee=0.0002", "-unsafesqlitesync=1")...)
	require.NoError(t, core.Start())
	t.Cleanup(func() {
		_ = core.Process.Signal(os.Interrupt)
		if err := core.Wait(); err != nil {
			t.Errorf("private regtest node: %v", err)
		}
	})
	call := func(params ...string) string {
		t.Helper()
		cmd := append(args, "-rpcconnect=127.0.0.1", "-rpcwait", "-rpcwaittimeout=30")
		raw, err := exec.Command("bitcoin-cli", append(cmd, params...)...).Output()
		require.NoError(t, err, "private regtest RPC %s", params[0])
		return strings.TrimSpace(string(raw))
	}
	require.Equal(t, GetChainParam().GenesisHash.String(), call("getblockhash", "0"))
	cookie, err := os.ReadFile(filepath.Join(dir, "regtest", ".cookie"))
	require.NoError(t, err)
	user, password, ok := strings.Cut(strings.TrimSpace(string(cookie)), ":")
	require.True(t, ok)
	require.NoError(t, bitcoin_rpc.InitBitconRpc("127.0.0.1", port, user, password, false))
	router := gin.New()
	bitcoind.NewService(nil, nil).InitRouter(router, "/btc/regtest")
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	client := NewIndexerClient("http", server.Listener.Addr().String(), "btc/regtest", &NetClient{Client: server.Client()})
	call("createwallet", "conflict")
	miner := call("getnewaddress")
	call("generatetoaddress", "1120", miner)
	return &conflictCoins{IndexerClient: client, t: t, call: call, miner: miner}
}

func (rpc *conflictCoins) mine(tx string) string {
	rpc.t.Helper()
	var block struct{ Hash string }
	raw := rpc.call("generateblock", rpc.miner, fmt.Sprintf("[%q]", tx))
	require.NoError(rpc.t, json.Unmarshal([]byte(raw), &block))
	require.Equal(rpc.t, block.Hash, rpc.call("getbestblockhash"))
	return block.Hash
}

func (rpc *conflictCoins) issue(sender, recipient *Manager, remote *rgb11MemoryDKVSHTTP) *RGB11IssueResult {
	t, call := rpc.t, rpc.call
	t.Helper()
	sender.rgbManager.scopeStates.stopReconciliations()
	recipient.rgbManager.scopeStates.stopReconciliations()
	address := sender.wallet.GetAddress()
	script, err := GetPkScriptFromAddress(address)
	require.NoError(t, err)
	// Leave the vintage rewards and the rare coinbase prefix with the miner.
	// Issuance sorts the three plain outputs and selects vout 1 first.
	var block struct{ Tx []string }
	require.NoError(t, json.Unmarshal([]byte(call("getblock", call("getblockhash", "1001"), "1")), &block))
	require.Len(t, block.Tx, 1)
	origin, err := wire.NewOutPointFromString(block.Tx[0] + ":0")
	require.NoError(t, err)
	source, err := sender.rgbManager.evidence.GetUTXO(origin.String())
	require.NoError(t, err)
	require.NotNil(t, source)
	payment := wire.NewMsgTx(2)
	payment.AddTxIn(wire.NewTxIn(origin, nil, nil))
	payment.AddTxOut(wire.NewTxOut(330, source.PkScript))
	payment.AddTxOut(wire.NewTxOut(330, script))
	payment.AddTxOut(wire.NewTxOut(100000, script))
	payment.AddTxOut(wire.NewTxOut(100000, script))
	payment.AddTxOut(wire.NewTxOut(source.Value-2*330-2*100000-1000, source.PkScript))
	unsigned, err := EncodeMsgTx(payment)
	require.NoError(t, err)
	var signed struct {
		Hex      string
		Complete bool
	}
	require.NoError(t, json.Unmarshal([]byte(call("signrawtransactionwithwallet", unsigned)), &signed))
	require.True(t, signed.Complete)
	fundingID := call("sendrawtransaction", signed.Hex)
	rpc.mine(fundingID)
	rpc.funded = []string{fundingID + ":1", fundingID + ":2", fundingID + ":3"}
	issued, err := sender.IssueRGB11Asset(t.Context(), RGB11IssueRequest{
		Schema: "NIA", Ticker: "SEND", Name: "RGB11 public send fixture", Amounts: []uint64{50000},
	})
	require.NoError(t, err)
	require.Equal(t, []string{rpc.funded[0]}, issued.OutPoints)
	installRGB11PublicContractFixture(t, sender, remote, issued.ContractID)
	exported, err := sender.ExportRGB11Contract(issued.ContractID)
	require.NoError(t, err)
	file, err := base64.StdEncoding.DecodeString(exported.ContractConsignmentBase64)
	require.NoError(t, err)
	_, err = recipient.ImportRGB11ContractFile(t.Context(), file)
	require.NoError(t, err)
	return issued
}

func prepareChainSend(t *testing.T, sender, recipient *Manager, contract, amount string) *RGB11PreparedTransfer {
	t.Helper()
	invoice, err := recipient.CreateRGB11Invoice(RGB11InvoiceRequest{
		Mode: "witness", TransportMode: "out-of-band", ContractID: contract,
		AmountRaw: amount, WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
	})
	require.NoError(t, err)
	transfer, err := sender.PrepareRGB11Transfer(t.Context(), RGB11SendRequest{
		Invoice: invoice.Invoice, FeeRate: 2, MinConfirmations: 1,
	})
	require.NoError(t, err)
	id := transfer.State.TransferID
	receipt, err := recipient.PrepareRGB11Consignment(t.Context(), invoice.RequestID, []byte(transfer.RecipientConsignment))
	require.NoError(t, err)
	require.NotNil(t, receipt)
	require.Equal(t, id, receipt.TransferID)
	return transfer
}

type rgb11ChainConflict struct {
	*rgb11ConflictFixture
	cold  *Manager
	reorg func() (*RGB11RefreshResult, error)
}

func newRGB11ChainConflict(t *testing.T, restore bool) *rgb11ChainConflict {
	t.Helper()
	rpc := newConflictCore(t)
	evidence := &indexerBitcoinEvidenceProvider{client: rpc, genesis: GetChainParam().GenesisHash.String()}
	remote := newRGB11MemoryDKVSHTTP()
	node := newRGB11MessageNodeClient(remote)
	sender := newRGB11ActivatedFlowAccount(t, coreE2ESenderMnemonic, remote, node, evidence, rpc)
	recipient := newRGB11ActivatedFlowAccount(t, coreE2EReceiverMnemonic, remote, node, evidence, rpc)
	f := &rgb11ChainConflict{rgb11ConflictFixture: &rgb11ConflictFixture{
		sender: sender, originals: make(map[string]*rgb11wallet.BitcoinUTXO),
	}}
	if restore {
		f.cold = newRGBColdDevice(t, sender, remote, evidence, rpc, coreE2ESenderMnemonic, "password")
	}
	issued := rpc.issue(sender, recipient, remote)
	f.carrier, f.asset = issued.OutPoints[0], issued.AssetName
	fee, spare := rpc.funded[1], rpc.funded[2]
	script, err := GetPkScriptFromAddress(sender.wallet.GetAddress())
	require.NoError(t, err)
	transfer := prepareChainSend(t, sender, recipient, issued.ContractID, "1")
	id := transfer.State.TransferID
	f.pending, err = sender.rgbManager.projectionStore.LoadPendingTransfer(id)
	require.NoError(t, err)
	inputs := slices.Clone(f.pending.State.InputOutPoints)
	if slices.Contains(inputs, spare) {
		fee, spare = spare, fee
	}
	require.ElementsMatch(t, []string{f.carrier, fee}, inputs)
	for _, point := range inputs {
		coin, err := evidence.GetUTXO(point)
		require.NoError(t, err)
		require.NotNil(t, coin)
		f.originals[point] = coin
	}
	selfSpend := func(points []string) *wire.MsgTx {
		t.Helper()
		tx := wire.NewMsgTx(2)
		prev := txscript.NewMultiPrevOutFetcher(nil)
		var total int64
		for _, point := range points {
			op, err := wire.NewOutPointFromString(point)
			require.NoError(t, err)
			out, err := sender.GetBitcoinPrevOutput(point)
			require.NoError(t, err)
			prev.AddPrevOut(*op, out)
			tx.AddTxIn(wire.NewTxIn(op, nil, nil))
			total += out.Value
		}
		tx.AddTxOut(wire.NewTxOut(total-1000, script))
		signed, err := SignTxWithWallet(sender.wallet, tx, prev)
		require.NoError(t, err)
		return signed
	}
	var other *wire.MsgTx
	if restore {
		// Spending only the spare on the replacement branch evicts the
		// disconnected rival while leaving both original inputs spendable.
		inputs = append(inputs, spare)
		other = selfSpend([]string{spare})
	}
	f.rival = selfSpend(inputs)
	txid, err := sender.BroadcastRGB11OutOfBand([]string{id})
	require.NoError(t, err)
	require.Equal(t, transfer.TxID, txid)
	f.pending = f.journal(t)
	require.Equal(t, "accepted-out-of-band", f.pending.State.AckStatus)
	raw, err := evidence.GetRawTx(txid)
	require.NoError(t, err)
	require.True(t, bytes.Equal(f.pending.SignedTx, raw))
	status, err := evidence.GetTxStatus(txid)
	require.NoError(t, err)
	require.True(t, status.InMempool)
	if !restore {
		// Exercise a send whose change was already observed in the mempool.
		_, err = sender.RefreshRGB11State(t.Context())
		require.NoError(t, err)
		f.pending = f.journal(t)
		require.Equal(t, "pending", f.pending.State.Status)
	}
	f.before = f.snapshot(t)

	tip := func() RGB11L1ChainPoint {
		t.Helper()
		current, err := evidence.GetTip()
		require.NoError(t, err)
		return RGB11L1ChainPoint{Height: current.Height, Hash: current.BlockHash}
	}
	ancestor := tip()
	var rival bytes.Buffer
	require.NoError(t, f.rival.Serialize(&rival))
	old := rpc.mine(hex.EncodeToString(rival.Bytes()))
	checkpoint, err := buildRGB11L1MonitorCheckpoint(tip(), evidence.blockHashAt)
	require.NoError(t, err)
	require.Equal(t, RGB11L1ChainPoint{Height: ancestor.Height + 1, Hash: old}, checkpoint.Tip)
	for point := range f.originals {
		spend, err := evidence.GetOutspend(point)
		require.NoError(t, err)
		require.True(t, spend.Spent)
		require.Empty(t, spend.SpendingTx)
		mined, ok := verifyRGB11ExpectedSpend(evidence, point, f.rival.TxID())
		require.True(t, ok)
		require.Equal(t, old, mined.BlockHash)
	}
	result, err := sender.RefreshRGB11State(t.Context())
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Zero(t, result.Conflicted)
	require.Equal(t, 1, result.Unresolved)
	state := f.journal(t).State
	require.Equal(t, f.pending.State.Status, state.Status)
	require.Equal(t, f.pending.State.AckStatus, state.AckStatus)
	f.assertProtected(t)
	f.assertImmutable(t)
	amount, err := sender.GetRGB11AssetBalance(&f.asset)
	require.NoError(t, err)
	require.Zero(t, amount.Sign())
	m := sender.rgbManager
	require.NoError(t, m.saveRGB11L1MonitorCheckpoint(checkpoint))
	m.scopeStates.resumeReconciliations()
	t.Cleanup(m.scopeStates.stopReconciliations)
	require.NoError(t, sender.observeRGBScope(t.Context(), m, &bitcoinMonitorTip{point: tip(), hashAt: evidence.blockHashAt}, nil))
	f.assertProtected(t)
	t.Logf("confirmed rival=%s height=%d hash=%s", f.rival.TxID(), checkpoint.Tip.Height, old)

	f.reorg = func() (*RGB11RefreshResult, error) {
		t.Helper()
		require.Equal(t, old, rpc.call("getbestblockhash"))
		rpc.call("invalidateblock", old)
		require.Equal(t, ancestor, tip())
		next, witness, depth := txid, f.pending.SignedTx, 6
		if restore {
			var buf bytes.Buffer
			require.NoError(t, other.Serialize(&buf))
			next, witness, depth = other.TxID(), buf.Bytes(), 2
		} else {
			// The rival is now only in the mempool. An empty replacement
			// block must not stall the client or release the original inputs.
			rpc.call("generateblock", rpc.miner, "[]")
			rpc.call("getmempoolentry", f.rival.TxID())
			require.NoError(t, sender.observeRGBScope(t.Context(), m, &bitcoinMonitorTip{point: tip(), hashAt: evidence.blockHashAt}, nil))
			require.NoError(t, m.requireRGB11CurrentL1Branch())
			f.assertProtected(t)
			require.Equal(t, f.pending.State.AckStatus, f.journal(t).State.AckStatus)
		}
		replacement := rpc.mine(hex.EncodeToString(witness))
		rpc.call("generatetoaddress", fmt.Sprint(depth-1), rpc.miner)
		status, err := evidence.GetTxStatus(next)
		require.NoError(t, err)
		require.True(t, status.Confirmed && status.BlockHash == replacement && status.Confirmations == int64(depth))
		confirmed, err := evidence.GetRawTx(next)
		require.NoError(t, err)
		require.True(t, bytes.Equal(confirmed, witness))
		if restore {
			for point, original := range f.originals {
				coin, err := evidence.GetUTXO(point)
				require.NoError(t, err)
				require.NotNil(t, coin)
				require.Equal(t, original.Value, coin.Value)
				require.Equal(t, original.PkScript, coin.PkScript)
			}
		}
		event := observedRGBChange(t, checkpoint, tip(), evidence.blockHashAt)
		hash, err := evidence.blockHashAt(ancestor.Height)
		require.NoError(t, err)
		require.Equal(t, ancestor.Hash, hash)
		event.CommonAncestor = &ancestor
		t.Logf("reorg ancestor=%s replacement=%s confirmations=%d", ancestor.Hash, replacement, depth)
		if restore {
			// A foreground observation can restore the inputs first. It must
			// never broadcast, or consume the wallet's opportunity to retry.
			_, err = sender.RefreshRGB11State(t.Context())
			require.NoError(t, err)
			absent, err := evidence.spliceTxAbsent(txid)
			require.NoError(t, err)
			require.True(t, absent)
			f.assertProtected(t)
			require.NoError(t, sender.observeRGBScope(t.Context(), m, &bitcoinMonitorTip{point: tip(), hashAt: evidence.blockHashAt}, nil))
			saved, err := m.loadRGB11L1MonitorCheckpoint()
			require.NoError(t, err)
			require.Equal(t, tip(), saved.Tip)
			require.NoError(t, m.requireRGB11CurrentL1Branch())
			status, err := evidence.GetTxStatus(txid)
			require.NoError(t, err)
			require.True(t, status.InMempool, "restored inputs should allow replay of the original send")
			raw, err := evidence.GetRawTx(txid)
			require.NoError(t, err)
			require.Equal(t, f.pending.SignedTx, raw)
			require.NoError(t, sender.observeRGBScope(t.Context(), m, &bitcoinMonitorTip{point: tip(), hashAt: evidence.blockHashAt}, nil))
			return nil, nil
		}
		// This controlled client has no background checkpoint monitor.
		// Return the first managed refresh result for the detected fork.
		replay := context.WithValue(t.Context(), rgb11ReplayKey{}, event)
		return sender.RefreshRGB11State(replay)
	}
	return f
}
