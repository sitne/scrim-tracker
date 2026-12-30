package monitor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sitne/scrim-tracker/internal/config"
	"github.com/sitne/scrim-tracker/internal/riot"
	"github.com/sitne/scrim-tracker/internal/store"
)

// ---------- fake RiotAPI ----------

type fakeAPI struct {
	mu              sync.Mutex
	connected       bool
	identity        riot.Identity
	connectErr      error
	connectCalls    int
	disconnectCalls int

	lockfileChanged bool
	lockfileErr     error

	presenceCalls int
	presenceFn    func(call int) (riot.PresenceInfo, error)

	currentID    string
	currentErr   error
	currentCalls int
	detailCalls  int
	lastDetailID string
	detailFn     func(matchID string, call int) ([]byte, error)
	recent       []riot.MatchHistoryEntry
	recentErr    error
	recentLimit  int
}

var _ RiotAPI = (*fakeAPI)(nil)

func (f *fakeAPI) Connect(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connectCalls++
	if f.connectErr != nil {
		return f.connectErr
	}
	f.connected = true
	return nil
}

func (f *fakeAPI) Disconnect() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connected = false
	f.disconnectCalls++
}

func (f *fakeAPI) IsConnected() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected
}

func (f *fakeAPI) LockfileChanged() (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lockfileChanged, f.lockfileErr
}

func (f *fakeAPI) Identity() riot.Identity {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.identity
}

func (f *fakeAPI) GetPresence(ctx context.Context) (riot.PresenceInfo, error) {
	f.mu.Lock()
	f.presenceCalls++
	n := f.presenceCalls
	fn := f.presenceFn
	f.mu.Unlock()
	if fn != nil {
		return fn(n)
	}
	return riot.PresenceInfo{State: riot.StateMenus}, nil
}

func (f *fakeAPI) GetCurrentGameMatchID(ctx context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.currentCalls++
	return f.currentID, f.currentErr
}

func (f *fakeAPI) GetMatchDetails(ctx context.Context, matchID string) ([]byte, error) {
	f.mu.Lock()
	f.detailCalls++
	n := f.detailCalls
	f.lastDetailID = matchID
	fn := f.detailFn
	f.mu.Unlock()
	if fn != nil {
		return fn(matchID, n)
	}
	return []byte(customRaw), nil
}

func (f *fakeAPI) GetRecentCustomMatches(ctx context.Context, limit int) ([]riot.MatchHistoryEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recentLimit = limit
	return f.recent, f.recentErr
}

func (f *fakeAPI) counts() (connects, disconnects, details int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connectCalls, f.disconnectCalls, f.detailCalls
}

// ---------- helpers ----------

type wakeCounter struct{ n atomic.Int32 }

func (w *wakeCounter) Wake() { w.n.Add(1) }

type eventCollector struct {
	mu     sync.Mutex
	events []Event
}

func (c *eventCollector) add(ev Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, ev)
}

func (c *eventCollector) has(kind string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range c.events {
		if e.Kind == kind {
			return true
		}
	}
	return false
}

func (c *eventCollector) get(kind string) (Event, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range c.events {
		if e.Kind == kind {
			return e, true
		}
	}
	return Event{}, false
}

func mustConfig(t *testing.T, remote bool) *config.Manager {
	t.Helper()
	m, err := config.NewManager(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if remote {
		if _, err := m.Update(func(c *config.Config) error {
			c.EndpointURL = "http://127.0.0.1:9999"
			c.Token = "tok"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	m.Update(func(c *config.Config) error { c.CustomOnly = true; return nil })
	return m
}

func mustStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

const customRaw = `{
  "matchInfo": {"matchId":"mx","mapId":"/Game/Maps/Ascent/Ascent","queueID":null,"provisioningFlowID":"CustomGame","gameMode":"CustomGame","gameLength":2145},
  "players":[{"puuid":"me-puuid","teamId":"Blue"},{"puuid":"other","teamId":"Red"}],
  "teams":[{"teamId":"Red","roundsWon":11},{"teamId":"Blue","roundsWon":13}]
}`

const nonCustomRaw = `{
  "matchInfo": {"matchId":"mx","mapId":"/Game/Maps/Duality/Duality","queueID":"competitive","provisioningFlowID":"Matchmaking","gameMode":"competitive","gameLength":1800},
  "players":[{"puuid":"me-puuid","teamId":"Blue"}],
  "teams":[{"teamId":"Red","roundsWon":7},{"teamId":"Blue","roundsWon":13}]
}`

func newTestMonitor(t *testing.T, api RiotAPI, remote bool, events *eventCollector) (*Monitor, *store.Store, *wakeCounter) {
	t.Helper()
	st := mustStore(t)
	wake := &wakeCounter{}
	opts := Options{
		PollInterval:      5 * time.Millisecond,
		ReconnectInterval: 5 * time.Millisecond,
		FetchDelays:       []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond},
	}
	if events != nil {
		opts.OnEvent = events.add
	}
	m := New(api, mustConfig(t, remote), st, wake, opts)
	return m, st, wake
}

func baseFake() *fakeAPI {
	return &fakeAPI{identity: riot.Identity{PUUID: "me-puuid", Region: "ap", Shard: "ap"}}
}

// ---------- FetchAndStoreMatch ----------

func TestFetchSuccessCustomPendingAndWake(t *testing.T) {
	events := &eventCollector{}
	m, st, wake := newTestMonitor(t, baseFake(), true, events)
	if err := m.FetchAndStoreMatch(context.Background(), "m1"); err != nil {
		t.Fatal(err)
	}
	rec, ok := st.GetRecord("m1")
	if !ok {
		t.Fatal("record missing")
	}
	if rec.Status != store.StatusPending {
		t.Errorf("status=%s want pending", rec.Status)
	}
	if !rec.IsCustom || rec.MapName != "Ascent" || rec.ScoreText != "13 - 11" || rec.UploaderPUUID != "me-puuid" {
		t.Errorf("rec=%+v", rec)
	}
	if wake.n.Load() != 1 {
		t.Errorf("wake=%d want 1", wake.n.Load())
	}
	if !events.has("match_saved") {
		t.Error("match_saved event missing")
	}
	if !st.HasMatch("m1") {
		t.Error("raw not saved")
	}
	if len(m.Snapshot().FetchingMatchIDs) != 0 {
		t.Errorf("fetching should be empty after done: %v", m.Snapshot().FetchingMatchIDs)
	}
}

func TestFetchSuccessLocalOnlyWithoutRemote(t *testing.T) {
	events := &eventCollector{}
	m, st, wake := newTestMonitor(t, baseFake(), false, events)
	if err := m.FetchAndStoreMatch(context.Background(), "m1"); err != nil {
		t.Fatal(err)
	}
	rec, _ := st.GetRecord("m1")
	if rec.Status != store.StatusLocalOnly {
		t.Errorf("status=%s want local_only", rec.Status)
	}
	if wake.n.Load() != 0 {
		t.Errorf("wake=%d want 0", wake.n.Load())
	}
}

func TestFetchNonCustomSkippedWhenCustomOnly(t *testing.T) {
	fake := baseFake()
	fake.detailFn = func(matchID string, call int) ([]byte, error) { return []byte(nonCustomRaw), nil }
	events := &eventCollector{}
	m, st, wake := newTestMonitor(t, fake, true, events)
	if err := m.FetchAndStoreMatch(context.Background(), "m1"); err != nil {
		t.Fatal(err)
	}
	rec, _ := st.GetRecord("m1")
	if rec.Status != store.StatusSkippedNonCustom {
		t.Errorf("status=%s want skipped_non_custom", rec.Status)
	}
	if wake.n.Load() != 0 {
		t.Errorf("wake=%d want 0 (VMには送らない)", wake.n.Load())
	}
	if !events.has("match_skipped") {
		t.Error("match_skipped event missing")
	}
}

func TestFetchCoachForbidden403(t *testing.T) {
	fake := baseFake()
	fake.detailFn = func(matchID string, call int) ([]byte, error) {
		return nil, &riot.APIError{StatusCode: 403, Body: "forbidden", Endpoint: "/match-details"}
	}
	events := &eventCollector{}
	m, st, _ := newTestMonitor(t, fake, true, events)
	err := m.FetchAndStoreMatch(context.Background(), "m1")
	if err == nil {
		t.Fatal("expected error")
	}
	if _, _, details := fake.counts(); details != 1 {
		t.Errorf("detailCalls=%d want 1 (即中断)", details)
	}
	rec, ok := st.GetRecord("m1")
	if !ok || rec.Status != store.StatusFailed {
		t.Fatalf("rec=%+v ok=%v", rec, ok)
	}
	want := "コーチ/観戦スロットでは試合詳細を取得できません（プレイヤースロットで参加してください）"
	if rec.LastError != want {
		t.Errorf("LastError=%q want %q", rec.LastError, want)
	}
	if !events.has("coach_forbidden") {
		t.Error("coach_forbidden event missing")
	}
}

func TestFetch400ThenSuccess(t *testing.T) {
	fake := baseFake()
	fake.detailFn = func(matchID string, call int) ([]byte, error) {
		if call == 1 {
			return nil, &riot.APIError{StatusCode: 400, Body: "not ready"}
		}
		return []byte(customRaw), nil
	}
	events := &eventCollector{}
	m, st, _ := newTestMonitor(t, fake, true, events)
	if err := m.FetchAndStoreMatch(context.Background(), "m1"); err != nil {
		t.Fatal(err)
	}
	if _, _, details := fake.counts(); details != 2 {
		t.Errorf("detailCalls=%d want 2", details)
	}
	rec, _ := st.GetRecord("m1")
	if rec.Status != store.StatusPending {
		t.Errorf("status=%s", rec.Status)
	}
}

func TestFetch400AlwaysFailsWithHiddenHistoryMessage(t *testing.T) {
	fake := baseFake()
	fake.detailFn = func(matchID string, call int) ([]byte, error) {
		return nil, &riot.APIError{StatusCode: 400, Body: "not ready"}
	}
	events := &eventCollector{}
	m, st, _ := newTestMonitor(t, fake, true, events)
	err := m.FetchAndStoreMatch(context.Background(), "m1")
	if err == nil {
		t.Fatal("expected error")
	}
	if _, _, details := fake.counts(); details != 3 {
		t.Errorf("detailCalls=%d want 3 (FetchDelays分)", details)
	}
	rec, _ := st.GetRecord("m1")
	if rec.Status != store.StatusFailed {
		t.Errorf("status=%s", rec.Status)
	}
	if !strings.Contains(rec.LastError, "履歴を隠す設定のカスタム、またはサーバー処理遅延のため取得できませんでした") {
		t.Errorf("LastError=%q", rec.LastError)
	}
	if !events.has("match_failed") {
		t.Error("match_failed event missing")
	}
}

func TestFetchSkipsAlreadySaved(t *testing.T) {
	fake := baseFake()
	events := &eventCollector{}
	m, st, _ := newTestMonitor(t, fake, true, events)
	if _, err := st.SaveRawMatch("m1", []byte(customRaw)); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertRecord(store.MatchRecord{MatchID: "m1", Status: store.StatusPending}); err != nil {
		t.Fatal(err)
	}
	if err := m.FetchAndStoreMatch(context.Background(), "m1"); err != nil {
		t.Fatal(err)
	}
	if _, _, details := fake.counts(); details != 0 {
		t.Errorf("detailCalls=%d want 0", details)
	}
	if !events.has("match_skipped") {
		t.Error("match_skipped event missing")
	}
}

// ---------- SyncRecentCustomMatches ----------

func TestSyncDisconnectedError(t *testing.T) {
	m, _, _ := newTestMonitor(t, baseFake(), true, nil)
	_, err := m.SyncRecentCustomMatches(context.Background(), 5)
	if err == nil {
		t.Fatal("expected error when disconnected")
	}
	if !strings.Contains(err.Error(), "接続されていません") {
		t.Errorf("err=%v", err)
	}
}

func TestSyncRecentCustomMatches(t *testing.T) {
	fake := baseFake()
	fake.connected = true
	fake.recent = []riot.MatchHistoryEntry{
		{MatchID: "new1"},
		{MatchID: "existing1"},
		{MatchID: ""},
	}
	events := &eventCollector{}
	m, st, wake := newTestMonitor(t, fake, true, events)
	if _, err := st.SaveRawMatch("existing1", []byte(customRaw)); err != nil {
		t.Fatal(err)
	}
	_ = st.UpsertRecord(store.MatchRecord{MatchID: "existing1", Status: store.StatusUploaded})

	res, err := m.SyncRecentCustomMatches(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if res.Checked != 3 || res.Fetched != 1 || res.Skipped != 2 || res.Failed != 0 {
		t.Errorf("res=%+v want Checked3 Fetched1 Skipped2 Failed0", res)
	}
	rec, _ := st.GetRecord("new1")
	if rec.Status != store.StatusPending {
		t.Errorf("new1 status=%s", rec.Status)
	}
	if wake.n.Load() < 1 {
		t.Error("wake not called")
	}
}

// ---------- Run state machine ----------

func TestRunInGameToMenusFetchesMatch(t *testing.T) {
	fake := baseFake()
	fake.presenceFn = func(call int) (riot.PresenceInfo, error) {
		if call == 1 {
			return riot.PresenceInfo{State: riot.StateInGame, MatchID: "run-m1"}, nil
		}
		return riot.PresenceInfo{State: riot.StateMenus}, nil
	}
	events := &eventCollector{}
	m, st, wake := newTestMonitor(t, fake, true, events)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)

	waitFor(t, "fetched record", func() bool {
		rec, ok := st.GetRecord("run-m1")
		return ok && rec.Status == store.StatusPending
	})
	if wake.n.Load() < 1 {
		t.Error("wake not called")
	}
	if !events.has("state_changed") {
		t.Error("state_changed event missing")
	}
	snap := m.Snapshot()
	if !snap.Connected || snap.GameState != riot.StateMenus {
		t.Errorf("snap=%+v", snap)
	}
}

func TestRunInGameEmptyMatchIDUsesCurrentGame(t *testing.T) {
	fake := baseFake()
	fake.currentID = "core-m1"
	fake.presenceFn = func(call int) (riot.PresenceInfo, error) {
		if call == 1 {
			return riot.PresenceInfo{State: riot.StateInGame, MatchID: ""}, nil
		}
		return riot.PresenceInfo{State: riot.StateMenus}, nil
	}
	m, st, _ := newTestMonitor(t, fake, true, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)
	waitFor(t, "core-m1 saved", func() bool {
		rec, ok := st.GetRecord("core-m1")
		return ok && rec.Status == store.StatusPending
	})
	fake.mu.Lock()
	calls := fake.currentCalls
	fake.mu.Unlock()
	if calls < 1 {
		t.Errorf("GetCurrentGameMatchID calls=%d want >=1", calls)
	}
}

func TestRunPresenceErrorDoesNotTriggerFalseGameEnd(t *testing.T) {
	fake := baseFake()
	fake.presenceFn = func(call int) (riot.PresenceInfo, error) {
		switch call {
		case 1:
			return riot.PresenceInfo{State: riot.StateInGame, MatchID: "should-not-fetch"}, nil
		case 2:
			return riot.PresenceInfo{}, errors.New("presence boom")
		default:
			return riot.PresenceInfo{State: riot.StateMenus}, nil
		}
	}
	events := &eventCollector{}
	m, st, _ := newTestMonitor(t, fake, true, events)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)

	// 再接続して Menus になっても試合取得が発火しないことを確認する。
	time.Sleep(250 * time.Millisecond)
	if _, _, details := fake.counts(); details != 0 {
		t.Errorf("detailCalls=%d want 0 (偽の試合終了が発火した)", details)
	}
	if _, ok := st.GetRecord("should-not-fetch"); ok {
		t.Error("record should not exist")
	}
	connects, disconnects, _ := fake.counts()
	if connects < 2 || disconnects < 1 {
		t.Errorf("connects=%d disconnects=%d want reconnect after error", connects, disconnects)
	}
	_ = events
}

func TestRunLockfileChangedDisconnectsWithoutFetch(t *testing.T) {
	fake := baseFake()
	fake.lockfileChanged = true
	fake.presenceFn = func(call int) (riot.PresenceInfo, error) {
		return riot.PresenceInfo{State: riot.StateMenus}, nil
	}
	m, _, _ := newTestMonitor(t, fake, true, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)
	waitFor(t, "disconnect", func() bool {
		_, d, _ := fake.counts()
		return d >= 1
	})
	if _, _, details := fake.counts(); details != 0 {
		t.Errorf("detailCalls=%d want 0", details)
	}
	if m.Snapshot().GameState == riot.StateMenus && m.Snapshot().Connected {
		// lockfileChanged が立ち続ける間は Menus/接続と見なされない。
		t.Errorf("snap=%+v", m.Snapshot())
	}
}

func TestRunReconnectRetriesConnect(t *testing.T) {
	fake := baseFake()
	fake.connectErr = errors.New("valorant not running")
	events := &eventCollector{}
	m, _, _ := newTestMonitor(t, fake, true, events)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)
	waitFor(t, "connect retries", func() bool {
		c, _, _ := fake.counts()
		return c >= 3
	})
	snap := m.Snapshot()
	if snap.Connected || snap.GameState != riot.StateDisconnected {
		t.Errorf("snap=%+v", snap)
	}
}

func TestSnapshotDefaults(t *testing.T) {
	m, _, _ := newTestMonitor(t, baseFake(), false, nil)
	snap := m.Snapshot()
	if snap.GameState != riot.StateDisconnected || snap.Connected {
		t.Errorf("snap=%+v", snap)
	}
	if snap.UpdatedAt.IsZero() {
		t.Error("UpdatedAt zero")
	}
	if snap.FetchingMatchIDs == nil {
		t.Error("FetchingMatchIDs should be non-nil empty slice")
	}
}

func TestOptionsDefaults(t *testing.T) {
	m := New(baseFake(), mustConfig(t, false), mustStore(t), nil, Options{})
	if m.pollInterval != 3*time.Second {
		t.Errorf("poll=%v", m.pollInterval)
	}
	if m.reconnectInterval != 4*time.Second {
		t.Errorf("reconnect=%v", m.reconnectInterval)
	}
	want := []time.Duration{5, 10, 15, 20, 30, 30, 30, 30, 30, 30}
	if len(m.fetchDelays) != len(want) {
		t.Fatalf("delays=%v", m.fetchDelays)
	}
	for i, w := range want {
		if m.fetchDelays[i] != w*time.Second {
			t.Errorf("delays[%d]=%v want %v", i, m.fetchDelays[i], w*time.Second)
		}
	}
}

func TestAPIStatusCodeTypedOnly(t *testing.T) {
	if got := apiStatusCode(&riot.APIError{StatusCode: 404}); got != 404 {
		t.Errorf("typed 404 = %d, want 404", got)
	}
	wrapped := fmt.Errorf("wrap: %w", &riot.APIError{StatusCode: 429})
	if got := apiStatusCode(wrapped); got != 429 {
		t.Errorf("wrapped 429 = %d, want 429", got)
	}
	// 文字列中の数字（"14030" 等）は誤検知しないこと。
	for _, s := range []string{
		"riot api error: status=403 match 14030",
		"error 40014030 status=400",
		"HTTP 404 in body 14030",
	} {
		if got := apiStatusCode(errors.New(s)); got != 0 {
			t.Errorf("apiStatusCode(%q) = %d, want 0 (string must not be parsed)", s, got)
		}
	}
	if got := apiStatusCode(nil); got != 0 {
		t.Errorf("nil = %d, want 0", got)
	}
}

func TestFetch404ImmediateFail(t *testing.T) {
	fake := baseFake()
	fake.detailFn = func(matchID string, call int) ([]byte, error) {
		return nil, &riot.APIError{StatusCode: 404, Body: "not found 14030"}
	}
	m, st, _ := newTestMonitor(t, fake, true, nil)
	err := m.FetchAndStoreMatch(context.Background(), "m404")
	if err == nil {
		t.Fatal("expected error")
	}
	if _, _, details := fake.counts(); details != 1 {
		t.Errorf("detailCalls=%d want 1 (404即時失敗)", details)
	}
	rec, ok := st.GetRecord("m404")
	if !ok || rec.Status != store.StatusFailed {
		t.Errorf("rec=%+v ok=%v want failed", rec, ok)
	}
}

func TestFetch429Retries(t *testing.T) {
	fake := baseFake()
	fake.detailFn = func(matchID string, call int) ([]byte, error) {
		if call == 1 {
			return nil, &riot.APIError{StatusCode: 429, Body: "rate limited"}
		}
		return []byte(customRaw), nil
	}
	m, st, _ := newTestMonitor(t, fake, true, nil)
	if err := m.FetchAndStoreMatch(context.Background(), "m429"); err != nil {
		t.Fatal(err)
	}
	if _, _, details := fake.counts(); details != 2 {
		t.Errorf("detailCalls=%d want 2 (429リトライ)", details)
	}
	rec, _ := st.GetRecord("m429")
	if rec.Status != store.StatusPending {
		t.Errorf("status=%s", rec.Status)
	}
}

func TestReconnectBackoffExponentialAndCapped(t *testing.T) {
	base := 4 * time.Second
	prevMax := time.Duration(0)
	for attempt := 0; attempt < 8; attempt++ {
		for trial := 0; trial < 20; trial++ {
			d := reconnectBackoff(base, attempt)
			if d > 30*time.Second {
				t.Errorf("attempt=%d backoff=%v exceeds 30s cap", attempt, d)
			}
			if d <= 0 {
				t.Errorf("attempt=%d backoff=%v <=0", attempt, d)
			}
		}
		_ = prevMax
	}
	// attempt が進むほど下限（ジッター無し側）が増えること。
	if reconnectBackoff(base, 3) < reconnectBackoff(base, 0) {
		t.Error("backoff should grow with attempt (compare by repeated sampling min)")
	}
	minAt := func(attempt int) time.Duration {
		mn := 31 * time.Second
		for i := 0; i < 50; i++ {
			if d := reconnectBackoff(base, attempt); d < mn {
				mn = d
			}
		}
		return mn
	}
	if !(minAt(3) > minAt(0)) {
		t.Errorf("min backoff should increase: attempt0=%v attempt3=%v", minAt(0), minAt(3))
	}
	if minAt(20) > 30*time.Second {
		t.Error("large attempt still capped")
	}
}

func TestSyncAlreadyFetchingCountedAsSkipped(t *testing.T) {
	fake := baseFake()
	fake.connected = true
	fake.recent = []riot.MatchHistoryEntry{{MatchID: "busy1"}}
	m, _, _ := newTestMonitor(t, fake, true, nil)
	if !m.tryBeginFetch("busy1") {
		t.Fatal("tryBeginFetch failed")
	}
	defer m.endFetch("busy1")
	res, err := m.SyncRecentCustomMatches(context.Background(), 5)
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped != 1 || res.Fetched != 0 || res.Failed != 0 {
		t.Errorf("res=%+v want Skipped1 Fetched0 Failed0", res)
	}
}

func TestRunCancelWaitsFetchGoroutine(t *testing.T) {
	started := make(chan struct{})
	var once sync.Once
	fake := baseFake()
	fake.presenceFn = func(call int) (riot.PresenceInfo, error) {
		if call == 1 {
			return riot.PresenceInfo{State: riot.StateInGame, MatchID: "block-m1"}, nil
		}
		return riot.PresenceInfo{State: riot.StateMenus}, nil
	}
	fake.detailFn = func(matchID string, call int) ([]byte, error) {
		// テスト側で短い遅延を持つコンテキストを待つため、呼び出し元コンテキストは
		// テストでは観測できない。代わりにブロックして Run 側 cancel を観測する。
		once.Do(func() { close(started) })
		// detailFn には ctx が渡らないため、時間経過で戻りエラーを返す
		// （Run 終了時のグレース＋cancel 後に Fetch が終了することのみ確認する）。
		time.Sleep(50 * time.Millisecond)
		return nil, errors.New("aborted in test")
	}
	events := &eventCollector{}
	m, _, _ := newTestMonitor(t, fake, true, events)
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		m.Run(ctx)
		close(runDone)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("fetch did not start")
	}
	cancel()
	select {
	case <-runDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after cancel (goroutine not tracked?)")
	}
	// Run 戻り時点で取得中リストが空であること（goroutine が追跡・終了している）。
	waitFor(t, "fetching cleared", func() bool {
		return len(m.Snapshot().FetchingMatchIDs) == 0
	})
}

func TestRunRecoversPanicInPollAndCallbacks(t *testing.T) {
	var buf bytes.Buffer
	logger := log.New(&buf, "", log.LstdFlags)
	fake := baseFake()
	fake.presenceFn = func(call int) (riot.PresenceInfo, error) {
		if call == 1 {
			panic("presence boom")
		}
		return riot.PresenceInfo{State: riot.StateMenus}, nil
	}
	events := &eventCollector{}
	// OnEvent が panic してもプロセスが落ちないこと。
	st := mustStore(t)
	m := New(fake, mustConfig(t, true), st, &wakeCounter{}, Options{
		PollInterval:      5 * time.Millisecond,
		ReconnectInterval: 5 * time.Millisecond,
		FetchDelays:       []time.Duration{time.Millisecond},
		Logger:            logger,
		OnEvent: func(ev Event) {
			events.add(ev)
			panic("callback boom")
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)
	waitFor(t, "connected after panic", func() bool {
		return m.Snapshot().Connected
	})
	// panic がログに記録されていること。
	waitFor(t, "panic logged", func() bool {
		return strings.Contains(buf.String(), "panic recovered")
	})
}

// ---------- 第2回レビュー Medium 指摘 (#2〜#5) ----------

func TestSyncRecentCustomMatchesFastDespiteLongFetchDelays(t *testing.T) {
	fake := baseFake()
	fake.connected = true
	fake.recent = []riot.MatchHistoryEntry{
		{MatchID: "sync-fast-1"},
	}
	var firstDetailAt time.Time
	fake.detailFn = func(matchID string, call int) ([]byte, error) {
		if call == 1 {
			firstDetailAt = time.Now()
		}
		return []byte(customRaw), nil
	}
	st := mustStore(t)
	// 既定相当の長い FetchDelays（初回 5s）でも同期は高速完了する。
	m := New(fake, mustConfig(t, true), st, &wakeCounter{}, Options{
		FetchDelays: []time.Duration{5 * time.Second, 10 * time.Second},
	})
	start := time.Now()
	res, err := m.SyncRecentCustomMatches(context.Background(), 10)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	// 初回 5s 待機を挟んでいないことを「初回の試合詳細取得開始が 1 秒未満」で判定する。
	// （完了までの fsync 時間は go test ./... 並列実行時の負荷で変動するため、
	// 同期完了自体は初回遅延 5 秒より短いことで併せて確認する。）
	if firstDetailAt.IsZero() || firstDetailAt.Sub(start) >= time.Second {
		t.Errorf("first GetMatchDetails after %v, want < 1s (初回 5s 待機を挟まない)", firstDetailAt.Sub(start))
	}
	if elapsed >= 5*time.Second {
		t.Errorf("SyncRecentCustomMatches took %v, want < 5s (初回 5s 待機を挟まない)", elapsed)
	}
	if res.Checked != 1 || res.Fetched != 1 || res.Failed != 0 {
		t.Errorf("res=%+v want Checked1 Fetched1 Failed0", res)
	}
	if _, _, details := fake.counts(); details != 1 {
		t.Errorf("detailCalls=%d want 1", details)
	}
}

func TestSyncDelaysPrependZeroForLongDelays(t *testing.T) {
	m := New(baseFake(), mustConfig(t, true), mustStore(t), nil, Options{
		FetchDelays: []time.Duration{5 * time.Second, 10 * time.Second},
	})
	d := m.syncDelays()
	if len(d) == 0 || d[0] != 0 {
		t.Fatalf("syncDelays=%v want first element 0", d)
	}
	for _, v := range d {
		if v > 5*time.Second {
			t.Errorf("syncDelays=%v contains long delay %v", d, v)
		}
	}
	// 極短の FetchDelays はそのまま従う。
	m2 := New(baseFake(), mustConfig(t, true), mustStore(t), nil, Options{
		FetchDelays: []time.Duration{time.Millisecond},
	})
	if got := m2.syncDelays(); len(got) != 1 || got[0] != time.Millisecond {
		t.Errorf("short syncDelays=%v want [1ms]", got)
	}
}

func TestFetchCancelledDuringInitialDelaySavesFailedRecord(t *testing.T) {
	fake := baseFake()
	st := mustStore(t)
	m := New(fake, mustConfig(t, true), st, nil, Options{
		FetchDelays: []time.Duration{5 * time.Second, 10 * time.Second},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	err := m.FetchAndStoreMatch(ctx, "cancelled-m1")
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v want context.Canceled", err)
	}
	if elapsed >= 2*time.Second {
		t.Errorf("took %v, want prompt cancellation during 5s initial delay", elapsed)
	}
	rec, ok := st.GetRecord("cancelled-m1")
	if !ok {
		t.Fatal("StatusFailed record should remain after cancel")
	}
	if rec.Status != store.StatusFailed {
		t.Errorf("status=%s want failed", rec.Status)
	}
	want := "取得中にアプリが終了されたため中断しました（次回起動後に「直近のカスタムを取り込む」で再取得できます）"
	if rec.LastError != want {
		t.Errorf("LastError=%q want %q", rec.LastError, want)
	}
	// StatusFailed は HasMatch == false のため次回の同期で回収可能。
	if st.HasMatch("cancelled-m1") {
		t.Error("HasMatch should be false for cancelled (failed) record")
	}
}

func TestFetchIgnoresOrphanRaw(t *testing.T) {
	fake := baseFake()
	m, st, _ := newTestMonitor(t, fake, true, nil)
	// 台帳なし raw ファイルのみ（孤児）。
	if _, err := st.SaveRawMatch("orphan1", []byte(customRaw)); err != nil {
		t.Fatal(err)
	}
	if st.HasMatch("orphan1") {
		t.Fatal("orphan raw only should be HasMatch == false")
	}
	if err := m.FetchAndStoreMatch(context.Background(), "orphan1"); err != nil {
		t.Fatal(err)
	}
	if _, _, details := fake.counts(); details != 1 {
		t.Errorf("detailCalls=%d want 1 (孤児rawでスキップされない)", details)
	}
	rec, _ := st.GetRecord("orphan1")
	if rec.Status != store.StatusPending {
		t.Errorf("status=%s want pending", rec.Status)
	}
}

func TestUpsertFailureDeletesOrphanRaw(t *testing.T) {
	dir := t.TempDir()
	st, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	// records.json をディレクトリ化し、UpsertRecord の persist を失敗させる。
	if err := os.Mkdir(filepath.Join(dir, "records.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	fake := baseFake()
	m := New(fake, mustConfig(t, true), st, &wakeCounter{}, Options{
		FetchDelays: []time.Duration{time.Millisecond},
	})
	err = m.FetchAndStoreMatch(context.Background(), "orphan-upsert1")
	if err == nil {
		t.Fatal("expected error when UpsertRecord fails")
	}
	rawPath := filepath.Join(st.MatchesDir(), "orphan-upsert1.json")
	if _, statErr := os.Stat(rawPath); !os.IsNotExist(statErr) {
		t.Errorf("orphan raw should be deleted after Upsert failure: stat err=%v path=%s", statErr, rawPath)
	}
}
