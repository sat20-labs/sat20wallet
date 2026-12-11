package common

import (
	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"

	spsbt "github.com/sat20-labs/satoshinet/btcutil/psbt"
)

type WalletId struct {
	Id           int64
	SubAccountId uint32
}

// 方便对通道的操作进行签名和验证，id是子账户id，从0开始
type ChannelWallet interface {
	GetSubAccount() uint32
	GetCommitSecret(index uint32) *secp256k1.PrivateKey
	DeriveRevocationPrivKey(commitsecret *secp256k1.PrivateKey) *secp256k1.PrivateKey
	GetRevocationBaseKey() *secp256k1.PublicKey
	GetPaymentPubKey() *secp256k1.PublicKey

	SignMessage(msg []byte) ([]byte, error)
	SignPsbt(packet *psbt.Packet) error
	SignPsbt_SatsNet(packet *spsbt.Packet) error
	SignPsbts(packet []*psbt.Packet) error
	SignPsbts_SatsNet(packet []*spsbt.Packet) error
}

// BaseWallet exposes host account identity and signing without channel state.
type BaseWallet interface {
	GetId() int64
	GetWalletId() WalletId
	SetSubAccount(id uint32)
	GetSubAccount() uint32

	GetPubKey() *secp256k1.PublicKey
	GetAddress() string
	GetPubKeyByIndex(uint32) *secp256k1.PublicKey
	GetAddressByIndex(uint32) string
	GetNodePubKey() *secp256k1.PublicKey // subAccount = 0

	SignMessage(msg []byte) ([]byte, error)
	SignWalletMessage(msg string) ([]byte, error)
	SignPsbt(packet *psbt.Packet) error
	SignPsbt_SatsNet(packet *spsbt.Packet) error
	SignPsbts(packet []*psbt.Packet) error
	SignPsbts_SatsNet(packet []*spsbt.Packet) error

	SignMessageWithIndex(msg []byte, index uint32) ([]byte, error)
	SignWalletMessageWithIndex(msg string, index uint32) ([]byte, error)
	SignPsbtWithIndex(packet *psbt.Packet, index uint32) error
	SignPsbtWithIndex_SatsNet(packet *spsbt.Packet, index uint32) error
	SignPsbtsWithIndex(packet []*psbt.Packet, index uint32) error
	SignPsbtsWithIndex_SatsNet(packet []*spsbt.Packet, index uint32) error
}

// ChannelKeys exposes the STP-specific keys and channel wallet operations.
type ChannelKeys interface {
	// default channel wallet, CWId = 0
	GetCommitSecret(peer []byte, index uint32) *secp256k1.PrivateKey
	DeriveRevocationPrivKey(commitsecret *secp256k1.PrivateKey) *secp256k1.PrivateKey
	GetRevocationBaseKey() *secp256k1.PublicKey
	GetPaymentPubKey() *secp256k1.PublicKey

	// special channel wallet
	CreateChannelWallet(peer []byte, id uint32) ChannelWallet
	GetChannelWallet(id uint32) ChannelWallet
}

// Wallet is the complete SDK wallet. Cloning retains the concrete wallet's
// optional capabilities and yields an independently selectable account view.
type Wallet interface {
	BaseWallet
	ChannelKeys
	Clone() Wallet
	CloneByPubKey([]byte) Wallet
}
