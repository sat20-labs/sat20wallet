package e2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	btcchain "github.com/btcsuite/btcd/chaincfg"
	btcwire "github.com/btcsuite/btcd/wire"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/stretchr/testify/require"
)

const proxyForkBlocks = 7 // monitor retains six volatile blocks plus their anchor

type proxyForkFixture struct {
	a, b               *wallet.Manager
	closeWallet        func(*wallet.Manager)
	network            *realSatoshiNet
	asset              rgb11RegtestNIA
	indexer            *url.URL
	dkvs               *wallet.SatsNetDKVSClient
	positiveID         string
	positiveTransferID string
}

type proxyForkAnchor struct {
	Version uint32
	Tip     wallet.RGB11L1ChainPoint
	Blocks  []wallet.RGB11L1ChainPoint
}

type proxyForkTx struct {
	BlockHash     string `json:"blockhash"`
	Confirmations int    `json:"confirmations"`
	Hex           string `json:"hex"`
	WitnessHash   string `json:"hash"`
}

func runRGBProxyDeepFork(t *testing.T, f proxyForkFixture) {
	ctx := t.Context()
	core := proxyForkRequireOwned(t, f.indexer)
	evidence := wallet.NewIndexerClient(f.indexer.Scheme, f.indexer.Host, "btc/regtest",
		&wallet.NetClient{Client: &http.Client{Timeout: 10 * time.Second}})
	require.Equal(t, "regtest", f.a.GetChain())
	require.Equal(t, "regtest", f.b.GetChain())
	first := core.confirmedTx(t, f.positiveID)
	protected := core.blockHeight(t, first.BlockHash)
	require.Positive(t, protected)
	require.Equal(t, first.BlockHash, core.hash(t, protected))

	relay := &proxyColdACKWatch{proxy: newRGB11RegtestProxy()}
	server := httptest.NewServer(relay)
	t.Cleanup(server.Close)
	invoice, err := f.b.CreateRGB11Invoice(wallet.RGB11InvoiceRequest{
		Mode: "witness", TransportMode: wallet.RGB11ProxyTransport, ContractID: f.asset.ContractID,
		TransportEndpoints: []string{"rpc://" + strings.TrimPrefix(server.URL, "http://") + "/0.2/json-rpc"},
		AmountRaw:          "40", WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
	})
	require.NoError(t, err)
	require.NoError(t, f.b.WaitAccountBackup(ctx, "", ""))
	common := core.height(t)
	commonHash := core.hash(t, common)
	require.GreaterOrEqual(t, common, protected)
	// Keep the receiver's already-settled first payment on the common chain.
	// Its normal monitor cannot acquire an old-branch checkpoint after close.
	bAddr, aAddr := f.b.GetWallet().GetAddress(), f.a.GetWallet().GetAddress()
	miner := f.a.GetWallet().GetAddressByIndex(1)
	f.closeWallet(f.b)

	carrierID, sourcePoint := proxyForkMoveCarrier(t, core, evidence, f.a, f.asset, miner)
	oldCarrier := core.confirmedTx(t, carrierID)
	require.Equal(t, common+1, core.height(t))
	require.Equal(t, oldCarrier.BlockHash, core.hash(t, common+1))
	core.mine(t, evidence, miner, proxyForkBlocks-1)
	oldTip := common + proxyForkBlocks
	require.Equal(t, oldTip, core.height(t))
	oldAnchor, oldRaw := proxyForkAwaitAnchor(t, f.a, oldTip, core.hash(t, oldTip))
	require.Len(t, oldAnchor.Blocks, proxyForkBlocks)
	for i, block := range oldAnchor.Blocks {
		require.Equal(t, common+int64(i)+1, block.Height)
		require.Equal(t, core.hash(t, block.Height), block.Hash)
	}

	created, err := f.a.PrepareRGB11Transfer(ctx, wallet.RGB11SendRequest{
		Invoice: invoice.Invoice, FeeRate: 2, MinConfirmations: 1,
	})
	require.NoError(t, err)
	require.NotNil(t, created.State)
	transferID, txID := created.State.TransferID, created.TxID
	require.Contains(t, created.State.InputOutPoints, sourcePoint,
		"the second ordinary Proxy must use the exact old-branch assignment")
	prepared, err := f.a.ResumeRGB11PreparedTransfer(transferID)
	require.NoError(t, err)
	require.Equal(t, txID, prepared.TxID)
	_, file, fileHash := rgb11RegtestPreparedMaterial(t, f.a, prepared.State,
		prepared.RecipientConsignment, prepared.RecipientConsignmentBase64, txID)
	delivery, err := f.a.DeliverAndBroadcastRGB11ProxyTransfer(ctx, []string{transferID})
	require.NoError(t, err)
	require.True(t, delivery.AwaitingACK)
	require.False(t, delivery.Broadcast)
	obj, ok := relay.proxy.object(prepared.State.RecipientID)
	require.True(t, ok && obj.Ack == nil && obj.TxID == txID && bytes.Equal(file, obj.Raw))
	before := f.a.GetAccountManagementStatus()
	scope := (wallet.AccountManagedDataScope{
		Network: "regtest", WalletFingerprint: before.RootFingerprint, AccountIndex: f.a.GetCurrentAccountId(),
	}).ID()
	wait, cancel := context.WithTimeout(ctx, rpcReadyTimeout)
	err = f.a.WaitAccountBackup(wait, "rgb11", scope)
	cancel()
	require.NoError(t, err)
	requireE2EFirstBackup(t, f.a)
	before = f.a.GetAccountManagementStatus()
	backup := pinProxyColdBackup(t, f.a, before, scope, f.dkvs, prepared.State)
	original := proxyColdPending(t, f.a, transferID)
	var unsigned btcwire.MsgTx
	require.NoError(t, unsigned.Deserialize(bytes.NewReader(original.SignedTx)))
	require.False(t, unsigned.HasWitness(), "the real payment must be relayed but not yet signed")
	require.Equal(t, txID, unsigned.TxHash().String())
	oldLocks := proxyForkLocks(t, f.a, aAddr, original)
	require.Equal(t, "relayed", original.State.Status)
	require.True(t, bytes.Equal(oldRaw, proxyColdCheckpoint(t, f.a)))
	core.requireAbsent(t, txID)
	f.closeWallet(f.a)

	// Both ordinary wallets are now closed. Fork strictly above the positive
	// payment, and re-mine the exact signed carrier transaction on the sibling.
	require.Greater(t, common+1, protected)
	require.Equal(t, first.BlockHash, core.hash(t, protected))
	require.Equal(t, oldCarrier.BlockHash, core.hash(t, common+1))
	core.awaitTip(t, evidence)
	require.Equal(t, oldTip, core.height(t), "only rewind the just-verified non-genesis test tip")
	require.Equal(t, oldAnchor.Tip.Hash, core.hash(t, oldTip))
	positive, err := evidence.GetBitcoinTxStatus(f.positiveID)
	require.NoError(t, err)
	require.True(t, positive != nil && positive.Confirmed && positive.BlockHeight == protected &&
		positive.BlockHash == first.BlockHash, "Core and the owned Indexer must still agree on the protected positive payment")
	ancestor, err := evidence.GetBlockHash(int(common))
	require.NoError(t, err)
	require.Equal(t, commonHash, ancestor)
	target, err := evidence.GetBlockHash(int(common + 1))
	require.NoError(t, err)
	require.Equal(t, oldCarrier.BlockHash, target)
	core.rpc(t, "invalidateblock", oldCarrier.BlockHash)
	require.Equal(t, common, core.height(t))
	require.Equal(t, commonHash, core.hash(t, common))
	newFirst := core.mineBlock(t, "raw(51)", nil)
	require.NotEqual(t, oldCarrier.BlockHash, newFirst)
	newCarrierBlock := core.mineBlock(t, miner, []string{oldCarrier.Hex})
	core.mine(t, evidence, miner, proxyForkBlocks-1)
	require.Greater(t, core.height(t), oldTip)
	carrier := core.confirmedTx(t, carrierID)
	require.Equal(t, newCarrierBlock, carrier.BlockHash)
	require.NotEqual(t, oldCarrier.BlockHash, carrier.BlockHash)
	require.True(t, carrier.Hex == oldCarrier.Hex && carrier.WitnessHash == oldCarrier.WitnessHash,
		"the sibling must contain the exact same signed carrier TxID/WTxID")
	require.Equal(t, first.BlockHash, core.hash(t, protected))
	core.requireAbsent(t, txID)

	a, b, _, _ := prepareSDKPWARegtestAssetsWithClose(t, true)
	require.NotSame(t, f.a, a)
	require.NotSame(t, f.b, b)
	require.Equal(t, aAddr, a.GetWallet().GetAddress())
	require.Equal(t, bAddr, b.GetWallet().GetAddress())
	core.awaitTip(t, evidence)
	branches := proxyForkWindow(t, core, evidence, oldAnchor)
	proxyForkAssertCarrier(t, core, evidence, carrier, carrierID, sourcePoint)

	submit := &proxyColdBTCWatch{RoundTripper: http.DefaultTransport, txID: txID}
	watch := &proxyForkObserve{bitcoin: submit, window: branches}
	a.SetIndexerHttpClient(wallet.NewIndexerClient(f.indexer.Scheme, f.indexer.Host, "btc/regtest",
		&wallet.NetClient{Client: &http.Client{Timeout: 10 * time.Second, Transport: watch}}))
	attachRGB11RegtestWallet(t, a, f.network)
	requireE2EAccountWrite(t, a)
	require.Eventually(t, func() bool { return backup.checkReplica(a, before.AccountID, scope) == nil },
		rpcReadyTimeout, 200*time.Millisecond, "A must become ready under the exact original RGB backup despite the BTC fork")
	attachRGB11RegtestWallet(t, b, f.network)
	requireE2EAccountWrite(t, b)
	require.Eventually(t, func() bool {
		view, err := b.GetRGB11State()
		return err == nil && view != nil && view.SyncStatus == "idle"
	}, rpcReadyTimeout, 200*time.Millisecond, "B's normal cold check must permit its genuine receive on the replacement chain")
	require.Equal(t, rgb11RegtestStandardAmount, rgb11RegtestBalance(t, b, f.asset.AssetName))
	require.True(t, bytes.Equal(oldRaw, proxyColdCheckpoint(t, a)), "A has not adopted an unproved replacement anchor")
	proxyForkPendingEqual(t, a, aAddr, original, oldLocks)
	_, err = backup.checkCore(f.dkvs)
	require.NoError(t, err, "BTC branch change must not change the backed-up A RGB generation before ACK")
	require.NoError(t, backup.checkReplica(a, before.AccountID, scope))
	t.Log("proxy-fork phase=canonical_sibling same_confirmed_carrier=true old_window_matches=0")
	received, err := b.ReceiveRGB11ProxyConsignment(ctx, invoice.RequestID)
	require.NoError(t, err, "B must accept against the real replacement chain, not a synthetic ACK")
	require.True(t, received.AckPosted && received.AwaitingBroadcast)
	require.Equal(t, txID, received.TxID)
	require.NotNil(t, received.Receipt)
	require.Equal(t, "prepared", received.Receipt.Status)
	require.Equal(t, transferID, received.Receipt.TransferID)
	require.Equal(t, f.asset.ContractID, received.Receipt.ContractID)
	require.Equal(t, fileHash, received.Receipt.ConsignmentHash)
	obj, ok = relay.proxy.object(prepared.State.RecipientID)
	require.True(t, ok && obj.Ack != nil && *obj.Ack && obj.TxID == txID)
	// B can also poll ack.get to recover a lost response during Receive.
	// Count only subsequent reads, once that B call has fully returned.
	readsAfterReceiver := relay.reads.Load()
	watch.afterACK.Store(true)

	// Observe whole descending walks from the original A wallet monitor's
	// reorg detector only. Cold checks/other paths can query the same hashes.
	require.Eventually(t, func() bool {
		if watch.posts.Load() != 0 {
			return true
		}
		if watch.completed.Load() == 0 {
			return false
		}
		view, err := a.GetRGB11State()
		return err == nil && view != nil && view.SyncStatus == "reorging"
	}, rpcReadyTimeout, 200*time.Millisecond, "NOT_HIT: no complete real reorg detector walk with A's RGB scope visibly reorging")
	proxyForkAssertHeld(t, core, a, aAddr, original, oldLocks, oldRaw, watch)
	// A second completed detection, strictly after the first assertion,
	// proves the gate stays in effect across a subsequent actual monitor tick.
	firstPass := watch.completed.Load()
	require.Eventually(t, func() bool {
		return watch.completed.Load() > firstPass || watch.posts.Load() != 0
	}, rpcReadyTimeout, 200*time.Millisecond, "NOT_HIT: the next real A monitor fork detection was not observed")
	view, err := a.GetRGB11State()
	require.NoError(t, err)
	require.Equal(t, "reorging", view.SyncStatus)
	proxyForkAssertHeld(t, core, a, aAddr, original, oldLocks, oldRaw, watch)
	require.Equal(t, "settled", proxyColdTransfer(t, a, f.positiveTransferID).Status)
	require.Equal(t, first.BlockHash, core.confirmedTx(t, f.positiveID).BlockHash)
	require.Equal(t, rgb11RegtestStandardAmount, rgb11RegtestBalance(t, b, f.asset.AssetName))
	t.Logf("proxy-fork phase=protected_without_common_anchor real_ack_posted=true sender_read_positive_ack=%t fork_walks_after_ack=%d reserved=true broadcast_posts=0",
		relay.reads.Load() > readsAfterReceiver, watch.completed.Load())
}

func proxyForkAssertHeld(t *testing.T, core proxyForkCore, a *wallet.Manager, address string,
	pending *rgb11wallet.PendingTransfer, locks map[string]proxyForkLock, anchor []byte, watch *proxyForkObserve) {
	t.Helper()
	require.Zero(t, watch.posts.Load(), "the sender must not submit any Bitcoin transaction in the fork gate")
	require.Zero(t, watch.bitcoin.posts.Load(), "the original Proxy has no submission")
	core.requireAbsent(t, pending.State.WitnessTxID)
	require.True(t, bytes.Equal(anchor, proxyColdCheckpoint(t, a)), "no common anchor, so the old checkpoint must not be replaced")
	proxyForkPendingEqual(t, a, address, pending, locks)
}

type proxyForkCore struct {
	cli, conf, dir, port string
	esplora              string
}

func proxyForkRequireOwned(t *testing.T, endpoint *url.URL) proxyForkCore {
	t.Helper()
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"))
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"), "never invalidate blocks on an attached environment")
	require.Empty(t, os.Getenv("SAT20_REAL_SDK_WALLET_DIR"))
	runtime, err := filepath.EvalSymlinks(os.Getenv("SAT20_REAL_REGTEST_RUNTIME"))
	require.NoError(t, err)
	coreDir, err := filepath.EvalSymlinks(os.Getenv("SAT20_REAL_BITCOIN_DATADIR"))
	require.NoError(t, err)
	require.True(t, filepath.IsAbs(runtime) && filepath.Base(runtime) == "runtime")
	runDir := filepath.Dir(runtime)
	require.Equal(t, filepath.Join(runDir, "bitcoin"), coreDir)
	info, err := os.Stat(runDir)
	require.NoError(t, err)
	require.True(t, info.IsDir() && info.Mode().Perm() == 0o700, "require a private runner-owned group")
	manifestPath := filepath.Join(runDir, "manifest.json")
	manifestInfo, err := os.Lstat(manifestPath)
	require.NoError(t, err)
	require.True(t, manifestInfo.Mode().IsRegular() && manifestInfo.Mode().Perm() == 0o600)
	data, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	var manifest struct {
		Mode, Network, RunDirectory string
		RemoteServices, FakeL1      *bool
		ReadyAt                     string
		ClosedAt                    *string
		Ports                       struct{ BitcoinRPC, BitcoinP2P, IndexerHTTP, ElectrsHTTP int }
		Binaries                    struct{ BitcoinCli, Bitcoind string }
		Paths                       struct{ BitcoinData, CoreConfig, Runtime string }
		Processes                   []struct {
			PID     int
			LogPath string
			Command []string
			EndedAt *string
		}
	}
	require.NoError(t, json.Unmarshal(data, &manifest))
	require.Equal(t, "local-real-regtest", manifest.Mode)
	require.Equal(t, "regtest", manifest.Network)
	require.Equal(t, runDir, proxyForkLocalPath(t, manifest.RunDirectory))
	require.Equal(t, coreDir, proxyForkLocalPath(t, manifest.Paths.BitcoinData))
	require.Equal(t, runtime, proxyForkLocalPath(t, manifest.Paths.Runtime))
	require.NotEmpty(t, manifest.ReadyAt)
	require.Nil(t, manifest.ClosedAt, "the owned environment must still be live")
	cli := proxyForkLocalPath(t, manifest.Binaries.BitcoinCli)
	require.Equal(t, cli, proxyForkLocalPath(t, os.Getenv("SAT20_REAL_BITCOIN_CLI")))
	conf := filepath.Join(coreDir, "bitcoin.conf")
	require.Equal(t, conf, proxyForkLocalPath(t, manifest.Paths.CoreConfig))
	ownedCore := false
	for _, proc := range manifest.Processes {
		if proc.PID > 0 && proc.EndedAt == nil && filepath.Base(proc.LogPath) == "bitcoind.log" &&
			proxyForkLocalPath(t, proc.LogPath) == filepath.Join(runDir, "logs", "bitcoind.log") &&
			len(proc.Command) > 0 && proc.Command[0] == manifest.Binaries.Bitcoind &&
			containsString(proc.Command, "-regtest") &&
			containsString(proc.Command, "-conf="+manifest.Paths.CoreConfig) &&
			containsString(proc.Command, "-datadir="+manifest.Paths.BitcoinData) {
			ownedCore = true
		}
	}
	require.True(t, ownedCore, "the runner manifest must identify a live owned Core service")
	require.True(t, manifest.RemoteServices != nil && !*manifest.RemoteServices && manifest.FakeL1 != nil && !*manifest.FakeL1)
	require.Positive(t, manifest.Ports.BitcoinRPC)
	require.Positive(t, manifest.Ports.IndexerHTTP)
	require.Equal(t, strconv.Itoa(manifest.Ports.BitcoinRPC), os.Getenv("SAT20_REAL_BITCOIN_RPC_PORT"))
	ip := net.ParseIP(endpoint.Hostname())
	require.True(t, ip != nil && ip.IsLoopback() && endpoint.Scheme == "http" &&
		endpoint.User == nil && endpoint.RawQuery == "" && endpoint.Fragment == "")
	require.Equal(t, "/btc/regtest", strings.TrimRight(endpoint.Path, "/"))
	require.Equal(t, strconv.Itoa(manifest.Ports.IndexerHTTP), endpoint.Port())
	esplora, err := url.Parse(os.Getenv("SAT20_REAL_ESPLORA"))
	require.NoError(t, err)
	ip = net.ParseIP(esplora.Hostname())
	require.True(t, ip != nil && ip.IsLoopback() && esplora.Scheme == "http" &&
		esplora.User == nil && esplora.RawQuery == "" && esplora.Fragment == "")
	require.Positive(t, manifest.Ports.ElectrsHTTP)
	require.Equal(t, strconv.Itoa(manifest.Ports.ElectrsHTTP), esplora.Port())
	proxyForkRequireConf(t, conf, manifest.Ports.BitcoinRPC, manifest.Ports.BitcoinP2P)
	core := proxyForkCore{cli: cli, conf: conf, dir: coreDir, port: strconv.Itoa(manifest.Ports.BitcoinRPC), esplora: esplora.String()}
	var chain struct{ Chain string }
	require.NoError(t, json.Unmarshal(core.rpc(t, "getblockchaininfo"), &chain))
	require.Equal(t, "regtest", chain.Chain)
	require.Equal(t, btcchain.RegressionNetParams.GenesisHash.String(), core.hash(t, 0))
	var peers []struct{ Addr string }
	require.NoError(t, json.Unmarshal(core.rpc(t, "getpeerinfo"), &peers))
	var addrs []string
	for _, peer := range peers {
		addrs = append(addrs, peer.Addr)
	}
	require.True(t, realRegtestPeersAreLoopback(addrs), "never fork a Core node with external peers")
	return core
}

func proxyForkRequireConf(t *testing.T, conf string, rpc, p2p int) {
	t.Helper()
	info, err := os.Lstat(conf)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular() && info.Mode().Perm() == 0o600)
	raw, err := os.ReadFile(conf)
	require.NoError(t, err)
	// The runner writes precisely this private config. No include, auth-file
	// override, alternate endpoint, or other network may be loaded.
	template := "server=1\n[regtest]\nrest=1\ntxindex=1\nprune=0\ndnsseed=0\ndiscover=0\nupnp=0\nnatpmp=0\nlisten=1\n" +
		"bind=%s:%d\nport=%d\nrpcbind=127.0.0.1\nrpcallowip=127.0.0.1\nrpcport=%d\n%sfallbackfee=0.0001\ndaemon=0\nprinttoconsole=1\n"
	v4 := fmt.Sprintf(template, "127.0.0.1", p2p, p2p, rpc, "")
	v6 := fmt.Sprintf(template, "[::1]", p2p, p2p, rpc, "rpcbind=::1\nrpcallowip=::1/128\n")
	require.True(t, bytes.Equal(raw, []byte(v4)) || bytes.Equal(raw, []byte(v6)), "private Core config must match the owned runner")
}

func (c proxyForkCore) call(ctx context.Context, args ...string) ([]byte, error) {
	args = append([]string{"-conf=" + c.conf, "-datadir=" + c.dir, "-rpcconnect=127.0.0.1", "-rpcport=" + c.port, "-regtest"}, args...)
	return exec.CommandContext(ctx, c.cli, args...).CombinedOutput()
}

func (c proxyForkCore) rpc(t *testing.T, args ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), rpcReadyTimeout)
	defer cancel()
	out, err := c.call(ctx, args...)
	require.NoError(t, err, "owned Regtest RPC failed: %s", args[0])
	return out
}

func (c proxyForkCore) awaitTip(t *testing.T, indexer *wallet.IndexerClient) {
	t.Helper()
	height := c.height(t)
	hash := c.hash(t, height)
	client := &http.Client{Timeout: 3 * time.Second}
	require.Eventually(t, func() bool {
		if indexer.GetSyncHeight() != int(height) {
			return false
		}
		indexed, err := indexer.GetBlockHash(int(height))
		if err != nil || indexed != hash {
			return false
		}
		reply, err := client.Get(strings.TrimRight(c.esplora, "/") + "/blocks/tip/hash")
		if err != nil {
			return false
		}
		defer reply.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(reply.Body, 256))
		return err == nil && reply.StatusCode == http.StatusOK && strings.TrimSpace(string(raw)) == hash
	}, rpcReadyTimeout, 200*time.Millisecond, "both owned Bitcoin indexes must accept Core's exact active tip")
}

func (c proxyForkCore) mine(t *testing.T, indexer *wallet.IndexerClient, address string, blocks int) {
	t.Helper()
	var hashes []string
	require.NoError(t, json.Unmarshal(c.rpc(t, "generatetoaddress", strconv.Itoa(blocks), address), &hashes))
	require.Len(t, hashes, blocks)
	c.awaitTip(t, indexer)
}

func proxyForkLocalPath(t *testing.T, path string) string {
	t.Helper()
	require.True(t, filepath.IsAbs(path), "require an absolute path from the private runner")
	canonical, err := filepath.EvalSymlinks(path)
	require.NoError(t, err)
	return canonical
}

func proxyForkMoveCarrier(t *testing.T, core proxyForkCore, evidence *wallet.IndexerClient, a *wallet.Manager,
	asset rgb11RegtestNIA, miner string) (string, string) {
	t.Helper()
	ctx := t.Context()
	amount := strconv.FormatUint(rgb11RegtestNIAAmount-rgb11RegtestStandardAmount, 10)
	request, err := a.CreateRGB11Invoice(wallet.RGB11InvoiceRequest{
		Mode: "witness", TransportMode: "out-of-band", ContractID: asset.ContractID,
		AmountRaw: amount, WitnessVout: 1, Expiry: time.Now().Add(time.Hour).Unix(),
	})
	require.NoError(t, err)
	prepared, err := a.PrepareRGB11Transfer(ctx, wallet.RGB11SendRequest{
		Invoice: request.Invoice, FeeRate: 2, MinConfirmations: 1,
	})
	require.NoError(t, err)
	txID, err := a.BroadcastRGB11OutOfBand([]string{prepared.State.TransferID})
	require.NoError(t, err)
	require.Equal(t, prepared.TxID, txID)
	var pool []string
	require.NoError(t, json.Unmarshal(core.rpc(t, "getrawmempool"), &pool))
	require.Contains(t, pool, txID, "mine only the real SDK-submitted self transfer")
	core.mine(t, evidence, miner, 1)
	core.confirmedTx(t, txID)
	receipt, err := a.AcceptRGB11Consignment(ctx, request.RequestID, []byte(prepared.RecipientConsignment))
	require.NoError(t, err)
	require.Len(t, receipt.Allocations, 1)
	point := receipt.Allocations[0].OutPoint
	require.True(t, strings.HasPrefix(point, txID+":"), "use the exact confirmed self-send assignment")
	require.Eventually(t, func() bool {
		points, err := a.GetUtxosWithAssetForJS(a.GetWallet().GetAddress(), amount, asset.AssetName.String())
		return err == nil && len(points) == 1 && points[0] == point
	}, rpcReadyTimeout, 200*time.Millisecond, "the new real carrier must be the sole selectable asset input")
	return txID, point
}

func proxyForkAwaitAnchor(t *testing.T, a *wallet.Manager, height int64, hash string) (proxyForkAnchor, []byte) {
	t.Helper()
	store := proxyColdStore(t, a)
	read := func() (proxyForkAnchor, []byte, bool) {
		var observed proxyForkAnchor
		raw, err := store.LoadLocalMetadata("dev-regtest-l1-monitor-v1")
		valid := err == nil && json.Unmarshal(raw, &observed) == nil &&
			observed.Version == 1 && observed.Tip.Height == height && observed.Tip.Hash == hash
		return observed, raw, valid
	}
	require.Eventually(t, func() bool {
		_, _, valid := read()
		return valid
	}, rpcReadyTimeout, 200*time.Millisecond, "A's running monitor must advance the existing checkpoint; no manual refresh")
	anchor, raw, valid := read()
	require.True(t, valid)
	return anchor, raw
}

func (c proxyForkCore) height(t *testing.T) int64 {
	t.Helper()
	var height int64
	require.NoError(t, json.Unmarshal(c.rpc(t, "getblockcount"), &height))
	return height
}

func (c proxyForkCore) hash(t *testing.T, height int64) string {
	t.Helper()
	hash := strings.TrimSpace(string(c.rpc(t, "getblockhash", strconv.FormatInt(height, 10))))
	require.Len(t, hash, 64)
	return hash
}

func (c proxyForkCore) blockHeight(t *testing.T, hash string) int64 {
	t.Helper()
	var header struct{ Height int64 }
	require.NoError(t, json.Unmarshal(c.rpc(t, "getblockheader", hash, "true"), &header))
	return header.Height
}

func (c proxyForkCore) confirmedTx(t *testing.T, txID string) proxyForkTx {
	t.Helper()
	var tx proxyForkTx
	require.NoError(t, json.Unmarshal(c.rpc(t, "getrawtransaction", txID, "true"), &tx))
	require.Positive(t, tx.Confirmations)
	require.Len(t, tx.BlockHash, 64)
	require.Len(t, tx.WitnessHash, 64)
	require.NotEmpty(t, tx.Hex)
	return tx
}

func (c proxyForkCore) mineBlock(t *testing.T, output string, rawTxs []string) string {
	t.Helper()
	if rawTxs == nil {
		rawTxs = []string{}
	}
	encoded, err := json.Marshal(rawTxs)
	require.NoError(t, err)
	var mined struct{ Hash string }
	result := c.rpc(t, "generateblock", output, string(encoded))
	require.NoError(t, json.Unmarshal(result, &mined))
	require.Len(t, mined.Hash, 64)
	return mined.Hash
}

func (c proxyForkCore) requireAbsent(t *testing.T, txID string) {
	t.Helper()
	var mempool []string
	require.NoError(t, json.Unmarshal(c.rpc(t, "getrawmempool"), &mempool))
	require.NotContains(t, mempool, txID)
	// Core -5 for the never-submitted original; a CLI disconnect is not proof.
	ctx, cancel := context.WithTimeout(t.Context(), rpcReadyTimeout)
	defer cancel()
	out, err := c.call(ctx, "getrawtransaction", txID, "true")
	require.True(t, err != nil && bytes.Contains(out, []byte("error code: -5")) &&
		bytes.Contains(out, []byte("No such mempool or blockchain transaction")),
		"the owned Core must prove absence rather than report a transport failure")
}

func proxyForkAssertCarrier(t *testing.T, coreRPC proxyForkCore, evidence *wallet.IndexerClient, carrier proxyForkTx, txID, point string) {
	t.Helper()
	raw, err := hex.DecodeString(carrier.Hex)
	require.NoError(t, err)
	var decoded btcwire.MsgTx
	require.NoError(t, decoded.Deserialize(bytes.NewReader(raw)))
	require.Equal(t, txID, decoded.TxHash().String())
	require.Equal(t, carrier.WitnessHash, decoded.WitnessHash().String())
	outpoint, err := btcwire.NewOutPointFromString(point)
	require.NoError(t, err)
	require.Equal(t, txID, outpoint.Hash.String())
	require.Less(t, int(outpoint.Index), len(decoded.TxOut))
	original := decoded.TxOut[outpoint.Index]
	status, err := evidence.GetBitcoinTxStatus(txID)
	require.NoError(t, err)
	require.NotNil(t, status)
	require.True(t, status.Confirmed && status.BlockHash == carrier.BlockHash)
	utxo, err := evidence.GetBitcoinUTXOStatus(point)
	require.NoError(t, err)
	require.NotNil(t, utxo)
	require.True(t, utxo.Exists && utxo.Unspent && utxo.Confirmations > 0 &&
		utxo.Value == original.Value && utxo.PkScript == hex.EncodeToString(original.PkScript))
	var core struct{ Confirmations int }
	require.NoError(t, json.Unmarshal(coreRPC.rpc(t, "gettxout", txID, strconv.FormatUint(uint64(outpoint.Index), 10), "true"), &core))
	require.Positive(t, core.Confirmations, "Core also sees the exact carrier as unspent")
}

type proxyForkLock struct {
	reason string
	value  int64
}

func proxyForkLocks(t *testing.T, a *wallet.Manager, address string, pending *rgb11wallet.PendingTransfer) map[string]proxyForkLock {
	t.Helper()
	require.NotEmpty(t, pending.ReservationID)
	locks, err := a.GetLockedUtxoList(address)
	require.NoError(t, err)
	points := append([]string(nil), pending.State.InputOutPoints...)
	changeCount := 0
	for _, change := range pending.LocalChanges() {
		for _, seal := range change.Seals {
			points = append(points, fmt.Sprintf("%s:%d", pending.State.WitnessTxID, seal.Vout))
			changeCount++
		}
	}
	require.Positive(t, changeCount, "the ordinary partial transfer must have a protected RGB change output")
	rows := make(map[string]proxyForkLock, len(points))
	for _, point := range points {
		row := locks[point]
		require.True(t, row != nil && row.Owner == nil && row.ReservationID == pending.ReservationID,
			"each original input and change output must remain reserved")
		rows[point] = proxyForkLock{reason: row.Reason, value: row.Value}
	}
	return rows
}

func proxyForkPendingEqual(t *testing.T, a *wallet.Manager, address string, old *rgb11wallet.PendingTransfer, locks map[string]proxyForkLock) {
	t.Helper()
	now := proxyColdPending(t, a, old.State.TransferID)
	require.Equal(t, "relayed", now.State.Status)
	require.Equal(t, old.State.WitnessTxID, now.State.WitnessTxID)
	require.Equal(t, old.State.InputOutPoints, now.State.InputOutPoints)
	require.Equal(t, old.State.OutputOutPoints, now.State.OutputOutPoints)
	require.True(t, old.ReservationID == now.ReservationID && bytes.Equal(old.SignedTx, now.SignedTx) &&
		bytes.Equal(old.SignedPSBT, now.SignedPSBT) && bytes.Equal(old.RecipientConsignment, now.RecipientConsignment),
		"preserve the exact reserved unsigned payment and its consignment")
	require.True(t, maps.Equal(locks, proxyForkLocks(t, a, address, now)),
		"original lock kind, value and reserved outpoints must remain equal")
}

type proxyForkHeader struct {
	index int
	hash  string
}

func proxyForkWindow(t *testing.T, core proxyForkCore, indexer *wallet.IndexerClient, anchor proxyForkAnchor) map[string]proxyForkHeader {
	t.Helper()
	window := make(map[string]proxyForkHeader, len(anchor.Blocks))
	for i, block := range anchor.Blocks {
		canonical := core.hash(t, block.Height)
		indexed, err := indexer.GetBlockHash(int(block.Height))
		require.NoError(t, err)
		require.True(t, canonical == indexed && canonical != block.Hash, "Core and Indexer must agree that each old checkpoint hash was displaced")
		path := "/btc/regtest/btc/block/blockhash/" + strconv.FormatInt(block.Height, 10)
		window[path] = proxyForkHeader{index: i, hash: canonical}
	}
	return window
}

type proxyForkObserve struct {
	bitcoin  *proxyColdBTCWatch
	window   map[string]proxyForkHeader
	afterACK atomic.Bool
	posts    atomic.Int32

	mu        sync.Mutex
	inWalk    bool
	nextIndex int
	completed atomic.Uint32
}

func (o *proxyForkObserve) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost && (r.URL.Path == "/btc/regtest/v3/bitcoin/tx/broadcast" ||
		r.URL.Path == "/btc/regtest/btc/tx" || r.URL.Path == "/btc/regtest/btc/txs") {
		o.posts.Add(1)
	}
	header, inWindow := o.window[r.URL.Path]
	watchRead := r.Method == http.MethodGet && inWindow && o.afterACK.Load() && proxyForkMonitorDetect()
	reply, err := o.bitcoin.RoundTrip(r)
	if watchRead {
		if err != nil || reply.StatusCode != http.StatusOK {
			o.noteHeader(header.index, false)
		} else {
			reply.Body = &proxyForkRead{ReadCloser: reply.Body, expected: header, note: o.noteHeader}
		}
	}
	return reply, err
}

// This concrete Indexer is installed only on A. Require an actual call from
// the serial local monitor's native fork detector, not a cold carrier read,
// a second scope API, a test query, or scattered header reads.
func proxyForkMonitorDetect() bool {
	var pcs [64]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	detect, tick, scope := false, false, false
	for {
		frame, more := frames.Next()
		switch {
		case strings.HasSuffix(frame.Function, "/wallet.detectRGB11L1Reorg"):
			detect = true
		case strings.HasSuffix(frame.Function, "/wallet.(*rgb11Manager).handleL1MonitorTick"):
			tick = detect
		case strings.HasSuffix(frame.Function, "/wallet.(*Manager).monitorL1LocalState"):
			scope = tick
		}
		if !more {
			return scope
		}
	}
}

func (o *proxyForkObserve) noteHeader(index int, ok bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	switch {
	case !ok:
		o.inWalk = false
	case index == proxyForkBlocks-1:
		o.inWalk, o.nextIndex = true, index-1
	case !o.inWalk || index != o.nextIndex:
		o.inWalk = false
	case index == 0:
		o.completed.Add(1)
		o.inWalk = false
	default:
		o.nextIndex--
	}
}

// Observe the exact successful Indexer reply as the SDK already consumes it.
// The transport neither withholds nor alters chain evidence.
type proxyForkRead struct {
	io.ReadCloser
	expected proxyForkHeader
	note     func(int, bool)
	seen     bytes.Buffer
	rejected bool
	finished bool
}

func (r *proxyForkRead) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if r.seen.Len()+n > 4096 {
		r.rejected = true
	}
	if !r.rejected && n != 0 {
		_, _ = r.seen.Write(p[:n])
	}
	if err != nil && !r.finished {
		r.finished = true
		var reply indexerwire.BlockHashResp
		ok := err == io.EOF && !r.rejected && json.Unmarshal(r.seen.Bytes(), &reply) == nil &&
			reply.Code == 0 && reply.Data == r.expected.hash
		r.note(r.expected.index, ok)
	}
	return n, err
}
