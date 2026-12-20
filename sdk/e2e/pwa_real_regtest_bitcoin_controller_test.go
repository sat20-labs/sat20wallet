package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	btcwire "github.com/btcsuite/btcd/wire"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/satoshinet/anchortx"
	"github.com/sat20-labs/satoshinet/blockchain"
	"github.com/sat20-labs/satoshinet/btcec/ecdsa"
	"github.com/sat20-labs/satoshinet/btcjson"
	"github.com/sat20-labs/satoshinet/btcutil"
	satschaincfg "github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexercommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	swire "github.com/sat20-labs/satoshinet/wire"
	"github.com/stretchr/testify/require"
)

// Only observes the existing Core chain and mines it on explicit confirmation.
// Wallet, transaction, UTXO, balance and indexer responses are never supplied
// by this controller. HTTP broadcast counts are observed in the browser runner.
func startSDKPWARegtestBitcoinController(t *testing.T, address string, mine func(string, int), nodes ...*realSatoshiNet) string {
	return startSDKPWARegtestBitcoinControllerInternal(t, address, mine, nil, nil, nil, nodes...)
}

func startSDKPWARegtestBitcoinControllerWithActivation(t *testing.T, address string, mine func(string, int),
	activate func(context.Context) (map[string]any, error), nodes ...*realSatoshiNet) string {
	t.Helper()
	require.NotNil(t, activate)
	require.Len(t, nodes, 1, "POS activation requires the existing two-node real SatoshiNet")
	return startSDKPWARegtestBitcoinControllerInternal(t, address, mine, activate, nil, nil, nodes...)
}

func startSDKPWARegtestPOSController(t *testing.T, address string, mine func(string, int),
	pos *sdkPWARegtestPOSController, network *realSatoshiNet) string {
	t.Helper()
	require.NotNil(t, pos)
	require.NotNil(t, network)
	return startSDKPWARegtestBitcoinControllerInternal(t, address, mine, nil, pos, nil, network)
}

func startSDKPWARegtestBitcoinControllerInternal(t *testing.T, address string, mine func(string, int),
	activate func(context.Context) (map[string]any, error), pos *sdkPWARegtestPOSController,
	rgbPeer *rgbPeerReadyLog, nodes ...*realSatoshiNet) string {
	t.Helper()
	var cursor int
	require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getblockcount"), &cursor))
	confirmed := make(map[string]bool)
	var mu sync.Mutex
	var coldFork http.HandlerFunc
	if os.Getenv("SAT20_PWA_MANUAL_SHALLOW_FORK") == "1" &&
		t.Name() == "TestPWARegtestRGBAccountProxyBrowser" {
		require.Equal(t, "manual-cold-blind", os.Getenv("SAT20_REAL_PWA_ACCOUNT_PROXY_RECHECK"))
		endpoint, err := url.Parse(os.Getenv("SAT20_REAL_L1_INDEXER"))
		require.NoError(t, err)
		core := proxyForkRequireOwned(t, endpoint)
		sink := sdkPWARegtestSyntheticIdentity(t, "pwa-manual-cold-fork-replacement")["address"]
		require.NotEqual(t, address, sink)
		coldFork = manualColdForkAction(core, sink)
	}
	var anchorStart int32
	activationUsed := false
	if len(nodes) == 1 && pos == nil {
		_, height, err := nodes[0].Bootstrap.Client.GetBestBlock()
		require.NoError(t, err)
		anchorStart = height
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/manual-cold-shallow-fork" && coldFork != nil {
			mu.Lock()
			defer mu.Unlock()
			coldFork(w, r)
			return
		}
		if r.Method == http.MethodPost && (r.URL.Path == "/private-rgb-core-arm" || r.URL.Path == "/private-rgb-core-ready") && rgbPeer != nil {
			mu.Lock()
			defer mu.Unlock()
			rgbPeer.serve(w, r)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/splice-close-readiness" && len(nodes) == 1 &&
			t.Name() == "TestSDKPWARealRegtestChannelV2AssetSplicingBrowser" && os.Getenv("SAT20_E2E_LOCAL_REAL") == "1" &&
			os.Getenv("SAT20_PWA_CLOSE_AFTER_SPLICE") == "1" {
			readSpliceCloseReadiness(w, r, nodes[0].Core)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/inspect-psbt" && len(nodes) == 1 {
			var request struct {
				PSBT   string `json:"psbt"`
				Verify bool   `json:"verify"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&request); err != nil {
				http.Error(w, "invalid PSBT request", http.StatusBadRequest)
				return
			}
			result, err := posPWAInspectPSBT(request.PSBT, request.Verify)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(result)
			return
		}
		// A browser sees only its serving core, but public RGB deposits
		// require an independent acknowledgement from both channel owners.
		if r.Method == http.MethodPost && r.URL.Path == "/rgb-contract-readiness" && len(nodes) == 1 {
			var request struct {
				Contract string `json:"contract"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&request); err != nil ||
				!isLocalRGBPool(request.Contract) || nodes[0].Core == nil || nodes[0].Bootstrap == nil {
				http.Error(w, "invalid regtest RGB contract readiness request", http.StatusBadRequest)
				return
			}
			type readiness struct {
				Active     bool   `json:"active"`
				HeightL1   int    `json:"height_l1"`
				EnableL1   int    `json:"enable_l1"`
				EnableTxID string `json:"enable_txid"`
			}
			result := make(map[string]readiness, 2)
			for role, node := range map[string]*testHarness{"core": nodes[0].Core, "bootstrap": nodes[0].Bootstrap} {
				raw, err := rgb11RegtestContractRead(node, "/info/contract/"+request.Contract)
				if err != nil {
					http.Error(w, role+" contract status unavailable: "+err.Error(), http.StatusBadGateway)
					return
				}
				var runtime wallet.ContractRuntimeBase
				if err := json.Unmarshal(raw, &runtime); err != nil {
					http.Error(w, role+" malformed contract status", http.StatusBadGateway)
					return
				}
				result[role] = readiness{runtime.IsActive(), runtime.CurrBlockL1, runtime.EnableBlockL1, runtime.EnableTxId}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(result)
			return
		}
		sdkWasmMine := r.Method == http.MethodPost && r.URL.Path == "/mine" && len(nodes) == 1
		var sdkWasmConfirmation map[string]any
		var sdkWasmConfirmedHeight int32
		if sdkWasmMine {
			var request struct {
				TxID           string `json:"txid"`
				BaselineHeight int32  `json:"baseline_height"`
				BaselineHash   string `json:"baseline_hash"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&request); err != nil {
				http.Error(w, "invalid SatoshiNet confirmation request", http.StatusBadRequest)
				return
			}
			var err error
			sdkWasmConfirmation, sdkWasmConfirmedHeight, err = waitForSDKPWARegtestBrowserTx(
				r.Context(), nodes[0], request.TxID, request.BaselineHeight, request.BaselineHash)
			if err != nil {
				http.Error(w, err.Error(), http.StatusGatewayTimeout)
				return
			}
		}
		if r.Method == http.MethodPost && r.URL.Path == "/transaction" && len(nodes) == 1 {
			var request struct {
				TxID        string `json:"txid"`
				RequireBoth bool   `json:"require_both"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&request); err != nil {
				http.Error(w, "invalid transaction request", http.StatusBadRequest)
				return
			}
			hash, err := chainhash.NewHashFromStr(request.TxID)
			if err != nil || len(request.TxID) != 64 {
				http.Error(w, "invalid txid", http.StatusBadRequest)
				return
			}
			transaction, err := nodes[0].Bootstrap.Client.GetRawTransactionVerbose(hash)
			if err != nil {
				http.Error(w, "transaction not observed yet", http.StatusNotFound)
				return
			}
			if request.RequireBoth {
				if t.Name() != "TestPWARegtestMainWalletBrowser" || os.Getenv("SAT20_REAL_PWA_MAIN_WALLET") != "1" ||
					os.Getenv("SAT20_E2E_LOCAL_REAL") != "1" || os.Getenv("SAT20_REAL_SATOSHINET_ATTACH") != "" ||
					nodes[0].Core == nil || nodes[0].Bootstrap == nil || nodes[0].Core == nodes[0].Bootstrap {
					http.Error(w, "independent confirmation is not enabled for this controller", http.StatusBadRequest)
					return
				}
				peer, err := nodes[0].Core.Client.GetRawTransactionVerbose(hash)
				if err != nil || peer == nil || transaction.Confirmations < 1 || peer.Confirmations < 1 {
					http.Error(w, "both owned nodes have not yet observed the original confirmation", http.StatusNotFound)
					return
				}
				if peer.Txid != request.TxID || transaction.Txid != request.TxID ||
					peer.BlockHash == "" || peer.BlockHash != transaction.BlockHash || peer.Hex != transaction.Hex {
					http.Error(w, "owned nodes disagree on the original transaction and confirmation", http.StatusBadGateway)
					return
				}
			}
			raw, err := hex.DecodeString(transaction.Hex)
			if err != nil {
				http.Error(w, "invalid node raw transaction", http.StatusBadGateway)
				return
			}
			var decoded swire.MsgTx
			if err := decoded.Deserialize(bytes.NewReader(raw)); err != nil {
				http.Error(w, "invalid node raw transaction", http.StatusBadGateway)
				return
			}
			if decoded.TxHash() != *hash {
				http.Error(w, "node raw transaction does not match requested txid", http.StatusBadGateway)
				return
			}
			outputSats := make([]int64, len(decoded.TxOut))
			for i, output := range decoded.TxOut {
				outputSats[i] = output.Value
			}
			result := struct {
				*btcjson.TxRawResult
				OutputSats []int64 `json:"output_sats"`
			}{TxRawResult: transaction, OutputSats: outputSats}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(result); err != nil {
				t.Error(err)
			}
			return
		}
		activateRequest := r.Method == http.MethodPost && r.URL.Path == "/activate" && activate != nil && len(nodes) == 1
		posRequest := r.Method == http.MethodPost && pos != nil && (r.URL.Path == "/rotation" ||
			r.URL.Path == "/miner-offline" || r.URL.Path == "/restore-miner" || r.URL.Path == "/restart-core")
		if r.Method != http.MethodPost || (r.URL.Path != "/snapshot" && r.URL.Path != "/confirm-l1" &&
			!activateRequest && !posRequest && !sdkWasmMine) {
			http.Error(w, "unsupported real regtest control", http.StatusNotFound)
			return
		}
		bothMarketPools := r.URL.Path == "/snapshot" && r.URL.Query().Get("market_shared") == "1"
		if bothMarketPools && (len(nodes) != 1 || pos != nil || os.Getenv("SAT20_E2E_LOCAL_REAL") != "1" ||
			os.Getenv("SAT20_REAL_SATOSHINET_ATTACH") != "") {
			http.Error(w, "shared Market snapshot needs both runner-owned nodes", http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		var activationEvidence map[string]any
		if activateRequest {
			if activationUsed {
				http.Error(w, "POS activation action may run only once", http.StatusConflict)
				return
			}
			activationUsed = true
			var err error
			activationEvidence, err = activate(r.Context())
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
				return
			}
		}
		var posEvidence map[string]any
		if posRequest {
			var err error
			posEvidence, err = pos.handle(r.Context(), r.URL.Path)
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
				return
			}
		}
		if pos != nil {
			if err := pos.sync(); err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadGateway)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
				return
			}
		}
		var deadline time.Time
		var anchorTargets []string
		waitAnchors := false
		var privateFunding string
		if r.URL.Path == "/confirm-l1" {
			var request struct {
				WaitAnchors    *bool  `json:"wait_anchors"`
				EmptyBlocks    *int   `json:"empty_blocks"`
				RGBContract    string `json:"rgb_contract"`
				Funding        string `json:"funding"`
				PrivateFunding string `json:"private_splice_funding"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&request); err != nil {
				http.Error(w, "invalid confirmation request", http.StatusBadRequest)
				return
			}
			emptyBlocks := 1
			if request.EmptyBlocks != nil {
				emptyBlocks = *request.EmptyBlocks
			}
			if emptyBlocks < 1 || emptyBlocks > 257 {
				http.Error(w, "empty_blocks must be between 1 and 257", http.StatusBadRequest)
				return
			}
			if len(nodes) == 1 {
				waitAnchors = request.WaitAnchors == nil || *request.WaitAnchors
				require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getrawmempool"), &anchorTargets))
			}
			paced := request.RGBContract != "" || request.Funding != ""
			if paced && (os.Getenv("SAT20_E2E_LOCAL_REAL") != "1" || os.Getenv("SAT20_REAL_SATOSHINET_ATTACH") != "" ||
				!waitAnchors || emptyBlocks != 1 || len(anchorTargets) != 1 || anchorTargets[0] != request.Funding ||
				!isLocalRGBPool(request.RGBContract) || nodes[0].Core == nil || nodes[0].Bootstrap == nil) {
				http.Error(w, "expected one pending public RGB deposit on the isolated regtest", http.StatusBadRequest)
				return
			}
			privateFunding = request.PrivateFunding
			if privateFunding != "" && (rgbPeer == nil || rgbPeer.file == nil || rgbPeer.outpoint != "" ||
				paced || !waitAnchors || emptyBlocks != 1 || len(anchorTargets) != 1 || anchorTargets[0] != privateFunding ||
				confirmed[privateFunding] || !rgbPeerTxID.MatchString(privateFunding)) {
				http.Error(w, "expected the armed private RGB splice funding", http.StatusBadRequest)
				return
			}
			if paced && nodes[0].rgbDepositFork != nil {
				if err := nodes[0].rgbDepositFork(r.Context(), address, request.RGBContract, request.Funding); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
			} else {
				mine(address, emptyBlocks)
			}
			if paced {
				deadline = time.Now().Add(180 * time.Second)
				ctx, cancel := context.WithDeadline(r.Context(), deadline)
				defer cancel()
				outpoint := request.Funding + ":1"
				// The fork fixture must prove recovery at the replacement height.
				// Otherwise L1 only records a pending deposit. A new block lets
				// Core dispatch it if Bootstrap was still scanning at first sign.
				var readyErr error
				if nodes[0].rgbDepositFork != nil {
					readyErr = waitRGBPeerDeposit(ctx, nodes[0], request.RGBContract, outpoint)
				} else {
					var height int
					require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getblockcount"), &height))
					readyErr = waitRGBPeerL1(ctx, nodes[0], request.RGBContract, height)
				}
				if readyErr != nil {
					http.Error(w, readyErr.Error(), http.StatusGatewayTimeout)
					return
				}
				// An explicit empty template cannot confirm any unrelated transaction.
				var block struct {
					Hash string `json:"hash"`
				}
				require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "generateblock", address, "[]"), &block))
				require.Len(t, block.Hash, 64)
				if nodes[0].rgbDepositFork == nil {
					if err := waitRGBPeerDeposit(ctx, nodes[0], request.RGBContract, outpoint); err != nil {
						http.Error(w, err.Error(), http.StatusGatewayTimeout)
						return
					}
				}
				t.Logf("RGB public deposit %s indexed by both peers; coinbase-only Bitcoin block %s", outpoint, block.Hash)
			}
		}
		var tip int
		require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getblockcount"), &tip))
		require.GreaterOrEqual(t, tip, cursor, "preserve the original regtest chain")
		for height := cursor + 1; height <= tip; height++ {
			hash := strings.TrimSpace(string(realRegtestBitcoinCLI(t, "getblockhash", strconv.Itoa(height))))
			var block struct {
				Tx []string `json:"tx"`
			}
			require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getblock", hash, "1"), &block))
			require.NotEmpty(t, block.Tx)
			for _, txid := range block.Tx[1:] {
				confirmed[txid] = true
			}
		}
		cursor = tip
		pending := []string{}
		require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getrawmempool"), &pending))
		settled := []string{}
		for txid := range confirmed {
			settled = append(settled, txid)
		}
		sort.Strings(pending)
		sort.Strings(settled)
		tipHash := strings.TrimSpace(string(realRegtestBitcoinCLI(t, "getblockhash", strconv.Itoa(tip))))
		require.Len(t, tipHash, 64, "actual Core tip hash")
		result := map[string]any{"l1": map[string]any{
			"height": tip, "hash": tipHash, "pending_txids": pending, "confirmed_txids": settled,
		}}
		if activationEvidence != nil {
			result["pos_activation"] = activationEvidence
		}
		if posEvidence != nil {
			result["pos_action"] = posEvidence
		}
		if sdkWasmConfirmation != nil {
			result["confirmed_tx"] = sdkWasmConfirmation
		}
		if len(nodes) == 1 {
			if deadline.IsZero() {
				deadline = time.Now().Add(180 * time.Second)
			}
			ctx, cancel := context.WithDeadline(r.Context(), deadline)
			defer cancel()
			for {
				if pos != nil {
					if err := pos.sync(); err != nil {
						http.Error(w, err.Error(), http.StatusBadGateway)
						return
					}
				}
				snapshot, err := readSDKPWARegtestSatoshiNetSnapshot(nodes[0], anchorStart)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadGateway)
					return
				}
				ready := sdkWasmConfirmation == nil || snapshot.Height >= sdkWasmConfirmedHeight
				for _, state := range snapshot.Nodes {
					ready = ready && state.Height == snapshot.Height && state.Hash == snapshot.Hash && state.APIHeight == snapshot.Height
				}
				if waitAnchors {
					for _, target := range anchorTargets {
						found := false
						for _, anchor := range snapshot.Anchors {
							if !strings.HasPrefix(anchor.FundingOutpoint, target+":") {
								continue
							}
							found = true
							for _, node := range nodes[0].Nodes {
								if node.Client == nil {
									continue
								}
								base, err := node.IndexerURL("regtest")
								if err != nil {
									http.Error(w, err.Error(), http.StatusBadGateway)
									return
								}
								var indexed struct {
									Code int                        `json:"code"`
									Data *sindexercommon.AscendData `json:"data"`
								}
								readErr := posPWAReadJSON(base+"/v3/ascend/"+anchor.FundingOutpoint, &indexed)
								ready = ready && readErr == nil && indexed.Code == 0 && indexed.Data != nil && indexed.Data.AnchorTxId == anchor.TxID && indexed.Data.Height == int(anchor.Height)
							}
						}
						ready = ready && found
					}
				}
				if ready {
					if privateFunding != "" && (!confirmed[privateFunding] || len(pending) != 0 || !rgbPeer.pin(snapshot, privateFunding)) {
						http.Error(w, "private RGB splice did not yield one exact channel Anchor", http.StatusBadGateway)
						return
					}
					result["height"], result["hash"], result["nodes"] = snapshot.Height, snapshot.Hash, snapshot.Nodes
					result["anchors"], result["mempool_txids"] = snapshot.Anchors, snapshot.MempoolTxIDs
					if bothMarketPools {
						counts, err := rgbMarketPendingCounts(nodes[0], snapshot)
						if err != nil {
							http.Error(w, err.Error(), http.StatusBadGateway)
							return
						}
						result["market_pending_by_node"] = counts
					}
					if pos != nil {
						result["pos_blocks"] = pos.proofs
					}
					break
				}
				select {
				case <-ctx.Done():
					http.Error(w, "actual nodes/confirmed Anchors did not become consistent", http.StatusGatewayTimeout)
					return
				case <-time.After(200 * time.Millisecond):
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(result); err != nil {
			t.Error(fmt.Errorf("real regtest control response: %w", err))
		}
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// The browser calls this once with all sender pages closed. It can replace
// only the current coinbase-only block in the already verified owned Core.
func manualColdForkAction(core proxyForkCore, sink string) http.HandlerFunc {
	used := false
	return func(w http.ResponseWriter, r *http.Request) {
		var expected struct {
			Hash   string `json:"hash"`
			Height int    `json:"height"`
		}
		if used || json.NewDecoder(http.MaxBytesReader(w, r.Body, 512)).Decode(&expected) != nil ||
			expected.Height < 2 || !rgbPeerTxID.MatchString(expected.Hash) {
			http.Error(w, "invalid one-shot shallow fork request", http.StatusBadRequest)
			return
		}
		get := func(dst any, args ...string) bool {
			raw, err := core.call(r.Context(), args...)
			return err == nil && json.Unmarshal(raw, dst) == nil
		}
		readBest := func() (string, bool) {
			raw, err := core.call(r.Context(), "getbestblockhash")
			hash := strings.TrimSpace(string(raw)) // bitcoin-cli prints scalar strings without JSON quotes.
			return hash, err == nil && rgbPeerTxID.MatchString(hash)
		}
		type header struct {
			Hash          string
			Previous      string `json:"previousblockhash"`
			Height        int
			Confirmations int
			Tx            []string
		}
		best, bestOK := readBest()
		var old header
		var mempool []string
		if !bestOK || best != expected.Hash ||
			!get(&old, "getblock", best, "1") || old.Hash != best || old.Height != expected.Height ||
			old.Confirmations != 1 || !rgbPeerTxID.MatchString(old.Previous) || len(old.Tx) != 1 ||
			!get(&mempool, "getrawmempool") || len(mempool) != 0 {
			http.Error(w, "require the active empty Regtest tip and empty mempool", http.StatusConflict)
			return
		}
		used = true
		_, err := core.call(r.Context(), "invalidateblock", old.Hash)
		best, bestOK = readBest()
		if err != nil || !bestOK || best != old.Previous {
			http.Error(w, "owned Core did not return to the expected parent", http.StatusInternalServerError)
			return
		}
		var mined struct{ Hash string }
		var next header
		minedOK := get(&mined, "generateblock", sink, "[]")
		best, bestOK = readBest()
		if !minedOK || !rgbPeerTxID.MatchString(mined.Hash) ||
			mined.Hash == old.Hash || !bestOK || best != mined.Hash ||
			!get(&next, "getblock", best, "1") || next.Hash != best || next.Height != old.Height ||
			next.Previous != old.Previous || next.Confirmations != 1 || len(next.Tx) != 1 {
			http.Error(w, "owned Core did not adopt the expected replacement block", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"height": next.Height, "hash": next.Hash, "parent": next.Previous})
	}
}

// Read that run's original Core transitions, never its concurrently-mutated
// public channel DTO. The original wallet operation remains the real verdict.
type rgbPeerReadyLog struct {
	path, channel, script, outpoint string
	file                            *os.File
	start, next                     int64
	enabled, saved, confirmed       bool
}

var rgbPeerTxID = regexp.MustCompile(`^[0-9a-f]{64}$`)

func startRGBPeerReadyController(t *testing.T, address string, mine func(string, int),
	network *realSatoshiNet, channel string, crossObserved bool) string {
	t.Helper()
	if crossObserved {
		// Only the PWA-tagged caller admits an owned, non-probe observe token.
		require.Equal(t, "TestSDKPWARealRegtestRGBCrossLayerBrowser", t.Name())
		require.Nil(t, network.fakeL1)
	} else {
		require.Equal(t, "TestPWARegtestRGBSharedBrowser", t.Name())
	}
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"))
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	require.Empty(t, os.Getenv("SAT20_REAL_PWA_EXISTING_URL"))
	require.Nil(t, network.rgbDepositFork)
	require.Len(t, network.Nodes, 2)
	require.NotNil(t, network.Core)
	require.NotNil(t, network.Bootstrap)
	require.NotSame(t, network.Core, network.Bootstrap)
	require.NotNil(t, network.Core.Client)
	require.NotNil(t, network.Bootstrap.Client)
	runtime := os.Getenv("SAT20_REAL_REGTEST_RUNTIME")
	require.True(t, filepath.IsAbs(runtime))
	path := filepath.Join(runtime, "nodes-anchor", "core", "btcd.stdout.log")
	require.Equal(t, path, network.Core.logFile, "must be the owned Core stdout")
	script, err := wallet.GetPkScriptFromAddress(channel)
	require.NoError(t, err)
	peer := &rgbPeerReadyLog{path: path, channel: channel, script: hex.EncodeToString(script)}
	t.Cleanup(func() {
		if peer.file != nil {
			_ = peer.file.Close()
		}
	})
	return startSDKPWARegtestBitcoinControllerInternal(t, address, mine, nil, nil, peer, network)
}

func (p *rgbPeerReadyLog) pin(snapshot *posPWASnapshot, funding string) bool {
	if len(snapshot.Nodes) != 2 {
		return false
	}
	var exact *posPWAAnchorEvidence
	for i := range snapshot.Anchors {
		anchor := &snapshot.Anchors[i]
		if strings.HasPrefix(anchor.FundingOutpoint, funding+":") {
			if exact != nil {
				return false
			}
			exact = anchor
		}
	}
	if exact == nil || !exact.NativeProof || !rgbPeerTxID.MatchString(exact.TxID) || exact.Height <= 0 ||
		exact.Height > snapshot.Height || slices.Contains(snapshot.MempoolTxIDs, exact.TxID) ||
		exact.Value != 0 || len(exact.Outputs) == 0 {
		return false
	}
	out := exact.Outputs[0]
	if out.N != 0 || out.Value != 0 || out.PkScript != p.script || len(out.Assets) != 1 {
		return false
	}
	asset := &out.Assets[0]
	if asset.Name.Protocol != "rgb11" || asset.Name.Type != "f" || asset.BindingSat != 0 || asset.Amount.Sign() <= 0 {
		return false
	}
	p.outpoint = exact.TxID + ":0"
	return true
}

func (p *rgbPeerReadyLog) serve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Channel string `json:"channel"`
		Anchor  string `json:"anchor"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil || req.Channel != p.channel {
		http.Error(w, "invalid owned private RGB readiness request", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/private-rgb-core-arm" {
		if req.Anchor != "" || p.file != nil {
			http.Error(w, "private RGB readiness can be armed only once", http.StatusConflict)
			return
		}
		if !p.arm() {
			http.Error(w, "owned Core readiness log unavailable", http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"armed": true})
		return
	}
	if p.file == nil || p.outpoint == "" || req.Anchor != p.outpoint {
		http.Error(w, "private RGB Anchor readiness is not bound", http.StatusConflict)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		ready, valid := p.read()
		if !valid {
			http.Error(w, "owned Core readiness log changed or exceeded its read bound", http.StatusBadGateway)
			return
		}
		if ready {
			_ = json.NewEncoder(w).Encode(map[string]bool{"ready": true})
			return
		}
		select {
		case <-ctx.Done():
			http.Error(w, fmt.Sprintf("Core did not finish this exact private RGB splice (enabled=%t saved_ready=%t anchor_confirmed=%t)",
				p.enabled, p.saved, p.confirmed), http.StatusGatewayTimeout)
			return
		case <-tick.C:
		}
	}
}

func (p *rgbPeerReadyLog) arm() bool {
	info, err := os.Lstat(p.path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return false
	}
	file, err := os.Open(p.path)
	if err != nil {
		return false
	}
	current, err := file.Stat()
	if err != nil || !os.SameFile(info, current) || current.Size() < info.Size() {
		_ = file.Close()
		return false
	}
	p.file, p.start, p.next = file, current.Size(), current.Size()
	return true
}

func (p *rgbPeerReadyLog) read() (ready, valid bool) {
	const readLimit = 8 << 20
	info, err := p.file.Stat()
	current, pathErr := os.Lstat(p.path)
	if err != nil || pathErr != nil || !current.Mode().IsRegular() || current.Mode().Perm() != 0o600 ||
		!os.SameFile(info, current) || info.Size() < p.next || info.Size()-p.start > readLimit {
		return false, false
	}
	reader := bufio.NewReader(io.NewSectionReader(p.file, p.next, info.Size()-p.next))
	pending := "L2 utxo " + p.outpoint + " is pending\n"
	enabled := "L2 utxo " + p.outpoint + " is enabled\n"
	saved := "SaveChannelInDB succ. " + p.channel + "  10\n"
	confirmed := "L2 Tx confirmed: " + strings.TrimSuffix(p.outpoint, ":0") + "\n"
	finalized := "handleSplicingInChannelReady channel ready: " + p.channel + "\n"
	for {
		line, err := reader.ReadString('\n')
		if err == io.EOF {
			// Leave an in-flight write unread until its full line arrives.
			return false, true
		}
		if err != nil {
			return false, false
		}
		p.next += int64(len(line))
		const layout = "2006-01-02 15:04:05"
		if len(line) <= len(layout) {
			continue
		}
		message, ok := strings.CutPrefix(line[len(layout):], " [info] default: ")
		if !ok || (message != pending && message != enabled && message != saved &&
			message != confirmed && message != finalized) {
			continue
		}
		if _, err := time.Parse(layout, line[:len(layout)]); err != nil {
			continue
		}
		// The runtime promotion logs inside the channel lock; a same-channel
		// READY save and the exact anchor's local confirmation precede the
		// original finalizer. A later pending record invalidates this sequence.
		switch message {
		case pending, enabled:
			p.enabled, p.saved, p.confirmed = message == enabled, false, false
		case saved:
			p.saved = p.enabled
		case confirmed:
			p.confirmed = p.saved
		case finalized:
			if p.confirmed {
				return true, true
			}
		}
	}
}

var localPoolChannel = regexp.MustCompile(`^bcrt1[0-9a-z]+$`)

func isLocalRGBPool(url string) bool {
	channel, asset, kind, err := wallet.ParseContractURL(url)
	if err != nil || kind != wallet.TEMPLATE_CONTRACT_TRANSCEND || !localPoolChannel.MatchString(channel) {
		return false
	}
	name := wallet.ParseAssetString(asset)
	return name != nil && name.String() == asset && name.Type == "f" && rgb11wallet.IsCanonicalAssetName(*name)
}

func readSpliceCloseReadiness(w http.ResponseWriter, r *http.Request, core *testHarness) {
	var req struct {
		ResvID       string `json:"resv_id"`
		TxID         string `json:"txid"`
		Channel      string `json:"channel"`
		CommitHeight *int   `json:"commit_height"`
		ChannelPoint string `json:"channel_point"`
		Funding      string `json:"funding"`
		Anchor       string `json:"anchor"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048)).Decode(&req); err != nil {
		http.Error(w, "invalid splice readiness request", http.StatusBadRequest)
		return
	}
	id, err := strconv.ParseInt(req.ResvID, 10, 64)
	tx, txErr := btcwire.NewOutPointFromString(req.TxID + ":0")
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != req.ResvID || txErr != nil || tx.Hash.String() != req.TxID ||
		!strings.HasPrefix(req.Channel, "bcrt1") || len(req.Channel) > 90 || strings.ContainsAny(req.Channel, "/?#%") || core == nil {
		http.Error(w, "invalid splice readiness identity", http.StatusBadRequest)
		return
	}
	if req.CommitHeight != nil && (*req.CommitHeight <= 0 || !strings.HasPrefix(req.ChannelPoint, req.TxID+":") ||
		!strings.HasPrefix(req.Funding, req.TxID+":") || !strings.HasSuffix(req.Anchor, ":0")) {
		http.Error(w, "invalid confirmed splice readiness request", http.StatusBadRequest)
		return
	}
	var result struct {
		Matched bool `json:"matched"`
		Active  bool `json:"active"`
	}
	write := func() {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	}
	base := "http://" + core.stpAddr + "/regtest/info/"
	var reply struct {
		Code *int
		Msg  string
		Resv *string `json:"resvs"`
	}
	if err := posPWAReadJSON(base+"resv/"+req.ResvID, &reply); err != nil || reply.Code == nil || reply.Resv == nil {
		http.Error(w, "Core splice readiness unavailable", http.StatusBadGateway)
		return
	}
	if *reply.Code == 0 {
		var active struct {
			Id         int64
			ChannelId  string
			Status     wallet.ResvStatus
			SplicingTx *btcwire.MsgTx
		}
		if err := json.Unmarshal([]byte(*reply.Resv), &active); err != nil || active.Id != id ||
			active.ChannelId != req.Channel || active.SplicingTx == nil || active.SplicingTx.TxID() != req.TxID {
			http.Error(w, "Core splice reservation did not match", http.StatusBadGateway)
			return
		}
		result.Active = active.Status >= wallet.RS_SPLICINGIN_STARTED && active.Status <= wallet.RS_SPLICINGIN_ANCHOR_BROADCASTED
		result.Matched = result.Active
		write()
		return
	}
	if *reply.Code != -1 || reply.Msg != "not found" || *reply.Resv != "" {
		http.Error(w, "unexpected Core splice reservation response", http.StatusBadGateway)
		return
	}
	if req.CommitHeight != nil {
		var channel struct {
			Code    *int
			Channel *struct {
				ChannelId     string
				Status        wallet.ChannelStatus
				CommitHeight  int
				ChanPoint     string
				FundingUtxos  []string
				UtxoL2        []struct{ OutPointStr string } `json:"UtxosL2"`
				PendingUtxos  []string
				PendingUtxoL2 []struct{} `json:"pendingUtxosL2"`
			}
		}
		if err := posPWAReadJSON(base+"channel/"+url.PathEscape(req.Channel), &channel); err != nil ||
			channel.Code == nil || *channel.Code != 0 || channel.Channel == nil {
			http.Error(w, "Core channel readiness unavailable", http.StatusBadGateway)
			return
		}
		current := channel.Channel
		if current.ChannelId == req.Channel && current.Status == wallet.CS_READY && current.CommitHeight == *req.CommitHeight &&
			current.ChanPoint == req.ChannelPoint && slices.Contains(current.FundingUtxos, req.Funding) &&
			current.PendingUtxos != nil && len(current.PendingUtxos) == 0 && current.PendingUtxoL2 != nil && len(current.PendingUtxoL2) == 0 {
			result.Matched = slices.ContainsFunc(current.UtxoL2, func(output struct{ OutPointStr string }) bool {
				return output.OutPointStr == req.Anchor
			})
		}
	}
	write()
}

func waitRGBPeerL1(ctx context.Context, network *realSatoshiNet, contract string, height int) error {
	for _, node := range []*testHarness{network.Bootstrap, network.Core} {
		for {
			raw, err := rgb11RegtestContractRead(node, "/info/contract/"+contract)
			var runtime wallet.ContractRuntimeBase
			if err == nil {
				if err := json.Unmarshal(raw, &runtime); err != nil {
					return fmt.Errorf("%s: invalid contract status: %w", node.role, err)
				}
				if runtime.IsActive() && runtime.CurrBlockL1 >= height {
					break
				}
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("%s: expected active %s at L1 %d, got %d (read error %v): %w",
					node.role, contract, height, runtime.CurrBlockL1, err, ctx.Err())
			case <-time.After(time.Second):
			}
		}
	}
	return nil
}

func waitRGBPeerDeposit(ctx context.Context, network *realSatoshiNet, contract, outpoint string) error {
	for _, node := range []*testHarness{network.Bootstrap, network.Core} {
		for {
			var item wallet.InvokeItem
			raw, err := rgb11RegtestContractRead(node, "/info/contract/item/inutxo/"+contract+"/"+outpoint)
			if err == nil {
				if err := json.Unmarshal(raw, &item); err != nil {
					return fmt.Errorf("%s: invalid invoke item: %w", node.role, err)
				}
				if !item.FromL1 || item.OrderType != wallet.ORDERTYPE_DEPOSIT || item.InUtxo != outpoint ||
					!strings.HasSuffix(contract, "_"+item.AssetName+"_transcend.tc") {
					return fmt.Errorf("%s: unexpected deposit for %s", node.role, outpoint)
				}
				break
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("%s did not index RGB deposit %s: %v: %w", node.role, outpoint, err, ctx.Err())
			case <-time.After(time.Second):
			}
		}
	}
	return nil
}

func activateSDKPWARegtestPOSV2(t *testing.T, ctx context.Context, network *realSatoshiNet,
	ordinaryA *wallet.Manager, activationHeight int32) (map[string]any, error) {
	t.Helper()
	return activateNativeIfacePOS(t, ctx, network, ordinaryA, activationHeight, func() ([]string, error) {
		var pool []string
		err := json.Unmarshal(realRegtestBitcoinCLI(t, "getrawmempool"), &pool)
		return pool, err
	})
}

func activateNativeIfacePOS(t *testing.T, ctx context.Context, network *realSatoshiNet,
	ordinaryA *wallet.Manager, activationHeight int32, readL1Pool func() ([]string, error)) (map[string]any, error) {
	t.Helper()
	require.NotNil(t, network)
	require.NotNil(t, ordinaryA)
	require.Equal(t, activationHeight, satschaincfg.RegressionNetParams.POSV2Height)
	require.Equal(t, activationHeight, satschaincfg.TestNetParams.POSV2Height)
	startHash, startHeight, err := network.Bootstrap.Client.GetBestBlock()
	require.NoError(t, err)
	require.Less(t, startHeight, activationHeight-1, "activation driver must begin below H-1")
	for _, node := range network.Nodes {
		hash, height, err := node.Client.GetBestBlock()
		require.NoError(t, err)
		require.Equal(t, startHeight, height)
		require.Equal(t, *startHash, *hash)
		mining, err := node.Client.GetGenerate()
		require.NoError(t, err)
		require.True(t, mining, "%s transaction-gated miner must already be scheduled", node.role)
	}
	assertDrained := func() (int, error) {
		l1Pending, err := readL1Pool()
		if err != nil {
			return 0, err
		}
		var snetPendingCount int
		for _, node := range network.Nodes {
			snetPending, err := node.Client.GetRawMempool()
			if err != nil {
				return 0, err
			}
			if len(snetPending) != 0 {
				return 0, fmt.Errorf("activation requires drained mempools: L1=%d %s SatoshiNet=%d", len(l1Pending), node.role, len(snetPending))
			}
			snetPendingCount += len(snetPending)
		}
		if len(l1Pending) != 0 {
			return 0, fmt.Errorf("activation requires drained L1 mempool: %d pending", len(l1Pending))
		}
		return snetPendingCount, nil
	}
	if _, err := assertDrained(); err != nil {
		return nil, err
	}
	balance := ordinaryA.GetAssetBalance_SatsNet("", wallet.ParseAssetString(wallet.PLAIN_ASSET.String()))
	if balance == nil || balance.Sign() <= 0 {
		return nil, fmt.Errorf("ordinary-1 has no existing spendable SatoshiNet plain balance for real activation transactions")
	}
	steps := make([]map[string]any, 0, int(activationHeight+1-startHeight))
	var hMinus1, atH, hPlus1 map[string]any
	var restartEvidence map[string]any
	for expectedHeight := startHeight + 1; expectedHeight <= activationHeight+1; expectedHeight++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		baselineHash, baselineHeight, err := network.Bootstrap.Client.GetBestBlock()
		require.NoError(t, err)
		require.Equal(t, expectedHeight-1, baselineHeight,
			"only one real SDK transaction may advance each scheduled activation height")
		baselineBlock := blockAtHeight(t, network.Bootstrap, baselineHeight)
		requireE2EAccountWrite(t, ordinaryA)
		submittedAt := time.Now()
		tx, err := ordinaryA.SendAssets_SatsNet(ordinaryA.GetWallet().GetAddress(), wallet.PLAIN_ASSET.String(), "10000", nil)
		require.NoError(t, err, "ordinary-1 real SDK self-send for POS activation height %d", expectedHeight)
		require.NotNil(t, tx)
		txID := tx.TxID()
		// The scheduled miner may confirm this transaction before SendAssets returns;
		// the wait below checks its exact canonical block and both indexes directly.
		blockHash, confirmedHeight, submitToConfirm, blockInterval := waitForScheduledSatsNetTx(t,
			network, txID, submittedAt, baselineHeight, baselineHash, baselineBlock.Header.Timestamp)
		require.Equal(t, expectedHeight, confirmedHeight, "one transaction must confirm at its exact scheduled height")
		if _, err := assertDrained(); err != nil {
			return nil, err
		}
		activeForBlock := satschaincfg.RegressionNetParams.POSV2Active(confirmedHeight)
		sdkAnchorOutputsActive, err := ordinaryA.AnchorOutputsActive()
		require.NoError(t, err, "native SDK must read the same indexed activation schedule")
		step := map[string]any{
			"txid": txID, "height": confirmedHeight, "hash": blockHash,
			"pos_v2_active": activeForBlock, "sdk_anchor_outputs_active": sdkAnchorOutputsActive,
			"l1_pending": 0, "snet_mempool": 0,
			"submit_to_confirm": submitToConfirm.String(), "block_timestamp_interval": blockInterval.String(),
		}
		steps = append(steps, step)
		switch confirmedHeight {
		case activationHeight - 1:
			require.False(t, activeForBlock, "H-1 must retain the legacy block format")
			require.True(t, sdkAnchorOutputsActive, "at H-1 the SDK must select the H format for its next invoice")
			hMinus1 = step
			beforeHash, beforeHeight, err := network.Core.Client.GetBestBlock()
			require.NoError(t, err)
			require.Equal(t, activationHeight-1, beforeHeight)
			require.Equal(t, blockHash, beforeHash.String())
			restartCtx, cancel := context.WithTimeout(ctx, rpcReadyTimeout)
			defer cancel()
			if err := posPWAStopNode(restartCtx, network.Core); err != nil {
				return nil, err
			}
			if err := posPWARestartNode(restartCtx, network.Core); err != nil {
				return nil, err
			}
			afterHash, afterHeight, err := network.Core.Client.GetBestBlock()
			require.NoError(t, err, "read immediate same-DB tip before peer reconnection")
			require.Equal(t, beforeHeight, afterHeight)
			require.Equal(t, *beforeHash, *afterHash)
			require.NoError(t, connectNode(network.Core, network.Bootstrap))
			require.NoError(t, joinBlocks(network.Nodes))
			waitSDKPWARegtestIndexes(t, network)
			for _, node := range network.Nodes {
				waitSDKPWARegtestManagerHealth(t, node)
				require.Eventually(t, func() bool {
					mining, readErr := node.Client.GetGenerate()
					return readErr == nil && mining
				}, rpcReadyTimeout, 200*time.Millisecond, "%s scheduled miner did not resume after normal restart", node.role)
			}
			restartEvidence = map[string]any{
				"before_height": beforeHeight, "before_hash": beforeHash.String(),
				"after_height": afterHeight, "after_hash": afterHash.String(), "generate": true,
			}
		case activationHeight:
			require.True(t, activeForBlock, "H must activate the POS v2 block format")
			require.True(t, sdkAnchorOutputsActive)
			atH = step
		case activationHeight + 1:
			require.True(t, activeForBlock, "H+1 must remain on the POS v2 block format")
			require.True(t, sdkAnchorOutputsActive)
			hPlus1 = step
		}
	}
	require.NotNil(t, hMinus1)
	require.NotNil(t, atH)
	require.NotNil(t, hPlus1)
	require.NotNil(t, restartEvidence)
	return map[string]any{
		"start_height": startHeight, "start_hash": startHash.String(), "activation_height": activationHeight,
		"steps": steps, "h_minus_1": hMinus1, "restart": restartEvidence, "h": atH, "h_plus_1": hPlus1,
	}, nil
}

func readSDKPWARegtestSatoshiNetSnapshot(network *realSatoshiNet, after int32) (*posPWASnapshot, error) {
	hash, height, err := network.Bootstrap.Client.GetBestBlock()
	if err != nil {
		return nil, err
	}
	result := &posPWASnapshot{Height: height, Hash: hash.String(), Nodes: []posPWANodeState{}, Anchors: []posPWAAnchorEvidence{}, MempoolTxIDs: []string{}}
	for _, node := range network.Nodes {
		if node.Client == nil {
			continue
		}
		best, tip, err := node.Client.GetBestBlock()
		if err != nil {
			return nil, err
		}
		base, err := node.IndexerURL("regtest")
		if err != nil {
			return nil, err
		}
		var indexed struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
			Data struct {
				Height int32 `json:"height"`
			} `json:"data"`
		}
		if err := posPWAReadJSON(base+"/bestheight", &indexed); err != nil {
			return nil, err
		}
		if indexed.Code != 0 {
			return nil, fmt.Errorf("%s actual indexer: %s", node.role, indexed.Msg)
		}
		result.Nodes = append(result.Nodes, posPWANodeState{Role: node.role, Height: tip, Hash: best.String(), APIHeight: indexed.Data.Height})
	}
	for h := after + 1; h <= height; h++ {
		blockHash, err := network.Bootstrap.Client.GetBlockHash(int64(h))
		if err != nil {
			return nil, err
		}
		block, err := network.Bootstrap.Client.GetBlock(blockHash)
		if err != nil {
			return nil, err
		}
		for _, tx := range block.Transactions {
			if !blockchain.IsAnchorTx(tx) {
				continue
			}
			info, err := anchortx.ParseAnchorScript(tx.TxIn[0].SignatureScript)
			if err != nil {
				return nil, err
			}
			anchor := posPWAAnchorEvidence{TxID: tx.TxID(), Height: h, FundingOutpoint: info.Utxo, Value: info.Value,
				Version: tx.Version, LockTime: tx.LockTime, Sequence: tx.TxIn[0].Sequence, Outputs: []posPWAAnchorOutput{}}
			_, present, err := sindexercommon.NativeAssetProof(tx)
			if err != nil {
				return nil, fmt.Errorf("Anchor %s native proof: %w", anchor.TxID, err)
			}
			anchor.NativeProof = present
			for n, output := range tx.TxOut {
				anchor.Outputs = append(anchor.Outputs, posPWAAnchorOutput{N: n, Value: output.Value, Assets: output.Assets.Clone(), PkScript: hex.EncodeToString(output.PkScript)})
			}
			result.Anchors = append(result.Anchors, anchor)
		}
	}
	mempool, err := network.Bootstrap.Client.GetRawMempool()
	if err != nil {
		return nil, err
	}
	for _, id := range mempool {
		result.MempoolTxIDs = append(result.MempoolTxIDs, id.String())
	}
	sort.Strings(result.MempoolTxIDs)
	return result, nil
}

// Only for the shared Market fixture. Observe both pools separately and
// refuse the sample if either canonical tip moved during the read.
func rgbMarketPendingCounts(network *realSatoshiNet, snap *posPWASnapshot) ([2]int, error) {
	var counts [2]int
	if network.Core == nil || network.Bootstrap == nil || network.Core == network.Bootstrap || len(snap.Nodes) != 2 {
		return counts, fmt.Errorf("need the two distinct owned Market nodes")
	}
	nodes := [2]*testHarness{network.Core, network.Bootstrap}
	checkTip := func(node *testHarness) error {
		if node.Client == nil {
			return fmt.Errorf("missing %s RPC client", node.role)
		}
		hash, height, err := node.Client.GetBestBlock()
		if err != nil {
			return err
		}
		if height != snap.Height || hash.String() != snap.Hash {
			return fmt.Errorf("%s tip changed during shared Market observation", node.role)
		}
		return nil
	}
	for _, node := range nodes {
		if err := checkTip(node); err != nil {
			return counts, err
		}
	}
	for i, node := range nodes {
		pool, err := node.Client.GetRawMempool()
		if err != nil {
			return counts, err
		}
		counts[i] = len(pool)
	}
	for _, node := range nodes {
		if err := checkTip(node); err != nil {
			return counts, err
		}
	}
	return counts, nil
}

// Confirm only the transaction already submitted by the SDK WASM case. The
// controller's common response path performs the existing node/indexer alignment.
func waitForSDKPWARegtestBrowserTx(ctx context.Context, network *realSatoshiNet, txid string,
	baselineHeight int32, baselineHashText string) (map[string]any, int32, error) {
	hash, err := chainhash.NewHashFromStr(txid)
	if err != nil || len(txid) != 64 {
		return nil, 0, fmt.Errorf("invalid SatoshiNet txid")
	}
	baselineHash, err := chainhash.NewHashFromStr(baselineHashText)
	if err != nil || baselineHeight < 0 || len(baselineHashText) != 64 {
		return nil, 0, fmt.Errorf("invalid pre-submit SatoshiNet baseline")
	}
	actualBaseline, err := network.Bootstrap.Client.GetBlockHash(int64(baselineHeight))
	if err != nil || *actualBaseline != *baselineHash {
		return nil, 0, fmt.Errorf("pre-submit SatoshiNet baseline is stale")
	}
	waitCtx, cancel := context.WithTimeout(ctx, 150*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		verbose, lookupErr := network.Bootstrap.Client.GetRawTransactionVerbose(hash)
		if lookupErr == nil && verbose.Confirmations > 0 && verbose.BlockHash != "" {
			confirmedHash, parseErr := chainhash.NewHashFromStr(verbose.BlockHash)
			if parseErr != nil {
				return nil, 0, parseErr
			}
			if *confirmedHash == *baselineHash {
				return nil, 0, fmt.Errorf("SatoshiNet transaction did not advance beyond the pre-submit tip")
			}
			_, bestHeight, bestErr := network.Bootstrap.Client.GetBestBlock()
			if bestErr != nil {
				return nil, 0, bestErr
			}
			for height := baselineHeight + 1; height <= bestHeight; height++ {
				blockHash, hashErr := network.Bootstrap.Client.GetBlockHash(int64(height))
				if hashErr != nil {
					return nil, 0, hashErr
				}
				block, readErr := network.Bootstrap.Client.GetBlock(blockHash)
				if readErr != nil {
					return nil, 0, readErr
				}
				if len(block.Transactions) <= 1 {
					return nil, 0, fmt.Errorf("scheduled SatoshiNet confirmation mined an empty block at height %d", height)
				}
				if *blockHash != *confirmedHash {
					continue
				}
				for _, candidate := range block.Transactions {
					if candidate.TxID() == txid {
						return map[string]any{"txid": txid, "confirmed_height": height,
							"confirmed_block_hash": confirmedHash.String()}, height, nil
					}
				}
				return nil, 0, fmt.Errorf("reported transaction is absent from its canonical confirmation block")
			}
			return nil, 0, fmt.Errorf("reported transaction confirmation is not in the canonical chain after baseline")
		}
		select {
		case <-waitCtx.Done():
			return nil, 0, fmt.Errorf("real scheduled miner did not confirm transaction %s: %w", txid, waitCtx.Err())
		case <-ticker.C:
		}
	}
}

// This controller observes the real registered hierarchy and replays the
// canonical chain through the existing MiningSequenceMgr. Its cursor is only
// in memory for the lifetime of this test process.
type sdkPWARegtestPOSController struct {
	t                           *testing.T
	network                     *realSatoshiNet
	b0                          *wallet.Manager
	sequence                    *sindexercommon.MiningSequenceMgr
	bootstrapPubKey, corePubKey string
	minerPubKey, b0PubKey       string
	roles                       map[string]string
	lastHeight                  int32
	lastHash                    chainhash.Hash
	proofs                      []posPWABlockEvidence
	rotationChecked             bool
	offlineHeight               int32
}

func newSDKPWARegtestPOSController(t *testing.T, network *realSatoshiNet, b0 *wallet.Manager,
	minerPubKey string) *sdkPWARegtestPOSController {
	t.Helper()
	require.NotNil(t, network)
	require.NotNil(t, network.Miner)
	require.NotNil(t, b0)
	require.Equal(t, int32(32), satschaincfg.RegressionNetParams.POSV2Height)
	bootstrapPubKey, corePubKey := network.Bootstrap.nodePubKey, network.Core.nodePubKey
	minerBytes, err := hex.DecodeString(minerPubKey)
	require.NoError(t, err)
	coreBytes, err := hex.DecodeString(corePubKey)
	require.NoError(t, err)
	minerInfo, err := b0.GetIndexerRPCClient_SatsNet().GetMinerInfo(minerBytes)
	require.NoError(t, err)
	require.NotNil(t, minerInfo)
	require.Equal(t, corePubKey, minerInfo.ServerNode)
	require.Greater(t, minerInfo.AscendHeight, 0)
	require.NotEmpty(t, minerInfo.AscendUtxo)
	coreInfo, err := b0.GetIndexerRPCClient_SatsNet().GetCoreNodeInfo(coreBytes)
	require.NoError(t, err)
	require.NotNil(t, coreInfo)
	child := coreInfo.ChildMiners[minerPubKey]
	require.NotNil(t, child, "A1 must be present in the actual Core child hierarchy")
	require.Equal(t, minerInfo.AscendHeight, child.AscendHeight)
	require.Equal(t, minerInfo.AscendUtxo, child.AscendUtxo)

	base, err := network.Core.IndexerURL("regtest")
	require.NoError(t, err)
	var all struct {
		Code int      `json:"code"`
		Msg  string   `json:"msg"`
		Data []string `json:"data"`
	}
	require.NoError(t, posPWAReadJSON(base+"/v3/corenode/all", &all))
	require.Zero(t, all.Code, all.Msg)
	nodes := make(map[string]*sindexercommon.CoreNodeInfo, len(all.Data))
	for _, pubKey := range all.Data {
		var response struct {
			Code int                          `json:"code"`
			Msg  string                       `json:"msg"`
			Data *sindexercommon.CoreNodeInfo `json:"data"`
		}
		endpoint := base + "/v3/corenode/info/" + url.PathEscape(pubKey)
		require.NoError(t, posPWAReadJSON(endpoint, &response))
		require.Zero(t, response.Code, response.Msg)
		require.NotNil(t, response.Data)
		nodes[pubKey] = response.Data
	}
	require.Contains(t, nodes, bootstrapPubKey)
	require.Contains(t, nodes, corePubKey)
	require.Contains(t, coreInfo.ChildMiners, minerPubKey)
	sequence := sindexercommon.NewMiningSequenceMgr(&satschaincfg.RegressionNetParams)
	require.NoError(t, sequence.Init(nodes, 0, ""), "initialize the real registered hierarchy from genesis")
	genesis, err := network.Bootstrap.Client.GetBlockHash(0)
	require.NoError(t, err)
	activeWallet := b0.GetWallet()
	require.NotNil(t, activeWallet)
	require.Equal(t, uint32(0), b0.GetCurrentAccountId(), "native controller must use B0 account 0")
	return &sdkPWARegtestPOSController{
		t: t, network: network, b0: b0, sequence: sequence, bootstrapPubKey: bootstrapPubKey,
		corePubKey: corePubKey, minerPubKey: minerPubKey,
		b0PubKey:   hex.EncodeToString(activeWallet.GetPubKey().SerializeCompressed()),
		roles:      map[string]string{bootstrapPubKey: "bootstrap", corePubKey: "core", minerPubKey: "miner"},
		lastHeight: 0, lastHash: *genesis, proofs: []posPWABlockEvidence{},
	}
}

func (p *sdkPWARegtestPOSController) sync() error {
	canonical, err := p.network.Bootstrap.Client.GetBlockHash(int64(p.lastHeight))
	if err != nil {
		return err
	}
	if *canonical != p.lastHash {
		return fmt.Errorf("canonical chain changed at verified height %d", p.lastHeight)
	}
	_, tip, err := p.network.Bootstrap.Client.GetBestBlock()
	if err != nil {
		return err
	}
	if tip < p.lastHeight {
		return fmt.Errorf("canonical tip %d is below verified cursor %d", tip, p.lastHeight)
	}
	for height := p.lastHeight + 1; height <= tip; height++ {
		hash, err := p.network.Bootstrap.Client.GetBlockHash(int64(height))
		if err != nil {
			return err
		}
		block, err := p.network.Bootstrap.Client.GetBlock(hash)
		if err != nil {
			return err
		}
		if block.Header.PrevBlock != p.lastHash {
			return fmt.Errorf("H%d does not extend verified canonical parent", height)
		}
		if len(block.Transactions) < 2 || len(block.Transactions[0].TxIn) != 1 {
			return fmt.Errorf("H%d is empty or lacks one real coinbase input", height)
		}
		coinbase := block.Transactions[0]
		rewardAddress := sindexercommon.GetMiningAddress(block, &satschaincfg.RegressionNetParams)
		if rewardAddress == "" {
			return fmt.Errorf("H%d has no actual mining reward address", height)
		}
		if satschaincfg.RegressionNetParams.POSV2Active(height) {
			if err := p.verifyPOSBlock(height, block, coinbase, rewardAddress); err != nil {
				return fmt.Errorf("verify real POS block H%d: %w", height, err)
			}
		} else if err := p.sequence.CheckMiningAddr(coinbase, int(height), rewardAddress); err != nil {
			return fmt.Errorf("verify scheduled legacy producer H%d: %w", height, err)
		}
		if err := p.sequence.MoveMiningAddr(int(height), rewardAddress); err != nil {
			return fmt.Errorf("advance real mining sequence at H%d: %w", height, err)
		}
		p.lastHeight, p.lastHash = height, *hash
	}
	return nil
}

func (p *sdkPWARegtestPOSController) verifyPOSBlock(height int32, block *swire.MsgBlock,
	coinbase *swire.MsgTx, rewardAddress string) error {
	slot := p.sequence.GetCurrentMiningInfo()
	if slot == nil {
		return fmt.Errorf("no scheduled slot at H%d", height)
	}
	producer, approver, reward, err := p.sequence.POSMiningInfo(coinbase, int(height))
	if err != nil {
		return fmt.Errorf("identify signed producer: %w", err)
	}
	rewardByProducer, err := p.sequence.POSReward(int(height), producer)
	if err != nil {
		return err
	}
	if reward != rewardAddress || rewardByProducer != rewardAddress {
		return fmt.Errorf("H%d reward address %s differs from sequence reward %s/%s", height, rewardAddress, reward, rewardByProducer)
	}
	address, err := btcutil.DecodeAddress(reward, &satschaincfg.RegressionNetParams)
	if err != nil {
		return err
	}
	expectedScript, err := txscript.PayToAddrScript(address)
	if err != nil {
		return err
	}
	if len(coinbase.TxOut) == 0 || coinbase.TxOut[0].Value <= 0 || !bytes.Equal(coinbase.TxOut[0].PkScript, expectedScript) {
		return fmt.Errorf("H%d coinbase does not pay the dynamically selected slot reward", height)
	}
	if len(coinbase.TxIn[0].Witness) != 2 {
		return fmt.Errorf("H%d must carry the exact POS witness and approval", height)
	}
	bootstrapBytes, err := hex.DecodeString(approver)
	if err != nil {
		return err
	}
	bootstrapKey, err := secp256k1.ParsePubKey(bootstrapBytes)
	if err != nil {
		return err
	}
	approval, err := ecdsa.ParseDERSignature(coinbase.TxIn[0].Witness[1])
	if err != nil {
		return err
	}
	if !anchortx.VerifyMessage(bootstrapKey,
		sindexercommon.POSApprovalMessage(satschaincfg.RegressionNetParams.Net, height, block.BlockHash()), approval) {
		return fmt.Errorf("H%d approval does not bind the real network, height and block hash", height)
	}
	if err := blockchain.ValidatePOSWitnessCommitment(btcutil.NewBlock(block), false); err != nil {
		return err
	}
	slotRole, producerRole, approverRole := p.roles[slot.PubKey], p.roles[producer], p.roles[approver]
	if slotRole == "" || producerRole == "" || approverRole == "" {
		return fmt.Errorf("H%d references an unregistered role slot=%s producer=%s approval=%s", height, slot.PubKey, producer, approver)
	}
	p.proofs = append(p.proofs, posPWABlockEvidence{Height: height, Hash: block.BlockHash().String(),
		Slot: slotRole, Producer: producerRole, RewardScript: hex.EncodeToString(coinbase.TxOut[0].PkScript)})
	return nil
}

func (p *sdkPWARegtestPOSController) produce(ctx context.Context) error {
	if p.network.Miner == nil || (p.network.Miner.Client == nil && p.offlineHeight == 0) {
		return fmt.Errorf("cannot advance a real Miner slot without the Miner node unless it is explicitly offline")
	}
	manager := p.b0
	manager.Start()
	ready := false
	for !ready {
		if err := ctx.Err(); err != nil {
			manager.Stop()
			return err
		}
		ready = manager.IsReady()
		if !ready {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if manager.GetCurrentAccountId() != 0 || hex.EncodeToString(manager.GetWallet().GetPubKey().SerializeCompressed()) != p.b0PubKey {
		manager.Stop()
		return fmt.Errorf("native heartbeat writer is not the selected B0 account 0")
	}
	tx, err := manager.SendAssets_SatsNet(manager.GetWallet().GetAddress(), wallet.PLAIN_ASSET.String(), "1000", nil)
	manager.Stop()
	if err != nil {
		return fmt.Errorf("real B0 SDK self-send heartbeat: %w", err)
	}
	if tx == nil {
		return fmt.Errorf("real B0 SDK heartbeat returned no transaction")
	}
	txID := tx.TxID()
	hash, err := chainhash.NewHashFromStr(txID)
	if err != nil {
		return err
	}
	deadline := time.NewTicker(200 * time.Millisecond)
	defer deadline.Stop()
	for {
		verbose, lookupErr := p.network.Bootstrap.Client.GetRawTransactionVerbose(hash)
		if lookupErr == nil && verbose.BlockHash != "" {
			blockHash, parseErr := chainhash.NewHashFromStr(verbose.BlockHash)
			if parseErr != nil {
				return parseErr
			}
			block, blockErr := p.network.Bootstrap.Client.GetBlock(blockHash)
			if blockErr != nil {
				return blockErr
			}
			found := false
			for _, candidate := range block.Transactions {
				if candidate.TxID() == txID {
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("reported confirmed B0 heartbeat %s is absent from its block", txID)
			}
			return p.sync()
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("B0 heartbeat %s did not confirm: %w", txID, ctx.Err())
		case <-deadline.C:
		}
	}
}

func (p *sdkPWARegtestPOSController) handle(ctx context.Context, action string) (map[string]any, error) {
	switch action {
	case "/rotation":
		if p.rotationChecked {
			return nil, fmt.Errorf("real producer rotation already verified")
		}
		if err := p.sync(); err != nil {
			return nil, err
		}
		start, firstProof := p.lastHeight+1, len(p.proofs)
		seenSlots, seenProducers := map[string]bool{}, map[string]bool{}
		for i := 0; i < 18 && (len(seenSlots) < 3 || len(seenProducers) < 3); i++ {
			if err := p.produce(ctx); err != nil {
				return nil, err
			}
			proof := p.proofs[len(p.proofs)-1]
			seenSlots[proof.Slot], seenProducers[proof.Producer] = true, true
		}
		if len(seenSlots) != 3 || len(seenProducers) != 3 {
			return nil, fmt.Errorf("actual dynamic rotation did not prove all three slots and producers: slots=%v producers=%v", seenSlots, seenProducers)
		}
		p.rotationChecked = true
		return map[string]any{"start_height": start, "end_height": p.lastHeight,
			"slots": seenSlots, "producers": seenProducers, "proofs": append([]posPWABlockEvidence(nil), p.proofs[firstProof:]...)}, nil
	case "/miner-offline":
		if !p.rotationChecked {
			return nil, fmt.Errorf("prove the complete three-producer rotation before taking Miner offline")
		}
		for i := 0; i < 18; i++ {
			slot := p.sequence.GetCurrentMiningInfo()
			if slot == nil {
				return nil, fmt.Errorf("dynamic mining sequence has no next slot")
			}
			if slot.PubKey == p.minerPubKey {
				break
			}
			if err := p.produce(ctx); err != nil {
				return nil, err
			}
		}
		slot := p.sequence.GetCurrentMiningInfo()
		if slot == nil || slot.PubKey != p.minerPubKey {
			return nil, fmt.Errorf("could not reach A1's actual scheduled slot")
		}
		p.offlineHeight = p.lastHeight + 1
		if err := posPWAStopNode(ctx, p.network.Miner); err != nil {
			return nil, err
		}
		firstProof := len(p.proofs)
		if err := p.produce(ctx); err != nil {
			return nil, err
		}
		if len(p.proofs) != firstProof+1 || p.proofs[firstProof].Height != p.offlineHeight ||
			p.proofs[firstProof].Slot != "miner" || p.proofs[firstProof].Producer != "core" {
			return nil, fmt.Errorf("offline A1 slot did not produce a Core-signed real substitution at H%d", p.offlineHeight)
		}
		return map[string]any{"offline_height": p.offlineHeight, "slot": "miner", "producer": "core",
			"proof": p.proofs[firstProof]}, nil
	case "/restore-miner":
		if p.offlineHeight == 0 || p.network.Miner == nil || p.network.Miner.Client != nil {
			return nil, fmt.Errorf("A1 Miner is not in the verified offline state")
		}
		if err := posPWARestartNode(ctx, p.network.Miner); err != nil {
			return nil, err
		}
		if err := connectNode(p.network.Miner, p.network.Core); err != nil {
			return nil, err
		}
		if err := connectNode(p.network.Miner, p.network.Bootstrap); err != nil {
			return nil, err
		}
		if err := joinBlocks(sdkPWARegtestOnlineNodes(p.network)); err != nil {
			return nil, err
		}
		waitSDKPWARegtestIndexes(p.t, p.network)
		if err := p.sync(); err != nil {
			return nil, err
		}
		start, firstProof := p.lastHeight+1, len(p.proofs)
		for i := 0; i < 18; i++ {
			if err := p.produce(ctx); err != nil {
				return nil, err
			}
			proof := p.proofs[len(p.proofs)-1]
			if proof.Slot == "miner" && proof.Producer == "miner" {
				return map[string]any{"start_height": start, "end_height": p.lastHeight,
					"restored_miner_proof": proof, "proofs": append([]posPWABlockEvidence(nil), p.proofs[firstProof:]...)}, nil
			}
		}
		return nil, fmt.Errorf("restored A1 account did not sign its real scheduled Miner slot")
	case "/restart-core":
		if p.offlineHeight == 0 || p.network.Miner == nil || p.network.Miner.Client == nil {
			return nil, fmt.Errorf("restore and verify the registered Miner before Core restart")
		}
		beforeHash, beforeHeight, err := p.network.Bootstrap.Client.GetBestBlock()
		if err != nil {
			return nil, err
		}
		if err := posPWAStopNode(ctx, p.network.Core); err != nil {
			return nil, err
		}
		if err := posPWARestartNode(ctx, p.network.Core); err != nil {
			return nil, err
		}
		if err := connectNode(p.network.Core, p.network.Bootstrap); err != nil {
			return nil, err
		}
		if err := joinBlocks(sdkPWARegtestOnlineNodes(p.network)); err != nil {
			return nil, err
		}
		waitSDKPWARegtestIndexes(p.t, p.network)
		afterHash, afterHeight, err := p.network.Core.Client.GetBestBlock()
		if err != nil {
			return nil, err
		}
		if afterHeight != beforeHeight || *afterHash != *beforeHash {
			return nil, fmt.Errorf("normal Core restart changed the canonical tip")
		}
		if err := p.sync(); err != nil {
			return nil, err
		}
		return map[string]any{"height": afterHeight, "hash": afterHash.String(), "normal_restart": true}, nil
	default:
		return nil, fmt.Errorf("unsupported real POS action %s", action)
	}
}

func sdkPWARegtestOnlineNodes(network *realSatoshiNet) []*testHarness {
	online := make([]*testHarness, 0, len(network.Nodes))
	for _, node := range network.Nodes {
		if node.Client != nil {
			online = append(online, node)
		}
	}
	return online
}

func rgb11RegtestContractRead(node *testHarness, path string) ([]byte, error) {
	var response wallet.ContractStatusResp
	if err := posPWAReadJSON("http://"+node.stpAddr+"/regtest"+path, &response); err != nil {
		return nil, err
	}
	if response.Code != 0 {
		return nil, fmt.Errorf("%s contract read: %s", node.role, response.Msg)
	}
	return []byte(response.Status), nil
}

func rgb11RegtestContractHistory(node *testHarness, contract string) ([]wallet.InvokeItem, error) {
	raw, err := rgb11RegtestContractRead(node, "/info/contract/history/"+contract+"?start=0&limit=100")
	if err != nil {
		return nil, err
	}
	var history struct {
		Data []wallet.InvokeItem `json:"data"`
	}
	if err := json.Unmarshal(raw, &history); err != nil {
		return nil, err
	}
	return history.Data, nil
}
