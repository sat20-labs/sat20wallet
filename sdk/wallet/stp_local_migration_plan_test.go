//go:build stp_local_migrate && !wasm && !badger && (darwin || linux)

package wallet

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"sort"
	"strings"

	"github.com/btcsuite/btcd/wire"
	db "github.com/sat20-labs/indexer/common"
	rgb "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/utils"
)

type migrateOwner struct {
	id     string
	main   *ChannelInDB
	backup *ChannelInDB
	source map[string][]byte
	rows   map[string][]byte
}

type migrateReport struct{ Convert, Compact, Other int }

func planLocalMigration(kv db.KVDB) (owners []*migrateOwner, report migrateReport, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			owners, err = nil, fmt.Errorf("malformed local migration input (%T)", recovered)
		}
	}()
	groups := make(map[string]*migrateOwner)
	for _, prefix := range []string{GetDBKeyPrefix() + DB_KEY_CHANNEL, GetDBKeyPrefix() + DB_KEY_BACKUP_CHANNEL} {
		if err := kv.BatchRead([]byte(prefix), false, func(key, raw []byte) error {
			id := strings.TrimPrefix(string(key), prefix)
			var c ChannelInDB
			var ref [32]byte
			if err := decodeLocalSTPChan(kv, raw, &c, &ref); err != nil || c.ChannelId != id || id == "" {
				return errors.New("cannot decode a local channel or backup under its exact key")
			}
			if !c.IsPrivateChannel() || (!canStoreRGBChan(&c) && !c.HasProtocolAsset(rgb.Protocol) && ref == ([32]byte{})) {
				report.Other++
				return nil
			}
			g := groups[id]
			if g == nil {
				g = &migrateOwner{id: id, source: make(map[string][]byte), rows: make(map[string][]byte)}
				groups[id] = g
			}
			if string(key) == GetChannelKey(id) {
				g.main = &c
			} else {
				g.backup = &c
			}
			g.source[string(key)] = bytes.Clone(raw)
			return nil
		}); err != nil {
			return nil, report, err
		}
	}
	ids := make([]string, 0, len(groups))
	for id := range groups {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		g := groups[id]
		ownerTag := sha256.Sum256([]byte(id))
		fail := func(e error) ([]*migrateOwner, migrateReport, error) {
			return nil, report, fmt.Errorf("owner %x: %w", ownerTag[:6], e)
		}
		if g.main == nil {
			return fail(errors.New("owner has no exact current RGB channel row"))
		}
		if err := checkMigrationLife(kv, g.main); err != nil {
			return fail(err)
		}
		for at, c := range []*ChannelInDB{g.main, g.backup} {
			key := GetChannelKey(id)
			if at != 0 {
				if c == nil {
					continue
				}
				key = GetChannelBackupKey(id)
				if !sameMigrateOwner(g.main, c) || c.FundingTime > g.main.FundingTime ||
					(c.FundingTime == g.main.FundingTime && c.CommitHeight > g.main.CommitHeight) {
					return fail(errors.New("local backup has foreign owner or exceeds the current channel"))
				}
			}
			if err := checkMigrateSnapshot(c); err != nil {
				return fail(err)
			}
			if bytes.HasPrefix(g.source[key], []byte(rgbSTPChannelDiskMagic)) {
				report.Compact++
				continue
			}
			value, stage, err := stageRGBChanDisk(kv, c)
			if err != nil {
				return fail(err)
			}
			probe := &migrateStage{rows: g.rows}
			if err := stage(probe); err != nil {
				return fail(err)
			}
			if err := probe.Put([]byte(key), value); err != nil {
				return fail(err)
			}
			var roundTrip ChannelInDB
			if err := decodeLocalSTPChan(migrateOverlay{kv, g.rows}, value, &roundTrip); err != nil ||
				!reflect.DeepEqual(c, &roundTrip) {
				return fail(errors.New("compact snapshot did not preserve its own exact fields, proof and signed transaction bytes"))
			}
			report.Convert++
		}
		if len(g.rows) != 0 {
			owners = append(owners, g)
		}
	}
	return owners, report, nil
}

func sameMigrateOwner(a, b *ChannelInDB) bool {
	return a.LocalWalletId == b.LocalWalletId && a.IsInitiator == b.IsInitiator &&
		bytes.Equal(a.RedeemScript, b.RedeemScript) && a.Address == b.Address &&
		a.ChannelId == b.ChannelId && bytes.Equal(a.PeerNodeId, b.PeerNodeId)
}

func checkMigrateSnapshot(c *ChannelInDB) error {
	if !canStoreRGBChan(c) || c.LocalWalletId <= 0 || c.FundingTime <= 0 || c.CommitHeight < 0 ||
		c.ChanPoint == nil || c.ChanPoint.OutPoint() == nil || c.GetLocalPubKey() == nil || c.GetRemotePubKey() == nil ||
		c.GetLocalPubKey().IsEqual(c.GetRemotePubKey()) {
		return errors.New("missing exact owner, signed funding generation or RGB custody")
	}
	a, b := c.GetLocalPubKey().SerializeCompressed(), c.GetRemotePubKey().SerializeCompressed()
	script, err := utils.GenMultiSigScript(a, b)
	addr, addressErr := GetP2WSHaddress(a, b)
	if err != nil || addressErr != nil || !bytes.Equal(c.RedeemScript, script) || addr != c.Address || addr != c.ChannelId {
		return errors.New("channel script, owner keys or network do not match")
	}
	if c.Status != CS_READY && c.Status != CS_CLOSED && c.Status != CS_CLOSED_FORCELY {
		return errors.New("cannot migrate a nonterminal channel or backup")
	}
	if len(c.PendingUtxos) != 0 || len(c.PendingUtxosL2) != 0 {
		return errors.New("channel snapshot has pending UTXOs")
	}
	if ok, updates := c.CheckDataWithCleanup(); !ok || updates {
		return errors.New("snapshot fails existing integrity checks or needs its own legacy cleanup")
	}
	if c.Status != CS_READY && (c.ClosingTx == nil || !c.ClosingTx.HasWitness()) {
		return errors.New("terminal snapshot has no exact signed close")
	}
	channel := &Channel{ChannelInDB: *c}
	if err := verifySTPParents(channel); err != nil {
		return errors.New("signed funding parents are incomplete")
	}
	inv, err := rgb.DecodeChannelInventory(c.AssetFunding[rgb.Protocol])
	if err != nil || len(inv.Sources) == 0 && len(inv.LastPackage) == 0 {
		return errors.New("missing valid RGB funding inventory")
	}
	active := make(map[string]*TxOutput)
	for asset, outputs := range c.FundingUtxos {
		if asset.Protocol != rgb.Protocol {
			continue
		}
		for _, out := range outputs {
			if out == nil || active[out.OutPointStr] != nil {
				return errors.New("invalid RGB funding output")
			}
			active[out.OutPointStr] = out
		}
	}
	for _, source := range inv.Sources {
		out := active[source.OutPoint]
		if out == nil || out.Value() != source.Value || !bytes.Equal(out.OutValue.PkScript, source.PkScript) ||
			!bytes.Equal(source.PkScript, c.GetChannelPkScript()) || out.GetAsset(&source.AssetName).Cmp(&source.Amount) != 0 {
			return errors.New("funding proof does not identify the exact typed channel output")
		}
		if _, err := source.RGB11Proof(); err != nil {
			return errors.New("malformed funding proof")
		}
		delete(active, source.OutPoint)
	}
	if len(active) != 0 {
		return errors.New("typed channel output has no RGB owner material")
	}
	if len(inv.LastPackage) != 0 {
		if err := checkMigrateProof(channel, nil, inv.LastPackage); err != nil {
			return err
		}
	}
	for _, commit := range []*ChannelCommitment{c.LocalCommitment, c.RemoteCommitment} {
		if commit == nil || commit.CommitTx == nil {
			return errors.New("missing signed commitment branch")
		}
		if len(inv.Sources) != 0 && len(commit.AssetProofs[rgb.Protocol]) == 0 {
			return errors.New("missing exact main commitment RGB proof")
		}
		if err := checkMigrateProofMap(channel, commit.CommitTx, commit.AssetProofs, commit.RecoveryProofs); err != nil {
			return err
		}
		for _, child := range commit.AuxiliaryRecovery {
			if child == nil || child.CommitTx == nil {
				return errors.New("unresolved commitment child")
			}
			if err := checkMigrateProofMap(channel, child.CommitTx, child.AssetProofs, child.RecoveryProofs); err != nil {
				return err
			}
		}
		for _, child := range commit.Others {
			if child == nil || child.CommitTx == nil {
				return errors.New("unresolved commitment sibling")
			}
			if err := checkMigrateProofMap(channel, child.CommitTx, child.AssetProofs, child.RecoveryProofs); err != nil {
				return err
			}
		}
	}
	fetcher := c.GetCommitmentPrefetchor()
	for _, prior := range append(cloneSTPBitcoinChain(c.FundingParents), c.LocalCommitment.PrevTxs...) {
		addTxOutputsToPrevFetcher(fetcher, prior)
	}
	tx := c.LocalCommitment.CommitTx.Copy()
	for _, input := range tx.TxIn {
		if input == nil || fetcher.FetchPrevOutput(input.PreviousOutPoint) == nil {
			return errors.New("local committed chain lacks an offline prevout")
		}
	}
	if err := VerifyTxWithChannel(channel, tx, fetcher, c.LocalCommitment.CommitSig); err != nil {
		return errors.New("local signed commitment could not be verified offline")
	}
	return checkMigrateProofMap(channel, c.ClosingTx, c.ClosingAssetProofs)
}

func checkMigrateProofMap(c *Channel, tx *wire.MsgTx, maps ...map[string][]byte) error {
	for i, m := range maps {
		if raw := m[rgb.Protocol]; len(raw) != 0 {
			// Recovery maps may name a distinct pre-authorized follow-up;
			// its exact bytes are compared via the hydrated owner round trip.
			expected := tx
			if i != 0 {
				expected = nil
			}
			if err := checkMigrateProof(c, expected, raw); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkMigrateProof(c *Channel, tx *wire.MsgTx, raw []byte) error {
	pkg, err := rgb.DecodeChannelPackage(raw)
	if err != nil || verifySTPRGB11PackageContext(c, pkg) != nil {
		return errors.New("RGB proof is not scoped to the channel, height and network")
	}
	terminal := pkg.Steps[len(pkg.Steps)-1]
	out := new(wire.MsgTx)
	r := bytes.NewReader(terminal.Tx)
	if err := out.Deserialize(r); err != nil || r.Len() != 0 || tx != nil && out.TxHash() != tx.TxHash() {
		return errors.New("RGB proof has no exact terminal transaction")
	}
	return nil
}

func checkMigrationLife(kv db.KVDB, c *ChannelInDB) error {
	if c.Status != CS_READY && c.Status != CS_CLOSED && c.Status != CS_CLOSED_FORCELY {
		return errors.New("current channel is not READY or fully closed")
	}
	// Validate/stage only existing history. No receipt, locker or emergency
	// broadcast record is changed by this tool.
	got, _, _, err := (&UtxoLocker{db: kv, network: L1_NETWORK_BITCOIN}).loadProtectedInputSources()
	if err != nil {
		return errors.New("durable Locker evidence is unreadable")
	}
	want := make(protectedInputSources)
	collectSTPChannelInputClaims(c).addOwner(want, GetChannelKey(c.ChannelId))
	for owner, points := range want {
		if !maps.Equal(points, got[owner]) {
			return errors.New("durable Locker evidence for the current owner is incomplete")
		}
	}
	if err := checkMigrateReservations(kv, c); err != nil {
		return err
	}
	if pending, err := (&Manager{db: kv}).inspectSTPReadyJournals(c); err != nil || pending {
		return errors.New("commitment recovery journal is unresolved or unverifiable")
	}
	if err := kv.BatchRead([]byte(GetDBKeyPrefix()+punishDonePrefix+c.ChannelId+"-"), false, func(k, v []byte) error {
		return errors.New("Watchtower settlement is unfinished")
	}); err != nil {
		return err
	}
	return kv.BatchRead([]byte(GetDBKeyPrefix()+DB_KEY_WT_PUNISHTX+c.ChannelId+"-"), false, func(k, v []byte) error {
		channelID, commit, err := ParsePunishTxKey(string(k))
		if err != nil || channelID != c.ChannelId {
			return errors.New("unrecognized Watchtower owner key")
		}
		signed, e := loadSTPPunishChain(kv, channelID, commit)
		proofs, f := loadSTPPunishRecord(kv, channelID, commit)
		if e != nil || f != nil || !equalSTPBitcoinChain(signed.Transactions, proofs.Transactions) {
			return errors.New("Watchtower signed remedy or owner leaves are incomplete")
		}
		for _, tx := range signed.Transactions {
			if tx == nil || !tx.HasWitness() {
				return errors.New("Watchtower remedy has no signed witness")
			}
		}
		return nil
	})
}

func checkMigrateReservations(kv db.KVDB, c *ChannelInDB) error {
	closed := c.Status != CS_READY
	checked := false
	for _, typ := range []string{RESV_TYPE_OPEN, RESV_TYPE_CLOSE, RESV_TYPE_PAYMENT, RESV_TYPE_SPLICING, RESV_TYPE_LOCALACTION} {
		prefix := []byte(GetDBKeyPrefix() + DB_KEY_RESV + typ + "-")
		if err := kv.BatchRead(prefix, false, func(k, raw []byte) error {
			row := newResvFromType(typ)
			if err := DecodeFromBytes(raw, row.GetStructInDB()); err != nil {
				return errors.New("potentially related local reservation is unreadable")
			}
			var id string
			switch data := row.GetStructInDB().(type) {
			case *FundingDataInDB:
				id = data.ChannelId
			case *PaymentDataInDB:
				id = data.ChannelId
			case *SplicingDataInDB:
				id = data.ChannelId
			case *ClosingDataInDB:
				id = data.ChannelId
				if closed && id == c.ChannelId && data.Id == c.UpdateTime && data.Status == RS_CLOSED {
					archive, err := (&Manager{db: kv}).readRGBCloseProof(c, data)
					if err != nil || data.CloseTx == nil || !equalSTPBitcoinTx(data.CloseTx, c.ClosingTx) ||
						len(archive) == 0 && len(c.ClosingAssetProofs[rgb.Protocol]) == 0 {
						return errors.New("terminal close archive or signed transaction is unavailable")
					}
					checked = true
				}
			case *LocalActionPerformData:
				if q, ok := data.ActionParam.(*LocalActionParam_Expand); ok {
					id = q.ChannelId
				}
			}
			if id == c.ChannelId && row.GetStatus() > RS_CLOSED {
				return errors.New("owner has an unfinished local reservation")
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if closed && !checked {
		return errors.New("terminal channel has no exact closed reservation")
	}
	return nil
}
