//go:build darwin && xapnative

package xap_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"encoding/hex"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	btcwire "github.com/btcsuite/btcd/wire"
	"github.com/consensys/gnark-crypto/ecc/bn254/fr"
	xapsdk "github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	snparams "github.com/sat20-labs/satoshinet/chaincfg"
	snhash "github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	snscript "github.com/sat20-labs/satoshinet/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/asset"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func (c *compactLive) waitNativeFPeer(peer *compactLive) {
	c.t.Helper()
	c.boundaryWait(func() bool {
		var views [2]indexapi.View
		for i, node := range []*compactLive{c, peer} {
			status, err := node.client.Status(c.ctx)
			if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) {
				return false
			}
			compactOK(c.t, err)
			if !status.Ready {
				return false
			}
			views[i] = status.LiveView
		}
		return slices.Equal(views[0].Chains, views[1].Chains)
	})
}

// The first native spend candidate now comes from real BTC and SN history,
// not a synthesized predecessor. The fixture verifies the private proof
// and then admits the same Full through ordinary RPC and consensus.
func (c *compactLive) checkNativeFSpendProof(run compactNativeFRun, o compactBTCNativeFOriginal,
	previous *snwire.TxOut, slot byte, gasRef string, r, block, child snhash.Hash, btcGenesis string) string {
	// Keep this stage's source location in the owned regtest log.
	ref, err := indexapi.DecimalUint(gasRef)
	compactOK(c.t, err)
	var status indexapi.Status
	var q indexapi.Query
	var btcView, view txcore.View
	var snapshot indexapi.CompactResponse
	// Both views must come from the same exact mature parent. A live
	// Indexer revision can advance between the independent calls even
	// when the SN tip remains unchanged. Retry only a changed/not-ready
	// cut; no other error or inconsistent deployment is ignored.
	c.boundaryWait(func() bool {
		status, err = c.client.Status(c.ctx)
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) { return false }
		compactOK(c.t, err)
		parent, ok := status.LiveView.Tip(c.chain(1))
		if !status.Ready || !ok { return false }
		if parent.Height != nativeMChild || parent.Hash != child.String() {
			c.t.Fatal("native F move requires the real mature P34 cut")
		}
		q = indexapi.Query{Scope: indexapi.Live, ExpectedView: &status.LiveView}
		btcView, snapshot, err = c.client.CompactPublicDeploymentView(c.ctx, q, c.chain(0), []asset.Ref{asset.Ref(ref)}, c.network)
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) { return false }
		compactOK(c.t, err)
		if !snapshot.View.Equal(status.LiveView) { return false }
		view, snapshot, err = c.client.CompactPublicDeploymentView(c.ctx, q, c.chain(1), []asset.Ref{asset.Ref(ref)}, c.network)
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) { return false }
		compactOK(c.t, err)
		if !snapshot.View.Equal(status.LiveView) { return false }
		if view.Height != uint64(parent.Height+1) { c.t.Fatal("native candidate height differs") }
		return true
	})
	parent, _ := status.LiveView.Tip(c.chain(1))
	c.waitNativeFPeer(run.coreIndex)
	c.t.Log("XAP_NATIVE_F_STAGE: deployment_view")
	actual := c.etRawBitcoin(o.host.String())
	var host btcwire.MsgTx
	reader := bytes.NewReader(actual)
	compactOK(c.t, host.Deserialize(reader))
	if reader.Len() != 0 || host.TxHash() != o.host || host.WitnessHash() != o.witness {
		c.t.Fatal("actual BTC original changed")
	}
	mixed, err := txcore.ReadBTCFullCreation(&host, o.carrier, btcView.Context, o.host, c.network.Slots, map[string]uint8{"gas": btcView.Policy.Gas.Precision}, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if mixed.TxID() != o.original.Hash || !bytes.Equal(mixed.Base(), o.canonicalBase) {
		c.t.Fatal("actual BTC original canonical Base or identity changed")
	}
	e, err := envelope.Decode(mixed.ProofCarrier(), c.network.Budget.Bytes)
	compactOK(c.t, err)
	owner, err := xapsdk.CompactRecipient(run.receiver)
	compactOK(c.t, err)
	opening, err := txcore.OpenFullNativeOutput(btcView, e.Data, c.network.Budget.Bytes, run.receiver.ViewSecret, owner.OwnerRoot)
	compactOK(c.t, err)
	defer clear(opening.Seed[:])
	if opening.Index != o.original.Index || len(opening.Assets) != 1 ||
		opening.Assets[0].Name.Ticker != "gas" || opening.Assets[0].Amount.Cmp(run.exportGas) != 0 {
		c.t.Fatal("wallet failed to recover the real mature original")
	}
	native := envelope.OutPoint{Hash: envelope.TxID(r), Index: 0}
	prior := txcore.DevNativeFToFPrior{NativeOutput: native, Creation: txcore.BTCMixedFullCreationPriorFacts{
		OriginalOutput: o.original, Commitment: o.commitment, Rho: opening.Rho, EntryCount: 1,
		GasDeployment: opening.Assets[0].Deploy, GasPrecision: opening.Assets[0].Precision,
	}}
	proof := run.pins.Move(1)
	fp, err := proof.Fingerprint()
	compactOK(c.t, err)
	params, err := txcore.BindDevNativeFToFParameters(proof, fp)
	compactOK(c.t, err)
	pin := indexapi.Relation{Name: params.Relation(), Fingerprint: indexapi.Hex(fp)}
	if !slices.Contains(status.Identity.Relations, pin) { c.t.Fatal("native move verifier not pinned") }
	next := compactHDIn(c.t, 6, o.universe)
	to, err := xapsdk.CompactRecipient(next)
	compactOK(c.t, err)
	one := big.NewInt(1)
	number, err := rand.Int(rand.Reader, new(big.Int).Sub(fr.Modulus(), one))
	compactOK(c.t, err)
	var seed [32]byte
	defer clear(seed[:])
	number.Add(number, one).FillBytes(seed[:])
	number.SetInt64(0)
	full, fee, err := xapsdk.BuildDevNativeFMove(params, view, prior, previous, slot, opening, run.receiver, to, seed)
	compactOK(c.t, err)

	tag, err := envelope.EncodeChainTag(c.chain(1))
	compactOK(c.t, err)
	wireCtx := snwire.NativeXAPContext{Universe: o.universe, ExecChain: tag}
	prev := snwire.OutPoint{Hash: r, Index: 0}
	draft, witness, _, err := snwire.ParseDevNativeXAPFullMove(full.FullBytes(), wireCtx, prev, slot, c.network.Budget.Bytes)
	compactOK(c.t, err)
	commitment, err := snwire.ExtractNativeXAPFullLock(draft.Output.PkScript)
	compactOK(c.t, err)
	received, err := txcore.OpenDevNativeFToFReceived(view, txcore.DevNativeFToFRecoveryFields{
		Previous: native, Output: txcore.DevNativeFToFOutput{Commitment: commitment, Recovery: draft.Output.SAssets.Recovery},
		TxData: draft.TxData,
	}, c.network.Budget.Bytes, next.ViewSecret, to.OwnerRoot)
	compactOK(c.t, err)
	defer clear(received.Seed[:])
	if len(received.Assets) != 1 || received.Assets[0].Deploy != opening.Assets[0].Deploy ||
		received.Assets[0].Amount.Cmp(new(big.Int).Sub(run.exportGas, fee)) != 0 || received.Seed != seed {
		c.t.Fatal("independent recipient could not recover the exact conserved output")
	}

	// The same signed Full and independently verified proof provide the
	// successor opening. Pair it with the physical vout only after the
	// normal nodes and Indexer have accepted the exact transaction below.
	digest, err := snscript.CalcDevNativeXAPFullMoveSignatureHash(full.BaseBytes(), wireCtx, prev, slot,
		previous, 0, snscript.SigHashDefault, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if len(digest) != 32 { c.t.Fatal("native F signature digest length") }
	checkedFee, checkedOutput, err := params.VerifyOutput(view, prior,
		txcore.DevNativeFToFOutput{Commitment: commitment, Recovery: draft.Output.SAssets.Recovery},
		draft.TxData, [32]byte(digest), txcore.DevNativeFToFWitness(witness))
	compactOK(c.t, err)
	if checkedFee.Cmp(fee)!=0 { c.t.Fatal("native F checked fee differs") }

	phys, err := filepath.EvalSymlinks(c.dir)
	compactOK(c.t, err)
	socket := filepath.Join(phys, "f", "s")
	checkCompactFOwned(c.t, socket, os.ModeSocket, 0600)
	transport := compactFHTTP()
	transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 25*time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	ask := func(rawFull []byte) (indexapi.NativeFSpendProofReply, int) {
		var nonce [32]byte
		_, err := rand.Read(nonce[:])
		compactOK(c.t, err)
		req := indexapi.NativeFSpendProofRequest{Version: 1, Nonce: indexapi.Hex(nonce), Instance: o.instance,
			Universe: indexapi.Hex(o.universe), BTCGenesis: btcGenesis, SNGenesis: snparams.RegressionNetParams.GenesisHash.String(),
			HostTxID: o.host.String(), Parent: parent, RegistrationID: r.String(), Full: rawFull}
		raw, err := json.Marshal(req)
		compactOK(c.t, err)
		httpReq, err := http.NewRequestWithContext(c.ctx, http.MethodPost, "http://localhost"+indexapi.NativeFSpendProofPath, bytes.NewReader(raw))
		compactOK(c.t, err)
		httpReq.Header.Set("Content-Type", "application/json")
		res, err := client.Do(httpReq)
		compactOK(c.t, err)
		defer res.Body.Close()
		var reply indexapi.NativeFSpendProofReply
		if res.StatusCode != http.StatusOK { return reply, res.StatusCode }
		b, err := io.ReadAll(io.LimitReader(res.Body, (8<<10)+1))
		compactOK(c.t, err)
		if len(b) > 8<<10 { c.t.Fatal("oversized private verdict") }
		compactOK(c.t, json.Unmarshal(b, &reply))
		if reply.RequestSHA != indexapi.Hex(sha256.Sum256(append([]byte(indexapi.NativeFSpendProofRequestTag), raw...))) {
			c.t.Fatal("verdict does not bind exact request")
		}
		return reply, res.StatusCode
	}
	priorWire, err := snwire.EncodeNativeXAPFullLocalOutput(previous, slot, snwire.MaxBlockPayload)
	compactOK(c.t, err)
	check := func() {
		reply, code := ask(full.FullBytes())
		if code != http.StatusOK || reply.Version != 1 || reply.TxID != full.TxID().String() ||
			reply.WitnessID != full.WitnessID().String() || reply.HostTxID != o.host.String() ||
			reply.OriginWitness != o.witness.String() || reply.Origin != o.original.String() ||
			reply.RegistrationID != r.String() || reply.RegistrationBlock != block.String() ||
			reply.Parent != parent || reply.PriorOutputSHA != indexapi.Hex(sha256.Sum256(priorWire)) ||
			reply.Verifier != pin || reply.Fee != fee.String() ||
			reply.GasChain != prior.Creation.GasDeployment.HostChain || reply.GasHostTxID != prior.Creation.GasDeployment.HostTxID ||
			reply.GasPrecision != prior.Creation.GasPrecision || !reply.Live.Equal(status.LiveView) {
			c.t.Fatalf("real predecessor proof handoff failed: HTTP %d", code)
		}
	}
	check()
	witness.AuthTag[0] ^= 1
	bad, err := snwire.BuildDevNativeXAPFullMove(full.BaseBytes(), wireCtx, prev, slot, witness, c.network.Budget.Bytes)
	compactOK(c.t, err)
	if bad.TxID() != full.TxID() || bad.WitnessID() == full.WitnessID() { c.t.Fatal("invalid negative witness fixture") }
	if _, code := ask(bad.FullBytes()); code != http.StatusServiceUnavailable {
		c.t.Fatalf("tampered authorization unexpectedly returned HTTP %d", code)
	}
	check()
	body := append(append([]byte(nil), o.host[:]...), full.FullBytes()...)
	for _, node := range []*nativeMNode{run.boot, run.core} {
		got, _ := nativeFControl(c.t, c.ctx, node, 13, nativeMChild, child, r, snhash.Hash{}, body)
		if got != child {
			c.t.Fatal("native F preflight advanced or changed the canonical parent")
		}
	}
	c.t.Logf("NATIVE_F_BOTH_NODES_PREFLIGHT_OK txid=%s", full.TxID())
	c.t.Logf("NATIVE_F_REAL_PARENT_PROOF_OK txid=%s witness=%s fee=%s", full.TxID(), full.WitnessID(), fee)
	// Invalid witness bytes must not reserve the valid non-witness identity
	// in either ordinary pool. A transport failure is never a rejection.
	for _, node := range []*nativeMNode{run.boot, run.core} {
		var rejectedID string
		rejection := regtestRPCOutcome(c.t, node.endpoint, "sendrawtransaction",
			[]any{hex.EncodeToString(bad.FullBytes())}, false, &rejectedID)
		if rejection == nil || rejectedID != "" {
			c.t.Fatal("ordinary native F pool admitted tampered authorization")
		}
		var pending []string
		regtestRPC(c.t, node.endpoint, "getrawmempool", []any{false}, false, &pending)
		if slices.Contains(pending, full.TxID().String()) {
			c.t.Fatal("bad native F witness reserved the valid Base identity")
		}
		nativeTD3CheckR(c, node, r, true)
		c.t.Logf("NATIVE_F_BAD_WITNESS_REJECTED code=%d", rejection.Code)
	}
	c.checkNativeSourceReconfirmation("F", []*nativeMNode{run.boot, run.core}, o.original.Hash, o.host,
		o.raw, full.FullBytes(), full.TxID(), r, child, run.coreIndex)
	var accepted string
	regtestRPC(c.t, run.boot.endpoint, "sendrawtransaction", []any{hex.EncodeToString(full.FullBytes())}, false, &accepted)
	if accepted != full.TxID().String() { c.t.Fatal("ordinary F RPC changed TxID") }
	c.t.Log("XAP_NATIVE_F_STAGE: normal_mempool")
	mined, _ := nativeFControl(c.t,c.ctx,run.boot,14,nativeMChild+1,child,full.TxID(),snhash.Hash{},nil)
	_, msg, raw := nativeMSNBlock(c.t,run.boot,nativeMChild+1,mined.String())
	if len(msg.Transactions)!=2 || msg.Transactions[1].TxHash()!=full.TxID() || msg.Transactions[1].WitnessHash()!=full.WitnessID() {
		c.t.Fatal("ordinary F template changed the signed transaction")
	}
	var result any
	regtestRPC(c.t,run.core.endpoint,"submitblock",[]any{hex.EncodeToString(raw)},false,&result)
	if result != nil { c.t.Fatalf("Core rejected ordinary native F block: %v",result) }
	_,_,coreRaw:=nativeMSNBlock(c.t,run.core,nativeMChild+1,mined.String())
	if !bytes.Equal(coreRaw,raw){c.t.Fatal("Core accepted different F block bytes")}
	c.t.Log("XAP_NATIVE_F_STAGE: normal_consensus")
	for _,node:=range []*nativeMNode{run.boot,run.core}{
		nativeTD3CheckR(c,node,r,false)
		nativeTD3CheckR(c,node,full.TxID(),true)
	}
	c.boundaryWait(func()bool{
		s,err:=c.client.Status(c.ctx)
		compactOK(c.t,err)
		tip,ok:=s.LiveView.Tip(c.chain(1))
		if !s.Ready || !ok || tip.Height!=nativeMChild+1 || tip.Hash!=mined.String(){return false}
		q:=indexapi.Query{Scope:indexapi.Live,ExpectedView:&s.LiveView}
		resp,err:=c.client.Spent(c.ctx,indexapi.SpentRequest{Query:q,Chain:c.chain(1),IDs:[]string{native.String(),full.TxID().String()+":0"}})
		if err!=nil {return false}
		return len(resp.Items)==2 && resp.Items[0].Spent && !resp.Items[1].Spent
	})
	c.waitNativeFPeer(run.coreIndex)
	c.t.Logf("NATIVE_F_NORMAL_COMMITTED txid=%s block=%s",full.TxID(),mined)

	// Spend the actual newly accepted local F vout, not the original
	// BTC proof source. This exercises the normal local birth path and
	// verifies the same receipt can be recovered and spent by its owner.
	firstID := envelope.OutPoint{Hash: envelope.TxID(full.TxID()), Index: 0}
	status, err = c.client.Status(c.ctx)
	compactOK(c.t, err)
	q = indexapi.Query{Scope:indexapi.Live, ExpectedView:&status.LiveView}
	secondView, snapshot, err := c.client.CompactPublicDeploymentView(c.ctx, q, c.chain(1), []asset.Ref{asset.Ref(ref)}, c.network)
	compactOK(c.t, err)
	if !snapshot.View.Equal(status.LiveView) || secondView.Height!=uint64(nativeMChild+2) {
		c.t.Fatal("native F respend requires the accepted first spend as parent")
	}
	origin, err := c.client.ActionOrigin(c.ctx,indexapi.ActionOriginRequest{Query:q,TxID:firstID.Hash.String()})
	compactOK(c.t,err)
	if origin.Chain!=c.chain(1)||origin.HostTxID!=firstID.Hash.String()||origin.Block.Height!=uint64(nativeMChild+1)||origin.Block.Hash!=mined.String(){
		c.t.Fatal("native F successor origin differs from actual first block")
	}
	secondPrior,err:=checkedOutput.DetachedSuccessorAt(firstID)
	compactOK(c.t,err)
	last:=compactHDIn(c.t,7,o.universe)
	lastRecipient,err:=xapsdk.CompactRecipient(last)
	compactOK(c.t,err)
	randomSeed,err:=rand.Int(rand.Reader,new(big.Int).Sub(fr.Modulus(),one))
	compactOK(c.t,err)
	var secondSeed [32]byte
	defer clear(secondSeed[:])
	randomSeed.Add(randomSeed,one).FillBytes(secondSeed[:])
	randomSeed.SetInt64(0)
	second,secondFee,err:=xapsdk.BuildDevNativeFMove(params,secondView,secondPrior,msg.Transactions[1].TxOut[0],slot,received,next,lastRecipient,secondSeed)
	compactOK(c.t,err)
	secondPrev:=snwire.OutPoint{Hash:full.TxID(),Index:0}
	secondDraft,_,_,err:=snwire.ParseDevNativeXAPFullMove(second.FullBytes(),wireCtx,secondPrev,slot,c.network.Budget.Bytes)
	compactOK(c.t,err)
	secondLock,err:=snwire.ExtractNativeXAPFullLock(secondDraft.Output.PkScript)
	compactOK(c.t,err)
	finalOpening,err:=txcore.OpenDevNativeFToFReceived(secondView,txcore.DevNativeFToFRecoveryFields{
		Previous:firstID,Output:txcore.DevNativeFToFOutput{Commitment:secondLock,Recovery:secondDraft.Output.SAssets.Recovery},TxData:secondDraft.TxData,
	},c.network.Budget.Bytes,last.ViewSecret,lastRecipient.OwnerRoot)
	compactOK(c.t,err)
	defer clear(finalOpening.Seed[:])
	if len(finalOpening.Assets)!=1||finalOpening.Assets[0].Deploy!=received.Assets[0].Deploy||
		finalOpening.Assets[0].Amount.Cmp(new(big.Int).Sub(received.Assets[0].Amount,secondFee))!=0||finalOpening.Seed!=secondSeed{
		c.t.Fatal("second F recipient did not recover exact conserved output")
	}
	regtestRPC(c.t,run.core.endpoint,"sendrawtransaction",[]any{hex.EncodeToString(second.FullBytes())},false,&accepted)
	if accepted!=second.TxID().String(){c.t.Fatal("native F respend RPC changed TxID")}
	c.t.Log("XAP_NATIVE_F_STAGE: respend_mempool")
	proposed,proposal:=nativeFControl(c.t,c.ctx,run.core,15,nativeMChild+2,mined,second.TxID(),snhash.Hash{},nil)
	secondBlock,_:=nativeFControl(c.t,c.ctx,run.boot,16,nativeMChild+2,mined,second.TxID(),proposed,proposal)
	_,secondMsg,secondRaw:=nativeMSNBlock(c.t,run.boot,nativeMChild+2,secondBlock.String())
	if len(secondMsg.Transactions)!=2||secondMsg.Transactions[1].TxHash()!=second.TxID()||secondMsg.Transactions[1].WitnessHash()!=second.WitnessID(){
		c.t.Fatal("native F respend template changed the signed transaction")
	}
	result=nil
	regtestRPC(c.t,run.core.endpoint,"submitblock",[]any{hex.EncodeToString(secondRaw)},false,&result)
	if result!=nil{c.t.Fatalf("Core rejected native F respend: %v",result)}
	_,_,secondCoreRaw:=nativeMSNBlock(c.t,run.core,nativeMChild+2,secondBlock.String())
	if !bytes.Equal(secondCoreRaw,secondRaw){c.t.Fatal("native F respend node bytes differ")}
	for _,node:=range []*nativeMNode{run.boot,run.core}{
		nativeTD3CheckR(c,node,full.TxID(),false)
		nativeTD3CheckR(c,node,second.TxID(),true)
	}
	c.boundaryWait(func()bool{
		s,err:=c.client.Status(c.ctx)
		if err!=nil||!s.Ready{return false}
		tip,ok:=s.LiveView.Tip(c.chain(1))
		if !ok||tip.Height!=nativeMChild+2||tip.Hash!=secondBlock.String(){return false}
		q:=indexapi.Query{Scope:indexapi.Live,ExpectedView:&s.LiveView}
		resp,err:=c.client.Spent(c.ctx,indexapi.SpentRequest{Query:q,Chain:c.chain(1),IDs:[]string{firstID.String(),second.TxID().String()+":0"}})
		return err==nil&&len(resp.Items)==2&&resp.Items[0].Spent&&!resp.Items[1].Spent
	})
	c.waitNativeFPeer(run.coreIndex)
	c.t.Logf("NATIVE_F_NORMAL_RESPEND_COMMITTED txid=%s block=%s",second.TxID(),secondBlock)
	// Construct another correctly authorized transaction from the same old
	// opening. A distinct Base avoids merely exercising duplicate-TxID
	// rejection: both nodes must reject the already consumed physical input.
	conflictNumber, err := rand.Int(rand.Reader, new(big.Int).Sub(fr.Modulus(), one))
	compactOK(c.t, err)
	var conflictSeed [32]byte
	defer clear(conflictSeed[:])
	conflictNumber.Add(conflictNumber, one).FillBytes(conflictSeed[:])
	conflictNumber.SetInt64(0)
	conflict, _, err := xapsdk.BuildDevNativeFMove(params, secondView, secondPrior,
		msg.Transactions[1].TxOut[0], slot, received, next, lastRecipient, conflictSeed)
	compactOK(c.t, err)
	if conflict.TxID() == second.TxID() {
		c.t.Fatal("native F double-spend fixture reused the accepted Base")
	}
	for _, node := range []*nativeMNode{run.boot, run.core} {
		var rejectedID string
		rejection := regtestRPCOutcome(c.t, node.endpoint, "sendrawtransaction",
			[]any{hex.EncodeToString(conflict.FullBytes())}, false, &rejectedID)
		if rejection == nil || rejectedID != "" {
			c.t.Fatal("ordinary native F pool admitted a spent predecessor")
		}
		var pending []string
		regtestRPC(c.t, node.endpoint, "getrawmempool", []any{false}, false, &pending)
		if slices.Contains(pending, conflict.TxID().String()) {
			c.t.Fatal("native F double spend entered the ordinary pool")
		}
		var best string
		regtestRPC(c.t, node.endpoint, "getbestblockhash", nil, false, &best)
		if best != secondBlock.String() {
			c.t.Fatal("rejected native F double spend changed the canonical tip")
		}
		nativeTD3CheckR(c, node, full.TxID(), false)
		nativeTD3CheckR(c, node, second.TxID(), true)
		c.t.Logf("NATIVE_F_DOUBLE_SPEND_REJECTED code=%d", rejection.Code)
	}
	c.t.Log("XAP_NATIVE_F_STAGE: normal_flow_and_rejections_verified")
	// Undo the actual second native spend and reopen both original databases
	// under the existing operator-only asset-indexer recovery policy.
	if run.rollback == nil {
		c.t.Fatal("missing owned native F rollback/reopen capability")
	}
	reopenedBoot, reopenedCore := run.rollback(secondBlock, mined, nativeMChild+1)
	for _,node:=range []*nativeMNode{reopenedCore,reopenedBoot}{
		var best string
		regtestRPC(c.t,node.endpoint,"getbestblockhash",nil,false,&best)
		if best!=mined.String(){c.t.Fatal("native F rollback did not return to first spend")}
		nativeTD3CheckR(c,node,full.TxID(),true)
		nativeTD3CheckR(c,node,second.TxID(),false)
	}
	// Do not treat an unavailable former tip as definitive conflict. The
	// stock Core and Bootstrap commit a distinct, coinbase-only replacement.
	height := nativeMChild+2
	proposedReplacement, proposalReplacement := nativeFControl(c.t, c.ctx, reopenedCore, 3, height, mined, snhash.Hash{}, snhash.Hash{}, nil)
	replacement, _ := nativeFControl(c.t, c.ctx, reopenedBoot, 4, height, mined, snhash.Hash{}, proposedReplacement, proposalReplacement)
	_, plain, replacementRaw := nativeMSNBlock(c.t, reopenedBoot, height, replacement.String())
	if replacement == secondBlock || plain.Header.PrevBlock != mined || len(plain.Transactions) != 1 || plain.HasNativeXAPTransactions() {
		c.t.Fatal("native F rollback replacement is not a distinct ordinary child")
	}
	nativeMSubmitPlain(c.t, reopenedCore, height, replacement, replacementRaw)
	c.boundaryWait(func()bool{
		s,err:=c.client.Status(c.ctx)
		if err!=nil||!s.Ready{return false}
		tip,ok:=s.LiveView.Tip(c.chain(1))
		if !ok||tip.Height!=int64(height)||tip.Hash!=replacement.String(){return false}
		q:=indexapi.Query{Scope:indexapi.Live,ExpectedView:&s.LiveView}
		_, err = c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query:q, TxID:second.TxID().String()})
		if !errors.Is(err,indexapi.ErrNotFound){return false}
		resp,err:=c.client.Spent(c.ctx,indexapi.SpentRequest{Query:q,Chain:c.chain(1),IDs:[]string{firstID.String()}})
		return err==nil&&len(resp.Items)==1&&resp.Items[0].ID==firstID.String()&&!resp.Items[0].Spent
	})
	c.waitNativeFPeer(run.coreIndex)
	c.t.Logf("XAP_NATIVE_F_STAGE: respend_rollback_verified replacement=%s", replacement)
	return full.TxID().String()
}


// Reorganize only the owned Bitcoin source. The SatoshiNet registration and
// its child remain canonical, so this exercises source availability independently
// of SatoshiNet's operator-only recovery policy.
func (c *compactLive) checkNativeSourceReconfirmation(mode string, nodes []*nativeMNode, sourceID, hostID envelope.TxID,
	sourceRaw, full []byte, id, r, parent snhash.Hash, peers ...*compactLive) {
	c.t.Helper()
	status, err := c.client.Status(c.ctx)
	compactOK(c.t, err)
	q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &status.LiveView}
	origin, err := c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: sourceID.String()})
	compactOK(c.t, err)
	var retained indexapi.ActionOriginResponse
	regSlot := func(node *nativeMNode, b indexapi.TransactionBlock) int {
		_, block, _ := nativeMSNBlock(c.t, node, int(b.Height), b.Hash)
		return slices.IndexFunc(block.Transactions, func(tx *snwire.MsgTx) bool { return tx.TxHash() == r })
	}
	var retainedSlot int
	if mode == "F" || mode == "T" {
		retained, err = c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: r.String()})
		compactOK(c.t, err)
		if retained.Chain != c.chain(1) || retained.TxID != r.String() || retained.HostTxID != r.String() {
			c.t.Fatal("native source reconfirmation requires the original registration occurrence")
		}
		retainedSlot = regSlot(nodes[0], retained.Block)
		if retainedSlot < 1 {
			c.t.Fatal("original registration missing from the SatoshiNet block")
		}
	}
	oldTip := c.tip(0)
	if !status.Ready || origin.System || origin.Chain != c.chain(0) || origin.HostTxID != hostID.String() ||
		origin.TxID != sourceID.String() || oldTip != origin.Block.Height+nativeMBTCDepth {
		c.t.Fatal("native source source reorg requires the exact mature owned original")
	}
	registrationBytes := make(map[*nativeMNode]string)
	for _, node := range nodes {
		var raw string
		regtestRPC(c.t, node.endpoint, "getrawtransaction", []any{r.String(), 0}, false, &raw)
		if raw == "" { c.t.Fatal("missing physical native source registration") }
		registrationBytes[node] = raw
	}
	checkParent := func() {
		for _, peer := range peers {
			c.waitNativeFPeer(peer)
		}
		for _, node := range nodes {
			var best, raw string
			regtestRPC(c.t, node.endpoint, "getbestblockhash", nil, false, &best)
			regtestRPC(c.t, node.endpoint, "getrawtransaction", []any{r.String(), 0}, false, &raw)
			if best != parent.String() || raw != registrationBytes[node] {
				c.t.Fatal("external source reorg changed SatoshiNet parent or registration bytes")
			}
			nativeTD3CheckR(c, node, r, true)
		}
	}
	rejectFrozen := func(stage string) {
		checkParent()
		for _, node := range nodes {
			var accepted string
			rejection := regtestRPCOutcome(c.t, node.endpoint, "sendrawtransaction",
				[]any{hex.EncodeToString(full)}, false, &accepted)
			if rejection == nil || accepted != "" {
				c.t.Fatalf("native source source %s admitted a frozen registration", stage)
			}
			var pending []string
			regtestRPC(c.t, node.endpoint, "getrawmempool", []any{false}, false, &pending)
			if slices.Contains(pending, id.String()) {
				c.t.Fatal("frozen native source transaction occupied the ordinary pool")
			}
			c.t.Logf("NATIVE_%s_SOURCE_FROZEN stage=%s code=%d", mode, stage, rejection.Code)
		}
	}
	checkParent()
	var ignored any
	regtestRPC(c.t, c.btc, "invalidateblock", []any{origin.Block.Hash}, false, &ignored)
	// Exact empty block lists retain the orphan in the host mempool but do
	// not accidentally confirm it on the replacement branch.
	c.reorgEmptyBTC(oldTip + 1)
	var replacedTip string
	regtestRPC(c.t, c.btc, "getblockhash", []any{oldTip + 1}, false, &replacedTip)
	snHeight := c.tip(1)
	c.boundaryWait(func() bool {
		s, err := c.client.Status(c.ctx)
		compactOK(c.t, err)
		if !s.Ready { return false }
		tip, ok := s.LiveView.Tip(c.chain(0))
		if !ok || tip.Height != int64(oldTip+1) || tip.Hash != replacedTip {
			return false
		}
		if mode == "F" || mode == "T" {
			liveSN, ok := s.LiveView.Tip(c.chain(1))
			if !ok || liveSN.Height != int64(snHeight) || liveSN.Hash != parent.String() {
				return false // the quarantined R must not block its canonical successor
			}
		}
		q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &s.LiveView}
		_, err = c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: sourceID.String()})
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) { return false }
		if !errors.Is(err, indexapi.ErrNotFound) {
			c.t.Fatalf("orphaned native source source remains accepted: %v", err)
		}
		_, err = c.client.ActionOrigin(c.ctx, indexapi.ActionOriginRequest{Query: q, TxID: r.String()})
		if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) { return false }
		if !errors.Is(err, indexapi.ErrNotFound) {
			c.t.Fatalf("registration published a result without its original: %v", err)
		}
		return true
	})
	rejectFrozen("absent")
	// Reconfirm the exact signed original at a new height; no new source
	// identity, Anchor, receipt, signature, or private opening is created.
	var pool []string
	regtestRPC(c.t, c.btc, "getrawmempool", []any{false}, false, &pool)
	if !slices.Contains(pool, hostID.String()) { c.etSendBTC(sourceRaw, hostID.String()) }
	replacement := c.mineBTC(hostID.String())
	newHeight := c.tip(0)
	if newHeight <= oldTip || replacement == origin.Block.Hash ||
		!bytes.Equal(c.etRawBitcoin(hostID.String()), sourceRaw) {
		c.t.Fatal("native source reconfirmation did not preserve exact H at a new occurrence")
	}
	c.waitHeads()
	rejectFrozen("immature")
	for i := 0; i < nativeMBTCDepth; i++ { c.mineBTC() }
	c.waitHeads()
	waitRestored := func(side *compactLive) {
		side.boundaryWait(func() bool {
			s, err := side.client.Status(side.ctx)
			compactOK(c.t, err)
			if !s.Ready {
				return false
			}
			q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &s.LiveView}
			current, err := side.client.ActionOrigin(side.ctx, indexapi.ActionOriginRequest{Query: q, TxID: sourceID.String()})
			if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrNotFound) {
				return false
			}
			compactOK(c.t, err)
			tip, ok := s.LiveView.Tip(c.chain(0))
			if !ok || tip.Height < int64(newHeight+nativeMBTCDepth) {
				return false
			}
			if current.System || current.TxID != origin.TxID || current.HostTxID != origin.HostTxID ||
				current.Chain != origin.Chain || current.Block.Height != newHeight || current.Block.Hash != replacement {
				c.t.Fatal("native source current source identity or occurrence differs")
			}
			registration, err := side.client.ActionOrigin(side.ctx, indexapi.ActionOriginRequest{Query: q, TxID: r.String()})
			if errors.Is(err, indexapi.ErrChanged) || errors.Is(err, indexapi.ErrNotReady) || errors.Is(err, indexapi.ErrNotFound) {
				return false
			}
			compactOK(c.t, err)
			if registration.System || registration.Chain != retained.Chain || registration.Block != retained.Block ||
				registration.HostTxID != retained.HostTxID || registration.TxID != retained.TxID {
				c.t.Fatal("reconfirmed source bound a different original registration")
			}
			for _, node := range nodes {
				if regSlot(node, registration.Block) != retainedSlot {
					c.t.Fatal("reconfirmed registration has a different block position")
				}
			}
			return true
		})
	}
	waitRestored(c)
	if mode == "T" {
		for _, peer := range peers {
			waitRestored(peer)
		}
	}
	checkParent()
	c.t.Logf("NATIVE_%s_SOURCE_RECONFIRMED p=%s h=%s old_height=%d new_height=%d sn_parent=%s",
		mode, origin.TxID, origin.HostTxID, origin.Block.Height, newHeight, parent)
}
