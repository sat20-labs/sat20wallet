package wallet

import (
	"bytes"
	"context"
	"testing"

	"github.com/btcsuite/btcd/wire"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

func TestSTPClosedWithdrawalUsesOnlyVerifiedRetiredJournalAsHistory(t *testing.T) {
	oldChain := _chain
	_chain = "regtest"
	t.Cleanup(func() { _chain = oldChain })
	observed, sources, _, _ := rgb11ResvEvidenceFixture(t)
	channel, _ := rgbReservationBindingFixture(t)
	channel.ChannelId, channel.CommitHeight, channel.AssetEntropy = observed.channelID, int(observed.height), observed.entropy
	point, err := wire.NewOutPointFromString(sources[0].OutPoint)
	if err != nil {
		t.Fatal(err)
	}
	exit := wire.NewMsgTx(2)
	exit.AddTxIn(wire.NewTxIn(point, nil, nil))
	if _, err := rgb11wallet.ReserveChannelDBC(exit, 0); err != nil {
		t.Fatal(err)
	}
	exit.AddTxOut(wire.NewTxOut(700, sources[0].PkScript))
	step, err := rgb11wallet.BuildChannelStep(context.Background(), sources, exit, 0,
		[]rgb11wallet.ChannelAssignment{{OutputIndex: 1, Amount: sources[0].Amount}},
		rgb11wallet.ChannelContext{ChannelID: channel.ChannelId, BitcoinNetwork: observed.network,
			Height: observed.height, Entropy: observed.entropy, Operation: string(STPOpSpliceOut), Branch: "funding"}, observed.newView())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := rgb11wallet.EncodeChannelPackage(&rgb11wallet.ChannelPackage{Version: 1, Funding: sources, Steps: []rgb11wallet.ChannelStep{*step}})
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := rgb11wallet.EncodeChannelInventoryWithLast(nil, raw)
	if err != nil {
		t.Fatal(err)
	}
	channel.AssetFunding = map[string][]byte{rgb11wallet.Protocol: inventory}
	p := &Manager{db: newMemoryKVDB()} // deliberately no private scope or evidence transport
	observed.channel = channel
	if err := p.keepSTPRGBPaymentWitnesses(observed, []string{point.Hash.String()}); err != nil {
		t.Fatal(err)
	}
	plan, err := inspectClosedWithdrawal(&channel.ChannelInDB)
	if err != nil || plan.adapter != nil || len(plan.history) != 1 {
		t.Fatalf("did not distinguish retired-only candidate: %+v %v", plan, err)
	}
	public, err := plan.publicChannel(p, channel)
	if err != nil || public == channel || len(public.AssetFunding) != 0 || !bytes.Equal(channel.AssetFunding[rgb11wallet.Protocol], inventory) {
		t.Fatalf("failed to assess verified history without modifying persisted material: %v", err)
	}
	channel.AssetEntropy[0]++
	if _, err := plan.publicChannel(p, channel); err == nil {
		t.Fatal("foreign history was used as proofless withdrawal authorization")
	}
	channel.AssetEntropy[0]--
	channel.RemoteCommitment.AssetProofs = map[string][]byte{rgb11wallet.Protocol: raw}
	active, err := inspectClosedWithdrawal(&channel.ChannelInDB)
	if err != nil || active.adapter == nil || len(active.history) != 0 {
		t.Fatal("an actual private commitment entered the ordinary path")
	}
}
