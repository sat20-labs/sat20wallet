package e2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	btcwire "github.com/btcsuite/btcd/wire"
	indexercommon "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/sat20-labs/sat20wallet/sdk/account"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const proxyColdMonitorWait = 75 * time.Second

// The transport observes only the normal Bitcoin evidence broadcast for the
// original payment. It does not replace the Indexer or alter requests/results.
type proxyColdBTCWatch struct {
	http.RoundTripper
	txID  string
	posts atomic.Int32
}

func (w *proxyColdBTCWatch) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost && r.URL.Path == "/btc/regtest/v3/bitcoin/tx/broadcast" && r.GetBody != nil {
		body, err := r.GetBody()
		if err == nil {
			defer body.Close()
			var payload struct {
				RawTx string `json:"raw_tx"`
			}
			if json.NewDecoder(io.LimitReader(body, 8<<20)).Decode(&payload) == nil {
				raw, err := hex.DecodeString(payload.RawTx)
				var tx btcwire.MsgTx
				if err == nil && tx.Deserialize(bytes.NewReader(raw)) == nil && tx.TxHash().String() == w.txID {
					w.posts.Add(1)
				}
			}
		}
	}
	return w.RoundTripper.RoundTrip(r)
}

type proxyColdACKWatch struct {
	proxy *rgb11RegtestProxy
	reads atomic.Int32
}

func (w *proxyColdACKWatch) ServeHTTP(out http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Content-Type") != "application/json" || r.ContentLength <= 0 || r.ContentLength > 4096 {
		w.proxy.serveHTTP(out, r)
		return
	}
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	var request struct {
		Method string `json:"method"`
	}
	if err != nil || json.Unmarshal(body, &request) != nil || request.Method != "ack.get" {
		w.proxy.serveHTTP(out, r)
		return
	}
	// Call the same relay handler and observe the actual successful response
	// to ack.get. No ACK or Bitcoin evidence is created by this observer.
	var reply proxyColdACKReply
	reply.ResponseWriter = out
	w.proxy.serveHTTP(&reply, r)
	var result struct {
		Accepted bool `json:"result"`
	}
	if json.Unmarshal(reply.body.Bytes(), &result) == nil && result.Accepted {
		w.reads.Add(1)
	}
}

type proxyColdACKReply struct {
	http.ResponseWriter
	body bytes.Buffer
}

func (r *proxyColdACKReply) Write(b []byte) (int, error) {
	n, err := r.ResponseWriter.Write(b)
	_, _ = r.body.Write(b[:n])
	return n, err
}

func runRGBProxyColdRepro(t *testing.T) {
	ctx := t.Context()
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"), "use the real Regtest workspace runner")
	require.NotEmpty(t, os.Getenv("SAT20_REAL_L1_INDEXER"), "the opt-in regression must never silently skip")
	require.Empty(t, os.Getenv("SAT20_REAL_SDK_WALLET_DIR"), "use the original ordinary-wallet databases, not a separate recovery directory")
	network := prepareSDKPWARegtestNodes(t)
	a, b, mine, closeWallet := prepareSDKPWARegtestAssetsWithClose(t, true)
	coreURL, err := network.Core.IndexerURL("regtest")
	require.NoError(t, err)
	core, err := url.Parse(coreURL)
	require.NoError(t, err)
	dkvs := wallet.NewSatsNetDKVSClient(core.Scheme, core.Host, strings.Trim(core.Path, "/"),
		&wallet.NetClient{Client: &http.Client{Timeout: 3 * time.Second}})
	for _, manager := range []*wallet.Manager{a, b} {
		attachRGB11RegtestWallet(t, manager, network)
		ensureRGB11RegtestAccountManagement(t, manager)
		if !manager.GetAccountManagementStatus().RecoveryConfigured {
			auth, err := manager.ConfirmAccountStorage(wallet.AccountStorageTemporary, 100)
			require.NoError(t, err)
			ensureRGB11RegtestRecoveryPackage(t, manager, auth)
		}
		requireE2EFirstBackup(t, manager)
		requireE2EAccountWrite(t, manager)
	}
	senderAddr, recvAddr := a.GetWallet().GetAddress(), b.GetWallet().GetAddress()
	minerAddr := a.GetWallet().GetAddressByIndex(1)
	// NodeReadiness funds a balance, not three independent outpoints.
	// Reuse a mature account-1 coinbase for only the missing plain outputs:
	// one carrier per NIA contract and one unused input for the proxy fee.
	prepareSDKPWARegtestRGBBrowserCoinsWithTargets(t, a, b, 3, 0, mine)
	plainBefore := proxyColdPlainCoins(t, a, senderAddr)
	require.GreaterOrEqual(t, len(plainBefore), 3, "both issuances and the fee require independent confirmed funding")
	asset, _ := ensureRGB11RegtestNIA(t, a, b)
	require.Equal(t, rgb11RegtestNIAAmount, rgb11RegtestBalance(t, a, asset.AssetName))
	require.Zero(t, rgb11RegtestBalance(t, b, asset.AssetName))
	mainPoints, err := a.GetUtxosWithAssetForJS(senderAddr, strconv.FormatUint(rgb11RegtestNIAAmount, 10), asset.AssetName.String())
	require.NoError(t, err)
	require.Len(t, mainPoints, 1)
	require.Contains(t, plainBefore, mainPoints[0], "the primary allocation must take a real plain BTC input")
	require.True(t, a.IsLocked(senderAddr, mainPoints[0]), "the first issuance protects its original BTC carrier")
	plainAfterFirst := proxyColdPlainCoins(t, a, senderAddr)
	require.NotContains(t, plainAfterFirst, mainPoints[0], "an issued RGB carrier is no longer eligible for another issuance")
	require.GreaterOrEqual(t, len(plainAfterFirst), 2, "the independent issuance and proxy fee must have a confirmed plain input each")
	t.Logf("proxy-cold phase=issuance_funding plain_before=%d plain_after_first=%d first_carrier_locked=true",
		len(plainBefore), len(plainAfterFirst))
	guard, err := a.IssueRGB11Asset(ctx, wallet.RGB11IssueRequest{
		Schema: "NIA", Ticker: "PRXYSAFE", Name: "Regtest independent proxy carrier",
		Amounts: []uint64{7}, MinConfirmations: 1,
	})
	require.NoError(t, err)
	require.NotNil(t, guard)
	require.NotEqual(t, asset.ContractID, guard.ContractID)
	_, err = a.RefreshRGB11State(ctx)
	require.NoError(t, err)
	safePoints, err := a.GetUtxosWithAssetForJS(senderAddr, "7", guard.AssetName.String())
	require.NoError(t, err, "the unrelated RGB asset must be spendable before cold restart")
	require.Len(t, safePoints, 1)
	require.Equal(t, guard.OutPoints, safePoints)
	require.Contains(t, plainAfterFirst, safePoints[0], "the guard must take a distinct confirmed plain BTC input")
	require.NotEqual(t, mainPoints[0], safePoints[0])
	require.True(t, a.IsLocked(senderAddr, safePoints[0]), "the independent issuance protects its own original BTC carrier")
	feePoints := proxyColdPlainCoins(t, a, senderAddr)
	require.NotContains(t, feePoints, mainPoints[0], "the main RGB carrier is not a fee input")
	require.NotContains(t, feePoints, safePoints[0], "the independent RGB carrier is not a fee input")
	require.NotEmpty(t, feePoints, "a separate confirmed plain input remains available for the transfer fee")
	indexerURL, err := url.Parse(os.Getenv("SAT20_REAL_L1_INDEXER"))
	require.NoError(t, err)
	proxy := &proxyColdACKWatch{proxy: newRGB11RegtestProxy()}
	proxyServer := httptest.NewServer(proxy)
	t.Cleanup(proxyServer.Close)
	endpoint := "rpc://" + strings.TrimPrefix(proxyServer.URL, "http://") + "/0.2/json-rpc"
	invoice, err := b.CreateRGB11Invoice(wallet.RGB11InvoiceRequest{
		Mode: "witness", TransportMode: wallet.RGB11ProxyTransport,
		TransportEndpoints: []string{endpoint}, ContractID: asset.ContractID,
		AmountRaw: "100", WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
	})
	require.NoError(t, err)
	require.NoError(t, b.WaitAccountBackup(ctx, "", ""))
	closeWallet(b) // A real stop; B cannot submit an ACK until the second open.

	_, checkpointErr := proxyColdStore(t, a).LoadLocalMetadata("dev-regtest-l1-monitor-v1")
	checkpointBefore := "present"
	if errors.Is(checkpointErr, indexercommon.ErrKeyNotFound) {
		checkpointBefore = "absent"
	} else {
		require.NoError(t, checkpointErr)
	}
	created, err := a.PrepareRGB11Transfer(ctx, wallet.RGB11SendRequest{
		Invoice: invoice.Invoice, FeeRate: 2, MinConfirmations: 1,
	})
	require.NoError(t, err)
	require.NotNil(t, created.State)
	anchor := proxyColdCheckpoint(t, a)
	// The live monitor can also write the checkpoint. These observations
	// establish when it exists, independently of which code published it.
	t.Logf("proxy-cold phase=prepare_return checkpoint_before=%s checkpoint_before_relay=present writer=unobserved", checkpointBefore)
	prepared, err := a.ResumeRGB11PreparedTransfer(created.State.TransferID)
	require.NoError(t, err)
	require.Equal(t, created.TxID, prepared.TxID)
	transferID, txID := prepared.State.TransferID, prepared.TxID
	original := proxyColdPending(t, a, transferID)
	require.NotContains(t, prepared.State.InputOutPoints, safePoints[0])
	_, consignment, fileHash := rgb11RegtestPreparedMaterial(t, a, prepared.State,
		prepared.RecipientConsignment, prepared.RecipientConsignmentBase64, txID)
	delivery, err := a.DeliverAndBroadcastRGB11ProxyTransfer(ctx, []string{transferID})
	require.NoError(t, err)
	require.True(t, delivery.AwaitingACK)
	require.False(t, delivery.Broadcast)
	obj, ok := proxy.proxy.object(prepared.State.RecipientID)
	require.True(t, ok)
	require.Nil(t, obj.Ack)
	require.Equal(t, txID, obj.TxID)
	require.True(t, bytes.Equal(consignment, obj.Raw), "relay preserved the original consignment")
	profile := a.GetAccountManagementStatus()
	require.NotEmpty(t, profile.RootFingerprint)
	scope := (wallet.AccountManagedDataScope{
		Network: "regtest", WalletFingerprint: profile.RootFingerprint, AccountIndex: a.GetCurrentAccountId(),
	}).ID()
	backupCtx, cancelBackup := context.WithTimeout(ctx, rpcReadyTimeout)
	err = a.WaitAccountBackup(backupCtx, "rgb11", scope)
	cancelBackup()
	require.NoError(t, err, "the original sender must complete the real backup of this RGB scope")
	requireE2EFirstBackup(t, a)
	before := a.GetAccountManagementStatus()
	require.Positive(t, before.StateSeq)
	require.NotEmpty(t, before.AccountID)
	require.NotEmpty(t, before.PackageID)
	require.Zero(t, before.DKVSPendingRequests)
	backup := pinProxyColdBackup(t, a, before, scope, dkvs, prepared.State)
	state := proxyColdTransfer(t, a, transferID)
	require.Equal(t, "relayed", state.Status)
	require.Equal(t, txID, state.WitnessTxID)
	t.Logf("proxy-cold phase=relayed_before_close rgb_backup_seq=%d wallets_seq=%d transfer_status=%s core_and_replica_match=true",
		backup.seq, before.StateSeq, state.Status)

	closeWallet(a)
	reopened, recipient, _, closeReopened := prepareSDKPWARegtestAssetsWithClose(t, true)
	require.NotSame(t, a, reopened)
	require.NotSame(t, b, recipient)
	require.Equal(t, senderAddr, reopened.GetWallet().GetAddress())
	require.Equal(t, recvAddr, recipient.GetWallet().GetAddress())
	watch := &proxyColdBTCWatch{RoundTripper: http.DefaultTransport, txID: txID}
	btc := wallet.NewIndexerClient(indexerURL.Scheme, indexerURL.Host, "btc/regtest",
		&wallet.NetClient{Client: &http.Client{Timeout: 10 * time.Second, Transport: watch}})
	reopened.SetIndexerHttpClient(btc)
	attachRGB11RegtestWallet(t, reopened, network)
	requireE2EAccountWrite(t, reopened)
	requireE2EFirstBackup(t, reopened)
	after := reopened.GetAccountManagementStatus()
	require.Equal(t, before.AccountID, after.AccountID)
	require.Equal(t, before.PackageID, after.PackageID)
	require.Equal(t, before.StateSeq, after.StateSeq, "the wallet catalog must also remain unchanged")
	require.Zero(t, after.DKVSPendingRequests)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.NoError(c, backup.checkReplica(reopened, before.AccountID, scope))
	}, rpcReadyTimeout, 200*time.Millisecond, "before ACK, the reopened wallet must requalify the original key, sequence and signed record hash")
	_, err = backup.checkCore(dkvs)
	require.NoError(t, err, "the real Core RGB backup must not advance after the sender was closed")
	state = proxyColdTransfer(t, reopened, transferID)
	require.Equal(t, "relayed", state.Status)
	require.Equal(t, txID, state.WitnessTxID)
	require.Equal(t, prepared.State.ConsignmentHash, state.ConsignmentHash)
	restored := proxyColdPending(t, reopened, transferID)
	require.True(t, bytes.Equal(anchor, proxyColdCheckpoint(t, reopened)), "the device-local checkpoint must survive reopening")
	require.True(t, original.ReservationID != "" && original.ReservationID == restored.ReservationID,
		"the reopened transfer must retain the original reservation")
	require.True(t, bytes.Equal(original.SignedTx, restored.SignedTx) && bytes.Equal(original.SignedPSBT, restored.SignedPSBT),
		"the reopened transfer must retain the exact pre-ACK Bitcoin material")
	locks, err := reopened.GetLockedUtxoList(senderAddr)
	require.NoError(t, err)
	for _, outpoint := range restored.State.InputOutPoints {
		lock := locks[outpoint]
		require.True(t, lock != nil && lock.ReservationID == original.ReservationID,
			"both RGB and fee inputs must retain their original reservation before ACK")
	}
	t.Logf("proxy-cold phase=reopened_same_revision rgb_backup_seq=%d wallets_seq=%d transfer_status=%s rgb_consistency=%s",
		backup.seq, after.StateSeq, state.Status, reopened.GetRGB11ConsistencyStatus())

	attachRGB11RegtestWallet(t, recipient, network)
	requireE2EAccountWrite(t, recipient)
	obj, ok = proxy.proxy.object(prepared.State.RecipientID)
	require.True(t, ok)
	require.Nil(t, obj.Ack, "only the explicit normal receive action may post the ACK")
	var mempool []string
	require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getrawmempool"), &mempool))
	require.NotContains(t, mempool, txID, "the original payment must not be visible before ACK")
	require.Zero(t, watch.posts.Load(), "the reopened sender must not submit before ACK")
	_, err = backup.checkCore(dkvs)
	require.NoError(t, err, "the same Core RGB backup must still hold immediately before the genuine ACK")
	require.NoError(t, backup.checkReplica(reopened, before.AccountID, scope),
		"the reopened sender's subscription must still match the original RGB backup immediately before ACK")
	received, err := recipient.ReceiveRGB11ProxyConsignment(ctx, invoice.RequestID)
	require.NoError(t, err)
	require.True(t, received.AckPosted)
	require.True(t, received.AwaitingBroadcast)
	require.Equal(t, txID, received.TxID)
	require.NotNil(t, received.Receipt)
	require.Equal(t, "prepared", received.Receipt.Status)
	require.Equal(t, asset.ContractID, received.Receipt.ContractID)
	require.Equal(t, transferID, received.Receipt.TransferID)
	require.Equal(t, fileHash, received.Receipt.ConsignmentHash)
	obj, ok = proxy.proxy.object(prepared.State.RecipientID)
	require.True(t, ok && obj.Ack != nil && *obj.Ack)
	t.Log("proxy-cold phase=real_positive_ack_posted")

	// The reopened sender does not run any delivery/refresh/sync API here.
	// The normal background monitor must advance the exact same payment.
	if !assert.Eventually(t, func() bool {
		status, err := btc.GetBitcoinTxStatus(txID)
		return err == nil && status != nil && status.TxID == txID && (status.InMempool || status.Confirmed)
	}, proxyColdMonitorWait, 400*time.Millisecond, "original payment stayed absent after the receiver ACK") {
		state := proxyColdTransfer(t, reopened, transferID)
		t.Logf("proxy-cold phase=worker_stalled ack_reads=%d broadcast_posts=%d transfer_status=%s ack_status=%s account_seq=%d",
			proxy.reads.Load(), watch.posts.Load(), state.Status, state.AckStatus, reopened.GetAccountManagementStatus().StateSeq)
		return
	}
	require.Positive(t, proxy.reads.Load(), "the reopened sender must actually read the receiver's ACK")
	require.Equal(t, int32(1), watch.posts.Load(), "the original transaction must reach the real Indexer once")
	t.Log("proxy-cold phase=worker_broadcast")
	confirmRGB11RegtestL1Tx(t, reopened, txID, minerAddr,
		func(address string, blocks int) { mineSDKPWARegtestL1WithoutWalletManager(t, address, blocks) })
	received, err = recipient.ReceiveRGB11ProxyConsignment(ctx, invoice.RequestID)
	require.NoError(t, err)
	require.Equal(t, txID, received.TxID)
	require.True(t, received.AckPosted)
	require.Equal(t, rgb11RegtestStandardAmount, rgb11RegtestBalance(t, recipient, asset.AssetName))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		view, err := reopened.GetRGB11State()
		if !assert.NoError(c, err) || !assert.NotNil(c, view) {
			return
		}
		settled := false
		for _, transfer := range view.Transfers {
			if transfer != nil && transfer.TransferID == transferID && transfer.WitnessTxID == txID {
				settled = transfer.Status == "settled"
			}
		}
		assert.True(c, settled, "the reopened sender must settle the original transfer")
		points, err := reopened.GetUtxosWithAssetForJS(senderAddr, "7", guard.AssetName.String())
		assert.NoError(c, err)
		assert.Equal(c, safePoints, points, "the unchanged independent RGB output must be selectable")
	}, rpcReadyTimeout, 400*time.Millisecond)
	require.Equal(t, rgb11RegtestNIAAmount-rgb11RegtestStandardAmount, rgb11RegtestBalance(t, reopened, asset.AssetName))
	require.Never(t, func() bool { return watch.posts.Load() != 1 }, 12*time.Second, 250*time.Millisecond,
		"another normal monitor tick must not rebroadcast the already settled payment")
	t.Log("proxy-cold phase=settled_without_duplicate independent_carrier=spendable")
	if os.Getenv("SAT20_REAL_RGB_PROXY_FORK") == "1" {
		t.Run("DeepForkLateACK", func(t *testing.T) {
			runRGBProxyDeepFork(t, proxyForkFixture{
				a: reopened, b: recipient, closeWallet: closeReopened, network: network,
				asset: asset, indexer: indexerURL, dkvs: dkvs, positiveID: txID, positiveTransferID: transferID,
			})
		})
	}
}

func proxyColdStore(t *testing.T, manager *wallet.Manager) *rgb11wallet.ProjectionStore {
	t.Helper()
	store := rgb11wallet.NewProjectionStore(manager.GetDB(), nil)
	require.NoError(t, store.SetScope(fmt.Sprintf("wallet-%d-account-%d-rgb11v2",
		manager.GetCurrentWalletId(), manager.GetCurrentAccountId())))
	return store
}

func proxyColdCheckpoint(t *testing.T, manager *wallet.Manager) []byte {
	t.Helper()
	encoded, err := proxyColdStore(t, manager).LoadLocalMetadata("dev-regtest-l1-monitor-v1")
	require.NoError(t, err, "ordinary Proxy preparation must persist its checkpoint before contacting the relay")
	var checkpoint struct {
		Version uint32
		Tip     wallet.RGB11L1ChainPoint
		Blocks  []wallet.RGB11L1ChainPoint
	}
	require.NoError(t, json.Unmarshal(encoded, &checkpoint))
	require.EqualValues(t, 1, checkpoint.Version)
	require.NotEmpty(t, checkpoint.Blocks)
	require.Equal(t, checkpoint.Tip, checkpoint.Blocks[len(checkpoint.Blocks)-1])
	return encoded
}

func proxyColdPending(t *testing.T, manager *wallet.Manager, id string) *rgb11wallet.PendingTransfer {
	t.Helper()
	pending, err := proxyColdStore(t, manager).ReadPendingTransferRecord(id)
	require.NoError(t, err)
	require.NotEmpty(t, pending.SignedTx)
	require.NotEmpty(t, pending.SignedPSBT)
	return pending
}

// Count distinct standard-wallet plain outputs, cross-checked against live
// Bitcoin evidence; never manufacture eligibility by changing lock state.
func proxyColdPlainCoins(t *testing.T, manager *wallet.Manager, address string) map[string]bool {
	t.Helper()
	indexer := manager.GetIndexerClient()
	evidence, ok := indexer.(interface {
		GetBitcoinUTXOStatus(string) (*indexerwire.BitcoinUTXOStatus, error)
	})
	require.True(t, ok, "the real Indexer must expose Bitcoin UTXO evidence")
	script, err := wallet.GetPkScriptFromAddress(address)
	require.NoError(t, err)
	locks, err := manager.GetLockedUtxoList(address)
	require.NoError(t, err)
	points := make(map[string]bool)
	for _, row := range indexer.GetUtxoListWithTicker(address, &indexercommon.ASSET_PLAIN_SAT) {
		if row == nil || row.Value <= 0 || !bytes.Equal(row.PkScript, script) || locks[row.OutPoint] != nil {
			continue
		}
		status, err := evidence.GetBitcoinUTXOStatus(row.OutPoint)
		require.NoError(t, err, "read the current Bitcoin status of an indexed plain output")
		if status != nil && status.Outpoint == row.OutPoint && status.Unspent &&
			status.Confirmations > 0 && status.Value == row.Value {
			points[row.OutPoint] = true
		}
	}
	return points
}

type proxyColdRGBBackup struct {
	key  string
	hash string
	seq  uint64
}

func proxyColdReadRGBBackup(manager *wallet.Manager, rootID, scope string) (proxyColdRGBBackup, error) {
	opts := wallet.AccountDKVSInspectOptions{Limit: 50}
	for {
		view, err := manager.InspectCurrentAccountDKVS(opts)
		if err != nil {
			return proxyColdRGBBackup{}, errors.New("read the verified account subscription snapshot")
		}
		if view.Scope.AccountID != rootID {
			return proxyColdRGBBackup{}, errors.New("DKVS inspection is not for the original root")
		}
		for _, record := range view.Records {
			if record.Decoded.Type == "managed_module" && record.Decoded.Status == "verified" &&
				containsString(record.Decoded.Providers, "rgb11") && containsString(record.Decoded.Subscopes, scope) {
				if record.Key == "" || len(record.RecordHash) != 64 || record.Seq == 0 {
					return proxyColdRGBBackup{}, errors.New("the verified RGB backup has no key, sequence or signed record hash")
				}
				return proxyColdRGBBackup{record.Key, record.RecordHash, record.Seq}, nil
			}
		}
		if view.NextCursor == "" || view.NextCursor == opts.Cursor {
			return proxyColdRGBBackup{}, errors.New("the selected scope has no verified RGB backup in the replica")
		}
		opts.Cursor = view.NextCursor
	}
}

func (backup proxyColdRGBBackup) checkReplica(manager *wallet.Manager, rootID, scope string) error {
	// The shared check pins the encrypted module to the active collection
	// generation and immutable subscription view. Require this manager's
	// own online session, not just a persisted READY status from before close.
	status, err := manager.GetDKVSSubscriptionStatus()
	if err != nil || status == nil || status.Status != wallet.DKVSSubscriptionReady {
		return errors.New("the current wallet process has not qualified its DKVS subscription")
	}
	if err := rgb11RegtestSameBackup(manager, rootID, scope, backup.key, backup.hash, backup.seq); err != nil {
		return errors.New("the live DKVS subscription does not yet verify the exact RGB backup")
	}
	return nil
}

type proxyColdCoreMismatch struct {
	replicaSeq uint64
	coreSeq    uint64
}

func (e *proxyColdCoreMismatch) Error() string {
	return fmt.Sprintf("verified RGB subscription and Core differ (subscription seq=%d, Core seq=%d)",
		e.replicaSeq, e.coreSeq)
}

func (backup proxyColdRGBBackup) checkCore(dkvs *wallet.SatsNetDKVSClient) ([]byte, error) {
	height, err := dkvs.GetBestHeight()
	if err != nil {
		return nil, errors.New("read the current height from the real Core DKVS endpoint")
	}
	record, err := dkvs.GetVerifiedRecord(backup.key, dkvsindexer.RecordVerificationOptions{Height: height})
	if err != nil || record == nil {
		return nil, errors.New("read and verify the signed RGB record from the real Core DKVS endpoint")
	}
	if record.Key != backup.key || record.Seq != backup.seq || dkvsindexer.RecordHash(record).String() != backup.hash {
		return nil, &proxyColdCoreMismatch{replicaSeq: backup.seq, coreSeq: record.Seq}
	}
	return record.Value, nil
}

func pinProxyColdBackup(t *testing.T, manager *wallet.Manager, status wallet.AccountManagementStatus,
	scope string, dkvs *wallet.SatsNetDKVSClient, expected *rgb11wallet.TransferState) proxyColdRGBBackup {
	t.Helper()
	locator := account.Locator{Version: account.Version, AccountID: status.AccountID,
		PackageID: status.PackageID, RecoveryMode: account.RecoveryMode(status.RecoveryMode)}
	recovery, err := manager.LoadAccountRecoveryPackage(mustRGB11RegtestLocation(t, manager), locator)
	require.NoError(t, err)
	sharePath := rgb11RegtestUserSharePath(t, locator)
	if material := sdkRegtestRecoveryMaterialFor(t, locator); material != nil {
		sharePath = material.UserSharePath
	}
	_, secret, err := recoverRGB11RegtestPackage(t, recovery, loadRGB11RegtestUserShare(t, sharePath))
	require.NoError(t, err)
	defer clearBytes(secret)

	// WaitAccountBackup acknowledges the captured local generation. The
	// subscription can still be verifying a newer Core record. Observe both
	// sides before and after checking the payload; do not start another sync.
	ctx, cancel := context.WithTimeout(t.Context(), rpcReadyTimeout)
	defer cancel()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	reportedAhead := false
	for {
		backup, err := probeProxyColdBackup(manager, status.AccountID, scope, dkvs, secret, expected)
		if err == nil {
			return backup
		}
		var mismatch *proxyColdCoreMismatch
		if !reportedAhead && errors.As(err, &mismatch) && mismatch.coreSeq > mismatch.replicaSeq {
			t.Logf("proxy-cold phase=before_close_subscription_catchup core_seq=%d subscription_seq=%d",
				mismatch.coreSeq, mismatch.replicaSeq)
			reportedAhead = true
		}
		select {
		case <-ctx.Done():
			t.Fatalf("precondition not met before close: no stable verified backup of the exact relayed payment: %v", err)
		case <-tick.C:
		}
	}
}

func probeProxyColdBackup(manager *wallet.Manager, accountID, scope string,
	dkvs *wallet.SatsNetDKVSClient, secret []byte, expected *rgb11wallet.TransferState) (proxyColdRGBBackup, error) {
	backup, err := proxyColdReadRGBBackup(manager, accountID, scope)
	if err != nil {
		return backup, err
	}
	if err = backup.checkReplica(manager, accountID, scope); err != nil {
		return backup, err
	}
	value, err := backup.checkCore(dkvs)
	if err != nil {
		return backup, err
	}
	if err = checkProxyColdBackupPayload(accountID, scope, backup.key, value, secret, expected); err != nil {
		return backup, err
	}
	if _, err = backup.checkCore(dkvs); err != nil {
		return backup, err
	}
	return backup, backup.checkReplica(manager, accountID, scope)
}

func checkProxyColdBackupPayload(accountID, scope, recordKey string, value, secret []byte,
	expected *rgb11wallet.TransferState) error {
	blob, err := wallet.DecodeDKVSBlobValue(value)
	if err != nil {
		return errors.New("the verified Core RGB backup is not a valid DKVS blob")
	}
	module, err := account.OpenManagedModule(secret, accountID, "regtest", recordKey, blob.Data)
	if err != nil {
		return errors.New("could not authenticate the verified Core RGB module")
	}
	defer clearBytes(module.Payload)
	if module.Provider != "rgb11" || module.Scope != scope {
		return errors.New("the verified Core backup is for a different module or scope")
	}
	pkg, err := rgb11wallet.DecodeRecoveryPackage(module.Payload)
	if err != nil {
		return errors.New("the verified Core RGB recovery package cannot be decoded")
	}
	transfers, err := rgb11wallet.TransfersFromProjectionSnapshot(pkg.ProjectionRecords)
	if err != nil {
		return errors.New("cannot read transfer records in the verified Core RGB recovery package")
	}
	for _, transfer := range transfers {
		if transfer != nil && transfer.TransferID == expected.TransferID {
			if transfer.Direction == "send" && transfer.Status == "relayed" &&
				transfer.WitnessTxID == expected.WitnessTxID && transfer.ConsignmentHash == expected.ConsignmentHash {
				return nil
			}
			return errors.New("the verified Core RGB backup does not yet match the original relayed payment")
		}
	}
	return errors.New("the verified Core RGB backup does not yet contain the original transfer")
}

func proxyColdTransfer(t *testing.T, manager *wallet.Manager, id string) *rgb11wallet.TransferState {
	t.Helper()
	state, err := manager.GetRGB11State()
	require.NoError(t, err)
	for _, transfer := range state.Transfers {
		if transfer != nil && transfer.TransferID == id {
			return transfer
		}
	}
	t.Fatal("original transfer is missing from the wallet's local projection")
	return nil
}
