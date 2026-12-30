package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sitne/scrim-tracker/internal/config"
	"github.com/sitne/scrim-tracker/internal/monitor"
	"github.com/sitne/scrim-tracker/internal/platform"
	"github.com/sitne/scrim-tracker/internal/riot"
	"github.com/sitne/scrim-tracker/internal/store"
	"github.com/sitne/scrim-tracker/internal/webui"
)

// ---------- mock tray ----------

type mockTray struct {
	mu     sync.Mutex
	states []platform.TrayState
	notifs [][2]string
}

func (m *mockTray) UpdateState(s platform.TrayState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.states = append(m.states, s)
}
func (m *mockTray) Notify(title, message string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.notifs = append(m.notifs, [2]string{title, message})
}
func (m *mockTray) Stop() {}
func (m *mockTray) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.states)
}

// ---------- fake RiotAPI ----------

type fakeRiot struct {
	mu        sync.Mutex
	connected bool
	identity  riot.Identity
	details   map[string][]byte
	recent    []riot.MatchHistoryEntry
}

func (f *fakeRiot) Connect(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connected = true
	return nil
}
func (f *fakeRiot) Disconnect() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connected = false
}
func (f *fakeRiot) IsConnected() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected
}
func (f *fakeRiot) LockfileChanged() (bool, error) { return false, nil }
func (f *fakeRiot) Identity() riot.Identity        { return f.identity }
func (f *fakeRiot) GetPresence(ctx context.Context) (riot.PresenceInfo, error) {
	return riot.PresenceInfo{State: riot.StateMenus}, nil
}
func (f *fakeRiot) GetCurrentGameMatchID(ctx context.Context) (string, error) { return "", nil }
func (f *fakeRiot) GetMatchDetails(ctx context.Context, matchID string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, ok := f.details[matchID]
	if !ok {
		return nil, fmt.Errorf("fakeRiot: unknown match %s", matchID)
	}
	return raw, nil
}
func (f *fakeRiot) GetRecentCustomMatches(ctx context.Context, limit int) ([]riot.MatchHistoryEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.recent, nil
}

var _ monitor.RiotAPI = (*fakeRiot)(nil)

// ---------- mock valo-bot ----------

const goodToken = "vsa_e2e_token_abcd"

type capturedUpload struct {
	header      http.Header
	decoded     []byte
	gunzipError error
}

type mockVM struct {
	mu       sync.Mutex
	seen     map[string]bool
	uploads  []capturedUpload
	pingHits int
}

func newMockVM(t *testing.T) (*httptest.Server, *mockVM) {
	t.Helper()
	vm := &mockVM{seen: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/client-matches/ping", func(w http.ResponseWriter, r *http.Request) {
		vm.mu.Lock()
		vm.pingHits++
		vm.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer "+goodToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"error":"invalid_token","message":"連携トークンが無効です"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"serverVersion":"valo-bot-test","user":{"discordId":"42","displayName":"Tester","slug":"tester"},"linkedPuuid":"puuid-me"}`))
	})
	mux.HandleFunc("/api/client-matches", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer "+goodToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"status":"unauthorized","message":"トークン失効"}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var decoded []byte
		var gzErr error
		if r.Header.Get("Content-Encoding") == "gzip" {
			gr, err := gzip.NewReader(bytes.NewReader(raw))
			if err != nil {
				gzErr = err
			} else {
				decoded, gzErr = io.ReadAll(gr)
				_ = gr.Close()
			}
		} else {
			decoded = raw
		}
		matchID := r.Header.Get("X-Match-Id")
		vm.mu.Lock()
		vm.uploads = append(vm.uploads, capturedUpload{header: r.Header.Clone(), decoded: decoded, gunzipError: gzErr})
		dup := vm.seen[matchID]
		vm.seen[matchID] = true
		vm.mu.Unlock()
		if dup {
			_, _ = w.Write([]byte(fmt.Sprintf(`{"status":"duplicate","matchId":%q,"messageId":"vm:%s"}`, matchID, matchID)))
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(fmt.Sprintf(`{"status":"imported","matchId":%q,"messageId":"vm:%s"}`, matchID, matchID)))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, vm
}

func (vm *mockVM) uploadCount() int {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	return len(vm.uploads)
}

func (vm *mockVM) uploadAt(i int) capturedUpload {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	return vm.uploads[i]
}

// ---------- fixtures ----------

func customRawFor(matchID string) []byte {
	return []byte(fmt.Sprintf(`{
  "matchInfo": {"matchId":%q,"mapId":"/Game/Maps/Ascent/Ascent","queueID":null,"provisioningFlowID":"CustomGame","gameMode":"CustomGame","gameLength":2145},
  "players":[{"puuid":"puuid-me","teamId":"Blue"},{"puuid":"other","teamId":"Red"}],
  "teams":[{"teamId":"Red","roundsWon":11},{"teamId":"Blue","roundsWon":13}]
}`, matchID))
}

func deathmatchRawFor(matchID string) []byte {
	return []byte(fmt.Sprintf(`{
  "matchInfo": {"matchId":%q,"mapId":"/Game/Maps/Duality/Duality","queueID":"deathmatch","provisioningFlowID":"Matchmaking","gameMode":"deathmatch","gameLength":600},
  "players":[{"puuid":"puuid-me","teamId":"Blue"}],
  "teams":[{"teamId":"Red","roundsWon":0},{"teamId":"Blue","roundsWon":0}]
}`, matchID))
}

// ---------- harness ----------

type harness struct {
	app   *App
	cfg   *config.Manager
	st    *store.Store
	fake  *fakeRiot
	tray  *mockTray
	srv   *webui.Server
	url   string
	ctx   context.Context
	depth int
}

func newHarness(t *testing.T, vmURL string) *harness {
	t.Helper()
	dataDir := t.TempDir()
	cfg, err := config.NewManager(dataDir + "/config.json")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.New(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeRiot{
		identity: riot.Identity{PUUID: "puuid-me", Region: "ap", Shard: "ap", ClientVersion: "test-version"},
		details: map[string][]byte{
			"match-custom-1": customRawFor("match-custom-1"),
			"match-dm-1":     deathmatchRawFor("match-dm-1"),
		},
	}
	_ = fake.Connect(context.Background())
	// SyncRecent cap: fake recent includes custom only.
	fake.recent = []riot.MatchHistoryEntry{{MatchID: "match-custom-1"}}

	tray := &mockTray{}
	logger := log.New(io.Discard, "", log.LstdFlags)
	app := NewApp(cfg, st, AppOptions{
		Tray:                     tray,
		Logger:                   logger,
		RiotAPI:                  fake,
		FetchDelays:              []time.Duration{time.Millisecond, time.Millisecond},
		MonitorPollInterval:      5 * time.Millisecond,
		MonitorReconnectInterval: 5 * time.Millisecond,
		UploaderPollInterval:     5 * time.Millisecond,
		UploaderBackoffs:         []time.Duration{5 * time.Millisecond},
		IsAutoStartFn:            func(string) (bool, error) { return false, nil },
		AutoStartFn:              func(string, bool, string, string) error { return nil },
		OpenFolderFn:             func(string) error { return nil },
	})

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go app.uploader.Run(ctx)

	srv := webui.New(app, 0)
	url, err := srv.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		shutdownCtx, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		_ = srv.Shutdown(shutdownCtx)
	})
	return &harness{app: app, cfg: cfg, st: st, fake: fake, tray: tray, srv: srv, url: url, ctx: ctx}
}

type stateJSON struct {
	Status struct {
		Version   string `json:"version"`
		Connected bool   `json:"connected"`
		PUUID     string `json:"puuid"`
	} `json:"status"`
	Config struct {
		HasRemote    bool   `json:"hasRemote"`
		EndpointURL  string `json:"endpointUrl"`
		AccountLabel string `json:"accountLabel"`
		TokenPreview string `json:"tokenPreview"`
	} `json:"config"`
	Matches []store.MatchRecord `json:"matches"`
}

func (h *harness) post(t *testing.T, path string, body any) (int, []byte) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(h.ctx, http.MethodPost, h.url+path, bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Requested-With", "scrim-tracker")
	req.Header.Set("Origin", h.url)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func (h *harness) getState(t *testing.T) stateJSON {
	t.Helper()
	resp, err := http.Get(h.url + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/state = %d body=%s", resp.StatusCode, data)
	}
	if strings.Contains(string(data), goodToken) {
		t.Fatalf("state leaked raw token: %s", data)
	}
	var s stateJSON
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func waitForStatus(t *testing.T, h *harness, matchID string, want store.UploadStatus) store.MatchRecord {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if rec, ok := h.st.GetRecord(matchID); ok && rec.Status == want {
			return rec
		}
		time.Sleep(10 * time.Millisecond)
	}
	rec, ok := h.st.GetRecord(matchID)
	t.Fatalf("timeout waiting for %s status=%s (got %+v ok=%v)", matchID, want, rec, ok)
	return store.MatchRecord{}
}

func setupCodeFor(t *testing.T, urlStr, token string) string {
	t.Helper()
	code, err := config.EncodeSetupCode(config.SetupPayload{URL: urlStr, Token: token, Label: "initial-label"})
	if err != nil {
		t.Fatal(err)
	}
	return code
}

// ---------- E2E ----------

func TestE2EFullFlow(t *testing.T) {
	vmSrv, vm := newMockVM(t)
	h := newHarness(t, vmSrv.URL)

	// 1) 連携コード登録 (CSRF ヘッダ付き) → Ping 成功。
	code := setupCodeFor(t, vmSrv.URL, goodToken)
	status, body := h.post(t, "/api/setup-code", map[string]string{"code": code})
	if status != http.StatusOK {
		t.Fatalf("POST /api/setup-code = %d body=%s", status, body)
	}
	var info webui.PingInfo
	if err := json.Unmarshal(body, &info); err != nil {
		t.Fatal(err)
	}
	if !info.OK {
		t.Fatalf("ping info not OK: %+v body=%s", info, body)
	}
	if info.DisplayName != "Tester" {
		t.Errorf("DisplayName=%q want Tester", info.DisplayName)
	}
	// GET /api/state で連携済み・トークンマスク・AccountLabel 反映を確認。
	stt := h.getState(t)
	if !stt.Config.HasRemote || stt.Config.EndpointURL != vmSrv.URL {
		t.Errorf("state config = %+v", stt.Config)
	}
	if stt.Config.TokenPreview != "...abcd" {
		t.Errorf("tokenPreview=%q want ...abcd", stt.Config.TokenPreview)
	}
	if stt.Config.AccountLabel != "Tester" {
		t.Errorf("accountLabel=%q want Tester (Ping DisplayName 反映)", stt.Config.AccountLabel)
	}
	if stt.Status.Version != Version {
		t.Errorf("status.version=%q want %q", stt.Status.Version, Version)
	}

	// 2) カスタム試合取得 → 自動 gzip POST → uploaded。
	if err := h.app.monitor.FetchAndStoreMatch(h.ctx, "match-custom-1"); err != nil {
		t.Fatalf("FetchAndStoreMatch: %v", err)
	}
	waitForStatus(t, h, "match-custom-1", store.StatusUploaded)
	if vm.uploadCount() != 1 {
		t.Fatalf("mock VM uploads=%d want 1", vm.uploadCount())
	}
	up := vm.uploadAt(0)
	if up.gunzipError != nil {
		t.Fatalf("gzip decode failed at mock VM: %v", up.gunzipError)
	}
	if got := up.header.Get("Content-Encoding"); got != "gzip" {
		t.Errorf("Content-Encoding=%q want gzip", got)
	}
	if got := up.header.Get("X-Match-Id"); got != "match-custom-1" {
		t.Errorf("X-Match-Id=%q", got)
	}
	if got := up.header.Get("Authorization"); got != "Bearer "+goodToken {
		t.Errorf("Authorization=%q", got)
	}
	var env struct {
		MatchID      string          `json:"matchId"`
		MatchDetails json.RawMessage `json:"matchDetails"`
	}
	if err := json.Unmarshal(up.decoded, &env); err != nil {
		t.Fatalf("envelope unmarshal: %v body=%s", err, up.decoded)
	}
	var wantCompact bytes.Buffer
	if err := json.Compact(&wantCompact, customRawFor("match-custom-1")); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(env.MatchDetails, wantCompact.Bytes()) {
		t.Errorf("matchDetails mismatch:\n got %s\nwant %s", env.MatchDetails, wantCompact.Bytes())
	}
	if env.MatchID != "match-custom-1" {
		t.Errorf("envelope matchId=%q", env.MatchID)
	}
	// GET /api/state で status == uploaded を確認。
	stt = h.getState(t)
	found := false
	for _, m := range stt.Matches {
		if m.MatchID == "match-custom-1" && m.Status == store.StatusUploaded {
			found = true
		}
	}
	if !found {
		t.Errorf("state matches lack uploaded custom record: %+v", stt.Matches)
	}

	// 3) 2回目同一試合 → duplicate で成功扱い。
	if err := h.app.RequeueMatch("match-custom-1"); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, h, "match-custom-1", store.StatusDuplicate)
	if vm.uploadCount() != 2 {
		t.Errorf("mock VM uploads=%d want 2 after duplicate", vm.uploadCount())
	}

	// 4) 非カスタム試合 → skipped_non_custom、VM へ送信されない。
	before := vm.uploadCount()
	if err := h.app.monitor.FetchAndStoreMatch(h.ctx, "match-dm-1"); err != nil {
		t.Fatalf("FetchAndStoreMatch(non-custom): %v", err)
	}
	rec, ok := h.st.GetRecord("match-dm-1")
	if !ok || rec.Status != store.StatusSkippedNonCustom {
		t.Fatalf("non-custom rec=%+v ok=%v want skipped_non_custom", rec, ok)
	}
	// 少し待ってから送信されていないことを確認。
	time.Sleep(150 * time.Millisecond)
	if vm.uploadCount() != before {
		t.Errorf("mock VM received non-custom upload: before=%d now=%d", before, vm.uploadCount())
	}
	if h.tray.count() == 0 {
		t.Error("tray UpdateState was never called")
	}
}

func TestE2EAuthErrorRollsBack(t *testing.T) {
	vmSrv, _ := newMockVM(t)
	h := newHarness(t, vmSrv.URL)

	code := setupCodeFor(t, vmSrv.URL, "vsa_wrong_token_zzzz")
	status, body := h.post(t, "/api/setup-code", map[string]string{"code": code})
	if status == http.StatusOK {
		t.Fatalf("expected error status for 401 setup code, got 200 body=%s", body)
	}
	if !strings.Contains(string(body), "認証") {
		t.Errorf("error body should mention auth failure: %s", body)
	}
	if h.cfg.HasRemote() {
		t.Errorf("remote must be rolled back after 401, cfg=%+v", h.cfg.Get())
	}
	stt := h.getState(t)
	if stt.Config.HasRemote {
		t.Errorf("state hasRemote should be false after rollback: %+v", stt.Config)
	}
}

func TestE2EUnreachableSavesCode(t *testing.T) {
	// 接続拒否エンドポイントを作る (URL を取ってサーバを閉じる)。
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()

	h := newHarness(t, deadURL)

	// App レベルで OK:false + 案内メッセージ + nil エラーを確認する。
	code := setupCodeFor(t, deadURL, goodToken)
	info, err := h.app.ApplySetupCode(h.ctx, code)
	if err != nil {
		t.Fatalf("unreachable setup should not error, got %v", err)
	}
	if info.OK {
		t.Errorf("info.OK should be false when VM unreachable: %+v", info)
	}
	if !strings.Contains(info.Message, "連携コードを保存しました") {
		t.Errorf("message=%q want saved-anyway guidance", info.Message)
	}
	if !h.cfg.HasRemote() {
		t.Errorf("remote should remain saved while VM unreachable: %+v", h.cfg.Get())
	}
	// HTTP 経由でも 200 で OK:false が返ること。
	status, body := h.post(t, "/api/setup-code", map[string]string{"code": code})
	if status != http.StatusOK {
		t.Fatalf("HTTP setup-code unreachable = %d body=%s", status, body)
	}
	var info2 webui.PingInfo
	if err := json.Unmarshal(body, &info2); err != nil {
		t.Fatal(err)
	}
	if info2.OK {
		t.Errorf("HTTP ping info OK should be false: %+v", info2)
	}
}

func TestAppTrayStateAndSettings(t *testing.T) {
	vmSrv, _ := newMockVM(t)
	h := newHarness(t, vmSrv.URL)
	// Status の組み立て確認。
	st := h.app.Status()
	if st.Version != Version || st.MatchesDir != h.st.MatchesDir() {
		t.Errorf("status=%+v", st)
	}
	// ClearRemote / 同期トレイ。
	h.app.SyncTrayState()
	if h.tray.count() == 0 {
		t.Error("SyncTrayState did not call tray")
	}
	if err := h.app.ClearRemote(); err != nil {
		t.Fatal(err)
	}
	if h.cfg.HasRemote() {
		t.Error("HasRemote should be false after ClearRemote")
	}
}

func TestToggleAutoStartPreservesOtherSettings(t *testing.T) {
	vmSrv, _ := newMockVM(t)
	h := newHarness(t, vmSrv.URL)
	before := h.app.Config()
	var calls []bool
	h.app.autoStartFn = func(appName string, enabled bool, exePath string, args string) error {
		calls = append(calls, enabled)
		if enabled && exePath == "" {
			t.Error("exePath should not be empty when enabling")
		}
		return nil
	}
	h.app.exePath = `C:\app\scrim-tracker.exe`
	if err := h.app.ToggleAutoStart(true); err != nil {
		t.Fatal(err)
	}
	after := h.app.Config()
	if !after.AutoStart {
		t.Error("AutoStart should be true")
	}
	if after.CustomOnly != before.CustomOnly || after.Notifications != before.Notifications ||
		after.EndpointURL != before.EndpointURL || after.Token != before.Token {
		t.Errorf("other settings changed: before=%+v after=%+v", before, after)
	}
	if len(calls) != 1 || !calls[0] {
		t.Errorf("autoStartFn calls=%v want [true]", calls)
	}
}

func TestToggleAutoStartEmptyExePathErrors(t *testing.T) {
	vmSrv, _ := newMockVM(t)
	h := newHarness(t, vmSrv.URL)
	called := false
	h.app.autoStartFn = func(string, bool, string, string) error { called = true; return nil }
	h.app.exePath = ""
	if err := h.app.ToggleAutoStart(true); err == nil {
		t.Fatal("enabling with empty exePath should error")
	}
	if called {
		t.Error("autoStartFn must not be called with bare/empty exePath when enabling")
	}
}

func TestToggleAutoStartCompensatesOnSaveFailure(t *testing.T) {
	vmSrv, _ := newMockVM(t)
	h := newHarness(t, vmSrv.URL)
	var calls []bool
	h.app.autoStartFn = func(appName string, enabled bool, exePath string, args string) error {
		calls = append(calls, enabled)
		return nil
	}
	h.app.exePath = `C:\app\scrim-tracker.exe`
	// config.json をディレクトリに置換し、保存 (rename) を失敗させる。
	dataDir := filepath.Dir(h.st.MatchesDir())
	cfgPath := filepath.Join(dataDir, "config.json")
	_ = os.Remove(cfgPath) // 存在しない場合は無視してからディレクトリ化する。
	if err := os.Mkdir(cfgPath, 0o755); err != nil {
		t.Skipf("cannot setup failing config: %v", err)
	}
	if err := h.app.ToggleAutoStart(true); err == nil {
		t.Fatal("ToggleAutoStart should fail when config save fails")
	}
	if len(calls) != 2 || !calls[0] || calls[1] {
		t.Errorf("compensation calls=%v want [true false] (registry reverted)", calls)
	}
}

func TestConsoleSingleInstanceMutexNameAndDoubleAcquire(t *testing.T) {
	dir := t.TempDir()
	name := singleInstanceMutexName(dir)
	if name == "" || !strings.Contains(name, "ScrimTrackerSingleInstance") {
		t.Fatalf("mutex name = %q", name)
	}
	// 同一 dataDir では同一名になること（console/GUI 共通）。
	if singleInstanceMutexName(dir) != name {
		t.Error("mutex name should be deterministic for same dataDir")
	}
	lock1, ok1, err := acquireSingleInstanceLock(dir)
	if err != nil || !ok1 || lock1 == nil {
		t.Fatalf("first acquire: ok=%v err=%v", ok1, err)
	}
	defer lock1.Release()
	lock2, ok2, err := acquireSingleInstanceLock(dir)
	if err != nil {
		t.Fatalf("second acquire err: %v", err)
	}
	if ok2 || lock2 != nil {
		t.Fatal("second acquire (console double-start) should be rejected")
	}
}
