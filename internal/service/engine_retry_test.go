package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"fractal-proof-publisher/internal/bitcoinrpc"
	"fractal-proof-publisher/internal/config"
	"fractal-proof-publisher/internal/feeapi"
	"fractal-proof-publisher/internal/keys"
	"fractal-proof-publisher/internal/model"
	"fractal-proof-publisher/internal/stateapi"
	"fractal-proof-publisher/internal/store"
)

func TestScanOnceRetriesWhenStateAPIIsTemporarilyBehind(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "scan-retry.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	ctx := context.Background()
	if err := s.SetChainState(ctx, "indexer_id", "100:1"); err != nil {
		t.Fatalf("SetChainState(indexer_id) error = %v", err)
	}

	rpcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "getblockcount":
			_, _ = w.Write([]byte(`{"result":100,"error":null}`))
		case "getblockhash":
			_, _ = w.Write([]byte(`{"result":"block100","error":null}`))
		case "getblockheader":
			_, _ = w.Write([]byte(`{"result":{"hash":"block100","height":100,"confirmations":1,"version":539361536},"error":null}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer rpcServer.Close()

	stateReady := false
	stateServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !stateReady {
			http.Error(w, "latest state not ready", http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"blockhash":"block100","statehash":"ffeeddccbbaa99887766554433221100ffeeddccbbaa99887766554433221100"}`))
	}))
	defer stateServer.Close()

	keyMaterial, err := keys.Load("", "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	engine := Engine{
		Store:       s,
		RPC:         bitcoinrpc.New(rpcServer.URL, "", ""),
		FeeAPI:      feeapi.New(rpcServer.URL, time.Second),
		StateAPI:    stateapi.New(stateServer.URL, "", time.Second, ""),
		Config:      config.Config{Scan: config.ScanConfig{StartHeight: 100, TargetBlockVersion: 539361536, RequiredConfirmations: 1}},
		KeyMaterial: keyMaterial,
	}

	if err := engine.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce() retryable error = %v", err)
	}
	lastScanned, err := s.GetChainState(ctx, "last_scanned_height")
	if err != nil {
		t.Fatalf("GetChainState(last_scanned_height) error = %v", err)
	}
	if lastScanned != "" {
		t.Fatalf("last_scanned_height = %q, want empty while waiting for state api", lastScanned)
	}
	existingID, err := s.FindMessageByHeightAndType(ctx, 100, model.MessageTypeProve)
	if err != nil {
		t.Fatalf("FindMessageByHeightAndType() error = %v", err)
	}
	if existingID != 0 {
		t.Fatalf("prove message id = %d, want 0 before state api is ready", existingID)
	}

	stateReady = true
	if err := engine.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce() after state ready error = %v", err)
	}
	lastScanned, err = s.GetChainState(ctx, "last_scanned_height")
	if err != nil {
		t.Fatalf("GetChainState(last_scanned_height) after ready error = %v", err)
	}
	if lastScanned != "100" {
		t.Fatalf("last_scanned_height = %q, want 100 after successful prove creation", lastScanned)
	}
	existingID, err = s.FindMessageByHeightAndType(ctx, 100, model.MessageTypeProve)
	if err != nil {
		t.Fatalf("FindMessageByHeightAndType() after ready error = %v", err)
	}
	if existingID == 0 {
		t.Fatal("expected prove message to be created after state api becomes ready")
	}
}

func TestScanOnceRetriesWhenStateAPIBlockHashLagsRPC(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "scan-retry-state-hash.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	ctx := context.Background()
	if err := s.SetChainState(ctx, "indexer_id", "100:1"); err != nil {
		t.Fatalf("SetChainState(indexer_id) error = %v", err)
	}
	if err := s.SetChainState(ctx, "last_scanned_height", "100"); err != nil {
		t.Fatalf("SetChainState(last_scanned_height) error = %v", err)
	}
	if err := s.UpsertBlock(ctx, 100, "oldblock100", 539361536, 1, true, model.BlockStatusReady); err != nil {
		t.Fatalf("UpsertBlock() error = %v", err)
	}

	rpcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "getblockcount":
			_, _ = w.Write([]byte(`{"result":100,"error":null}`))
		case "getblockhash":
			_, _ = w.Write([]byte(`{"result":"newblock100","error":null}`))
		case "getblockheader":
			_, _ = w.Write([]byte(`{"result":{"hash":"newblock100","height":100,"confirmations":1,"version":539361536},"error":null}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer rpcServer.Close()

	stateBlockHash := "oldblock100"
	stateServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"blockhash":"` + stateBlockHash + `","statehash":"ffeeddccbbaa99887766554433221100ffeeddccbbaa99887766554433221100"}`))
	}))
	defer stateServer.Close()

	keyMaterial, err := keys.Load("", "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	engine := Engine{
		Store:       s,
		RPC:         bitcoinrpc.New(rpcServer.URL, "", ""),
		FeeAPI:      feeapi.New(rpcServer.URL, time.Second),
		StateAPI:    stateapi.New(stateServer.URL, "", time.Second, ""),
		Config:      config.Config{Scan: config.ScanConfig{TargetBlockVersion: 539361536, RequiredConfirmations: 1, MaxReorgDepth: 30}},
		KeyMaterial: keyMaterial,
	}

	if err := engine.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce() with lagging state api error = %v", err)
	}
	lastScanned, err := s.GetChainState(ctx, "last_scanned_height")
	if err != nil {
		t.Fatalf("GetChainState(last_scanned_height) error = %v", err)
	}
	if lastScanned != "100" {
		t.Fatalf("last_scanned_height = %q, want unchanged 100 while state api lags", lastScanned)
	}
	existingID, err := s.FindMessageByHeightAndType(ctx, 100, model.MessageTypeProve)
	if err != nil {
		t.Fatalf("FindMessageByHeightAndType() error = %v", err)
	}
	if existingID != 0 {
		t.Fatalf("prove message id = %d, want 0 while state api block hash lags", existingID)
	}

	stateBlockHash = "newblock100"
	if err := engine.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce() after state api catches up error = %v", err)
	}
	existingID, err = s.FindMessageByHeightAndType(ctx, 100, model.MessageTypeProve)
	if err != nil {
		t.Fatalf("FindMessageByHeightAndType() after catch up error = %v", err)
	}
	if existingID == 0 {
		t.Fatal("expected prove message after state api catches up")
	}
}

func TestScanOnceSkipsExistingProveWithoutStateAPIOnNonReorg(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "scan-skip-existing-non-reorg.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	ctx := context.Background()
	height := uint64(100)
	if err := s.SetChainState(ctx, "indexer_id", "100:1"); err != nil {
		t.Fatalf("SetChainState(indexer_id) error = %v", err)
	}
	if err := s.SetChainState(ctx, "last_scanned_height", "100"); err != nil {
		t.Fatalf("SetChainState(last_scanned_height) error = %v", err)
	}
	if err := s.UpsertBlock(ctx, height, "block100", 539361536, 1, true, model.BlockStatusReady); err != nil {
		t.Fatalf("UpsertBlock() error = %v", err)
	}
	messageID, err := s.CreateMessage(ctx, model.MessageTypeProve, "payload", &height, "100:1")
	if err != nil {
		t.Fatalf("CreateMessage() error = %v", err)
	}
	if messageID == 0 {
		t.Fatal("CreateMessage() id = 0")
	}

	rpcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "getblockcount":
			_, _ = w.Write([]byte(`{"result":100,"error":null}`))
		case "getblockhash":
			_, _ = w.Write([]byte(`{"result":"block100","error":null}`))
		case "getblockheader":
			_, _ = w.Write([]byte(`{"result":{"hash":"block100","height":100,"confirmations":1,"version":539361536},"error":null}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer rpcServer.Close()

	stateCalls := 0
	stateServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stateCalls++
		http.Error(w, "state api should not be called", http.StatusInternalServerError)
	}))
	defer stateServer.Close()

	engine := Engine{
		Store:    s,
		RPC:      bitcoinrpc.New(rpcServer.URL, "", ""),
		StateAPI: stateapi.New(stateServer.URL, "", time.Second, ""),
		Config:   config.Config{Scan: config.ScanConfig{StartHeight: 100, TargetBlockVersion: 539361536, RequiredConfirmations: 1}},
	}

	if err := engine.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce() error = %v", err)
	}
	if stateCalls != 0 {
		t.Fatalf("state api calls = %d, want 0", stateCalls)
	}
}

func TestScanOnceDoesNotAdvanceLastScannedWhileWaitingForRegister(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "scan-wait-register.db")
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	ctx := context.Background()
	rpcServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "getblockcount":
			_, _ = w.Write([]byte(`{"result":100,"error":null}`))
		case "getblockhash":
			_, _ = w.Write([]byte(`{"result":"block100","error":null}`))
		case "getblockheader":
			_, _ = w.Write([]byte(`{"result":{"hash":"block100","height":100,"confirmations":1,"version":539361536},"error":null}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer rpcServer.Close()

	engine := Engine{
		Store:  s,
		RPC:    bitcoinrpc.New(rpcServer.URL, "", ""),
		Config: config.Config{Scan: config.ScanConfig{StartHeight: 100, TargetBlockVersion: 539361536, RequiredConfirmations: 1}},
	}

	if err := engine.ScanOnce(ctx); err != nil {
		t.Fatalf("ScanOnce() error = %v", err)
	}
	lastScanned, err := s.GetChainState(ctx, "last_scanned_height")
	if err != nil {
		t.Fatalf("GetChainState(last_scanned_height) error = %v", err)
	}
	if lastScanned != "" {
		t.Fatalf("last_scanned_height = %q, want empty while waiting for register", lastScanned)
	}
	existingID, err := s.FindMessageByHeightAndType(ctx, 100, model.MessageTypeProve)
	if err != nil {
		t.Fatalf("FindMessageByHeightAndType() error = %v", err)
	}
	if existingID != 0 {
		t.Fatalf("prove message id = %d, want 0 while waiting for register", existingID)
	}
}

func TestInitialScanStartUsesTipWhenUnconfiguredAndNoState(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "scan-start-tip.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	engine := Engine{Store: s}
	start, err := engine.initialScanStart(context.Background(), 45057, "")
	if err != nil {
		t.Fatalf("initialScanStart() error = %v", err)
	}
	if start != 45057 {
		t.Fatalf("start = %d, want 45057", start)
	}
}

func TestInitialScanStartUsesTipWhenUnconfiguredWithRegisterRecord(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "scan-start-register.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	ctx := context.Background()
	messageID, err := s.CreateMessage(ctx, model.MessageTypeRegister, "payload", nil, "")
	if err != nil {
		t.Fatalf("CreateMessage(register) error = %v", err)
	}
	if err := s.MarkMessageSignedWithReveal(ctx, messageID, "commit", "reveal", "revealtxid"); err != nil {
		t.Fatalf("MarkMessageSignedWithReveal() error = %v", err)
	}
	if err := s.UpdateMessageConfirmationDetails(ctx, messageID, 45055, "45055:5"); err != nil {
		t.Fatalf("UpdateMessageConfirmationDetails() error = %v", err)
	}
	if err := s.MarkRevealConfirmed(ctx, messageID, 45055); err != nil {
		t.Fatalf("MarkRevealConfirmed() error = %v", err)
	}

	engine := Engine{Store: s}
	start, err := engine.initialScanStart(ctx, 45057, "")
	if err != nil {
		t.Fatalf("initialScanStart() error = %v", err)
	}
	if start != 45057 {
		t.Fatalf("start = %d, want 45057", start)
	}
}

func TestInitialScanStartUsesConfiguredReorgDepth(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "scan-start-depth.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	engine := Engine{
		Store:  s,
		Config: config.Config{Scan: config.ScanConfig{StartHeight: 1000, MaxReorgDepth: 6}},
	}
	start, err := engine.initialScanStart(context.Background(), 45057, "43000")
	if err != nil {
		t.Fatalf("initialScanStart() error = %v", err)
	}
	if start != 42994 {
		t.Fatalf("start = %d, want 42994", start)
	}
}

func TestInitialScanStartDefaultsReorgDepthToThirty(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "scan-start-default-depth.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer s.DB.Close()

	engine := Engine{
		Store:  s,
		Config: config.Config{Scan: config.ScanConfig{StartHeight: 1000}},
	}
	start, err := engine.initialScanStart(context.Background(), 45057, "44500")
	if err != nil {
		t.Fatalf("initialScanStart() error = %v", err)
	}
	if start != 44470 {
		t.Fatalf("start = %d, want 44470", start)
	}
}
