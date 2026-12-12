package wallet

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

func TestOwnSpliceFundingReceipt(t *testing.T) {
	previousChain := indexer.CHAIN
	indexer.CHAIN = "testnet"
	t.Cleanup(func() { indexer.CHAIN = previousChain })

	fixture := newRGB11MonitorReceiveFixture(t)
	manager := fixture.manager
	name := fixture.state.Asset.Name
	ticker, err := manager.localRGB11TickerInfo(&name)
	if err != nil {
		t.Fatal(err)
	}
	seedRGB11RegistryName(t, manager, name, "SEND", ticker.ContractID)
	asset := &AssetName{AssetName: name}
	channel := &Channel{ChannelInDB: *NewChannelInDB(), manager: manager}
	channel.ChannelId, channel.Status = "own-rgb-funding", CS_READY
	channel.LocalCommitment, channel.RemoteCommitment = NewChannelCommitment(), NewChannelCommitment()
	channel.SetLocalWallet(manager.wallet.Clone())
	manager.mutex.Lock()
	manager.channelMap = map[string]*Channel{channel.ChannelId: channel}
	manager.mutex.Unlock()

	points := []string{fixture.carrier}
	request := []byte("own RGB splice-in")
	evidence, err := manager.PrepareChannelSplicingEvidence(channel, &name, points, nil, request, nil)
	if err != nil {
		t.Fatal(err)
	}
	inputs, err := (rgb11STPProtocol{}).localSpliceFunding(manager, channel, &name, points, evidence)
	if err != nil {
		t.Fatal(err)
	}
	channel.Mutex.Lock()
	defer channel.Mutex.Unlock()
	if err := evidence.ValidateForChannel(channel, request); err != nil {
		t.Fatal(err)
	}
	facts, err := stpRGBPriorReservationEvidence(evidence)
	if err != nil || facts == nil || facts.ownSplice == nil {
		t.Fatalf("missing wallet-owned receipt: %v", err)
	}
	root := facts.ownSplice.roots[fixture.carrier]
	if root.receipt == "" || facts.statuses[fixture.state.WitnessTxID].value != nil {
		t.Fatal("fixture must have the exact receive receipt without a live witness observation")
	}
	candidate, changed, err := manager.stpFundingValidationContext(channel, inputs, evidence.useView())
	if err != nil {
		t.Fatal(err)
	}
	funding, err := manager.prepareSTPChannelFundsWithView(channel, asset, inputs, evidence.useView())
	if err != nil {
		t.Fatal(err)
	}
	inv, err := rgb11wallet.DecodeChannelInventory(funding[rgb11wallet.Protocol])
	if err != nil || len(inv.Sources) != 1 || !sameSTPRGB11Funding(inv.Sources[0], root.source) {
		t.Fatalf("candidate did not retain the exact local RGB source: %v", err)
	}
	if p := fixture.probe; p.rawCalls != 0 || p.statusCalls != 0 || p.tipCalls != 0 || len(p.pairs) != 0 {
		t.Fatal("local candidate reread Bitcoin history")
	}

	validator := rgb11STPProtocol{view: facts.useView()}
	changed[0].Assets[0].Amount = *indexer.NewDecimalWithScale(19_999, 0)
	if _, err := validator.ValidateChannelFunding(manager, candidate, asset, changed, funding[rgb11wallet.Protocol]); !errors.Is(err, ErrRGB11AssetPreservation) {
		t.Fatalf("changed input amount was accepted from a saved receipt: %v", err)
	}
	peer := facts.Clone()
	peer.ownSplice = nil
	validator.view = peer.useView()
	if _, err := validator.ValidateChannelFunding(manager, candidate, asset, inputs, funding[rgb11wallet.Protocol]); err == nil {
		t.Fatal("funding without local authority skipped current Bitcoin evidence")
	}
}

func rgbReservationBindingFixture(t *testing.T) (*Channel, *stpRGBReservationEvidence) {
	t.Helper()
	owner := NewInternalWalletWithMnemonic(channelHeartbeatTestMnemonic, "", GetChainParam())
	channel := &Channel{ChannelInDB: *NewChannelInDB(), localWallet: owner}
	channel.LocalCommitment, channel.RemoteCommitment = NewChannelCommitment(), NewChannelCommitment()
	channel.ChannelId, channel.Status, channel.CommitHeight, channel.ResvId = "rgb-facts-binding", CS_READY, 7, 19
	asset := &indexer.AssetName{Protocol: "rgb11", Type: indexer.ASSET_TYPE_FT, Ticker: "binding@1111"}
	facts, _, _, err := captureSTPRGBEvidence(channel, asset, []string{"owned-input"}, nil, []byte("one-request"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return channel, facts
}

func TestSTPRGBReservationRejectsChangedRequestAndCaptureInputs(t *testing.T) {
	for _, scenario := range []string{"request", "channel-height", "channel-instance", "inventory", "reservation-input", "reservation-phase"} {
		t.Run(scenario, func(t *testing.T) {
			channel, facts := rgbReservationBindingFixture(t)
			if err := facts.ValidateForChannel(channel, []byte("one-request")); err != nil {
				t.Fatal(err)
			}
			request := []byte("one-request")
			switch scenario {
			case "request":
				request = []byte("another-request")
			case "channel-height":
				channel.CommitHeight++
			case "channel-instance":
				replacement := *channel
				channel = &replacement
			case "inventory":
				channel.AssetFunding["rgb11"] = []byte("changed-query-dependencies")
			default:
				resv := &SplicingReservation{RevocationInfo: RevocationInfo{Channel: channel},
					SplicingInputs: []*TxOutput{{OutPointStr: "owned-input"}}}
				resv.Id, resv.Status = 19, RS_INIT
				facts.reservation, facts.reservationID, facts.reservationStatus = resv, resv.Id, resv.Status
				if scenario == "reservation-input" {
					resv.SplicingInputs[0].OutPointStr = "different-input"
				} else {
					resv.Status = RS_CLOSED
				}
			}
			if err := facts.ValidateForChannel(channel, request); err == nil {
				t.Fatal("changed capture was allowed into signing phase")
			}
		})
	}
}

func TestSTPRGBReservationStickyMissingAndDeepClone(t *testing.T) {
	facts, _, main, proof := rgb11ResvEvidenceFixture(t)
	view := facts.useView()
	if view != facts.useView() {
		t.Fatal("one synchronous operation did not retain its exact view")
	}
	if err := view.addLocallyConstructed(main, proof); err != nil {
		t.Fatal(err)
	}
	clone := facts.Clone()
	clone.prepared[main.TxID()][0]++
	if bytes.Equal(clone.prepared[main.TxID()], facts.prepared[main.TxID()]) {
		t.Fatal("detached reservation aliases Prepared bytes")
	}
	if _, err := view.GetRawTx(strings.Repeat("f", 64)); !errors.Is(err, errSTPRGBEvidenceMissing) {
		t.Fatal(err)
	}
	if !errors.Is(facts.newView().complete(), errSTPRGBEvidenceMissing) {
		t.Fatal("a new helper view cleared sticky missing")
	}
	if !errors.Is(facts.Clone().useView().complete(), errSTPRGBEvidenceMissing) {
		t.Fatal("detached clone cleared sticky missing")
	}
}

func TestSTPRGBReservationPureLegacyDoesNotQueryOrAttachFacts(t *testing.T) {
	channel := &Channel{ChannelInDB: *NewChannelInDB()}
	// No RGB manager/provider or wallet is configured. A legacy operation
	// must still bypass RGB11 observation, with the runtime slot left nil.
	facts, err := (&Manager{}).PrepareChannelSplicingEvidence(channel, &ASSET_PLAIN_SAT, nil, nil, []byte("legacy"), nil)
	if err != nil || facts != nil {
		t.Fatalf("legacy acquired RGB facts or provider requirement: %v", err)
	}
	if err := facts.ValidateForChannel(channel, []byte("legacy")); err != nil {
		t.Fatal(err)
	}
}

func TestChannelEvidenceOpaqueHandleRetainsProtocolAndStickyFailure(t *testing.T) {
	channel, facts := rgbReservationBindingFixture(t)
	evidence, err := wrapChannelReservationEvidence("rgb11", facts, nil)
	if err != nil || evidence == nil {
		t.Fatalf("wrap reservation evidence: %v", err)
	}
	request := []byte("one-request")
	if err := evidence.ValidateForChannel(channel, request); err != nil {
		t.Fatal(err)
	}
	if _, err := evidence.stateForProtocol("unrelated"); err == nil {
		t.Fatal("opaque evidence crossed asset protocol keys")
	}
	facts.useView().unavailable("test", "opaque-handle")
	clone := evidence.Clone()
	if clone == evidence || !errors.Is(clone.ValidateForChannel(channel, request), errSTPRGBEvidenceMissing) {
		t.Fatal("detached opaque handle lost sticky validation state")
	}
}

func TestPlainChannelExpansionDoesNotCreateEvidenceRuntime(t *testing.T) {
	channel := &Channel{ChannelInDB: *NewChannelInDB()}
	reads := new(expandReads)
	manager := &Manager{}
	evidence, err := manager.prepareExpandEvidence(channel, &ASSET_PLAIN_SAT, "plain", []byte("expand"), reads)
	if err != nil || evidence != nil || reads.evidence != nil || manager.stpArchive.runtime.Load() != nil {
		t.Fatalf("ordinary expansion initialized a private proof lifecycle: %v", err)
	}
}
