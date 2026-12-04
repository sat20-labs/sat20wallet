package wallet

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/btcsuite/btcd/wire"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	swire "github.com/sat20-labs/satoshinet/wire"
)

const (
	rgbGroupKind      = "RGB11_CONSIGNMENT_GROUP"
	rgbGroupTransport = "address-dkvs-group"
	rgbGroupService   = uint64(1 << 1)
	rgbGroupVersion   = 1
)

func rgbGroupManifest(vouts []uint32) ([]byte, error) {
	if len(vouts) < 2 || len(vouts) > 32 {
		return nil, ErrRGB11AddressMailbox
	}
	var buf bytes.Buffer
	buf.WriteByte(rgbGroupVersion)
	_ = wire.WriteVarInt(&buf, 0, uint64(len(vouts)))
	var previous uint32
	for _, vout := range vouts {
		if vout <= previous || vout > 32 {
			return nil, ErrRGB11AddressMailbox
		}
		_ = wire.WriteVarInt(&buf, 0, uint64(vout))
		previous = vout
	}
	return buf.Bytes(), nil
}

func decodeRGBGroup(body []byte) ([]uint32, []byte, error) {
	src := bytes.NewReader(body)
	version, err := src.ReadByte()
	if err != nil || version != rgbGroupVersion {
		return nil, nil, ErrRGB11AddressMailbox
	}
	count, err := wire.ReadVarInt(src, 0)
	if err != nil || count < 2 || count > 32 {
		return nil, nil, ErrRGB11AddressMailbox
	}
	vouts := make([]uint32, count)
	var previous uint64
	for i := range vouts {
		vout, err := wire.ReadVarInt(src, 0)
		if err != nil || vout <= previous || vout > 32 {
			return nil, nil, ErrRGB11AddressMailbox
		}
		vouts[i], previous = uint32(vout), vout
	}
	if src.Len() == 0 {
		return nil, nil, ErrRGB11AddressMailbox
	}
	return vouts, body[len(body)-src.Len():], nil
}

func rgbGroupMessageID(sender, recipient, txid, proof string, vouts []uint32) (string, error) {
	manifest, err := rgbGroupManifest(vouts)
	if err != nil {
		return "", err
	}
	sum := sha256.New()
	for _, field := range []string{"SAT20-RGB11-CONSIGNMENT-GROUP-V1", GetChainParam().GenesisHash.String(), sender, recipient, txid, proof} {
		_ = wire.WriteVarString(sum, 0, field)
	}
	_, _ = sum.Write(manifest)
	return hex.EncodeToString(sum.Sum(nil)), nil
}

func rgbGroupProofHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func rgbGroupBody(id string, vouts []uint32, consignment []byte) ([]byte, error) {
	manifest, err := rgbGroupManifest(vouts)
	if err != nil || len(consignment) == 0 || len(consignment) > swire.MaxDirectMessageCiphertextSize-len(manifest) {
		return nil, ErrRGB11AddressMailbox
	}
	body := append(manifest, consignment...)
	encoded, err := encodeAccountMessagePayload(rgbGroupKind, id, body)
	// The existing account cipher prepends its standard GCM nonce (12 bytes)
	// and appends its standard GCM tag (16 bytes).
	if err != nil || len(encoded)+12+16 > swire.MaxDirectMessageCiphertextSize {
		return nil, fmt.Errorf("%w: RGB Direct group exceeds mailbox message limit", ErrRGB11AddressMailbox)
	}
	return body, nil
}

func setRGBGroups(batch []*rgb11wallet.PendingTransfer, groups [][]uint32) error {
	for _, vouts := range groups {
		first := &batch[vouts[0]-1].State
		id, err := rgbGroupMessageID(first.SenderAccountID, first.ReceiverAccountID, first.WitnessTxID, first.ConsignmentHash, vouts)
		if err != nil {
			return err
		}
		if _, err := rgbGroupBody(id, vouts, batch[vouts[0]-1].RecipientConsignment); err != nil {
			return err
		}
		for _, vout := range vouts {
			item := batch[vout-1]
			state := &item.State
			if item.ChannelSend != nil || state.TransportMode != RGB11AddressTransport ||
				state.RecipientVout != vout || state.SenderAccountID != first.SenderAccountID ||
				state.ReceiverAccountID != first.ReceiverAccountID || state.WitnessTxID != first.WitnessTxID ||
				state.ConsignmentHash != first.ConsignmentHash || state.ReceiveCapabilityHash != first.ReceiveCapabilityHash {
				return ErrRGB11Inconsistent
			}
			state.TransportMode, state.AddressMessageID = rgbGroupTransport, id
			state.RelayRecordKey, err = accountMessageKey(state.ReceiverAccountID, state.SenderAccountID, id)
			state.AckRecordKey = ""
			if err != nil {
				return err
			}
		}
	}
	return nil
}
