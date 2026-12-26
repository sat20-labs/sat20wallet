//go:build xap_plan_chain && xap_account_regtest

package wallet

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"sync/atomic"
	"time"

	eth "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

const devHostEndpoint = "http://127.0.0.1:18088"

func planWalletNet(network string) bool {
	return network == envelope.PlanName || envelope.PlanNetwork == envelope.Testnet && network == "testnet4"
}

type DevPaymentView struct {
	InputCount   int    `json:"inputCount,omitempty"`
	ChangeAssets int    `json:"changeAssets,omitempty"`
	SatFee       int64  `json:"satFee,omitempty"`
	RecipientSat int64  `json:"recipientSat,omitempty"`
	GasFee       string `json:"gasFee,omitempty"`
	Anchor       string `json:"anchor,omitempty"`
	Address      string `json:"address"`
	Balance      string `json:"balance,omitempty"`
	To           string `json:"to,omitempty"`
	Amount       string `json:"amount,omitempty"`
	MaxFee       string `json:"maxFee,omitempty"`
	TxID         string `json:"txid,omitempty"`
	State        string `json:"state,omitempty"`
	Height       string `json:"height,omitempty"`
	Fee          string `json:"fee,omitempty"`
}

// DiscardDevPayment releases unsigned basket reservations without broadcasting.
func (a *DevApproval) DiscardDevPayment() {
	if a != nil && !a.used.Swap(true) && a.discard != nil {
		a.discard()
	}
}

// No key material is retained by the preview. A wallet switch, changed
// nonce or insufficient funds requires a new review.
type DevApproval struct {
	discard func()
	submit  func(context.Context, *Manager) (DevPaymentView, error)
	payment *xapETHReview
	scope   *xapSession
	genesis string
	from    string
	tx      *types.Transaction
	expires time.Time
	used    atomic.Bool
}

func (p *Manager) ethAccount() (*xapSession, common.EthereumWallet, string, error) {
	u, err := envelope.NetworkUniverse(envelope.PlanNetwork)
	if err != nil {
		return nil, nil, "", err
	}
	scope, _, err := p.xapScope(indexapi.Hex(u))
	if err != nil {
		return nil, nil, "", err
	}
	if !planWalletNet(scope.Network) {
		return nil, nil, "", indexapi.ErrInstance
	}
	session := &xapSession{scope: scope}
	w, err := p.xapWallet(session)
	if err != nil {
		return nil, nil, "", err
	}
	w.SetSubAccount(scope.Account)
	signer, ok := w.(common.EthereumWallet)
	if !ok {
		return nil, nil, "", indexapi.ErrUnsupported
	}
	from, err := signer.GetEthereumAddress()
	if err != nil {
		return nil, nil, "", err
	}
	return session, signer, from, p.checkXAPScope(session)
}

func (p *Manager) ETHAddress() (string, error) {
	_, _, addr, err := p.ethAccount()
	return addr, err
}

func ethHost(ctx context.Context, q indexapi.ETHWalletRequest) (indexapi.ETHWalletResult, error) {
	var result indexapi.ETHWalletResult
	if envelope.PlanNetwork == envelope.Testnet && q.Genesis != envelope.SepoliaGenesis {
		return result, indexapi.ErrInstance
	}
	// The host-only client has no XAP ledger. Its network pin is the
	// configured Geth genesis, validated again by the indexer.
	client, err := indexapi.NewClient(devHostEndpoint, q.Genesis, nil)
	if err != nil {
		return result, err
	}
	if err := client.Call(ctx, indexapi.ETHWalletPath, q, &result); err != nil {
		return result, err
	}
	if result.Genesis != q.Genesis || result.From != q.From || q.TxID != "" && result.TxID != q.TxID {
		return indexapi.ETHWalletResult{}, indexapi.ErrChanged
	}
	return result, nil
}

func readWei(s string) (*big.Int, error) {
	if len(s) == 0 || len(s) > 78 {
		return nil, indexapi.ErrRequest
	}
	n, ok := new(big.Int).SetString(s, 10)
	if !ok || n.String() != s || n.Sign() < 0 || n.BitLen() > 256 {
		return nil, indexapi.ErrRequest
	}
	return n, nil
}

func parseUnits(s string, precision int) (*big.Int, error) {
	whole, part, dot := strings.Cut(s, ".")
	if len(s) > 80 || whole == "" || len(whole) > 1 && whole[0] == '0' || dot && part == "" || len(part) > precision ||
		strings.Trim(whole+part, "0123456789") != "" {
		return nil, indexapi.ErrRequest
	}
	text := strings.TrimLeft(whole+part+strings.Repeat("0", precision-len(part)), "0")
	return readWei(text)
}

func (p *Manager) ETHBalanceOrReceipt(ctx context.Context, genesis, id string) (DevPaymentView, error) {
	var z DevPaymentView
	session, _, from, err := p.ethAccount()
	if err != nil {
		return z, err
	}
	r, err := ethHost(ctx, indexapi.ETHWalletRequest{Genesis: genesis, From: from, TxID: id})
	if err != nil {
		return z, err
	}
	v := DevPaymentView{Address: from, State: r.State, TxID: id, Height: r.Height}
	if id == "" {
		if _, err := readWei(r.Balance); err != nil {
			return z, err
		}
		v.Balance, err = xapDecimal(r.Balance, 18)
	} else {
		switch r.State {
		case "included", "failed":
			if _, err := readWei(r.Fee); err != nil {
				return z, err
			}
			v.Fee, err = xapDecimal(r.Fee, 18)
		case "pending", "unknown":
		default:
			return z, indexapi.ErrChanged
		}
	}
	if err != nil {
		return z, err
	}
	if err := p.checkXAPScope(session); err != nil {
		return z, err
	}
	return v, nil
}

func ethFunds(r indexapi.ETHWalletResult) (uint64, *big.Int, *big.Int, *big.Int, error) {
	nonce, e1 := readWei(r.Nonce)
	confirmed, e2 := readWei(r.Balance)
	pending, e3 := readWei(r.Pending)
	base, e4 := readWei(r.Base)
	tip, e5 := readWei(r.Tip)
	if errors.Join(e1, e2, e3, e4, e5) != nil || !nonce.IsUint64() {
		return 0, nil, nil, nil, indexapi.ErrChanged
	}
	if pending.Cmp(confirmed) < 0 {
		confirmed = pending
	}
	return nonce.Uint64(), confirmed, base, tip, nil
}

func (p *Manager) PreviewETH(ctx context.Context, genesis, to, amount string) (DevPaymentView, *DevApproval, error) {
	var z DevPaymentView
	session, _, from, err := p.ethAccount()
	if err != nil {
		return z, nil, err
	}
	address, err := ethRecipient(to)
	if err != nil {
		return z, nil, err
	}
	value, err := parseUnits(amount, 18)
	if err != nil {
		return z, nil, err
	}
	r, err := ethHost(ctx, indexapi.ETHWalletRequest{Genesis: genesis, From: from, To: address.Hex()})
	if err != nil {
		return z, nil, err
	}
	nonce, funds, base, tip, err := ethFunds(r)
	if err != nil {
		return z, nil, err
	}
	cap := new(big.Int).Lsh(base, 1)
	cap.Add(cap, tip)
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: big.NewInt(envelope.PlanETHID), Nonce: nonce, GasTipCap: tip, GasFeeCap: cap, Gas: 21000, To: &address, Value: value})
	if tx.Cost().Cmp(funds) > 0 {
		return z, nil, errors.New("insufficient ETH including network fee")
	}
	if err := p.checkXAPScope(session); err != nil {
		return z, nil, err
	}
	fee, err := xapDecimal(new(big.Int).Sub(tx.Cost(), value).String(), 18)
	if err != nil {
		return z, nil, err
	}
	v := DevPaymentView{Address: from, To: address.Hex(), Amount: amount, MaxFee: fee}
	return v, &DevApproval{scope: session, genesis: genesis, tx: tx, from: from, expires: time.Now().Add(2 * time.Minute)}, nil
}

func (p *Manager) ConfirmDevPayment(ctx context.Context, a *DevApproval) (DevPaymentView, error) {
	var z DevPaymentView
	if a == nil || a.scope == nil || a.used.Swap(true) {
		return z, indexapi.ErrChanged
	}
	if a.discard != nil {
		defer a.discard()
	}
	if time.Now().After(a.expires) {
		return z, indexapi.ErrChanged
	}
	if a.submit != nil {
		if err := p.checkXAPScope(a.scope); err != nil {
			return z, err
		}
		return a.submit(ctx, p)
	}
	session, signer, from, err := p.ethAccount()
	if err != nil {
		return z, err
	}
	if from != a.from || a.scope.scope != session.scope {
		return z, ErrXAPScopeChanged
	}
	if a.payment != nil {
		return p.sendXAPETH(ctx, a)
	}
	tx := a.tx
	q := indexapi.ETHWalletRequest{Genesis: a.genesis, From: from, To: tx.To().Hex()}
	r, err := ethHost(ctx, q)
	if err != nil {
		return z, err
	}
	nonce, funds, base, _, err := ethFunds(r)
	if err != nil || nonce != tx.Nonce() || funds.Cmp(tx.Cost()) < 0 || base.Cmp(tx.GasFeeCap()) > 0 || time.Now().After(a.expires) {
		return z, indexapi.ErrChanged
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		return z, err
	}
	if err := p.checkXAPScope(session); err != nil {
		return z, err
	}
	signed, err := signer.SignEthereumTransaction(common.EthereumSignRequest{ChainID: tx.ChainId(), From: from, UnsignedTransaction: raw, MaxFeeWei: new(big.Int).Sub(tx.Cost(), tx.Value())})
	if err != nil {
		return z, err
	}
	var check types.Transaction
	auth := types.NewLondonSigner(tx.ChainId())
	if check.UnmarshalBinary(signed) != nil || check.Type() != tx.Type() || auth.Hash(&check) != auth.Hash(tx) {
		return z, indexapi.ErrChanged
	}
	who, err := types.Sender(auth, &check)
	if err != nil || who.Hex() != from {
		return z, indexapi.ErrChanged
	}
	if err := p.checkXAPScope(session); err != nil {
		return z, err
	}
	if err := ctx.Err(); err != nil {
		return z, err
	}
	out := DevPaymentView{Address: from, TxID: check.Hash().Hex(), State: "unknown"}
	q.To, q.Signed = "", signed
	if result, err := ethHost(ctx, q); err == nil && result.TxID == out.TxID && result.State == "submitted" {
		out.State = result.State
	}
	return out, nil
}

func ethRecipient(to string) (eth.Address, error) {
	if !strings.HasPrefix(to, "0x") || !eth.IsHexAddress(to) {
		return eth.Address{}, indexapi.ErrRequest
	}
	address := eth.HexToAddress(to)
	if address == (eth.Address{}) || to != address.Hex() && to != strings.ToLower(to) {
		return eth.Address{}, indexapi.ErrRequest
	}
	return address, nil
}
