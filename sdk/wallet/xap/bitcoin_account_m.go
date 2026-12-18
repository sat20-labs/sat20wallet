//go:build xap_m_account_research

package xap

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"math/big"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/encryption"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
	"github.com/sat20-labs/xaplib/txcore"
	"github.com/sat20-labs/xaplib/wire"
)

func (a *BTCMAccount) State() account.MState { return a.state }

// A ticker selects the current registration. An explicit source locates
// an existing row in the selected branch, never an additional balance.
func mSelection(name, source string) string {
	if name != "" {
		if !account.CompactM || source != "" || !wire.NativeXAPTickerValid(name) {
			return ""
		}
		return name
	}
	if len(source) != 64 {
		return ""
	}
	return source
}

func btcMDeployment(assets []account.Asset, id string) int {
	if len(id) != 64 {
		return -1
	}
	return mAssetPosition(assets, id)
}

func mAssetPosition(assets []account.Asset, id string) int {
	for j, asset := range assets {
		if asset.TxID == id || account.CompactM && asset.Terms.Ticker == id {
			return j
		}
	}
	return -1
}

func (c *IndexClient) btcMReader(ctx context.Context, w *HostWallet) (indexapi.AccountStatus, *PersonalKeys, error) {
	status, err := c.AccountStatus(ctx)
	if err != nil {
		return status, nil, err
	}
	k, err := btcMKeys(w, status.Rules.Bitcoin)
	return status, k, err
}

func (c *IndexClient) RestoreBTCM(ctx context.Context, w *HostWallet, sys *m.SnapshotSystem) (*BTCMAccount, error) {
	status, k, err := c.btcMReader(ctx, w)
	if err != nil {
		return nil, err
	}
	defer k.Clear()
	return c.restoreBTCM(ctx, w, sys, status, k)
}

type BTCMRequest struct {
	// Required for an M debit. The online signer rechecks the current branch.
	Source    *BTCMAccount `json:"-"`
	Mode      account.MMode
	Ticker    string
	DeployID  string
	Amount    *big.Int
	Recipient BTCMInvoice
	Funding   []BitcoinFeeInput
	Budget    BitcoinFeeBudget
	GasFee    *big.Int
}

// PrepareBTCM only prepares the proof and selects the corresponding host
// instruction. SignBTCAccount rechecks the live state and fee before release.
func (c *IndexClient) PrepareBTCM(ctx context.Context, w *HostWallet, sys *m.SnapshotSystem, r BTCMRequest) (BTCAccountRequest, error) {
	return c.prepareBTCM(ctx, w, sys, r, nil)
}

type btcMTarget func(indexapi.AccountStatus) (string, error)

func (c *IndexClient) prepareBTCM(ctx context.Context, w *HostWallet, sys *m.SnapshotSystem, r BTCMRequest, target btcMTarget) (BTCAccountRequest, error) {
	var z BTCAccountRequest
	if mSelection(r.Ticker, r.DeployID) == "" || len(r.Funding) == 0 || !validAccountAmount(r.GasFee) || !validAccountAmount(r.Amount) || r.Amount.Sign() == 0 ||
		r.Mode < account.ToM || r.Mode > account.ToT && !r.Mode.IsMint() {
		return z, indexapi.ErrRequest
	}
	s, k, err := c.btcMReader(ctx, w)
	if err != nil {
		return z, err
	}
	defer k.Clear()
	net := &chaincfg.RegressionNetParams
	script, err := btcWalletScript(w, net)
	if err != nil {
		return z, err
	}
	fund, err := readBTCFees(r.Funding, script)
	if err != nil {
		return z, err
	}
	invoice := r.Recipient
	var to string
	var recipients []string
	if target == nil {
		out, err := btcAccountRecipient(invoice.Address, net)
		if err != nil {
			return z, err
		}
		if r.Mode != account.ToT {
			if err := accountbtc.CheckInvoice(s.Rules.Bitcoin, out.PkScript, invoice.View, invoice.Signature); err != nil {
				return z, err
			}
		}
		to, recipients = hex.EncodeToString(out.PkScript), []string{invoice.Address}
	} else {
		if r.Mode != account.SendM {
			return z, indexapi.ErrRequest
		}
		to, err = target(s)
		if err != nil {
			return z, err
		}
	}
	sender, err := encryption.PublicKey(encryption.EdwardsPoseidon2V0, k.ViewSecret)
	if err != nil {
		return z, err
	}
	if r.Mode == account.ToT {
		if len(invoice.Signature) != 0 || invoice.View != ([32]byte{}) {
			return z, indexapi.ErrRequest
		}
		invoice.View = sender
	}
	if !s.Ready || sys == nil || sys.Profile() != s.Rules.MProfile || s.Genesis != net.GenesisHash.String() {
		return z, indexapi.ErrInstance
	}
	owner := hex.EncodeToString(script)
	st := account.MStatement{Context: s.Rules.Bitcoin, FeePayer: owner, Fee: new(big.Int).Set(r.GasFee)}
	st.Intent = account.MIntent{From: owner, To: to, Mode: r.Mode,
		Funding: envelope.OutPointBytes(fund.points[0]), Sender: sender, Recipient: invoice.View}
	var intent account.MIntent
	var verifier account.MVerifier
	var minted account.Asset
	if r.Mode.CreditOnly() {
		if r.Source != nil {
			return z, indexapi.ErrRequest
		}
		var assets []account.Asset
		if r.Mode.IsMint() && r.Ticker != "" {
			// Lookup uses the same view as the later independent authorization.
			page, err := c.AccountRead(ctx, indexapi.AccountAssetPath, indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Ticker: r.Ticker})
			if err != nil {
				return z, err
			}
			if page.Asset == nil || page.Asset.Terms.Ticker != r.Ticker {
				return z, indexapi.ErrChanged
			}
			assets = []account.Asset{*page.Asset}
		} else {
			assets, err = c.accountRegistry(ctx, s)
			if err != nil {
				return z, err
			}
		}
		pos := mAssetPosition(assets, mSelection(r.Ticker, r.DeployID))
		if pos < 0 {
			return z, indexapi.ErrNotFound
		}
		if r.Mode.IsMint() {
			minted = assets[pos]
			assets, pos = []account.Asset{minted}, 0
		}
		book, err := m.NewSnapshotBook(s.Rules.Bitcoin, assets)
		if err != nil {
			return z, err
		}
		st.Intent.Count = uint64(len(assets))
		st.Intent.Index, st.Intent.Amount = uint32(pos), new(big.Int).Set(r.Amount)
		if err := ctx.Err(); err != nil {
			return z, err
		}
		intent, err = sys.ProveM(st, book, m.Opening{}, k.ViewSecret, pos, r.Amount)
		if err != nil {
			return z, err
		}
		verifier = sys
	} else {
		a := r.Source
		if a == nil || a.instance != s.Instance || a.owner != owner || a.state.View != sender {
			return z, indexapi.ErrRequest
		}
		intent, verifier, err = a.proveBTCM(ctx, sys, k, st, r)
		if err != nil {
			return z, err
		}
	}
	if account.CompactM && intent.LocalCredit() && !intent.Mode.IsMint() {
		st, err := c.accountMState(ctx, s, to)
		if err != nil {
			return z, err
		}
		intent.UsePrior(st)
	}
	ins := accountbtc.Instruction{Operation: envelope.Transfer, GasFee: st.Fee, Private: &intent, Invoice: append([]byte(nil), invoice.Signature...)}
	if r.Mode.IsMint() {
		if err := c.authorizeMintM(ctx, w, s, minted, &ins, verifier); err != nil {
			return z, err
		}
	}
	return BTCAccountRequest{Instruction: ins, Recipients: recipients, Funding: r.Funding, Budget: r.Budget,
		MaxCarrierBytes: s.MaxActionBytes, verifier: verifier}, nil
}

// An independent mint authorization is issued only after checking the
// declaration, recipient, proof and spendable T GAS. Its local message hash
// identifies this preview only. The host signer rechecks the real TxID.
func (c *IndexClient) authorizeMintM(ctx context.Context, w *HostWallet, s indexapi.AccountStatus, a account.Asset,
	ins *accountbtc.Instruction, verifier account.MVerifier) error {
	i, t := ins.Private, a.Terms
	msg, err := accountbtc.MintMessage(s.Rules.Bitcoin, t.Ticker, t.Precision, ins.GasFee, i, ins.Invoice)
	if err != nil {
		return err
	}
	preview := account.Transaction{Context: s.Rules.Bitcoin, TxID: indexapi.Hex(sha256.Sum256(msg)),
		Height: uint64(s.Head.Height) + 1, Operation: envelope.Mint, FeePayer: i.From, GasFee: ins.GasFee,
		Ticker: t.Ticker, MintTo: i.To, Precision: t.Precision, MintAmount: i.Amount, Private: i}
	if err := c.preflightBTCAccount(ctx, s, preview, verifier, nil); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sig, err := w.SignHostMessage(msg)
	if err != nil {
		return err
	}
	auth := binary.AppendUvarint(nil, uint64(len(ins.Invoice)))
	auth = append(auth, ins.Invoice...)
	auth = append(auth, w.PublicKey()...)
	ins.Invoice = append(auth, sig...)
	ins.Operation, ins.Ticker = envelope.Mint, t.Ticker
	ins.Outputs = []accountbtc.Output{{Vout: i.Output, Assets: []txcore.TieredPublicAsset{{
		Ticker: t.Ticker, Precision: t.Precision, Amount: new(big.Int).Set(i.Amount),
	}}}}
	return nil
}
