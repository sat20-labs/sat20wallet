package wallet

import (
	"bytes"
	"fmt"

	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

func (rgb11STPProtocol) spliceAssetChangeScript(resv *SplicingReservation) ([]byte, error) {
	// Both sides obtain the funding owner's primary key from the already
	// authenticated channel configuration. No HD information goes on wire.
	script := resv.Channel.GetRemotePkScript()
	if resv.IsInitiator {
		script = resv.Channel.GetLocalPkScript()
	}
	if !txscript.IsPayToTaproot(script) {
		return nil, ErrRGB11AssetPreservation
	}
	return script, nil
}

func (p *rgb11Manager) rgb11StandardSpliceKey(proof *rgb11wallet.AllocationProof, output *TxOutput) (RGB11InputSigningKey, bool) {
	if proof == nil || output == nil {
		return RGB11InputSigningKey{}, false
	}
	binding := proof.CarrierBinding
	if binding == nil || binding.OutPoint != output.OutPointStr || proof.OutPoint != output.OutPointStr ||
		binding.CommitmentMethod == "tapret1st" || len(binding.TapretRoot) != 0 ||
		!txscript.IsPayToTaproot(output.OutValue.PkScript) ||
		!bytes.Equal(binding.ActualPkScript, output.OutValue.PkScript) ||
		!p.ownsRGB11Carrier(binding, nil) {
		return RGB11InputSigningKey{}, false
	}
	change, index := rgb11CarrierPath(binding.DerivationIndex)
	return RGB11InputSigningKey{Change: change, Index: index}, true
}

func rgb11SpliceFundingVINs(resv *SplicingReservation, tx *wire.MsgTx, prev txscript.PrevOutputFetcher) (map[int]rgb11wallet.ChannelFunding, error) {
	if tx == nil || prev == nil || len(resv.SplicingInputs) == 0 {
		return nil, ErrRGB11AssetPreservation
	}
	pkg, err := rgb11wallet.DecodeChannelPackage(resv.AssetProofs[rgb11wallet.Protocol])
	if err != nil || pkg == nil || len(pkg.Steps) != 1 {
		return nil, ErrRGB11AssetPreservation
	}
	step := pkg.Steps[0]
	bound, err := decodeRGB11BroadcastTx(step.Tx)
	if err != nil || step.Context.Operation != string(STPOpSpliceIn) ||
		step.Context.ChannelID != resv.ChannelId || !sameRGB11UnsignedTx(bound, tx) {
		return nil, ErrRGB11AssetPreservation
	}
	inputs := make(map[string]*TxOutput, len(resv.SplicingInputs))
	for _, input := range resv.SplicingInputs {
		if input == nil || inputs[input.OutPointStr] != nil {
			return nil, ErrRGB11AssetPreservation
		}
		inputs[input.OutPointStr] = input
	}
	sources := make(map[string]rgb11wallet.ChannelFunding, len(inputs))
	for _, source := range step.Sources {
		if input := inputs[source.OutPoint]; input != nil {
			if _, duplicate := sources[source.OutPoint]; duplicate || source.Value != input.Value() ||
				!bytes.Equal(source.PkScript, input.OutValue.PkScript) || !txscript.IsPayToTaproot(source.PkScript) {
				return nil, ErrRGB11AssetPreservation
			}
			sources[source.OutPoint] = source
		}
	}
	result := make(map[int]rgb11wallet.ChannelFunding, len(inputs))
	seenVINs := make(map[wire.OutPoint]bool, len(tx.TxIn))
	for index, input := range tx.TxIn {
		if input == nil || prev.FetchPrevOutput(input.PreviousOutPoint) == nil {
			return nil, ErrRGB11AssetPreservation
		}
		if seenVINs[input.PreviousOutPoint] {
			return nil, ErrRGB11AssetPreservation
		}
		seenVINs[input.PreviousOutPoint] = true
		if source, ok := sources[input.PreviousOutPoint.String()]; ok {
			vout := prev.FetchPrevOutput(input.PreviousOutPoint)
			if vout.Value != source.Value || !bytes.Equal(vout.PkScript, source.PkScript) {
				return nil, ErrRGB11AssetPreservation
			}
			result[index] = source
			delete(sources, source.OutPoint)
		}
	}
	if len(result) != len(inputs) || len(sources) != 0 {
		return nil, ErrRGB11AssetPreservation
	}
	return result, nil
}

func (rgb11STPProtocol) signSpliceInputs(p *Manager, resv *SplicingReservation, tx *wire.MsgTx,
	prev txscript.PrevOutputFetcher, sigs [][]byte) error {
	vins, err := rgb11SpliceFundingVINs(resv, tx, prev)
	if err != nil || len(sigs) != len(tx.TxIn) {
		return fmt.Errorf("bind local splice funding inputs: %w", errRGB11ProjectionEvidence(err))
	}
	scoped, err := p.stpRGB11Scope(resv.LocalWallet())
	if err != nil {
		return err
	}
	if err := scoped.requireRGB11CurrentL1Branch(); err != nil {
		return err
	}
	if err := scoped.checkRGB11Account(rgb11ManagedOperationNew); err != nil {
		return err
	}
	release := scoped.beginRGB11ReservationRead()
	defer release()
	proofs, blocked, err := scoped.localRGB11ProofView()
	if err != nil {
		return err
	}
	byPoint := make(map[string]*rgb11wallet.AllocationProof, len(vins))
	for _, proof := range proofs {
		if proof != nil {
			byPoint[rgb11SpliceProofKey(proof.OutPoint, proof.AssetName)] = proof
		}
	}
	keys := make(map[int]RGB11InputSigningKey, len(vins))
	locks, err := scoped.utxoLockerL1.lockedUtxoSnapshot(true)
	if err != nil {
		return err
	}
	for index, source := range vins {
		proof := byPoint[rgb11SpliceProofKey(source.OutPoint, source.AssetName)]
		output, err := scoped.projectionStore.LoadOutput(source.OutPoint)
		if err != nil {
			return err
		}
		key, ok := scoped.rgb11StandardSpliceKey(proof, output)
		if !ok || blocked[source.OutPoint] || !rgb11ProofIsAvailable(proof, nil) ||
			!rgb11CarrierLockAllowsSpend(locks[source.OutPoint]) ||
			output.Value() != source.Value || !bytes.Equal(output.OutValue.PkScript, source.PkScript) {
			return fmt.Errorf("local splice funding %s is no longer the verified RGB11 carrier", source.OutPoint)
		}
		keys[index] = key
	}
	pathWallet, ok := scoped.wallet.(rgb11PathWallet)
	if !ok {
		// Primary-only wallets may use the existing primary signer.
		for index, key := range keys {
			if key.Change != 0 || key.Index != scoped.wallet.GetSubAccount() || len(sigs[index]) != schnorr.SignatureSize {
				return ErrRGB11AssetPreservation
			}
		}
		return nil
	}
	packet, err := CreatePsbt(tx, prev, resv.Channel.RedeemScript)
	if err != nil {
		return err
	}
	if err := pathWallet.SignRGB11Psbt(packet, keys); err != nil {
		return err
	}
	for index := range keys {
		sig := packet.Inputs[index].TaprootKeySpendSig
		if len(sig) != schnorr.SignatureSize {
			return ErrRGB11AssetPreservation
		}
		sigs[index] = append([]byte(nil), sig...)
		tx.TxIn[index].Witness = wire.TxWitness{sigs[index]}
	}
	return nil
}

func rgb11SpliceProofKey(point string, asset indexer.AssetName) string {
	return point + "/" + asset.String()
}

func (rgb11STPProtocol) bindSplicePeerInputs(p *Manager, resv *SplicingReservation, peerSigs [][]byte) error {
	if p.rgbManager == nil {
		return ErrRGB11Inconsistent
	}
	if err := p.rgbManager.requireRGB11CurrentL1Branch(); err != nil {
		return err
	}
	tx, prev := resv.SplicingTx, resv.PreFetcherForSplicing
	vins, err := rgb11SpliceFundingVINs(resv, tx, prev)
	if err != nil || len(peerSigs) != len(tx.TxIn) {
		return fmt.Errorf("bind peer splice funding inputs: %w", errRGB11ProjectionEvidence(err))
	}
	// Server and client independently validated the wire funding inventory
	// when preparing the exact splice. A signature from another VIN/script,
	// or one that does not commit to the complete transaction, is insufficient.
	work := tx.Copy()
	sigHashes := txscript.NewTxSigHashes(work, prev)
	for index, source := range vins {
		if resv.IsInitiator {
			if len(peerSigs[index]) != 0 || len(work.TxIn[index].Witness) != 1 ||
				len(work.TxIn[index].Witness[0]) != schnorr.SignatureSize {
				return ErrRGB11AssetPreservation
			}
		} else {
			if len(peerSigs[index]) != schnorr.SignatureSize {
				return ErrRGB11AssetPreservation
			}
			work.TxIn[index].Witness = wire.TxWitness{append([]byte(nil), peerSigs[index]...)}
		}
		vm, err := txscript.NewEngine(source.PkScript, work, index, txscript.StandardVerifyFlags,
			nil, sigHashes, source.Value, prev)
		if err != nil {
			return err
		}
		if err := vm.Execute(); err != nil {
			return fmt.Errorf("verify splice funding input %s: %w", source.OutPoint, err)
		}
	}
	for index := range vins {
		tx.TxIn[index].Witness = work.TxIn[index].Witness
	}
	return nil
}
