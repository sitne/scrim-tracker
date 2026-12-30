// Package monitor は Riot Client の状態を監視し、試合終了時に
// 試合詳細を取得してローカル保存・アップロードキュー投入を行います。
package monitor

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"sort"
	"sync"
	"time"

	"github.com/sitne/scrim-tracker/internal/config"
	"github.com/sitne/scrim-tracker/internal/riot"
	"github.com/sitne/scrim-tracker/internal/store"
)

// RiotAPI は monitor が必要とする Riot アクセスのインターフェースです。
// *riot.Client がそのまま実装します。
type RiotAPI interface {
	Connect(ctx context.Context) error
	Disconnect()
	IsConnected() bool
	LockfileChanged() (bool, error)
	Identity() riot.Identity
	GetPresence(ctx context.Context) (riot.PresenceInfo, error)
	GetCurrentGameMatchID(ctx context.Context) (string, error)
	GetMatchDetails(ctx context.Context, matchID string) ([]byte, error)
	GetRecentCustomMatches(ctx context.Context, limit int) ([]riot.MatchHistoryEntry, error)
}

var _ RiotAPI = (*riot.Client)(nil)

// UploadWakeup はアップロードキューへの投入通知です。
type UploadWakeup interface {
	Wake()
}

// StatusSnapshot は現在の監視状態のスナップショットです。
type StatusSnapshot struct {
	Connected        bool
	GameState        riot.LoopState
	ActiveMatchID    string
	FetchingMatchIDs []string
	Identity         riot.Identity
	LastError        string
	UpdatedAt        time.Time
}

// Event は通知コールバック用のイベントです。
// Kind は "connected"|"disconnected"|"state_changed"|"match_saved"|
// "match_skipped"|"match_failed"|"coach_forbidden" です。
type Event struct {
	Kind    string
	MatchID string
	Title   string
	Message string
}

// SyncResult は SyncRecentCustomMatches の集計です。
type SyncResult struct {
	Checked int
	Fetched int
	Skipped int
	Failed  int
	Errors  []string
}

// Options は Monitor の生成オプションです。
type Options struct {
	PollInterval      time.Duration
	ReconnectInterval time.Duration
	FetchDelays       []time.Duration
	OnStatusChange    func(StatusSnapshot)
	OnEvent           func(Event)
	// Logger が nil の場合は破棄先ロガー相当（何も出力しません）。
	Logger *log.Logger
}

var defaultFetchDelays = []time.Duration{
	5 * time.Second, 10 * time.Second, 15 * time.Second, 20 * time.Second, 30 * time.Second,
	30 * time.Second, 30 * time.Second, 30 * time.Second, 30 * time.Second, 30 * time.Second,
}

// Monitor は Riot Client のポーリングと試合終了検知を行います。
type Monitor struct {
	api RiotAPI
	cfg *config.Manager
	st  *store.Store
	up  UploadWakeup

	pollInterval      time.Duration
	reconnectInterval time.Duration
	fetchDelays       []time.Duration
	onStatusChange    func(StatusSnapshot)
	onEvent           func(Event)
	logger            *log.Logger

	mu            sync.Mutex
	connected     bool
	gameState     riot.LoopState
	activeMatchID string
	fetching      map[string]bool
	identity      riot.Identity
	lastError     string
	updatedAt     time.Time
	// runCtx/runCancel は試合取得 goroutine の追跡用サブコンテキストです。
	runCtx    context.Context
	runCancel context.CancelFunc
	running   bool
	wg        sync.WaitGroup
}

// New は Monitor を作ります。
func New(api RiotAPI, cfg *config.Manager, st *store.Store, up UploadWakeup, opts Options) *Monitor {
	poll := opts.PollInterval
	if poll <= 0 {
		poll = 3 * time.Second
	}
	reconnect := opts.ReconnectInterval
	if reconnect <= 0 {
		reconnect = 4 * time.Second
	}
	delays := opts.FetchDelays
	if len(delays) == 0 {
		delays = append([]time.Duration(nil), defaultFetchDelays...)
	} else {
		delays = append([]time.Duration(nil), delays...)
	}
	return &Monitor{
		api:               api,
		cfg:               cfg,
		st:                st,
		up:                up,
		pollInterval:      poll,
		reconnectInterval: reconnect,
		fetchDelays:       delays,
		onStatusChange:    opts.OnStatusChange,
		onEvent:           opts.OnEvent,
		logger:            opts.Logger,
		gameState:         riot.StateDisconnected,
		fetching:          make(map[string]bool),
		updatedAt:         time.Now(),
	}
}

// logf は Logger が設定されている場合のみ出力します（nil 安全）。
func (m *Monitor) logf(format string, args ...any) {
	if m == nil || m.logger == nil {
		return
	}
	m.logger.Printf(format, args...)
}

func (m *Monitor) callStatusChange(snap StatusSnapshot) {
	if m == nil || m.onStatusChange == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			m.logf("monitor: OnStatusChange panic recovered: %v", r)
		}
	}()
	m.onStatusChange(snap)
}

// fetchShutdownGrace は Run 終了時に取得 goroutine へ与える短い猶予期間です。
const fetchShutdownGrace = 500 * time.Millisecond

// reconnectBackoff は指数バックオフ（最大30秒、ジッター付き）を返します。
func reconnectBackoff(base time.Duration, attempt int) time.Duration {
	const maxBackoff = 30 * time.Second
	if base <= 0 {
		base = 4 * time.Second
	}
	if attempt < 0 {
		attempt = 0
	}
	d := base
	for i := 0; i < attempt; i++ {
		d *= 2
		if d >= maxBackoff {
			d = maxBackoff
			break
		}
	}
	if d > maxBackoff {
		d = maxBackoff
	}
	span := d / 4
	if span > 0 {
		d += time.Duration(rand.Int64N(int64(span) + 1))
	}
	if d > maxBackoff {
		d = maxBackoff
	}
	return d
}

func (m *Monitor) emitEvent(ev Event) {
	if m == nil || m.onEvent == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			m.logf("monitor: OnEvent panic recovered: %v", r)
		}
	}()
	m.onEvent(ev)
}

// Snapshot は現在の状態のコピーを返します。
func (m *Monitor) Snapshot() StatusSnapshot {
	if m == nil {
		return StatusSnapshot{GameState: riot.StateDisconnected, FetchingMatchIDs: []string{}}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	fetching := make([]string, 0, len(m.fetching))
	for id := range m.fetching {
		fetching = append(fetching, id)
	}
	sort.Strings(fetching)
	updated := m.updatedAt
	if updated.IsZero() {
		updated = time.Now()
	}
	return StatusSnapshot{
		Connected:        m.connected,
		GameState:        m.gameState,
		ActiveMatchID:    m.activeMatchID,
		FetchingMatchIDs: fetching,
		Identity:         m.identity,
		LastError:        m.lastError,
		UpdatedAt:        updated,
	}
}

// applySnapshot は状態を更新し、OnStatusChange を呼びます（コールバックはロック外）。
func (m *Monitor) applySnapshot(mut func()) {
	m.mu.Lock()
	if mut != nil {
		mut()
	}
	m.updatedAt = time.Now()
	snap := m.snapshotLocked()
	cb := m.onStatusChange
	m.mu.Unlock()
	_ = cb
	m.callStatusChange(snap)
}

func (m *Monitor) snapshotLocked() StatusSnapshot {
	fetching := make([]string, 0, len(m.fetching))
	for id := range m.fetching {
		fetching = append(fetching, id)
	}
	sort.Strings(fetching)
	return StatusSnapshot{
		Connected:        m.connected,
		GameState:        m.gameState,
		ActiveMatchID:    m.activeMatchID,
		FetchingMatchIDs: fetching,
		Identity:         m.identity,
		LastError:        m.lastError,
		UpdatedAt:        m.updatedAt,
	}
}

func (m *Monitor) setDisconnected(lastErr string) {
	m.applySnapshot(func() {
		m.connected = false
		m.gameState = riot.StateDisconnected
		m.activeMatchID = ""
		m.identity = riot.Identity{}
		if lastErr != "" {
			m.lastError = lastErr
		}
	})
}

func (m *Monitor) disconnectAndNotify(reason string) {
	if m.api != nil {
		m.api.Disconnect()
	}
	// 重要: ここでは絶対に StateMenus 遷移を起こさない。
	// activeMatchID を捨てて再接続ループへ戻るため、偽の試合終了は発火しない。
	m.setDisconnected(reason)
	m.emitEvent(Event{Kind: "disconnected", Title: "Riot Client から切断されました", Message: reason})
}

// Run は接続確立とポーリングを繰り返すメインループです。
func (m *Monitor) Run(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			m.logf("monitor: Run panic recovered: %v", r)
		}
	}()
	if m == nil || m.api == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		m.logf("monitor: Run already running")
		return
	}
	m.running = true
	// 取得 goroutine 用のサブコンテキスト。親 ctx ではなく Background から作り、
	// Run 終了時は短いグレースを与えてから cancel します。
	runCtx, runCancel := context.WithCancel(context.Background())
	m.runCtx = runCtx
	m.runCancel = runCancel
	m.mu.Unlock()
	defer m.finishRun(runCancel)

	attempt := 0
	for ctx.Err() == nil {
		if err := m.api.Connect(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			m.setDisconnected(err.Error())
			delay := reconnectBackoff(m.reconnectInterval, attempt)
			attempt++
			if !sleepCtx(ctx, delay) {
				return
			}
			continue
		}
		attempt = 0

		m.applySnapshot(func() {
			m.connected = true
			// gameState は次回ポーリングで確定する。切断状態のままにしておくことで
			// 接続直後の Menus を「試合終了」と誤認しない。
			m.identity = m.api.Identity()
			m.lastError = ""
		})
		m.emitEvent(Event{Kind: "connected", Title: "Riot Client に接続しました", Message: "VALORANT の状態監視を開始しました"})

		if !m.pollLoop(ctx) {
			return // ctx 終了
		}
		// 切断された場合は再接続ループへ戻る。
	}
}

// finishRun は取得 goroutine を追跡し、グレース後に cancel してクリーン終了させます。
func (m *Monitor) finishRun(cancel context.CancelFunc) {
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(fetchShutdownGrace):
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			m.logf("monitor: fetch goroutines did not stop within timeout after cancel")
		}
	}
	if cancel != nil {
		// 既に cancel 済みの場合は二重 cancel でも安全。
		defer cancel()
	}
	m.mu.Lock()
	m.runCtx = nil
	m.runCancel = nil
	m.running = false
	m.mu.Unlock()
}

// launchFetch は試合取得 goroutine を WaitGroup で追跡して起動します。
func (m *Monitor) launchFetch(matchID string) {
	m.mu.Lock()
	ctx := m.runCtx
	if ctx == nil {
		ctx = context.Background()
	}
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		defer func() {
			if r := recover(); r != nil {
				m.logf("monitor: fetch goroutine panic recovered match=%s panic=%v", matchID, r)
			}
		}()
		if err := m.FetchAndStoreMatch(ctx, matchID); err != nil {
			m.logf("monitor: fetch match=%s failed: %v", matchID, err)
		}
	}()
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		select {
		case <-ctx.Done():
			return false
		default:
			return true
		}
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// pollLoop は接続中のポーリングを行います。切断時は true（再接続へ）、
// ctx 終了時は false を返します。
func (m *Monitor) pollLoop(ctx context.Context) bool {
	// 接続直後にも即時1回ポーリングする。
	switch m.pollOnceSafe(ctx) {
	case pollDone:
		return false
	case pollReconnect:
		return true
	}
	ticker := time.NewTicker(m.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			switch m.pollOnceSafe(ctx) {
			case pollDone:
				return false
			case pollReconnect:
				return true
			}
		}
	}
}

// pollOnceSafe は pollOnce のパニックを回復し、常駐プロセスを落としません。
func (m *Monitor) pollOnceSafe(ctx context.Context) (out pollOutcome) {
	defer func() {
		if r := recover(); r != nil {
			m.logf("monitor: pollOnce panic recovered: %v", r)
			out = pollContinue
		}
	}()
	return m.pollOnce(ctx)
}

type pollOutcome int

const (
	pollContinue pollOutcome = iota
	pollReconnect
	pollDone
)

// pollOnce は1回の監視処理を行います。
func (m *Monitor) pollOnce(ctx context.Context) pollOutcome {
	changed, err := m.api.LockfileChanged()
	if err != nil {
		m.disconnectAndNotify(fmt.Sprintf("ロックファイルの確認に失敗しました: %v", err))
		return pollReconnect
	}
	if changed {
		m.disconnectAndNotify("Riot Client のセッションが変更されました（ロックファイルが更新されました）")
		return pollReconnect
	}

	presence, err := m.api.GetPresence(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return pollDone
		}
		m.disconnectAndNotify(fmt.Sprintf("プレゼンスの取得に失敗しました: %v", err))
		return pollReconnect
	}

	newState := presence.State
	if newState == "" {
		newState = riot.StateMenus
	}
	if newState == riot.StateDisconnected {
		m.disconnectAndNotify("Riot Client のプレゼンスが切断状態です")
		return pollReconnect
	}

	m.mu.Lock()
	prevState := m.gameState
	prevActive := m.activeMatchID
	m.mu.Unlock()

	active := prevActive
	var fetchErr error
	if newState == riot.StateInGame {
		active = presence.MatchID
		if active == "" {
			active = prevActive
		}
		if active == "" {
			mid, gerr := m.api.GetCurrentGameMatchID(ctx)
			if gerr != nil {
				fetchErr = gerr // 次回ポーリングで再確認する（切断はしない）
			} else if mid != "" {
				active = mid
			}
		}
	}

	identity := m.api.Identity()
	stateChanged := prevState != newState

	finishedMatchID := ""
	if prevState == riot.StateInGame && newState == riot.StateMenus {
		finishedMatchID = active
		active = ""
	}
	if newState == riot.StateMenus && prevState != riot.StateInGame {
		// 試合中ではない Menus では古い active を保持しない。
		// (InGame→Menus の finishedMatchID は上で取り出し済み)
		active = ""
	}

	lastErr := ""
	if fetchErr != nil {
		lastErr = fetchErr.Error()
	}
	m.applySnapshot(func() {
		m.connected = true
		m.gameState = newState
		m.activeMatchID = active
		m.identity = identity
		m.lastError = lastErr
	})

	if stateChanged {
		m.emitEvent(Event{
			Kind:    "state_changed",
			MatchID: active,
			Title:   "状態が変更されました",
			Message: fmt.Sprintf("%s → %s", prevState, newState),
		})
	}

	if finishedMatchID != "" {
		m.launchFetch(finishedMatchID)
	}
	return pollContinue
}

// apiStatusCode は型付き *riot.APIError 判定のみでステータスコードを取り出します。
// 文字列部分一致は行わないため、ID 中の数字等を誤検知しません。
func apiStatusCode(err error) int {
	if err == nil {
		return 0
	}
	var apiErr *riot.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode != 0 {
		return apiErr.StatusCode
	}
	return 0
}
