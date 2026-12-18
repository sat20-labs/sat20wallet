//go:build js && wasm

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"syscall/js"
	"testing"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/rgb11/consensus"
	"github.com/sat20-labs/rgb11/consignment"
	"github.com/sat20-labs/rgb11/issuance"
	"github.com/sat20-labs/rgb11/schemas"
	"github.com/sat20-labs/rgb11/seals"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	rgb "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

func TestRGBReadOnlyTickerDetails(t *testing.T) {
	const contract = "rgb:Ar4ouaLv-b7f7Dc_-z5EMvtu-FA5KNh1-nlae~jk-8xMBo7E"
	name := indexer.AssetName{Protocol: rgb.Protocol, Type: indexer.ASSET_TYPE_FT, Ticker: "test@Bo7E"}
	id, err := consensus.ParseContractID(contract)
	if err != nil {
		t.Fatal(err)
	}
	descriptor, err := schemas.ByKind(schemas.NIA)
	if err != nil {
		t.Fatal(err)
	}
	genesisTxID := strings.Repeat("2", 64)
	ext := rgb.TickerExt{
		AssetName: name, Ticker: "TEST", ContractID: contract, OriginalAssetID: contract,
		ValidationStatus: "valid", SchemaID: descriptor.SchemaID, ContractHash: strings.Repeat("3", 64),
		NamingStatus: "local-address", GenesisAddress: "fixture-origin", GenesisOutpoint: genesisTxID + ":3",
	}
	info := indexer.TickerInfo{
		AssetName: name, ContractID: hex.EncodeToString(id[:]), Divisibility: 2,
		TotalMinted: "18446744073709551615", MaxSupply: "18446744073709551615", Description: "fixture description",
		DeployTx: strings.Repeat("4", 64),
	}
	withExt := func(ext rgb.TickerExt) *indexer.TickerInfo {
		t.Helper()
		content, err := json.Marshal(ext)
		if err != nil {
			t.Fatal(err)
		}
		copy := info
		copy.Content = content
		return &copy
	}
	details := wallet.RGBTickerDetails(&name, withExt(ext))
	payload := js.ValueOf(details)
	if payload.Get("asset_name").String() != name.String() || payload.Get("contract_id").String() != contract ||
		payload.Get("ticker").String() != "TEST" || payload.Get("schema").String() != "NIA" ||
		payload.Get("precision").Int() != 2 || payload.Get("issued_supply").String() != "184467440737095516.15" ||
		payload.Get("max_supply").String() != "184467440737095516.15" || payload.Get("description").String() != info.Description ||
		payload.Get("genesis_outpoint").String() != ext.GenesisOutpoint || payload.Get("genesis_txid").String() != genesisTxID {
		t.Fatal("verified detail projection lost identity, genesis or exact supply")
	}

	withoutOrigin := ext
	withoutOrigin.GenesisOutpoint, withoutOrigin.GenesisAddress = "", ""
	plain := withExt(withoutOrigin)
	plain.Divisibility, plain.TotalMinted, plain.MaxSupply, plain.Description = 0, "100", "", ""
	details = wallet.RGBTickerDetails(&name, plain)
	if details["precision"] != 0 || details["issued_supply"] != "100" ||
		details["max_supply"] != nil || details["description"] != nil ||
		details["genesis_outpoint"] != nil || details["genesis_txid"] != nil {
		t.Fatal("missing genesis or optional fields were invented, or precision zero was omitted")
	}

	other := name
	other.Ticker = "test@bo7E"
	wrongID := id
	wrongID[0] ^= 1
	wrongFullID := withExt(ext)
	wrongFullID.ContractID = hex.EncodeToString(wrongID[:])
	unverified := ext
	unverified.ContractHash = ""
	if wallet.RGBTickerDetails(&other, withExt(ext)) != nil ||
		wallet.RGBTickerDetails(&name, wrongFullID) != nil ||
		wallet.RGBTickerDetails(&name, withExt(unverified)) != nil {
		t.Fatal("details accepted a case-mismatched asset, a different full ID or missing validation material")
	}
}

func TestRGBReadOnlyTickerLegacyEnvelope(t *testing.T) {
	previous := _mgr
	_mgr = &wallet.Manager{}
	defer func() { _mgr = previous }()

	for _, args := range [][]js.Value{
		{js.ValueOf("::")},
		{js.ValueOf("::"), js.ValueOf(true)},
		{js.ValueOf("::"), js.ValueOf(false), js.ValueOf(true)},
	} {
		promise := getTickerInfo(js.Undefined(), args).(js.Value)
		result := awaitAccountResult(t, promise)
		data := result.Get("data")
		if result.Get("code").Int() != 0 || data.Get("ticker").Type() != js.TypeString ||
			!data.Get("rgb_details").IsUndefined() || js.Global().Get("Object").Call("keys", data).Length() != 1 {
			t.Fatal("legacy or non-RGB ticker query changed its response envelope")
		}
	}
}

func TestRGBReadOnlyTickerUDASupply(t *testing.T) {
	// Use the same issuance and metadata decoder as the SDK, with an isolated seal.
	txid := [32]byte{1}
	seal, err := seals.NewGraphBlindSeal(txid[:], 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	issued, err := issuance.Issue(issuance.Spec{
		Kind: schemas.UDA, Network: issuance.BitcoinRegtest, Ticker: "UDA",
		Name: "Unique projection fixture", Timestamp: 1_730_000_000,
		Allocations: []issuance.Allocation{{Seal: seal, Amount: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	contract, err := consignment.EncodeFile(issued.Container)
	if err != nil {
		t.Fatal(err)
	}
	public, reg, err := rgb.NewRGB11ContractValue(contract)
	if err != nil {
		t.Fatal(err)
	}
	name, err := rgb.ContractAssetKeyFromContainer(issued.Container, reg.AssetType)
	if err != nil {
		t.Fatal(err)
	}
	schema, types := issued.Container.SchemaValues()
	genesis, ok := issued.Container.Value.Field("genesis")
	if !ok {
		t.Fatal("issued UDA has no genesis")
	}
	metadata, err := schemas.ExtractGenesisAssetMetadata(schema, types, genesis)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(public.ContractContent)
	content, err := json.Marshal(rgb.TickerExt{
		AssetName: name, Ticker: metadata.Ticker, ValidationStatus: "valid",
		ContractID: issued.ContractID, OriginalAssetID: issued.ContractID,
		SchemaID: reg.SchemaID, ContractHash: hex.EncodeToString(digest[:]),
	})
	if err != nil {
		t.Fatal(err)
	}
	info := indexer.TickerInfo{
		AssetName: name, ContractID: reg.ContractID, Content: content, Divisibility: int(metadata.Precision),
		TotalMinted: strconv.FormatUint(metadata.IssuedSupply, 10), MaxSupply: strconv.FormatUint(metadata.MaxSupply, 10),
	}
	data, err := wallet.EncodeToBytes(&info)
	if err != nil {
		t.Fatal(err)
	}

	// Initialize the normal ticker reader without starting a wallet or any indexer.
	db := &rgbTickerFixtureDB{rows: make(map[string][]byte)}
	loopback := &common.Indexer{Scheme: "http", Host: "127.0.0.1:1"}
	bootstrap := "b@" + indexer.GetBootstrapPubKeyForChain("regtest") + "@http://" + loopback.Host
	manager := wallet.NewManager(&common.Config{
		Env: "dev", Chain: "regtest", IndexerL1: loopback, IndexerL2: loopback, Peers: []string{bootstrap},
	}, db)
	if manager == nil {
		t.Fatal("create the local ticker reader")
	}
	defer manager.Close()
	if err := db.Write([]byte(wallet.GetTickerInfoKey(name.String())), data); err != nil {
		t.Fatal(err)
	}
	previous := _mgr
	_mgr = manager
	defer func() { _mgr = previous }()

	promise := getTickerInfo(js.Undefined(), []js.Value{js.ValueOf(name.String()), js.ValueOf(false), js.ValueOf(true)}).(js.Value)
	result := awaitAccountResult(t, promise)
	if result.Get("code").Int() != 0 {
		t.Fatal("existing ticker query failed")
	}
	response := result.Get("data")
	var generic indexer.TickerInfo
	if err := json.Unmarshal([]byte(response.Get("ticker").String()), &generic); err != nil ||
		generic.TotalMinted != info.TotalMinted || generic.MaxSupply != info.MaxSupply {
		t.Fatal("UDA details changed the original ticker metadata")
	}
	details := response.Get("rgb_details")
	if details.Type() != js.TypeObject || details.Get("schema").String() != "UDA" ||
		details.Get("precision").Int() != 0 || details.Get("asset_name").String() != name.String() ||
		details.Get("contract_id").String() != issued.ContractID {
		t.Fatal("verified UDA did not resolve through the existing ticker query")
	}
	if got, max := details.Get("issued_supply").String(), details.Get("max_supply").String(); got != "1" || max != "1" {
		t.Fatalf("UDA supply = %s/%s, want 1/1", got, max)
	}
}

// Only the normal local-read and empty-manager initialization operations are
// needed here. Any unexpected storage operation fails through the nil embed.
type rgbTickerFixtureDB struct {
	indexer.KVDB
	rows map[string][]byte
}

func (db *rgbTickerFixtureDB) Read(key []byte) ([]byte, error) {
	value, ok := db.rows[string(key)]
	if !ok {
		return nil, indexer.ErrKeyNotFound
	}
	return append([]byte(nil), value...), nil
}

func (db *rgbTickerFixtureDB) Write(key, value []byte) error {
	db.rows[string(key)] = append([]byte(nil), value...)
	return nil
}

func (db *rgbTickerFixtureDB) BatchRead(prefix []byte, _ bool, visit func(k, v []byte) error) error {
	for key, value := range db.rows {
		if strings.HasPrefix(key, string(prefix)) {
			if err := visit([]byte(key), append([]byte(nil), value...)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (db *rgbTickerFixtureDB) Scan(options indexer.ScanOptions, visit func(k, v []byte) error) error {
	return indexer.ScanWithBatchRead(options, db.BatchRead, visit)
}
