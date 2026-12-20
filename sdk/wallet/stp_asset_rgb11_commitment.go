package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"sort"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/rgb11/anchors"
	coreconsignment "github.com/sat20-labs/rgb11/consignment"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/utils"
)

type stpRGB11CommitPlan struct {
	Sources     []rgb11wallet.ChannelFunding
	DBC         *wire.TxOut
	Assignments []*CommitAssetOutput
	Context     rgb11wallet.ChannelContext
	Proof       []byte
	Tx          []byte
}

func stpRGB11ActiveFunding(channel *Channel) []*AssetToOutput {
	var result []*AssetToOutput
	for _, group := range channel.GetFundingOutputWithProtocol(rgb11wallet.Protocol) {
		if len(group.Outputs) != 0 {
			result = append(result, group)
		}
	}
	return result
}

func (rgb11STPProtocol) PrepareLayout(_ *Manager, req STPAssetCommitmentRequest) error {
	if req.Channel == nil || req.Tx == nil || req.Weight == nil {
		return fmt.Errorf("missing RGB11 commitment layout")
	}
	if len(stpRGB11ActiveFunding(req.Channel)) == 0 {
		return nil
	}
	output, err := rgb11wallet.ReserveChannelDBC(req.Tx, 0)
	if err != nil {
		return err
	}
	req.Weight.AddTxOutput(output)
	return nil
}

func (protocol rgb11STPProtocol) BuildCommitment(_ *Manager, req STPAssetCommitmentRequest) (*STPAssetPlan, error) {
	plan := &STPAssetPlan{Tx: req.Tx}
	if req.Channel == nil || req.Tx == nil || req.Weight == nil {
		return nil, fmt.Errorf("missing RGB11 commitment context")
	}
	funding := stpRGB11ActiveFunding(req.Channel)
	var inventory *rgb11wallet.ChannelInventory
	if root := protocol.publishedPayRoot(); root != nil {
		inventory = &rgb11wallet.ChannelInventory{Sources: root.sources}
	} else {
		var err error
		inventory, err = stpRGB11Inventory(req.Channel)
		if err != nil {
			return nil, err
		}
	}
	if len(funding) == 0 {
		if len(inventory.Sources) != 0 {
			return nil, fmt.Errorf("RGB11 proof inventory has no matching channel funding")
		}
		for _, balances := range []map[AssetName]*Decimal{req.LocalBalance, req.RemoteBalance} {
			for name, amount := range balances {
				if name.Protocol == rgb11wallet.Protocol && amount.Sign() != 0 {
					return nil, fmt.Errorf("RGB11 channel balance has no RGB11 funding")
				}
			}
		}
		return plan, nil
	}
	if len(funding) != 1 {
		return nil, fmt.Errorf("multiple RGB11 contracts require a multi-contract DBC")
	}
	if len(req.Tx.TxOut) == 0 || req.Tx.TxOut[0].Value != 0 || !bytes.Equal(req.Tx.TxOut[0].PkScript, anchors.OpretScript([32]byte{})) {
		return nil, fmt.Errorf("RGB11 commitment is missing its reserved DBC")
	}
	state := &stpRGB11CommitPlan{DBC: req.Tx.TxOut[0], Sources: append([]rgb11wallet.ChannelFunding(nil), inventory.Sources...)}
	byPoint := make(map[string]rgb11wallet.ChannelFunding)
	for _, source := range inventory.Sources {
		byPoint[source.OutPoint] = source
	}
	asset := funding[0].AssetName
	if asset == nil {
		return nil, fmt.Errorf("missing RGB11 funding asset identity")
	}
	if len(inventory.Sources) == 0 {
		return nil, fmt.Errorf("RGB11 funding has no RGB11 quantity metadata")
	}
	precision := inventory.Sources[0].Amount.Precision
	total := indexer.NewDecimal(0, precision)
	for _, input := range funding[0].Outputs {
		if input == nil {
			return nil, fmt.Errorf("nil RGB11 channel source")
		}
		source, exists := byPoint[input.OutPointStr]
		if !exists {
			return nil, fmt.Errorf("RGB11 channel funding has no source proof")
		}
		name, err := stpRGB11FundingName(source)
		if err != nil {
			return nil, err
		}
		inputAmount := input.GetAsset(&asset.AssetName)
		if name != asset.AssetName || source.Amount.Precision != precision ||
			inputAmount.Validate() != nil || inputAmount.Precision != precision ||
			source.Amount.Cmp(inputAmount) != 0 || source.Value != input.Value() ||
			!bytes.Equal(source.PkScript, input.OutValue.PkScript) || !bytes.Equal(source.PkScript, req.Channel.GetChannelPkScript()) {
			return nil, fmt.Errorf("RGB11 channel funding differs from its proof inventory")
		}
		delete(byPoint, input.OutPointStr)
		req.Tx.AddTxIn(input.TxIn())
		req.Weight.AddWitnessInput(utils.MultiSigWitnessSize)
		plan.InitiatorPlainSats += input.Value()
		total = total.Add(&source.Amount)
	}
	if len(byPoint) != 0 || len(state.Sources) == 0 {
		return nil, fmt.Errorf("RGB11 inventory contains unaccounted sources")
	}
	assigned := indexer.NewDecimal(0, precision)
	for i, side := range []struct {
		balance map[AssetName]*Decimal
		script  []byte
	}{
		{req.LocalBalance, req.LocalScript}, {req.RemoteBalance, req.RemoteScript},
	} {
		amount := side.balance[*asset]
		if amount == nil || amount.Sign() == 0 {
			continue
		}
		if amount.Validate() != nil || amount.Precision != precision || amount.Sign() < 0 || len(side.script) == 0 {
			return nil, fmt.Errorf("invalid RGB11 commitment balance")
		}
		output := wire.NewTxOut(330, append([]byte(nil), side.script...))
		assignment := &CommitAssetOutput{Index: len(req.Tx.TxOut), TxOut: output, AssetName: *asset, Amt: amount.Clone()}
		req.Tx.AddTxOut(output)
		req.Weight.AddTxOutput(output)
		state.Assignments = append(state.Assignments, assignment)
		if i == 0 {
			plan.LocalOutputs = append(plan.LocalOutputs, assignment)
		} else {
			plan.RemoteOutputs = append(plan.RemoteOutputs, assignment)
		}
		assigned = assigned.Add(amount)
		plan.InitiatorPlainSats -= output.Value
	}
	if assigned.Cmp(total) != 0 {
		return nil, fmt.Errorf("RGB11 commitment balances do not conserve channel quantity")
	}
	branch := "client"
	if req.ServerCommit {
		branch = "server"
	}
	state.Context = rgb11wallet.ChannelContext{ChannelID: req.Channel.ChannelId, Operation: string(req.Operation),
		Height: uint64(req.Channel.CommitHeight) + 1, Branch: branch, Entropy: req.Channel.AssetEntropy, BitcoinNetwork: GetChainParam().Name}
	plan.ProtocolData = state
	return plan, nil
}

func (protocol rgb11STPProtocol) CompleteRecovery(p *Manager, req STPAssetCommitmentRequest, plan *STPAssetPlan) error {
	state, ok := plan.ProtocolData.(*stpRGB11CommitPlan)
	if !ok {
		return nil
	}
	evidence, err := protocol.evidence(p)
	if err != nil {
		return err
	}
	dbc, err := stpOutputIndex(req.Tx, state.DBC)
	if err != nil {
		return err
	}
	var assignments []rgb11wallet.ChannelAssignment
	for _, allocation := range state.Assignments {
		index, err := stpOutputIndex(req.Tx, allocation.TxOut)
		if err != nil {
			return err
		}
		allocation.Index = index
		assignments = append(assignments, rgb11wallet.ChannelAssignment{OutputIndex: uint32(index), Amount: *allocation.Amt.Clone()})
	}
	step, err := protocol.buildCandidate(context.Background(), state.Sources, req.Tx, uint32(dbc), assignments, state.Context, evidence)
	if err != nil {
		return fmt.Errorf("build RGB11 commitment: %w", err)
	}
	pkg := &rgb11wallet.ChannelPackage{Version: 1, Funding: state.Sources, Steps: []rgb11wallet.ChannelStep{*step}}
	raw, err := protocol.validateConstructedPackage(pkg, req.Tx, evidence, protocol.publishedPayRoot() != nil)
	if err != nil {
		return err
	}
	state.Proof, state.Tx = raw, append([]byte(nil), step.Tx...)
	plan.AssetProofs = map[string][]byte{rgb11wallet.Protocol: raw}
	// The prepass reserved this output before the normal layout snapshot.
	plan.Layout = append(plan.Layout, STPAssetOutputConstraint{Output: state.DBC, Value: 0,
		PkScript: append([]byte(nil), state.DBC.PkScript...), Index: dbc, FixedIndex: true})
	return nil
}

func (rgb11STPProtocol) Verify(req STPAssetVerification) error {
	if err := verifySTPAssetLayout(req); err != nil {
		return err
	}
	state, ok := req.Plan.ProtocolData.(*stpRGB11CommitPlan)
	if !ok {
		return nil
	}
	var raw bytes.Buffer
	if err := req.Tx.SerializeNoWitness(&raw); err != nil {
		return err
	}
	if !bytes.Equal(raw.Bytes(), state.Tx) || len(state.Proof) == 0 || !bytes.Equal(state.Proof, req.Plan.AssetProofs[rgb11wallet.Protocol]) {
		return fmt.Errorf("RGB11 commitment changed after RGB11 validation")
	}
	return nil
}

func (protocol rgb11STPProtocol) BindSplice(p *Manager, req STPAssetSpliceRequest) error {
	resv := req.Reservation
	if resv == nil || resv.Channel == nil || req.Tx == nil || len(req.Tx.TxOut) == 0 || resv.AssetName == nil ||
		resv.SplicingAmt == nil || resv.SplicingAmt.Sign() <= 0 {
		return fmt.Errorf("incomplete RGB11 splice context")
	}
	if req.Operation != STPOpSpliceIn && req.Operation != STPOpSpliceOut {
		return fmt.Errorf("invalid RGB11 splice operation")
	}
	evidence, err := protocol.evidence(p)
	if err != nil {
		return err
	}
	inventory, err := stpRGB11Inventory(resv.Channel, protocol.view)
	if err != nil {
		return err
	}
	used := make(map[string]bool)
	for _, input := range req.Tx.TxIn {
		used[input.PreviousOutPoint.String()] = true
	}
	var sources, remaining []rgb11wallet.ChannelFunding
	for _, source := range inventory.Sources {
		if used[source.OutPoint] {
			sources = append(sources, source)
		} else {
			remaining = append(remaining, source)
		}
	}
	if len(sources) == 0 {
		return fmt.Errorf("RGB11 splice has no authenticated source")
	}
	main := req.Tx.TxOut[0]
	var change *wire.TxOut
	var changeAmount *Decimal
	if resv.SplicingChangeOutput != nil {
		changeAmount = resv.SplicingChangeOutput.GetAsset(&resv.AssetName.AssetName)
		if changeAmount.Sign() > 0 {
			if len(req.Tx.TxOut) < 2 {
				return fmt.Errorf("RGB11 splice has no RGB11 change carrier")
			}
			change = req.Tx.TxOut[1]
		}
	}
	dbcIndex := 0
	if req.Operation == STPOpSpliceIn {
		dbcIndex = 1
	}
	if _, err := rgb11wallet.ReserveChannelDBC(req.Tx, dbcIndex); err != nil {
		return err
	}
	mainIndex, err := stpOutputIndex(req.Tx, main)
	if err != nil {
		return err
	}
	assignments := []rgb11wallet.ChannelAssignment{{OutputIndex: uint32(mainIndex), Amount: *resv.SplicingAmt.Clone()}}
	changeIndex := -1
	if change != nil {
		changeIndex, err = stpOutputIndex(req.Tx, change)
		if err != nil {
			return err
		}
		assignments = append(assignments, rgb11wallet.ChannelAssignment{OutputIndex: uint32(changeIndex), Amount: *changeAmount.Clone()})
	}
	channelContext := rgb11wallet.ChannelContext{ChannelID: resv.Channel.ChannelId, Operation: string(req.Operation),
		Height: uint64(resv.Channel.CommitHeight) + 1, Branch: "funding", Entropy: resv.Channel.AssetEntropy, BitcoinNetwork: GetChainParam().Name}
	step, err := protocol.buildCandidate(context.Background(), sources, req.Tx, uint32(dbcIndex), assignments, channelContext, evidence)
	if err != nil {
		return err
	}
	pkg := &rgb11wallet.ChannelPackage{Version: 1, Funding: sources, Steps: []rgb11wallet.ChannelStep{*step}}
	raw, err := protocol.validateConstructedPackage(pkg, req.Tx, evidence)
	if err != nil {
		return err
	}
	if req.Operation == STPOpSpliceIn {
		if !bytes.Equal(main.PkScript, resv.Channel.GetChannelPkScript()) {
			return fmt.Errorf("RGB11 splice funding changed channel script")
		}
		funding, err := rgb11wallet.ChannelFundingFromStep(*step, uint32(mainIndex), *resv.SplicingAmt)
		if err != nil {
			return err
		}
		remaining = append(remaining, funding)
		proof, err := funding.RGB11Proof()
		if err != nil {
			return err
		}
		contract, err := coreconsignment.Decode(funding.Consignment)
		if err != nil {
			return err
		}
		resv.AnchorAssetProof, err = protocol.view.namedFundingProof(p, resv.AssetName.AssetName, contract.ContractID, proof)
		if err != nil {
			return err
		}
	} else if change != nil {
		if !bytes.Equal(change.PkScript, resv.Channel.GetChannelPkScript()) {
			return fmt.Errorf("RGB11 splice change changed channel script")
		}
		funding, err := rgb11wallet.ChannelFundingFromStep(*step, uint32(changeIndex), *changeAmount)
		if err != nil {
			return err
		}
		remaining = append(remaining, funding)
	}
	updated, err := rgb11wallet.EncodeChannelInventoryWithLast(remaining, raw)
	if err != nil {
		return err
	}
	if resv.AssetProofs == nil {
		resv.AssetProofs = make(map[string][]byte)
	}
	resv.AssetProofs[rgb11wallet.Protocol] = raw
	if resv.Channel.AssetFunding == nil {
		resv.Channel.AssetFunding = make(map[string][]byte)
	}
	resv.Channel.AssetFunding[rgb11wallet.Protocol] = updated
	resv.AssetFunding = cloneSTPAssetProofs(resv.Channel.AssetFunding)
	resv.AssetEntropy = resv.Channel.AssetEntropy
	return nil
}

func (protocol rgb11STPProtocol) VerifyChannelProof(p *Manager, channel *Channel, tx *wire.MsgTx, raw []byte, _ STPAssetOperation) ([]*TxOutput, error) {
	return protocol.verifyChannelProof(p, channel, tx, raw, nil)
}

func (protocol rgb11STPProtocol) verifyChannelProof(p *Manager, channel *Channel, tx *wire.MsgTx, raw []byte,
	evidence rgb11wallet.BitcoinEvidenceProvider, details ...*[]rgb11wallet.ValidatedAllocation) ([]*TxOutput, error) {
	if view, ok, err := protocol.readBuiltRGBMain(channel, tx, raw); ok || err != nil {
		return view, err
	}
	if protocol.publishedPayRoot() != nil {
		return nil, fmt.Errorf("%w: RGB proof has not been published by the local index", errSTPRGBEvidenceMissing)
	}
	pkg, err := rgb11wallet.DecodeChannelPackage(raw)
	if err != nil {
		return nil, err
	}
	if evidence == nil {
		evidence, err = protocol.evidence(p)
		if err != nil {
			return nil, err
		}
	}
	if channel != nil {
		if err := verifySTPRGB11PackageContext(channel, pkg); err != nil {
			return nil, err
		}
		inventory, err := stpRGB11Inventory(channel)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(raw, inventory.LastPackage) {
			left, err := rgb11wallet.EncodeChannelInventory(pkg.Funding)
			if err != nil {
				return nil, err
			}
			right, err := rgb11wallet.EncodeChannelInventory(inventory.Sources)
			if err != nil || !bytes.Equal(left, right) {
				return nil, fmt.Errorf("RGB11 proof is not rooted in channel funding")
			}
		}
	}
	knownSources := make(map[string]indexer.AssetName, len(pkg.Funding))
	for _, source := range pkg.Funding {
		knownSources[source.OutPoint] = source.AssetName
	}
	if err := verifySTPRGB11KnownCoassets(p, knownSources); err != nil {
		if err != ErrRGB11AssetPreservation || protocol.prepared == nil {
			return nil, err
		}
		observed, err := protocol.confirmedFundingInputs(p, evidence, tx, raw, pkg)
		if err != nil {
			return nil, err
		}
		if err := checkRGB11Coassets(p, knownSources, observed); err != nil {
			return nil, err
		}
	}
	facts := protocol.spliceCandidateFacts(pkg)
	if facts != nil && channel != nil && tx != nil && facts.manager == p && evidence == protocol.view && len(details) == 0 {
		built, ok := facts.builtRGBMain[sha256.Sum256(raw)]
		if ok && built.context == pkg.Steps[0].Context && built.id == tx.TxID() &&
			bytes.Equal(protocol.view.prepared[built.id], pkg.Steps[0].Tx) {
			if err := protocol.view.complete(); err != nil {
				return nil, err
			}
			return built.cloneOutputs(), nil
		}
	} else {
		facts = nil
	}
	report, err := protocol.checkSpliceCandidate(pkg, tx, raw, evidence, false)
	if err != nil {
		return nil, err
	}
	if err := completeSTPAssetView(protocol.view); err != nil {
		return nil, err
	}
	outputs, err := rgbProofOutputs(tx, report.TerminalAllocations)
	if err != nil {
		return nil, err
	}
	// A new Core request validates its locally bound funding journal once
	// before reusing it. Never carry the previous request's result forward.
	if facts != nil && facts.peerSpliceAdmitted && facts.reservation != nil &&
		pkg.Steps[0].Context.Operation == string(STPOpSpliceIn) &&
		bytes.Equal(raw, facts.reservation.AssetProofs[rgb11wallet.Protocol]) {
		facts.rememberSpliceOutputs(pkg, tx, raw, outputs)
	}
	if len(details) != 0 && details[0] != nil {
		*details[0] = report.TerminalAllocations
	}
	return outputs, nil
}

func rgbProofOutputs(tx *wire.MsgTx, allocations []rgb11wallet.ValidatedAllocation) ([]*TxOutput, error) {
	outputs := make([]*TxOutput, len(tx.TxOut))
	for i := range outputs {
		outputs[i] = indexer.GenerateTxOutput(tx, i)
	}
	for _, allocation := range allocations {
		point, err := wire.NewOutPointFromString(allocation.OutPoint)
		if err != nil || point.Hash.String() != tx.TxID() || uint64(point.Index) >= uint64(len(outputs)) {
			return nil, rgb11wallet.ErrValidationReceipt
		}
		if err := outputs[point.Index].Assets.Add(&indexer.AssetInfo{Name: allocation.AssetName, Amount: *allocation.Amount.Clone(), BindingSat: 0}); err != nil {
			return nil, err
		}
	}
	return outputs, nil
}

func verifySTPRGB11PackageContext(channel *Channel, pkg *rgb11wallet.ChannelPackage) error {
	if channel == nil || pkg == nil || channel.AssetEntropy == ([32]byte{}) {
		return fmt.Errorf("missing RGB11 channel context")
	}
	for _, step := range pkg.Steps {
		if step.Context.ChannelID != channel.ChannelId || step.Context.Entropy != channel.AssetEntropy || step.Context.BitcoinNetwork != GetChainParam().Name ||
			step.Context.Height > uint64(channel.CommitHeight)+1 {
			return fmt.Errorf("RGB11 proof has foreign channel construction context")
		}
	}
	return nil
}

func (protocol rgb11STPProtocol) VerifyChannelJournalContext(p *Manager, channel *Channel) error {
	inventory, err := rgbJournalInventory(channel, protocol.publishedPayRoot())
	if err != nil {
		return err
	}
	if channel.AssetEntropy == ([32]byte{}) {
		return fmt.Errorf("missing RGB11 channel entropy")
	}
	// An empty current inventory does not erase the final RGB11 exit. It
	// is valid only after every active carrier and both balances are empty;
	// LastPackage below still proves the complete final transition.
	if len(inventory.Sources) == 0 {
		if len(stpRGB11ActiveFunding(channel)) != 0 {
			return fmt.Errorf("RGB11 journal lost its active funding inventory")
		}
		for _, balances := range []map[AssetName]*Decimal{channel.GetCommitLocalBalance(), channel.GetCommitRemoteBalance()} {
			for name, amount := range balances {
				if name.Protocol == rgb11wallet.Protocol && amount.Sign() != 0 {
					return fmt.Errorf("RGB11 journal lost a nonzero channel balance")
				}
			}
		}
	}
	if len(inventory.LastPackage) == 0 {
		if len(inventory.Sources) == 0 {
			return fmt.Errorf("RGB11 channel has no funding or lifecycle proof")
		}
		return nil
	}
	pkg, err := rgb11wallet.DecodeChannelPackage(inventory.LastPackage)
	if err != nil {
		return err
	}
	last := pkg.Steps[len(pkg.Steps)-1]
	tx := new(wire.MsgTx)
	if err := tx.Deserialize(bytes.NewReader(last.Tx)); err != nil {
		return err
	}
	_, err = protocol.VerifyChannelProof(p, channel, tx, inventory.LastPackage, STPOpCommit)
	if err != nil {
		return err
	}
	if last.Context.Operation == string(STPOpCommit) {
		// An expansion can retain the current unbroadcast server sidecar as
		// its lifecycle journal. Its inputs remain the active funding; its
		// candidate outputs are not balances or spendable channel sources.
		return protocol.validateSTPRGBCommitmentJournal(channel, inventory, pkg, tx, inventory.LastPackage)
	}
	// Every current source produced by that step must retain its exact public
	// history. The final exit has none, but its last complete step stays here.
	byPoint := make(map[string]rgb11wallet.ChannelFunding)
	for _, source := range inventory.Sources {
		byPoint[source.OutPoint] = source
	}
	for _, assignment := range last.Assignments {
		if !bytes.Equal(tx.TxOut[assignment.OutputIndex].PkScript, channel.GetChannelPkScript()) {
			continue
		}
		funding, err := rgb11wallet.ChannelFundingFromStep(last, assignment.OutputIndex, assignment.Amount)
		if err != nil {
			return err
		}
		stored, exists := byPoint[funding.OutPoint]
		if !exists || !sameSTPRGB11Funding(stored, funding) {
			return fmt.Errorf("RGB11 journal lost its channel allocation")
		}
	}
	return nil
}

func sortedSTPRGB11Indexes(indexes []int) ([]int, error) {
	result := append([]int(nil), indexes...)
	sort.Ints(result)
	for i, index := range result {
		if index < 0 || (i != 0 && index == result[i-1]) {
			return nil, fmt.Errorf("invalid or duplicate RGB11 recovery output")
		}
	}
	return result, nil
}

// initialSTPRGBChannelJournal retains a newly validated server commitment when
// expansion adopts an already confirmed private carrier without a new L1
// splice. Both peers select the same server branch. A real funding/splice
// journal remains immutable; only a journal that exactly names the current
// server sidecar advances with its replacement, preserving local Prepared
// provenance instead of retaining an obsolete unbroadcast commitment forever.
// The caller publishes this result only after all protocol/layout checks pass.
func rgbJournalInventory(channel *Channel, root *rgbSTPIndexRoot) (*rgb11wallet.ChannelInventory, error) {
	if root != nil && channel != nil && root.inventory == rgbLiveInventoryDigest(channel) {
		return &rgb11wallet.ChannelInventory{Version: 1, Sources: root.sources, LastPackage: root.lastPackage}, nil
	}
	return stpRGB11Inventory(channel)
}

func initialSTPRGBChannelJournal(channel *Channel, raw []byte, published ...*rgbSTPIndexRoot) ([]byte, error) {
	var root *rgbSTPIndexRoot
	if len(published) != 0 {
		root = published[0]
	}
	inventory, err := rgbJournalInventory(channel, root)
	if err != nil {
		return nil, err
	}
	if len(inventory.LastPackage) != 0 {
		previous, err := rgb11wallet.DecodeChannelPackage(inventory.LastPackage)
		if err != nil {
			return nil, err
		}
		last := previous.Steps[len(previous.Steps)-1]
		if last.Context.Branch != "server" || last.Context.Operation != string(STPOpCommit) {
			return nil, nil // Preserve the actual funding/splice lifecycle.
		}
		current, ordinal := channel.LocalCommitment, 1
		if channel.IsInitiator {
			current, ordinal = channel.RemoteCommitment, 2
		}
		if current == nil || sha256.Sum256(inventory.LastPackage) !=
			rgbLiveProofDigest(channel, ordinal, current.AssetProofs[rgb11wallet.Protocol]) {
			return nil, fmt.Errorf("RGB commitment journal differs from its current server sidecar")
		}
		if err := verifySTPRGB11PackageContext(channel, previous); err != nil {
			return nil, err
		}
	}
	pkg, err := rgb11wallet.DecodeChannelPackage(raw)
	if err != nil {
		return nil, err
	}
	if err := verifySTPRGB11PackageContext(channel, pkg); err != nil {
		return nil, err
	}
	last := pkg.Steps[len(pkg.Steps)-1]
	if last.Context.Branch != "server" || last.Context.Operation != string(STPOpCommit) ||
		last.Context.Height != uint64(channel.CommitHeight)+1 {
		return nil, fmt.Errorf("RGB expansion journal changed its fresh server commitment context")
	}
	roots, err := rgb11wallet.EncodeChannelInventory(pkg.Funding)
	if err != nil {
		return nil, err
	}
	current, err := rgb11wallet.EncodeChannelInventory(inventory.Sources)
	if err != nil || !bytes.Equal(roots, current) {
		return nil, fmt.Errorf("RGB expansion journal changed its authenticated current funding")
	}
	return rgb11wallet.EncodeChannelInventoryWithLast(inventory.Sources, raw)
}

// validateSTPRGBCommitmentJournal is only the context/identity half of journal
// verification. Its caller has already run VerifyChannelProof with complete
// evidence. It grants no Bitcoin funding, signature or revocation authority.
func (protocol rgb11STPProtocol) validateSTPRGBCommitmentJournal(channel *Channel, inventory *rgb11wallet.ChannelInventory,
	pkg *rgb11wallet.ChannelPackage, tx *wire.MsgTx, raw []byte) error {
	if channel == nil || inventory == nil || pkg == nil || len(pkg.Steps) != 1 || tx == nil {
		return fmt.Errorf("incomplete RGB commitment-backed journal")
	}
	var declared bytes.Buffer
	if tx.SerializeNoWitness(&declared) != nil || !bytes.Equal(declared.Bytes(), pkg.Steps[0].Tx) ||
		!bytes.Equal(raw, inventory.LastPackage) {
		return fmt.Errorf("RGB commitment journal changed its exact package transaction")
	}
	last := pkg.Steps[0]
	if last.Context.Operation != string(STPOpCommit) || last.Context.Branch != "server" ||
		last.Context.ChannelID != channel.ChannelId || last.Context.Entropy != channel.AssetEntropy {
		return fmt.Errorf("RGB commitment journal changed its current server context")
	}
	server := channel.LocalCommitment
	if channel.IsInitiator {
		server = channel.RemoteCommitment
	}
	if server == nil || !bytes.Equal(raw, server.AssetProofs[rgb11wallet.Protocol]) {
		return fmt.Errorf("RGB commitment journal is not its exact current server sidecar")
	}
	var current bytes.Buffer
	bound := server.CommitTx != nil && server.CommitTx.SerializeNoWitness(&current) == nil && bytes.Equal(current.Bytes(), last.Tx)
	if !bound {
		// The core has just published the independently built sidecar, while
		// SignNext/ReceiveNewCommitment has not yet assigned CommitTx. Only
		// that same operation's explicit locally constructed bytes can bind
		// this transient preparation phase. They do not authorize signing;
		// the existing signed durable journal barrier still follows.
		view := protocol.view
		if view == nil || view.context.ChannelID != last.Context.ChannelID ||
			view.context.BitcoinNetwork != last.Context.BitcoinNetwork || view.context.Height != last.Context.Height ||
			view.context.Entropy != last.Context.Entropy || !bytes.Equal(view.prepared[tx.TxID()], last.Tx) {
			return fmt.Errorf("RGB commitment journal changed its exact server transaction")
		}
	}
	roots, err := rgb11wallet.EncodeChannelInventory(pkg.Funding)
	if err != nil {
		return err
	}
	active, err := rgb11wallet.EncodeChannelInventory(inventory.Sources)
	if err != nil || !bytes.Equal(roots, active) {
		return fmt.Errorf("RGB commitment journal changed its active funding roots")
	}
	return completeSTPAssetView(protocol.view)
}
