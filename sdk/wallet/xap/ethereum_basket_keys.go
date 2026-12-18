//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"github.com/ethereum/go-ethereum/common"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/encryption"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

type ETHMInvoice struct {
	Address   [20]byte
	View      [32]byte
	Signature []byte
}

type ethMintSigner interface {
	SignETHMintGrant(accounteth.MintGrant, int) ([]byte, error)
}

type ethInvoiceSigner interface {
	SignETHMInvoice(envelope.Context, [32]byte, [20]byte, [32]byte) ([]byte, error)
}

func (w *HostWallet) ETHMInvoice(x envelope.Context, instance, genesis string) (ETHMInvoice, error) {
	var z ETHMInvoice
	addr, err := w.EthereumAddress()
	if err != nil {
		return z, err
	}
	signer, ok := w.backend.(ethInvoiceSigner)
	if !ok || x.Chain != accounteth.Chain {
		return z, indexapi.ErrUnsupported
	}
	domain, err := accounteth.HistoryDomain(instance, genesis)
	if err != nil {
		return z, indexapi.ErrInstance
	}
	k, err := btcMKeys(w, envelope.Context{Universe: x.Universe, Chain: uint32(envelope.Regtest)})
	if err != nil {
		return z, err
	}
	defer k.Clear()
	id := common.HexToAddress(addr)
	view, err := encryption.PublicKey(encryption.EdwardsPoseidon2V0, k.ViewSecret)
	if err != nil {
		return z, err
	}
	auth, err := signer.SignETHMInvoice(x, domain, id, view)
	if err != nil {
		return z, err
	}
	if err := accounteth.CheckInvoice(x, domain, id, view, auth); err != nil {
		return z, err
	}
	return ETHMInvoice{Address: id, View: view, Signature: auth}, nil
}
