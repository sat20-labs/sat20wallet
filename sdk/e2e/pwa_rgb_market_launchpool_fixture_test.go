//go:build pwa

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/txscript"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/satoshinet/blockchain"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	swire "github.com/sat20-labs/satoshinet/wire"
	"github.com/stretchr/testify/require"
)

type rgbLaunchFixture struct {
	Asset      string `json:"asset"`
	Contract   string `json:"contract"`
	STP        string `json:"stpURL"`
	Address    string `json:"address"`
	PkScript   string `json:"pkScript"`
	PoolScript string `json:"poolScript"`
	Amount     string `json:"amount"`
	Cost       string `json:"cost"`
	Supply     string `json:"supply"`
}

type rgbLaunchStatus struct {
	wallet.ContractRuntimeBase
	Anchor string            `json:"AnchorTxId"`
	Mint   string            `json:"MintTxId"`
	Source string            `json:"rgbSourcePoint"`
	Kind   string            `json:"contractType"`
	Supply int64             `json:"maxSupply"`
	Ran    int               `json:"HasRun"`
	Asset  indexer.AssetName `json:"assetName"`
	Input  *wallet.Decimal   `json:"TotalInputAssets"`
	AMM    string            `json:"AmmContractURL"`
	AMMID  int64             `json:"AmmResvId"`
	Minted *wallet.Decimal   `json:"TotalMinted"`
	Paid   *wallet.Decimal   `json:"TotalOutputAssets"`
	Pool   *wallet.Decimal   `json:"AssetAmtInPool"`
	Sats   int64             `json:"SatsValueInPool"`
}

// Setup runs only with the runner-owned Regtest Core, Bootstrap, and funded
// ordinary accounts. There is no Launchpool mint, close, or distribution
// request here: full supply installation is the ordinary Transcend workflow.
func prepareRGBLaunchFixture(t *testing.T, network *realSatoshiNet, payer, clock *wallet.Manager,
	mine func(string, int)) rgbLaunchFixture {
	t.Helper()
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"))
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	require.NotNil(t, network)
	require.NotNil(t, network.Core)
	require.NotNil(t, network.Bootstrap)
	require.NotNil(t, mine)
	for _, endpoint := range []string{network.Core.managementAddr, network.Core.stpAddr, network.Bootstrap.stpAddr} {
		host, port, err := net.SplitHostPort(endpoint)
		require.NoError(t, err)
		require.True(t, net.ParseIP(host).IsLoopback() && port != "", "only the original loopback Regtest nodes")
	}

	for _, actor := range []*wallet.Manager{payer, clock} {
		require.NotNil(t, actor)
		require.NotNil(t, actor.GetWallet())
		require.Zero(t, actor.GetCurrentAccountId())
		attachRGB11RegtestWallet(t, actor, network)
		requireE2EAccountWrite(t, actor)
	}
	addr := payer.GetWallet().GetAddress()
	clockAddr := clock.GetWallet().GetAddress()
	coreKey := keyFromMnemonic(t, coreMnemonic, 0)
	require.Equal(t, network.Core.nodePubKey, hex.EncodeToString(coreKey.PubKey().SerializeCompressed()))
	coreL1 := wallet.PublicKeyToP2TRAddress(coreKey.PubKey())
	coreL2 := wallet.PublicKeyToP2TRAddress_SatsNet(coreKey.PubKey())
	require.True(t, strings.HasPrefix(addr, "bcrt1"))
	require.NotEqual(t, addr, clockAddr)
	require.NotEqual(t, addr, coreL2)
	require.NotEqual(t, clockAddr, coreL2)

	const supply, amount, feeRate = int64(400000), int64(200000), int64(2)
	plain := wallet.PLAIN_ASSET.String()
	coreIndex := sdkPWARegtestL2Indexer(t, network.Core)
	for _, funding := range []struct {
		addr string
		min  int64
	}{{coreL2, 5000}, {clockAddr, 2000}} {
		if gap := funding.min - sdkPWARegtestL2PlainBalance(t, coreIndex, funding.addr); gap > 0 {
			tx, err := payer.SendAssets_SatsNet(funding.addr, plain, strconv.FormatInt(gap, 10), nil)
			require.NoError(t, err)
			require.NotNil(t, tx)
			waitRGB11RegtestL2Transaction(t, payer, network, tx.TxID())
		}
	}
	available, _, err := payer.GetAssetAmountForJS_SatsNet(addr, plain)
	require.NoError(t, err)
	require.NotNil(t, available)
	require.Greater(t, available.Int64(), amount+wallet.DEFAULT_FEE_SATSNET, "real participant must afford full allocation and network fee")

	// Give the issuing Core separate confirmed Bitcoin carriers for its real
	// genesis and transfer. Capture the currently owned Core log before
	// Ordinary-2 sends or mines the existing funding transaction.
	waitFunding := rgbLaunchFundingGate(t, network.Core, clock)
	funding, _, err := clock.BatchSendPlainSats(coreL1, 100000, 3, feeRate, nil)
	require.NoError(t, err)
	confirmSDKPWARegtestL1Transactions(t, clock, []string{funding}, mine)
	waitFunding(funding)
	var pending []string
	require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getrawmempool"), &pending))
	require.Empty(t, pending, "the fixture may only confirm its own installation traffic")

	terms := wallet.NewLaunchPoolContract()
	terms.MaxSupply, terms.LaunchRatio, terms.MintAmtPerSat, terms.Limit = supply, 50, 1, amount
	issue := wallet.RGB11IssueRequest{Schema: "NIA", Ticker: "MKTLNCH", Name: "Regtest RGB Market Launch",
		Precision: 0, MinConfirmations: 1}
	body, err := json.Marshal(map[string]any{"index": 0, "template": terms.TemplateName, "content": terms.Content(),
		"feeRate": feeRate, "local": true, "requestId": "pwa-regtest-rgb-market-launch", "rgbIssue": issue})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://"+network.Core.managementAddr+"/local/contract/deploy", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	res, err := (&http.Client{Timeout: rpcReadyTimeout}).Do(req)
	require.NoError(t, err)
	var created struct {
		Code     *int   `json:"code"`
		Msg      string `json:"msg"`
		Tx       string `json:"txId"`
		ID       int64  `json:"resvId"`
		Contract string `json:"contractUrl"`
	}
	require.Equal(t, http.StatusOK, res.StatusCode)
	err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&created)
	require.NoError(t, res.Body.Close())
	require.NoError(t, err)
	require.NotNil(t, created.Code)
	require.Zero(t, *created.Code, "existing Core RGB Launchpool prepare/deploy: %s", created.Msg)
	require.Positive(t, created.ID)
	require.True(t, created.Tx == "" || len(created.Tx) == 64, "deployment may be accepted before the Anchor exists")
	channel, asset, template, err := wallet.ParseContractURL(created.Contract)
	require.NoError(t, err)
	require.Equal(t, wallet.TEMPLATE_CONTRACT_LAUNCHPOOL, template)
	poolScript, err := wallet.GetPkScriptFromAddress_SatsNet(channel)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(asset, "rgb11:f:mktlnch@"))
	require.Len(t, asset, len("rgb11:f:mktlnch@")+4)
	canonical := wallet.ParseAssetString(asset)
	require.NotNil(t, canonical)
	mintPoint := rgbLaunchAwaitMint(ctx, t, network.Core, clock, created.ID, created.Contract, channel, asset, supply, mine)

	// The original STP monitor resumes the installation after the exact
	// Bitcoin carrier confirms. Only the existing L2 clock can help a
	// transaction-gated activation after the actual installation.
	var state rgbLaunchStatus
	pulses := 0
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		ready := true
		wantsBlock := false
		var firstAnchor string
		for _, node := range []*testHarness{network.Core, network.Bootstrap} {
			status, readErr := readRGBLaunchStatus(node, created.Contract)
			if readErr != nil || status.ResvId != created.ID || status.Kind != template || status.Asset != *canonical ||
				status.Supply != supply || !strings.HasPrefix(mintPoint, status.Mint+":") ||
				status.Ran != 1 || status.Status != wallet.CONTRACT_STATUS_READY ||
				!status.IsActive_SatsNet() || len(status.Anchor) != 64 {
				ready = false
			}
			if node == network.Core {
				firstAnchor = status.Anchor
			} else if status.Anchor != firstAnchor {
				ready = false
			}
			if readErr == nil && status.Ran == 1 && status.EnableBlock != wallet.INIT_ENABLE_BLOCK &&
				status.EnableBlock > status.CurrBlock {
				wantsBlock = true
			}
			if node == network.Core {
				state = status
			}
		}
		require.NoError(t, ctx.Err(), "Launchpool installation must complete on both original nodes")
		if ready {
			break
		}
		if wantsBlock {
			pulses++
			require.LessOrEqual(t, pulses, 6, "unexpected activation duration")
			require.NoError(t, rgbLaunchPulse(ctx, network, clock))
		}
		select {
		case <-ctx.Done():
			t.Fatalf("Launchpool did not automatically install on both peers: %v", ctx.Err())
		case <-tick.C:
		}
	}
	if created.Tx != "" {
		require.Equal(t, created.Tx, state.Anchor, "an immediate deploy TxID must be the same final Anchor")
	}
	rgbLaunchCheckAnchor(ctx, t, network, mintPoint, state.Anchor, channel, poolScript, *canonical, supply)
	for _, node := range []*testHarness{network.Core, network.Bootstrap} {
		status, err := readRGBLaunchStatus(node, created.Contract)
		require.NoError(t, err)
		require.Equal(t, state.Anchor, status.Anchor)
		require.NotNil(t, status.Input)
		require.Equal(t, strconv.FormatInt(supply, 10), status.Input.String())
		rows, err := rgb11RegtestContractHistory(node, created.Contract)
		require.NoError(t, err)
		require.Empty(t, rows, "the browser must make this Launchpool's first mint")
		rgbLaunchEmpty(t, node, addr, asset)
	}
	script, err := wallet.GetPkScriptFromAddress_SatsNet(addr)
	require.NoError(t, err)
	return rgbLaunchFixture{Asset: asset, Contract: created.Contract, STP: "http://" + network.Core.stpAddr + "/regtest",
		Address: addr, PkScript: hex.EncodeToString(script), PoolScript: hex.EncodeToString(poolScript),
		Amount: strconv.FormatInt(amount, 10),
		Cost:   strconv.FormatInt(amount, 10), Supply: strconv.FormatInt(supply, 10)}
}

// This test-only observer follows the runner-owned Core stdout. The L1
// indexer can see funding before Core's SDK has acknowledged the same block.
func rgbLaunchFundingGate(t *testing.T, core *testHarness, clock *wallet.Manager) func(string) {
	t.Helper()
	require.Equal(t, "core", core.role)
	cmd, exited := core.cmd, core.exited
	require.NotNil(t, cmd)
	require.NotNil(t, exited)
	writer, ok := cmd.Stdout.(*os.File)
	require.True(t, ok, "Core stdout must be the original log file")
	path := core.LogFile()
	log, err := os.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, log.Close()) })
	original, err := writer.Stat()
	require.NoError(t, err)
	require.True(t, original.Mode().IsRegular())

	var seen int64
	logSize := func() int64 {
		t.Helper()
		require.True(t, core.cmd == cmd && core.exited == exited && core.LogFile() == path,
			"the original Core log owner must not change")
		select {
		case <-exited:
			t.Fatal("original Core exited before funding readiness")
		default:
		}
		current, err := os.Stat(path)
		require.NoError(t, err)
		require.True(t, os.SameFile(original, current), "the original Core log must not rotate")
		require.GreaterOrEqual(t, current.Size(), seen, "the original Core log must not truncate")
		seen = current.Size()
		return seen
	}
	opened, err := log.Stat()
	require.NoError(t, err)
	require.True(t, os.SameFile(original, opened), "the observer must read the owned Core stdout")

	type btcTip struct {
		Chain  string `json:"chain"`
		Height int    `json:"blocks"`
		Hash   string `json:"bestblockhash"`
	}
	readTip := func() btcTip {
		t.Helper()
		var tip btcTip
		require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getblockchaininfo"), &tip))
		require.Equal(t, "regtest", tip.Chain)
		require.Positive(t, tip.Height)
		require.Len(t, tip.Hash, 64)
		return tip
	}
	prior := readTip()
	offset := logSize()
	require.Positive(t, offset, "capture a live Core log before funding")
	prefix := make([]byte, min(offset, 128))
	start := offset - int64(len(prefix))
	n, err := log.ReadAt(prefix, start)
	require.NoError(t, err)
	require.Equal(t, len(prefix), n)
	skipLine := prefix[len(prefix)-1] != '\n'
	probe := make([]byte, len(prefix))
	return func(funding string) {
		t.Helper()
		var tx struct {
			ID            string `json:"txid"`
			Block         string `json:"blockhash"`
			Confirmations int    `json:"confirmations"`
		}
		require.NoError(t, json.Unmarshal(realRegtestBitcoinCLI(t, "getrawtransaction", funding, "true"), &tx))
		require.Equal(t, funding, tx.ID)
		require.Len(t, tx.Block, 64)
		require.Equal(t, 1, tx.Confirmations, "the original funding must be in the only newly mined Bitcoin block")
		height := prior.Height + 1
		l1 := clock.GetIndexerClient()
		checkTip := func() {
			t.Helper()
			tip := readTip()
			require.Equal(t, height, tip.Height, "no additional Bitcoin block may precede Launchpool deployment")
			require.Equal(t, tx.Block, tip.Hash, "the exact funding block must remain the Bitcoin tip")
			parent := strings.TrimSpace(string(realRegtestBitcoinCLI(t, "getblockhash", strconv.Itoa(prior.Height))))
			require.Equal(t, prior.Hash, parent, "the existing Bitcoin tip must remain the funding block's parent")
			info, err := l1.GetTxInfo(funding)
			require.NoError(t, err)
			require.NotNil(t, info)
			require.Equal(t, funding, info.TxID)
			require.EqualValues(t, height, info.BlockHeight)
			require.EqualValues(t, 1, info.Confirmations)
			require.Equal(t, height, l1.GetSyncHeight(), "Bitcoin and the original L1 indexer must share this exact tip")
			hash, err := l1.GetBlockHash(height)
			require.NoError(t, err)
			require.Equal(t, tx.Block, hash)
		}

		checkTip()
		message := []byte("server mainnet synced to block " + strconv.Itoa(height))
		ctx, cancel := context.WithTimeout(t.Context(), rpcReadyTimeout)
		defer cancel()
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			end := logSize()
			n, err := log.ReadAt(probe, start)
			require.NoError(t, err)
			require.True(t, n == len(prefix) && bytes.Equal(prefix, probe), "the original Core log prefix must not change")
			r := bufio.NewReader(io.NewSectionReader(log, offset, end-offset))
			for offset < end && ctx.Err() == nil {
				line, err := r.ReadSlice('\n')
				if err == io.EOF {
					break // An unfinished line cannot acknowledge a block; reread it later.
				}
				offset += int64(len(line))
				if err == bufio.ErrBufferFull {
					skipLine = true // An oversized line cannot be the original short receipt.
					continue
				}
				require.NoError(t, err)
				if !skipLine {
					stamp, body, ok := bytes.Cut(line[:len(line)-1], []byte(" [info] default: "))
					if ok && bytes.Equal(body, message) {
						if _, err := time.Parse("2006-01-02 15:04:05", string(stamp)); err == nil {
							logSize()
							checkTip()
							t.Logf("Launchpool funding acknowledged by original Core L1 monitor at height %d", height)
							return
						}
					}
				}
				skipLine = false
			}
			select {
			case <-ctx.Done():
				t.Fatalf("original Core L1 monitor did not acknowledge exact Launchpool funding height %d: %v", height, ctx.Err())
			case <-tick.C:
			}
		}
	}
}

// Only the existing reservation may name the single Bitcoin self-installation
// transaction. The exact signed-intent commitment identifies its business use;
// the raw transaction must spend the existing issuance source into the pool.
func rgbLaunchAwaitMint(ctx context.Context, t *testing.T, core *testHarness, clock *wallet.Manager,
	id int64, contract, channel, asset string, supply int64, mine func(string, int)) string {
	t.Helper()
	quantity := strconv.FormatInt(supply, 10)
	intent, err := json.Marshal(wallet.RGB11ContractDepositIntent{Version: wallet.RGB11ContractDepositVersion,
		ContractURL: contract, Recipient: channel, AssetName: asset, Amount: quantity})
	require.NoError(t, err)
	digest := sha256.Sum256(append([]byte("sat20/rgb11-contract-deposit/intent/v1\x00"), intent...))
	memo, err := txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).
		AddData([]byte("STP/RGB/DEP/1")).AddData(digest[:]).Script()
	require.NoError(t, err)
	script, err := wallet.GetPkScriptFromAddress(channel)
	require.NoError(t, err)
	cli, dir, port := os.Getenv("SAT20_REAL_BITCOIN_CLI"), os.Getenv("SAT20_REAL_BITCOIN_DATADIR"), os.Getenv("SAT20_REAL_BITCOIN_RPC_PORT")
	rpc := func(args ...string) ([]byte, error) {
		return runRegtestCLI(ctx, cli, dir, port, args...)
	}
	l1 := clock.GetIndexerClient()
	var mint, source, point string
	var mined bool
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()

	for {
		require.NoError(t, ctx.Err(), "original Launchpool reservation did not yield an exact confirmed install carrier")
		state, err := readRGBLaunchStatus(core, contract)
		if err == nil {
			require.Equal(t, id, state.ResvId)
			require.Equal(t, channel, state.ChannelAddr)
			require.Equal(t, wallet.TEMPLATE_CONTRACT_LAUNCHPOOL, state.Kind)
			require.Equal(t, asset, state.Asset.String())
			require.Equal(t, supply, state.Supply)
			if state.Mint != "" {
				if mint == "" {
					mint, source = state.Mint, state.Source
					decoded, err := hex.DecodeString(mint)
					require.NoError(t, err)
					require.Len(t, decoded, 32)
					require.NotEmpty(t, source, "the signed launch terms must expose the fixed issuance source")
				}
				require.Equal(t, mint, state.Mint, "the original reservation must never replace the install transaction")
				require.Equal(t, source, state.Source)
				var tx struct {
					ID            string `json:"txid"`
					Hex           string `json:"hex"`
					Block         string `json:"blockhash"`
					Confirmations int    `json:"confirmations"`
				}
				raw, err := rpc("getrawtransaction", mint, "true")
				if err == nil {
					require.NoError(t, json.Unmarshal(raw, &tx))
					require.Equal(t, mint, tx.ID)
					btc, err := wallet.DecodeMsgTx(tx.Hex)
					require.NoError(t, err)
					require.Equal(t, mint, btc.TxHash().String())
					var inputs, targets, commits int
					vout := -1
					for _, input := range btc.TxIn {
						if input.PreviousOutPoint.String() == source {
							inputs++
						}
					}
					for n, out := range btc.TxOut {
						if bytes.Equal(script, out.PkScript) {
							targets++
							vout = n
							require.EqualValues(t, 330, out.Value, "the original P2WSH carrier must have its exact dust value")
						}
						if bytes.Equal(memo, out.PkScript) {
							commits++
							require.Zero(t, out.Value)
						}
					}
					require.Equal(t, 1, inputs, "the install must actually spend the exact signed issuance source")
					require.Equal(t, 1, targets, "the install must contain one exact pool carrier")
					require.Equal(t, 1, commits, "the install must commit the exact pool, asset and full supply")
					point = fmt.Sprintf("%s:%d", mint, vout)
					require.GreaterOrEqual(t, tx.Confirmations, 0, "installation must not be on an orphan branch")
					if tx.Confirmations == 0 && !mined {
						raw, err := rpc("getrawmempool")
						require.NoError(t, err)
						var pending []string
						require.NoError(t, json.Unmarshal(raw, &pending))
						if len(pending) != 0 {
							require.Equal(t, []string{mint}, pending, "the fixture must never mine unrelated Bitcoin transactions")
							require.NoError(t, ctx.Err())
							mined = true
							mine(clock.GetWallet().GetAddressByIndex(1), 1)
						}
					} else if tx.Confirmations > 0 {
						require.Len(t, tx.Block, 64)
						var block struct {
							Hash   string   `json:"hash"`
							Height int64    `json:"height"`
							Txs    []string `json:"tx"`
						}
						raw, err := rpc("getblock", tx.Block, "1")
						require.NoError(t, err)
						require.NoError(t, json.Unmarshal(raw, &block))
						require.Equal(t, tx.Block, block.Hash)
						require.Positive(t, block.Height)
						require.Contains(t, block.Txs, mint)
						if mined {
							require.Len(t, block.Txs, 2, "the sole fixture block must be coinbase plus the exact installation")
							require.Equal(t, mint, block.Txs[1])
						}
						best, err := rpc("getblockhash", strconv.FormatInt(block.Height, 10))
						require.NoError(t, err)
						require.Equal(t, block.Hash, strings.TrimSpace(string(best)))
						info, err := l1.GetTxInfo(mint)
						if err == nil && info != nil && info.TxID == mint && info.Confirmations > 0 && info.BlockHeight == block.Height {
							indexed, err := l1.GetBlockHash(int(block.Height))
							if err == nil && indexed == block.Hash {
								t.Logf("Launchpool exact Bitcoin installation carrier confirmed at height %d", block.Height)
								return point
							}
						}
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no verified original Launchpool Bitcoin install carrier before deadline: %v", ctx.Err())
		case <-tick.C:
		}
	}
}

func rgbLaunchCheckAnchor(ctx context.Context, t *testing.T, network *realSatoshiNet, point, anchor, channel string,
	script []byte, asset indexer.AssetName, supply int64) {
	t.Helper()
	var firstHeight int32
	var firstHash string
	for _, node := range []*testHarness{network.Core, network.Bootstrap} {
		require.NoError(t, ctx.Err())
		l2 := sdkPWARegtestL2Indexer(t, node)
		mapping, err := l2.GetAscendData(point)
		require.NoError(t, err)
		require.NotNil(t, mapping)
		require.Equal(t, point, mapping.FundingUtxo)
		require.Equal(t, anchor, mapping.AnchorTxId)
		require.Equal(t, channel, mapping.Address)
		height := int32(mapping.Height)
		require.Positive(t, height)
		requireSDKPWARegtestTxIndexed(t, node, anchor, height)
		block := blockAtHeight(t, node, height)
		if node == network.Core {
			firstHeight, firstHash = height, block.BlockHash().String()
		} else {
			require.Equal(t, firstHeight, height)
			require.Equal(t, firstHash, block.BlockHash().String())
		}
		matches := 0
		for _, tx := range block.Transactions {
			if tx.TxID() != anchor {
				continue
			}
			matches++
			require.True(t, blockchain.IsAnchorTx(tx))
			require.NotEmpty(t, tx.TxIn)
			proof, err := wallet.ParseStandardAnchorScript(tx.TxIn[0].SignatureScript)
			require.NoError(t, err)
			require.Equal(t, point, proof.Utxo)
			_, hasProof, err := sindexer.NativeAssetProof(tx)
			require.NoError(t, err)
			require.True(t, hasProof)
			require.NotEmpty(t, tx.TxOut)
			require.Equal(t, script, tx.TxOut[0].PkScript)
			require.Zero(t, tx.TxOut[0].Value)
			require.Len(t, tx.TxOut[0].Assets, 1)
			got := tx.TxOut[0].Assets[0]
			require.Equal(t, asset, got.Name)
			require.Equal(t, strconv.FormatInt(supply, 10), got.Amount.String())
			require.Zero(t, got.BindingSat)
		}
		require.Equal(t, 1, matches, "both canonical chains must contain the exact unchanged verified Launchpool Anchor")
	}
}

func readRGBLaunchStatus(node *testHarness, contract string) (rgbLaunchStatus, error) {
	var status rgbLaunchStatus
	raw, err := rgb11RegtestContractRead(node, "/info/contract/"+contract)
	if err == nil {
		err = json.Unmarshal(raw, &status)
	}
	return status, err
}

func rgbLaunchEmpty(t *testing.T, node *testHarness, addr, asset string) {
	t.Helper()
	base, err := node.IndexerURL("regtest")
	require.NoError(t, err)
	canonical := wallet.ParseAssetString(asset)
	require.NotNil(t, canonical)
	info := sdkPWARegtestL2Indexer(t, node).GetTickInfo(canonical)
	require.NotNil(t, info, "verify exact RGB on this original index")
	require.Equal(t, asset, info.AssetName.String())
	require.Zero(t, info.Divisibility)
	var result struct {
		Code  *int              `json:"code"`
		Start *int64            `json:"start"`
		Total *uint64           `json:"total"`
		Data  []json.RawMessage `json:"data"`
	}
	require.NoError(t, posPWAReadJSON(base+"/v3/address/asset/"+url.PathEscape(addr)+"/"+url.PathEscape(asset), &result))
	require.NotNil(t, result.Code)
	require.Zero(t, *result.Code)
	require.NotNil(t, result.Start)
	require.Zero(t, *result.Start)
	require.NotNil(t, result.Total)
	require.Zero(t, *result.Total)
	require.NotNil(t, result.Data)
	require.Empty(t, result.Data)
}

func rgbLaunchPulse(ctx context.Context, network *realSatoshiNet, clock *wallet.Manager) error {
	tx, err := clock.SendAssets_SatsNet(clock.GetWallet().GetAddress(), wallet.PLAIN_ASSET.String(), "1000", nil)
	if err != nil {
		return fmt.Errorf("normal Regtest self-payment: %w", err)
	}
	if tx == nil {
		return fmt.Errorf("normal Regtest self-payment has no transaction")
	}
	start := time.NewTicker(250 * time.Millisecond)
	defer start.Stop()
	indexer := clock.GetIndexerRPCClient_SatsNet()
	txid := tx.TxID()
	for {
		if height, err := indexer.GetTxHeight(txid); err == nil && height > 0 {
			return joinBlocks(network.Nodes)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-start.C:
		}
	}
}

// The worker must run alongside the browser: the browser itself waits for the
// payout. Its return is separately joined before this Go acceptance can pass.
func startRGBLaunchPacer(t *testing.T, network *realSatoshiNet, clock *wallet.Manager, f rgbLaunchFixture) func() error {
	t.Helper()
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"))
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	require.NotEqual(t, f.Address, clock.GetWallet().GetAddress())
	p := rgbLaunchPacer{network: network, clock: clock, fixture: f}
	for i, node := range []*testHarness{network.Core, network.Bootstrap} {
		p.peers[i], p.indexes[i] = node, sdkPWARegtestL2Indexer(t, node)
		p.receipts[i] = openLaunchL2Receipt(t, node)
	}

	clock.Start()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	done := make(chan struct{})
	var result error
	t.Cleanup(func() {
		cancel()
		<-done
		clock.Stop()
	})
	go func() {
		defer close(done)
		result = p.run(ctx)
		// Log before signaling done, even when the browser fails first.
		outcome := "error"
		switch {
		case result == nil:
			outcome = "success"
		case errors.Is(result, context.DeadlineExceeded):
			outcome = "deadline"
		case errors.Is(result, context.Canceled):
			outcome = "canceled"
		}
		t.Logf("Launch pacer terminal: step=%s outcome=%s last_reason=%s height=%d", p.endStep, outcome, p.endReason, p.endHeight)
	}()
	return func() error {
		<-done
		return result
	}
}

type rgbLaunchL2Receipt struct {
	node       *testHarness
	file       *os.File
	initial    os.FileInfo
	generation <-chan struct{}
	offset     int64
	seen       int64
	last       int32
	tipHeight  int32
	tipHash    string
	skip       bool
}

func openLaunchL2Receipt(t *testing.T, node *testHarness) rgbLaunchL2Receipt {
	t.Helper()
	require.NotNil(t, node.cmd)
	require.NotNil(t, node.exited)
	out, ok := node.cmd.Stdout.(*os.File)
	require.True(t, ok)
	writer, err := out.Stat()
	require.NoError(t, err)
	log, err := os.Open(node.LogFile())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, log.Close()) })
	state, err := log.Stat()
	require.NoError(t, err)
	require.True(t, state.Mode().IsRegular() && os.SameFile(writer, state))
	require.Positive(t, state.Size())
	var last [1]byte
	_, err = log.ReadAt(last[:], state.Size()-1)
	require.NoError(t, err)
	return rgbLaunchL2Receipt{
		node: node, file: log, initial: state, generation: node.exited,
		offset: state.Size(), seen: state.Size(), last: -1, skip: last[0] != '\n',
	}
}

func (c *rgbLaunchL2Receipt) at(height int32, hash string) (bool, error) {
	select {
	case <-c.generation:
		return false, fmt.Errorf("%s original STP exited", c.node.role)
	default:
	}
	now, err := os.Stat(c.node.LogFile())
	if err != nil || c.node.exited != c.generation || !os.SameFile(c.initial, now) || now.Size() < c.seen {
		return false, fmt.Errorf("%s original STP receipt log changed", c.node.role)
	}
	// The existing receipt prints height, not hash. Pin every observed
	// canonical frontier, and reject any reorg or same-height hash change.
	if c.tipHash != "" {
		block, err := c.node.Client.GetBlockHash(int64(c.tipHeight))
		if err != nil {
			return false, nil
		}
		if height < c.tipHeight || block.String() != c.tipHash {
			return false, fmt.Errorf("%s canonical STP receipt height changed branch", c.node.role)
		}
	}
	best, current, err := c.node.Client.GetBestBlock()
	if err != nil || current != height {
		return false, nil
	}
	if best.String() != hash {
		return false, fmt.Errorf("%s canonical hash changed before STP receipt read", c.node.role)
	}
	c.tipHeight, c.tipHash = height, hash
	c.seen = now.Size()
	r := bufio.NewReader(io.NewSectionReader(c.file, c.offset, c.seen-c.offset))
	prefix := []byte(satoshinetSTPMode(c.node.role) + " satsnet synced to block ")
	for c.offset < c.seen {
		line, err := r.ReadSlice('\n')
		if err == io.EOF {
			break // Re-read the unfinished line rather than treating it as a receipt.
		}
		c.offset += int64(len(line))
		if err == bufio.ErrBufferFull {
			c.skip = true
			continue
		}
		if err != nil {
			return false, fmt.Errorf("%s cannot read owned STP receipts: %w", c.node.role, err)
		}
		if !c.skip {
			stamp, text, ok := bytes.Cut(line[:len(line)-1], []byte(" [info] default: "))
			if ok && bytes.HasPrefix(text, prefix) {
				_, stampErr := time.Parse("2006-01-02 15:04:05", string(stamp))
				value, heightErr := strconv.ParseInt(string(text[len(prefix):]), 10, 32)
				if stampErr == nil && heightErr == nil {
					c.last = int32(value)
				}
			}
		}
		c.skip = false
	}
	if c.last != height {
		return false, nil
	}
	best, current, err = c.node.Client.GetBestBlock()
	if err != nil || current != height {
		return false, nil
	}
	if best.String() != hash {
		return false, fmt.Errorf("%s canonical hash changed during STP receipt read", c.node.role)
	}
	return true, nil
}

type rgbLaunchClockEvidence struct {
	height     int32
	hash, txID string
}

type rgbLaunchPacer struct {
	clockEvidence *rgbLaunchClockEvidence // optional, populated only on full native proof
	network       *realSatoshiNet
	clock         *wallet.Manager
	fixture       rgbLaunchFixture
	peers         [2]*testHarness
	indexes       [2]*wallet.IndexerClient
	receipts      [2]rgbLaunchL2Receipt
	// Worker-local diagnostics; these never control scheduling or the returned error.
	endStep   string
	endReason string
	endHeight int32
}

// Check both original indexers and both native canonical blocks. This helper
// only returns an exact transaction when all four independent observations agree.
func (p *rgbLaunchPacer) confirmed(id string, tip int32) (*swire.MsgTx, int32) {
	if len(id) != 64 {
		return nil, 0
	}
	var result *swire.MsgTx
	var height int64
	var hash string
	for i, node := range p.peers {
		receipt, err := p.indexes[i].GetTxInfo(id)
		if err != nil || receipt == nil || receipt.TxID != id || receipt.Confirmations == 0 ||
			receipt.BlockHeight <= 0 || receipt.BlockHeight > int64(tip) {
			return nil, 0
		}
		blockHash, err := node.Client.GetBlockHash(receipt.BlockHeight)
		if err != nil || (i != 0 && (height != receipt.BlockHeight || hash != blockHash.String())) {
			return nil, 0
		}
		block, err := node.Client.GetBlock(blockHash)
		if err != nil || block.BlockHash() != *blockHash {
			return nil, 0
		}
		found := false
		for _, tx := range block.Transactions {
			if tx.TxID() == id {
				found, result = true, tx
			}
		}
		if !found {
			return nil, 0
		}
		height, hash = receipt.BlockHeight, blockHash.String()
	}
	return result, int32(height)
}

func (p *rgbLaunchPacer) frontier() (*posPWASnapshot, error) {
	p.endReason = "native-tip-unavailable"
	_, height, err := p.network.Bootstrap.Client.GetBestBlock()
	if err != nil {
		return nil, nil
	}
	p.endHeight = height
	p.endReason = "indexed-tips-not-aligned"
	tip, err := readSDKPWARegtestSatoshiNetSnapshot(p.network, height)
	if err != nil || tip.Height != height || len(tip.Nodes) != len(p.peers) {
		return nil, nil
	}
	for _, node := range tip.Nodes {
		if node.Height != tip.Height || node.APIHeight != tip.Height || node.Hash != tip.Hash {
			return nil, nil
		}
	}
	for i := range p.receipts {
		p.endReason = [2]string{"core-stp-receipt-pending", "bootstrap-stp-receipt-pending"}[i]
		at, err := p.receipts[i].at(tip.Height, tip.Hash)
		if err != nil {
			p.endReason = [2]string{"core-stp-receipt-error", "bootstrap-stp-receipt-error"}[i]
		}
		if err != nil || !at {
			return nil, err
		}
	}
	return tip, nil
}

func (p *rgbLaunchPacer) clockOne(ctx context.Context, tip *posPWASnapshot) (bool, error) {
	const amount = int64(1000)
	p.endReason = "clock-wallet-not-ready"
	if !p.clock.IsReady() {
		return false, nil
	}
	addr := p.clock.GetWallet().GetAddress()
	plain := wallet.PLAIN_ASSET.String()
	p.endReason = "clock-funds-unavailable"
	available, _, err := p.clock.GetAssetAmountForJS_SatsNet(addr, plain)
	if err != nil {
		return false, err
	}
	if available == nil || available.Int64() < amount+wallet.DEFAULT_FEE_SATSNET {
		return false, fmt.Errorf("Launch fixture clock cannot fund one ordinary plain self-payment")
	}
	p.endReason = "clock-output-script"
	script, err := wallet.GetPkScriptFromAddress_SatsNet(addr)
	if err != nil {
		return false, err
	}
	sameTip := func() bool {
		for _, node := range p.peers {
			hash, h, err := node.Client.GetBestBlock()
			if err != nil || h != tip.Height || hash.String() != tip.Hash {
				return false
			}
		}
		return true
	}
	p.endReason = "clock-tip-changed"
	if !sameTip() {
		return false, nil
	}
	p.endReason = "clock-mempool-not-quiet"
	for _, node := range p.peers {
		mempool, err := node.Client.GetRawMempool()
		if err != nil || len(mempool) != 0 {
			return false, nil // Existing business transactions can advance the real chain.
		}
	}
	p.endReason = "clock-tip-changed"
	if !sameTip() {
		return false, nil
	}
	p.endReason = "clock-context-ended"
	if err := ctx.Err(); err != nil {
		return false, err
	}
	p.endReason = "clock-submission-error"
	tx, err := p.clock.SendAssets_SatsNet(addr, plain, strconv.FormatInt(amount, 10), nil)
	if err != nil {
		return false, fmt.Errorf("one ordinary B0 self-payment (not retried): %w", err)
	}
	p.endReason = "clock-invalid-payment"
	if tx == nil || len(tx.TxOut) == 0 || !bytes.Equal(script, tx.TxOut[0].PkScript) ||
		tx.TxOut[0].Value != amount || len(tx.TxOut[0].Assets) != 0 {
		return false, fmt.Errorf("Launch clock did not return the reviewed plain self-payment")
	}
	id := tx.TxID()
	p.endReason = "clock-confirmation-error"
	receipt, h, err := waitForSDKPWARegtestBrowserTx(ctx, p.network, id, tip.Height, tip.Hash)
	if err != nil {
		return false, err
	}
	p.endHeight = h
	p.endReason = "clock-wrong-confirmation-height"
	if h != tip.Height+1 {
		return false, fmt.Errorf("Launch fixture clock was not confirmed at the exact next height")
	}
	// The original receipt is on Bootstrap. Core's native RPC can still
	// be at the exact signed parent while that same block reaches it.
	poll := time.NewTicker(250 * time.Millisecond)
	defer poll.Stop()
	var certifiedHash string
	for _, node := range p.peers {
		p.endReason = "clock-canonical-peer-wait"
		for {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			best, height, err := node.Client.GetBestBlock()
			if err != nil {
				return false, err
			}
			if height >= h {
				break
			}
			if height != tip.Height || best.String() != tip.Hash {
				p.endReason = "clock-canonical-parent-mismatch"
				return false, fmt.Errorf("%s native tip regressed or changed the pinned clock parent", node.role)
			}
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case <-poll.C:
			}
		}
		p.endReason = "clock-canonical-block-unavailable"
		hash, err := node.Client.GetBlockHash(int64(h))
		if err != nil {
			return false, err
		}
		block, err := node.Client.GetBlock(hash)
		if err != nil {
			return false, err
		}
		p.endReason = "clock-canonical-block-mismatch"
		if hash.String() != receipt["confirmed_block_hash"] || block.BlockHash() != *hash ||
			block.Header.PrevBlock.String() != tip.Hash || len(block.Transactions) != 2 ||
			!blockchain.IsCoinBaseTx(block.Transactions[0]) || block.Transactions[1].TxID() != id {
			return false, fmt.Errorf("%s next canonical block was not coinbase plus the exact sole Launch clock transaction", node.role)
		}
		if p.clockEvidence != nil {
			certifiedHash = hash.String()
		}
	}
	if p.clockEvidence != nil {
		*p.clockEvidence = rgbLaunchClockEvidence{height: h, hash: certifiedHash, txID: id}
	}
	p.endReason = "clock-confirmed"
	return true, nil
}

func rgbLaunchEnable(tx *swire.MsgTx, url, signer string, l1, l2 int) bool {
	matches := 0
	for _, out := range tx.TxOut {
		tag, payload, err := sindexer.ReadDataFromNullDataScript(out.PkScript)
		if err != nil || tag != sindexer.CONTENT_TYPE_INVOKECONTRACT {
			continue
		}
		invoice, err := sindexer.ParseSignedInvokeContractInvoice(payload)
		if err != nil || invoice.ContractPath != url || len(invoice.Sig) == 0 {
			continue
		}
		signable, err := wallet.UnsignedInvokeContractInvoice(invoice)
		if err != nil || hex.EncodeToString(invoice.PubKey) != signer ||
			!wallet.VerifyMessageWithPubKey(invoice.PubKey, signable, invoice.Sig) {
			return false
		}
		var call wallet.InvokeParam
		if err := call.Decode(invoice.InvokeParam); err != nil || call.Action != wallet.INVOKE_API_ENABLE {
			return false
		}
		content, err := base64.StdEncoding.DecodeString(call.Param)
		var enabled wallet.EnableInvokeParam
		if err != nil || enabled.Decode(content) != nil || enabled.HeightL1 != l1 || enabled.HeightL2 != l2 {
			return false
		}
		matches++
	}
	return matches == 1
}

// The automatic AMM uses the Swap runtime's nested Contract JSON. The
// Launchpool runtime publishes its own different flat JSON.
type rgbLaunchAMMStatus struct {
	wallet.ContractRuntimeBase
	Contract wallet.ContractBase
	Pool     *wallet.Decimal `json:"AssetAmtInPool"`
	Sats     int64           `json:"SatsValueInPool"`
}

func readRGBLaunchAMM(node *testHarness, url string) (rgbLaunchAMMStatus, error) {
	var state rgbLaunchAMMStatus
	raw, err := rgb11RegtestContractRead(node, "/info/contract/"+url)
	if err == nil {
		err = json.Unmarshal(raw, &state)
	}
	return state, err
}

func (p *rgbLaunchPacer) run(ctx context.Context) error {
	p.endStep, p.endReason = "fixture", "invalid-terms"
	f := p.fixture
	asset := wallet.ParseAssetString(f.Asset)
	cost, costErr := strconv.ParseInt(f.Cost, 10, 64)
	amount, amtErr := strconv.ParseInt(f.Amount, 10, 64)
	supply, supplyErr := strconv.ParseInt(f.Supply, 10, 64)
	if asset == nil || costErr != nil || amtErr != nil || supplyErr != nil || cost <= 0 || amount <= 0 || supply <= amount {
		return fmt.Errorf("invalid scoped Launch fixture")
	}
	remaining := strconv.FormatInt(supply-amount, 10)
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	stage := "waiting for exact A0 mint and both STP frontiers"
	p.endStep, p.endReason = "mint", "waiting-frontier"
	ammClock := false
	var minted, payOut string
	var clockTip int32
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", stage, ctx.Err())
		case <-tick.C:
		}
		tip, err := p.frontier()
		if err != nil {
			return err
		}
		if tip == nil {
			continue
		}
		p.endReason = "mint-runtime-or-history"
		var launch [2]rgbLaunchStatus
		var rows [2]wallet.InvokeItem
		ready := true
		for i, node := range p.peers {
			status, err := readRGBLaunchStatus(node, f.Contract)
			if err != nil || status.Ran != 1 || status.Kind != wallet.TEMPLATE_CONTRACT_LAUNCHPOOL ||
				status.Asset != *asset || status.Minted == nil || status.Minted.String() != f.Amount {
				ready = false
				break
			}
			history, err := rgb11RegtestContractHistory(node, f.Contract)
			if err != nil || len(history) == 0 {
				ready = false
				break
			}
			if len(history) != 1 {
				return fmt.Errorf("%s unexpected Launch invocation count", node.role)
			}
			row := history[0]
			if row.Address != f.Address || row.AssetName != f.Asset || row.OrderType != wallet.ORDERTYPE_MINT ||
				row.FromL1 || row.ToL1 || row.Reason != "" || row.InValue != cost || row.OutAmt == nil || row.OutAmt.String() != f.Amount {
				return fmt.Errorf("%s original Launch invocation is not the exact A0 mint", node.role)
			}
			launch[i], rows[i] = status, row
		}
		if !ready || rows[0].InUtxo != rows[1].InUtxo {
			continue
		}
		p.endReason = "mint-canonical-evidence"
		id, voutText, ok := strings.Cut(rows[0].InUtxo, ":")
		vout, voutErr := strconv.Atoi(voutText)
		if !ok || voutErr != nil || vout < 0 || (minted != "" && id != minted) {
			return fmt.Errorf("immutable Launch mint funding identity changed")
		}
		mint, height := p.confirmed(id, tip.Height)
		if mint == nil {
			continue
		}
		if len(mint.TxOut) <= vout || hex.EncodeToString(mint.TxOut[vout].PkScript) != f.PoolScript || mint.TxOut[vout].Value != cost {
			return fmt.Errorf("canonical Launch mint does not fund the exact pool and amount")
		}
		minted = id
		a, b := launch[0], launch[1]
		if a.Status != wallet.CONTRACT_STATUS_CLOSED || b.Status != wallet.CONTRACT_STATUS_CLOSED {
			stage = "waiting for native Launch close and confirmed payout"
			p.endStep, p.endReason = "closing", "closing-runtime-or-checkpoint"
			if tip.Height >= height+3 {
				p.endReason = "native-payout-at-or-after-delay"
			}
			// The normal Regtest rule is exactly CheckPointBlock+3. Once
			// reached, the original STP may retry the payout at the same tip.
			// Never advance a block to compensate for that retry or peer lag.
			if tip.Height >= height+3 || clockTip == tip.Height || a.Status != wallet.CONTRACT_STATUS_CLOSING ||
				b.Status != wallet.CONTRACT_STATUS_CLOSING || a.CurrBlock != int(tip.Height) || b.CurrBlock != int(tip.Height) ||
				a.CheckPointBlock != int(height) || b.CheckPointBlock != int(height) ||
				rows[0].Done != wallet.ITEM_STATUS_INIT || rows[1].Done != wallet.ITEM_STATUS_INIT {
				continue
			}
			sent, err := p.clockOne(ctx, tip)
			if err != nil {
				return err
			}
			if sent {
				clockTip = tip.Height
			}
			continue
		}

		stage = "waiting for the exact closed Launch payout and automatic AMM Enable"
		p.endStep, p.endReason = "payout-enable", "payout-or-reserves"
		if rows[0].Done != wallet.ITEM_STATUS_DEALT || rows[1].Done != wallet.ITEM_STATUS_DEALT ||
			rows[0].OutTxId != rows[1].OutTxId || a.AMM == "" || (b.AMM != "" && b.AMM != a.AMM) {
			continue
		}
		if a.AMMID <= 0 || !strings.HasSuffix(a.AMM, "_"+f.Asset+"_amm.tc") ||
			a.Paid == nil || b.Paid == nil || a.Paid.String() != f.Amount || b.Paid.String() != f.Amount ||
			a.Pool == nil || b.Pool == nil || a.Pool.String() != remaining || b.Pool.String() != remaining ||
			a.Sats <= 0 || a.Sats != b.Sats {
			return fmt.Errorf("closed Launch and its original automatic AMM do not agree on exact reserves")
		}
		outId := rows[0].OutTxId
		if outId == minted || (payOut != "" && outId != payOut) {
			return fmt.Errorf("immutable automatic Launch payout identity changed")
		}
		payout, _ := p.confirmed(outId, tip.Height)
		if payout == nil {
			continue
		}
		got := int64(0)
		for _, out := range payout.TxOut {
			if hex.EncodeToString(out.PkScript) != f.PkScript {
				continue
			}
			for _, balance := range out.Assets {
				if balance.Name == *asset && balance.BindingSat == 0 && balance.Amount.Precision == 0 {
					got += balance.Amount.Int64()
				}
			}
		}
		if got != amount {
			return fmt.Errorf("canonical automatic Launch payout does not credit the exact A0 RGB")
		}
		payOut = outId
		p.endReason = "amm-runtime-or-history"
		var amm [2]rgbLaunchAMMStatus
		for i, node := range p.peers {
			status, err := readRGBLaunchAMM(node, a.AMM)
			if err != nil || status.Status != wallet.CONTRACT_STATUS_READY || status.CurrBlock != int(tip.Height) ||
				status.Contract.TemplateName != wallet.TEMPLATE_CONTRACT_AMM || status.Contract.AssetName != *asset || status.ResvId != a.AMMID ||
				status.Pool == nil || status.Pool.String() != remaining || status.Sats != a.Sats ||
				status.EnableBlock <= 0 || status.EnableBlock == wallet.INIT_ENABLE_BLOCK || len(status.EnableTxId) != 64 {
				ready = false
				break
			}
			history, err := rgb11RegtestContractHistory(node, a.AMM)
			if err != nil {
				ready = false
				break
			}
			if len(history) != 0 {
				return fmt.Errorf("%s inherited AMM contains unexpected business invocations", node.role)
			}
			amm[i] = status
		}
		if !ready || amm[0].EnableBlock != amm[1].EnableBlock || amm[0].EnableBlockL1 != amm[1].EnableBlockL1 ||
			amm[0].EnableTxId != amm[1].EnableTxId {
			continue
		}
		p.endReason = "amm-enable-canonical-evidence"
		enable, enableHeight := p.confirmed(amm[0].EnableTxId, tip.Height)
		if enable == nil {
			continue
		}
		if int(enableHeight) > amm[0].EnableBlock ||
			!rgbLaunchEnable(enable, a.AMM, p.network.Core.nodePubKey, amm[0].EnableBlockL1, amm[0].EnableBlock) {
			return fmt.Errorf("canonical automatic Enable does not prove the exact inherited AMM activation")
		}
		if amm[0].IsActive_SatsNet() && amm[1].IsActive_SatsNet() {
			p.endStep, p.endReason = "complete", "dual-active"
			return nil
		}
		stage = "waiting for both original STP nodes to activate the paid-out AMM"
		p.endStep, p.endReason = "amm-activation", "enable-not-reached"
		if ammClock || amm[0].EnableBlock != int(tip.Height)+1 {
			continue
		}
		sent, err := p.clockOne(ctx, tip)
		if err != nil {
			return err
		}
		ammClock = sent
	}
}
