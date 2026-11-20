package wallet

import (
	"bytes"
	"math/big"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/sat20-labs/sat20wallet/sdk/common"
)

func ethTestWallet(t *testing.T) *InternalWallet {
	t.Helper()
	key := make([]byte, 32)
	key[31] = 1 // Public fixture, NEVER use for real funds.
	w, _, err := NewInternalWalletWithPrivKey(key, &chaincfg.RegressionNetParams)
	if err != nil {
		t.Fatal(err)
	}
	return w
}
func ethTestRequest(t *testing.T) common.EthereumSignRequest {
	t.Helper()
	to := ethcommon.HexToAddress("0x0000000000000000000000000000000000001234")
	tx := types.NewTx(&types.DynamicFeeTx{ChainID: big.NewInt(1337), Nonce: 7, GasTipCap: big.NewInt(2), GasFeeCap: big.NewInt(20), Gas: 50000, To: &to, Value: big.NewInt(3), Data: []byte{1, 2, 3}, AccessList: types.AccessList{{Address: to, StorageKeys: []ethcommon.Hash{{1}}}}})
	raw, err := tx.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	return common.EthereumSignRequest{UnsignedTransaction: raw, ChainID: big.NewInt(1337), From: "0x7E5F4552091A69125d5DfCb7b8C2659029395Bdf", MaxFeeWei: big.NewInt(1000000)}
}
func TestEthereumWalletAddressAndType2(t *testing.T) {
	w := ethTestWallet(t)
	address, err := w.GetEthereumAddress()
	if err != nil || address != "0x7E5F4552091A69125d5DfCb7b8C2659029395Bdf" {
		t.Fatal(address, err)
	}
	req := ethTestRequest(t)
	before := bytes.Clone(req.UnsignedTransaction)
	raw, err := w.SignEthereumTransaction(req)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, req.UnsignedTransaction) {
		t.Fatal("caller transaction mutated")
	}
	var tx, old types.Transaction
	if err := tx.UnmarshalBinary(raw); err != nil {
		t.Fatal(err)
	}
	if err := old.UnmarshalBinary(before); err != nil {
		t.Fatal(err)
	}
	signer := types.NewLondonSigner(req.ChainID)
	from, err := types.Sender(signer, &tx)
	if err != nil || from.Hex() != address || signer.Hash(&tx) != signer.Hash(&old) || tx.Type() != types.DynamicFeeTxType {
		t.Fatal("signed intent mismatch", err)
	}
	v, r, s := tx.RawSignatureValues()
	if !crypto.ValidateSignatureValues(byte(v.Uint64()), r, s, true) {
		t.Fatal("invalid signature or high S")
	}
	// Existing host-message convention is unchanged; it is not reused as Ethereum signing.
	msg := []byte("wallet regression")
	sig, err := w.SignMessage(msg)
	if err != nil || !VerifyMessageWithPubKey(w.GetPubKey().SerializeCompressed(), msg, sig) {
		t.Fatal("old message signing changed", err)
	}
}
func TestEthereumWalletInvalidRequests(t *testing.T) {
	w := ethTestWallet(t)
	for _, name := range []string{"missing-chain", "zero-chain", "wrong-chain", "negative-chain", "wrong-from", "bad-from", "missing-budget", "negative-budget", "over-budget", "malformed", "trailing", "already-signed", "legacy", "negative-value", "oversized-fee", "tip-above-cap", "zero-gas", "zero-key", "unavailable-subaccount"} {
		t.Run(name, func(t *testing.T) {
			req := ethTestRequest(t)
			signer := w
			switch name {
			case "missing-chain":
				req.ChainID = nil
			case "zero-chain":
				req.ChainID = new(big.Int)
			case "wrong-chain":
				req.ChainID = big.NewInt(1)
			case "negative-chain":
				req.ChainID = big.NewInt(-1)
			case "wrong-from":
				req.From = "0x0000000000000000000000000000000000001234"
			case "bad-from":
				req.From = "0x1234"
			case "missing-budget":
				req.MaxFeeWei = nil
			case "negative-budget":
				req.MaxFeeWei = big.NewInt(-1)
			case "over-budget":
				req.MaxFeeWei = big.NewInt(999999)
			case "malformed":
				req.UnsignedTransaction = []byte{2, 0}
			case "trailing":
				req.UnsignedTransaction = append(req.UnsignedTransaction, 0)
			case "already-signed":
				var e error
				req.UnsignedTransaction, e = w.SignEthereumTransaction(req)
				if e != nil {
					t.Fatal(e)
				}
			case "legacy":
				req.UnsignedTransaction, _ = types.NewTx(&types.LegacyTx{Gas: 21000, GasPrice: big.NewInt(1), Value: new(big.Int)}).MarshalBinary()
			case "zero-key":
				signer = &InternalWallet{}
			case "unavailable-subaccount":
				signer = w.Clone().(*InternalWallet)
				signer.SetSubAccount(1)
			default:
				to := ethcommon.HexToAddress(req.From)
				d := &types.DynamicFeeTx{ChainID: big.NewInt(1337), Gas: 21000, GasFeeCap: big.NewInt(10), GasTipCap: big.NewInt(1), Value: new(big.Int), To: &to}
				switch name {
				case "negative-value":
					d.Value = big.NewInt(-1)
				case "oversized-fee":
					d.GasFeeCap = new(big.Int).Lsh(big.NewInt(1), 256)
				case "tip-above-cap":
					d.GasTipCap = big.NewInt(11)
				case "zero-gas":
					d.Gas = 0
				}
				var err error
				req.UnsignedTransaction, err = types.NewTx(d).MarshalBinary()
				if err != nil { // Canonical encoder itself refuses negative numeric fields.
					if name != "negative-value" {
						t.Fatal(err)
					}
					req.UnsignedTransaction = []byte{2, 0}
				}
			}
			raw, err := signer.SignEthereumTransaction(req)
			if err == nil || len(raw) != 0 {
				t.Fatal("invalid request returned signed bytes", name, err)
			}
		})
	}
	var nilWallet *InternalWallet
	if _, err := nilWallet.GetEthereumAddress(); err == nil {
		t.Fatal("nil address")
	}
	if raw, err := nilWallet.SignEthereumTransaction(ethTestRequest(t)); err == nil || len(raw) > 0 {
		t.Fatal("nil signer")
	}
}
func TestEthereumWalletSubaccountRestoreAndIsolation(t *testing.T) {
	const mnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	root := NewInternalWalletWithMnemonic(mnemonic, "", &chaincfg.RegressionNetParams)
	clone := root.Clone().(*InternalWallet)
	clone.SetSubAccount(3)
	address, err := clone.GetEthereumAddress()
	if err != nil {
		t.Fatal(err)
	}
	// Independently computed public-fixture BIP44/60 leaf, not a Bitcoin key.
	leaf, err := crypto.HexToECDSA("9ffce93c14680776a0c319c76b4c25e7ad03bd780bf47f27ae9153324dcac585")
	if err != nil {
		t.Fatal(err)
	}
	expected := crypto.PubkeyToAddress(leaf.PublicKey).Hex()
	leaf.D.SetInt64(0)
	pub := root.GetPubKeyByIndex(3).SerializeUncompressed()
	if address == ethcommon.BytesToAddress(crypto.Keccak256(pub[1:])[12:]).Hex() {
		t.Fatal("Ethereum still reuses the Bitcoin payment key")
	}
	if address != expected || root.GetSubAccount() != 0 {
		t.Fatal("unexpected key path or selection change")
	}
	restored := NewInternalWalletWithMnemonic(mnemonic, "", &chaincfg.MainNetParams)
	restored.SetSubAccount(3)
	again, err := restored.GetEthereumAddress()
	if err != nil || again != address {
		t.Fatal("BIP44/60 key not reproducible", err)
	}
	req := ethTestRequest(t)
	req.From = address
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			raw, err := clone.SignEthereumTransaction(req)
			if err != nil || len(raw) == 0 {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	root.SetSubAccount(7)
	got, err := clone.GetEthereumAddress()
	if err != nil || got != address {
		t.Fatal("clone changed with original wallet", err)
	}
}
