// Command scrim-tracker は VALORANT のカスタム試合詳細を
// ローカル保存し、valo-bot (VM) へ自動送信する常駐エージェントです。
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/sitne/scrim-tracker/internal/config"
	"github.com/sitne/scrim-tracker/internal/monitor"
	"github.com/sitne/scrim-tracker/internal/platform"
	"github.com/sitne/scrim-tracker/internal/riot"
	"github.com/sitne/scrim-tracker/internal/store"
	"github.com/sitne/scrim-tracker/internal/uploader"
	"github.com/sitne/scrim-tracker/internal/webui"
)

// Version はエージェントのバージョンです。
// ビルド時に -ldflags "-X main.Version=..." で上書きできます。
var Version = "0.1.0"

// unreachableMessage は valo-bot に接続できないまま連携情報を保存した旨の案内です。
const unreachableMessage = "連携コードを保存しました（現在 valo-bot に接続できないため、復旧後に自動送信されます）"

// TrayController はシステムトレイへの最小インターフェースです（テストでモック可能）。
type TrayController interface {
	UpdateState(platform.TrayState)
	Notify(title, message string)
	Stop()
}

// noopTray はトレイが無い環境 (コンソールモード等) 用の TrayController です。
type noopTray struct{}

func (noopTray) UpdateState(platform.TrayState) {}
func (noopTray) Notify(_, _ string)             {}
func (noopTray) Stop()                          {}

// App は webui.Service の実装です。各パッケージを配線します。
type App struct {
	cfg      *config.Manager
	store    *store.Store
	monitor  *monitor.Monitor
	uploader *uploader.Uploader
	tray     TrayController
	logger   *log.Logger

	exePath string
	// autoStartFn / openFolderFn はテストで差し替え可能です。
	autoStartFn  func(appName string, enabled bool, exePath string, args string) error
	openFolderFn func(dir string) error
	// isAutoStartFn は自動起動の実状態確認です（テストで差し替え可能）。
	isAutoStartFn func(appName string) (bool, error)
}

var _ webui.Service = (*App)(nil)

// AppOptions は NewApp のオプションです。
type AppOptions struct {
	// Tray が nil の場合は noopTray が使われます。
	Tray TrayController
	// Logger が nil の場合は破棄先ロガーが使われます。
	Logger *log.Logger
	// RiotAPI が nil の場合は実 Riot Client が使われます。
	RiotAPI monitor.RiotAPI
	// ExePath が空の場合は os.Executable() が使われます。
	ExePath string
	// MonitorPollInterval / ReconnectInterval が 0 の場合は既定 (3s/4s) です。
	MonitorPollInterval      time.Duration
	MonitorReconnectInterval time.Duration
	// FetchDelays が空の場合は monitor の既定遅延が使われます。
	FetchDelays []time.Duration
	// UploaderHTTPClient / Backoffs / PollInterval は uploader へそのまま渡されます。
	UploaderHTTPClient   *http.Client
	UploaderBackoffs     []time.Duration
	UploaderPollInterval time.Duration
	// AutoStartFn / OpenFolderFn / IsAutoStartFn が nil の場合は platform.* が使われます。
	AutoStartFn   func(appName string, enabled bool, exePath string, args string) error
	OpenFolderFn  func(dir string) error
	IsAutoStartFn func(appName string) (bool, error)
}

// NewApp は App を組み立て、monitor/uploader のコールバックを配線します。
func NewApp(cfg *config.Manager, st *store.Store, opts AppOptions) *App {
	logger := opts.Logger
	if logger == nil {
		logger = log.New(io.Discard, "", log.LstdFlags)
	}
	tray := opts.Tray
	if tray == nil {
		tray = noopTray{}
	}
	exePath := opts.ExePath
	if exePath == "" {
		if p, err := os.Executable(); err == nil && p != "" {
			exePath = p
		}
		// 失敗時は空のままにし、自動起動有効化時にエラーにする（裸名を書かない）。
	}
	a := &App{
		cfg:           cfg,
		store:         st,
		tray:          tray,
		logger:        logger,
		exePath:       exePath,
		autoStartFn:   opts.AutoStartFn,
		openFolderFn:  opts.OpenFolderFn,
		isAutoStartFn: opts.IsAutoStartFn,
	}
	if a.autoStartFn == nil {
		a.autoStartFn = platform.SetAutoStart
	}
	if a.openFolderFn == nil {
		a.openFolderFn = platform.OpenFolder
	}
	if a.isAutoStartFn == nil {
		a.isAutoStartFn = platform.IsAutoStartEnabled
	}

	// uploader (OnEvent は App 経由)
	a.uploader = uploader.New(cfg, st, uploader.Options{
		HTTPClient:    opts.UploaderHTTPClient,
		ClientVersion: Version,
		Backoffs:      opts.UploaderBackoffs,
		PollInterval:  opts.UploaderPollInterval,
		OnEvent:       a.handleUploaderEvent,
	})

	// monitor (UploadWakeup は uploader)
	api := opts.RiotAPI
	if api == nil {
		api = riot.NewClient(riot.Options{})
	}
	a.monitor = monitor.New(api, cfg, st, a.uploader, monitor.Options{
		PollInterval:      opts.MonitorPollInterval,
		ReconnectInterval: opts.MonitorReconnectInterval,
		FetchDelays:       opts.FetchDelays,
		Logger:            logger,
		OnStatusChange: func(monitor.StatusSnapshot) {
			a.SyncTrayState()
		},
		OnEvent: a.handleMonitorEvent,
	})
	return a
}

// --- webui.Service 実装 ---

// Config は現在の設定コピーを返します。
func (a *App) Config() config.Config {
	if a == nil || a.cfg == nil {
		return config.DefaultConfig()
	}
	return a.cfg.Get()
}

// Stats はレコード集計を返します。
func (a *App) Stats() store.SummaryStats {
	if a == nil || a.store == nil {
		return store.SummaryStats{}
	}
	return a.store.Stats()
}

// ListMatches は直近のレコード一覧を返します。
func (a *App) ListMatches(limit int) []store.MatchRecord {
	if a == nil || a.store == nil {
		return []store.MatchRecord{}
	}
	recs := a.store.ListRecords(limit)
	if recs == nil {
		return []store.MatchRecord{}
	}
	return recs
}

// Status は実行時状態を組み立てて返します。
func (a *App) Status() webui.AgentStatus {
	st := webui.AgentStatus{
		Version:    Version,
		MatchesDir: "",
		UpdatedAt:  time.Now(),
	}
	if a == nil {
		st.MatchesDir = ""
		return st
	}
	if a.monitor != nil {
		snap := a.monitor.Snapshot()
		st.Connected = snap.Connected
		st.GameState = string(snap.GameState)
		st.ActiveMatchID = snap.ActiveMatchID
		st.FetchingMatchIDs = snap.FetchingMatchIDs
		st.PUUID = snap.Identity.PUUID
		st.Region = snap.Identity.Region
		st.Shard = snap.Identity.Shard
		st.ClientVersion = snap.Identity.ClientVersion
		st.LastError = snap.LastError
		st.UpdatedAt = snap.UpdatedAt
	}
	if a.uploader != nil {
		st.AuthPaused = a.uploader.IsAuthPaused()
	}
	autoEnabled := false
	if a.isAutoStartFn != nil {
		if v, err := a.isAutoStartFn(platform.AutoStartValueName); err == nil {
			autoEnabled = v
		} else if a.cfg != nil {
			autoEnabled = a.cfg.Get().AutoStart
		}
	} else if a.cfg != nil {
		autoEnabled = a.cfg.Get().AutoStart
	}
	st.AutoStartEnabled = autoEnabled
	if a.store != nil {
		st.MatchesDir = a.store.MatchesDir()
	}
	return st
}

// ApplySetupCode は連携コードを検証・保存し、Ping で疎通確認します。
func (a *App) ApplySetupCode(ctx context.Context, code string) (webui.PingInfo, error) {
	if _, err := config.DecodeSetupCode(code); err != nil {
		return webui.PingInfo{}, err
	}
	prev := a.Config()
	if _, _, err := a.cfg.ApplySetupCode(code); err != nil {
		return webui.PingInfo{}, err
	}
	return a.pingAfterSave(ctx, prev)
}

// ApplyManualRemote は手動入力の連携情報を保存し、Ping で疎通確認します。
func (a *App) ApplyManualRemote(ctx context.Context, endpointURL, token, label string) (webui.PingInfo, error) {
	prev := a.Config()
	if _, err := a.cfg.ApplyManualRemote(endpointURL, token, label); err != nil {
		return webui.PingInfo{}, err
	}
	return a.pingAfterSave(ctx, prev)
}

// pingAfterSave は保存後のリモートへ Ping し、結果に応じてロールバック等を行います。
func (a *App) pingAfterSave(ctx context.Context, prev config.Config) (webui.PingInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	puuid := ""
	if a.monitor != nil {
		puuid = a.monitor.Snapshot().Identity.PUUID
	}
	res, err := a.uploader.Ping(ctx, puuid)
	if err != nil {
		if errors.Is(err, uploader.ErrAuthError) {
			// 間違ったトークンを残さない: 旧設定へロールバック。
			a.restoreRemote(prev)
			a.syncTrayState()
			msg := "認証に失敗しました。連携トークンが無効または失効しています。valo-bot で連携コードを再発行してください"
			if res.Message != "" {
				msg += ": " + res.Message
			}
			a.logf("setup: auth error, rolled back remote config: %v", err)
			return webui.PingInfo{OK: false, Message: msg}, fmt.Errorf("%s: %w", msg, uploader.ErrAuthError)
		}
		// ネットワーク不通等 (VM 停止中・未稼働): 保存したまま案内を返す。
		// 復旧後に uploader の定期再送で自動送信される。
		a.logf("setup: ping unreachable (saved anyway): %v", err)
		a.syncTrayState()
		return webui.PingInfo{OK: false, Message: unreachableMessage}, nil
	}
	if !res.OK {
		// PingResult.OK=false (エラー無し) はサーバー側の失敗として扱う。
		msg := res.Message
		if msg == "" {
			msg = "valo-bot への接続に失敗しました"
		}
		a.syncTrayState()
		return webui.PingInfo{OK: false, Message: msg}, fmt.Errorf("uploader: ping failed: %s", msg)
	}
	// 成功時: 表示名を AccountLabel へ反映し、保留試合の再送を再開する。
	if res.DisplayName != "" {
		if _, err := a.cfg.Update(func(c *config.Config) error {
			c.AccountLabel = res.DisplayName
			return nil
		}); err != nil {
			a.logf("setup: update account label failed: %v", err)
		}
	}
	info := pingInfoFrom(res)
	if a.uploader != nil {
		a.uploader.ResumeAfterAuthUpdate()
	}
	a.syncTrayState()
	return info, nil
}

func pingInfoFrom(res uploader.PingResult) webui.PingInfo {
	return webui.PingInfo{
		OK:          res.OK,
		DisplayName: res.DisplayName,
		DiscordID:   res.DiscordID,
		Slug:        res.Slug,
		LinkedPUUID: res.LinkedPUUID,
		Message:     res.Message,
	}
}

// restoreRemote は prev のリモート接続情報へロールバックします。
func (a *App) restoreRemote(prev config.Config) {
	if a == nil || a.cfg == nil {
		return
	}
	var err error
	if prev.EndpointURL == "" && prev.Token == "" {
		_, err = a.cfg.ClearRemote()
	} else {
		_, err = a.cfg.Update(func(c *config.Config) error {
			c.EndpointURL = prev.EndpointURL
			c.Token = prev.Token
			c.AccountLabel = prev.AccountLabel
			return nil
		})
	}
	if err != nil {
		a.logf("setup: rollback remote config failed: %v", err)
	}
}

// ClearRemote は連携情報を消去します。
func (a *App) ClearRemote() error {
	if a == nil || a.cfg == nil {
		return errors.New("config が未初期化です")
	}
	if _, err := a.cfg.ClearRemote(); err != nil {
		return err
	}
	a.syncTrayState()
	return nil
}

// TestConnection は valo-bot への接続テストを行います。
func (a *App) TestConnection(ctx context.Context) (webui.PingInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	puuid := ""
	if a.monitor != nil {
		puuid = a.monitor.Snapshot().Identity.PUUID
	}
	res, err := a.uploader.Ping(ctx, puuid)
	info := pingInfoFrom(res)
	if err != nil {
		if info.Message == "" {
			info.Message = err.Error()
		}
		info.OK = false
		return info, err
	}
	if !res.OK {
		if info.Message == "" {
			info.Message = "valo-bot への接続に失敗しました"
		}
		return info, fmt.Errorf("uploader: ping failed: %s", info.Message)
	}
	return info, nil
}

// applyAutoStart はレジストリへ自動起動設定を反映します。
// enabled 時に exePath が空（os.Executable 失敗等）ならエラーにし、裸名は書きません。
func (a *App) applyAutoStart(enabled bool) error {
	if enabled && strings.TrimSpace(a.exePath) == "" {
		return errors.New("autostart: 実行ファイルのパスを取得できないため自動起動を有効にできません")
	}
	fn := a.autoStartFn
	if fn == nil {
		fn = platform.SetAutoStart
	}
	return fn(platform.AutoStartValueName, enabled, a.exePath, "--autostart")
}

// ToggleAutoStart は自動起動設定のみを更新します（陳腐な Config コピーで
// 他設定を上書きしません）。
func (a *App) ToggleAutoStart(enabled bool) error {
	if a == nil || a.cfg == nil {
		return errors.New("config が未初期化です")
	}
	cur := a.cfg.Get()
	if err := a.applyAutoStart(enabled); err != nil {
		return fmt.Errorf("autostart の更新に失敗しました: %w", err)
	}
	if _, err := a.cfg.Update(func(c *config.Config) error {
		c.AutoStart = enabled
		return nil
	}); err != nil {
		// 設定保存失敗時はレジストリを元に戻す補償処理を行います。
		if rerr := a.applyAutoStart(cur.AutoStart); rerr != nil {
			a.logf("settings: autostart compensation failed: %v (save err: %v)", rerr, err)
		}
		return err
	}
	a.syncTrayState()
	return nil
}

// UpdateSettings は設定 (カスタムのみ / 自動起動 / 通知) を更新します。
func (a *App) UpdateSettings(customOnly, autoStart, notifications bool) error {
	if a == nil || a.cfg == nil {
		return errors.New("config が未初期化です")
	}
	cur := a.cfg.Get()
	registryChanged := false
	if autoStart != cur.AutoStart {
		if err := a.applyAutoStart(autoStart); err != nil {
			return fmt.Errorf("autostart の更新に失敗しました: %w", err)
		}
		registryChanged = true
	}
	if _, err := a.cfg.Update(func(c *config.Config) error {
		c.CustomOnly = customOnly
		c.AutoStart = autoStart
		c.Notifications = notifications
		return nil
	}); err != nil {
		if registryChanged {
			if rerr := a.applyAutoStart(cur.AutoStart); rerr != nil {
				a.logf("settings: autostart compensation failed: %v (save err: %v)", rerr, err)
			}
		}
		return err
	}
	// カスタムのみ制限が外れた場合は再送対象へ反映する。
	if !customOnly && cur.CustomOnly && a.store != nil {
		n, err := a.store.RequeueUploadable(false)
		if err != nil {
			a.logf("settings: requeue uploadable failed: %v", err)
		} else if n > 0 {
			a.logf("settings: requeued %d match(es) for upload", n)
			if a.uploader != nil {
				a.uploader.Wake()
			}
		}
	}
	a.syncTrayState()
	return nil
}

// RequeueMatch は単一試合を再送キューへ戻します。
func (a *App) RequeueMatch(matchID string) error {
	if a == nil || a.store == nil {
		return errors.New("store が未初期化です")
	}
	if err := a.store.RequeueMatch(matchID); err != nil {
		return err
	}
	if a.uploader != nil {
		a.uploader.Wake()
	}
	return nil
}

// SyncRecentCustom は直近のカスタム試合履歴を取り込みます。
func (a *App) SyncRecentCustom(ctx context.Context) (webui.SyncSummary, error) {
	if a == nil || a.monitor == nil {
		return webui.SyncSummary{}, errors.New("monitor が未初期化です")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := a.monitor.SyncRecentCustomMatches(ctx, 15)
	if err != nil {
		return webui.SyncSummary{
			Checked: res.Checked, Fetched: res.Fetched,
			Skipped: res.Skipped, Failed: res.Failed, Errors: res.Errors,
		}, err
	}
	return webui.SyncSummary{
		Checked: res.Checked,
		Fetched: res.Fetched,
		Skipped: res.Skipped,
		Failed:  res.Failed,
		Errors:  res.Errors,
	}, nil
}

// OpenMatchesFolder は保存フォルダをエクスプローラで開きます。
func (a *App) OpenMatchesFolder() error {
	if a == nil || a.store == nil {
		return errors.New("store が未初期化です")
	}
	fn := a.openFolderFn
	if fn == nil {
		fn = platform.OpenFolder
	}
	return fn(a.store.MatchesDir())
}

// --- トレイ連携 ---

// SyncTrayState は現在の状態からトレイアイコン・ツールチップ・メニュー行を生成します。
func (a *App) SyncTrayState() {
	if a == nil || a.tray == nil {
		return
	}
	st := a.Status()
	cfg := a.Config()

	icon := platform.IconIdle
	statusText := "状態: 待機中"
	tooltip := "ScrimTracker: 待機中"
	switch {
	case st.AuthPaused:
		icon = platform.IconError
		statusText = "状態: 認証エラー（連携を再設定してください）"
		tooltip = "ScrimTracker: 認証エラー"
	case len(st.FetchingMatchIDs) > 0:
		icon = platform.IconWorking
		statusText = "状態: 試合詳細を取得中"
		tooltip = "ScrimTracker: 取得中"
	case st.GameState == string(riot.StateInGame):
		icon = platform.IconInGame
		statusText = "状態: 試合中"
		tooltip = "ScrimTracker: 試合中"
	case st.Connected:
		icon = platform.IconConnected
		statusText = "状態: 接続中（VALORANT待機中）"
		tooltip = "ScrimTracker: 接続中"
	default:
		icon = platform.IconIdle
		statusText = "状態: 未接続（VALORANTを起動してください）"
		tooltip = "ScrimTracker: 未接続"
	}
	if st.LastError != "" && !st.AuthPaused {
		// ツールチップは簡潔に保ち、詳細はステータス行へ含めない。
		_ = st.LastError
	}

	remoteText := "連携先: 未連携"
	if cfg.EndpointURL != "" && cfg.Token != "" {
		label := strings.TrimSpace(cfg.AccountLabel)
		if label != "" {
			remoteText = "連携先: " + label + " (" + cfg.EndpointURL + ")"
		} else {
			remoteText = "連携先: " + cfg.EndpointURL
		}
	}

	a.tray.UpdateState(platform.TrayState{
		Icon:       icon,
		Tooltip:    tooltip,
		StatusText: statusText,
		RemoteText: remoteText,
		AutoStart:  st.AutoStartEnabled,
	})
}

func (a *App) syncTrayState() { a.SyncTrayState() }

// notify はログ出力のうえでトレイ通知を発火します（通知設定が無効ならログのみ）。
func (a *App) notify(title, message string) {
	if a == nil {
		return
	}
	a.logf("notify: %s: %s", title, message)
	if a.cfg != nil && !a.cfg.Get().Notifications {
		return
	}
	if a.tray != nil {
		a.tray.Notify(title, message)
	}
}

func (a *App) logf(format string, args ...any) {
	if a == nil || a.logger == nil {
		return
	}
	a.logger.Printf(format, args...)
}

// --- イベント連携 ---

func (a *App) handleMonitorEvent(ev monitor.Event) {
	a.logf("monitor event [%s] match=%s %s: %s", ev.Kind, ev.MatchID, ev.Title, ev.Message)
	switch ev.Kind {
	case "coach_forbidden", "match_failed":
		a.notify(ev.Title, ev.Message)
	case "match_saved":
		// 未連携のときはバルーンで知らせる（連携済みは送信完了通知で足りる）。
		if a.cfg == nil || !a.cfg.HasRemote() {
			title := ev.Title
			if title == "" {
				title = "試合を保存しました"
			}
			msg := ev.Message
			if msg == "" {
				msg = "試合詳細をローカルに保存しました（未連携のため自動送信されません）"
			}
			a.notify(title, msg)
		}
	}
}

func (a *App) handleUploaderEvent(ev uploader.Event) {
	a.logf("uploader event [%s] match=%s %s: %s", ev.Kind, ev.MatchID, ev.Title, ev.Message)
	switch ev.Kind {
	case "uploaded", "duplicate", "auth_error", "rejected":
		title := ev.Title
		if title == "" {
			switch ev.Kind {
			case "uploaded":
				title = "試合を送信しました"
			case "duplicate":
				title = "重複した試合です"
			case "auth_error":
				title = "認証エラー"
			case "rejected":
				title = "試合が棄却されました"
			}
		}
		a.notify(title, ev.Message)
		a.syncTrayState()
	case "retry_scheduled":
		a.syncTrayState()
	default:
		a.syncTrayState()
	}
}
