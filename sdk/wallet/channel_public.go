package wallet

import (
	"bytes"
	"encoding/hex"
	"fmt"

	"github.com/btcsuite/btcd/txscript"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/utils"
)

// IsBootstrapChannelWitness identifies the canonical channel script that can
// carry public Lucky collateral. An ordinary private channel never pairs with
// Bootstrap. Callers authenticate the witness against their actual channel;
// this cheap check is not a substitute for authorizing the other Core key.
func IsBootstrapChannelWitness(witness []byte) bool {
	bootstrap, err := hex.DecodeString(indexer.GetBootstrapPubKey())
	if err != nil || len(bootstrap) != 33 || !bytes.Contains(witness, bootstrap) {
		return false
	}
	class, keys, required, err := txscript.ExtractPkScriptAddrs(witness, GetChainParam())
	if err != nil || class != txscript.MultiSigTy || len(keys) != 2 || required != 2 {
		return false
	}
	a, b := keys[0].ScriptAddress(), keys[1].ScriptAddress()
	if bytes.Equal(a, b) || (!bytes.Equal(a, bootstrap) && !bytes.Equal(b, bootstrap)) {
		return false
	}
	canonical, err := utils.GenMultiSigScript(a, b)
	return err == nil && bytes.Equal(canonical, witness)
}

// IsPrivateChannel identifies a channel whose assets are never contract-controlled.
func (p *ChannelInDB) IsPrivateChannel() bool {
	return len(p.Contract) == 0 && len(p.RedeemScript) != 0 && !IsBootstrapChannelWitness(p.RedeemScript)
}

// A Core–Bootstrap pair identifies the public channel from either side.
// Use the node identity that authenticates contract deployment, not the
// selected subaccount's payment key.
func (p *Manager) isPublicChannel(w common.Wallet) (bool, error) {
	if w == nil {
		return false, fmt.Errorf("wallet node key is unavailable")
	}
	localNode := w.GetNodePubKey()
	if localNode == nil {
		return false, fmt.Errorf("wallet node key is unavailable")
	}
	p.mutex.RLock()
	var peerKey []byte
	if p.serverNode != nil && p.serverNode.Pubkey != nil {
		peerKey = p.serverNode.Pubkey.SerializeCompressed()
	}
	p.mutex.RUnlock()
	if len(peerKey) == 0 {
		return false, fmt.Errorf("channel peer key is unavailable")
	}

	nodeKey := localNode.SerializeCompressed()
	bootstrap := indexer.GetBootstrapPubKey()
	var coreKey []byte
	switch {
	case hex.EncodeToString(peerKey) == bootstrap:
		coreKey = nodeKey
	case hex.EncodeToString(nodeKey) == bootstrap:
		coreKey = peerKey
	default:
		return false, nil
	}
	switch hex.EncodeToString(coreKey) {
	case bootstrap:
		return false, nil
	case indexer.GetCoreNodePubKey():
		return true, nil
	}
	if p.l2IndexerClient == nil {
		return false, fmt.Errorf("core node status is unavailable")
	}
	return p.l2IndexerClient.IsCoreNode(coreKey)
}

func (p *Manager) rejectPublicChannel(w common.Wallet) error {
	public, err := p.isPublicChannel(w)
	if err != nil {
		return err
	}
	if public {
		return fmt.Errorf("public channel cannot be opened as a private channel")
	}
	return nil
}
