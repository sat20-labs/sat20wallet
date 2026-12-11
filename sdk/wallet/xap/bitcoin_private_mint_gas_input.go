package xap

import (
	"bytes"
	"math/big"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

type btcPrivateMintGasSource struct {
	facts   BitcoinPublicDeployInputFacts
	funding BitcoinFeeInput // the selected producer's actual H:vout, not the Gas DEPLOY
}

// fullNativeInput joins a checked DEPLOY or mint Gas change and its native
// prevout for local unsigned preparation. Construct the source only from a
// successful accepted-change reader and that same producer's original bytes.
// DEPLOY change is ordinal 0, mint change is ordinal 1; the ordinal alone
// never authenticates a Gas predecessor.
// This cross-check is not a new source lookup, native signature check, or a
// way to turn arbitrary Compact data into a proof input.
func (s btcPrivateMintGasSource) fullNativeInput(expected indexapi.View, n CompactNetwork) (txcore.FullNativePublicInput, error) {
	var zero txcore.FullNativePublicInput
	const btc = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	if expected.Validate() != nil || expected.Scope != indexapi.Live || n.Policy == nil ||
		len(s.facts.Previous) != 1 || len(s.facts.HostFacts.Inputs) != 1 || len(s.funding.PreviousTransaction) == 0 {
		return zero, indexapi.ErrRequest
	}
	if len(s.funding.PreviousTransaction) > indexapi.MaxFeeTransactionBytes {
		return zero, indexapi.ErrTooLarge
	}
	v, host := s.facts.TermsView, s.facts.HostFacts
	head, ok := expected.Tip(btc)
	if !s.facts.Snapshot.Equal(expected) || !ok || head.Height < 0 || host.Head != head || v.Height != uint64(head.Height)+1 {
		return zero, indexapi.ErrChanged
	}
	gasRef := v.Policy.GasRef
	gasDeploy := v.NativeDeployments["gas"]
	gasH, err := indexapi.ParseTxID(gasDeploy.HostTxID)
	if err != nil || gasH == (envelope.TxID{}) || gasDeploy.HostChain != btc || host.Chain != btc ||
		host.Instance != expected.Instance || host.Genesis != chaincfg.RegressionNetParams.GenesisHash.String() ||
		v.Context.Chain != btc || v.Context != n.Policy.Instance() || !v.Enabled[btc] || !v.GasReady ||
		gasRef.Validate() != nil || n.Slots[gasRef.Slot()] != btc || v.Policy.Gas != n.Policy.Fees(gasRef).Gas ||
		v.Assets[gasRef] != v.Policy.Gas || v.NativeAssets["gas"] != v.Policy.Gas {
		return zero, indexapi.ErrInstance
	}
	prev := s.facts.Previous[0]
	o := prev.Output
	if prev.ID.Hash == (envelope.TxID{}) || prev.ID.Hash == gasH || prev.Num > 1 || prev.Context != v.Context ||
		o.Tier != txcore.TierTransparent || o.SpendChain != btc || !txscript.IsPayToTaproot(o.PublicCondition) ||
		o.Commitment != ([32]byte{}) || o.PaymentCommitment != ([32]byte{}) || o.EncryptionKey != ([32]byte{}) ||
		o.Group != 0 || o.EntryCount != 0 || len(o.PublicAssets) != 1 || o.PublicAssets[0].Ticker != "gas" {
		return zero, indexapi.ErrUnsupported
	}
	q := o.PublicAssets[0].Amount
	if q == nil || q.Sign() <= 0 || q.BitLen() > 128 {
		return zero, indexapi.ErrRequest
	}
	native := host.Inputs[0]
	if _, spent := v.Spent[prev.ID]; spent || !native.Unspent {
		return zero, ErrPersonalSpent
	}
	if native.HostTxID != prev.ID.Hash.String() || native.OutputIndex != prev.ID.Index || s.funding.OutputIndex != prev.ID.Index ||
		native.Coinbase || native.Confirmations == 0 || native.Confirmations > uint64(head.Height)+1 ||
		!native.MempoolSpendsChecked || !bytes.Equal(native.PkScript, o.PublicCondition) {
		return zero, indexapi.ErrChanged
	}
	fund, err := readBTCFees([]BitcoinFeeInput{s.funding}, o.PublicCondition)
	if err != nil {
		return zero, err
	}
	sats, err := indexapi.DecimalUint(native.ValueSat)
	if err != nil || fund.points[0] != prev.ID || sats != uint64(fund.outs[0].Value) {
		return zero, indexapi.ErrChanged
	}
	o.PublicCondition = bytes.Clone(o.PublicCondition)
	o.PublicAssets = []txcore.TieredPublicAsset{{Ticker: "gas", Amount: new(big.Int).Set(q), Precision: v.Policy.Gas.Precision}}
	return txcore.FullNativePublicInput{ID: prev.ID, Context: prev.Context, Output: o,
		Deployments: []txcore.NativeDeployment{gasDeploy}}, nil
}
