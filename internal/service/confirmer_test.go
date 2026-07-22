package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fractal-proof-publisher/internal/bitcoinrpc"
	"fractal-proof-publisher/internal/config"
	"fractal-proof-publisher/internal/feeapi"
	"fractal-proof-publisher/internal/keys"
	"fractal-proof-publisher/internal/model"
	"fractal-proof-publisher/internal/stateapi"
	"fractal-proof-publisher/internal/store"

	"github.com/btcsuite/btcd/chaincfg"
)

func TestConfirmProveWritesRevealAuditContext(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "confirm-prove-reveal.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	ctx := context.Background()
	height := uint64(100)
	messageID, err := s.CreateMessage(ctx, "prove", "payload", &height, "100:1")
	if err != nil {
		t.Fatalf("CreateMessage() error = %v", err)
	}
	if err := s.MarkMessageSignedWithReveal(ctx, messageID, "01000000000000000000", "02000000000000000000", "revealtxid"); err != nil {
		t.Fatalf("MarkMessageSignedWithReveal() error = %v", err)
	}
	if err := s.MarkMessageBroadcasted(ctx, messageID, "committxid"); err != nil {
		t.Fatalf("MarkMessageBroadcasted() error = %v", err)
	}
	if err := s.SetChainState(ctx, "last_scanned_height", "100"); err != nil {
		t.Fatalf("SetChainState() error = %v", err)
	}

	rpcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "getblockhash":
			_, _ = w.Write([]byte(`{"result":"blockhash","error":null}`))
		case "getblock":
			_, _ = w.Write([]byte(`{"result":{"hash":"blockhash","height":100,"confirmations":1,"version":539361536,"tx":["committxid"]},"error":null}`))
		case "sendrawtransaction":
			_, _ = w.Write([]byte(`{"result":"revealtxid","error":null}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer rpcServer.Close()

	engine := Engine{Store: s, RPC: bitcoinrpc.New(rpcServer.URL, "", "")}
	if err := engine.ConfirmOnce(ctx); err != nil {
		t.Fatalf("ConfirmOnce() error = %v", err)
	}

	attempts, err := s.ListBroadcastAttemptsByMessage(ctx, messageID)
	if err != nil {
		t.Fatalf("ListBroadcastAttemptsByMessage() error = %v", err)
	}
	if len(attempts) != 0 {
		t.Fatalf("broadcast attempts = %d, want 0 on successful reveal broadcast", len(attempts))
	}

	message, err := s.GetMessage(ctx, messageID)
	if err != nil {
		t.Fatalf("GetMessage() error = %v", err)
	}
	if message.Status != model.MessageStatusDone {
		t.Fatalf("message status = %q, want %q", message.Status, model.MessageStatusDone)
	}
	if message.RevealTxID != "revealtxid" {
		t.Fatalf("reveal txid = %q, want revealtxid", message.RevealTxID)
	}
	if message.RevealConfirmHeight != height {
		t.Fatalf("reveal confirm height = %d, want %d", message.RevealConfirmHeight, height)
	}
}

func TestProgressOnceBlocksLaterProvesAndBacksOffAfterFailures(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "progress-prove-backoff.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	ctx := context.Background()
	firstHeight := uint64(100)
	secondHeight := uint64(101)
	if _, err := s.CreateMessage(ctx, model.MessageTypeProve, "payload-1", &firstHeight, "100:1"); err != nil {
		t.Fatalf("CreateMessage(first) error = %v", err)
	}
	if _, err := s.CreateMessage(ctx, model.MessageTypeProve, "payload-2", &secondHeight, "100:1"); err != nil {
		t.Fatalf("CreateMessage(second) error = %v", err)
	}

	var availableUTXORequests int
	unisatServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/available-utxo-data") {
			availableUTXORequests++
			http.Error(w, `{"code":-2005,"msg":"exceeds rate limit","data":null}`, http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer unisatServer.Close()

	engine := Engine{
		Store:         s,
		UnisatOpenAPI: NewUnisatOpenAPIClient(unisatServer.URL, "", time.Second),
		Config: config.Config{
			Runtime: config.RuntimeConfig{Mode: "unisat_open_api"},
			Signing: config.SigningConfig{ChangeAddress: "bc1q5frpw95scqqugqfxqtsdf5970k0apx63yju6xx"},
		},
	}

	for i := 0; i < progressRetryThreshold; i++ {
		if err := engine.ProgressOnce(ctx); err != nil {
			t.Fatalf("ProgressOnce() attempt %d error = %v", i+1, err)
		}
	}
	if availableUTXORequests != progressRetryThreshold {
		t.Fatalf("available UTXO requests after failures = %d, want %d", availableUTXORequests, progressRetryThreshold)
	}

	if err := engine.ProgressOnce(ctx); err != nil {
		t.Fatalf("ProgressOnce() backoff attempt error = %v", err)
	}
	if availableUTXORequests != progressRetryThreshold {
		t.Fatalf("available UTXO requests during backoff = %d, want %d", availableUTXORequests, progressRetryThreshold)
	}
}

func TestConfirmOnceUpdatesRegisterIndexerIDAfterRevealConfirmation(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "confirm.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	ctx := context.Background()
	messageID, err := s.CreateMessage(ctx, "register", "fip101,1,register_indexer,100,bc1...,name", nil, "")
	if err != nil {
		t.Fatalf("CreateMessage() error = %v", err)
	}
	if err := s.MarkMessageSignedWithReveal(ctx, messageID, "abcd", "ef01", "revealtxid"); err != nil {
		t.Fatalf("MarkMessageSignedWithReveal() error = %v", err)
	}
	if err := s.MarkMessageBroadcasted(ctx, messageID, "deadbeef"); err != nil {
		t.Fatalf("MarkMessageBroadcasted() error = %v", err)
	}
	if err := s.SetChainState(ctx, "last_scanned_height", "100"); err != nil {
		t.Fatalf("SetChainState() error = %v", err)
	}

	rpcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "getblockhash":
			if len(req.Params) == 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			switch int(req.Params[0].(float64)) {
			case 100:
				_, _ = w.Write([]byte(`{"result":"blockhash100","error":null}`))
			case 101:
				_, _ = w.Write([]byte(`{"result":"blockhash101","error":null}`))
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		case "getblock":
			if len(req.Params) == 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			switch req.Params[0].(string) {
			case "blockhash100":
				_, _ = w.Write([]byte(`{"result":{"hash":"blockhash100","height":100,"confirmations":2,"version":539361536,"tx":["deadbeef"]},"error":null}`))
			case "blockhash101":
				_, _ = w.Write([]byte(`{"result":{"hash":"blockhash101","height":101,"confirmations":1,"version":539361536,"tx":["revealtxid"]},"error":null}`))
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		case "sendrawtransaction":
			_, _ = w.Write([]byte(`{"result":"revealtxid","error":null}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer rpcServer.Close()

	keyMaterial, err := keys.Load("", "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	changeAddr, err := keyMaterial.Address(&chaincfg.MainNetParams, "p2wpkh")
	if err != nil {
		t.Fatalf("Address() error = %v", err)
	}

	engine := Engine{
		Store:       s,
		RPC:         bitcoinrpc.New(rpcServer.URL, "", ""),
		FeeAPI:      feeapi.New(rpcServer.URL, time.Second),
		StateAPI:    stateapi.New(rpcServer.URL, "", time.Second, ""),
		Config:      config.Config{Signing: config.SigningConfig{ChangeAddress: changeAddr}},
		KeyMaterial: keyMaterial,
	}

	if err := engine.ConfirmOnce(ctx); err != nil {
		t.Fatalf("ConfirmOnce() error = %v", err)
	}
	if err := s.SetChainState(ctx, "last_scanned_height", "101"); err != nil {
		t.Fatalf("SetChainState() second error = %v", err)
	}
	if err := engine.ConfirmOnce(ctx); err != nil {
		t.Fatalf("ConfirmOnce() second error = %v", err)
	}

	indexerID, err := s.GetChainState(ctx, "indexer_id")
	if err != nil {
		t.Fatalf("GetChainState() error = %v", err)
	}
	if indexerID != "101:0" {
		t.Fatalf("indexer_id = %q, want 101:0", indexerID)
	}
	message, err := s.GetMessage(ctx, messageID)
	if err != nil {
		t.Fatalf("GetMessage() error = %v", err)
	}
	if message.IndexerID != "101:0" {
		t.Fatalf("message indexer_id = %q, want 101:0", message.IndexerID)
	}
	if message.RelatedHeight != 101 {
		t.Fatalf("message related_height = %d, want 101", message.RelatedHeight)
	}
	if message.Status != model.MessageStatusDone {
		t.Fatalf("message status = %q, want %q", message.Status, model.MessageStatusDone)
	}
}

func TestConfirmOnceFindsRegisterRevealWhenLastScannedAdvancedPastReorgWindow(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "confirm-register-reveal-backfill.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	ctx := context.Background()
	messageID, err := s.CreateMessage(ctx, "register", "fip101,1,register_indexer,100,bc1...,name", nil, "")
	if err != nil {
		t.Fatalf("CreateMessage() error = %v", err)
	}
	if err := s.MarkMessageSignedWithReveal(ctx, messageID, "abcd", "ef01", "revealtxid"); err != nil {
		t.Fatalf("MarkMessageSignedWithReveal() error = %v", err)
	}
	if err := s.MarkMessageBroadcasted(ctx, messageID, "deadbeef"); err != nil {
		t.Fatalf("MarkMessageBroadcasted() error = %v", err)
	}
	if err := s.MarkMessageConfirmed(ctx, messageID, 0); err != nil {
		t.Fatalf("MarkMessageConfirmed() error = %v", err)
	}
	if err := s.MarkRevealBroadcasted(ctx, messageID, "revealtxid"); err != nil {
		t.Fatalf("MarkRevealBroadcasted() error = %v", err)
	}
	if err := s.SetChainState(ctx, "last_scanned_height", "120"); err != nil {
		t.Fatalf("SetChainState() error = %v", err)
	}

	rpcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "getblockhash":
			if len(req.Params) == 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			height := int(req.Params[0].(float64))
			_, _ = w.Write([]byte(fmt.Sprintf(`{"result":"blockhash%d","error":null}`, height)))
		case "getblock":
			if len(req.Params) == 0 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			blockHash := req.Params[0].(string)
			if blockHash == "blockhash101" {
				_, _ = w.Write([]byte(`{"result":{"hash":"blockhash101","height":101,"confirmations":20,"version":539361536,"tx":["revealtxid"]},"error":null}`))
				return
			}
			_, _ = w.Write([]byte(fmt.Sprintf(`{"result":{"hash":"%s","height":0,"confirmations":20,"version":539361536,"tx":[]},"error":null}`, blockHash)))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer rpcServer.Close()

	engine := Engine{
		Store: s,
		RPC:   bitcoinrpc.New(rpcServer.URL, "", ""),
		Config: config.Config{Scan: config.ScanConfig{
			StartHeight:   100,
			MaxReorgDepth: 6,
		}},
	}

	if err := engine.ConfirmOnce(ctx); err != nil {
		t.Fatalf("ConfirmOnce() error = %v", err)
	}

	indexerID, err := s.GetChainState(ctx, "indexer_id")
	if err != nil {
		t.Fatalf("GetChainState(indexer_id) error = %v", err)
	}
	if indexerID != "101:0" {
		t.Fatalf("indexer_id = %q, want 101:0", indexerID)
	}
	message, err := s.GetMessage(ctx, messageID)
	if err != nil {
		t.Fatalf("GetMessage() error = %v", err)
	}
	if message.Status != model.MessageStatusDone {
		t.Fatalf("message status = %q, want %q", message.Status, model.MessageStatusDone)
	}
	if message.RelatedHeight != 101 {
		t.Fatalf("message related_height = %d, want 101", message.RelatedHeight)
	}
}

func TestConfirmOncePromotesPendingChangeUTXO(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "confirm-change.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	ctx := context.Background()
	height := uint64(100)
	messageID, err := s.CreateMessage(ctx, model.MessageTypeProve, "payload", &height, "100:1")
	if err != nil {
		t.Fatalf("CreateMessage() error = %v", err)
	}
	if err := s.MarkMessageSigned(ctx, messageID, "abcd"); err != nil {
		t.Fatalf("MarkMessageSigned() error = %v", err)
	}
	if err := s.MarkMessageBroadcasted(ctx, messageID, "deadbeef"); err != nil {
		t.Fatalf("MarkMessageBroadcasted() error = %v", err)
	}
	if err := s.MarkMessageConfirmed(ctx, messageID, height); err != nil {
		t.Fatalf("MarkMessageConfirmed() error = %v", err)
	}
	if err := s.MarkMessageSignedWithReveal(ctx, messageID, "abcd", "beadfeed", "revealtxid"); err != nil {
		t.Fatalf("MarkMessageSignedWithReveal() error = %v", err)
	}
	if err := s.MarkRevealBroadcasted(ctx, messageID, "revealtxid"); err != nil {
		t.Fatalf("MarkRevealBroadcasted() error = %v", err)
	}
	if err := s.InsertChangeUTXO(ctx, messageID, model.UTXO{
		TxID:         "revealtxid",
		Vout:         1,
		AmountSat:    1234,
		Address:      "bc1ptest",
		ScriptPubKey: "5120abcd",
		AddressType:  "p2tr",
		Status:       model.UTXOStatusPending,
		Source:       model.UTXOSourceChange,
	}); err != nil {
		t.Fatalf("InsertChangeUTXO() error = %v", err)
	}
	if err := s.SetChainState(ctx, "last_scanned_height", "101"); err != nil {
		t.Fatalf("SetChainState() error = %v", err)
	}

	rpcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "getblockhash":
			_, _ = w.Write([]byte(`{"result":"blockhash101","error":null}`))
		case "getblock":
			_, _ = w.Write([]byte(`{"result":{"hash":"blockhash101","height":101,"confirmations":1,"version":539361536,"tx":["revealtxid"]},"error":null}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer rpcServer.Close()

	engine := Engine{
		Store:  s,
		RPC:    bitcoinrpc.New(rpcServer.URL, "", ""),
		Config: config.Config{Scan: config.ScanConfig{MaxReorgDepth: 6}},
	}
	if err := engine.ConfirmOnce(ctx); err != nil {
		t.Fatalf("ConfirmOnce() error = %v", err)
	}

	available, err := s.ListAvailableUTXOs(ctx)
	if err != nil {
		t.Fatalf("ListAvailableUTXOs() error = %v", err)
	}
	if len(available) != 1 {
		t.Fatalf("available change utxo count = %d, want 1", len(available))
	}
	if available[0].TxID != "revealtxid" {
		t.Fatalf("available change txid = %q, want revealtxid", available[0].TxID)
	}
}

func TestConfirmOnceDoesNotPromoteRevealChangeOnCommitConfirmation(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "confirm-reveal-change-waits.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	ctx := context.Background()
	height := uint64(100)
	messageID, err := s.CreateMessage(ctx, model.MessageTypeProve, "payload", &height, "100:1")
	if err != nil {
		t.Fatalf("CreateMessage() error = %v", err)
	}
	if err := s.MarkMessageSignedWithReveal(ctx, messageID, "commitraw", "revealraw", "revealtxid"); err != nil {
		t.Fatalf("MarkMessageSignedWithReveal() error = %v", err)
	}
	if err := s.MarkMessageBroadcasted(ctx, messageID, "committxid"); err != nil {
		t.Fatalf("MarkMessageBroadcasted() error = %v", err)
	}
	if err := s.InsertChangeUTXO(ctx, messageID, model.UTXO{
		TxID:         "revealtxid",
		Vout:         1,
		AmountSat:    1234,
		Address:      "bc1ptest",
		ScriptPubKey: "5120abcd",
		AddressType:  "p2tr",
		Status:       model.UTXOStatusPending,
		Source:       model.UTXOSourceChange,
	}); err != nil {
		t.Fatalf("InsertChangeUTXO() error = %v", err)
	}
	if err := s.SetChainState(ctx, "last_scanned_height", "100"); err != nil {
		t.Fatalf("SetChainState() error = %v", err)
	}

	rpcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "getblockhash":
			_, _ = w.Write([]byte(`{"result":"blockhash100","error":null}`))
		case "getblock":
			_, _ = w.Write([]byte(`{"result":{"hash":"blockhash100","height":100,"confirmations":1,"version":539361536,"tx":["committxid"]},"error":null}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer rpcServer.Close()

	engine := Engine{
		Store:  s,
		RPC:    bitcoinrpc.New(rpcServer.URL, "", ""),
		Config: config.Config{Scan: config.ScanConfig{MaxReorgDepth: 6}},
	}
	if err := engine.ConfirmOnce(ctx); err != nil {
		t.Fatalf("ConfirmOnce() error = %v", err)
	}

	available, err := s.ListAvailableUTXOs(ctx)
	if err != nil {
		t.Fatalf("ListAvailableUTXOs() error = %v", err)
	}
	if len(available) != 0 {
		t.Fatalf("available change utxo count = %d, want 0 before reveal confirmation", len(available))
	}
	var status string
	if err := s.DB.QueryRowContext(ctx, `SELECT status FROM utxos WHERE txid = ? AND vout = ?`, "revealtxid", 1).Scan(&status); err != nil {
		t.Fatalf("query reveal change status error = %v", err)
	}
	if status != string(model.UTXOStatusPending) {
		t.Fatalf("reveal change status = %q, want %q", status, model.UTXOStatusPending)
	}
}

func TestConfirmOnceSkipsWaitingForConfirmationInUnisatMode(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "unisat-confirm.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	ctx := context.Background()
	height := uint64(100)
	messageID, err := s.CreateMessage(ctx, model.MessageTypeProve, "payload", &height, "100:1")
	if err != nil {
		t.Fatalf("CreateMessage() error = %v", err)
	}
	if err := s.MarkMessageSignedWithReveal(ctx, messageID, "abcd", "ef01", "revealtxid"); err != nil {
		t.Fatalf("MarkMessageSignedWithReveal() error = %v", err)
	}
	if err := s.MarkMessageBroadcasted(ctx, messageID, "committxid"); err != nil {
		t.Fatalf("MarkMessageBroadcasted() error = %v", err)
	}

	unisatServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/indexer/local_pushtx":
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":"revealtxid"}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/indexer/tx/"):
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{"txid":"revealtxid"}}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer unisatServer.Close()

	engine := Engine{
		Store:         s,
		UnisatOpenAPI: NewUnisatOpenAPIClient(unisatServer.URL, "test-key", time.Second),
		Config:        config.Config{Runtime: config.RuntimeConfig{Mode: "unisat_open_api"}},
	}
	if err := engine.ConfirmOnce(ctx); err != nil {
		t.Fatalf("ConfirmOnce() error = %v", err)
	}

	message, err := s.GetMessage(ctx, messageID)
	if err != nil {
		t.Fatalf("GetMessage() error = %v", err)
	}
	if message.Status != model.MessageStatusDone {
		t.Fatalf("message status = %q, want %q", message.Status, model.MessageStatusDone)
	}
}

func TestConfirmOnceSkipsUnisatCommitVisibilityBeforeReveal(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "unisat-commit-wait.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	ctx := context.Background()
	height := uint64(100)
	messageID, err := s.CreateMessage(ctx, model.MessageTypeProve, "payload", &height, "100:1")
	if err != nil {
		t.Fatalf("CreateMessage() error = %v", err)
	}
	if err := s.MarkMessageSignedWithReveal(ctx, messageID, "abcd", "ef01", "revealtxid"); err != nil {
		t.Fatalf("MarkMessageSignedWithReveal() error = %v", err)
	}
	if err := s.MarkMessageBroadcasted(ctx, messageID, "committxid"); err != nil {
		t.Fatalf("MarkMessageBroadcasted() error = %v", err)
	}

	var revealPushCount int
	unisatServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/indexer/tx/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/indexer/local_pushtx":
			revealPushCount++
			w.WriteHeader(http.StatusBadRequest)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer unisatServer.Close()

	engine := Engine{
		Store:         s,
		UnisatOpenAPI: NewUnisatOpenAPIClient(unisatServer.URL, "test-key", time.Second),
		Config:        config.Config{Runtime: config.RuntimeConfig{Mode: "unisat_open_api"}},
	}
	if err := engine.ConfirmOnce(ctx); err != nil {
		t.Fatalf("ConfirmOnce() error = %v", err)
	}

	message, err := s.GetMessage(ctx, messageID)
	if err != nil {
		t.Fatalf("GetMessage() error = %v", err)
	}
	if message.Status != model.MessageStatusCommitConfirmed {
		t.Fatalf("message status = %q, want %q", message.Status, model.MessageStatusCommitConfirmed)
	}
	if message.RevealBroadcastAt != "" {
		t.Fatalf("reveal broadcast at = %q, want empty", message.RevealBroadcastAt)
	}
	if revealPushCount != 1 {
		t.Fatalf("reveal push count = %d, want 1", revealPushCount)
	}
}

func TestConfirmOnceMarksRevealDoneWhenUnisatTxVisibilityIsSkipped(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "unisat-reveal-wait.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	ctx := context.Background()
	height := uint64(100)
	messageID, err := s.CreateMessage(ctx, model.MessageTypeProve, "payload", &height, "100:1")
	if err != nil {
		t.Fatalf("CreateMessage() error = %v", err)
	}
	if err := s.MarkMessageSignedWithReveal(ctx, messageID, "abcd", "ef01", "revealtxid"); err != nil {
		t.Fatalf("MarkMessageSignedWithReveal() error = %v", err)
	}
	if err := s.MarkMessageBroadcasted(ctx, messageID, "committxid"); err != nil {
		t.Fatalf("MarkMessageBroadcasted() error = %v", err)
	}
	if err := s.MarkMessageConfirmed(ctx, messageID, height); err != nil {
		t.Fatalf("MarkMessageConfirmed() error = %v", err)
	}
	if err := s.MarkRevealBroadcasted(ctx, messageID, "revealtxid"); err != nil {
		t.Fatalf("MarkRevealBroadcasted() error = %v", err)
	}

	var pushCount int
	unisatServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/indexer/tx/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/indexer/local_pushtx":
			pushCount++
			_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":null}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer unisatServer.Close()

	engine := Engine{
		Store:         s,
		UnisatOpenAPI: NewUnisatOpenAPIClient(unisatServer.URL, "test-key", time.Second),
		Config:        config.Config{Runtime: config.RuntimeConfig{Mode: "unisat_open_api"}},
	}
	if err := engine.ConfirmOnce(ctx); err != nil {
		t.Fatalf("ConfirmOnce() error = %v", err)
	}

	message, err := s.GetMessage(ctx, messageID)
	if err != nil {
		t.Fatalf("GetMessage() error = %v", err)
	}
	if message.Status != model.MessageStatusDone {
		t.Fatalf("message status = %q, want %q", message.Status, model.MessageStatusDone)
	}
	if pushCount != 0 {
		t.Fatalf("push count = %d, want 0", pushCount)
	}
}

func TestConfirmOnceRollsBackToCommitSignedWhenRevealBroadcastInputsMissingInUnisatMode(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "unisat-reveal-rollback.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	ctx := context.Background()
	height := uint64(100)
	messageID, err := s.CreateMessage(ctx, model.MessageTypeProve, "payload", &height, "100:1")
	if err != nil {
		t.Fatalf("CreateMessage() error = %v", err)
	}
	if err := s.MarkMessageSignedWithReveal(ctx, messageID, "commit-hex", "reveal-hex", "revealtxid"); err != nil {
		t.Fatalf("MarkMessageSignedWithReveal() error = %v", err)
	}
	if err := s.MarkMessageBroadcasted(ctx, messageID, "committxid"); err != nil {
		t.Fatalf("MarkMessageBroadcasted() error = %v", err)
	}
	if err := s.MarkMessageConfirmed(ctx, messageID, height); err != nil {
		t.Fatalf("MarkMessageConfirmed() error = %v", err)
	}

	var revealPushCount int
	var commitPushCount int
	unisatServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/indexer/local_pushtx":
			var req struct {
				TxHex string `json:"txHex"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			switch req.TxHex {
			case "reveal-hex":
				revealPushCount++
				_, _ = w.Write([]byte(`{"code":-1,"msg":"commit_broadcast_failed err=bad-txns-inputs-missingorspent","data":null}`))
			case "commit-hex":
				commitPushCount++
				_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":null}`))
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/indexer/tx/"):
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer unisatServer.Close()

	engine := Engine{
		Store:         s,
		UnisatOpenAPI: NewUnisatOpenAPIClient(unisatServer.URL, "test-key", time.Second),
		Config:        config.Config{Runtime: config.RuntimeConfig{Mode: "unisat_open_api"}},
	}

	if err := engine.ConfirmOnce(ctx); err != nil {
		t.Fatalf("ConfirmOnce() first error = %v", err)
	}
	if revealPushCount != 1 {
		t.Fatalf("reveal push count = %d, want 1", revealPushCount)
	}
	if commitPushCount != 0 {
		t.Fatalf("commit push count after rollback round = %d, want 0", commitPushCount)
	}

	message, err := s.GetMessage(ctx, messageID)
	if err != nil {
		t.Fatalf("GetMessage() after rollback error = %v", err)
	}
	if message.Status != model.MessageStatusCommitSigned {
		t.Fatalf("message status after rollback = %q, want %q", message.Status, model.MessageStatusCommitSigned)
	}
	if message.TxID != "" {
		t.Fatalf("message txid after rollback = %q, want empty", message.TxID)
	}
	if message.ConfirmHeight != 0 {
		t.Fatalf("message confirm height after rollback = %d, want 0", message.ConfirmHeight)
	}

	if err := engine.ConfirmOnce(ctx); err != nil {
		t.Fatalf("ConfirmOnce() second error = %v", err)
	}
	if commitPushCount != 1 {
		t.Fatalf("commit push count after retry = %d, want 1", commitPushCount)
	}
}

func TestRefreshSuspectUTXOsRestoresAvailableAndInvalidatesExpired(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "suspect-utxos.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	ctx := context.Background()
	availableTxID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	expiredTxID := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, txid := range []string{availableTxID, expiredTxID} {
		if err := s.InsertAvailableUTXO(ctx, model.UTXO{TxID: txid, Vout: 0, AmountSat: 1000, Address: "addr", ScriptPubKey: "0014", AddressType: "p2wpkh", Status: model.UTXOStatusSuspect, Source: model.UTXOSourceConfig}); err != nil {
			t.Fatalf("InsertAvailableUTXO() error = %v", err)
		}
	}
	oldTime := time.Now().UTC().Add(-31 * time.Minute).Format(time.RFC3339)
	if _, err := s.DB.ExecContext(ctx, `UPDATE utxos SET updated_at = ? WHERE txid = ?`, oldTime, expiredTxID); err != nil {
		t.Fatalf("age suspect utxo: %v", err)
	}

	rpcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Method != "gettxout" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Params[0] == availableTxID {
			_, _ = w.Write([]byte(`{"result":{"confirmations":1,"value":0.00001000,"scriptPubKey":{"hex":"0014","address":"addr","type":"witness_v0_keyhash"},"coinbase":false},"error":null}`))
			return
		}
		_, _ = w.Write([]byte(`{"result":null,"error":null}`))
	}))
	defer rpcServer.Close()

	engine := Engine{Store: s, RPC: bitcoinrpc.New(rpcServer.URL, "", "")}
	if err := engine.RefreshSuspectUTXOs(ctx); err != nil {
		t.Fatalf("RefreshSuspectUTXOs() error = %v", err)
	}

	var availableStatus, expiredStatus string
	if err := s.DB.QueryRowContext(ctx, `SELECT status FROM utxos WHERE txid = ?`, availableTxID).Scan(&availableStatus); err != nil {
		t.Fatalf("query available status: %v", err)
	}
	if err := s.DB.QueryRowContext(ctx, `SELECT status FROM utxos WHERE txid = ?`, expiredTxID).Scan(&expiredStatus); err != nil {
		t.Fatalf("query expired status: %v", err)
	}
	if availableStatus != string(model.UTXOStatusAvailable) {
		t.Fatalf("available status = %q, want %q", availableStatus, model.UTXOStatusAvailable)
	}
	if expiredStatus != string(model.UTXOStatusInvalid) {
		t.Fatalf("expired status = %q, want %q", expiredStatus, model.UTXOStatusInvalid)
	}
}

func TestConfirmOnceRebuildsWhenCommitBroadcastInputsMissing(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "commit-rebuild.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	ctx := context.Background()
	height := uint64(100)
	messageID, err := s.CreateMessage(ctx, model.MessageTypeProve, "payload", &height, "100:1")
	if err != nil {
		t.Fatalf("CreateMessage() error = %v", err)
	}
	if err := s.MarkMessageSignedWithReveal(ctx, messageID, "commit-hex", "reveal-hex", "revealtxid"); err != nil {
		t.Fatalf("MarkMessageSignedWithReveal() error = %v", err)
	}
	reservedTxID := "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	if err := s.InsertAvailableUTXO(ctx, model.UTXO{TxID: reservedTxID, Vout: 0, AmountSat: 1000, Address: "addr", ScriptPubKey: "0014", AddressType: "p2wpkh"}); err != nil {
		t.Fatalf("InsertAvailableUTXO() error = %v", err)
	}
	if err := s.ReserveUTXOs(ctx, messageID, []model.UTXO{{TxID: reservedTxID, Vout: 0}}); err != nil {
		t.Fatalf("ReserveUTXOs() error = %v", err)
	}

	var commitPushCount int
	unisatServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/indexer/local_pushtx":
			commitPushCount++
			_, _ = w.Write([]byte(`{"code":-1,"msg":"commit_broadcast_failed err=bad-txns-inputs-missingorspent","data":null}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer unisatServer.Close()

	engine := Engine{
		Store:         s,
		UnisatOpenAPI: NewUnisatOpenAPIClient(unisatServer.URL, "test-key", time.Second),
		Config:        config.Config{Runtime: config.RuntimeConfig{Mode: "unisat_open_api"}},
	}

	if err := engine.ConfirmOnce(ctx); err != nil {
		t.Fatalf("ConfirmOnce() error = %v", err)
	}
	if commitPushCount != 1 {
		t.Fatalf("commit push count = %d, want 1", commitPushCount)
	}

	message, err := s.GetMessage(ctx, messageID)
	if err != nil {
		t.Fatalf("GetMessage() after rebuild error = %v", err)
	}
	if message.Status != model.MessageStatusBuilding {
		t.Fatalf("message status after rebuild = %q, want %q", message.Status, model.MessageStatusBuilding)
	}
	if message.TxID != "" {
		t.Fatalf("message txid after rebuild = %q, want empty", message.TxID)
	}
	if message.RawTxHex != "" {
		t.Fatalf("message raw tx after rebuild = %q, want empty", message.RawTxHex)
	}
	if message.RevealTxID != "" {
		t.Fatalf("message reveal txid after rebuild = %q, want empty", message.RevealTxID)
	}
	if message.RevealRawTxHex != "" {
		t.Fatalf("message reveal raw tx after rebuild = %q, want empty", message.RevealRawTxHex)
	}
	var utxoStatus string
	if err := s.DB.QueryRowContext(ctx, `SELECT status FROM utxos WHERE txid = ? AND vout = ?`, reservedTxID, 0).Scan(&utxoStatus); err != nil {
		t.Fatalf("query reserved utxo status: %v", err)
	}
	if utxoStatus != string(model.UTXOStatusSuspect) {
		t.Fatalf("reserved utxo status = %q, want %q", utxoStatus, model.UTXOStatusSuspect)
	}
}

func TestConfirmOnceTreatsCommitOutputsAlreadyInUTXOSetAsBroadcasted(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "commit-already-utxo.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	ctx := context.Background()
	height := uint64(100)
	messageID, err := s.CreateMessage(ctx, model.MessageTypeProve, "payload", &height, "100:1")
	if err != nil {
		t.Fatalf("CreateMessage() error = %v", err)
	}
	if err := s.MarkMessageSignedWithReveal(ctx, messageID, "commit-hex", "reveal-hex", "revealtxid"); err != nil {
		t.Fatalf("MarkMessageSignedWithReveal() error = %v", err)
	}

	var commitPushCount int
	unisatServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/indexer/local_pushtx":
			var req struct {
				TxHex string `json:"txHex"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			switch req.TxHex {
			case "commit-hex":
				commitPushCount++
				_, _ = w.Write([]byte(`{"code":-1,"msg":"Transaction outputs already in utxo set","data":null}`))
			case "reveal-hex":
				_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":null}`))
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer unisatServer.Close()

	engine := Engine{
		Store:         s,
		UnisatOpenAPI: NewUnisatOpenAPIClient(unisatServer.URL, "test-key", time.Second),
		Config:        config.Config{Runtime: config.RuntimeConfig{Mode: "unisat_open_api"}},
	}

	if err := engine.ConfirmOnce(ctx); err != nil {
		t.Fatalf("ConfirmOnce() error = %v", err)
	}
	if commitPushCount != 1 {
		t.Fatalf("commit push count = %d, want 1", commitPushCount)
	}

	message, err := s.GetMessage(ctx, messageID)
	if err != nil {
		t.Fatalf("GetMessage() error = %v", err)
	}
	if message.Status != model.MessageStatusDone {
		t.Fatalf("message status = %q, want %q", message.Status, model.MessageStatusDone)
	}
	if message.TxID != "commit-hex" {
		t.Fatalf("message txid = %q, want commit-hex", message.TxID)
	}
	if message.RawTxHex == "" {
		t.Fatalf("message raw tx should be preserved")
	}
	if message.RevealTxID != "reveal-hex" {
		t.Fatalf("message reveal txid = %q, want reveal-hex", message.RevealTxID)
	}
}

func TestConfirmOnceTreatsRevealOutputsAlreadyInUTXOSetAsBroadcasted(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "reveal-already-utxo.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	ctx := context.Background()
	height := uint64(1840586)
	messageID, err := s.CreateMessage(ctx, model.MessageTypeProve, "payload", &height, "1839306:2")
	if err != nil {
		t.Fatalf("CreateMessage() error = %v", err)
	}
	if err := s.MarkMessageSignedWithReveal(ctx, messageID, "commit-hex", "reveal-hex", "revealtxid"); err != nil {
		t.Fatalf("MarkMessageSignedWithReveal() error = %v", err)
	}
	if err := s.MarkMessageBroadcasted(ctx, messageID, "committxid"); err != nil {
		t.Fatalf("MarkMessageBroadcasted() error = %v", err)
	}
	if err := s.MarkMessageConfirmed(ctx, messageID, height); err != nil {
		t.Fatalf("MarkMessageConfirmed() error = %v", err)
	}

	var revealPushCount int
	unisatServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/indexer/local_pushtx":
			var req struct {
				TxHex string `json:"txHex"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req.TxHex != "reveal-hex" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			revealPushCount++
			_, _ = w.Write([]byte(`{"code":-1,"msg":"Transaction outputs already in utxo set","data":null}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer unisatServer.Close()

	engine := Engine{
		Store:         s,
		UnisatOpenAPI: NewUnisatOpenAPIClient(unisatServer.URL, "test-key", time.Second),
		Config:        config.Config{Runtime: config.RuntimeConfig{Mode: "unisat_open_api"}},
	}

	if err := engine.ConfirmOnce(ctx); err != nil {
		t.Fatalf("ConfirmOnce() error = %v", err)
	}
	if revealPushCount != 1 {
		t.Fatalf("reveal push count = %d, want 1", revealPushCount)
	}

	message, err := s.GetMessage(ctx, messageID)
	if err != nil {
		t.Fatalf("GetMessage() error = %v", err)
	}
	if message.Status != model.MessageStatusDone {
		t.Fatalf("message status = %q, want %q", message.Status, model.MessageStatusDone)
	}
	if message.RevealTxID != "reveal-hex" {
		t.Fatalf("message reveal txid = %q, want reveal-hex", message.RevealTxID)
	}
	if message.RevealBroadcastAt == "" {
		t.Fatalf("message reveal broadcast at should be set")
	}
	if message.RevealConfirmHeight != height {
		t.Fatalf("message reveal confirm height = %d, want %d", message.RevealConfirmHeight, height)
	}
}

func TestProgressOnceBacksOffAfterRevealBroadcastFailures(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "commit-confirm-check-backoff.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	ctx := context.Background()
	height := uint64(100)
	messageID, err := s.CreateMessage(ctx, model.MessageTypeProve, "payload", &height, "100:1")
	if err != nil {
		t.Fatalf("CreateMessage() error = %v", err)
	}
	if err := s.MarkMessageSignedWithReveal(ctx, messageID, "commit-hex", "reveal-hex", "revealtxid"); err != nil {
		t.Fatalf("MarkMessageSignedWithReveal() error = %v", err)
	}
	if err := s.MarkMessageBroadcasted(ctx, messageID, "committxid"); err != nil {
		t.Fatalf("MarkMessageBroadcasted() error = %v", err)
	}

	var revealPushCount int
	unisatServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/indexer/local_pushtx":
			revealPushCount++
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":-1,"msg":"push reveal failed","data":null}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer unisatServer.Close()

	engine := Engine{
		Store:         s,
		UnisatOpenAPI: NewUnisatOpenAPIClient(unisatServer.URL, "test-key", time.Second),
		Config:        config.Config{Runtime: config.RuntimeConfig{Mode: "unisat_open_api"}},
	}

	for i := 0; i < progressRetryThreshold; i++ {
		if err := engine.ProgressOnce(ctx); err != nil {
			t.Fatalf("ProgressOnce() attempt %d error = %v", i+1, err)
		}
	}
	if revealPushCount != progressRetryThreshold {
		t.Fatalf("reveal push count after failures = %d, want %d", revealPushCount, progressRetryThreshold)
	}

	if err := engine.ProgressOnce(ctx); err != nil {
		t.Fatalf("ProgressOnce() backoff attempt error = %v", err)
	}
	if revealPushCount != progressRetryThreshold {
		t.Fatalf("reveal push count during backoff = %d, want %d", revealPushCount, progressRetryThreshold)
	}
}
