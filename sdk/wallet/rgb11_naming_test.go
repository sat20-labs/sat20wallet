package wallet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

type namingObservationEvidence struct {
	rgb11wallet.BitcoinEvidenceProvider
	reads int
}

func (e *namingObservationEvidence) GetRawTx(string) ([]byte, error) {
	e.reads++
	return nil, errors.New("UI observation must not read the network")
}

func (e *namingObservationEvidence) GetUTXO(string) (*rgb11wallet.BitcoinUTXO, error) {
	e.reads++
	return nil, errors.New("UI observation must not read the network")
}

type rgb11NamingIssueFixture struct {
	manager           *Manager
	evidence          *rgb11FlowEvidence
	address, outpoint string
	rpc               *rgb11FlowIndexer
	remote            *rgb11MemoryDKVSHTTP
	client            *rgb11MessageNodeClient
}

func newRGB11NamingIssueFixture(t *testing.T) rgb11NamingIssueFixture {
	t.Helper()
	previous := _chain
	_chain = "testnet4"
	t.Cleanup(func() { _chain = previous })
	// Public deterministic test mnemonic, never used with a live wallet.
	issuerWallet := NewInternalWalletWithMnemonic("abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about", "", &chaincfg.TestNet4Params)
	if issuerWallet == nil {
		t.Fatal("create fixture wallet")
	}
	address := issuerWallet.GetAddress()
	script, err := AddrToPkScript(address, &chaincfg.TestNet4Params)
	if err != nil {
		t.Fatal(err)
	}
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 0xffffffff}, []byte{1, 1}, nil))
	tx.AddTxOut(wire.NewTxOut(10000, script))
	var raw bytes.Buffer
	if err := tx.Serialize(&raw); err != nil {
		t.Fatal(err)
	}
	origin := (&wire.OutPoint{Hash: tx.TxHash(), Index: 0}).String()
	evidence := &rgb11FlowEvidence{
		utxos: map[string]*rgb11wallet.BitcoinUTXO{origin: {OutPoint: origin, Value: 10000, PkScript: script, Confirmations: 6}},
		rawTx: map[string][]byte{tx.TxHash().String(): raw.Bytes()}, spendingTx: make(map[string]string),
	}
	output := indexer.NewTxOutput(10000)
	output.OutPointStr, output.OutValue.PkScript = origin, script
	rpc := &rgb11FlowIndexer{
		outputs: map[string]*TxOutput{origin: output},
		plain:   []*indexerwire.TxOutputInfo{{OutPoint: origin, Value: 10000, PkScript: script}},
	}
	remote := newRGB11MemoryDKVSHTTP()
	client := newRGB11MessageNodeClient(remote)
	evidence.txStatuses = map[string]*rgb11wallet.BitcoinTxStatus{
		tx.TxHash().String(): {TxID: tx.TxHash().String(), Confirmed: true, Confirmations: 6},
	}
	manager := newRGB11ActivatedFlowAccount(t, "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about", remote, client, evidence, rpc)
	if manager.wallet.GetAddress() != address {
		t.Fatal("activated issuer changed fixture wallet")
	}
	return rgb11NamingIssueFixture{manager: manager, evidence: evidence, address: address, outpoint: origin, rpc: rpc, remote: remote, client: client}
}

func TestRGB11NamingIssueRenameAndReceiverOrigin(t *testing.T) {
	f := newRGB11NamingIssueFixture(t)
	manager, evidence, address := f.manager, f.evidence, f.address
	issued, err := manager.IssueRGB11Asset(context.Background(), RGB11IssueRequest{
		Schema: "NIA", Ticker: "NAMING", Name: "Naming test", Precision: 0, Amounts: []uint64{1000}, MinConfirmations: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	observation := &namingObservationEvidence{BitcoinEvidenceProvider: evidence}
	manager.rgbManager.evidence = observation
	before, err := manager.GetRGB11State()
	if err != nil || len(before.TickerInfos) != 1 {
		t.Fatalf("state unavailable: %+v %v", before, err)
	}
	info := before.TickerInfos[0]
	want := "naming@" + address[len(address)-12:]
	id, err := rgb11wallet.RGB11ContractIDHex(issued.ContractID)
	if err != nil {
		t.Fatal(err)
	}
	canonical := "rgb11:f:naming@" + id[len(id)-4:]
	if info.DisplayTicker != want || info.AssetKey != issued.AssetName.String() || info.ContractID != issued.ContractID ||
		info.GenesisAddress != address || info.CanonicalName != canonical || info.Verified {
		t.Fatalf("wrong naming view: ticker=%q canonical=%q verified=%t, want ticker=%q canonical=%q and unverified",
			info.DisplayTicker, info.CanonicalName, info.Verified, want, canonical)
	}
	beforeAssets, err := json.Marshal(before.Assets)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.SetRGB11LocalAssetName(issued.ContractID, "my local RGB asset"); err != nil {
		t.Fatal(err)
	}
	after, err := manager.GetRGB11State()
	if err != nil {
		t.Fatal(err)
	}
	afterAssets, err := json.Marshal(after.Assets)
	if err != nil {
		t.Fatal(err)
	}
	if after.TickerInfos[0].DisplayTicker != "my local RGB asset" || after.TickerInfos[0].AssetKey != info.AssetKey ||
		after.TickerInfos[0].CanonicalName != canonical || after.TickerInfos[0].Verified ||
		after.TickerInfos[0].ContractID != info.ContractID || !bytes.Equal(beforeAssets, afterAssets) || observation.reads != 0 {
		t.Fatalf("local rename affected identity/balance or read network: %+v reads=%d", after.TickerInfos[0], observation.reads)
	}
	// The existing projection snapshot must carry aliases through authenticated
	// wallet recovery without changing contract records or receipt identity.
	records, err := manager.rgbManager.projectionStore.ExportSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	foundAlias := false
	for _, record := range records {
		if record.Key == "local-name-"+id {
			foundAlias = string(record.Value) == "my local RGB asset"
		}
	}
	if !foundAlias {
		t.Fatal("projection snapshot omitted local alias")
	}
	if err := manager.SetRGB11LocalAssetName("not-a-contract", "bad"); err == nil {
		t.Fatal("invalid identity accepted by public rename API")
	}
	oldMetadata := *info.TickerInfo
	var oldExt rgb11wallet.TickerExt
	if err := json.Unmarshal(oldMetadata.Content, &oldExt); err != nil {
		t.Fatal(err)
	}
	oldExt.ContractID = ""
	oldMetadata.Content, err = json.Marshal(oldExt)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.rgbManager.RegisterRGB11TickerInfo(&oldMetadata); !errors.Is(err, rgb11wallet.ErrInvalidRGB11Asset) {
		t.Fatalf("legacy metadata without ContractID accepted: %v", err)
	}

	// A different wallet importing the same contract must not substitute its
	// own address (and must not inherit the first wallet's local custom label).
	recipientWallet := NewInternalWalletWithMnemonic("comfort very add tuition senior run eight snap burst appear exile dutch", "", &chaincfg.TestNet4Params)
	if recipientWallet == nil {
		t.Fatal("create recipient fixture")
	}
	recipient := newRGB11ActivatedFlowAccount(t, "comfort very add tuition senior run eight snap burst appear exile dutch", f.remote, f.client, evidence, f.rpc)
	if recipient.wallet.GetAddress() != recipientWallet.GetAddress() {
		t.Fatal("activated recipient changed fixture wallet")
	}
	if _, err := recipient.ImportRGB11Contract(context.Background(), []byte(issued.Armor)); err != nil {
		t.Fatal(err)
	}
	received, err := recipient.GetRGB11State()
	if err != nil || len(received.TickerInfos) != 1 || received.TickerInfos[0].DisplayTicker != want || received.TickerInfos[0].GenesisAddress != address ||
		received.TickerInfos[0].CanonicalName != canonical || received.TickerInfos[0].Verified {
		t.Fatalf("receiver changed provider origin or inherited local alias: %+v %v", received, err)
	}
	// A cold runtime has no ticker cache. The imported contract remains visible
	// in its own wallet scope even though it owns no allocations.
	recipient.tickerInfoMap = make(map[string]*indexer.TickerInfo)
	restarted, err := newRGB11Manager(recipient, recipient.db, recipient.utxoLockerL1, evidence)
	if err != nil {
		t.Fatal(err)
	}
	recipient.rgbManager = restarted
	if err := restarted.selectRGB11Scope(); err != nil {
		t.Fatal(err)
	}
	if err := recipient.SetRGB11LocalAssetName(issued.ContractID, "receiver reload alias"); err != nil {
		t.Fatalf("cold rename must read durable metadata: %v", err)
	}
	received, err = recipient.GetRGB11State()
	if err != nil || len(received.TickerInfos) != 1 || len(received.Assets) != 0 || received.TickerInfos[0].AssetKey != issued.AssetName.String() || received.TickerInfos[0].DisplayTicker != "receiver reload alias" {
		t.Fatalf("zero-balance imported contract disappeared after restart: %+v %v", received, err)
	}
	if err := recipient.SwitchAccount(1); err != nil {
		t.Fatal(err)
	}
	empty, err := recipient.GetRGB11State()
	if err != nil || len(empty.TickerInfos) != 0 {
		t.Fatalf("other wallet scope inherited cached contract: %+v %v", empty, err)
	}
	if err := recipient.SetRGB11LocalAssetName(issued.ContractID, "foreign alias"); !errors.Is(err, rgb11wallet.ErrInvalidRGB11Asset) {
		t.Fatalf("empty wallet renamed another scope's contract: %v", err)
	}
	if err := recipient.SwitchAccount(0); err != nil {
		t.Fatal(err)
	}

	// Canonical names require the future authenticated registry; accepting
	// arbitrary imported metadata here would let a caller impersonate a DID.
	forged := *info.TickerInfo
	var ext rgb11wallet.TickerExt
	if err := json.Unmarshal(forged.Content, &ext); err != nil {
		t.Fatal(err)
	}
	ext.CanonicalName = "rgb11:f:naming@alice"
	forged.Content, err = json.Marshal(ext)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.rgbManager.RegisterRGB11TickerInfo(&forged); !errors.Is(err, rgb11wallet.ErrRGB11STPUnavailable) {
		t.Fatalf("untrusted canonical name accepted: %v", err)
	}
}
