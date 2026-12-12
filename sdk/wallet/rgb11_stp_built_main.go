package wallet

import (
	"crypto/sha256"
	"fmt"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// RGB caches only output facts for this exact locally constructed, unsigned
// candidate. Arbitrary peer bytes, old journals and recovery still validate
// separately; nothing here overrides Bitcoin or SatoshiNet signature checks.
type rgbSTPBuiltMain struct {
	id      string
	context rgb11wallet.ChannelContext
	outputs []*TxOutput
	allocs  map[string][]rgb11wallet.ValidatedAllocation
}

func (protocol rgb11STPProtocol) publishedPayRoot() *rgbSTPIndexRoot {
	if protocol.view == nil || protocol.view.facts == nil {
		return nil
	}
	return protocol.view.facts.payIndex
}

func (protocol rgb11STPProtocol) rememberBuiltRGBMain(pkg *rgb11wallet.ChannelPackage,
	tx *wire.MsgTx, raw []byte) error {
	root := protocol.publishedPayRoot()
	if root == nil || len(pkg.Steps) == 0 || len(root.sources) == 0 || len(pkg.Funding) != len(root.sources) {
		return fmt.Errorf("missing locally constructed RGB main context")
	}
	for i, source := range pkg.Funding {
		if !sameSTPRGB11Funding(source, root.sources[i]) {
			return fmt.Errorf("RGB commitment changed its published local roots")
		}
	}
	step := pkg.Steps[len(pkg.Steps)-1]
	if len(pkg.Steps) == 1 {
		if step.Context.Operation != string(STPOpCommit) &&
			!(protocol.view.facts.coopClose && step.Context.Operation == string(STPOpCoopClose)) {
			return fmt.Errorf("RGB local construction is not a main commitment")
		}
	} else {
		parent := *pkg
		parent.Steps = pkg.Steps[:len(pkg.Steps)-1]
		encoded, err := rgb11wallet.EncodeChannelPackage(&parent)
		if err != nil {
			return err
		}
		if _, ok := protocol.lookupRGBTxFacts(encoded); !ok {
			return fmt.Errorf("RGB local recovery changed its constructed parent")
		}
	}
	outputs := make([]*TxOutput, len(tx.TxOut))
	for i := range outputs {
		outputs[i] = indexer.GenerateTxOutput(tx, i)
	}
	name := root.sources[0].AssetName
	for _, allocation := range step.Assignments {
		if uint64(allocation.OutputIndex) >= uint64(len(outputs)) || allocation.Amount.Validate() != nil || allocation.Amount.Sign() <= 0 {
			return fmt.Errorf("invalid locally constructed RGB allocation")
		}
		if err := outputs[allocation.OutputIndex].Assets.Add(&indexer.AssetInfo{
			Name: name, Amount: *allocation.Amount.Clone(), BindingSat: 0}); err != nil {
			return err
		}
	}
	facts := protocol.view.facts
	if facts.builtRGBMain == nil {
		facts.builtRGBMain = make(map[[32]byte]rgbSTPBuiltMain)
	}
	allocs := make(map[string][]rgb11wallet.ValidatedAllocation)
	for _, allocation := range step.BuiltChannelAllocations() {
		allocs[allocation.OutPoint] = append(allocs[allocation.OutPoint], allocation)
	}
	if len(allocs) != len(step.Assignments) {
		return fmt.Errorf("RGB local construction did not retain exact generated Opouts")
	}
	facts.builtRGBMain[sha256.Sum256(raw)] = rgbSTPBuiltMain{tx.TxID(), step.Context, outputs, allocs}
	if ENABLE_TESTING {
		if len(pkg.Steps) == 1 && step.Context.Operation == string(STPOpCoopClose) {
			Log.Infof("RGB11 cooperative close uses published local allocation facts")
		} else if len(pkg.Steps) == 1 {
			Log.Infof("RGB11 ordinary main uses published local allocation facts")
		} else {
			Log.Infof("RGB11 ordinary recovery child uses locally constructed parent Opouts")
		}
	}
	return nil
}

func (protocol rgb11STPProtocol) readBuiltRGBMain(c *Channel, tx *wire.MsgTx, raw []byte) ([]*TxOutput, bool, error) {
	if root := protocol.publishedPayRoot(); root == nil || tx == nil {
		return nil, false, nil
	}
	built, ok := protocol.lookupRGBTxFacts(raw)
	if !ok {
		return nil, false, nil
	}
	if err := protocol.view.complete(); err != nil {
		return nil, true, err
	}
	if tx.TxID() != built.id || (c != nil && (c.ChannelId != built.context.ChannelID ||
		c.AssetEntropy != built.context.Entropy || uint64(c.CommitHeight)+1 < built.context.Height)) {
		return nil, true, fmt.Errorf("RGB locally constructed commitment changed identity")
	}
	outputs := make([]*TxOutput, len(built.outputs))
	for i, output := range built.outputs {
		outputs[i] = output.Clone()
	}
	return outputs, true, nil
}

func (protocol rgb11STPProtocol) lookupRGBTxFacts(raw []byte) (rgbSTPBuiltMain, bool) {
	root := protocol.publishedPayRoot()
	if root == nil {
		return rgbSTPBuiltMain{}, false
	}
	digest := sha256.Sum256(raw)
	if facts, ok := protocol.view.facts.builtRGBMain[digest]; ok {
		return facts, true
	}
	facts, ok := root.prior[digest]
	return facts, ok
}
