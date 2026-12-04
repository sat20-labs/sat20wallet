package wallet

import (
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

// A proof-backed funding adapter can authorize exact non-primary input
// witnesses. The existing splice messages still carry one signature per VIN.
type stpSpliceInputSigner interface {
	spliceAssetChangeScript(*SplicingReservation) ([]byte, error)
	signSpliceInputs(*Manager, *SplicingReservation, *wire.MsgTx, txscript.PrevOutputFetcher, [][]byte) error
	bindSplicePeerInputs(*Manager, *SplicingReservation, [][]byte) error
}

func splicingInputSigner(resv *SplicingReservation) stpSpliceInputSigner {
	if resv == nil || resv.AssetName == nil {
		return nil
	}
	signer, _ := stpAssetProtocols.byName[resv.AssetName.Protocol].(stpSpliceInputSigner)
	return signer
}

// An adapter that builds from private local receipts can require the
// original peer's invoice before the first input signature is made.
type stpSpliceInvoiceGuard interface {
	needsOwnSpliceInvoice(*SplicingReservation) bool
	verifyOwnSpliceInputs(*Manager, *SplicingReservation, *wire.MsgTx) error
}

func localSpliceInvoiceGuard(resv *SplicingReservation) stpSpliceInvoiceGuard {
	if guard, ok := splicingInputSigner(resv).(stpSpliceInvoiceGuard); ok && guard.needsOwnSpliceInvoice(resv) {
		return guard
	}
	return nil
}

func (p *Manager) partiallySignSplicingInTx(resv *SplicingReservation, tx *wire.MsgTx, prev txscript.PrevOutputFetcher) ([][]byte, error) {
	sigs, err := PartialSignTxWithWallet(resv.LocalWallet(), tx, prev, resv.Channel.RedeemScript, false,
		resv.Channel.RemoteChanCfg.PaymentKey.SerializeCompressed())
	if err == nil && resv.IsInitiator {
		if signer := splicingInputSigner(resv); signer != nil {
			err = signer.signSpliceInputs(p, resv, tx, prev, sigs)
		}
	}
	return sigs, err
}

// SignAndVerifySplicingInTx applies the registered asset's exact funding
// witness policy before the ordinary full Bitcoin transaction verifier.
func (p *Manager) SignAndVerifySplicingInTx(resv *SplicingReservation, peerSigs [][]byte) ([][]byte, error) {
	if signer := splicingInputSigner(resv); signer != nil {
		if err := signer.bindSplicePeerInputs(p, resv, peerSigs); err != nil {
			return nil, err
		}
	}
	return SignAndVerifyTxWithChannel(resv.Channel, resv.SplicingTx, resv.PreFetcherForSplicing, peerSigs)
}
