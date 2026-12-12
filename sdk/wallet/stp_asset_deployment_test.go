package wallet

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	stxscript "github.com/sat20-labs/satoshinet/txscript"
)

func TestLaunchPoolAssetDependenciesRetainSignedContent(t *testing.T) {
	pool := rgb11LaunchTestContent()
	pool.AssetName = indexer.AssetName{Protocol: rgb11wallet.Protocol, Type: indexer.ASSET_TYPE_FT, Ticker: "pool@aaaa"}
	identity := rgb11LaunchPoolIdentity{precision: 2, source: wire.OutPoint{Index: 0x78563412}}
	for i := range identity.genesisHash {
		identity.genesisHash[i] = 0xbb
		identity.source.Hash[i] = 0xcc
	}
	pool.AssetDependencies = map[string][]byte{pool.AssetName.Protocol: identity.encode()}
	encoded, err := pool.Encode()
	if err != nil {
		t.Fatal(err)
	}
	// Golden legacy signed layout: direct 70-byte Script push, version,
	// precision, genesis digest, source hash, and little-endian source vout.
	tail := append([]byte{70, 1, 2}, bytes.Repeat([]byte{0xbb}, 32)...)
	tail = append(tail, bytes.Repeat([]byte{0xcc}, 32)...)
	tail = append(tail, 0x12, 0x34, 0x56, 0x78)
	if !bytes.HasSuffix(encoded, tail) {
		t.Fatal("opaque dependency changed signed binary content")
	}
	copy := NewLaunchPoolContract()
	if err := copy.Decode(encoded); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(copy.AssetDependencies[pool.AssetName.Protocol], pool.AssetDependencies[pool.AssetName.Protocol]) {
		t.Fatal("dependency was not retained during signed decode")
	}
	roundTrip, err := copy.Encode()
	if err != nil || !bytes.Equal(encoded, roundTrip) {
		t.Fatalf("encoded content changed across the dependency round trip: %v", err)
	}
	for _, fixture := range []struct {
		name string
		data []byte
	}{
		{"missing dependency", encoded[:len(encoded)-len(tail)]},
		{"invalid dependency push", append(bytes.Clone(encoded[:len(encoded)-len(tail)]), stxscript.OP_PUSHDATA1)},
		{"second dependency", append(bytes.Clone(encoded), tail...)},
		{"truncated trailing data", append(bytes.Clone(encoded), stxscript.OP_PUSHDATA1)},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			if err := NewLaunchPoolContract().Decode(fixture.data); err == nil {
				t.Fatal("invalid protocol-backed launchpool was accepted")
			}
		})
	}

	manager := &Manager{db: newMemoryKVDB()}
	runtime := NewLaunchPoolContractRuntime(manager)
	runtime.LaunchPoolContract = *pool
	runtime.ChannelAddr, runtime.Divisibility = "round-trip-channel", 2
	snapshot, err := json.Marshal(runtime)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(snapshot, &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields["assetDependencies"]) != 0 || len(fields["channelAddr"]) == 0 || len(fields["divisibility"]) == 0 {
		t.Fatalf("original JSON lost embedded runtime fields or acquired an opaque variant: %s", snapshot)
	}
	for _, legacy := range []string{"rgbPrecision", "rgbGenesisHash", "rgbSourcePoint"} {
		if _, found := fields[legacy]; !found {
			t.Fatalf("runtime omitted original field %q", legacy)
		}
	}
	var static LaunchPoolContract
	if err := readLaunchPoolJSON([]byte(pool.Content()), &static, &static); err != nil ||
		!bytes.Equal(static.AssetDependencies[pool.AssetName.Protocol], identity.encode()) {
		t.Fatalf("static original JSON did not give the exact unchanged dependency: %v", err)
	}
	restored := NewLaunchPoolContractRuntime(manager)
	if err := restored.InitFromJson(snapshot, manager); err != nil {
		t.Fatal(err)
	}
	if restored.ChannelAddr != runtime.ChannelAddr || restored.Divisibility != 2 ||
		!bytes.Equal(restored.AssetDependencies[pool.AssetName.Protocol], identity.encode()) {
		t.Fatal("runtime JSON did not retain its ordinary status and exact dependency")
	}
	data, err := runtime.GobEncode()
	if err != nil {
		t.Fatal(err)
	}
	if err := restored.GobDecode(data); err != nil {
		t.Fatal(err)
	}
	gobContent, err := restored.LaunchPoolContract.Encode()
	if err != nil || !bytes.Equal(encoded, gobContent) {
		t.Fatalf("runtime Gob did not retain signed content: %v", err)
	}

	delete(fields, "assetDependencies")
	fields["rgbPrecision"] = json.RawMessage("2")
	fields["rgbGenesisHash"], _ = json.Marshal("old-hash")
	fields["rgbSourcePoint"], _ = json.Marshal("old-point")
	legacy, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := restored.InitFromJson(legacy, manager); err == nil {
		t.Fatal("malformed original JSON fields bypassed required asset dependency")
	}
	runtime.AssetDependencies = nil
	incomplete, err := runtime.GobEncode()
	if err != nil {
		t.Fatal(err)
	}
	if err := restored.GobDecode(data); err != nil {
		t.Fatal(err)
	}
	if err := restored.GobDecode(incomplete); err == nil {
		t.Fatal("an already-allocated runtime inherited absent durable dependency")
	}
}

func TestOrdinaryLaunchPoolOldTail(t *testing.T) {
	pool := NewLaunchPoolContract()
	pool.AssetName = indexer.AssetName{Protocol: indexer.PROTOCOL_NAME_ORDX, Type: indexer.ASSET_TYPE_FT, Ticker: "pool"}
	pool.AssetSymbol, pool.BindingSat, pool.MintAmtPerSat = 1, 2, 1
	pool.MaxSupply, pool.LaunchRatio, pool.ReserveRatio, pool.DisplayName = 400_000, 50, 10, "POOL"
	full, err := pool.Encode()
	if err != nil {
		t.Fatal(err)
	}
	// Signed optional fields follow the required prefix: reserve ratio, then display name.
	suffix := []byte{stxscript.OP_10, stxscript.OP_DATA_4, 'P', 'O', 'O', 'L'}
	if !bytes.HasSuffix(full, suffix) {
		t.Fatalf("signed optional field order changed: %x", full)
	}
	required := full[:len(full)-len(suffix)]
	withReserve := required[:len(required)+1]
	for _, fixture := range []struct {
		name    string
		data    []byte
		reserve int
		display string
	}{
		{"both absent", required, 0, ""},
		{"only display absent", withReserve, 10, ""},
		{"both present", full, 10, "POOL"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			decoded := *pool // A reused receiver must clear absent fields.
			if err := decoded.Decode(fixture.data); err != nil {
				t.Fatal(err)
			}
			if decoded.ReserveRatio != fixture.reserve || decoded.DisplayName != fixture.display || len(decoded.AssetDependencies) != 0 {
				t.Fatal("unexpected optional fields or asset dependency")
			}
		})
	}
	for _, fixture := range []struct {
		name    string
		data    []byte
		reserve int
		display string
	}{
		{"truncated reserve", append(bytes.Clone(required), stxscript.OP_PUSHDATA1), 0, ""},
		{"legacy reserve opcode", append(bytes.Clone(required), stxscript.OP_DUP), 0, ""},
		{"truncated display", append(bytes.Clone(withReserve), stxscript.OP_DATA_2, 'P'), 10, ""},
		{"legacy display opcode", append(bytes.Clone(withReserve), stxscript.OP_DUP), 10, ""},
		{"unknown tail", append(bytes.Clone(full), stxscript.OP_DATA_2, 'A', 'B'), 10, "POOL"},
		{"truncated trailing data", append(bytes.Clone(full), stxscript.OP_PUSHDATA1), 10, "POOL"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			decoded := NewLaunchPoolContract()
			if err := decoded.Decode(fixture.data); err != nil {
				t.Fatalf("ordinary optional tail no longer decodes as before: %v", err)
			}
			if decoded.ReserveRatio != fixture.reserve || decoded.DisplayName != fixture.display || len(decoded.AssetDependencies) != 0 {
				t.Fatal("legacy optional tail changed meaning")
			}
		})
	}
}

func TestSTPAssetDeploymentRejectsInvalidDependencySets(t *testing.T) {
	p := &Manager{}
	ctx := context.Background()
	req := STPAssetDeploymentRequest{Content: "{}"}
	if got, err := p.PrepareSTPAssetDeployment(ctx, req); err != nil || got != req.Content {
		t.Fatalf("ordinary deployment entered asset preparation: %q %v", got, err)
	}
	for _, deps := range []map[string][]byte{
		{"unknown": []byte("material")},
		{rgb11wallet.Protocol: nil},
		{rgb11wallet.Protocol: []byte("material"), "unknown": []byte("other")},
	} {
		req.AssetDependencies = deps
		if _, err := p.PrepareSTPAssetDeployment(ctx, req); err == nil {
			t.Fatalf("accepted invalid asset dependency set: %v", deps)
		}
	}
}
