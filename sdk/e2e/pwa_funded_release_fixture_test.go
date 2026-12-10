//go:build pwa && unix

package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/btcutil/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	satschaincfg "github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/stretchr/testify/require"
	"github.com/tyler-smith/go-bip39"
)

const fundedReleaseSats int64 = 50_000

func TestPWAFundedReleaseBrowser(t *testing.T) {
	selected := flag.Lookup("test.run")
	if selected == nil || selected.Value.String() != "^("+t.Name()+")$" ||
		os.Getenv("SAT20_REAL_PWA_FUNDED_RELEASE") != "1" {
		t.Skip("use only the explicit pwa-release-funded workspace stage")
	}
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"))
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	require.Empty(t, os.Getenv("SAT20_REAL_SDK_WALLET_DIR"))
	require.Empty(t, os.Getenv("SAT20_REAL_PWA_EXISTING_URL"))
	require.Empty(t, os.Getenv(pwaSharedRequestEnv))
	require.Empty(t, os.Getenv("SAT20_PWA_PREVIOUS_DIST"))
	require.True(t, pwaPOSFromFirst(t), "the owned funded release stage starts PoS V2 at H1")
	require.Equal(t, 30350, sdkPWARegtestSatoshiNetPortBase(t),
		"the funded release needs native ports distinct from the compiled listeners")
	require.NotContains(t, []int{30143, 30262, 30253, 30263}, sdkPWARegtestBrowserPort(t))

	network := prepareSDKPWARegtestNodes(t)
	source, _, mine := prepareSDKPWARegtestAssets(t, true)
	fixture := preparePWAFundedRelease(t, network, source, mine)
	runPWAReleaseE2E(t, true, fixture)
}

func fundedReleaseMnemonic(t *testing.T) string {
	t.Helper()
	var entropy [16]byte
	_, err := rand.Read(entropy[:])
	require.True(t, err == nil, "synthetic release entropy unavailable")
	mnemonic, err := bip39.NewMnemonic(entropy[:])
	clear(entropy[:])
	require.True(t, err == nil, "synthetic release root unavailable")
	return mnemonic
}

// The fixture derives the external P2TR address itself, independently of the
// PWA catalog and wallet SDK. The PWA creates account index 1 only in the UI.
func fundedReleaseAddress(t *testing.T, mnemonic string, index uint32) (string, []byte) {
	t.Helper()
	params := &chaincfg.RegressionNetParams
	seed := bip39.NewSeed(mnemonic, "")
	key, err := hdkeychain.NewMaster(seed, params)
	clear(seed)
	require.True(t, err == nil, "synthetic release master derivation failed")
	const h uint32 = hdkeychain.HardenedKeyStart
	for _, segment := range []uint32{h + 86, h, h, 0, index} {
		child, err := key.Derive(segment)
		require.True(t, err == nil, "synthetic release address derivation failed")
		key = child
	}
	pub, err := key.ECPubKey()
	require.True(t, err == nil, "synthetic release public key unavailable")
	address, err := btcutil.NewAddressTaproot(schnorr.SerializePubKey(txscript.ComputeTaprootKeyNoScript(pub)), params)
	require.True(t, err == nil, "synthetic release Taproot address unavailable")
	script, err := txscript.PayToAddrScript(address)
	require.True(t, err == nil, "synthetic release Taproot script unavailable")
	return address.EncodeAddress(), script
}

func fundedReleasePort(t *testing.T, endpoint, path string) int {
	t.Helper()
	u, err := url.Parse(endpoint)
	require.True(t, err == nil && u.Scheme == "http" && u.Hostname() == "127.0.0.1" &&
		u.User == nil && u.RawPath == "" && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" &&
		(u.Path == path || path == "/" && u.Path == ""), "funded release requires canonical owned IPv4 loopback endpoints")
	port, err := strconv.Atoi(u.Port())
	require.True(t, err == nil && port > 1023 && port <= 65535, "funded release requires explicit unprivileged ports")
	return port
}

type fundedReleaseUTXO struct {
	TxID   string `json:"txid"`
	Vout   uint32 `json:"vout"`
	Value  int64  `json:"value"`
	Status struct {
		Confirmed bool   `json:"confirmed"`
		BlockHash string `json:"block_hash"`
	} `json:"status"`
}

func fundedReleaseUnspent(t *testing.T, esplora, address string) []fundedReleaseUTXO {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		strings.TrimRight(esplora, "/")+"/address/"+url.PathEscape(address)+"/utxo", nil)
	require.True(t, err == nil, "funded release Electrs request construction failed")
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	reply, err := client.Do(req)
	require.True(t, err == nil, "owned Electrs funding query failed")
	defer reply.Body.Close()
	require.Equal(t, http.StatusOK, reply.StatusCode, "owned Electrs funding query was rejected")
	var outputs []fundedReleaseUTXO
	decoder := json.NewDecoder(io.LimitReader(reply.Body, 32<<10))
	require.True(t, decoder.Decode(&outputs) == nil && outputs != nil && decoder.Decode(new(json.RawMessage)) == io.EOF,
		"owned Electrs did not provide a complete unspent-output list")
	return outputs
}

// Uses an already mature ordinary-1/account-1 faucet coin. Split off its
// original rare-sat prefix before allocating the only child output.
func fundedReleaseSource(t *testing.T, source *wallet.Manager, core func(...string) []byte) (*wallet.InternalWallet, *indexer.TxOutput) {
	t.Helper()
	sourceWallet := source.GetWallet()
	require.NotNil(t, sourceWallet)
	require.Zero(t, source.GetCurrentAccountId(), "expected the fixed ordinary-1 owner")
	seed := readSDKPWARegtestMnemonics(t)["ordinary-1"]
	require.True(t, bip39.IsMnemonicValid(seed), "the existing synthetic faucet identity is unavailable")
	signer := wallet.NewInternalWalletWithMnemonic(seed, "", &chaincfg.RegressionNetParams)
	require.NotNil(t, signer)
	signer.SetSubAccount(1)
	require.True(t, signer.GetAddress() == sourceWallet.GetAddressByIndex(1), "the supplied manager does not own the fixture faucet")
	descriptors, err := json.Marshal([]string{"addr(" + signer.GetAddress() + ")"})
	require.True(t, err == nil, "could not encode the synthetic faucet descriptor")
	var scan struct {
		Success  bool `json:"success"`
		Unspents []struct {
			TxID          string `json:"txid"`
			Vout          uint32 `json:"vout"`
			Coinbase      bool   `json:"coinbase"`
			Confirmations int    `json:"confirmations"`
		} `json:"unspents"`
	}
	require.True(t, json.Unmarshal(core("scantxoutset", "start", string(descriptors)), &scan) == nil && scan.Success,
		"owned Core could not scan the fixture faucet")
	client := source.GetIndexerClient()
	require.NotNil(t, client)
	for _, point := range scan.Unspents {
		outpoint := fmt.Sprintf("%s:%d", point.TxID, point.Vout)
		if !point.Coinbase || point.Confirmations < 101 || source.IsLocked(signer.GetAddress(), outpoint) {
			continue
		}
		candidate, err := client.GetTxOutput(outpoint)
		if err != nil || candidate == nil || candidate.OutPointStr != outpoint || candidate.OutValue.Value <= fundedReleaseSats+2330 {
			continue
		}
		_, tail, err := candidate.Cut(330)
		if err != nil || tail == nil {
			continue
		}
		child, _, err := tail.Cut(fundedReleaseSats)
		if err == nil && child != nil && len(child.Assets) == 0 {
			return signer, candidate
		}
	}
	t.Fatal("no mature original faucet coin has an independent plain funding slice")
	return nil, nil
}

// Call once from the existing local real-Regtest group, not from a selector
// that starts another environment. Pass the returned private fixture to
// runPWAReleaseE2E only while this group and its controller are alive.
func preparePWAFundedRelease(t *testing.T, network *realSatoshiNet, source *wallet.Manager, mine func(string, int)) string {
	t.Helper()
	_, tracing := os.LookupEnv("NODE_DEBUG")
	require.True(t, os.Getenv("SAT20_E2E_LOCAL_REAL") == "1" &&
		os.Getenv("SAT20_REAL_SATOSHINET_ATTACH") == "" && os.Getenv("SAT20_REAL_PWA_EXISTING_URL") == "" &&
		os.Getenv("SAT20_REAL_SDK_WALLET_DIR") == "" && os.Getenv("SAT20_PWA_RELEASE_CONTINUE") == "" &&
		os.Getenv("SAT20_PWA_FUNDED_RELEASE_FIXTURE") == "" && os.Getenv("PWDEBUG") == "" &&
		os.Getenv("DEBUG") == "" && !tracing, "funded release needs one owned, untraced same-source Regtest round")
	runtime := os.Getenv("SAT20_REAL_REGTEST_RUNTIME")
	require.True(t, filepath.IsAbs(runtime))
	runtime, err := filepath.EvalSymlinks(runtime)
	require.True(t, err == nil, "owned release runtime is unavailable")
	dir, err := os.Stat(runtime)
	require.True(t, err == nil && dir.IsDir() && dir.Mode().Perm() == 0o700, "release runtime must be private")
	stat, ok := dir.Sys().(*syscall.Stat_t)
	require.True(t, ok && stat.Uid == uint32(os.Getuid()), "release runtime must belong to the current user")
	require.NotNil(t, mine)
	require.NotNil(t, source)
	require.True(t, network != nil && network.Core != nil && network.Bootstrap != nil &&
		network.Core != network.Bootstrap && len(network.Nodes) == 2 &&
		slices.Contains(network.Nodes, network.Core) && slices.Contains(network.Nodes, network.Bootstrap),
		"release must reuse the original two owned SatoshiNet nodes")
	for _, node := range network.Nodes {
		require.NotNil(t, node.Client)
		genesis, err := node.Client.GetBlockHash(0)
		require.True(t, err == nil && genesis != nil && *genesis == *satschaincfg.RegressionNetParams.GenesisHash,
			"release needs actual SatoshiNet Regtest nodes")
	}
	l1, esplora := os.Getenv("SAT20_REAL_L1_INDEXER"), os.Getenv("SAT20_REAL_ESPLORA")
	l2, err := network.Core.IndexerURL("regtest")
	require.True(t, err == nil, "the owned Core L2 indexer is unavailable")
	bootstrapSTP := "http://" + network.Bootstrap.stpAddr + "/regtest"
	coreSTP := "http://" + network.Core.stpAddr + "/regtest"
	ports := []int{30143, 30262, 30253, 30263}
	checkPort := func(endpoint, path string) {
		port := fundedReleasePort(t, endpoint, path)
		require.False(t, slices.Contains(ports, port), "release upstreams must use distinct ports away from compiled listeners")
		ports = append(ports, port)
	}
	checkPort(l1, "/btc/regtest")
	checkPort(l2, "/regtest")
	checkPort(bootstrapSTP, "/regtest")
	checkPort(coreSTP, "/regtest")
	checkPort(esplora, "/")
	cli, data, rpcPort := os.Getenv("SAT20_REAL_BITCOIN_CLI"), os.Getenv("SAT20_REAL_BITCOIN_DATADIR"), os.Getenv("SAT20_REAL_BITCOIN_RPC_PORT")
	port, err := strconv.Atoi(rpcPort)
	require.True(t, filepath.IsAbs(cli) && filepath.IsAbs(data) && err == nil && port > 1023 &&
		port <= 65535 && !slices.Contains(ports, port), "release needs the original local Bitcoin Core")
	ports = append(ports, port)
	core := func(args ...string) []byte {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		res, err := runRegtestCLI(ctx, cli, data, rpcPort, args...)
		require.True(t, err == nil, "owned Bitcoin RPC %s failed", args[0])
		return res
	}
	var chain struct {
		Chain string `json:"chain"`
		IBD   bool   `json:"initialblockdownload"`
	}
	require.True(t, json.Unmarshal(core("getblockchaininfo"), &chain) == nil && chain.Chain == "regtest" && !chain.IBD,
		"release fixture may fund only the runner-owned Bitcoin Regtest")
	var peers []struct{ Addr string }
	require.True(t, json.Unmarshal(core("getpeerinfo"), &peers) == nil)
	for _, peer := range peers {
		require.True(t, realRegtestPeersAreLoopback([]string{peer.Addr}), "release Bitcoin peers must all be local")
	}
	readPool := func() []string {
		var ids []string
		require.True(t, json.Unmarshal(core("getrawmempool"), &ids) == nil && ids != nil, "owned Bitcoin mempool is unavailable")
		return ids
	}
	require.Empty(t, readPool(), "release setup must not confirm unrelated transactions")

	// Exclusive creation is the per-round claim; never overwrite or clean any
	// pre-existing fixture. The file is not published until funding is proven.
	path := filepath.Join(runtime, "pwa-funded-release.json")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	require.True(t, err == nil, "release fixture slot is unavailable or already claimed")
	identity, err := file.Stat()
	t.Cleanup(func() {
		_ = file.Close()
		current, readErr := os.Lstat(path)
		if readErr == nil && identity != nil && os.SameFile(identity, current) {
			if err := os.Remove(path); err != nil {
				t.Error("could not clean the owned funded release fixture")
			}
		}
	})
	require.True(t, err == nil && identity.Mode().IsRegular() && identity.Mode().Perm() == 0o600,
		"funded release credentials require an exclusive private regular file")

	mnemonic := fundedReleaseMnemonic(t)
	rootAddress, _ := fundedReleaseAddress(t, mnemonic, 0)
	childAddress, childScript := fundedReleaseAddress(t, mnemonic, 1)
	recipient, _ := fundedReleaseAddress(t, fundedReleaseMnemonic(t), 0)
	require.True(t, rootAddress != childAddress && rootAddress != recipient && childAddress != recipient,
		"funded release requires three distinct synthetic addresses")
	for _, address := range []string{rootAddress, childAddress, recipient} {
		require.Empty(t, fundedReleaseUnspent(t, esplora, address), "synthetic release addresses must be unused")
	}
	var password [16]byte
	_, err = rand.Read(password[:])
	require.True(t, err == nil, "synthetic release password generation failed")
	defer clear(password[:])

	signer, prev := fundedReleaseSource(t, source, core)
	sourceScript, err := wallet.GetPkScriptFromAddress(signer.GetAddress())
	require.True(t, err == nil && bytes.Equal(sourceScript, prev.OutValue.PkScript), "original faucet prevout is not owned")
	controller := startSDKPWARegtestBitcoinController(t, signer.GetAddress(), mine, network)
	checkPort(controller, "/")
	indexerClient := source.GetIndexerClient()
	btcStatus, ok := indexerClient.(interface {
		GetBitcoinUTXOStatus(string) (*indexerwire.BitcoinUTXOStatus, error)
	})
	require.True(t, ok, "the original indexer must expose actual Bitcoin UTXO status")
	const fee int64 = 1000
	const prefix int64 = 330
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(prev.OutPoint(), nil, nil))
	tx.AddTxOut(wire.NewTxOut(prefix, sourceScript))
	tx.AddTxOut(wire.NewTxOut(fundedReleaseSats, childScript))
	tx.AddTxOut(wire.NewTxOut(prev.OutValue.Value-prefix-fundedReleaseSats-fee, sourceScript))
	signed, err := wallet.SignTxWithWallet(signer, tx,
		txscript.NewCannedPrevOutputFetcher(sourceScript, prev.OutValue.Value))
	require.True(t, err == nil && signed != nil && len(signed.TxIn[0].Witness) != 0, "synthetic release funding signing failed")
	var raw bytes.Buffer
	require.True(t, signed.Serialize(&raw) == nil, "could not encode fixture funding transaction")
	txid := signed.TxHash().String()
	require.Empty(t, readPool(), "the owned Bitcoin pool changed during release funding preparation")
	require.True(t, strings.TrimSpace(string(core("sendrawtransaction", hex.EncodeToString(raw.Bytes())))) == txid,
		"owned Bitcoin Core did not accept the exact release funding")
	require.True(t, slices.Equal(readPool(), []string{txid}), "only the release funding transaction may be confirmed")
	mine(signer.GetAddress(), 1)
	require.Empty(t, readPool())
	confirmed := strings.TrimSpace(string(core("getbestblockhash")))
	outputs := fundedReleaseUnspent(t, esplora, childAddress)
	require.True(t, len(outputs) == 1 && outputs[0].TxID == txid && outputs[0].Vout == 1 &&
		outputs[0].Value == fundedReleaseSats && outputs[0].Status.Confirmed && outputs[0].Status.BlockHash == confirmed,
		"Electrs did not witness the single confirmed child output")
	outpoint := txid + ":1"
	status, err := btcStatus.GetBitcoinUTXOStatus(outpoint)
	require.True(t, err == nil && status != nil && status.Exists && status.Unspent && status.Outpoint == outpoint &&
		status.Confirmations > 0 && status.BlockHash == confirmed && status.Value == fundedReleaseSats &&
		status.PkScript == hex.EncodeToString(childScript), "the Bitcoin indexer did not witness the exact child output")
	indexed, err := indexerClient.GetTxOutput(outpoint)
	require.True(t, err == nil && indexed != nil && indexed.OutPointStr == outpoint &&
		indexed.OutValue.Value == fundedReleaseSats && bytes.Equal(indexed.OutValue.PkScript, childScript) &&
		len(indexed.Assets) == 0, "the release child funding must be plain and spendable")
	for _, address := range []string{rootAddress, recipient} {
		require.Empty(t, fundedReleaseUnspent(t, esplora, address), "the release root and fresh recipient must remain unfunded")
	}
	fixture := map[string]any{
		"chain": "regtest", "indexer_l1": l1, "indexer_l2": l2, "bootstrap_stp": bootstrapSTP, "core_stp": coreSTP,
		"control_url": controller, "esplora": esplora, "recipient": recipient,
		"wallet": map[string]string{"mnemonic": mnemonic, "password": hex.EncodeToString(password[:]),
			"rootAddress": rootAddress, "childAddress": childAddress},
		"funding": map[string]any{"txid": txid, "vout": 1},
	}
	payload, err := json.Marshal(fixture)
	require.True(t, err == nil && len(payload) <= 8192, "private release fixture encoding failed")
	defer clear(payload)
	n, err := file.Write(payload)
	require.True(t, err == nil && n == len(payload) && file.Sync() == nil && file.Close() == nil,
		"private release fixture was not saved")
	return path
}
