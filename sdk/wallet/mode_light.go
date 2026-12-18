//go:build wasm

package wallet

import (
	"fmt"
	"net/http"
	"time"

	db "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/internal/browserdb"
)

func NewKVDB(storageScope string) db.KVDB {
	return browserdb.New(storageScope)
}

func NewHTTPClient() HttpClient {
	var httpClient *http.Client

	// 在WASM环境中，使用默认的Transport
	httpClient = &http.Client{Timeout: 30 * time.Second}

	return &NetClient{Client: httpClient}
}

func LoadPassword(path string) (string, error) {
	return "", fmt.Errorf("not implemented")
}
