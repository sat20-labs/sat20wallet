package common

import "math/big"

// EthereumSignRequest binds an already-reviewed unsigned type-2 transaction to
// its expected host chain, sender and worst-case gas budget (in wei). Signing
// neither queries a node nor broadcasts. The caller owns wallet unlock/consent.
// Fields must not be mutated concurrently while a signing call is in progress.
type EthereumSignRequest struct {
	UnsignedTransaction []byte
	ChainID             *big.Int
	From                string
	MaxFeeWei           *big.Int
}

// EthereumWallet is an optional capability, not an added requirement for every
// existing BTC wallet implementation. HD wallets use the dedicated
// m/44'/60'/0'/0/subAccount path; explicit imported single keys have no HD path.
// This is unrelated to XAP Note/view/NF keys. Unsupported wallets fail closed.
type EthereumWallet interface {
	GetEthereumAddress() (string, error)
	SignEthereumTransaction(EthereumSignRequest) ([]byte, error)
}
