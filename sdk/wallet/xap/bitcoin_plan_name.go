//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"context"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

func checkBTCName(r BTCAccountRequest, ctx envelope.Context, script []byte) error {
	return r.Instruction.CheckName(ctx, script)
}

// AuthorizeBTCName signs only the named terms and independent issuer.
// The issuer still signs and funds the actual deployment transaction.
func (w *HostWallet) AuthorizeBTCName(ctx envelope.Context, issuer string, t asset.PublicDeployTerms) (*asset.NameAuthorization, error) {
	return w.signBTCName(ctx, issuer, t, "")
}

// AuthorizeBTCDID endorses the deployment as the named Ordinals controller.
// Set Instruction.DID to the same name. The payer and reader independently
// verify control at their respective positions.
func (w *HostWallet) AuthorizeBTCDID(ctx envelope.Context, issuer string, t asset.PublicDeployTerms, name string) (*asset.NameAuthorization, error) {
	if !accountbtc.ValidDID(name) {
		return nil, indexapi.ErrRequest
	}
	return w.signBTCName(ctx, issuer, t, name)
}

func (w *HostWallet) signBTCName(ctx envelope.Context, issuer string, t asset.PublicDeployTerms, name string) (*asset.NameAuthorization, error) {
	if w == nil || nilWallet(w.backend) || len(w.publicKey) != 33 {
		return nil, indexapi.ErrRequest
	}
	dest, err := btcAccountRecipient(issuer, &chaincfg.RegressionNetParams)
	if err != nil {
		return nil, err
	}
	n := &asset.NameAuthorization{Kind: asset.NameAddress, PublicKey: [33]byte(w.publicKey)}
	addr, err := asset.NamingAddress(ctx.Chain, n.PublicKey)
	if err != nil || w.address != addr || w.backend.GetAddress() != addr {
		return nil, indexapi.ErrInstance
	}
	var msg []byte
	if name != "" {
		msg, err = accountbtc.DIDMessage(ctx, dest.PkScript, t, n.PublicKey, name)
	} else {
		msg, err = accountbtc.NameMessage(ctx, dest.PkScript, t, n.PublicKey)
	}
	if err != nil {
		return nil, err
	}
	n.Signature, err = w.SignHostMessage(msg)
	if err != nil {
		return nil, err
	}
	i := accountbtc.Instruction{Operation: envelope.Deploy, Terms: &t}
	i.Naming, i.DID = n, name
	if err := i.CheckName(ctx, dest.PkScript); err != nil {
		return nil, err
	}
	return n, nil
}

func (c *IndexClient) checkBTCOrigin(ctx context.Context, s indexapi.AccountStatus, r BTCAccountRequest, d btcAccountDraft) (func(*account.Transaction) error, error) {
	if btcRuneMint(r) {
		return c.checkRuneMint(ctx, s, r, d)
	}
	i := r.Instruction
	if i.DID == "" {
		return nil, nil
	}
	if i.Naming == nil || !accountbtc.ValidDID(i.DID) {
		return nil, indexapi.ErrRequest
	}
	addr, err := asset.NamingAddress(s.Chain, i.Naming.PublicKey)
	if err != nil {
		return nil, err
	}
	pin, err := c.pinBTCPlan(ctx, s)
	if err != nil {
		return nil, err
	}
	q := indexapi.PlanViewRequest{HostQuery: s.HostQuery, Head: s.Head, ReplayEpoch: pin.ExpectedView.ReplayEpoch, Origin: &indexapi.BTCOriginQuery{DID: i.DID}}
	p, err := c.accountPlanView(ctx, s, q, nil)
	if err != nil {
		return nil, err
	}
	if p.Origin.DIDOwner != addr {
		return nil, ErrBTCAccountPreflight
	}
	return func(tx *account.Transaction) error {
		if tx.InvalidNaming || tx.DID != i.DID || tx.NamingAddress != addr {
			return indexapi.ErrChanged
		}
		tx.DIDOwner = addr
		_, err := c.FeeRange(ctx, pin)
		return err
	}, nil
}

// An empty name with a valid deployment ID means no independent endorsement.
// Resolve the original every time, including after a ticker changes branch.
func (c *IndexClient) BTCName(ctx context.Context, ticker string) (string, string, error) {
	a, id, _, err := c.btcNaming(ctx, ticker)
	return a, id, err
}

// BTCDID returns only the name attested at deployment and the deployment
// txid. Address-only deployments never infer a name from current ownership.
func (c *IndexClient) BTCDID(ctx context.Context, ticker string) (string, string, error) {
	_, id, name, err := c.btcNaming(ctx, ticker)
	return name, id, err
}

func (c *IndexClient) btcNaming(ctx context.Context, ticker string) (string, string, string, error) {
	s, q, err := c.planRead(ctx)
	if err != nil {
		return "", "", "", err
	}
	_, heads, err := c.nativeFrames(ctx, s, q.ReplayEpoch)
	if err != nil {
		return "", "", "", err
	}
	a, err := c.AccountRead(ctx, indexapi.AccountAssetPath, indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Ticker: ticker})
	if err != nil {
		return "", "", "", err
	}
	if a.Asset == nil || a.Asset.Terms.Ticker != ticker {
		return "", "", "", indexapi.ErrChanged
	}
	st, tx, err := c.btcTransaction(ctx, s, q.ReplayEpoch, a.Asset.TxID, &heads)
	if err != nil {
		return "", "", "", err
	}
	if tx == nil || tx.Terms == nil || tx.Terms.Ticker != ticker || tx.FeePayer != a.Asset.Issuer || tx.Height != a.Asset.Height ||
		st.Host.Event == nil || !st.Host.Event.Result.MatchesDeploy(*tx, s.Rules) {
		return "", "", "", indexapi.ErrChanged
	}
	return tx.NamingAddress, a.Asset.TxID, tx.DID, ctx.Err()
}
