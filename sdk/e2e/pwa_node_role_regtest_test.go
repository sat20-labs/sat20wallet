//go:build pwa

package e2e

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/stretchr/testify/require"
)

const (
	pwaNodeRoleFeature = "node-role-regtest"
	pwaNodeRoleAsset   = "ordx:f:dogcoin"
	pwaNodeRoleAmount  = int64(1000)
)

var pwaNodeRoleCases = []string{
	"Settings PWA: Core STAKE confirms on owned H1 Regtest",
	"Settings PWA: Core UNSTAKE confirms and returns collateral on owned H1 Regtest",
	"Settings PWA: Miner STAKE confirms on owned H1 Regtest",
	"Settings PWA: Miner UNSTAKE confirms and returns collateral on owned H1 Regtest",
}

func TestPWARegtestNodeRoleBrowser(t *testing.T) {
	selected := flag.Lookup("test.run")
	if selected == nil || selected.Value.String() != "^("+t.Name()+")$" || os.Getenv(pwaNodeRoleEnv) != "1" {
		t.Skip("use only the exact owned pwa-node-role-regtest workspace stage")
	}
	pwaNodeRoleScope(t)
	runSDKPWARealRegtestBrowser(t, pwaNodeRoleFeature)
}

func pwaNodeRoleScope(t *testing.T) {
	t.Helper()
	require.Equal(t, pwaNodeRoleRoot, t.Name())
	require.True(t, pwaNodeRoleAdmission(t), "node roles use only this group's owned H1 Regtest")
}

type pwaNodeRoleActor struct {
	Role      string `json:"role"`
	Address   string `json:"address"`
	PubKey    string `json:"pubkey"`
	Peer      string `json:"peer"`
	Channel   string `json:"channel"`
	PayScript string `json:"payScript"`
	MintUtxo  string `json:"mintUtxo"`
}

type pwaNodeRoleFixture struct {
	Asset  string             `json:"asset"`
	Amount int64              `json:"amount"`
	L2     []string           `json:"l2"`
	Actors []pwaNodeRoleActor `json:"actors"`
}

func pwaNodeRoleFunds(t *testing.T, a, b *wallet.Manager, network *realSatoshiNet, mine func(string, int)) pwaNodeRoleFixture {
	t.Helper()
	pwaNodeRoleScope(t)
	require.Len(t, network.Nodes, 2)
	require.NotNil(t, network.Core)
	require.NotNil(t, network.Bootstrap)
	asset := wallet.ParseAssetString(pwaNodeRoleAsset)
	require.NotNil(t, asset)
	require.Equal(t, pwaNodeRoleAsset, indexer.GetStakeAssetName(a.GetSyncHeightL1()))
	require.Equal(t, pwaNodeRoleAmount, indexer.GetStakeAssetAmt(a.GetSyncHeightL1()))
	prepareSDKPWARegtestRGBBrowserCoinsWithTargets(t, a, b, 4, 4, mine)

	f := pwaNodeRoleFixture{Asset: pwaNodeRoleAsset, Amount: pwaNodeRoleAmount}
	for _, node := range []*testHarness{network.Bootstrap, network.Core} {
		endpoint, err := node.IndexerURL("regtest")
		require.NoError(t, err)
		f.L2 = append(f.L2, endpoint)
	}
	require.NotEqual(t, f.L2[0], f.L2[1])

	// A0 and B0 are independent normal wallets; neither is the fixture's
	// built-in Core. Mint collateral, but reserve all role actions for the UI.
	issuer := b
	client := issuer.GetIndexerClient()
	require.Nil(t, client.GetTickInfo(asset), "this group needs its own clean staking ticker")
	feeRate := issuer.GetFeeRate()
	require.Positive(t, feeRate)
	deploy, err := issuer.DeployTicker_ordx("dogcoin", 2*pwaNodeRoleAmount, pwaNodeRoleAmount, 1, feeRate)
	require.NoError(t, err)
	require.NotNil(t, deploy)
	require.NotNil(t, deploy.CommitTx)
	require.NotNil(t, deploy.RevealTx)
	confirmSDKPWARegtestL1Transactions(t, issuer, []string{deploy.CommitTx.TxID(), deploy.RevealTx.TxID()}, mine)
	for _, v := range []struct {
		manager *wallet.Manager
		role    string
		peer    *testHarness
	}{{a, "core", network.Bootstrap}, {b, "miner", network.Core}} {
		m := v.manager
		require.NotNil(t, m.GetWallet())
		require.Zero(t, m.GetCurrentAccountId())
		address := m.GetWallet().GetAddress()
		require.True(t, strings.HasPrefix(address, "bcrt1p"))
		pub := m.GetWallet().GetPubKey().SerializeCompressed()
		peer, err := hex.DecodeString(v.peer.nodePubKey)
		require.NoError(t, err)
		require.Len(t, peer, 33)
		require.NotEqual(t, pub, peer)
		channel, err := wallet.GetP2WSHaddress(pub, peer)
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(channel, "bcrt1q"))
		require.Empty(t, client.GetUtxoListWithTicker(channel, asset), "no existing collateral may bypass Settings")
		require.Empty(t, client.GetUtxoListWithTicker(address, asset), "the payer's initial balance must be clean")
		script, err := wallet.GetPkScriptFromAddress(address)
		require.NoError(t, err)
		total := strconv.FormatInt(int64(len(f.Actors))*pwaNodeRoleAmount, 10)
		var ticker = client.GetTickInfo(asset)
		require.Eventually(t, func() bool {
			ticker = client.GetTickInfo(asset)
			return ticker != nil && ticker.TotalMinted == total
		}, rpcReadyTimeout, 200*time.Millisecond)
		require.Equal(t, int64(1), int64(ticker.N))
		require.Equal(t, "1000", ticker.Limit)
		require.Equal(t, "2000", ticker.MaxSupply)
		mint, err := issuer.MintAsset_ordx(address, ticker, pwaNodeRoleAmount, nil, feeRate)
		require.NoError(t, err)
		require.NotNil(t, mint)
		require.NotNil(t, mint.CommitTx)
		require.NotNil(t, mint.RevealTx)
		confirmSDKPWARegtestL1Transactions(t, issuer, []string{mint.CommitTx.TxID(), mint.RevealTx.TxID()}, mine)
		pos := -1
		for i, out := range mint.RevealTx.TxOut {
			if bytes.Equal(out.PkScript, script) {
				require.Equal(t, -1, pos)
				require.Equal(t, pwaNodeRoleAmount, out.Value)
				pos = i
			}
		}
		require.GreaterOrEqual(t, pos, 0)
		outpoint := fmt.Sprintf("%s:%d", mint.RevealTx.TxID(), pos)
		out, err := client.GetTxOutput(outpoint)
		require.NoError(t, err)
		require.NotNil(t, out)
		require.Equal(t, outpoint, out.OutPointStr)
		require.Equal(t, script, out.OutValue.PkScript)
		dog, err := out.Assets.Find(asset)
		require.NoError(t, err)
		require.Equal(t, pwaNodeRoleAmount, dog.Amount.Int64())
		require.Equal(t, uint32(1), dog.BindingSat)
		f.Actors = append(f.Actors, pwaNodeRoleActor{v.role, address, hex.EncodeToString(pub),
			v.peer.nodePubKey, channel, hex.EncodeToString(script), outpoint})
	}
	require.NotEqual(t, f.Actors[0].Address, f.Actors[1].Address)
	require.NotEqual(t, f.Actors[0].Channel, f.Actors[1].Channel)
	t.Logf("prepared two confirmed real DOGCOIN carriers for owned H1 Settings; no staking was performed")
	return f
}

// The nodes, not the setup function or web page, supply these verdicts.
// No address, wallet, service mode, or mining controls are exposed.
func pwaNodeRoleProof(t *testing.T, network *realSatoshiNet) string {
	t.Helper()
	pwaNodeRoleScope(t)
	require.Len(t, network.Nodes, 2)
	require.NotNil(t, network.Bootstrap.Client)
	require.NotNil(t, network.Core.Client)
	require.NotSame(t, network.Bootstrap.Client, network.Core.Client)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const path = "/transaction/"
		id, ok := strings.CutPrefix(r.URL.Path, path)
		if r.Method != http.MethodGet || !ok || len(id) != 64 || r.URL.RawQuery != "" {
			http.NotFound(w, r)
			return
		}
		hash, err := chainhash.NewHashFromStr(id)
		if err != nil || hash.String() != id {
			http.NotFound(w, r)
			return
		}
		var result struct {
			TxID     string `json:"txid"`
			Block    string `json:"block"`
			Height   int64  `json:"height"`
			Rendered string `json:"-"`
			Redeemed string `json:"redeemed,omitempty"`
		}
		for _, node := range []*testHarness{network.Bootstrap, network.Core} {
			raw, err := node.Client.GetRawTransactionVerbose(hash)
			if err != nil || raw == nil || raw.Confirmations < 1 || raw.BlockHash == "" {
				http.NotFound(w, r)
				return
			}
			bh, err := chainhash.NewHashFromStr(raw.BlockHash)
			if err != nil {
				http.Error(w, "invalid SatoshiNet block hash", http.StatusBadGateway)
				return
			}
			block, err := node.Client.GetBlockVerbose(bh)
			if err != nil || block == nil || block.Confirmations < 1 || !slices.Contains(block.Tx, id) {
				http.NotFound(w, r)
				return
			}
			if raw.Txid != id || block.Hash != raw.BlockHash || (result.TxID != "" &&
				(result.Block != block.Hash || result.Height != block.Height || result.Rendered != raw.Hex)) {
				http.Error(w, "the owned SatoshiNet nodes disagree on the exact transaction/block", http.StatusBadGateway)
				return
			}
			result.TxID, result.Block, result.Height, result.Rendered = id, block.Hash, block.Height, raw.Hex
		}
		tx, err := wallet.DecodeMsgTx_SatsNet(result.Rendered)
		if err != nil || tx == nil || tx.TxID() != id {
			http.Error(w, "cannot verify SatoshiNet transaction bytes", http.StatusBadGateway)
			return
		}
		var redeemed string
		for _, output := range tx.TxOut {
			if !sindexer.IsOpReturn(output.PkScript) {
				continue
			}
			kind, data, err := sindexer.ReadDataFromNullDataScript(output.PkScript)
			if err != nil {
				continue
			}
			switch kind {
			case sindexer.CONTENT_TYPE_DESCENDING:
				payload, err := sindexer.ParseDescendPayload(data)
				if err == nil {
					redeemed = payload.L1TxId
				}
			case sindexer.CONTENT_TYPE_UNSTAKE:
				name, amount, err := sindexer.ParseStakeInvoice(data)
				if err == nil && name == pwaNodeRoleAsset && amount != nil && amount.String() == strconv.FormatInt(pwaNodeRoleAmount, 10) {
					result.Redeemed = redeemed
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	}))
	t.Cleanup(server.Close)
	return server.URL
}
