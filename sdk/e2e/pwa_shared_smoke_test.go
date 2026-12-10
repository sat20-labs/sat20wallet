//go:build pwa

package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/satoshinet/btcec"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/stretchr/testify/require"
)

const pwaSharedSmokeReceiptVersion = 1
const pwaSharedRequestEnv = "SAT20_REAL_PWA_SHARED_REQUEST"

var pwaSharedHex = regexp.MustCompile(`^[0-9a-f]{64}$`)
var pwaSharedStep = regexp.MustCompile(`^[0-9a-f]{32}$`)
var pwaSharedPub = regexp.MustCompile(`^0[23][0-9a-f]{64}$`)

type pwaSharedHeader struct {
	Version      int    `json:"version"`
	HostID       string `json:"hostId"`
	SourceHash   string `json:"sourceHash"`
	ArtifactHash string `json:"artifactHash"`
	RunNonce     string `json:"runNonce"`
	RoundID      string `json:"roundId"`
	OwnerID      string `json:"ownerId"`
	Mode         string `json:"mode"`
	StageID      string `json:"stageId"`
	StepNonce    string `json:"stepNonce"`
	GoTest       string `json:"goTest"`
}

type pwaSharedPoint struct {
	Height int32  `json:"height"`
	Hash   string `json:"hash"`
}

type pwaSharedRole struct {
	DurableScope string `json:"durableScope"`
	ConfigHash   string `json:"configHash"`
	RoleIdentity string `json:"roleIdentity"`
}

type pwaSharedSmokeReq struct {
	Header           pwaSharedHeader
	ActivationHeight int32
	Runtime          string
	EvidenceDir      string
	BrowserLogGroup  string
	Journey          string
	Actor            json.RawMessage
	Prior            *struct {
		BTC, Sats pwaSharedPoint
		L2        map[string]pwaSharedRole
		Pending   map[string]int
	}
	Baseline *struct {
		Runtime          string
		SatsAnchorHash   string
		SatsAnchorHeight int32
		L2               map[string]pwaSharedRole
	}
}

type pwaSharedOwnedNode struct {
	node *testHarness
	cmd  *exec.Cmd
	done <-chan struct{}
	role pwaSharedRole
}

type pwaSharedOutput struct {
	Outpoint string `json:"outpoint"`
	Sats     int64  `json:"sats"`
	Script   string `json:"script"`
	Assets   []any  `json:"assets"`
}

func pwaSharedHash(value string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(value)))
}

func pwaSharedValidHash(value string) bool {
	return pwaSharedHex.MatchString(value) && value != strings.Repeat("0", 64)
}

func pwaSharedPath(t *testing.T, path string, mode os.FileMode, dir bool) os.FileInfo {
	t.Helper()
	actual, err := filepath.EvalSymlinks(path)
	require.NoError(t, err)
	require.True(t, filepath.IsAbs(path) && actual == path && filepath.Clean(path) == path,
		"shared evidence and runtime paths must be canonical")
	info, err := os.Lstat(path)
	require.NoError(t, err)
	stat, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok && int(stat.Uid) == os.Getuid() && info.Mode().Perm() == mode,
		"shared paths must be owned and private")
	if dir {
		require.True(t, info.IsDir())
	} else {
		require.True(t, info.Mode().IsRegular() && stat.Nlink == 1, "shared request must not be linked")
	}
	return info
}

func loadPWASharedSmoke(t *testing.T, mode string) *pwaSharedSmokeReq {
	t.Helper()
	path := os.Getenv(pwaSharedRequestEnv)
	if path == "" {
		return nil
	}
	require.Equal(t, "linux", runtime.GOOS, "shared smoke runs under the existing 103 owner")
	require.True(t, pwaPOSFromFirst(t))
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	require.Empty(t, os.Getenv("SAT20_REAL_PWA_EXISTING_URL"))
	require.Empty(t, os.Getenv("SAT20_PWA_IAB_REGTEST"))
	require.Equal(t, "request.json", filepath.Base(path))
	scope := filepath.Dir(path)
	root := filepath.Dir(scope)
	require.True(t, strings.HasPrefix(root, "/data1/"), "shared smoke needs its original /data1 round root")
	pwaSharedPath(t, root, 0700, true)
	pwaSharedPath(t, scope, 0700, true)
	info := pwaSharedPath(t, path, 0600, false)
	fd, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	require.NoError(t, err)
	defer fd.Close()
	opened, err := fd.Stat()
	require.NoError(t, err)
	require.True(t, os.SameFile(info, opened) && opened.Size() > 0 && opened.Size() <= 64000)
	d := json.NewDecoder(io.LimitReader(fd, 64001))
	d.DisallowUnknownFields()
	var req pwaSharedSmokeReq
	require.NoError(t, d.Decode(&req))
	var extra json.RawMessage
	require.ErrorIs(t, d.Decode(&extra), io.EOF)
	again, err := fd.Stat()
	require.NoError(t, err)
	require.Equal(t, opened.ModTime(), again.ModTime())
	require.Equal(t, opened.Size(), again.Size())

	h := req.Header
	require.Equal(t, pwaSharedSmokeReceiptVersion, h.Version)
	require.Equal(t, "103", h.HostID)
	require.Equal(t, mode, h.Mode)
	require.Equal(t, t.Name(), h.GoTest)
	require.True(t, pwaSharedValidHash(h.RunNonce) && pwaSharedValidHash(h.SourceHash) &&
		pwaSharedValidHash(h.ArtifactHash) && pwaSharedStep.MatchString(h.StepNonce))
	require.Equal(t, "smoke-"+h.RunNonce[:16], h.RoundID)
	require.Equal(t, "owned-"+h.RunNonce[16:32], h.OwnerID)
	require.Equal(t, int32(1), req.ActivationHeight)
	require.Equal(t, scope, req.EvidenceDir)
	require.Equal(t, filepath.Join(root, "regtest", "runtime"), req.Runtime)
	require.Equal(t, req.Runtime, os.Getenv("SAT20_REAL_REGTEST_RUNTIME"))
	pwaSharedPath(t, req.Runtime, 0700, true)
	bundle := filepath.Join(root, "pwa-core")
	require.Equal(t, bundle, os.Getenv("SAT20WALLET_E2E_ARTIFACTS"))
	pwaSharedPath(t, bundle, 0700, true)
	manifest, err := os.ReadFile(filepath.Join(bundle, "manifest.json"))
	require.NoError(t, err)
	require.Equal(t, h.ArtifactHash, pwaSharedHash(string(manifest)), "current Go build must match the sealed artifact manifest")
	if mode == "boot" {
		require.Equal(t, "initial", h.StageID)
		require.Empty(t, req.Journey)
		require.Empty(t, req.Actor)
		require.Empty(t, req.BrowserLogGroup)
		require.Nil(t, req.Prior)
		require.Nil(t, req.Baseline)
		_, err := os.Lstat(filepath.Join(req.Runtime, "nodes-anchor"))
		require.ErrorIs(t, err, os.ErrNotExist, "the owned H1 boot is allowed only once")
	} else {
		groups := map[string]string{"account": "fixed-account-management", "btc-send": "bitcoin-funds", pwaRuneOpenJourney: pwaRuneOpenGroup}
		group := groups[h.StageID]
		require.NotEmpty(t, group, "this hook only serves an explicitly registered shared journey")
		require.Equal(t, h.StageID, req.Journey)
		require.NotNil(t, req.Prior)
		require.NotNil(t, req.Baseline)
		require.Equal(t, req.Runtime, req.Baseline.Runtime)
		require.Equal(t, int32(1), req.Baseline.SatsAnchorHeight)
		require.True(t, pwaSharedValidHash(req.Baseline.SatsAnchorHash))
		require.True(t, req.Prior.BTC.Height > 0 && req.Prior.Sats.Height >= req.Baseline.SatsAnchorHeight &&
			pwaSharedValidHash(req.Prior.BTC.Hash) && pwaSharedValidHash(req.Prior.Sats.Hash))
		require.Len(t, req.Baseline.L2, 2)
		require.Equal(t, req.Baseline.L2, req.Prior.L2)
		if mode == "case" {
			require.Equal(t, group, req.BrowserLogGroup)
			require.NotEmpty(t, req.Actor)
			if req.Journey == pwaRuneOpenJourney {
				require.Equal(t, pwaRuneOpenTest, h.GoTest)
			}
		} else {
			require.Empty(t, req.BrowserLogGroup)
			require.Empty(t, req.Actor)
		}
		// Reject a replaced scope before the existing node runner can open
		// or recreate it, not only when recording the post-start witness.
		seeds := readSDKPWARegtestMnemonics(t)
		for _, role := range []string{"core", "bootstrap"} {
			require.NotEmpty(t, seeds[role])
			key := keyFromMnemonic(t, seeds[role], 0)
			pub := hex.EncodeToString(key.PubKey().SerializeCompressed())
			require.Equal(t, req.Baseline.L2[role], pwaSharedDiskRole(t, &req, role, pub),
				"shared role scope changed before reopen")
		}
	}
	return &req
}

func pwaSharedDiskRole(t *testing.T, req *pwaSharedSmokeReq, role, pub string) pwaSharedRole {
	t.Helper()
	dir := filepath.Join(req.Runtime, "nodes-anchor", role)
	data := filepath.Join(dir, "data")
	canon, err := filepath.EvalSymlinks(data)
	require.NoError(t, err)
	require.Equal(t, data, canon)
	info, err := os.Stat(data)
	require.NoError(t, err)
	stat, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok && info.IsDir() && int(stat.Uid) == os.Getuid())
	conf := filepath.Join(dir, "conf.yaml")
	pwaSharedPath(t, conf, 0600, false)
	cfg, err := os.ReadFile(conf)
	require.NoError(t, err)
	require.NotEmpty(t, cfg)
	return pwaSharedRole{
		DurableScope: pwaSharedHash(fmt.Sprintf("%s:%d:%d", data, stat.Dev, stat.Ino)),
		ConfigHash:   pwaSharedHash(string(cfg)),
		RoleIdentity: pwaSharedHash(pub),
	}
}

func pwaSharedNodes(t *testing.T, req *pwaSharedSmokeReq, net *realSatoshiNet) []pwaSharedOwnedNode {
	t.Helper()
	require.NotNil(t, net)
	require.NotNil(t, net.Core)
	require.NotNil(t, net.Bootstrap)
	require.NotSame(t, net.Core, net.Bootstrap)
	var nodes []pwaSharedOwnedNode
	for i, node := range []*testHarness{net.Core, net.Bootstrap} {
		role := []string{"core", "bootstrap"}[i]
		require.Equal(t, role, node.role)
		require.NotNil(t, node.Client)
		require.NotNil(t, node.cmd)
		require.NotNil(t, node.cmd.Process)
		require.NotNil(t, node.exited)
		require.False(t, node.cmd.Process.Pid <= 0)
		select {
		case <-node.exited:
			t.Fatal("original shared node exited before observation")
		default:
		}
		dir := filepath.Join(req.Runtime, "nodes-anchor", role)
		require.Equal(t, dir, node.nodeDir)
		require.Equal(t, dir, node.cmd.Dir)
		require.True(t, pwaSharedPub.MatchString(node.nodePubKey), "expected the configured compressed node key")
		identity := pwaSharedDiskRole(t, req, role, node.nodePubKey)
		if req.Baseline != nil {
			require.Equal(t, req.Baseline.L2[role], identity, "shared role must reopen the original configuration and database scope")
		}
		nodes = append(nodes, pwaSharedOwnedNode{node, node.cmd, node.exited, identity})
	}
	require.NotEqual(t, nodes[0].cmd.Process.Pid, nodes[1].cmd.Process.Pid)
	require.True(t, net.Core.nodePubKey != net.Bootstrap.nodePubKey, "Core and Bootstrap need distinct public keys")
	return nodes
}

func (req *pwaSharedSmokeReq) verifyPrior(t *testing.T, nodes []pwaSharedOwnedNode) {
	t.Helper()
	if req.Prior == nil {
		return
	}
	var btc struct {
		Chain  string
		Blocks int32
	}
	require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getblockchaininfo"), &btc))
	require.Equal(t, "regtest", btc.Chain)
	require.GreaterOrEqual(t, btc.Blocks, req.Prior.BTC.Height)
	bitcoin := realRegtestBitcoinCLI(t, "getblockhash", strconv.Itoa(int(req.Prior.BTC.Height)))
	require.Equal(t, req.Prior.BTC.Hash, strings.TrimSpace(string(bitcoin)))
	for _, owned := range nodes {
		node := owned.node
		_, height, err := node.Client.GetBestBlock()
		require.NoError(t, err)
		require.GreaterOrEqual(t, height, req.Prior.Sats.Height)
		prior, err := node.Client.GetBlockHash(int64(req.Prior.Sats.Height))
		require.NoError(t, err)
		require.Equal(t, req.Prior.Sats.Hash, prior.String(), "original canonical L2 prefix changed")
		anchor, err := node.Client.GetBlockHash(1)
		require.NoError(t, err)
		require.Equal(t, req.Baseline.SatsAnchorHash, anchor.String())
	}
}

func (req *pwaSharedSmokeReq) verifyPrePeer(t *testing.T, net *realSatoshiNet) {
	t.Helper()
	nodes := pwaSharedNodes(t, req, net)
	noTraffic := func() {
		for _, owned := range nodes {
			peers, err := owned.node.Client.GetPeerInfo()
			require.NoError(t, err)
			require.Empty(t, peers, "shared durable readback must precede peer connection")
			totals, err := owned.node.Client.GetNetTotals()
			require.NoError(t, err)
			require.NotNil(t, totals)
			require.True(t, totals.TotalBytesRecv == 0 && totals.TotalBytesSent == 0,
				"the reopened node must not have obtained its prior blocks from a peer")
		}
	}
	noTraffic()
	req.verifyPrior(t, nodes)
	noTraffic()
}

func pwaSharedLiveKeys(t *testing.T, net *realSatoshiNet, nodes []pwaSharedOwnedNode) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), rpcReadyTimeout)
	defer cancel()
	keys := make(map[string][]byte, 2)
	for _, owned := range nodes {
		node := owned.node
		var info struct {
			Code *int
			Node *struct {
				ID   string `json:"id"`
				Type string `json:"type"`
			}
		}
		// /info/node/:id is self-only: the live STP manager compares the
		// request against its own node public key before returning it.
		err := crossExpandRead(ctx, "http://"+node.stpAddr+"/regtest", "/info/node/"+node.nodePubKey, &info, true)
		require.True(t, err == nil && info.Code != nil && *info.Code == 0 && info.Node != nil &&
			info.Node.ID == node.nodePubKey && info.Node.Type == satoshinetSTPMode(node.role),
			"local STP did not attest the configured %s role", node.role)
		key, err := hex.DecodeString(info.Node.ID)
		require.True(t, err == nil && len(key) == 33, "expected a compressed node public key")
		pub, err := btcec.ParsePubKey(key)
		require.True(t, err == nil && hex.EncodeToString(pub.SerializeCompressed()) == info.Node.ID,
			"expected a valid canonical node public key")
		keys[node.role] = key
	}
	require.True(t, hex.EncodeToString(keys["bootstrap"]) != hex.EncodeToString(keys["core"]),
		"live operators must hold distinct public keys")
	witness, script, err := wallet.GetP2WSHscript(keys["bootstrap"], keys["core"])
	require.NoError(t, err)
	h1, h2 := blockAtHeight(t, net.Bootstrap, 1), blockAtHeight(t, net.Bootstrap, 2)
	anchor := findAnchorTx(t, h1)
	data, err := wallet.ParseStandardAnchorScript(anchor.TxIn[0].SignatureScript)
	require.NoError(t, err)
	require.True(t, string(data.WitnessScript) == string(witness) && string(anchor.TxOut[0].PkScript) == string(script),
		"H1 Anchor must bind the two independently attested live operator keys")
	spend := findAnchorSpend(t, h2, anchor)
	require.Len(t, spend.TxIn[0].Witness, 4)
	require.True(t, string(spend.TxIn[0].Witness[3]) == string(witness) &&
		len(spend.TxIn[0].Witness[1]) > 0 && len(spend.TxIn[0].Witness[2]) > 0,
		"H2 spend must preserve the corresponding two-signature witness")
}

func pwaSharedIndexHeight(ctx context.Context, url string) (int32, error) {
	var r struct {
		Code *int
		Data *struct{ Height int32 }
	}
	if err := crossExpandRead(ctx, url, "/bestheight", &r, true); err != nil {
		return 0, err
	}
	if r.Code == nil || *r.Code != 0 || r.Data == nil || r.Data.Height < 1 {
		return 0, fmt.Errorf("L2 index height unavailable")
	}
	return r.Data.Height, nil
}

// Choose a plain output unspent in the confirmed chain. The two live
// mempool counts are reported separately: the native RPC does not reject
// an already-confirmed output spent by a different mempool transaction.
// Each node and each index independently supplies the empty asset list.
func pwaSharedWitness(t *testing.T, req *pwaSharedSmokeReq, nodes []pwaSharedOwnedNode) (map[string]any, map[string]any, int) {
	t.Helper()
	req.verifyPrior(t, nodes)
	ctx, cancel := context.WithTimeout(context.Background(), rpcReadyTimeout)
	defer cancel()
	best, height, err := nodes[0].node.Client.GetBestBlock()
	require.NoError(t, err)
	require.NotNil(t, best)
	require.GreaterOrEqual(t, height, int32(3))
	require.True(t, pwaSharedValidHash(best.String()))
	anchors := make([]string, 2)
	indexed := make([]int32, 2)
	bases := make([]string, 2)
	pending := 0
	for i, owned := range nodes {
		node := owned.node
		hash, tip, err := node.Client.GetBestBlock()
		require.NoError(t, err)
		require.Equal(t, height, tip)
		require.Equal(t, *best, *hash)
		h1, err := node.Client.GetBlockHash(1)
		require.NoError(t, err)
		require.True(t, pwaSharedValidHash(h1.String()))
		anchors[i] = h1.String()
		bases[i], err = node.IndexerURL("regtest")
		require.NoError(t, err)
		indexed[i], err = pwaSharedIndexHeight(ctx, bases[i])
		require.NoError(t, err)
		require.Equal(t, height, indexed[i], "each original indexer must reach the observed tip")
		pool, err := node.Client.GetRawMempool()
		require.NoError(t, err)
		pending = max(pending, len(pool))
	}
	require.Equal(t, anchors[0], anchors[1])
	sats := map[string]any{"height": height, "hash": best.String(), "anchor": anchors[0], "anchorHeight": 1,
		"bootstrapHash": best.String()}
	if req.Prior != nil {
		prior, err := nodes[1].node.Client.GetBlockHash(int64(req.Prior.Sats.Height))
		require.NoError(t, err)
		sats["priorHash"] = prior.String()
	}

	for h := height; h >= max(1, height-15) && ctx.Err() == nil; h-- {
		blockHash, err := nodes[1].node.Client.GetBlockHash(int64(h))
		require.NoError(t, err)
		block, err := nodes[1].node.Client.GetBlock(blockHash)
		require.NoError(t, err)
		require.Equal(t, *blockHash, block.BlockHash())
		for j, tx := range block.Transactions {
			if j == 0 { // Prefer a non-coinbase output proven spendable by GetTxOut.
				continue
			}
			for vout, out := range tx.TxOut {
				if out == nil || out.Value <= 0 || len(out.Assets) != 0 || txscript.IsUnspendable(out.PkScript) || ctx.Err() != nil {
					continue
				}
				id, txHash := indexer.ToUtxoId(int(h), j, vout), tx.TxHash()
				point := fmt.Sprintf("%s:%d", txHash.String(), vout)
				blockOut := pwaSharedOutput{point, out.Value, hex.EncodeToString(out.PkScript), []any{}}
				services := make(map[string]any, 2)
				for i, owned := range nodes {
					node := owned.node
					hash, err := node.Client.GetBlockHash(int64(h))
					require.NoError(t, err)
					require.Equal(t, *blockHash, *hash, "both native RPCs must prove the witness block")
					view, err := crossExpandIndexedOutput(ctx, bases[i], point)
					if err != nil || view.ID != id || view.Value != blockOut.Sats ||
						hex.EncodeToString(view.PkScript) != blockOut.Script || len(view.Assets) != 0 {
						break
					}
					native, err := node.Client.GetTxOut(&txHash, uint32(vout), false)
					if err != nil || native == nil || native.Coinbase ||
						native.BestBlock != best.String() || native.Confirmations != int64(height-h+1) ||
						native.ScriptPubKey.Hex != blockOut.Script || len(native.Assets) != 0 {
						break
					}
					amount, err := btcutil.NewAmount(native.Value)
					if err != nil || int64(amount) != blockOut.Sats {
						break
					}
					services[node.role] = map[string]any{
						"ownerId": req.Header.OwnerID, "activationHeight": 1, "durableScope": owned.role.DurableScope,
						"configHash": owned.role.ConfigHash, "roleIdentity": owned.role.RoleIdentity,
						"tip": best.String(), "anchor": anchors[i], "tipProof": "sealed-checkpoint",
						"witnessBlockHash": hash.String(),
						"indexed": map[string]any{"height": indexed[i], "output": map[string]any{
							"outpoint": view.Outpoint, "sats": view.Value, "script": hex.EncodeToString(view.PkScript),
							"assets": []any{}, "utxoId": strconv.FormatUint(view.ID, 10)}},
						"nativeOutput": map[string]any{"outpoint": point, "sats": int64(amount), "script": native.ScriptPubKey.Hex,
							"assets": []any{}, "bestBlock": native.BestBlock, "confirmations": native.Confirmations},
					}
				}
				if len(services) == 2 {
					for _, owned := range nodes {
						hash, tip, err := owned.node.Client.GetBestBlock()
						require.NoError(t, err)
						require.Equal(t, height, tip)
						require.Equal(t, *best, *hash)
					}
					sats["criticalIndexed"] = map[string]any{"height": h, "hash": blockHash.String(),
						"txid": txHash.String(), "txIndex": j, "vout": vout, "blockOutput": blockOut}
					return sats, services, pending
				}
			}
		}
	}
	t.Fatal("no recent plain output is confirmed unspent by both original L2 nodes and indexes")
	return nil, nil, 0
}

type pwaSharedSeal struct {
	nodes    []pwaSharedOwnedNode
	stopped  map[string]*exec.Cmd
	sats     map[string]any
	services map[string]any
	pending  int
	actor    json.RawMessage
}

func registerPWASharedSeal(t *testing.T, req *pwaSharedSmokeReq) *pwaSharedSeal {
	t.Helper()
	seal := &pwaSharedSeal{stopped: make(map[string]*exec.Cmd, 2)}
	// Registered before the node harness. The later cleanups must first
	// complete their own normal RPC stop and original cmd.Wait.
	t.Cleanup(func() {
		if seal.sats == nil {
			return // Never publish a final receipt for an unfinished observation.
		}
		h := req.Header
		native := make(map[string]any, 2)
		for _, owned := range seal.nodes {
			require.True(t, seal.stopped[owned.node.role] == owned.cmd,
				"%s has no successful normal stop for this exact child", owned.node.role)
			select {
			case <-owned.done:
			default:
				t.Fatal("original shared child has not exited; no shutdown receipt")
			}
			require.NoError(t, owned.node.exitErr, "normal %s shutdown failed", owned.node.role)
			require.NotNil(t, owned.cmd.ProcessState)
			status, ok := owned.cmd.ProcessState.Sys().(syscall.WaitStatus)
			require.True(t, ok && status.Exited() && !status.Signaled(), "normal node exit must not be signal-driven")
			require.True(t, owned.cmd.ProcessState.Success())
			require.Equal(t, 0, owned.cmd.ProcessState.ExitCode())
			require.Equal(t, owned.cmd.Process.Pid, owned.cmd.ProcessState.Pid())
			role := owned.node.role
			native[role] = map[string]any{"role": role, "ownerId": h.OwnerID, "roundId": h.RoundID,
				"stepNonce": h.StepNonce, "started": true, "sealed": true, "error": nil, "signal": nil,
				"exitCode":        owned.cmd.ProcessState.ExitCode(),
				"processIdentity": pwaSharedHash(fmt.Sprintf("%s:%s:%s:%d", h.OwnerID, h.StepNonce, role, owned.cmd.ProcessState.Pid())),
				"durableScope":    owned.role.DurableScope, "configHash": owned.role.ConfigHash, "roleIdentity": owned.role.RoleIdentity}
		}
		require.Len(t, native, 2)
		report := struct {
			pwaSharedHeader
			ActivationHeight int32           `json:"activationHeight"`
			Runtime          string          `json:"runtime"`
			Sats             map[string]any  `json:"sats"`
			Services         map[string]any  `json:"services"`
			PendingSats      int             `json:"pendingSats"`
			Lifecycle        map[string]any  `json:"lifecycle"`
			Actor            json.RawMessage `json:"actor,omitempty"`
		}{h, req.ActivationHeight, req.Runtime, seal.sats, seal.services, seal.pending,
			map[string]any{"ownerId": h.OwnerID, "roundId": h.RoundID, "stepNonce": h.StepNonce,
				"stageId": h.StageID, "stageResources": "confirmed", "native": native}, seal.actor}
		pwaSharedPath(t, req.EvidenceDir, 0700, true)
		fd, err := os.OpenFile(filepath.Join(req.EvidenceDir, "native-final.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		require.NoError(t, err)
		writeErr := json.NewEncoder(fd).Encode(report)
		closeErr := fd.Close()
		require.NoError(t, writeErr)
		require.NoError(t, closeErr)
	})
	return seal
}

func (seal *pwaSharedSeal) observe(t *testing.T, req *pwaSharedSmokeReq, net *realSatoshiNet) {
	t.Helper()
	seal.nodes = pwaSharedNodes(t, req, net)
	pwaSharedLiveKeys(t, net, seal.nodes)
	seal.sats, seal.services, seal.pending = pwaSharedWitness(t, req, seal.nodes)
}

func (seal *pwaSharedSeal) onStop(node *testHarness) {
	seal.stopped[node.role] = node.cmd
}

func preparePWASharedNodes(t *testing.T, req *pwaSharedSmokeReq, seal *pwaSharedSeal) *realSatoshiNet {
	t.Helper()
	return preparePWARegtestNodes(t, pwaRegtestNodeHooks{onStop: seal.onStop,
		beforePeer: func(net *realSatoshiNet) { req.verifyPrePeer(t, net) }})
}

func TestPWARegtestSharedSmokeBoot(t *testing.T) {
	req := loadPWASharedSmoke(t, "boot")
	if req == nil {
		t.Skip("requires exact private shared smoke request")
	}
	seal := registerPWASharedSeal(t, req)
	runPWARegtestNodeReadiness(t, pwaRegtestNodeHooks{onStop: seal.onStop}, func(network *realSatoshiNet) {
		seal.observe(t, req, network)
	})
}

func TestPWARegtestSharedSmokePrepare(t *testing.T) {
	req := loadPWASharedSmoke(t, "prepare")
	if req == nil {
		t.Skip("requires exact private shared smoke request")
	}
	seal := registerPWASharedSeal(t, req)
	network := preparePWASharedNodes(t, req, seal)
	ordinary1, ordinary2, mine := prepareSDKPWARegtestAssets(t, true)
	seal.actor = preparePWASharedActors(t, req, network, ordinary1, ordinary2, mine)
	require.True(t, len(seal.actor) > 0 && json.Valid(seal.actor), "native actor proof is required")
	seal.observe(t, req, network)
}
