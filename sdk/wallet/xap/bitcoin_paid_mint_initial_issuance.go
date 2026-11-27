package xap

import (
	"context"
	"fmt"
	"math/big"

	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/sutxo"
	"github.com/sat20-labs/xaplib/txcore"
)

// ReadRegtestBitcoinPaidMintInitialIssuance is for the isolated first ordinary
// BTC PublicMint fixture funded by the selected DEPLOY's own Gas change. It
// reads the complete accepted block log in one pinned live view and returns
// zero issuance only if no prior mint for this deployment was accepted. The
// caller selects the public DEPLOY P and its H:vout and supplies the public
// original transaction from the fixture's controlled collection path. Do not
// mutate arguments during the read.
//
// Neither this observation nor the accompanying Gas facts establish future
// eligibility, absence of pending or competing mint transactions, or signing
// authorization. This is not a general issuance or historical replay reader.
func (c *IndexClient) ReadRegtestBitcoinPaidMintInitialIssuance(ctx context.Context, q indexapi.Query, n CompactNetwork,
	p envelope.TxID, gasID envelope.OutPoint, original []byte, wallet *HostWallet) (txcore.BTCPublicMintDeployment, BitcoinPublicDeployInputFacts, error) {
	const btc = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	fail := func(err error) (txcore.BTCPublicMintDeployment, BitcoinPublicDeployInputFacts, error) {
		return txcore.BTCPublicMintDeployment{}, BitcoinPublicDeployInputFacts{}, err
	}
	if c == nil || ctx == nil || q.ExpectedView == nil || q.Scope.Normalized() != indexapi.Live ||
		p == (envelope.TxID{}) || gasID.Hash == (envelope.TxID{}) || len(original) == 0 || wallet == nil {
		return fail(indexapi.ErrRequest)
	}
	u, err := envelope.NetworkUniverse(envelope.Regtest)
	xctx := envelope.Context{Universe: u, Chain: btc}
	if err != nil || n.Policy == nil || n.Policy.Instance() != xctx {
		return fail(indexapi.ErrInstance)
	}
	accepted, err := c.ReadBTCPublicDeployment(ctx, q, p, n)
	if err != nil {
		return fail(err)
	}
	origin := accepted.Origin
	if origin.HostTxID != gasID.Hash.String() {
		return fail(indexapi.ErrRequest)
	}
	target, err := accepted.Terms.MintChainFor(origin.Chain)
	if err != nil || origin.Chain != btc || target != btc || accepted.Terms.SelfMint {
		return fail(indexapi.ErrUnsupported)
	}
	issuance, err := c.scanRegtestBitcoinMintIssuance(ctx, q, n, accepted, true)
	if err != nil {
		return fail(err)
	}
	// This existing reader binds the exact accepted previous output to the
	// original H and finishes by checking native BTC head and the entire live
	// view again. Do not substitute caller-provided head or funding facts.
	snapshot := origin.View
	q.ExpectedView = &snapshot
	head, _ := snapshot.Tip(btc) // the prefix scan already checked this tip
	gas, err := c.ReadRegtestBitcoinPaidMintDeployGas(ctx, q, n, gasID, original, wallet)
	if err != nil {
		return fail(err)
	}
	if !gas.Snapshot.Equal(snapshot) || gas.HostFacts.Head != head {
		return fail(indexapi.ErrChanged)
	}
	return issuance, gas, nil
}

// readRegtestBitcoinPublicMintIssuance reads the accepted cumulative total
// for an explicitly selected public DEPLOY P. T, M and F share its fixed
// batch and quota. It does not read funding, select outputs, or promise that
// another batch will be eligible at its actual inclusion height.
func (c *IndexClient) readRegtestBitcoinPublicMintIssuance(ctx context.Context, q indexapi.Query, n CompactNetwork,
	p envelope.TxID) (txcore.BTCPublicMintDeployment, error) {
	var zero txcore.BTCPublicMintDeployment
	const btc = uint32(envelope.Bitcoin)<<8 | uint32(envelope.Regtest)
	if c == nil || ctx == nil || q.ExpectedView == nil || q.Scope.Normalized() != indexapi.Live || p == (envelope.TxID{}) {
		return zero, indexapi.ErrRequest
	}
	u, err := envelope.NetworkUniverse(envelope.Regtest)
	if err != nil || n.Policy == nil || n.Policy.Instance() != (envelope.Context{Universe: u, Chain: btc}) {
		return zero, indexapi.ErrInstance
	}
	accepted, err := c.ReadBTCPublicDeployment(ctx, q, p, n)
	if err != nil {
		return zero, err
	}
	origin := accepted.Origin
	target, err := accepted.Terms.MintChainFor(origin.Chain)
	if err != nil || origin.Chain != btc || target != btc || accepted.Terms.SelfMint {
		return zero, indexapi.ErrUnsupported
	}
	issuance, err := c.scanRegtestBitcoinMintIssuance(ctx, q, n, accepted, false)
	if err != nil {
		return zero, err
	}
	if err := c.current(ctx, origin.View); err != nil {
		return zero, err
	}
	return issuance, nil
}

// accepted comes only from ReadBTCPublicDeployment, which checks P against
// the real host H and the canonical DEPLOY bytes at the pinned position.
func (c *IndexClient) scanRegtestBitcoinMintIssuance(ctx context.Context, q indexapi.Query, n CompactNetwork,
	accepted BTCPublicDeploymentSnapshot, requireInitial bool) (txcore.BTCPublicMintDeployment, error) {
	var zero txcore.BTCPublicMintDeployment
	origin := accepted.Origin
	snapshot := origin.View
	q.ExpectedView = &snapshot
	xctx := n.Policy.Instance()
	head, ok := snapshot.Tip(xctx.Chain)
	if !ok || head.Height < 0 || origin.Block.Height > uint64(head.Height) {
		return zero, indexapi.ErrChanged
	}
	birth, err := sutxo.BirthPosition(origin.Block.Height, uint64(accepted.TxIndex))
	if err != nil {
		return zero, err
	}
	// Install starts issuance at zero. A mint for these terms must follow
	// their unique accepted DEPLOY. Scan every height and all pages of every
	// block, including just the strictly later slots in the DEPLOY block.
	foundDeploy := false
	issued := new(big.Int)
	for height := origin.Block.Height; ; height++ {
		request := indexapi.ScanRequest{Query: q, Chain: xctx.Chain, Height: height, Limit: indexapi.MaxItems}
		if height == origin.Block.Height {
			request.BlockHash = origin.Block.Hash
		} else if height == uint64(head.Height) {
			request.BlockHash = head.Hash
		}
		block, err := c.ScanBlock(ctx, request) // rejects partial pages, misordered positions and changed views
		if err != nil {
			return zero, err
		}
		if !block.Done || height == uint64(head.Height) && block.BlockHash != head.Hash {
			return zero, indexapi.ErrChanged
		}
		for _, row := range block.Actions {
			pos, err := indexapi.DecimalUint(row.Position)
			if err != nil {
				return zero, err
			}
			if row.TxID == origin.TxID || pos == birth {
				if foundDeploy || row.TxID != origin.TxID || pos != birth {
					return zero, indexapi.ErrChanged
				}
				e, err := envelope.Decode(row.Envelope, n.Budget.Bytes)
				if err != nil || !txcore.BTCPublicDeployFrame(e) {
					return zero, indexapi.ErrChanged
				}
				foundDeploy = true
				continue
			}
			if pos < birth {
				continue
			}
			ticker, err := acceptedRegtestBitcoinMintTicker(row, xctx, n)
			if err != nil {
				return zero, err
			}
			if ticker == accepted.Terms.Ticker {
				if requireInitial {
					return zero, fmt.Errorf("%w: %s already has an accepted mint", indexapi.ErrUnsupported, ticker)
				}
				issued.Add(issued, accepted.Terms.MintAmount)
				if accepted.Terms.Supply.Sign() > 0 && issued.Cmp(accepted.Terms.Supply) > 0 {
					return zero, indexapi.ErrChanged
				}
			}
		}
		if !foundDeploy {
			return zero, indexapi.ErrChanged
		}
		if height == uint64(head.Height) {
			break
		}
	}
	return txcore.BTCPublicMintDeployment{Host: txcore.NativeDeployment{HostChain: origin.Chain, HostTxID: origin.HostTxID},
		Terms: accepted.Terms, Issued: issued, Height: origin.Block.Height}, nil
}

// An accepted row is already authenticated by the indexer. Read only the
// canonical issuance discriminator and public ticker; never try a fallback
// for an unknown or invalid MINT. Non-issuance operations do not affect it.
func acceptedRegtestBitcoinMintTicker(row indexapi.Action, ctx envelope.Context, n CompactNetwork) (string, error) {
	e, err := envelope.Decode(row.Envelope, n.Budget.Bytes)
	if err != nil || e.Operation != envelope.Mint {
		return "", err
	}
	if txcore.BTCPaidMintFrame(e) {
		private, err := txcore.BTCPrivateMintFrame(e, n.Budget.Bytes)
		if err != nil {
			return "", err
		}
		if private {
			m, err := txcore.ParseBTCPrivateMint(row.Envelope, ctx, n.Budget.Bytes)
			return m.Ticker(), err
		}
		m, err := txcore.ParseBTCPaidMint(e, n.Budget.Bytes)
		if err != nil {
			return "", err
		}
		if m.Context() != ctx {
			return "", indexapi.ErrInstance
		}
		return m.Ticker(), nil
	}
	if txcore.BTCMintFrame(e) {
		ok, err := btcGasNoPrivate(row, e, ctx, n)
		if err != nil {
			return "", err
		}
		if ok {
			return "gas", nil
		}
	}
	return "", fmt.Errorf("%w: unrecognized accepted Bitcoin MINT", indexapi.ErrUnsupported)
}
