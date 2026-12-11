// Package xap integrates XAP with the existing SAT20 wallet. Host signatures
// are NOT XAP Note authorizations. Account unlock/consent and wallet lifecycle
// remain the responsibility of the caller that supplies the SDK wallet.
package xap

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	spsbt "github.com/sat20-labs/satoshinet/btcutil/psbt"
)

// HostWallet pins an independent SDK subaccount view. It neither stores a
// second seed nor changes the caller's current selection. Do not reuse this
// object beyond the caller's unlocked/authorized account lifecycle.
type HostWallet struct {
	backend         common.BaseWallet
	id              common.WalletId
	address         string
	publicKey       []byte
	ethereumAddress string // independent optional BIP44/60 identity, pinned at construction
	ethereumError   error
}

func nilWallet(w common.BaseWallet) bool {
	if w == nil {
		return true
	}
	v := reflect.ValueOf(w)
	switch v.Kind() {
	case reflect.Ptr, reflect.Interface, reflect.Map, reflect.Func, reflect.Slice, reflect.Chan:
		return v.IsNil()
	default:
		return false
	}
}

func NewHostWallet(w common.Wallet, subAccount uint32) (*HostWallet, error) {
	if nilWallet(w) {
		return nil, errors.New("missing unlocked SAT20 wallet")
	}
	owned := w.Clone()
	if nilWallet(owned) {
		return nil, errors.New("SAT20 wallet could not create a subaccount view")
	}
	// The existing common.Wallet contract returns a distinct mutable view.
	if reflect.ValueOf(w).Kind() == reflect.Ptr && reflect.ValueOf(owned).Kind() == reflect.Ptr &&
		reflect.ValueOf(w).Pointer() == reflect.ValueOf(owned).Pointer() {
		return nil, errors.New("wallet Clone returned the original mutable view")
	}
	owned.SetSubAccount(subAccount)
	address, public := owned.GetAddress(), owned.GetPubKey()
	if address == "" || public == nil {
		return nil, errors.New("requested SAT20 subaccount is unavailable")
	}
	id := owned.GetWalletId()
	if id.SubAccountId != subAccount {
		return nil, errors.New("SDK subaccount selection differs")
	}
	wallet := &HostWallet{backend: owned, id: id, address: address, publicKey: bytes.Clone(public.SerializeCompressed())}
	// Missing ETH capability must not disable the existing BTC/SN wallet.
	wallet.ethereumAddress, wallet.ethereumError = pinEthereumIdentity(owned)
	return wallet, nil
}

func (w *HostWallet) ID() common.WalletId { return w.id }
func (w *HostWallet) Address() string     { return w.address }
func (w *HostWallet) PublicKey() []byte   { return bytes.Clone(w.publicKey) }

// SignHostMessage delegates the existing SDK's message convention unchanged.
// It does not derive XAP secrets, sign an Ethereum transaction, or authorize a
// Note spend. Passing a message does not grant permission to broadcast funds.
func (w *HostWallet) SignHostMessage(message []byte) ([]byte, error) {
	if w == nil || nilWallet(w.backend) {
		return nil, errors.New("uninitialized host wallet")
	}
	sig, err := w.backend.SignMessage(bytes.Clone(message))
	if err != nil {
		return nil, err
	}
	return bytes.Clone(sig), nil
}

// SignBitcoinPSBT signs a detached copy; errors never return a partly signed
// packet or mutate the caller. Transaction intent/fees must be reviewed before
// invoking this method. Finalization and host script validation are separate.
func (w *HostWallet) SignBitcoinPSBT(packet *psbt.Packet) (*psbt.Packet, error) {
	if w == nil || nilWallet(w.backend) {
		return nil, errors.New("uninitialized host wallet")
	}
	if packet == nil || packet.UnsignedTx == nil || len(packet.Inputs) == 0 ||
		len(packet.Inputs) != len(packet.UnsignedTx.TxIn) || len(packet.Outputs) != len(packet.UnsignedTx.TxOut) {
		return nil, errors.New("invalid Bitcoin PSBT shape")
	}
	for i, txin := range packet.UnsignedTx.TxIn {
		if txin == nil {
			return nil, fmt.Errorf("nil input %d", i)
		}
		in := packet.Inputs[i]
		if in.WitnessUtxo == nil && in.NonWitnessUtxo == nil {
			return nil, fmt.Errorf("missing UTXO for input %d", i)
		}
		if prev := in.NonWitnessUtxo; prev != nil {
			for _, x := range prev.TxIn {
				if x == nil {
					return nil, errors.New("nil previous transaction input")
				}
			}
			for _, x := range prev.TxOut {
				if x == nil {
					return nil, errors.New("nil previous transaction output")
				}
			}
			index := uint64(txin.PreviousOutPoint.Index)
			if index >= uint64(len(prev.TxOut)) || prev.TxHash() != txin.PreviousOutPoint.Hash {
				return nil, errors.New("previous transaction does not match outpoint")
			}
			if u := in.WitnessUtxo; u != nil && (u.Value != prev.TxOut[index].Value || !bytes.Equal(u.PkScript, prev.TxOut[index].PkScript)) {
				return nil, errors.New("conflicting UTXO descriptions")
			}
		}
	}
	for _, out := range packet.UnsignedTx.TxOut {
		if out == nil {
			return nil, errors.New("nil transaction output")
		}
	}
	var raw bytes.Buffer
	if err := packet.Serialize(&raw); err != nil {
		return nil, err
	}
	owned, err := psbt.NewFromRawBytes(bytes.NewReader(raw.Bytes()), false)
	if err != nil {
		return nil, err
	}
	if err := w.backend.SignPsbt(owned); err != nil {
		return nil, err
	}
	return owned, nil
}

// SignSatoshiNetPSBT uses the SDK's native SatoshiNet serializer and signer,
// including TxAssets in the signed transaction. Bitcoin encoding is not used.
func (w *HostWallet) SignSatoshiNetPSBT(packet *spsbt.Packet) (*spsbt.Packet, error) {
	if w == nil || nilWallet(w.backend) {
		return nil, errors.New("uninitialized host wallet")
	}
	if packet == nil || packet.UnsignedTx == nil || len(packet.Inputs) == 0 ||
		len(packet.Inputs) != len(packet.UnsignedTx.TxIn) || len(packet.Outputs) != len(packet.UnsignedTx.TxOut) {
		return nil, errors.New("invalid SatoshiNet PSBT shape")
	}
	for i, txin := range packet.UnsignedTx.TxIn {
		if txin == nil {
			return nil, fmt.Errorf("nil input %d", i)
		}
		in := packet.Inputs[i]
		if in.WitnessUtxo == nil && in.NonWitnessUtxo == nil {
			return nil, fmt.Errorf("missing UTXO for input %d", i)
		}
		if prev := in.NonWitnessUtxo; prev != nil {
			for _, x := range prev.TxIn {
				if x == nil {
					return nil, errors.New("nil previous transaction input")
				}
			}
			for _, x := range prev.TxOut {
				if x == nil {
					return nil, errors.New("nil previous transaction output")
				}
			}
			index := uint64(txin.PreviousOutPoint.Index)
			if index >= uint64(len(prev.TxOut)) || prev.TxHash() != txin.PreviousOutPoint.Hash {
				return nil, errors.New("previous transaction does not match outpoint")
			}
			if u := in.WitnessUtxo; u != nil && !reflect.DeepEqual(u, prev.TxOut[index]) {
				return nil, errors.New("conflicting SatoshiNet UTXO descriptions")
			}
		}
	}
	for _, out := range packet.UnsignedTx.TxOut {
		if out == nil {
			return nil, errors.New("nil transaction output")
		}
	}
	var raw bytes.Buffer
	if err := packet.Serialize(&raw); err != nil {
		return nil, err
	}
	owned, err := spsbt.NewFromRawBytes(bytes.NewReader(raw.Bytes()), false)
	if err != nil {
		return nil, err
	}
	if err := w.backend.SignPsbt_SatsNet(owned); err != nil {
		return nil, err
	}
	return owned, nil
}
