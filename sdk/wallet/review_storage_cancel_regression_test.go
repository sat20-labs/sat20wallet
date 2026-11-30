package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	dkvsindexer "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

// Hold a real ActiveSync response, not a now-cached config request.
type accountActiveSyncGateHTTP struct {
	*rgb11MemoryDKVSHTTP
	started, release chan struct{}
	match            func(dkvsindexer.ActiveSyncRequest) bool
	armed            atomic.Bool
}

func newAccountActiveSyncGateHTTP(base *rgb11MemoryDKVSHTTP, match func(dkvsindexer.ActiveSyncRequest) bool) *accountActiveSyncGateHTTP {
	return &accountActiveSyncGateHTTP{rgb11MemoryDKVSHTTP: base, started: make(chan struct{}), release: make(chan struct{}), match: match}
}

func (h *accountActiveSyncGateHTTP) SendDKVSPostContext(ctx context.Context, path string, body []byte) ([]byte, error) {
	raw, err := h.rgb11MemoryDKVSHTTP.SendDKVSPostContext(ctx, path, body)
	if err != nil || path != "/v3/dkvs/active/sync" || !h.armed.Load() {
		return raw, err
	}
	var request dkvsindexer.ActiveSyncRequest
	if json.Unmarshal(body, &request) == nil && h.match(request) && h.armed.CompareAndSwap(true, false) {
		close(h.started)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-h.release:
		}
	}
	return raw, nil
}

func TestReviewStorageCancelInvalidatesInflightConfirmation(t *testing.T) {
	oldChain := _chain
	_chain = "testnet"
	defer func() { _chain = oldChain }()

	for _, cancelBeforeReturn := range []bool{false, true} {
		name := "successful_confirmation_control"
		if cancelBeforeReturn {
			name = "cancel_before_policy_returns"
		}
		t.Run(name, func(t *testing.T) {
			var remote *accountActiveSyncGateHTTP
			manager, _, _ := newInactiveAccountGroup(t, accountRootWrapperTestMnemonic, "password",
				func(manager *Manager, base *rgb11MemoryDKVSHTTP) {
					remote = newAccountActiveSyncGateHTTP(base, func(req dkvsindexer.ActiveSyncRequest) bool { return req.PageSize == 1 })
					manager.http = remote
					manager.SetDKVSHttpClient(remote)
				})
			remote.armed.Store(true)
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(remote.release) }) }
			defer release()

			done := make(chan error, 1)
			go func() {
				_, err := manager.ConfirmAccountStorage(AccountStorageTemporary, 0)
				done <- err
			}()
			select {
			case <-remote.started:
			case err := <-done:
				t.Fatalf("confirmation did not reach the bound height response: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("confirmation did not reach the bound height response")
			}
			if cancelBeforeReturn {
				manager.CancelPendingAccountStorageAuthorization()
			}
			release()
			select {
			case err := <-done:
				if cancelBeforeReturn && !errors.Is(err, ErrAccountStorageAuthorizationMissing) {
					t.Errorf("cancelled confirmation must report invalid authorization, not success or a transport failure: %v", err)
				}
				if !cancelBeforeReturn && err != nil {
					t.Fatalf("successful control failed: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("confirmation did not finish after releasing the bound height response")
			}
			value, err := manager.PendingAccountStorageAuthorization()
			if cancelBeforeReturn {
				if !errors.Is(err, ErrAccountStorageAuthorizationMissing) || value != nil {
					t.Fatalf("late confirmation resurrected a cancelled authorization: value=%+v err=%v", value, err)
				}
			} else if err != nil || value == nil || value.ID == "" || value.Mode != AccountStorageTemporary {
				t.Fatalf("successful control did not retain authorization: value=%+v err=%v", value, err)
			}
		})
	}
}
