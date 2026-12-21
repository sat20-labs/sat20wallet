package wallet

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	dkvs "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	"github.com/stretchr/testify/require"
)

type depositLogNode struct {
	NodeRPCClient
	contract   string
	item       InvokeItem
	status     string
	deposit    RGB11ContractDeposit
	prepareErr error
	queries    atomic.Int64
	probes     atomic.Int64
	acks       atomic.Int64
}

func (n *depositLogNode) GetContractStatusReq(url string) (string, error) {
	n.queries.Add(1)
	if url != n.contract {
		return "", errOperationLogTestFailure{}
	}
	return n.status, nil
}

func (n *depositLogNode) SendActionResultNfty(_ common.Wallet, _ int64, action string, _ int, data string) error {
	switch action {
	case "":
		n.probes.Add(1)
		return nil // Peer availability probe.
	case RGB11DepositPrepareAction:
		n.acks.Add(1)
		if err := json.Unmarshal([]byte(data), &n.deposit); err != nil {
			return err
		}
		return n.prepareErr
	default:
		return errOperationLogTestFailure{}
	}
}

func (n *depositLogNode) GetContractInvokeItemByInUtxoReq(url, point string) (string, error) {
	if url != n.contract {
		return "", errOperationLogTestFailure{}
	}
	if point != n.item.InUtxo {
		return "", indexer.ErrKeyNotFound
	}
	raw, err := json.Marshal(n.item)
	return string(raw), err
}

type depositLogIndexer struct {
	*rgb11FlowIndexer
	txOutputReads atomic.Int64
}

func (p *depositLogIndexer) GetTxOutput(outpoint string) (*TxOutput, error) {
	p.txOutputReads.Add(1)
	return p.rgb11FlowIndexer.GetTxOutput(outpoint)
}

type depositLogEvidence struct {
	*rgb11AcceptedEvidence
	lostResponse bool
	statusReads  atomic.Int64
	inputReads   atomic.Int64
	outputReads  atomic.Int64
	batchWidth   atomic.Int64
	rawReads     atomic.Int64
	submissions  atomic.Int64
}

func (e *depositLogEvidence) GetTxStatus(txid string) (*rgb11wallet.BitcoinTxStatus, error) {
	e.statusReads.Add(1)
	return e.rgb11AcceptedEvidence.GetTxStatus(txid)
}

func (e *depositLogEvidence) GetUTXO(outpoint string) (*rgb11wallet.BitcoinUTXO, error) {
	e.inputReads.Add(1)
	return e.rgb11AcceptedEvidence.GetUTXO(outpoint)
}

func (e *depositLogEvidence) GetUTXOs(outpoints []string) (map[string]*rgb11wallet.BitcoinUTXO, error) {
	e.outputReads.Add(1)
	e.batchWidth.Store(int64(len(outpoints)))
	found := make(map[string]*rgb11wallet.BitcoinUTXO, len(outpoints))
	for _, outpoint := range outpoints {
		if observed, err := e.rgb11AcceptedEvidence.GetUTXO(outpoint); err == nil && observed != nil {
			found[outpoint] = observed
		}
	}
	return found, nil
}

func (e *depositLogEvidence) GetRawTx(txid string) ([]byte, error) {
	e.rawReads.Add(1)
	return e.rgb11AcceptedEvidence.GetRawTx(txid)
}

func (e *depositLogEvidence) Broadcast(raw []byte) (string, error) {
	e.submissions.Add(1)
	txid, err := e.rgb11AcceptedEvidence.Broadcast(raw)
	if err == nil && e.lostResponse {
		return "", context.DeadlineExceeded
	}
	return txid, err
}

func TestContractInvokeOperationLogIsSimpleExplicitAction(t *testing.T) {
	mgr := &Manager{db: newMemoryKVDB()}
	address, err := btcutil.NewAddressWitnessScriptHash(make([]byte, 32), GetChainParam())
	require.NoError(t, err)
	script, err := GetPkScriptFromAddress(address.EncodeAddress())
	require.NoError(t, err)
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{})
	tx.AddTxOut(wire.NewTxOut(0, []byte{0x6a}))
	tx.AddTxOut(wire.NewTxOut(546, script))
	tx.AddTxOut(wire.NewTxOut(700, script))
	raw, err := EncodeMsgTx(tx)
	require.NoError(t, err)
	txID := tx.TxID()
	mgr.l1IndexerClient = &IndexerRPCClientMgr{active: &recoveryRPC{raw: map[string]string{txID: raw}}}
	url := GenerateContractURl(address.EncodeAddress(), "rgb11:f:test", TEMPLATE_CONTRACT_TRANSCEND)
	node := &depositLogNode{contract: url, item: InvokeItem{InUtxo: txID + ":1", OutTxId: "payout"}}
	mgr.serverNode = &Node{client: node}
	logID := mgr.beginContractInvokeOperationLog(
		url,
		`{"Action":"deposit","Param":"{}"}`,
		"Bitcoin",
		"rgb11:f:test",
		"100",
	)
	if logID == "" {
		t.Fatal("contract invoke log was not explicitly created")
	}
	mgr.completeContractInvokeOperationLog(logID, txID)
	result, err := mgr.GetContractLogResult(logID)
	require.NoError(t, err)
	require.Equal(t, ContractLogResult{Status: "ready", TxID: "payout", Chain: "satnet"}, result)

	logs, err := mgr.GetOperationLogs()
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 {
		t.Fatalf("unexpected log count: %d", len(logs))
	}
	log := logs[0]
	if log.Action != "invoke_contract" || log.Status != OperationLogSucceeded {
		t.Fatalf("unexpected contract invoke log: %+v", log)
	}
	if log.Parameters["contract"] != url ||
		log.Parameters["network"] != "Bitcoin" ||
		log.Parameters["asset"] != "rgb11:f:test" ||
		log.Parameters["amount"] != "100" {
		t.Fatalf("contract invoke parameters are incomplete: %+v", log.Parameters)
	}
	if log.Result["txid"] != txID || log.TxID != txID {
		t.Fatalf("contract invoke result is incomplete: %+v", log)
	}
	if len(log.History) != 2 || log.History[1].Message != "Contract invocation submitted" {
		t.Fatalf("unexpected contract invoke history: %+v", log.History)
	}

	t.Run("addliq-multiple-outputs", func(t *testing.T) {
		add := mgr.beginContractActionLog(url, INVOKE_API_ADDLIQUIDITY, "Bitcoin", "ordx:f:test", "200")
		mgr.completeContractInvokeOperationLog(add, txID)
		node.item = InvokeItem{}
		result, err := mgr.GetContractLogResult(add)
		require.NoError(t, err)
		require.Equal(t, ContractLogResult{Status: "pending"}, result)
		node.item = InvokeItem{InUtxo: txID + ":2", OutTxId: "settlement"}
		result, err = mgr.GetContractLogResult(add)
		require.NoError(t, err)
		require.Equal(t, ContractLogResult{Status: "ready", TxID: "settlement", Chain: "satnet"}, result)
	})
	t.Run("satsnet-withdraw", func(t *testing.T) {
		withdraw := mgr.beginContractActionLog(url, INVOKE_API_WITHDRAW, "SatoshiNet", "rgb11:f:test", "100")
		mgr.completeContractInvokeOperationLog(withdraw, txID)
		node.item = InvokeItem{InUtxo: txID + ":0", OutTxId: "btc-payout", ToL1: true}
		result, err := mgr.GetContractLogResult(withdraw)
		require.NoError(t, err)
		require.Equal(t, ContractLogResult{Status: "ready", TxID: "btc-payout", Chain: "btc"}, result)
	})
	t.Run("enable-has-no-result-tx", func(t *testing.T) {
		enable := mgr.beginContractActionLog(url, INVOKE_API_ENABLE, "SatoshiNet", "", "")
		mgr.completeContractInvokeOperationLog(enable, txID)
		mgr.serverNode = nil
		result, err := mgr.GetContractLogResult(enable)
		require.NoError(t, err)
		require.Equal(t, ContractLogResult{Status: "none"}, result)
		record, err := mgr.GetOperationLog(enable)
		require.NoError(t, err)
		require.Equal(t, txID, record.TxID)
	})
}

func TestContractInvokeOperationLogRecordsFailureWithoutReservation(t *testing.T) {
	mgr := &Manager{db: newMemoryKVDB()}
	logID := mgr.beginContractInvokeOperationLog(
		"channel:asset:transcend.tc",
		`{"Action":"withdraw","Param":"{}"}`,
		"SatoshiNet",
		"ordx:f:test",
		"50",
	)
	mgr.failContractInvokeOperationLog(logID, errOperationLogTestFailure{})

	logs, err := mgr.GetOperationLogs()
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 || logs[0].Status != OperationLogFailed {
		t.Fatalf("failed contract invoke log missing: %+v", logs)
	}
	if logs[0].ReservationID != 0 || logs[0].ReservationType != "" {
		t.Fatalf("simple contract invoke unexpectedly acquired reservation relation: %+v", logs[0])
	}
	if logs[0].History[len(logs[0].History)-1].Message != "contract invoke failed" {
		t.Fatalf("failure message missing: %+v", logs[0].History)
	}
}

func TestRGB11LocalOperationsWithRegistryNameConflict(t *testing.T) {
	mgr, _, issued, _, _ := newRGB11GenericSendFixture(t)
	previousChain := indexer.CHAIN
	indexer.CHAIN = "testnet"
	t.Cleanup(func() { indexer.CHAIN = previousChain })

	// A different contract already owns the candidate short name. The
	// imported contract still works through its unambiguous native RGB key.
	id, err := rgb11wallet.RGB11ContractIDHex(issued.ContractID)
	require.NoError(t, err)
	wrongID := "0" + id[1:]
	if wrongID == id {
		wrongID = "1" + id[1:]
	}
	seedRGB11RegistryName(t, mgr, issued.AssetName, "SEND", wrongID)
	_, err = mgr.RGB11ChainAsset(&issued.AssetName, false)
	require.ErrorIs(t, err, dkvs.ErrWriteConflict)
	localBalance, err := mgr.GetRGB11AssetBalance(&issued.AssetName)
	require.NoError(t, err)
	require.Positive(t, localBalance.Sign())
	_, err = mgr.CreateRGBInvoice(context.Background(), RGBInvoiceRequest{
		Asset: issued.AssetName.String(), Amount: "1", ReceiveMode: "witness", Transport: "manual",
	})
	require.NoError(t, err)
	view, err := mgr.GetRGBView()
	require.NoError(t, err)
	require.Len(t, view.Assets, 1)
	require.Empty(t, view.Assets[0].ChainAsset)

}

func setupDepositBridge(t *testing.T, mgr *Manager, chainAsset indexer.AssetName) *depositLogNode {
	t.Helper()
	node := &depositLogNode{NodeRPCClient: mgr.serverNode.client}
	mgr.serverNode.client = node
	bridge := NewTranscendContractRuntime(mgr)
	*bridge.GetAssetName() = chainAsset
	bridge.ChannelAddr = mgr.GetCoreChannelAddr()
	bridge.LocalPubKey = mgr.serverNode.Pubkey.SerializeCompressed()
	var err error
	bridge.RemotePubKey, err = hex.DecodeString(indexer.GetBootstrapPubKey())
	require.NoError(t, err)
	bridge.Status, bridge.EnableBlockL1 = CONTRACT_STATUS_READY, 0
	node.contract = bridge.URL()
	status, err := json.Marshal(bridge)
	require.NoError(t, err)
	node.status = string(status)
	return node
}

func TestRGB11DepositRejected(t *testing.T) {
	mgr, recipient, issued, evidence, rpc := newRGB11GenericSendFixture(t)
	previous := indexer.CHAIN
	indexer.CHAIN = "testnet"
	t.Cleanup(func() { indexer.CHAIN = previous })
	mgr.rgbManager.scopeStates.stopReconciliations()
	observed := &depositLogEvidence{rgb11AcceptedEvidence: newRGB11AcceptedEvidence(evidence, rpc)}
	mgr.rgbManager.evidence = observed
	mgr.l1IndexerClient = &IndexerRPCClientMgr{active: &depositLogIndexer{rgb11FlowIndexer: rpc}}
	mgr.l2IndexerClient = &IndexerRPCClientMgr{active: rpc}
	node := setupDepositBridge(t, mgr, seedRGB11Name(t, mgr, issued.AssetName, "SEND"))
	asset, dest := issued.AssetName.String(), recipient.wallet.GetAddress()
	before, _, err := mgr.GetAssetAmountForJS(mgr.wallet.GetAddress(), asset)
	require.NoError(t, err)
	require.Positive(t, before.Sign())

	// Releasing a rejected deposit must not depend on rebuilding all RGB locks.
	db := &rgb11SnapshotReadFailureDB{KVDB: mgr.db, armed: true,
		prefix: []byte("rgb11-" + mgr.rgbManager.rgb11ScopeKey() + "-"), failure: errors.New("unexpected RGB snapshot read")}
	mgr.db = db
	node.prepareErr = errors.New("RGB11 history co-asset evidence unavailable")
	txid, err := mgr.DepositWithContract(dest, asset, "100", 2)
	mgr.db = db.KVDB
	require.ErrorIs(t, err, node.prepareErr)
	require.Zero(t, db.hits)
	require.Empty(t, txid)
	require.NotEmpty(t, node.deposit.TransferID)
	require.Zero(t, observed.submissions.Load())
	available, locked, err := mgr.GetAssetAmountForJS(mgr.wallet.GetAddress(), asset)
	require.NoError(t, err)
	require.Equal(t, before.String(), available.String())
	require.Zero(t, locked.Sign())
	_, err = mgr.db.Read(rgb11DepositKey("send", node.deposit.TransferID))
	require.ErrorIs(t, err, indexer.ErrKeyNotFound)
	logs, err := mgr.GetOperationLogs()
	require.NoError(t, err)
	require.True(t, hasFailedDeposit(logs))

	node.prepareErr = nil
	txid, err = mgr.DepositWithContract(dest, asset, "100", 2)
	require.NoError(t, err)
	require.NotEmpty(t, txid)
	require.EqualValues(t, 1, observed.submissions.Load())
}

func hasFailedDeposit(logs []*OperationLogRecord) bool {
	for _, record := range logs {
		if record.Parameters["action"] == INVOKE_API_DEPOSIT && record.Status == OperationLogFailed && record.TxID == "" {
			return true
		}
	}
	return false
}

func TestRGB11DepositLog(t *testing.T) {
	t.Run("first-deposit-registers", func(t *testing.T) { testRGB11DepositLog(t, false, false, true) })
	t.Run("accepted", func(t *testing.T) { testRGB11DepositLog(t, false, false, false) })
	t.Run("lost-response", func(t *testing.T) { testRGB11DepositLog(t, true, false, false) })
	t.Run("observed-without-witness", func(t *testing.T) { testRGB11DepositLog(t, false, true, false) })
}

func testRGB11DepositLog(t *testing.T, lostResponse, missingWitness, unregistered bool) {
	t.Helper()
	mgr, recipient, issued, evidence, rpc := newRGB11GenericSendFixture(t)
	previousChain := indexer.CHAIN
	indexer.CHAIN = "testnet"
	t.Cleanup(func() { indexer.CHAIN = previousChain })

	chainAsset := seedRGB11Name(t, mgr, issued.AssetName, "SEND")
	key, err := dkvs.RGB11NameKey(chainAsset.Ticker)
	require.NoError(t, err)
	remote := mgr.http.(*rgb11MemoryDKVSHTTP)
	public, err := mgr.ExportPublicRGB11Contract(issued.ContractID)
	require.NoError(t, err)
	file, err := base64.StdEncoding.DecodeString(public.ContractConsignmentBase64)
	require.NoError(t, err)
	imported, err := recipient.ImportRGB11ContractFile(context.Background(), file)
	require.NoError(t, err)
	require.Equal(t, issued.AssetName, imported.AssetName)
	recipientView, err := recipient.GetRGBView()
	require.NoError(t, err)
	require.Len(t, recipientView.Assets, 1)
	require.Equal(t, chainAsset.String(), recipientView.Assets[0].ChainAsset)
	reg, err := mgr.VerifyRGB11PublicContract(issued.ContractID, public.ContractConsignmentBase64)
	require.NoError(t, err)
	require.Equal(t, chainAsset.String(), reg.AssetName)
	view, err := mgr.GetRGBView()
	require.NoError(t, err)
	require.Len(t, view.Assets, 1)
	require.Equal(t, chainAsset.String(), view.Assets[0].ChainAsset)

	remote.mu.Lock()
	record := remote.records[key]
	delete(remote.records, key)
	remote.mu.Unlock()
	local := &Manager{db: mgr.db}
	resolved, err := local.rgb11WalletAsset(&chainAsset)
	require.NoError(t, err)
	require.Equal(t, issued.AssetName, *resolved)
	available, _, err := mgr.GetAssetAmountForJS(mgr.wallet.GetAddress(), chainAsset.String())
	require.NoError(t, err)
	direct, err := mgr.GetRGB11AssetBalance(&issued.AssetName)
	require.NoError(t, err)
	require.Positive(t, available.Sign())
	require.Zero(t, available.Cmp(direct))
	remote.mu.Lock()
	remote.records[key] = record
	remote.mu.Unlock()

	mgr.rgbManager.scopeStates.stopReconciliations()
	observed := &depositLogEvidence{rgb11AcceptedEvidence: newRGB11AcceptedEvidence(evidence, rpc), lostResponse: lostResponse}
	mgr.rgbManager.evidence = observed
	indexed := &depositLogIndexer{rgb11FlowIndexer: rpc}
	mgr.l1IndexerClient = &IndexerRPCClientMgr{active: indexed}
	mgr.l2IndexerClient = &IndexerRPCClientMgr{active: rpc}
	node := setupDepositBridge(t, mgr, chainAsset)

	asset, dest := issued.AssetName.String(), recipient.wallet.GetAddress()
	if missingWitness {
		deposit, err := mgr.PrepareRGB11ContractDeposit(context.Background(), node.contract, dest, asset, "100", 2)
		require.NoError(t, err)
		point, err := wire.NewOutPointFromString(deposit.Source.Output.OutPointStr)
		require.NoError(t, err)
		evidence.setStatus(point.Hash.String(), rgb11wallet.BitcoinTxStatus{TxID: point.Hash.String(), InMempool: true})
		// A positive status without the exact raw witness must fail before
		// changing this prepared row to an irreversible broadcast attempt.
		_, err = mgr.ResumeRGB11ContractDeposit(context.Background(), deposit.TransferID)
		require.ErrorContains(t, err, "unknown test transaction")
		require.EqualValues(t, 1, node.acks.Load())
		require.EqualValues(t, 1, observed.statusReads.Load())
		require.EqualValues(t, 1, observed.rawReads.Load())
		require.Zero(t, observed.submissions.Load())
		pending := assertRGB11UnsignedPending(t, mgr.rgbManager, deposit.TransferID)
		require.Equal(t, "prepared", pending.State.Status)

		// The fallback may observe the exact output before the transaction
		// status endpoint catches up. It still cannot stand in for the witness.
		evidence.setStatus(point.Hash.String(), rgb11wallet.BitcoinTxStatus{TxID: point.Hash.String()})
		out := deposit.Source.Output
		evidence.mu.Lock()
		evidence.utxos[point.String()] = &rgb11wallet.BitcoinUTXO{
			OutPoint: point.String(), Value: out.Value(), PkScript: out.OutValue.PkScript,
		}
		evidence.mu.Unlock()
		_, err = mgr.ResumeRGB11ContractDeposit(context.Background(), deposit.TransferID)
		require.ErrorContains(t, err, "unknown test transaction")
		require.EqualValues(t, 1, node.acks.Load())
		require.EqualValues(t, 2, observed.statusReads.Load())
		require.EqualValues(t, 1, observed.outputReads.Load())
		require.EqualValues(t, 2, observed.rawReads.Load())
		require.Zero(t, observed.submissions.Load())
		pending = assertRGB11UnsignedPending(t, mgr.rgbManager, deposit.TransferID)
		require.Equal(t, "prepared", pending.State.Status)
		return
	}
	_, err = mgr.PrepareRGB11ContractDeposit(context.Background(), node.contract, dest, asset, "-1", 2)
	require.EqualError(t, err, "invalid RGB11 deposit quantity")
	_, err = mgr.DepositWithContract(dest, asset, "-1", 2)
	require.EqualError(t, err, "invalid RGB11 deposit quantity")
	// The public verification above warmed the name cache. Measure the cold
	// deposit path here; the offline lookup above already covers a warm cache.
	cachedID, err := mgr.loadRGB11Name(chainAsset.Ticker)
	require.NoError(t, err)
	require.Equal(t, reg.ContractID, cachedID)
	require.NoError(t, mgr.db.Delete(rgb11NameDBKey(key)))
	remote.mu.Lock()
	remote.recordGets = make(map[string]int)
	if unregistered {
		delete(remote.records, key)
	}
	remote.mu.Unlock()
	registrationCalls := 0
	if unregistered {
		mgr.accountServiceNode = NewNode(&rgb11SpliceRegistrationNode{
			NodeRPCClient: node,
			register: func(content []byte) error {
				registrationCalls++
				require.Equal(t, file, content)
				seedRGB11RegistryName(t, mgr, chainAsset, "SEND", reg.ContractID)
				return nil
			},
		}, "", SERVER_NODE, nil, nil)
	}
	node.queries.Store(0)
	node.probes.Store(0)
	txID, err := mgr.DepositWithContract(dest, asset, "100", 2)
	require.NoError(t, err)
	require.NotEmpty(t, txID)
	remote.mu.Lock()
	nameReads := remote.recordGets[key]
	remote.mu.Unlock()
	if unregistered {
		require.Equal(t, 1, registrationCalls)
		require.Equal(t, 2, nameReads, "lookup miss followed by authenticated readback")
	} else {
		require.Equal(t, 1, nameReads)
	}
	require.EqualValues(t, 2, node.queries.Load()) // AMM miss, Transcend hit.
	require.EqualValues(t, 1, node.probes.Load())
	require.EqualValues(t, 1, node.acks.Load())
	require.EqualValues(t, 1, indexed.txOutputReads.Load())
	require.EqualValues(t, 1, observed.inputReads.Load())
	require.EqualValues(t, 1, observed.outputReads.Load())
	require.EqualValues(t, 2, observed.batchWidth.Load()) // recipient and change
	require.EqualValues(t, 1, observed.submissions.Load())
	if lostResponse {
		require.EqualValues(t, 2, observed.statusReads.Load(), "must reobserve after an uncertain broadcast")
		require.EqualValues(t, 2, observed.rawReads.Load(), "witness and its one parent")
	} else {
		require.EqualValues(t, 1, observed.statusReads.Load())
		require.Zero(t, observed.rawReads.Load())
		t.Log("deposit submitted with 10 dependent calls: ready, two contract statuses, name, input status, TxOut, ACK, tx status, batched outputs, broadcast")
	}
	require.Equal(t, dest, node.deposit.Intent.Recipient)
	require.Equal(t, chainAsset.String(), node.deposit.Intent.AssetName)
	require.Equal(t, issued.AssetName, node.deposit.Source.Output.Assets[0].Name)
	recovered, err := mgr.ResumeRGB11ContractDeposit(context.Background(), node.deposit.TransferID)
	require.NoError(t, err)
	require.Equal(t, txID, recovered)
	require.EqualValues(t, 1, node.acks.Load())
	require.EqualValues(t, 1, observed.submissions.Load())
	logs, err := mgr.GetOperationLogs()
	require.NoError(t, err)
	deposits := make(map[string]*OperationLogRecord)
	for _, record := range logs {
		if record.Action == "invoke_contract" {
			amount := record.Parameters["amount"]
			require.NotContains(t, deposits, amount)
			deposits[amount] = record
		}
	}
	require.Len(t, deposits, 2)
	for _, record := range deposits {
		require.Equal(t, node.contract, record.Parameters["contract"])
		require.Equal(t, INVOKE_API_DEPOSIT, record.Parameters["action"])
		require.Equal(t, "Bitcoin", record.Parameters["network"])
		require.Equal(t, chainAsset.String(), record.Parameters["asset"])
	}
	require.Contains(t, deposits, "-1")
	require.Equal(t, OperationLogFailed, deposits["-1"].Status)
	require.Empty(t, deposits["-1"].TxID)
	require.Contains(t, deposits, "100")
	require.Equal(t, OperationLogSucceeded, deposits["100"].Status)
	require.Equal(t, txID, deposits["100"].TxID)
	raw, err := evidence.GetRawTx(txID)
	require.NoError(t, err)
	mgr.l1IndexerClient = &IndexerRPCClientMgr{active: &recoveryRPC{raw: map[string]string{txID: hex.EncodeToString(raw)}}}
	node.item = InvokeItem{InUtxo: node.deposit.Source.Output.OutPointStr, OutTxId: "settlement"}
	result, err := mgr.GetContractLogResult(deposits["100"].ID)
	require.NoError(t, err)
	require.Equal(t, ContractLogResult{Status: "ready", TxID: "settlement", Chain: "satnet"}, result)
}

func seedRGB11Name(t *testing.T, mgr *Manager, asset indexer.AssetName, ticker string) indexer.AssetName {
	t.Helper()
	info, err := loadTickerInfo(mgr.db, &asset)
	require.NoError(t, err)
	return seedRGB11RegistryName(t, mgr, asset, ticker, info.ContractID)
}

func seedRGB11RegistryName(t *testing.T, mgr *Manager, asset indexer.AssetName, ticker, id string) indexer.AssetName {
	t.Helper()
	short, err := dkvs.RGB11NameTicker(ticker, id)
	require.NoError(t, err)
	require.Equal(t, short, asset.Ticker)
	key, err := dkvs.RGB11NameKey(asset.Ticker)
	require.NoError(t, err)
	value, err := dkvs.RGB11NameValue(id)
	require.NoError(t, err)
	signer := NewInternalWalletWithMnemonic(testCoreMnemonic, "", &chaincfg.TestNet4Params)
	record, err := NewDKVSSignedRecord(signer, key, value, dkvs.RecordOptions{Seq: dkvs.RGB11NameProofSeq, IssueHeight: 1})
	require.NoError(t, err)
	remote := mgr.http.(*rgb11MemoryDKVSHTTP)
	remote.mu.Lock()
	remote.records[key] = record
	remote.mu.Unlock()
	return asset
}

type errOperationLogTestFailure struct{}

func (errOperationLogTestFailure) Error() string { return "contract invoke failed" }
