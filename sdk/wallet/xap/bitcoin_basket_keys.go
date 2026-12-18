//go:build xap_m_account_research || (xap_plan_chain && xap_account_regtest)

package xap

import (
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// BTCMInvoice authenticates the recipient's regtest viewing key without
// giving the sender authority to debit the recipient's account.
type BTCMInvoice struct {
	Address   string
	View      [32]byte
	Signature []byte
}

func btcMKeys(w *HostWallet, xctx envelope.Context) (*PersonalKeys, error) {
	if w == nil || checkBTCAccountNetwork(&chaincfg.RegressionNetParams, xctx) != nil {
		return nil, indexapi.ErrRequest
	}
	source, ok := w.backend.(common.XAPKeySource)
	if !ok {
		return nil, indexapi.ErrUnsupported
	}
	return DerivePersonalKeys(source, w.id.SubAccountId, xctx.Universe)
}
func (w *HostWallet) BTCMInvoice(xctx envelope.Context) (BTCMInvoice, error) {
	var z BTCMInvoice
	k, err := btcMKeys(w, xctx)
	if err != nil {
		return z, err
	}
	defer k.Clear()
	cap, err := k.Recipient()
	if err != nil {
		return z, err
	}
	script, err := btcWalletScript(w, &chaincfg.RegressionNetParams)
	if err != nil {
		return z, err
	}
	sig, err := w.SignHostMessage(accountbtc.ViewMessage(xctx, script, cap.ViewPublicKey))
	if err != nil {
		return z, err
	}
	auth := append(w.PublicKey(), sig...)
	if err := accountbtc.CheckInvoice(xctx, script, cap.ViewPublicKey, auth); err != nil {
		return z, err
	}
	return BTCMInvoice{w.Address(), cap.ViewPublicKey, auth}, nil
}
