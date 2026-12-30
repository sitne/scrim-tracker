package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/sitne/scrim-tracker/internal/config"
	"github.com/sitne/scrim-tracker/internal/platform"
	"github.com/sitne/scrim-tracker/internal/store"
	"github.com/sitne/scrim-tracker/internal/webui"
)

// logRotateThreshold は agent.log のローテート閾値 (2MB) です。
const logRotateThreshold = 2 << 20

// singleInstanceMutexName は dataDir に対応する名前付き Mutex 名を返します。
func singleInstanceMutexName(dataDir string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(dataDir))))
	return "Local\\ScrimTrackerSingleInstance-" + hex.EncodeToString(sum[:8])
}

// acquireSingleInstanceLock は dataDir 単位の単一インスタンスロック取得を試みます。
func acquireSingleInstanceLock(dataDir string) (*platform.InstanceLock, bool, error) {
	return platform.AcquireSingleInstance(singleInstanceMutexName(dataDir))
}

// fatalExit は致命的エラーを標準エラーへ出し、コンソールモード以外では
// エラーダイアログでユーザーにも見えるようにします。
func fatalExit(consoleMode bool, title, msg string) int {
	fmt.Fprintln(os.Stderr, msg)
	if !consoleMode {
		platform.ShowErrorDialog(title, msg)
	}
	return 1
}

func main() {
	os.Exit(run())
}

func run() int {
	consoleMode := flag.Bool("console", false, "トレイなしコンソールモードで実行")
	openUI := flag.Bool("open-ui", false, "起動時にブラウザで管理画面を開く")
	autostart := flag.Bool("autostart", false, "Windows 自動起動経由で起動 (未連携でもブラウザを自動オープンしない)")
	port := flag.Int("port", 0, "ローカル Web UI ポート (0=自動)")
	dataDirFlag := flag.String("data-dir", "", "データ保存先ディレクトリ上書き")
	versionFlag := flag.Bool("version", false, "バージョンを出力して終了")
	flag.Parse()

	if *versionFlag {
		fmt.Println(Version)
		return 0
	}

	dataDirSpecified := strings.TrimSpace(*dataDirFlag) != ""
	dataDir := *dataDirFlag
	if !dataDirSpecified {
		dataDir = config.DefaultDataDir()
	}

	// 設定マネージャを作成し、保存された DataDir があればそれを優先する。
	cfgMgr, err := config.NewManager(filepath.Join(dataDir, "config.json"))
	if err != nil {
		return fatalExit(*consoleMode, "scrim-tracker 起動エラー", fmt.Sprintf("設定の読み込みに失敗しました: %v", err))
	}
	if !dataDirSpecified {
		if eff := cfgMgr.EffectiveDataDir(); eff != "" && filepath.Clean(eff) != filepath.Clean(dataDir) {
			dataDir = eff
			if m2, err2 := config.NewManager(filepath.Join(dataDir, "config.json")); err2 == nil {
				cfgMgr = m2
			}
		}
	}
	if abs, err := filepath.Abs(dataDir); err == nil {
		dataDir = abs
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return fatalExit(*consoleMode, "scrim-tracker 起動エラー", fmt.Sprintf("データディレクトリの作成に失敗しました: %v", err))
	}

	// 二重起動防止（--console モードでも必ず取得する）。
	var instLock *platform.InstanceLock
	{
		lock, acquired, err := acquireSingleInstanceLock(dataDir)
		if err != nil {
			return fatalExit(*consoleMode, "scrim-tracker 起動エラー", fmt.Sprintf("単一インスタンス確認に失敗しました: %v", err))
		}
		if !acquired {
			if *consoleMode {
				fmt.Fprintf(os.Stderr, "scrim-tracker は既に起動しています（dataDir: %s）。新しいインスタンスは起動しません。既存の管理画面を確認してください。\n", dataDir)
				if info, err := platform.ReadRuntimeInfo(dataDir); err == nil && info.UIURL != "" {
					fmt.Fprintf(os.Stderr, "既存インスタンスの管理画面: %s\n", info.UIURL)
				}
			} else if info, err := platform.ReadRuntimeInfo(dataDir); err == nil && info.UIURL != "" {
				_ = platform.OpenURL(info.UIURL)
			}
			return 0
		}
		instLock = lock
		defer instLock.Release()
	}
	_ = dataDirSpecified

	// ロガー: <dataDir>/agent.log へ追記。起動時に 2MB 超過ならローテート。
	logFile, err := openLogFile(dataDir)
	if err != nil {
		return fatalExit(*consoleMode, "scrim-tracker 起動エラー", fmt.Sprintf("ログファイルを開けませんでした: %v", err))
	}
	defer logFile.Close()
	var logWriter io.Writer = logFile
	if *consoleMode {
		logWriter = io.MultiWriter(os.Stdout, logFile)
	}
	logger := log.New(logWriter, "", log.LstdFlags)
	logger.Printf("scrim-tracker v%s starting (console=%v autostart=%v dataDir=%s)", Version, *consoleMode, *autostart, dataDir)

	// ストア。
	st, err := store.New(dataDir)
	if err != nil {
		logger.Printf("store init failed: %v", err)
		if !*consoleMode {
			platform.ShowErrorDialog("scrim-tracker 起動エラー", fmt.Sprintf("ストアの初期化に失敗しました: %v", err))
		}
		return 1
	}

	exePath, _ := os.Executable()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// トレイ (コンソール以外) と App を相互参照で配線する。
	var app *App
	var srv *webui.Server
	var tray *platform.Tray
	var trayCtrl TrayController
	var syncing atomic.Bool
	if *consoleMode {
		trayCtrl = noopTray{}
	} else {
		tray = platform.NewTray(platform.TrayState{
			Icon:    platform.IconIdle,
			Tooltip: "ScrimTracker: 起動中",
		}, platform.TrayCallbacks{
			OnOpenUI: func() {
				if srv != nil && srv.URL() != "" {
					if err := platform.OpenURL(srv.URL()); err != nil {
						logger.Printf("open UI failed: %v", err)
					}
				}
			},
			OnSyncRecent: func() {
				if app == nil {
					return
				}
				if !syncing.CompareAndSwap(false, true) {
					logger.Printf("sync recent already in progress")
					app.notify("直近カスタム取り込み", "既に取り込み中です")
					return
				}
				defer syncing.Store(false)
				syncCtx, syncCancel := context.WithTimeout(ctx, 60*time.Second)
				defer syncCancel()
				summary, err := app.SyncRecentCustom(syncCtx)
				if err != nil {
					logger.Printf("sync recent failed: %v", err)
					app.notify("直近カスタム取り込み", "失敗しました: "+err.Error())
					return
				}
				logger.Printf("sync recent: checked=%d fetched=%d skipped=%d failed=%d", summary.Checked, summary.Fetched, summary.Skipped, summary.Failed)
				app.notify("直近カスタム取り込み", fmt.Sprintf("確認 %d 件 / 取得 %d 件", summary.Checked, summary.Fetched))
			},
			OnOpenFolder: func() {
				if app == nil {
					return
				}
				if err := app.OpenMatchesFolder(); err != nil {
					logger.Printf("open folder failed: %v", err)
				}
			},
			OnToggleAutoStart: func(next bool) {
				if app == nil {
					return
				}
				if err := app.ToggleAutoStart(next); err != nil {
					logger.Printf("toggle autostart failed: %v", err)
					app.notify("自動起動", "設定の更新に失敗しました: "+err.Error())
				}
			},
			OnQuit: func() {
				logger.Printf("quit requested from tray menu")
				cancel()
			},
		})
		trayCtrl = tray
	}

	app = NewApp(cfgMgr, st, AppOptions{
		Tray:    trayCtrl,
		Logger:  logger,
		ExePath: exePath,
	})
	app.SyncTrayState()

	// ローカル Web UI サーバ。
	srv = webui.New(app, *port)
	uiURL, err := srv.Start(ctx)
	if err != nil {
		logger.Printf("webui start failed: %v", err)
		if !*consoleMode {
			platform.ShowErrorDialog("scrim-tracker 起動エラー", fmt.Sprintf("管理画面サーバの起動に失敗しました: %v", err))
		}
		return 1
	}
	if err := platform.WriteRuntimeInfo(dataDir, platform.RuntimeInfo{
		PID:       os.Getpid(),
		UIURL:     uiURL,
		StartedAt: time.Now(),
	}); err != nil {
		logger.Printf("write runtime info failed: %v", err)
	}

	logger.Printf("webui listening on %s", uiURL)
	if *consoleMode {
		fmt.Printf("管理画面: %s\n", uiURL)
	}

	// バックグラウンドループ。
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		app.monitor.Run(ctx)
	}()
	go func() {
		defer wg.Done()
		app.uploader.Run(ctx)
	}()

	// ブラウザ自動オープン条件。
	// --console のときは --open-ui 明示時のみ開き、それ以外は URL 表示のみ。
	shouldOpen := false
	if *openUI {
		shouldOpen = true
	} else if !*consoleMode && !*autostart && !cfgMgr.HasRemote() {
		shouldOpen = true
	}
	if shouldOpen {
		if err := platform.OpenURL(uiURL); err != nil {
			logger.Printf("open browser failed: %v", err)
		}
	}

	// メインループ: トレイ (GUI) か ctx.Done (コンソール) かでブロック。
	if tray != nil {
		if err := tray.Run(ctx); err != nil {
			logger.Printf("tray run failed: %v", err)
		}
	} else {
		<-ctx.Done()
	}

	cancel()
	// 終了順序: コンテキストキャンセル → srv.Shutdown → wg.Wait() → RemoveRuntimeInfo。
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
	_ = srv.Shutdown(shutdownCtx)
	cancelShutdown()
	// monitor/uploader の終了を待つ (長時間ブロックする場合は諦める)。
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		logger.Printf("shutdown: background loops did not stop within 5s")
	}
	platform.RemoveRuntimeInfo(dataDir)
	if tray != nil {
		tray.Stop()
	}
	logger.Printf("scrim-tracker stopped")
	return 0
}

// openLogFile はローテーション済みの agent.log を追記モードで開きます。
func openLogFile(dataDir string) (*os.File, error) {
	path := filepath.Join(dataDir, "agent.log")
	if info, err := os.Stat(path); err == nil && info.Size() > logRotateThreshold {
		old := path + ".old"
		_ = os.Remove(old)
		_ = os.Rename(path, old)
	}
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
}
