//go:build pwa

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/indexer/indexer/runes/runestone"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	satsindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/stretchr/testify/require"
)

const pwaRuneOpenFeature = "mint-runes-open"
const pwaRuneOpenCase = "Mint PWA: Runes open terms etch and mint confirm on Bitcoin and survive reload"
const pwaRuneOpenJourney = "runes-etch-mint"
const pwaRuneOpenGroup = "wallet-mint"
const pwaRuneOpenTest = "TestPWARegtestRuneOpenBrowser"
const pwaRuneFeeCoin = int64(100000)
const pwaSharedRuneNativeV1 = true

var pwaRuneOpenTicker = regexp.MustCompile(`^PWA•OPEN•MINT•AA[A-Z]$`)

type pwaRuneOpenActors struct {
	Owner      map[string]string
	Core       *testHarness
	CoreScript string
}

type pwaRuneActorDisk struct {
	pwaSharedActorDisk
	CoreFunding pwaSharedActorFund
}

func pwaRuneCoreAddress(t *testing.T, core *testHarness) string {
	t.Helper()
	require.NotNil(t, core)
	require.Equal(t, "core", core.role)
	require.NotNil(t, core.Client)
	ctx, cancel := context.WithTimeout(t.Context(), rpcReadyTimeout)
	defer cancel()
	// The STP node answers only for its own node key and returns the
	// current payment address used by the remote action's local wallet.
	var info struct {
		Code *int
		Node *struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Address string `json:"address"`
		}
	}
	err := crossExpandRead(ctx, "http://"+core.stpAddr+"/regtest", "/info/node/"+core.nodePubKey, &info, true)
	require.True(t, err == nil && info.Code != nil && *info.Code == 0 && info.Node != nil &&
		info.Node.ID == core.nodePubKey && info.Node.Type == "server" &&
		strings.HasPrefix(info.Node.Address, "bcrt1"), "expected the live Regtest Rune service wallet")
	return info.Node.Address
}

// Only provision ordinary L1 fee coins. Neither this adapter nor the
// browser controller creates, signs or broadcasts a Rune transaction.
func preparePWARuneOpen(t *testing.T, network *realSatoshiNet, donor, peer *wallet.Manager, owner map[string]string,
	ownerProof pwaSharedActorWallet, mine func(string, int)) ([]pwaSharedActorFund, pwaSharedActorFund) {
	t.Helper()
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"))
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	require.Empty(t, os.Getenv("SAT20_REAL_PWA_EXISTING_URL"))
	root := os.Getenv("SAT20_REAL_REGTEST_RUNTIME")
	require.True(t, filepath.IsAbs(root))
	require.NotNil(t, network)
	require.NotNil(t, network.Core)
	require.NotNil(t, network.Bootstrap)
	require.NotNil(t, donor)
	require.NotNil(t, peer)
	require.NotNil(t, donor.GetWallet())
	require.Zero(t, donor.GetCurrentAccountId(), "reuse the ordinary-1 root's confirmed fee-coin pool")
	require.NotNil(t, mine)
	require.Equal(t, filepath.Join(root, "nodes-anchor", "core"), network.Core.nodeDir)
	require.Equal(t, filepath.Join(root, "nodes-anchor", "bootstrap"), network.Bootstrap.nodeDir)
	require.True(t, pwaSharedPub.MatchString(network.Core.nodePubKey) &&
		pwaSharedPub.MatchString(network.Bootstrap.nodePubKey) &&
		network.Core.nodePubKey != network.Bootstrap.nodePubKey)

	coreAddr := pwaRuneCoreAddress(t, network.Core)
	corePK, err := wallet.GetPkScriptFromAddress(coreAddr)
	require.NoError(t, err)

	require.True(t, strings.HasPrefix(owner["address"], "bcrt1") &&
		owner["address"] != donor.GetWallet().GetAddress() && owner["address"] != coreAddr &&
		owner["address"] != peer.GetWallet().GetAddress(),
		"the synthetic browser actor must be independent of the funding donor and remote Core")
	var chain struct{ Chain string }
	require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getblockchaininfo"), &chain))
	require.Equal(t, "regtest", chain.Chain)
	plain := &indexer.ASSET_PLAIN_SAT
	require.Empty(t, donor.GetIndexerClient().GetUtxoListWithTicker(owner["address"], plain), "Rune UI actor must begin unfunded")
	var pool []string
	require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getrawmempool"), &pool))
	require.Empty(t, pool, "do not confirm traffic from another shared case")

	// A1 receives mature coinbase, not necessarily asset-free UTXOs. The
	// original bounded split extracts checked plain outputs to A0 only if
	// missing. Neither the H2 actor nor A1 becomes the browser business actor.
	const donorCoin = int64(400000)
	prepareRegtestPlainCoins(t, donor, peer, 2, 0, donorCoin, mine)
	addr := donor.GetWallet().GetAddress()
	donorScript, err := wallet.GetPkScriptFromAddress(addr)
	require.NoError(t, err)
	coins := func() map[string]bool {
		t.Helper()
		require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getrawmempool"), &pool))
		require.Empty(t, pool)
		allowed := map[string]bool{}
		var budget int64
		for _, out := range donor.GetIndexerClient().GetUtxoListWithTicker(addr, plain) {
			if out == nil || len(out.Assets) != 0 || donor.IsLocked(addr, out.OutPoint) {
				continue
			}
			txid, v, ok := strings.Cut(out.OutPoint, ":")
			n, err := strconv.ParseUint(v, 10, 32)
			require.True(t, ok && err == nil && pwaSharedValidHash(txid))
			var live *struct {
				Value         float64
				Confirmations int
				Coinbase      bool
				ScriptPubKey  struct{ Hex string }
			}
			raw := bytes.TrimSpace(realRegtestBitcoinCLI(t, "gettxout", txid, strconv.FormatUint(n, 10), "true"))
			if len(raw) != 0 {
				require.NoError(t, json.Unmarshal(raw, &live))
			}
			if live != nil && live.Confirmations > 0 && (!live.Coinbase || live.Confirmations >= 101) &&
				int64(live.Value*1e8+0.5) == out.Value && live.ScriptPubKey.Hex == hex.EncodeToString(donorScript) {
				allowed[out.OutPoint] = true
				budget += out.Value
			}
		}
		require.GreaterOrEqual(t, budget, donorCoin, "original A0 must hold confirmed unlocked plain sats for the next fee fixture")
		return allowed
	}
	send := func(destination string, pieces int) string {
		t.Helper()
		allowed := coins()
		tx, _, err := donor.BatchSendAssets(destination, plain.String(), strconv.FormatInt(pwaRuneFeeCoin, 10), pieces, 2, nil)
		require.NoError(t, err)
		require.NotNil(t, tx)
		for _, in := range tx.TxIn {
			require.True(t, allowed[in.PreviousOutPoint.String()], "fixture send must use only reviewed A0 plain inputs")
		}
		require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getrawmempool"), &pool))
		require.Equal(t, []string{tx.TxID()}, pool, "only the fixture's exact fee funding may be confirmed")
		confirmSDKPWARegtestL1SDKTransaction(t, donor, tx.TxID(), mine)
		return tx.TxID()
	}
	coreFund := send(coreAddr, 1)
	ownerFund := send(owner["address"], 2)
	require.NotEqual(t, coreFund, ownerFund)
	core := map[string]string{"address": coreAddr, "pk_script": hex.EncodeToString(corePK)}
	coreProof := pwaSharedActorWallet{IdentityHash: pwaRuneCoreIdentity(t, network.Core, core)}
	confirmedCore := pwaRuneFeeProof(t, donor, core, coreProof, coreFund, 1)
	confirmedOwner := pwaRuneFeeProof(t, donor, owner, ownerProof, ownerFund, 2)
	require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getrawmempool"), &pool))
	require.Empty(t, pool, "finish fixture funding before exposing the real Rune UI")
	return confirmedOwner, confirmedCore[0]
}

func pwaRuneCoreIdentity(t *testing.T, core *testHarness, actor map[string]string) string {
	t.Helper()
	return pwaSharedActorDigest(t, []string{"regtest", "core", core.nodePubKey, actor["pk_script"]})
}

func pwaRuneFeeProof(t *testing.T, mgr *wallet.Manager, actor map[string]string, proof pwaSharedActorWallet,
	txid string, outputs int) []pwaSharedActorFund {
	t.Helper()
	require.True(t, pwaSharedValidHash(txid))
	coins := pwaSharedFunds(t, mgr, actor, proof, &indexer.ASSET_PLAIN_SAT, txid)
	require.Len(t, coins, outputs)
	for _, coin := range coins {
		require.Equal(t, pwaRuneFeeCoin, coin.Sats)
	}
	return coins
}

func pwaRuneMinterIdentity(t *testing.T, req *pwaSharedSmokeReq) map[string]string {
	t.Helper()
	require.Equal(t, pwaRuneOpenJourney, req.Journey)
	return sdkPWARegtestSyntheticIdentity(t, "shared-rune-open-"+req.Header.RunNonce)
}

func preparePWARuneActors(t *testing.T, req *pwaSharedSmokeReq, network *realSatoshiNet,
	donor, peer *wallet.Manager, mine func(string, int)) json.RawMessage {
	t.Helper()
	require.Equal(t, "prepare", req.Header.Mode)
	dir := pwaSharedActorDir(t, req, true)
	mgr, actor, path, closeWallet := pwaSharedLaneWallet(t, network, dir, "minter", pwaRuneMinterIdentity(t, req), true)
	a0 := pwaSharedFixedActor(t, donor, "ordinary-1")
	attachRGB11RegtestWallet(t, donor, network)
	requireE2EAccountWrite(t, donor)
	proof := pwaSharedActorProofOf(req)
	walletProof := pwaSharedWalletProof(t, mgr, path, actor)
	funds, coreFund := preparePWARuneOpen(t, network, donor, peer, actor, walletProof, mine)
	require.Equal(t, walletProof, pwaSharedWalletProof(t, mgr, path, actor), "funding must not change the minter's native catalog")
	closeWallet()
	proof.Wallets = []pwaSharedActorWallet{walletProof}
	proof.OriginalFunding = funds
	// Core is an existing shared service, not another browser actor. Its
	// exact funding is recorded alongside the minter's own disjoint proof.
	disk := pwaRuneActorDisk{pwaSharedActorDisk{req.Header.RunNonce, req.Header.SourceHash, a0["address"], proof}, coreFund}
	fd, err := os.OpenFile(filepath.Join(dir, "actor.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	require.NoError(t, err)
	writeErr := json.NewEncoder(fd).Encode(disk)
	syncErr, closeErr := fd.Sync(), fd.Close()
	require.NoError(t, writeErr)
	require.NoError(t, syncErr)
	require.NoError(t, closeErr)
	return pwaSharedActorJSON(t, proof)
}

func loadPWARuneOpen(t *testing.T, req *pwaSharedSmokeReq, network *realSatoshiNet,
	ordinary1 *wallet.Manager) (pwaSharedActors, pwaRuneOpenActors) {
	t.Helper()
	return samplePWARuneOpen(t, req, network, ordinary1, false)
}

func observePWARuneOpen(t *testing.T, req *pwaSharedSmokeReq, network *realSatoshiNet,
	ordinary1 *wallet.Manager) json.RawMessage {
	t.Helper()
	actors, _ := samplePWARuneOpen(t, req, network, ordinary1, true)
	return actors.Proof
}

func samplePWARuneOpen(t *testing.T, req *pwaSharedSmokeReq, network *realSatoshiNet,
	ordinary1 *wallet.Manager, after bool) (pwaSharedActors, pwaRuneOpenActors) {
	t.Helper()
	require.Equal(t, "case", req.Header.Mode)
	require.Equal(t, pwaRuneOpenJourney, req.Journey)
	dir := pwaSharedActorDir(t, req, false)
	filePath := filepath.Join(dir, "actor.json")
	prior := pwaSharedPath(t, filePath, 0600, false)
	require.True(t, prior.Size() > 0 && prior.Size() <= 64<<10)
	file, err := os.OpenFile(filePath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	require.NoError(t, err)
	defer file.Close()
	opened, err := file.Stat()
	require.NoError(t, err)
	require.True(t, os.SameFile(prior, opened) && opened.Size() == prior.Size())
	decoder := json.NewDecoder(io.LimitReader(file, prior.Size()+1))
	decoder.DisallowUnknownFields()
	var disk pwaRuneActorDisk
	require.NoError(t, decoder.Decode(&disk))
	require.ErrorIs(t, decoder.Decode(new(json.RawMessage)), io.EOF)
	end := pwaSharedPath(t, filePath, 0600, false)
	require.True(t, os.SameFile(opened, end) && opened.Size() == end.Size() && opened.ModTime() == end.ModTime())
	require.True(t, disk.RunNonce == req.Header.RunNonce && disk.SourceHash == req.Header.SourceHash)
	a0 := pwaSharedFixedActor(t, ordinary1, "ordinary-1")
	require.True(t, disk.AnchorA0 == a0["address"], "preserve the original H2 actor independently from the Rune minter")
	proof := pwaSharedActorProofOf(req)
	require.True(t, disk.Proof.RoundID == proof.RoundID && disk.Proof.OwnerID == proof.OwnerID &&
		disk.Proof.Journey == proof.Journey && disk.Proof.ActorID == proof.ActorID && disk.Proof.Network == proof.Network)
	require.Len(t, disk.Proof.Wallets, 1)
	require.Len(t, disk.Proof.OriginalFunding, 2)
	var ref pwaSharedActorRef
	decoder = json.NewDecoder(bytes.NewReader(req.Actor))
	decoder.DisallowUnknownFields()
	require.NoError(t, decoder.Decode(&ref))
	require.ErrorIs(t, decoder.Decode(new(json.RawMessage)), io.EOF)
	require.Equal(t, ref, pwaSharedActorSummary(t, disk.Proof), "the requested actor does not match the prepared native scope")
	store := filepath.Join(dir, "minter")
	stat, ok := pwaSharedPath(t, store, 0700, true).Sys().(*syscall.Stat_t)
	require.True(t, ok && pwaSharedActorDigest(t, []any{store, stat.Dev, stat.Ino}) == disk.Proof.Wallets[0].StoreScopeHash,
		"refuse to open a replaced native Rune minter store")
	mgr, actor, path, closeWallet := pwaSharedLaneWallet(t, network, dir, "minter", pwaRuneMinterIdentity(t, req), false)
	minter := pwaSharedWalletProof(t, mgr, path, actor)
	require.Equal(t, disk.Proof.Wallets[0], minter, "the reopened Rune minter must match its original identity and catalog")
	coreAddr := pwaRuneCoreAddress(t, network.Core)
	corePK, err := wallet.GetPkScriptFromAddress(coreAddr)
	require.NoError(t, err)
	core := map[string]string{"address": coreAddr, "pk_script": hex.EncodeToString(corePK)}
	coreWho := pwaSharedActorWallet{IdentityHash: pwaRuneCoreIdentity(t, network.Core, core)}
	require.True(t, actor["address"] != a0["address"] && actor["address"] != coreAddr)
	require.True(t, disk.CoreFunding.OwnerIdentityHash == coreWho.IdentityHash && disk.CoreFunding.Sats == pwaRuneFeeCoin)
	pwaSharedFundHistory(t, disk.CoreFunding, core["pk_script"])
	fees := disk.Proof.OriginalFunding
	require.True(t, fees[0].TxID == fees[1].TxID && fees[0].Vout != fees[1].Vout && fees[0].TxID != disk.CoreFunding.TxID)
	for _, coin := range fees {
		require.True(t, coin.OwnerIdentityHash == minter.IdentityHash && coin.Sats == pwaRuneFeeCoin)
		pwaSharedFundHistory(t, coin, actor["pk_script"])
	}
	if !after {
		require.ElementsMatch(t, fees, pwaRuneFeeProof(t, mgr, actor, minter, fees[0].TxID, 2))
		require.Equal(t, disk.CoreFunding, pwaRuneFeeProof(t, ordinary1, core, coreWho, disk.CoreFunding.TxID, 1)[0])
	}
	closeWallet()
	proof.Wallets = []pwaSharedActorWallet{minter}
	proof.OriginalFunding = fees
	require.Equal(t, ref, pwaSharedActorSummary(t, proof), "same scoped Rune minter and original funding must survive the browser step")
	jsonProof := pwaSharedActorJSON(t, proof)
	return pwaSharedActors{AnchorA0: a0["address"], Owner: actor, Proof: jsonProof},
		pwaRuneOpenActors{Owner: actor, Core: network.Core, CoreScript: core["pk_script"]}
}

type pwaRuneOpenEvidence struct {
	RuneID       string `json:"rune_id"`
	EtchID       string `json:"etch_txid"`
	MintOutpoint string `json:"mint_outpoint"`
	Amount       string `json:"amount"`
	Ticker       string `json:"ticker"`
	FeeID        string `json:"fee_txid"`
	CommitID     string `json:"commit_txid"`
	RevealID     string `json:"reveal_txid"`
	MintID       string `json:"mint_txid"`
}

type pwaRuneBTCInfo struct {
	TxID          string `json:"txid"`
	Hex           string `json:"hex"`
	BlockHash     string `json:"blockhash"`
	Confirmations int    `json:"confirmations"`
}

// A duplicate case/metric key is ambiguous even if encoding/json would
// silently accept its last value.
func pwaRuneJSONFields(t *testing.T, raw []byte) map[string]json.RawMessage {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(raw))
	first, err := d.Token()
	require.NoError(t, err)
	require.Equal(t, json.Delim('{'), first)
	fields := map[string]json.RawMessage{}
	for d.More() {
		key, err := d.Token()
		require.NoError(t, err)
		name, ok := key.(string)
		require.True(t, ok)
		_, exists := fields[name]
		require.False(t, exists, "duplicate private Rune evidence key")
		var field json.RawMessage
		require.NoError(t, d.Decode(&field))
		fields[name] = field
	}
	end, err := d.Token()
	require.NoError(t, err)
	require.Equal(t, json.Delim('}'), end)
	var trailing json.RawMessage
	require.ErrorIs(t, d.Decode(&trailing), io.EOF)
	return fields
}

// Read the exact browser leaf from its own private output. Only its one
// terminal PASS is evidence. Running rows and non-case runner logs are not.
func readPWARuneOpen(t *testing.T, evidenceDir, logPath string) pwaRuneOpenEvidence {
	t.Helper()
	pwaSharedPath(t, evidenceDir, 0700, true)
	require.Equal(t, evidenceDir, filepath.Dir(logPath), "use the original owned browser log")
	require.True(t, strings.HasPrefix(filepath.Base(logPath), "pwa-wallet-mint-") && filepath.Ext(logPath) == ".jsonl")
	want := pwaSharedPath(t, logPath, 0600, false)
	require.True(t, want.Size() > 0 && want.Size() <= 16<<20)
	fd, err := os.OpenFile(logPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	require.NoError(t, err)
	defer fd.Close()
	actual, err := fd.Stat()
	require.NoError(t, err)
	require.True(t, os.SameFile(want, actual) && want.Size() == actual.Size())
	var evidence pwaRuneOpenEvidence
	passes := 0
	scan := bufio.NewScanner(io.NewSectionReader(fd, 0, actual.Size()))
	scan.Buffer(make([]byte, 64<<10), 2<<20)
	for scan.Scan() {
		raw := bytes.TrimSpace(scan.Bytes())
		if !bytes.Contains(raw, []byte(`"case"`)) {
			continue
		}
		fields := pwaRuneJSONFields(t, raw)
		if _, ok := fields["case"]; !ok {
			continue
		}
		var name, status string
		require.NoError(t, json.Unmarshal(fields["case"], &name))
		require.Equal(t, pwaRuneOpenCase, name, "the owned Rune browser log must not serve another case")
		require.NoError(t, json.Unmarshal(fields["status"], &status))
		if status == "running" {
			require.Zero(t, passes, "running cannot follow the terminal Rune UI result")
			continue
		}
		require.Equal(t, "pass", status, "a failed, not-run or malformed terminal row invalidates the Rune UI receipt")
		require.Zero(t, passes, "expected only one Rune UI terminal row")
		pwaRuneJSONFields(t, fields["metrics"])
		require.NoError(t, json.Unmarshal(fields["metrics"], &evidence))
		passes++
	}
	require.NoError(t, scan.Err())
	ending := pwaSharedPath(t, logPath, 0600, false)
	require.True(t, os.SameFile(actual, ending) && actual.Size() == ending.Size() && actual.ModTime() == ending.ModTime(),
		"the owned browser log changed during readback")
	require.Equal(t, 1, passes)
	ids := []string{evidence.FeeID, evidence.CommitID, evidence.RevealID, evidence.MintID}
	for _, id := range ids {
		require.True(t, pwaSharedValidHash(id), "each original Rune operation needs its exact BTC transaction")
	}
	seen := map[string]bool{}
	for _, id := range ids {
		require.False(t, seen[id], "fee, commit, reveal and mint must be four distinct transactions")
		seen[id] = true
	}
	require.Equal(t, evidence.RevealID, evidence.EtchID, "the original etch and reveal IDs must agree")
	require.Equal(t, "12.35", evidence.Amount)
	require.True(t, pwaRuneOpenTicker.MatchString(evidence.Ticker), "expected an exact shared Rune ticker")
	return evidence
}

// Independent readback of the browser IDs against Bitcoin Core and the
// owned L1 indexer. No extra confirmation, replay or broadcast is issued.
func verifyPWARuneOpen(t *testing.T, evidenceDir, logPath string, actors pwaRuneOpenActors) {
	t.Helper()
	evidence := readPWARuneOpen(t, evidenceDir, logPath)
	mintID, v, ok := strings.Cut(evidence.MintOutpoint, ":")
	vout, err := strconv.ParseUint(v, 10, 32)
	require.True(t, ok && err == nil && strconv.FormatUint(vout, 10) == v && mintID == evidence.MintID)
	corePK, err := wallet.GetPkScriptFromAddress(pwaRuneCoreAddress(t, actors.Core))
	require.NoError(t, err)
	require.True(t, hex.EncodeToString(corePK) == actors.CoreScript &&
		actors.CoreScript != actors.Owner["pk_script"], "the current Core service and PWA signer must remain distinct")

	txInfo := func(hash string) pwaRuneBTCInfo {
		t.Helper()
		var info pwaRuneBTCInfo
		require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getrawtransaction", hash, "true"), &info))
		require.True(t, info.TxID == hash && info.Confirmations > 0 && pwaSharedValidHash(info.BlockHash))
		return info
	}
	canonical := func(info pwaRuneBTCInfo) (int, int) {
		t.Helper()
		var block struct {
			Hash   string
			Height int
			Tx     []string
		}
		require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getblock", info.BlockHash, "1"), &block))
		require.Equal(t, info.BlockHash, block.Hash)
		require.Equal(t, block.Hash, strings.TrimSpace(string(realRegtestBitcoinCLI(t, "getblockhash", strconv.Itoa(block.Height)))))
		for i, txid := range block.Tx {
			if txid == info.TxID {
				return block.Height, i
			}
		}
		t.Fatal("the original transaction is absent from its canonical block")
		return 0, 0
	}
	decode := func(info pwaRuneBTCInfo) *wire.MsgTx {
		t.Helper()
		tx, err := wallet.DecodeMsgTx(info.Hex)
		require.NoError(t, err)
		require.Equal(t, info.TxID, tx.TxID())
		require.NotEmpty(t, tx.TxIn)
		for _, in := range tx.TxIn {
			require.NotEmpty(t, in.Witness, "the original transaction must be signed")
		}
		return tx
	}
	verifySender := func(tx *wire.MsgTx, script string) int64 {
		t.Helper()
		var inputValue int64
		for _, in := range tx.TxIn {
			prev := txInfo(in.PreviousOutPoint.Hash.String())
			prevTx, err := wallet.DecodeMsgTx(prev.Hex)
			require.NoError(t, err)
			require.Equal(t, prev.TxID, prevTx.TxID())
			n := uint64(in.PreviousOutPoint.Index)
			require.Less(t, n, uint64(len(prevTx.TxOut)))
			require.True(t, hex.EncodeToString(prevTx.TxOut[n].PkScript) == script,
				"the real confirmed inputs do not belong to the expected original signer")
			inputValue += prevTx.TxOut[n].Value
		}
		return inputValue
	}
	fee, commit := txInfo(evidence.FeeID), txInfo(evidence.CommitID)
	etch, mint := txInfo(evidence.RevealID), txInfo(evidence.MintID)
	feeTx, commitTx, reveal, mintTx := decode(fee), decode(commit), decode(etch), decode(mint)
	verifySender(feeTx, actors.Owner["pk_script"])
	commitInputs := verifySender(commitTx, actors.CoreScript)
	verifySender(mintTx, actors.Owner["pk_script"])
	require.Len(t, reveal.TxIn, 1)
	link := reveal.TxIn[0].PreviousOutPoint
	require.Equal(t, commit.TxID, link.Hash.String(), "the reveal must spend the exact commit observed by the UI")
	require.Zero(t, link.Index)
	require.NotEmpty(t, commitTx.TxOut)
	commitFee := commitInputs
	for _, out := range commitTx.TxOut {
		commitFee -= out.Value
		require.False(t, len(out.PkScript) > 1 && out.PkScript[0] == txscript.OP_RETURN && out.PkScript[1] == runestone.MAGIC_NUMBER,
			"the exact remote commit must not itself contain a Runestone")
	}
	revealFee, revealValue := commitTx.TxOut[0].Value, int64(0)
	for _, out := range reveal.TxOut {
		revealFee -= out.Value
		if !wallet.IsOpReturn(out.PkScript) {
			revealValue += out.Value
		}
	}
	require.Positive(t, commitFee)
	require.Positive(t, revealFee)
	wantService := commitFee + revealFee + revealValue + wallet.REMOTE_DEPLOY_RUNES_SERVICE_FEE
	serviceOutputs, actionOutputs := 0, 0
	for _, out := range feeTx.TxOut {
		require.False(t, len(out.PkScript) > 1 && out.PkScript[0] == txscript.OP_RETURN && out.PkScript[1] == runestone.MAGIC_NUMBER,
			"the Rune service fee is not an etch or mint")
		if bytes.Equal(out.PkScript, corePK) {
			require.Equal(t, wantService, out.Value, "Core must receive the service fee for these exact commit/reveal transactions")
			serviceOutputs++
		}
		kind, payload, err := satsindexer.ReadDataFromNullDataScript(out.PkScript)
		if err != nil || kind != satsindexer.CONTENT_TYPE_PERFORMACTION {
			continue
		}
		action, invoice, err := wallet.ParsePerformActionInvoice(payload)
		require.NoError(t, err)
		require.Equal(t, wallet.REMOTE_ACTION_DEPLOY_RUNES, action)
		require.Len(t, invoice, 8, "the fee must carry the original signed Core action invoice marker")
		actionOutputs++
	}
	require.Equal(t, 1, serviceOutputs, "the exact PWA fee must pay the current remote Core service script once")
	require.Equal(t, 1, actionOutputs, "the fee must carry the actual Rune service action, not a Rune etch or mint")

	hFee, _ := canonical(fee)
	hCommit, _ := canonical(commit)
	hReveal, iReveal := canonical(etch)
	hMint, _ := canonical(mint)
	require.Greater(t, hCommit, hFee, "the Core must wait for the original service fee before committing")
	require.GreaterOrEqual(t, hReveal-hCommit, 7, "the remote reveal must spend the mature original commit")
	require.Greater(t, hMint, hReveal)
	require.Equal(t, strconv.Itoa(hReveal)+":"+strconv.Itoa(iReveal), evidence.RuneID)
	require.Less(t, vout, uint64(len(mintTx.TxOut)))

	stone := func(tx *wire.MsgTx) *runestone.Runestone {
		t.Helper()
		result, err := (&runestone.Runestone{}).DecipherFromTx(tx)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Nil(t, result.Cenotaph)
		require.NotNil(t, result.Runestone)
		require.Empty(t, result.Runestone.Edicts)
		return result.Runestone
	}
	etched := stone(reveal)
	require.Nil(t, etched.Mint)
	require.NotNil(t, etched.Etching)
	open := etched.Etching
	require.NotNil(t, open.Rune)
	require.NotNil(t, open.Spacers)
	require.Equal(t, evidence.Ticker, runestone.NewSpacedRune(*open.Rune, *open.Spacers).String())
	require.NotNil(t, open.Divisibility)
	require.EqualValues(t, 2, *open.Divisibility)
	require.Nil(t, open.Premine)
	require.NotNil(t, open.Terms)
	require.NotNil(t, open.Terms.Cap)
	require.NotNil(t, open.Terms.Amount)
	require.Equal(t, "4", open.Terms.Cap.String())
	require.Equal(t, "1235", open.Terms.Amount.String())
	minted := stone(mintTx)
	require.Nil(t, minted.Etching)
	require.Nil(t, minted.Pointer)
	require.NotNil(t, minted.Mint)
	require.Equal(t, runestone.RuneId{Block: uint64(hReveal), Tx: uint32(iReveal)}, *minted.Mint)

	value, script, unspent := bitcoinUnspentAt(t, mintID, uint32(vout))
	require.True(t, unspent)
	require.EqualValues(t, 330, value)
	require.Equal(t, value, mintTx.TxOut[vout].Value)
	require.True(t, bytes.Equal(script, mintTx.TxOut[vout].PkScript) &&
		hex.EncodeToString(script) == actors.Owner["pk_script"], "the original mint carrier must be owned by the PWA signer")
	ctx, cancel := context.WithTimeout(t.Context(), rpcReadyTimeout)
	defer cancel()
	indexed, err := crossExpandIndexedOutput(ctx, os.Getenv("SAT20_REAL_L1_INDEXER"), evidence.MintOutpoint)
	require.NoError(t, err)
	require.Equal(t, value, indexed.Value)
	require.Equal(t, actors.Owner["pk_script"], hex.EncodeToString(indexed.PkScript))
	require.Len(t, indexed.Assets, 1)
	require.NotNil(t, indexed.Assets[0])
	asset := indexed.Assets[0]
	require.True(t, asset.Protocol == "runes" && asset.Type == "f" && asset.Ticker == evidence.Ticker,
		"the indexer must report the exact etched Rune")
	require.Equal(t, 2, asset.Precision)
	require.Equal(t, "12.35", asset.Amount)
	t.Logf("real Rune UI readback: rune_id=%s mint_outpoint=%s amount=12.35", evidence.RuneID, evidence.MintOutpoint)
}
