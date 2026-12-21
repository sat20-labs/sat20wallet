//go:build xap_account_regtest && xap_plan_chain && (darwin || linux)

package xap_test

import (
	"bytes"
	eth "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"math/big"
	"testing"
)

// Compare encodings of the same EIP-1559 fields. Retain the signature
// widths so a shorter scalar cannot affect the measured cost of calldata.
// The empty-data encoding is only a length reference and is never sent.
func planETHBytes(t *testing.T, label string, tx *types.Transaction) envelope.Envelope {
	t.Helper()
	if tx.Type() != types.DynamicFeeTxType {
		t.Fatal("expected an EIP-1559 sample")
	}
	e, err := envelope.Decode(tx.Data(), acctMaxData)
	planOK(t, err)
	v, r, s := tx.RawSignatureValues()
	base, err := types.NewTx(&types.DynamicFeeTx{
		ChainID: tx.ChainId(), Nonce: tx.Nonce(), GasTipCap: tx.GasTipCap(), GasFeeCap: tx.GasFeeCap(),
		Gas: tx.Gas(), To: tx.To(), Value: tx.Value(), AccessList: tx.AccessList(), V: v, R: r, S: s,
	}).MarshalBinary()
	planOK(t, err)
	full, err := tx.MarshalBinary()
	planOK(t, err)
	t.Logf("%s XAP calldata=%d B authorization=%d B Proofs=%d B added=%d B base host=%d B signed=%d B",
		label, len(tx.Data()), len(e.Authorization), len(e.Proofs), len(full)-len(base), len(base), len(full))
	return e
}

// One real BTC deposit funds both the public and private legs. Only
// Ethereum host gas is supplied directly by the disposable Geth funder.
func (g *planGethHost) fundETHM(t *testing.T, addr [20]byte) {
	t.Helper()
	var dev []string
	regtestRPC(t, g.url, "eth_accounts", []any{}, false, &dev)
	if len(dev) == 0 {
		t.Fatal("missing host funder")
	}
	var id string
	regtestRPC(t, g.url, "eth_sendTransaction", []any{map[string]string{
		"from": dev[0], "to": eth.Address(addr).Hex(), "value": "0xde0b6b3a7640000", "gas": "0x5208"}}, false, &id)
	if g.receipt(t, id) != 2 {
		t.Fatal("unexpected funding height")
	}
}

func ethMBudget(nonce uint64) xap.EthereumFeeBudget {
	return xap.EthereumFeeBudget{Nonce: nonce, GasLimit: 120000, MaxPriorityFeePerGas: big.NewInt(1000000000),
		MaxFeePerGas: big.NewInt(5000000000), MaxFeeWei: big.NewInt(600000000000000)}
}

func (r *planChainRun) sendETHM(t *testing.T, tx *xap.SignedEthereumCarrier, height uint64, fee int64, accept bool) indexapi.ETHEvent {
	t.Helper()
	return r.sendViaETH(t, r.c, tx, height, fee, accept)
}

func (r *planChainRun) sendViaETH(t *testing.T, c *xap.IndexClient, tx *xap.SignedEthereumCarrier, height uint64, fee int64, accept bool) indexapi.ETHEvent {
	t.Helper()
	ctx, g := t.Context(), r.g
	ack, err := c.BroadcastETHAccount(ctx, g.network, tx)
	planOK(t, err)
	if ack.Result != "submitted" || "0x"+ack.HostTxID != tx.HostTxID() || g.receipt(t, tx.HostTxID()) != height {
		t.Fatalf("unexpected Geth inclusion at %d", height)
	}
	r.replay(t)
	st, err := r.c.ETHTransaction(ctx, ack.HostTxID)
	planOK(t, err)
	e := st.Event
	if e == nil || e.Result.Fee == nil || e.Result.Minimum == nil || st.Host.State != "mined" || !bytes.Equal(st.Host.Original, tx.Bytes()) ||
		e.Height != height || e.Result.Accepted() != accept || e.Result.Fee.Cmp(acctGas(fee)) != 0 ||
		e.Result.Minimum.Cmp(acctGas(fee)) != 0 || !accept && (e.Result.Private != nil || len(e.Result.Changes) != 1) {
		t.Fatalf("wrong original, fee or settlement at %d", height)
	}
	return *e
}
