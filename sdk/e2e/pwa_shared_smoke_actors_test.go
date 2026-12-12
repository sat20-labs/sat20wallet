//go:build pwa

package e2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerdb "github.com/sat20-labs/indexer/indexer/db"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	contractcommon "github.com/sat20-labs/satoshinet/contract"
	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	"github.com/stretchr/testify/require"
)

// Only the public, verified synthetic chain and SDK-store observations are
// serialized. Browser credentials are derived again only inside the Go case.
type pwaSharedActorWallet struct {
	IdentityHash   string `json:"identityHash"`
	StoreScopeHash string `json:"storeScopeHash"`
	StoreDigest    string `json:"storeDigest"`
}

type pwaSharedActorFund struct {
	Chain             string `json:"chain"`
	TxID              string `json:"txid"`
	Vout              uint32 `json:"vout"`
	Sats              int64  `json:"sats"`
	BlockHash         string `json:"blockHash"`
	OwnerIdentityHash string `json:"ownerIdentityHash"`
}

type pwaSharedActorProof struct {
	RoundID         string                 `json:"roundId"`
	OwnerID         string                 `json:"ownerId"`
	Journey         string                 `json:"journey"`
	ActorID         string                 `json:"actorId"`
	Network         string                 `json:"network"`
	Wallets         []pwaSharedActorWallet `json:"wallets"`
	OriginalFunding []pwaSharedActorFund   `json:"originalFunding"`
}

type pwaSharedActorDisk struct {
	RunNonce   string
	SourceHash string
	AnchorA0   string
	Proof      pwaSharedActorProof
}

type pwaSharedActors struct {
	AnchorA0 string
	Owner    map[string]string
	Peer     map[string]string
	Proof    json.RawMessage
}

type pwaSharedActorRef struct {
	RoundID         string `json:"roundId"`
	OwnerID         string `json:"ownerId"`
	Journey         string `json:"journey"`
	ActorID         string `json:"actorId"`
	StoreScope      string `json:"storeScope"`
	StoreSnapshot   string `json:"storeSnapshot"`
	OriginalFunding string `json:"originalFunding"`
}

func pwaSharedActorJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(value)
	require.True(t, err == nil, "could not encode public shared actor evidence")
	return b
}

func pwaSharedActorDigest(t *testing.T, value any) string {
	t.Helper()
	return pwaSharedHash(string(pwaSharedActorJSON(t, value)))
}

func pwaSharedActorDir(t *testing.T, req *pwaSharedSmokeReq, create bool) string {
	t.Helper()
	require.NotNil(t, req)
	require.Contains(t, []string{"account", "btc-send", pwaRuneOpenJourney}, req.Journey)
	require.Equal(t, req.Header.StageID, req.Journey)
	pwaSharedPath(t, req.Runtime, 0700, true)
	base := filepath.Join(req.Runtime, "shared-smoke-actors")
	dir := filepath.Join(base, req.Journey)
	if create {
		err := os.Mkdir(base, 0700)
		require.True(t, err == nil || os.IsExist(err), "could not create the shared actor root")
		pwaSharedPath(t, base, 0700, true)
		require.NoError(t, os.Mkdir(dir, 0700), "refuse to repeat or overwrite actor preparation")
	}
	pwaSharedPath(t, base, 0700, true)
	pwaSharedPath(t, dir, 0700, true)
	return dir
}

func pwaSharedFixedActor(t *testing.T, mgr *wallet.Manager, who string) map[string]string {
	t.Helper()
	require.NotNil(t, mgr.GetWallet())
	require.Zero(t, mgr.GetCurrentAccountId())
	seed := readSDKPWARegtestMnemonics(t)[who]
	key := wallet.NewInternalWalletWithMnemonic(seed, "", wallet.GetChainParam())
	require.NotNil(t, key)
	addr := mgr.GetWallet().GetAddress()
	require.True(t, key.GetAddress() == addr && strings.HasPrefix(addr, "bcrt1"), "fixed actor is not its original Regtest root")
	script, err := wallet.GetPkScriptFromAddress(addr)
	require.NoError(t, err)
	return map[string]string{"role": who, "mnemonic": seed, "address": addr,
		"password": "regtest-acceptance-only", "pk_script": hex.EncodeToString(script)}
}

func pwaSharedBtcWallet(t *testing.T, req *pwaSharedSmokeReq, network *realSatoshiNet, dir, role string, create bool) (
	*wallet.Manager, map[string]string, string, func()) {
	t.Helper()
	require.Contains(t, []string{"sender", "recipient"}, role)
	actor := sdkPWARegtestSyntheticIdentity(t, "shared-btc-"+req.Header.RunNonce+"-"+role)
	return pwaSharedLaneWallet(t, network, dir, role, actor, create)
}

func pwaSharedLaneWallet(t *testing.T, network *realSatoshiNet, dir, role string, actor map[string]string, create bool) (
	*wallet.Manager, map[string]string, string, func()) {
	t.Helper()
	require.Contains(t, []string{"sender", "recipient", "minter"}, role)
	path := filepath.Join(dir, role)
	if create {
		require.NoError(t, os.Mkdir(path, 0700), "never reopen a wallet while preparing a fresh actor")
	}
	pwaSharedPath(t, path, 0700, true)
	l1, err := url.Parse(os.Getenv("SAT20_REAL_L1_INDEXER"))
	require.NoError(t, err)
	l2URL, err := network.Core.IndexerURL("regtest")
	require.NoError(t, err)
	l2, err := url.Parse(l2URL)
	require.NoError(t, err)
	require.True(t, l1.Scheme == "http" && l1.Hostname() == "127.0.0.1" && l1.Port() != "" &&
		l1.Path == "/btc/regtest" && l1.User == nil && l1.RawQuery == "" && l1.Fragment == "")
	require.True(t, l2.Scheme == "http" && l2.Hostname() == "127.0.0.1" && l2.Port() != "" && l2.Path == "/regtest")
	cfg := &sdkcommon.Config{Env: "dev", Chain: "regtest", Mode: "client",
		Peers: []string{"b@" + network.Bootstrap.nodePubKey + "@http://" + network.Bootstrap.stpAddr + "/regtest",
			"s@" + network.Core.nodePubKey + "@http://" + network.Core.stpAddr + "/regtest"},
		IndexerL1: &sdkcommon.Indexer{Scheme: "http", Host: l1.Host, Proxy: "btc/regtest"},
		IndexerL2: &sdkcommon.Indexer{Scheme: "http", Host: l2.Host, Proxy: "regtest"}}
	db := indexerdb.NewKVDB(path)
	require.NotNil(t, db)
	mgr := wallet.NewManager(cfg, db)
	require.NotNil(t, mgr)
	closed := false
	closeWallet := func() {
		if closed {
			return
		}
		closed = true
		mgr.Close()
		require.NoError(t, db.Close())
	}
	t.Cleanup(closeWallet)
	if create {
		require.Empty(t, mgr.GetWalletCatalog())
		_, err = mgr.ImportWallet(actor["mnemonic"], actor["password"])
	} else {
		require.Len(t, mgr.GetWalletCatalog(), 1)
		_, err = mgr.UnlockWallet(actor["password"])
	}
	require.True(t, err == nil, "could not select the actual independent BTC wallet")
	require.True(t, mgr.GetWallet() != nil && mgr.GetWallet().GetAddress() == actor["address"] &&
		mgr.GetCurrentAccountId() == 0, "shared BTC wallet differs from its original round-scoped identity")
	return mgr, actor, path, closeWallet
}

func pwaSharedWalletProof(t *testing.T, mgr *wallet.Manager, path string, actor map[string]string) pwaSharedActorWallet {
	t.Helper()
	dir := pwaSharedPath(t, path, 0700, true)
	info, ok := dir.Sys().(*syscall.Stat_t)
	require.True(t, ok)
	snapshot, err := mgr.GetWalletCatalogSnapshot()
	require.True(t, err == nil && snapshot.RootAccountID != "" && snapshot.CurrentAccountIndex == 0)
	require.Len(t, snapshot.Wallets, 1)
	root := snapshot.Wallets[0]
	require.Equal(t, root.ID, snapshot.CurrentWalletID)
	require.True(t, len(root.Accounts) != 0 && root.Accounts[0].Index == 0 &&
		root.Accounts[0].Address == actor["address"] && root.Accounts[0].PubKey != "",
		"opened wallet catalog must prove the exact actor's root address")
	return pwaSharedActorWallet{
		IdentityHash:   pwaSharedActorDigest(t, []string{"regtest", snapshot.RootAccountID, root.Accounts[0].PubKey, actor["address"]}),
		StoreScopeHash: pwaSharedActorDigest(t, []any{path, info.Dev, info.Ino}),
		StoreDigest:    pwaSharedActorDigest(t, snapshot),
	}
}

func pwaSharedActorBTC(t *testing.T, args ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	data, err := runRegtestCLI(ctx, os.Getenv("SAT20_REAL_BITCOIN_CLI"), os.Getenv("SAT20_REAL_BITCOIN_DATADIR"),
		os.Getenv("SAT20_REAL_BITCOIN_RPC_PORT"), args...)
	require.True(t, err == nil, "owned Bitcoin actor proof failed: %s", args[0])
	return data
}

func pwaSharedFundHistory(t *testing.T, coin pwaSharedActorFund, script string) {
	t.Helper()
	require.True(t, coin.Chain == "btc" && pwaSharedValidHash(coin.TxID) &&
		coin.Sats > 0 && pwaSharedValidHash(coin.BlockHash), "invalid original actor funding coordinates")
	var tx struct {
		TxID          string
		BlockHash     string
		Confirmations int64
		Hex           string
	}
	require.True(t, json.Unmarshal(pwaSharedActorBTC(t, "getrawtransaction", coin.TxID, "true"), &tx) == nil &&
		tx.TxID == coin.TxID && tx.BlockHash == coin.BlockHash && tx.Confirmations > 0,
		"the original actor funding must remain in confirmed Bitcoin history")
	raw, err := hex.DecodeString(tx.Hex)
	require.NoError(t, err)
	buf := bytes.NewReader(raw)
	var decoded wire.MsgTx
	require.True(t, decoded.Deserialize(buf) == nil && buf.Len() == 0 && decoded.TxID() == coin.TxID &&
		uint64(coin.Vout) < uint64(len(decoded.TxOut)), "original actor funding transaction bytes did not match")
	out := decoded.TxOut[coin.Vout]
	require.True(t, out.Value == coin.Sats && hex.EncodeToString(out.PkScript) == script,
		"confirmed funding must belong to this actor's exact amount and script")
}

func pwaSharedFunds(t *testing.T, mgr *wallet.Manager, actor map[string]string, who pwaSharedActorWallet,
	asset *indexer.AssetName, expectedTxID string) []pwaSharedActorFund {
	t.Helper()
	lookup, ok := mgr.GetIndexerClient().(interface {
		GetBitcoinUTXOStatus(string) (*indexerwire.BitcoinUTXOStatus, error)
	})
	require.True(t, ok, "actor proofs must use the real Bitcoin indexer")
	rows := mgr.GetIndexerClient().GetUtxoListWithTicker(actor["address"], asset)
	out := make([]pwaSharedActorFund, 0)
	for _, row := range rows {
		if row == nil || row.Value <= 0 || mgr.IsLocked(actor["address"], row.OutPoint) {
			continue
		}
		txID, text, ok := strings.Cut(row.OutPoint, ":")
		if !ok || !pwaSharedValidHash(txID) || expectedTxID != "" && txID != expectedTxID {
			continue
		}
		vout, err := strconv.ParseUint(text, 10, 32)
		require.NoError(t, err)
		status, err := lookup.GetBitcoinUTXOStatus(row.OutPoint)
		if err != nil || status == nil || !status.Exists || !status.Unspent || status.Confirmations <= 0 {
			continue
		}
		require.True(t, status.Outpoint == row.OutPoint && status.Value == row.Value && status.PkScript == actor["pk_script"])
		indexed, err := mgr.GetIndexerClient().GetTxOutput(row.OutPoint)
		require.True(t, err == nil && indexed != nil && indexed.OutPointStr == row.OutPoint &&
			indexed.OutValue.Value == status.Value && hex.EncodeToString(indexed.OutValue.PkScript) == actor["pk_script"],
			"the real index must attest the exact actor funding script and amount")
		if *asset == indexer.ASSET_PLAIN_SAT {
			if len(indexed.Assets) != 0 {
				continue
			}
		} else {
			require.True(t, slices.ContainsFunc(indexed.Assets, func(a indexer.AssetInfo) bool {
				return a.Name == *asset && a.Amount.Sign() > 0
			}), "the exact originally indexed output must carry the requested asset")
		}
		coin := pwaSharedActorFund{"btc", txID, uint32(vout), row.Value, status.BlockHash, who.IdentityHash}
		pwaSharedFundHistory(t, coin, actor["pk_script"])
		out = append(out, coin)
		if expectedTxID == "" {
			// The account lane needs a single proven, distinct output, not a
			// dump of the fixed wallet's full funding inventory.
			break
		}
	}
	require.NotEmpty(t, out, "the original actor has no separately confirmed funding for the requested asset")
	return out
}

func pwaSharedActorProofOf(req *pwaSharedSmokeReq) pwaSharedActorProof {
	h := req.Header
	return pwaSharedActorProof{RoundID: h.RoundID, OwnerID: h.OwnerID, Journey: req.Journey,
		ActorID: "shared-" + req.Journey + "-" + h.RunNonce[:16], Network: "regtest"}
}

func pwaSharedActorSummary(t *testing.T, p pwaSharedActorProof) pwaSharedActorRef {
	t.Helper()
	wallets := slices.Clone(p.Wallets)
	slices.SortFunc(wallets, func(a, b pwaSharedActorWallet) int { return strings.Compare(a.StoreScopeHash, b.StoreScopeHash) })
	var scope []string
	var state [][2]string
	for _, w := range wallets {
		scope = append(scope, w.StoreScopeHash)
		state = append(state, [2]string{w.StoreScopeHash, w.StoreDigest})
	}
	type ordered struct{ id, digest string }
	var funds []ordered
	for _, c := range p.OriginalFunding {
		funds = append(funds, ordered{pwaSharedActorDigest(t, []any{c.Chain, c.TxID, c.Vout}),
			pwaSharedActorDigest(t, []any{c.Chain, c.TxID, c.Vout, c.Sats, c.BlockHash, c.OwnerIdentityHash})})
	}
	slices.SortFunc(funds, func(a, b ordered) int { return strings.Compare(a.id, b.id) })
	var fundDigests []string
	for _, f := range funds {
		fundDigests = append(fundDigests, f.digest)
	}
	return pwaSharedActorRef{p.RoundID, p.OwnerID, p.Journey, p.ActorID,
		pwaSharedActorDigest(t, scope), pwaSharedActorDigest(t, state), pwaSharedActorDigest(t, fundDigests)}
}

func pwaSharedPaidActor(t *testing.T, source *wallet.Manager) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), rpcReadyTimeout)
	defer cancel()
	require.NoError(t, source.SyncAccountManagementState(ctx), "read the original account profile from real DKVS")
	st := source.GetAccountManagementStatus()
	require.True(t, st.Active && st.RecoveryConfigured && st.StorageMode == wallet.AccountStoragePaid && st.PublicLocator != "",
		"the original A0 paid/DKVS preparation must already have completed on this same Regtest")
	assertRGB11RegtestAutopayReady(t, source)
}

// Only the original A0 part of the reviewed native paid fixture. Channel
// funding, SGAS, activation and DKVS all run through their existing paths.
// No RGB issuance, transfer or second paid account is part of this setup.
func prepPWASharedPaidA0(t *testing.T, source *wallet.Manager, network *realSatoshiNet, mine func(string, int)) {
	t.Helper()
	attachRGB11RegtestWallet(t, source, network)
	before := source.GetAccountManagementStatus()
	if before.StorageMode == wallet.AccountStoragePaid {
		pwaSharedPaidActor(t, source)
		return
	}
	defaults := dkvsindexer.NetworkDefaultsForParams(wallet.GetChainParam_SatsNet())
	require.True(t, defaults.Enabled && defaults.AutopayDeployNonce == 8888 &&
		defaults.AutopayDeployer == source.GetWallet().GetAddress(), "only the fixed A0 may prepare the real AUTOPAY profile")
	height := rgb11RegtestCoreHeight(t, network)
	fee := func(base int64) int64 {
		n, err := contractcommon.GasFeeAtHeight(base, height)
		require.NoError(t, err)
		require.Positive(t, n)
		return n
	}
	trigger, result := fee(contractcommon.TriggerBaseGas), fee(contractcommon.ResultBaseGas)
	invoke, deploy := fee(contractcommon.InvokeBaseGas), fee(contractcommon.DeployBaseGas)
	perSettlement := trigger + result
	gasQuote := int64(rgb11RegtestGasSettlements) * perSettlement
	channel := ensureRGB11RegtestChannel(t, source, network, mine)
	ensureRGB11RegtestAccountManagement(t, source)
	if !source.GetAccountManagementStatus().RecoveryConfigured {
		a, err := source.ConfirmAccountStorage(wallet.AccountStorageTemporary, 100)
		require.NoError(t, err)
		ensureRGB11RegtestRecoveryPackage(t, source, a)
		requireE2EFirstBackup(t, source)
	}
	a, needsPayment := reusableRGB11RegtestPaidStorage(t, source)
	raw, err := source.QueryContract(&wallet.ContractQueryRequest{
		Query: wallet.ContractQueryState, Contract: defaults.AutopayContract,
	})
	require.NoError(t, err)
	var info struct{ Details struct{ Exists *bool } }
	require.True(t, json.Unmarshal([]byte(raw), &info) == nil, "cannot establish the real AUTOPAY contract state")
	needsDeploy := info.Details.Exists != nil && !*info.Details.Exists
	needGas := true
	if !needsDeploy {
		state, decodeErr := dkvsindexer.DecodeAutopayContractState([]byte(raw), defaults.AutopayContract)
		require.NoError(t, decodeErr)
		require.NotNil(t, state)
		if state.GasBalance != "" {
			balance, ok := new(big.Rat).SetString(state.GasBalance)
			require.True(t, ok && balance.IsInt() && balance.Num().IsInt64())
			if balance.Sign() > 0 {
				gasQuote = balance.Num().Int64()
				require.GreaterOrEqual(t, gasQuote, perSettlement, "do not implicitly refinance an exhausted original reserve")
				needGas = false
			}
		}
	}
	target := int64(0)
	if needsDeploy {
		target += deploy + result
	}
	if needGas {
		target += gasQuote + invoke + result
	}
	if target > 0 {
		ensureRGB11RegtestSgas(t, source, channel, network, mine, target)
	}
	ensureRGB11RegtestAutopay(t, source, network, defaults, gasQuote, perSettlement, !needsDeploy && !needGas)
	if needsPayment {
		target = rgb11RegtestPaidStorageCost(t, source) + invoke + result
		ensureRGB11RegtestSgas(t, source, channel, network, mine, target)
		a = confirmRGB11RegtestPaidStorage(t, source, source, network)
	}
	require.NotNil(t, a)
	ensureRGB11RegtestRecoveryPackage(t, source, a)
	requireE2EFirstBackup(t, source)
	pwaSharedPaidActor(t, source)
}

// Called once by the original Prepare stage after its chain proof. It claims
// only a dedicated actor subdirectory inside this same owned runtime.
func preparePWASharedActors(t *testing.T, req *pwaSharedSmokeReq, network *realSatoshiNet,
	ordinary1, ordinary2 *wallet.Manager, mine func(string, int)) json.RawMessage {
	t.Helper()
	require.Equal(t, "prepare", req.Header.Mode)
	if req.Journey == pwaRuneOpenJourney {
		return preparePWARuneActors(t, req, network, ordinary1, ordinary2, mine)
	}
	dir := pwaSharedActorDir(t, req, true)
	a0 := pwaSharedFixedActor(t, ordinary1, "ordinary-1")
	p := pwaSharedActorProofOf(req)
	plain := &indexer.ASSET_PLAIN_SAT
	if req.Journey == "account" {
		prepPWASharedPaidA0(t, ordinary1, network, mine)
		prepareSDKPWARegtestAccountUsageFunding(t, ordinary1, network, mine)
		proof := pwaSharedWalletProof(t, ordinary1, filepath.Join(req.Runtime, "wallets", "ordinary-1"), a0)
		p.Wallets = append(p.Wallets, proof)
		p.OriginalFunding = pwaSharedFunds(t, ordinary1, a0, proof, plain, "")
	} else {
		sender, from, senderDir, closeSender := pwaSharedBtcWallet(t, req, network, dir, "sender", true)
		receiver, to, receiverDir, closeReceiver := pwaSharedBtcWallet(t, req, network, dir, "recipient", true)
		require.True(t, a0["address"] != from["address"] && a0["address"] != to["address"] &&
			from["address"] != to["address"] && to["address"] != ordinary2.GetWallet().GetAddress() &&
			from["address"] != ordinary2.GetWallet().GetAddress(), "BTC business actors must not reuse A0 or B0")
		attachRGB11RegtestWallet(t, ordinary1, network)
		requireE2EAccountWrite(t, ordinary1)
		require.Empty(t, ordinary1.GetIndexerClient().GetUtxoListWithTicker(from["address"], plain))
		require.Empty(t, ordinary1.GetIndexerClient().GetUtxoListWithTicker(to["address"], plain))
		ps := pwaSharedWalletProof(t, sender, senderDir, from)
		pr := pwaSharedWalletProof(t, receiver, receiverDir, to)
		p.Wallets = append(p.Wallets, ps, pr)
		const count, piece = 8, int64(1_000_000)
		// One real A1 coinbase funds both actors. Keep A0's paid funds untouched.
		txID := fundRegtestPlainCoins(t, ordinary1, sender, receiver, count, count, piece, 2_000, 2, mine)
		require.True(t, pwaSharedValidHash(txID), "new actors must receive a confirmed funding transaction")
		for _, actor := range []struct {
			wallet *wallet.Manager
			data   map[string]string
			proof  pwaSharedActorWallet
		}{{sender, from, ps}, {receiver, to, pr}} {
			coins := pwaSharedFunds(t, actor.wallet, actor.data, actor.proof, plain, txID)
			require.Len(t, coins, count)
			for _, coin := range coins {
				require.Equal(t, piece, coin.Sats)
			}
			p.OriginalFunding = append(p.OriginalFunding, coins...)
		}
		attachRGB11RegtestWallet(t, sender, network)
		requireE2EAccountWrite(t, sender)
		prepareSDKPWARegtestORDXSendAsset(t, sender, mine)
		ordx := indexer.NewAssetNameFromString("ordx:f:pwapos")
		require.NotNil(t, ordx)
		p.OriginalFunding = append(p.OriginalFunding, pwaSharedFunds(t, sender, from, ps, ordx, "")...)
		// Re-read the real catalogs after setup; authority is the persisted
		// SDK store, not the deterministic test-identity generator.
		p.Wallets[0] = pwaSharedWalletProof(t, sender, senderDir, from)
		p.Wallets[1] = pwaSharedWalletProof(t, receiver, receiverDir, to)
		require.Equal(t, ps.IdentityHash, p.Wallets[0].IdentityHash)
		require.Equal(t, pr.IdentityHash, p.Wallets[1].IdentityHash)
		closeReceiver()
		closeSender()
	}
	descriptor := pwaSharedActorDisk{req.Header.RunNonce, req.Header.SourceHash, a0["address"], p}
	fd, err := os.OpenFile(filepath.Join(dir, "actor.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	require.NoError(t, err)
	writeErr := json.NewEncoder(fd).Encode(descriptor)
	syncErr, closeErr := fd.Sync(), fd.Close()
	require.NoError(t, writeErr)
	require.NoError(t, syncErr)
	require.NoError(t, closeErr)
	return pwaSharedActorJSON(t, p)
}

// Recover only our exact already-prepared actors. Reopening the native stores
// does not claim browser IndexedDB continuity (each browser context is real).
func loadPWASharedActors(t *testing.T, req *pwaSharedSmokeReq, network *realSatoshiNet,
	ordinary1, ordinary2 *wallet.Manager) pwaSharedActors {
	t.Helper()
	return samplePWASharedActors(t, req, network, ordinary1, ordinary2, false)
}

func observePWASharedActors(t *testing.T, req *pwaSharedSmokeReq, network *realSatoshiNet,
	ordinary1, ordinary2 *wallet.Manager) json.RawMessage {
	t.Helper()
	return samplePWASharedActors(t, req, network, ordinary1, ordinary2, true).Proof
}

func samplePWASharedActors(t *testing.T, req *pwaSharedSmokeReq, network *realSatoshiNet,
	ordinary1, ordinary2 *wallet.Manager, after bool) pwaSharedActors {
	t.Helper()
	require.Equal(t, "case", req.Header.Mode)
	dir := pwaSharedActorDir(t, req, false)
	path := filepath.Join(dir, "actor.json")
	meta := pwaSharedPath(t, path, 0600, false)
	require.True(t, meta.Size() > 0 && meta.Size() < 256*1024)
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	require.NoError(t, err)
	defer file.Close()
	opened, err := file.Stat()
	require.NoError(t, err)
	require.True(t, os.SameFile(meta, opened))
	decoder := json.NewDecoder(io.LimitReader(file, 256*1024))
	decoder.DisallowUnknownFields()
	var disk pwaSharedActorDisk
	require.True(t, decoder.Decode(&disk) == nil && decoder.Decode(new(json.RawMessage)) == io.EOF)
	end, err := file.Stat()
	require.True(t, err == nil && opened.Size() == end.Size() && opened.ModTime() == end.ModTime() &&
		disk.RunNonce == req.Header.RunNonce && disk.SourceHash == req.Header.SourceHash, "private actor proof changed while reading")
	a0 := pwaSharedFixedActor(t, ordinary1, "ordinary-1")
	require.True(t, disk.AnchorA0 == a0["address"], "business actors may not replace original H2 provenance")
	p := pwaSharedActorProofOf(req)
	roles := pwaSharedActors{AnchorA0: a0["address"]}
	scripts := make(map[string]string)
	if req.Journey == "account" {
		attachRGB11RegtestWallet(t, ordinary1, network)
		pwaSharedPaidActor(t, ordinary1)
		w := pwaSharedWalletProof(t, ordinary1, filepath.Join(req.Runtime, "wallets", "ordinary-1"), a0)
		p.Wallets = append(p.Wallets, w)
		scripts[w.IdentityHash] = a0["pk_script"]
		roles.Owner, roles.Peer = a0, pwaSharedFixedActor(t, ordinary2, "ordinary-2")
		// Preserve the fixed usage case's existing browser-local password.
		roles.Owner["password"], roles.Peer["password"] = "123456", "123456"
	} else {
		sender, from, sDir, closeSender := pwaSharedBtcWallet(t, req, network, dir, "sender", false)
		receiver, to, rDir, closeReceiver := pwaSharedBtcWallet(t, req, network, dir, "recipient", false)
		ws, wr := pwaSharedWalletProof(t, sender, sDir, from), pwaSharedWalletProof(t, receiver, rDir, to)
		require.True(t, from["address"] != a0["address"] && to["address"] != a0["address"] &&
			from["address"] != to["address"] && ws.IdentityHash != wr.IdentityHash &&
			from["address"] != ordinary2.GetWallet().GetAddress() && to["address"] != ordinary2.GetWallet().GetAddress())
		if !after {
			pwaSharedFunds(t, sender, from, ws, &indexer.ASSET_PLAIN_SAT, "")
			pwaSharedFunds(t, receiver, to, wr, &indexer.ASSET_PLAIN_SAT, "")
			ordx := indexer.NewAssetNameFromString("ordx:f:pwapos")
			require.NotNil(t, ordx)
			pwaSharedFunds(t, sender, from, ws, ordx, "")
			balance := sender.GetAssetBalance("", ordx)
			require.True(t, balance != nil && balance.Int64() >= 1200, "the BTC actor lacks the required confirmed ORDX")
		}
		p.Wallets = append(p.Wallets, ws, wr)
		scripts[ws.IdentityHash], scripts[wr.IdentityHash] = from["pk_script"], to["pk_script"]
		roles.Owner, roles.Peer = from, to
		closeReceiver()
		closeSender()
	}
	require.True(t, len(disk.Proof.OriginalFunding) > 0 && len(disk.Proof.OriginalFunding) <= 64)
	seen := make(map[string]bool)
	for _, coin := range disk.Proof.OriginalFunding {
		script, ok := scripts[coin.OwnerIdentityHash]
		point := coin.TxID + ":" + strconv.FormatUint(uint64(coin.Vout), 10)
		require.True(t, ok && !seen[point], "funding must bind to exactly one prepared actor")
		seen[point] = true
		pwaSharedFundHistory(t, coin, script)
		p.OriginalFunding = append(p.OriginalFunding, coin)
	}
	var ref pwaSharedActorRef
	d := json.NewDecoder(bytes.NewReader(req.Actor))
	d.DisallowUnknownFields()
	require.True(t, d.Decode(&ref) == nil && d.Decode(new(json.RawMessage)) == io.EOF)
	require.True(t, ref == pwaSharedActorSummary(t, disk.Proof), "request does not describe the prepared actor")
	observed := pwaSharedActorSummary(t, p)
	if after {
		// A real account edit can change the catalog; neither identity nor
		// original canonical funding may change with that observation.
		observed.StoreSnapshot = ref.StoreSnapshot
	}
	require.True(t, ref == observed, "scope, opened catalog or original funding differs from the prepared actor")
	roles.Proof = pwaSharedActorJSON(t, p)
	return roles
}

// Only the native caller that already validated its case scope may issue this
// early receipt. It describes an owned log, never a browser verdict.
func admitPWASharedBrowser(t *testing.T, req *pwaSharedSmokeReq, group string, log *os.File) {
	t.Helper()
	require.Equal(t, "case", req.Header.Mode)
	require.Equal(t, req.BrowserLogGroup, group)
	logPath := log.Name()
	require.Equal(t, req.EvidenceDir, filepath.Dir(logPath))
	name := filepath.Base(logPath)
	require.True(t, strings.HasPrefix(name, "pwa-"+group+"-") && strings.HasSuffix(name, ".jsonl"))
	meta := pwaSharedPath(t, logPath, 0600, false)
	opened, err := log.Stat()
	require.NoError(t, err)
	require.True(t, os.SameFile(meta, opened) && opened.Size() == 0, "admission must describe the actual newly opened browser log")
	var ref pwaSharedActorRef
	require.True(t, json.Unmarshal(req.Actor, &ref) == nil && pwaSharedValidHash(ref.StoreScope))
	h := req.Header
	report := map[string]string{"roundId": h.RoundID, "ownerId": h.OwnerID, "runNonce": h.RunNonce,
		"stepNonce": h.StepNonce, "stageId": h.StageID, "goTest": h.GoTest, "actorStoreScope": ref.StoreScope,
		"sourceHash": h.SourceHash, "artifactHash": h.ArtifactHash, "browserLogName": name}
	fd, err := os.OpenFile(filepath.Join(req.EvidenceDir, "browser-admission.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	require.NoError(t, err)
	writeErr := json.NewEncoder(fd).Encode(report)
	syncErr, closeErr := fd.Sync(), fd.Close()
	require.NoError(t, writeErr)
	require.NoError(t, syncErr)
	require.NoError(t, closeErr)
}

// The original launcher and both leaf sets run unmodified. Only its own log
// destination and the prelaunch proof are special in these two opt-in cases.
func runPWASharedBrowser(t *testing.T, req *pwaSharedSmokeReq, seal *pwaSharedSeal, network *realSatoshiNet,
	pwa, config, fixture, group string, cases []string, selector ...string) {
	t.Helper()
	require.Equal(t, req.BrowserLogGroup, group)
	log, runErr := execPWARegtestBrowserHook(t, pwa, config, fixture, req.EvidenceDir, group, cases,
		func(file *os.File) { admitPWASharedBrowser(t, req, group, file) }, selector...)
	if runErr != nil {
		// A failed launch or exit does not prove that the browser released
		// its resources. Retain the exact error and admission, but neither
		// reopen native wallets nor publish a final receipt in this case.
		t.Errorf("regtest %s PWA runner failed: %v; private JSON log: %s", group, runErr, log)
		return
	}
	// Reopen the same native stores after the original browser process
	// has exited. The role is attested by the actual store and chain,
	// not by the original request or the browser fixture.
	a, b, _, closeWallet := prepareSDKPWARegtestAssetsWithClose(t, true)
	seal.actor = observePWASharedActors(t, req, network, a, b)
	require.True(t, len(seal.actor) > 0 && json.Valid(seal.actor), "native actor readback is required")
	closeWallet(a)
	closeWallet(b)
	seal.observe(t, req, network)
}
