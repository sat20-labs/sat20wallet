package xap

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"github.com/sat20-labs/xaplib/envelope"
	"math/big"
	"strings"

	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/xaplib/indexapi"
)

// EthereumNetwork is trusted caller configuration, not values learned from an
// untrusted signing request. Genesis is lowercase 32-byte hex without 0x and is
// pinned against the XAP instance. Host ChainID must be provisioned with this
// genesis; an EVM signature itself binds ChainID, not the chain's genesis hash.
type EthereumNetwork struct {
	ChainID *big.Int
	Genesis string
}

// Caller supplies fresh fee facts. This method does not query host RPC, reserve
// a nonce, estimate execution gas or claim the ETH balance covers the budget.
type EthereumFeeBudget struct {
	Nonce                uint64
	GasLimit             uint64
	MaxPriorityFeePerGas *big.Int
	MaxFeePerGas         *big.Int
	MaxFeeWei            *big.Int
}

type SignedEthereumCarrier struct {
	raw    []byte
	txid   string
	maxFee *big.Int
	txID   envelope.TxID
}

func (t *SignedEthereumCarrier) Bytes() []byte {
	if t == nil {
		return nil
	}
	return bytes.Clone(t.raw)
}
func (t *SignedEthereumCarrier) HostTxID() string {
	if t == nil {
		return ""
	}
	return t.txid
}
func (t *SignedEthereumCarrier) TxID() envelope.TxID {
	if t == nil {
		return [32]byte{}
	}
	return t.txID
}
func (t *SignedEthereumCarrier) MaxFeeWei() *big.Int {
	if t == nil {
		return nil
	}
	return new(big.Int).Set(t.maxFee)
}

// Pin the optional ETH address from the independently cloned, selected wallet.
// The signer interface is local trusted wallet code. A change after pinning is
// rejected; the actual signed transaction must recover to this exact address.
func pinEthereumIdentity(w common.Wallet) (string, error) {
	backend, ok := w.(common.EthereumWallet)
	if !ok {
		return "", errors.New("wallet does not support Ethereum signing")
	}
	got, err := backend.GetEthereumAddress()
	if err != nil {
		return "", err
	}
	if !ethcommon.IsHexAddress(got) {
		return "", errors.New("invalid Ethereum wallet address")
	}
	return ethcommon.HexToAddress(got).Hex(), nil
}

// EthereumAddress is independent of the Bitcoin P2TR public key. It remains
// tied to the immutable subaccount view captured by NewHostWallet.
func (w *HostWallet) EthereumAddress() (string, error) {
	if w == nil || nilWallet(w.backend) {
		return "", errors.New("uninitialized host wallet")
	}
	if w.ethereumError != nil {
		return "", w.ethereumError
	}
	if w.ethereumAddress == "" || w.backend.GetWalletId() != w.id || w.backend.GetSubAccount() != w.id.SubAccountId {
		return "", errors.New("Ethereum wallet subaccount changed")
	}
	got, err := pinEthereumIdentity(w.backend)
	if err != nil {
		return "", err
	}
	if got != w.ethereumAddress {
		return "", errors.New("Ethereum address differs from pinned BIP44/60 identity")
	}
	return w.ethereumAddress, nil
}
func ethCarrierGenesis(s string) bool {
	if len(s) != 64 || s != strings.ToLower(s) {
		return false
	}
	_, e := hex.DecodeString(s)
	return e == nil
}
func ethCarrierNumber(x *big.Int, positive bool) bool {
	return x != nil && x.Sign() >= 0 && x.BitLen() <= 256 && (!positive || x.Sign() > 0)
}

// SignEthereumCarrier encodes the exact self-verified XAP envelope as the data
// of a zero-value EOA self-send. XAP recipient networks live inside that envelope;
// they are NOT Ethereum 'to' destinations. The wallet signs locally. No contract
// invocation, key export, node fallback or broadcast is performed here.
func (c *IndexClient) SignEthereumCarrier(ctx context.Context, p *PreparedAction, w *HostWallet, network EthereumNetwork, budget EthereumFeeBudget) (*SignedEthereumCarrier, error) {
	if c == nil || p == nil || w == nil || ctx == nil || p.context.Chain>>8 != 2 || !ethCarrierNumber(network.ChainID, true) || !ethCarrierGenesis(network.Genesis) || !ethCarrierNumber(budget.MaxPriorityFeePerGas, false) || !ethCarrierNumber(budget.MaxFeePerGas, true) || !ethCarrierNumber(budget.MaxFeeWei, true) || budget.GasLimit < 21000 || budget.MaxPriorityFeePerGas.Cmp(budget.MaxFeePerGas) > 0 {
		return nil, indexapi.ErrRequest
	}
	chainID := new(big.Int).Set(network.ChainID)
	cap := new(big.Int).Set(budget.MaxFeePerGas)
	tip := new(big.Int).Set(budget.MaxPriorityFeePerGas)
	maxFee := new(big.Int).Mul(new(big.Int).SetUint64(budget.GasLimit), cap)
	if maxFee.Cmp(budget.MaxFeeWei) > 0 {
		return nil, errors.New("Ethereum gas exceeds approved maximum fee")
	}
	if err := c.CheckPrepared(ctx, p); err != nil {
		return nil, err
	}
	status, err := c.Status(ctx)
	if err != nil {
		return nil, err
	}
	found := false
	for _, h := range status.Identity.Hosts {
		if h.Chain == p.context.Chain {
			found = h.Genesis == network.Genesis
		}
	}
	if !found {
		return nil, indexapi.ErrInstance
	}
	address, err := w.EthereumAddress()
	if err != nil {
		return nil, err
	}
	to := ethcommon.HexToAddress(address)
	unsigned := types.NewTx(&types.DynamicFeeTx{ChainID: chainID, Nonce: budget.Nonce, GasTipCap: tip, GasFeeCap: cap, Gas: budget.GasLimit, To: &to, Value: new(big.Int), Data: p.Bytes()})
	intent, err := unsigned.MarshalBinary()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	signedBytes, err := w.backend.(common.EthereumWallet).SignEthereumTransaction(common.EthereumSignRequest{UnsignedTransaction: bytes.Clone(intent), ChainID: new(big.Int).Set(chainID), From: address, MaxFeeWei: new(big.Int).Set(maxFee)})
	if err != nil {
		return nil, err
	}
	if len(signedBytes) == 0 || len(signedBytes) > indexapi.MaxBytes {
		return nil, errors.New("invalid signed Ethereum transaction size")
	}
	var signed types.Transaction
	if err := signed.UnmarshalBinary(signedBytes); err != nil || signed.Type() != types.DynamicFeeTxType {
		return nil, errors.New("wallet returned invalid Ethereum transaction")
	}
	canonical, err := signed.MarshalBinary()
	if err != nil || !bytes.Equal(canonical, signedBytes) {
		return nil, errors.New("wallet returned noncanonical Ethereum transaction")
	}
	signer := types.NewLondonSigner(chainID)
	sender, err := types.Sender(signer, &signed)
	if err != nil || sender != to || signer.Hash(&signed) != signer.Hash(unsigned) {
		return nil, errors.New("wallet changed approved Ethereum sender or transaction")
	}
	if current, err := w.EthereumAddress(); err != nil || current != address {
		return nil, errors.New("Ethereum wallet identity changed during signing")
	}
	if err := c.CheckPrepared(ctx, p); err != nil {
		return nil, err
	}
	return &SignedEthereumCarrier{raw: canonical, txid: signed.Hash().Hex(), maxFee: maxFee, txID: p.txID}, nil
}
