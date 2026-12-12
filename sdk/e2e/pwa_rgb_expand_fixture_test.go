//go:build pwa

package e2e

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/btcsuite/btcd/txscript"
	btcwire "github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	rgb11 "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	dkvs "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	swire "github.com/sat20-labs/satoshinet/wire"
	"github.com/stretchr/testify/require"
)

const pwaRGBExpandEnv = "SAT20_REAL_PWA_RGB_EXPAND_PAGE"
const pwaRGBExpandFeature = "rgb-expand-page"
const pwaRGBExpandCase = "RGB PWA: Add to channel expands exactly one confirmed unmanaged RGB carrier"

func TestPWARegtestRGBExpandBrowser(t *testing.T) {
	selected := flag.Lookup("test.run")
	if selected == nil || selected.Value.String() != "^("+t.Name()+")$" ||
		os.Getenv(pwaRGBExpandEnv) != "1" {
		t.Skip("use only the exact runner-owned pwa-rgb-expand-page stage")
	}
	require.Empty(t, os.Getenv("SAT20_REAL_SDK_WALLET_DIR"))
	require.Empty(t, os.Getenv(pwaSharedRequestEnv))
	require.True(t, pwaPOSFromFirst(t), "use the original owned H1 Regtest stage")
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	require.Empty(t, os.Getenv("SAT20_REAL_PWA_EXISTING_URL"))
	runSDKPWARealRegtestBrowser(t, pwaRGBExpandFeature)
}

type pwaRGBExpandSeed struct {
	Address      string            `json:"address"`
	WalletID     string            `json:"walletId"`
	Channel      string            `json:"channel"`
	CommitHeight int               `json:"commitHeight"`
	ChanPoint    string            `json:"chanPoint"`
	Asset        string            `json:"asset"`
	Source       string            `json:"source"`
	Amount       string            `json:"amount"`
	Device       map[string]string `json:"device"`
	Account      uint32            `json:"-"`
	Contract     string            `json:"-"`
	ProofHash    string            `json:"-"`
}

// Seed, authenticate and confirm the external carrier on the original chain.
// This intentionally does NOT expand it. Only the browser may adopt it.
func prepPWAExpand(t *testing.T, owner *wallet.Manager, network *realSatoshiNet,
	mine func(string, int)) (*pwaRGBExpandSeed, func(string)) {
	t.Helper()
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"))
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	require.Len(t, network.Nodes, 2)
	require.Nil(t, network.fakeL1)
	attachRGB11RegtestWallet(t, owner, network)
	channel := ensureRGB11RegtestChannel(t, owner, network, mine)
	ensureRGB11RegtestAccountManagement(t, owner)
	if !owner.GetAccountManagementStatus().RecoveryConfigured {
		auth, err := owner.ConfirmAccountStorage(wallet.AccountStorageTemporary, 0)
		require.NoError(t, err)
		ensureRGB11RegtestRecoveryPackage(t, owner, auth)
	}
	requireE2EFirstBackup(t, owner)
	requireE2EAccountWrite(t, owner)

	const units = 10
	issued, err := owner.IssueRGB11Asset(t.Context(), wallet.RGB11IssueRequest{
		Schema: "NIA", Ticker: "XPND", Name: "Regtest channel expansion", Amounts: []uint64{units},
	})
	require.NoError(t, err)
	require.Len(t, issued.OutPoints, 1)
	name, err := owner.RGB11ChainAsset(&issued.AssetName, true)
	require.NoError(t, err)
	require.Equal(t, issued.AssetName, *name)
	contract, err := owner.ExportRGB11Contract(issued.ContractID)
	require.NoError(t, err)
	client, ok := owner.GetIndexerRPCClient().(*wallet.IndexerRPCClientMgr)
	require.True(t, ok)
	input, err := client.GetTxOutput(issued.OutPoints[0])
	require.NoError(t, err)
	require.GreaterOrEqual(t, input.Value(), int64(1660))
	amount := indexer.NewDefaultDecimal(units)

	channel.Mutex.RLock()
	entropy := channel.AssetEntropy
	height := int(channel.CommitHeight)
	base := channel.ChanPoint.OutPointStr
	channelID := channel.ChannelId
	channelScript := bytes.Clone(channel.GetChannelPkScript())
	channel.Mutex.RUnlock()
	if entropy == ([32]byte{}) {
		_, err := rand.Read(entropy[:])
		require.NoError(t, err)
	}

	tx := btcwire.NewMsgTx(2)
	tx.AddTxIn(input.TxIn())
	_, err = rgb11.ReserveChannelDBC(tx, 0)
	require.NoError(t, err)
	tx.AddTxOut(btcwire.NewTxOut(330, channelScript))
	tx.AddTxOut(btcwire.NewTxOut(input.Value()-1330, input.OutValue.PkScript))
	source := rgb11.ChannelFunding{OutPoint: input.OutPointStr, Value: input.Value(),
		PkScript: input.OutValue.PkScript, AssetName: issued.AssetName, Amount: *amount.Clone(),
		Consignment: []byte(contract.Armor)}
	step, err := rgb11.BuildChannelStep(t.Context(), []rgb11.ChannelFunding{source}, tx, 0,
		[]rgb11.ChannelAssignment{{OutputIndex: 1, Amount: *amount.Clone()}}, rgb11.ChannelContext{
			ChannelID: channelID, Operation: "expand-source", Branch: "funding",
			Height: uint64(height), Entropy: entropy, BitcoinNetwork: "regtest",
		}, regtestRGBEvidence{client})
	require.NoError(t, err)
	fetcher := txscript.NewMultiPrevOutFetcher(nil)
	fetcher.AddPrevOut(*input.OutPoint(), input.TxOut())
	tx, err = wallet.SignTxWithWallet(owner.GetWallet(), tx, fetcher)
	require.NoError(t, err)
	id, err := client.BroadCastTx(tx)
	require.NoError(t, err)
	require.Equal(t, tx.TxHash().String(), id)
	confirmRGB11RegtestL1Tx(t, owner, id, owner.GetWallet().GetAddressByIndex(1), mine)
	funding, err := rgb11.ChannelFundingFromStep(*step, 1, *amount)
	require.NoError(t, err)
	require.Equal(t, id+":1", funding.OutPoint)
	newCarrier, err := client.GetTxOutput(funding.OutPoint)
	require.NoError(t, err)
	inventory, err := rgb11.EncodeChannelInventory([]rgb11.ChannelFunding{funding})
	require.NoError(t, err)
	require.NoError(t, owner.AcceptSTPChannelFunding(channel, &wallet.AssetName{AssetName: *name},
		[]*wallet.TxOutput{newCarrier}, map[string][]byte{rgb11.Protocol: inventory}, entropy))

	assertSource := func() {
		value, script, unspent := bitcoinUnspentAt(t, id, 1)
		require.True(t, unspent, "the exact real RGB L1 carrier must still be confirmed and unspent")
		require.Equal(t, int64(330), value)
		require.Equal(t, channelScript, script)
	}
	assertSource()
	// A separate output made by the funding transaction belongs to the
	// ordinary wallet, not the P2WSH channel. It must never be an Expand input.
	assertUnaffected := func() {
		value, script, unspent := bitcoinUnspentAt(t, id, 2)
		require.True(t, unspent, "the ordinary wallet's independent change output was consumed")
		require.Equal(t, input.Value()-1330, value)
		require.Equal(t, input.OutValue.PkScript, script)
	}
	assertUnaffected()
	requireE2EFirstBackup(t, owner)
	view, err := owner.GetChannelOverview()
	require.NoError(t, err)
	require.Equal(t, channelID, view.Address)
	require.True(t, view.CanReviewExpand)
	require.Len(t, view.OutsideAssets, 1, "only the known RGB P2WSH output is eligible for Add to channel")
	require.Equal(t, *name, view.OutsideAssets[0].Name)
	require.Equal(t, amount.String(), view.OutsideAssets[0].Amount.String())

	contractID, err := rgb11.RGB11ContractIDHex(issued.ContractID)
	require.NoError(t, err)
	require.NotNil(t, issued.Receipt)
	require.NotEmpty(t, issued.Receipt.ConsignmentHash)
	seed := &pwaRGBExpandSeed{Address: owner.GetWallet().GetAddress(), WalletID: fmt.Sprint(owner.GetCurrentWalletId()),
		Channel: channelID, CommitHeight: height, ChanPoint: base, Asset: name.String(), Source: funding.OutPoint,
		Amount: amount.String(), Account: owner.GetWallet().GetSubAccount(), Contract: contractID,
		ProofHash: issued.Receipt.ConsignmentHash}
	return seed, func(log string) {
		t.Helper()
		assertSource()
		assertUnaffected()
		verifyPWAExpand(t, log, network, seed, channelScript, *name)
	}
}

// SDK dbNetworkKeyPrefix scopes the same synthetic dev/regtest device, while
// GetDBKeyPrefix is empty for native mode and populated for the light client.
const pwaExpandLight = "dev-regtest-"
const pwaExpandClaim = "utxo-input-source-bitcoinnet-"

var pwaExpandRGBScope = regexp.MustCompile(`^rgb11-(engine-|local-)?wallet-[0-9]+-account-[0-9]+-rgb11v2-`)

func lightExpandKey(key string) (string, error) {
	if key == "" || !utf8.ValidString(key) {
		return "", fmt.Errorf("invalid owned device key")
	}
	if existing, ok := strings.CutPrefix(key, pwaExpandLight); ok {
		// rgb11NameDBPrefix, both carrier monitor cursor constructors and
		// any already network-scoped native aliases stay byte-identical.
		if existing == "" || strings.HasPrefix(existing, pwaExpandLight) {
			return "", fmt.Errorf("invalid existing dev/regtest namespace")
		}
		return key, nil
	}
	if key == wallet.DB_KEY_STATUS || strings.HasPrefix(key, wallet.DB_KEY_WALLET) {
		return key, nil
	}
	if scope := pwaExpandRGBScope.FindString(key); scope != "" && len(key) > len(scope) {
		// Projection, engine and local RGB stores key by wallet/account
		// scope in both SDK modes, independently of GetDBKeyPrefix.
		return key, nil
	}
	if source, ok := strings.CutPrefix(key, pwaExpandClaim); ok {
		return lightExpandClaim(source)
	}
	if strings.HasPrefix(key, "rgb11-") {
		// These owning wallet functions use GetDBKeyPrefix; do not infer
		// scope from the common protocol name or relocate future families.
		for _, prefix := range []string{
			"rgb11-channel-source/", "rgb11-splice-recipient/", "rgb11-splice-recipient-complete/",
			"rgb11-splice-catalog-open/", "rgb11-splice-origin-ended/", "rgb11-short-binding-",
			"rgb11-public-owner/", "rgb11-public-metadata/", "rgb11-core-splice-location/",
			"rgb11-core-splice-watch/", "rgb11-launchpool/", "rgb11-contract-deposit/", "rgb11-contract-withdraw/",
		} {
			if strings.HasPrefix(key, prefix) && len(key) > len(prefix) {
				return pwaExpandLight + key, nil
			}
		}
		return "", fmt.Errorf("unknown RGB namespace in owned device handoff")
	}
	return pwaExpandLight + key, nil
}

func lightExpandClaim(source string) (string, error) {
	const typedPrefix = "stp-channel-carrier:"
	prefix := pwaExpandLight + pwaExpandClaim
	if typed, ok := strings.CutPrefix(source, typedPrefix); ok {
		protocol, owner, found := strings.Cut(typed, ":")
		if !found || protocol == "" {
			return "", fmt.Errorf("invalid typed channel input owner")
		}
		// parseSTPChannelCarrierClaim validates the nested *business
		// key* against GetDBKeyPrefix, not the ledger's outer key.
		ownerBody := strings.TrimPrefix(owner, pwaExpandLight)
		for _, family := range []string{wallet.DB_KEY_CHANNEL, "stp-commitment-", "stp-prepared-recovery-"} {
			if strings.HasPrefix(ownerBody, family) && len(ownerBody) > len(family) {
				mapped, err := lightExpandKey(owner)
				return prefix + typedPrefix + protocol + ":" + mapped, err
			}
		}
		return "", fmt.Errorf("invalid typed channel input business key")
	}
	// bitcoinSettingsAcceptedInputKey is a mode-independent source tag.
	// Other supported ledger sources carry the exact owning DB key.
	if tag, ok := strings.CutPrefix(source, "bitcoin-settings-accepted/"); ok && tag != "" {
		return prefix + source, nil
	}
	if source == "" || strings.HasPrefix(strings.TrimPrefix(source, pwaExpandLight), pwaExpandClaim) {
		return "", fmt.Errorf("invalid nested input owner")
	}
	mapped, err := lightExpandKey(source)
	return prefix + mapped, err
}

func addExpandRow(rows map[string]string, native string, raw []byte) (string, error) {
	key, err := lightExpandKey(native)
	if err != nil {
		return "", err
	}
	if _, exists := rows[key]; exists {
		return "", fmt.Errorf("ambiguous key collision in owned device handoff")
	}
	rows[key] = base64.StdEncoding.EncodeToString(raw)
	return key, nil
}

// Copy the persisted test-device rows after the native writer stops. Only
// key namespaces change, including nested aliases. Never edit a record's
// serialized value or source proof to make the browser accept it.
func snapshotPWAExpand(t *testing.T, owner *wallet.Manager, seed *pwaRGBExpandSeed) {
	t.Helper()
	require.Empty(t, wallet.GetDBKeyPrefix(), "fixture capture must originate in the native client")
	seed.Device = make(map[string]string)
	digests := make(map[string][sha256.Size]byte)
	total := 0
	require.NoError(t, owner.GetDB().BatchRead(nil, false, func(key, value []byte) error {
		if len(seed.Device) >= 10000 || total+len(key)+len(value) > 16<<20 {
			return fmt.Errorf("oversized owned RGB expansion database")
		}
		mapped, err := addExpandRow(seed.Device, string(key), value)
		if err != nil {
			return err
		}
		total += len(mapped) + len(value)
		if total > 16<<20 {
			return fmt.Errorf("oversized mapped RGB expansion database")
		}
		digests[mapped] = sha256.Sum256(value)
		return nil
	}))
	require.Len(t, seed.Device, len(digests))
	for key, data := range seed.Device {
		raw, err := base64.StdEncoding.Strict().DecodeString(data)
		require.NoError(t, err, "every handoff value must retain the exact native bytes")
		require.True(t, sha256.Sum256(raw) == digests[key], "owned device row bytes changed")
	}
	verifyExpandDevice(t, seed)
}

func verifyExpandDevice(t *testing.T, seed *pwaRGBExpandSeed) {
	t.Helper()
	row := func(key, family string) []byte {
		t.Helper()
		require.NotEmpty(t, seed.Device[key], "owned device is missing %s", family)
		raw, err := base64.StdEncoding.Strict().DecodeString(seed.Device[key])
		require.NoError(t, err, "owned device has malformed %s", family)
		return raw
	}
	row(wallet.DB_KEY_STATUS, "wallet status")
	row(wallet.DB_KEY_WALLET+seed.WalletID, "original wallet")
	row(pwaExpandLight+wallet.GetChannelKey(seed.Channel), "existing private channel")

	acceptedKey := pwaExpandLight + "stp-accepted-funding:" + seed.Source
	accepted := struct {
		ChannelID string
		Point     string
		Asset     indexer.AssetName
		Inventory []byte
	}{}
	require.NoError(t, wallet.DecodeFromBytes(row(acceptedKey, "accepted funding"), &accepted))
	require.Equal(t, seed.Channel, accepted.ChannelID)
	require.Equal(t, seed.Source, accepted.Point)
	require.Equal(t, seed.Asset, accepted.Asset.String())
	inventory, err := rgb11.DecodeChannelInventory(accepted.Inventory)
	require.NoError(t, err)
	require.Len(t, inventory.Sources, 1)
	require.Equal(t, seed.Source, inventory.Sources[0].OutPoint)
	require.Equal(t, seed.Amount, inventory.Sources[0].Amount.String())
	claimKey := pwaExpandLight + pwaExpandClaim + pwaExpandLight + "stp-accepted-funding:rgb11:" + seed.Source
	var points []string
	require.NoError(t, wallet.DecodeFromBytes(row(claimKey, "exact owned input claim"), &points))
	require.Equal(t, []string{seed.Source}, points)
	require.Empty(t, seed.Device[pwaExpandLight+"stp-accepted-funding-started:"+seed.Source],
		"the synthetic owner has not previously authorized expansion")

	name, err := dkvs.RGB11NameKey(accepted.Asset.Ticker)
	require.NoError(t, err)
	binding, err := swire.DeserializeDKVSRecord(row(pwaExpandLight+"rgb11-name/"+strings.TrimPrefix(name, "/"), "signed RGB name"))
	require.NoError(t, err)
	id, err := dkvs.VerifyRGB11Name(binding, accepted.Asset.Ticker)
	require.NoError(t, err)
	require.Equal(t, seed.Contract, id)
	require.Equal(t, seed.Contract, string(row(pwaExpandLight+"rgb11-short-binding-"+seed.Asset, "short ticker binding")))

	projection := fmt.Sprintf("rgb11-wallet-%s-account-%d-rgb11v2-", seed.WalletID, seed.Account)
	row(projection+"validation-"+seed.ProofHash, "scoped issuance validation")
	object := row(projection+"object-"+seed.ProofHash, "scoped immutable issuance object")
	digest := sha256.Sum256(object)
	require.Equal(t, seed.ProofHash, hex.EncodeToString(digest[:]))
}

func verifyPWAExpand(t *testing.T, logPath string, network *realSatoshiNet, seed *pwaRGBExpandSeed, script []byte, name indexer.AssetName) {
	t.Helper()
	log, err := os.Open(logPath)
	require.NoError(t, err)
	defer log.Close()
	s := bufio.NewScanner(log)
	s.Buffer(make([]byte, 4096), 1<<20)
	var txid string
	for s.Scan() {
		var receipt struct {
			Event  string `json:"event"`
			Anchor string `json:"anchor"`
		}
		if json.Unmarshal(s.Bytes(), &receipt) != nil || receipt.Event != "pwa-rgb-expand-confirmed" {
			continue
		}
		require.Empty(t, txid, "browser reported multiple expansion transactions")
		txid = receipt.Anchor
		require.Len(t, txid, 64)
	}
	require.NoError(t, s.Err())
	require.NotEmpty(t, txid, "the real UI must report its exact anchored transaction")
	hash, err := chainhash.NewHashFromStr(txid)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		a, errA := network.Bootstrap.Client.GetRawTransactionVerbose(hash)
		b, errB := network.Core.Client.GetRawTransactionVerbose(hash)
		return errA == nil && errB == nil && a.Confirmations > 0 && b.Confirmations > 0 &&
			a.BlockHash != "" && a.BlockHash == b.BlockHash && a.Hex == b.Hex
	}, rpcReadyTimeout, 250*time.Millisecond, "both nodes must independently confirm the exact UI expansion in the same block")
	raw, err := network.Core.Client.GetRawTransaction(hash)
	require.NoError(t, err)
	anchor := raw.MsgTx()
	info, _, err := wallet.CheckAnchorTxSig(anchor, false)
	require.NoError(t, err, "this Anchor must carry the real channel signers")
	require.Equal(t, seed.Source, info.Utxo)
	require.Zero(t, info.Value)
	require.NotEmpty(t, anchor.TxOut)
	require.Equal(t, script, anchor.TxOut[0].PkScript)
	require.Zero(t, anchor.TxOut[0].Value)
	require.Len(t, info.Assets, 1)
	require.Equal(t, name, info.Assets[0].Name)
	require.Zero(t, info.Assets[0].BindingSat)
	require.Equal(t, seed.Amount, info.Assets[0].Amount.String())
	require.Equal(t, info.Assets, anchor.TxOut[0].Assets)
	_, present, err := sindexer.NativeAssetProof(anchor)
	require.NoError(t, err)
	require.True(t, present, "the real Anchor must retain its native asset proof")
}
