package wallet

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
)

// The adapter output here stands in for data that has already passed the
// independent protocol proof verifier. This exercises only its commit gate.
type acceptedFundingTestMaterial struct{ name indexer.AssetName }

func (a acceptedFundingTestMaterial) acceptedFundingSource(raw []byte, _ string) ([]byte, indexer.AssetInfo, error) {
	return bytes.Clone(raw), indexer.AssetInfo{Name: a.name, Amount: *indexer.NewDefaultDecimal(10)}, nil
}

func TestSTPExternalFundingClaimIsAtomicAndScoped(t *testing.T) {
	db := &rgb11SettlementFaultDB{KVDB: newMemoryKVDB(), failFlush: true}
	p := &Manager{db: db, utxoLockerL1: NewUtxoLocker(db, nil, L1_NETWORK_BITCOIN)}
	channel := &Channel{ChannelInDB: *NewChannelInDB()}
	channel.ChannelId, channel.FundingTime, channel.RedeemScript = "exact-channel", 22, []byte{0x51}
	asset := &AssetName{AssetName: indexer.AssetName{Protocol: "rgb11", Type: indexer.ASSET_TYPE_FT, Ticker: "asset@abcd"}}
	adapter := acceptedFundingTestMaterial{asset.AssetName}
	entropy := [32]byte{1}
	point := strings.Repeat("a", 64) + ":0"
	input := indexer.NewTxOutput(1_000)
	input.OutPointStr, input.OutValue.PkScript = point, channel.GetChannelPkScript()
	store := func(entropy [32]byte, proof string) error {
		return p.persistAcceptedFunding(channel, asset, []*TxOutput{input}, adapter, []byte(proof), entropy)
	}
	if err := store(entropy, "independent accepted proof"); err == nil {
		t.Fatal("failed commit published a funding record")
	}
	if record, err := p.acceptedFunding(point); err != nil || record != nil || p.utxoLockerL1.IsLocked(point) {
		t.Fatalf("failed commit leaked source material or a Locker claim: %v", err)
	}
	db.failFlush = false
	if err := store(entropy, "independent accepted proof"); err != nil {
		t.Fatal(err)
	}
	if !p.utxoLockerL1.IsLocked(point) || len(channel.AssetFunding) != 0 || len(channel.FundingUtxos) != 0 {
		t.Fatal("explicit funding acceptance removed protection or changed the active inventory")
	}
	if err := p.expansionInputCustody(channel, &asset.AssetName, point); err != nil {
		t.Fatalf("exact owner's proof-backed expansion blocked: %v", err)
	}
	if err := p.expansionInputCustody(channel, &ASSET_PLAIN_SAT, point); !errors.Is(err, ErrUtxoReserved) {
		t.Fatalf("private carrier mislabelled white: %v", err)
	}
	p.l1IndexerClient = &IndexerRPCClientMgr{active: &channelHistoryRPC{outputs: map[string]*TxOutput{point: input}}}
	p.l1IndexerClient.localAssets = p
	if out, err := p.GetIndexerClient().GetTxOutput(point); out != nil || !errors.Is(err, ErrL1AssetBalanceUnavailable) {
		t.Fatalf("accepted funding without a wallet allocation returned %v, %v", out, err)
	}
	requireUnknownProofPSBT(t, p, input)
	custody := snapshotExternalFundingCustody(channel)
	public, _, err := p.loadChannelExpansionOutputs(channel.Address, nil, custody, &ASSET_PLAIN_SAT)
	if err != nil || len(public) != 0 {
		t.Fatalf("batch put staged private carrier in a plain selection: %v", err)
	}
	eligible, staged, err := p.loadChannelExpansionOutputs(channel.Address, nil, custody, &asset.AssetName)
	if err != nil || eligible[point] == nil || !staged[point].matches(channel, &asset.AssetName) {
		t.Fatalf("batch discarded the exact private owner's accepted funding: %v", err)
	}
	crossEpoch := &Channel{ChannelInDB: ChannelInDB{ChannelId: channel.ChannelId, FundingTime: channel.FundingTime + 1}}
	if err := p.expansionInputCustody(crossEpoch, &asset.AssetName, point); !errors.Is(err, ErrUtxoReserved) {
		t.Fatalf("later channel reused an existing private claim: %v", err)
	}
	if err := store(entropy, "unrelated replay"); !errors.Is(err, ErrUtxoReserved) {
		t.Fatalf("mutable accepted ownership: %v", err)
	}
	if err := p.utxoLockerL1.SetLockReason(point, common.UtxoLockManual); err != nil {
		t.Fatal(err)
	}
	if err := p.expansionInputCustody(channel, &asset.AssetName, point); !errors.Is(err, ErrUtxoReserved) {
		t.Fatalf("exact funding owner bypassed an independent manual lock: %v", err)
	}
}

func TestSTPExpansionRequiresLocalAdmissionBeforeAdoption(t *testing.T) {
	resv := &SplicingReservation{
		SplicingDataInDB: SplicingDataInDB{AssetName: &PLAIN_ASSET},
		RevocationInfo:   RevocationInfo{Channel: &Channel{ChannelInDB: *NewChannelInDB()}},
		SplicingInputs:   []*TxOutput{indexer.NewTxOutput(10_000)},
	}
	if err := (&Manager{}).AdoptChannelExpansion(resv); err == nil {
		t.Fatal("a caller bypassed exact local expansion admission")
	}
}

func TestSTPExternalFundingReadmissionAcrossReopen(t *testing.T) {
	db := &rgb11SettlementFaultDB{KVDB: newMemoryKVDB()}
	p := &Manager{db: db, utxoLockerL1: NewUtxoLocker(db, nil, L1_NETWORK_BITCOIN)}
	channel := func(generation int64, script byte) *Channel {
		return &Channel{ChannelInDB: ChannelInDB{ChannelId: "same-payment-keys", FundingTime: generation,
			RedeemScript: []byte{script}}}
	}
	original, reopened, later := channel(22, 0x51), channel(23, 0x51), channel(24, 0x51)
	asset := &AssetName{AssetName: indexer.AssetName{Protocol: "rgb11", Type: indexer.ASSET_TYPE_FT, Ticker: "asset@abcd"}}
	adapter := acceptedFundingTestMaterial{asset.AssetName}
	point := strings.Repeat("b", 64) + ":0"
	store := func(owner *Channel, entropy [32]byte, material string) error {
		input := indexer.NewTxOutput(1_000)
		input.OutPointStr, input.OutValue.PkScript = point, owner.GetChannelPkScript()
		return p.persistAcceptedFunding(owner, asset, []*TxOutput{input}, adapter, []byte(material), entropy)
	}
	proof := "same fully validated source"
	oldEntropy, newEntropy := [32]byte{1}, [32]byte{2}
	if err := store(original, oldEntropy, proof); err != nil {
		t.Fatal(err)
	}
	if err := p.needProoflessRecoveryOutpoints([]string{point}); err == nil {
		t.Fatal("proofless recovery accepted exclusive staged carrier")
	}
	if err := store(channel(23, 0x52), newEntropy, proof); !errors.Is(err, ErrUtxoReserved) {
		t.Fatalf("a different payment script reused the claim: %v", err)
	}
	if err := store(reopened, newEntropy, "another proof"); !errors.Is(err, ErrUtxoReserved) {
		t.Fatalf("a newer generation replaced immutable source bytes: %v", err)
	}
	const otherOwner = "old signed funding journal"
	if err := p.utxoLockerL1.restoreProtectedInputs(protectedInputSources{otherOwner: {point: {}}}); err != nil {
		t.Fatal(err)
	}
	if err := store(reopened, newEntropy, proof); !errors.Is(err, ErrUtxoReserved) {
		t.Fatalf("re-admission took another signed owner's input: %v", err)
	}
	if err := p.utxoLockerL1.restoreProtectedInputs(protectedInputSources{otherOwner: nil}); err != nil {
		t.Fatal(err)
	}
	db.failFlush = true
	if err := store(reopened, newEntropy, proof); err == nil {
		t.Fatal("atomic re-admission reported success without persistence")
	}
	if record, err := p.acceptedFunding(point); err != nil || !record.matches(original, &asset.AssetName) ||
		!p.utxoLockerL1.IsLocked(point) {
		t.Fatalf("failed rollover changed the protected prior owner: %v", err)
	}
	db.failFlush = false
	if err := store(reopened, newEntropy, proof); err != nil {
		t.Fatalf("original carrier cannot be readmitted with the original script on explicit reopen: %v", err)
	}
	if err := p.expansionInputCustody(reopened, &asset.AssetName, point); err != nil {
		t.Fatalf("new exact owner cannot use the rolled-over carrier: %v", err)
	}
	if err := p.expansionInputCustody(original, &asset.AssetName, point); !errors.Is(err, ErrUtxoReserved) {
		t.Fatalf("an old generation reused the transferred record: %v", err)
	}
	if err := p.markAcceptedExpansionStarted(reopened, asset, point, newEntropy); err != nil {
		t.Fatal(err)
	}
	p.utxoLockerL1 = NewUtxoLocker(db, nil, L1_NETWORK_BITCOIN)
	if err := store(later, [32]byte{3}, proof); !errors.Is(err, ErrUtxoReserved) {
		t.Fatalf("a lost previous authorization allowed moving a protected carrier: %v", err)
	}
}
