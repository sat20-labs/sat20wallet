//go:build xapnative && xap_plan_chain && xap_account_regtest

package xap

import (
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/xaplib/txcore"
)

// Wallet construction policy only. A payment may have any number of
// transparent rows and one private mode across inputs, outputs and change.
// Never apply this filter to incoming history or protocol verification.
type paymentModes struct {
	c, m, f bool
}

func (p paymentModes) supported() bool {
	return !(p.c && p.m || p.c && p.f || p.m && p.f)
}

func (q BTCBasketRequest) supportedModes() bool {
	p := paymentModes{c: q.DebitC != nil, m: len(q.Points) > 0, f: len(q.FPoints) > 0}
	for _, out := range q.Outputs {
		p.c = p.c || out.ToC != nil || out.ToETHC != nil || out.ToNativeC != nil
		p.m = p.m || out.ToM != nil || out.ToETHM != nil || out.ToNativeM != nil
		p.f = p.f || out.ToF != nil || out.ToETHF != nil || out.ToNativeF != nil
	}
	return p.supported()
}

func (q ETHBasketRequest) supportedModes() bool {
	p := paymentModes{c: q.DebitC != nil || q.ToC != nil, m: len(q.Points) > 0 || q.ToM != nil, f: len(q.FPoints) > 0 || q.ToF != nil}
	for _, out := range q.Additional {
		p.c = p.c || out.ToC != nil
		p.m = p.m || out.ToM != nil
		p.f = p.f || out.ToF != nil
	}
	for _, out := range q.Exports {
		p.c = p.c || out.ToBTCC != nil || out.ToNativeC != nil
		p.m = p.m || out.ToBTCM != nil || out.ToNativeM != nil
		p.f = p.f || out.ToBTCF != nil || out.ToNativeF != nil
	}
	return p.supported()
}

// Both C and M can use the semi-private native representation. Use the
// authenticated prevout including first credits and named C returns.
func (p *paymentModes) nativeInput(row txscript.NativeXAPPrevout) bool {
	return p.recordInput(row) && p.supported()
}

func (p *paymentModes) recordInput(row txscript.NativeXAPPrevout) bool {
	switch {
	case row.Full != nil:
		p.f = true
	case row.Output == nil:
		return false
	case row.Output.SAssets.IsNativeC():
		p.c = true
	case row.Output.SAssets != nil:
		p.m = true
	}
	return true
}

func (t NativeMPayment) nativeTier() txcore.DisclosureTier {
	if t.ToT != "" {
		return txcore.TierTransparent
	}
	if t.PublicTicker {
		return txcore.TierAmountHidden
	}
	return txcore.TierAssetHidden
}

func (p *paymentModes) nativePayments(rows []NativeMPayment) {
	for _, row := range rows {
		switch row.nativeTier() {
		case txcore.TierAmountHidden:
			p.c = true
		case txcore.TierAssetHidden:
			p.m = true
		}
	}
}

func (x nativeExit) modes() paymentModes {
	switch {
	case x.toT:
		return paymentModes{}
	case x.full != nil:
		return paymentModes{f: true}
	case x.credit != nil || x.jointC:
		return paymentModes{c: true}
	default:
		return paymentModes{m: true}
	}
}
