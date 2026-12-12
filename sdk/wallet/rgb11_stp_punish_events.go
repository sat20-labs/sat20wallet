package wallet

import (
	"context"
	"errors"
	"fmt"
	"strings"

	db "github.com/sat20-labs/indexer/common"
)

const punishDonePrefix = "stp-punish-broadcast-done-"

func punishDoneKey(channelID, commitID string) []byte {
	return []byte(GetDBKeyPrefix() + punishDonePrefix + channelID + "-" + commitID)
}

func (p *Manager) hasRGBPunishEvents() bool {
	found := false
	_ = p.db.BatchRead([]byte(GetDBKeyPrefix()+punishDonePrefix), false, func(_, _ []byte) error {
		found = true
		return errRGBPunishEventExists
	})
	return found
}

var errRGBPunishEventExists = errors.New("RGB punishment completion available")
var errRGBPunishWait = errors.New("asset punishment is awaiting confirmation")

// Only the shared BTC monitor runs this consumer; a successful Watchtower
// broadcast has already ended its retry worker. Legacy watched rows with
// embedded proofs remain available until the independent consumer finishes.
func (p *Manager) processRGBPunishEvents(ctx context.Context) {
	prefix := GetDBKeyPrefix() + punishDonePrefix
	type item struct {
		channel, parent string
		deferred        bool
	}
	var events []item
	if err := p.db.BatchRead([]byte(prefix), false, func(key, value []byte) error {
		channel, parent, ok := strings.Cut(strings.TrimPrefix(string(key), prefix), "-")
		if !ok || channel == "" || parent == "" || len(value) != 1 || (value[0] != 1 && value[0] != 2) {
			return fmt.Errorf("invalid punishment broadcast completion event")
		}
		events = append(events, item{channel, parent, value[0] == 1})
		return nil
	}); err != nil {
		Log.Warningf("read punishment completion events: %v", err)
		return
	}
	var notices []string
	for _, event := range events {
		if ctx.Err() != nil {
			break
		}
		if err := p.importPunishmentAssets(event.channel, event.parent); err != nil {
			if !errors.Is(err, errRGBPunishWait) {
				Log.Warningf("RGB punishment settlement deferred: %v", err)
			}
			continue
		}
		var terminal string
		if event.deferred {
			chain, err := loadSTPPunishChain(p.db, event.channel, event.parent)
			if err != nil {
				Log.Warningf("read completed punishment transaction: %v", err)
				continue
			}
			terminal = lastSafetyTxIdFromTxs(chain.Transactions)
		}
		if err := retireRGBPunishEvent(p.db, event.channel, event.parent); err != nil {
			Log.Warningf("settle punishment completion event: %v", err)
			continue
		}
		if terminal != "" {
			notices = append(notices, terminal)
		}
	}
	if len(notices) != 0 {
		// Like the existing Watchtower retry callback, release the managed
		// worker before invoking application callbacks that may call Stop.
		if stop, ok := p.beginAccountBackgroundTask(); ok {
			go func() {
				p.finishAccountBackgroundTask()
				select {
				case <-stop:
					return
				default:
				}
				for _, id := range notices {
					p.SendMessageToUpper(MSG_CHANNEL_PUNISHED, id)
				}
			}()
		}
	}
}

func retireRGBPunishEvent(kv db.KVDB, channelID, commitID string) error {
	batch, err := NewAtomicWriteBatch(kv)
	if err != nil {
		return err
	}
	defer batch.Close()
	if err := batch.Delete([]byte(GetPunishTxKey(channelID, commitID))); err != nil {
		return err
	}
	if err := batch.Delete(punishDoneKey(channelID, commitID)); err != nil {
		return err
	}
	return batch.Flush()
}
