//go:build !windows

package platform

import (
	"context"
	"fmt"
	"os"
	"sync"
)

// 非 Windows 用スタブ。公開 API は Windows 実装と揃える。

// InstanceLock は非 Windows 用ダミーロック。
type InstanceLock struct {
	mu     sync.Mutex
	handle uintptr
}

// Handle は基底ハンドルを返す（非 Windows では常に 0）。
func (l *InstanceLock) Handle() uintptr {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.handle
}

// AcquireSingleInstance は非 Windows ではダミーロックを返す。
func AcquireSingleInstance(name string) (*InstanceLock, bool, error) {
	_ = name
	return &InstanceLock{}, true, nil
}

// Release は何もしない。
func (l *InstanceLock) Release() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.handle = 0
	l.mu.Unlock()
}

// AutoStartValueName は Run キー配下の値名（Windows 実装と同値）。
const AutoStartValueName = "ScrimTracker"

// IsAutoStartEnabled は非 Windows では常に false。
func IsAutoStartEnabled(appName string) (bool, error) {
	if err := validateAutoStartInput(appName, false, ""); err != nil {
		return false, err
	}
	return false, nil
}

// SetAutoStart は非 Windows では何もしない。
func SetAutoStart(appName string, enabled bool, exePath string, args string) error {
	if err := validateAutoStartInput(appName, enabled, exePath); err != nil {
		return err
	}
	return nil
}

// validateHTTPURL は http/https のみを許可する共通検証。
func validateHTTPURL(rawURL string) error {
	_, err := validateAndNormalizeHTTPURL(rawURL)
	return err
}

// OpenURL は非 Windows では検証のみ行い、unsupported を返す。
func OpenURL(rawURL string) error {
	normalized, err := validateAndNormalizeHTTPURL(rawURL)
	if err != nil {
		return err
	}
	_ = normalized
	return fmt.Errorf("open: unsupported platform")
}

// ShowErrorDialog は非 Windows では stderr へ出力します。
func ShowErrorDialog(title, message string) {
	fmt.Fprintf(os.Stderr, "%s: %s\n", title, message)
}

// OpenFolder は非 Windows では存在確認のみ行い、unsupported を返す。
func OpenFolder(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("open: not a directory: %s", dir)
	}
	return fmt.Errorf("open: unsupported platform")
}

// NOTIFYICONDATAW はレイアウト検証テスト用に Windows と同定義を持つ。
type NOTIFYICONDATAW struct {
	CbSize           uint32
	HWnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            uintptr
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	UVersion         uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         [16]byte
	HBalloonIcon     uintptr
}

// MakeHICON は非 Windows では unsupported。
func MakeHICON(kind IconKind) (uintptr, error) {
	return 0, fmt.Errorf("tray: unsupported platform")
}

// CreateIconFromICOBytes は非 Windows では unsupported。
func CreateIconFromICOBytes(ico []byte) (uintptr, error) {
	_ = ico
	return 0, fmt.Errorf("tray: unsupported platform")
}

// DestroyHICON は非 Windows では常に false。
func DestroyHICON(h uintptr) bool { return false }

// Tray は非 Windows 用スタブトレイ。
type Tray struct {
	mu      sync.Mutex
	state   TrayState
	cb      TrayCallbacks
	done    chan struct{}
	once    sync.Once
	running bool
}

// NewTray はスタブトレイを作成する。
func NewTray(initial TrayState, cb TrayCallbacks) *Tray {
	return &Tray{state: initial, cb: cb, done: make(chan struct{})}
}

// State は現在の状態スナップショットを返す。
func (t *Tray) State() TrayState {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.state
}

// Hwnd は非 Windows では常に 0。
func (t *Tray) Hwnd() uintptr { return 0 }

// Run は ctx がキャンセルされるか Stop されるまで待機する。
func (t *Tray) Run(ctx context.Context) error {
	t.mu.Lock()
	if t.running {
		t.mu.Unlock()
		return fmt.Errorf("tray: already running")
	}
	t.running = true
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		t.running = false
		t.mu.Unlock()
	}()
	select {
	case <-ctx.Done():
		return nil
	case <-t.done:
		return nil
	}
}

// Stop は Run を終了させる。
func (t *Tray) Stop() {
	t.once.Do(func() { close(t.done) })
}

// UpdateState は状態を保持するだけ（表示なし）。
func (t *Tray) UpdateState(st TrayState) {
	t.mu.Lock()
	t.state = st
	t.mu.Unlock()
}

// Notify は何もしない。
func (t *Tray) Notify(title, message string) {}
