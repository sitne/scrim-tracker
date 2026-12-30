//go:build windows

package platform

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"unsafe"
)

// ---- Win32 定数 ----

const (
	WM_NULL    = 0x0000
	WM_CREATE  = 0x0001
	WM_DESTROY = 0x0002
	WM_CLOSE   = 0x0010
	WM_COMMAND = 0x0111

	WM_LBUTTONUP     = 0x0202
	WM_LBUTTONDBLCLK = 0x0203
	WM_RBUTTONUP     = 0x0205
	WM_CONTEXTMENU   = 0x007B

	WM_APP = 0x8000

	// WM_TRAYICON は Shell_NotifyIcon からのコールバックメッセージ。
	WM_TRAYICON = WM_APP + 1
	// WM_TRAYUPDATE は UpdateState からのカスタムメッセージ (WM_APP+2)。
	WM_TRAYUPDATE = WM_APP + 2
	// WM_TRAYNOTIFY は Notify からのカスタムメッセージ。
	WM_TRAYNOTIFY = WM_APP + 3
)

const (
	NIM_ADD        = 0x00000000
	NIM_MODIFY     = 0x00000001
	NIM_DELETE     = 0x00000002
	NIM_SETVERSION = 0x00000004
)

const (
	NIF_MESSAGE = 0x00000001
	NIF_ICON    = 0x00000002
	NIF_TIP     = 0x00000004
	NIF_STATE   = 0x00000008
	NIF_INFO    = 0x00000010
)

const (
	NOTIFYICON_VERSION_4 = 4
	NIIF_INFO            = 0x00000001
)

const (
	MF_STRING    = 0x00000000
	MF_SEPARATOR = 0x00000800
	MF_DISABLED  = 0x00000002
	MF_GRAYED    = 0x00000001
	MF_CHECKED   = 0x00000008
	MF_UNCHECKED = 0x00000000
	MF_DEFAULT   = 0x00001000
	MFS_DEFAULT  = 0x00001000

	TPM_RIGHTBUTTON = 0x0002
	TPM_RETURNCMD   = 0x0100

	MIIM_STATE  = 0x00000001
	MIIM_ID     = 0x00000002
	MIIM_TYPE   = 0x00000010
	MIIM_STRING = 0x00000040
	MFT_STRING  = 0x00000000

	CS_VREDRAW = 0x0001
	CS_HREDRAW = 0x0002
	CS_DBLCLKS = 0x0008

	LR_DEFAULTCOLOR = 0x00000000
)

// トレイメニュー項目 ID。
const (
	menuIDOpenUI          = 1001
	menuIDSyncRecent      = 1002
	menuIDOpenFolder      = 1003
	menuIDToggleAutoStart = 1004
	menuIDQuit            = 1005
)

const trayUID uint32 = 1
const trayClassName = "ScrimTrackerTrayWindow"

// NOTIFYICONDATAW は amd64 Windows の NOTIFYICONDATAW 構造体。
// Go のアライメントが C の 64-bit ABI と一致する配置で定義する。
// フィールド順・型は仕様通り（CbSize, HWnd, UID, UFlags, UCallbackMessage,
// HIcon, SzTip[128], DwState, DwStateMask, SzInfo[256], UVersion,
// SzInfoTitle[64], DwInfoFlags, GuidItem[16], HBalloonIcon）。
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

// notifyIconDataW は NOTIFYICONDATAW の別名。
type notifyIconDataW = NOTIFYICONDATAW

// wndClassExW は amd64 の WNDCLASSEXW。
type wndClassExW struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type winPoint struct {
	X int32
	Y int32
}

type winMsg struct {
	HWnd     uintptr
	Message  uint32
	WParam   uintptr
	LParam   uintptr
	Time     uint32
	Pt       winPoint
	LPrivate uint32
}

// MENUITEMINFOW は amd64 の MENUITEMINFOW。
type menuItemInfoW struct {
	CbSize        uint32
	FMask         uint32
	FType         uint32
	FState        uint32
	WimID         uint32
	HSubMenu      uintptr
	HbmpChecked   uintptr
	HbmpUnchecked uintptr
	DwItemData    uintptr
	DwTypeData    *uint16
	Cch           uint32
	HbmpItem      uintptr
}

// ---- DLL プロシージャ ----

var (
	user32Tray   = syscall.NewLazyDLL("user32.dll")
	shell32Tray  = syscall.NewLazyDLL("shell32.dll")
	kernel32Tray = syscall.NewLazyDLL("kernel32.dll")

	procRegisterClassExW    = user32Tray.NewProc("RegisterClassExW")
	procUnregisterClassW    = user32Tray.NewProc("UnregisterClassW")
	procCreateWindowExW     = user32Tray.NewProc("CreateWindowExW")
	procDestroyWindow       = user32Tray.NewProc("DestroyWindow")
	procDefWindowProcW      = user32Tray.NewProc("DefWindowProcW")
	procGetMessageW         = user32Tray.NewProc("GetMessageW")
	procTranslateMessage    = user32Tray.NewProc("TranslateMessage")
	procDispatchMessageW    = user32Tray.NewProc("DispatchMessageW")
	procPostQuitMessage     = user32Tray.NewProc("PostQuitMessage")
	procPostMessageW        = user32Tray.NewProc("PostMessageW")
	procSetForegroundWindow = user32Tray.NewProc("SetForegroundWindow")
	procCreatePopupMenu     = user32Tray.NewProc("CreatePopupMenu")
	procDestroyMenu         = user32Tray.NewProc("DestroyMenu")
	procAppendMenuW         = user32Tray.NewProc("AppendMenuW")
	procSetMenuItemInfoW    = user32Tray.NewProc("SetMenuItemInfoW")
	procGetCursorPos        = user32Tray.NewProc("GetCursorPos")
	procTrackPopupMenuEx    = user32Tray.NewProc("TrackPopupMenuEx")

	procShellNotifyIconW = shell32Tray.NewProc("Shell_NotifyIconW")

	procGetModuleHandleW         = kernel32Tray.NewProc("GetModuleHandleW")
	procCreateIconFromResourceEx = user32Tray.NewProc("CreateIconFromResourceEx")
	procDestroyIcon              = user32Tray.NewProc("DestroyIcon")
)

// trayWndProc は syscall.NewCallback 経由で使うウィンドウプロシージャ。
var trayWndProcAddr = syscall.NewCallback(trayWndProc)

func trayWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	t := lookupTray(hwnd)
	if t == nil {
		r1, _, _ := syscall.SyscallN(procDefWindowProcW.Addr(), hwnd, uintptr(msg), wParam, lParam)
		return r1
	}
	switch msg {
	case WM_TRAYICON:
		t.handleTrayCallback(wParam, lParam)
		return 0
	case WM_TRAYUPDATE:
		t.applyStateToIcon()
		return 0
	case WM_TRAYNOTIFY:
		t.applyNotify()
		return 0
	case WM_COMMAND:
		t.handleCommand(uint32(wParam & 0xFFFF))
		return 0
	case WM_CLOSE:
		syscall.SyscallN(procDestroyWindow.Addr(), hwnd)
		return 0
	case WM_DESTROY:
		t.removeFromShell()
		syscall.SyscallN(procPostQuitMessage.Addr(), 0)
		return 0
	case WM_CONTEXTMENU:
		t.showContextMenu()
		return 0
	}
	r1, _, _ := syscall.SyscallN(procDefWindowProcW.Addr(), hwnd, uintptr(msg), wParam, lParam)
	return r1
}

// ---- HICON 生成 ----

// MakeHICON は BuildIconBytes(kind) の DIB 部分 (オフセット22以降) から
// CreateIconFromResourceEx で有効な HICON を生成する。呼び出し側が DestroyHICON で解放する。
func MakeHICON(kind IconKind) (uintptr, error) {
	return createHICON(kind)
}

// createHICON は MakeHICON の内部実装。
func createHICON(kind IconKind) (uintptr, error) {
	ico := BuildIconBytes(kind)
	return createIconFromICOBytes(ico)
}

// CreateIconFromICOBytes は ICO バイナリから HICON を生成する。
func CreateIconFromICOBytes(ico []byte) (uintptr, error) {
	return createIconFromICOBytes(ico)
}

func createIconFromICOBytes(ico []byte) (uintptr, error) {
	if len(ico) <= 22 {
		return 0, fmt.Errorf("tray: icon data too short (%d bytes)", len(ico))
	}
	dib := ico[22:]
	// CreateIconFromResourceEx(pbIconBits, cbIconBits, fIcon=TRUE,
	//   dwVer=0x00030000, cxDesired=32, cyDesired=32, flags=LR_DEFAULTCOLOR)
	r1, _, errno := syscall.SyscallN(
		procCreateIconFromResourceEx.Addr(),
		uintptr(unsafe.Pointer(&dib[0])),
		uintptr(len(dib)),
		1, // TRUE
		0x00030000,
		iconSize,
		iconSize,
		LR_DEFAULTCOLOR,
	)
	if r1 == 0 {
		return 0, fmt.Errorf("tray: CreateIconFromResourceEx failed: %v", errno)
	}
	return r1, nil
}

// DestroyHICON は HICON を解放する。
func DestroyHICON(h uintptr) bool {
	if h == 0 {
		return false
	}
	r1, _, _ := syscall.SyscallN(procDestroyIcon.Addr(), h)
	return r1 != 0
}

// ---- Tray ----

// Tray はシステムトレイを表す。
type Tray struct {
	mu           sync.Mutex
	state        TrayState
	cb           TrayCallbacks
	hwnd         uintptr
	icons        map[IconKind]uintptr
	pendingTitle string
	pendingMsg   string
	hasNotify    bool
	quitOnce     sync.Once
	running      bool
}

var (
	traysMu sync.Mutex
	trays   = make(map[uintptr]*Tray)
)

func registerTray(hwnd uintptr, t *Tray) {
	traysMu.Lock()
	trays[hwnd] = t
	traysMu.Unlock()
}

func unregisterTray(hwnd uintptr) {
	traysMu.Lock()
	delete(trays, hwnd)
	traysMu.Unlock()
}

func lookupTray(hwnd uintptr) *Tray {
	traysMu.Lock()
	defer traysMu.Unlock()
	return trays[hwnd]
}

// NewTray はトレイを作成する（まだ画面には出ない。Run で表示される）。
func NewTray(initial TrayState, cb TrayCallbacks) *Tray {
	return &Tray{state: initial, cb: cb, icons: make(map[IconKind]uintptr)}
}

// State は現在の状態スナップショットを返す。
func (t *Tray) State() TrayState {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.state
}

// Hwnd はウィンドウハンドルを返す（Run 実行中のみ有効）。
func (t *Tray) Hwnd() uintptr {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.hwnd
}

// Run はメッセージループを実行し、ctx がキャンセルされるか Stop されるまでブロックする。
func (t *Tray) Run(ctx context.Context) error {
	t.mu.Lock()
	if t.running {
		t.mu.Unlock()
		return fmt.Errorf("tray: already running")
	}
	t.running = true
	t.mu.Unlock()
	done := make(chan struct{})
	defer func() {
		close(done)
		t.mu.Lock()
		t.running = false
		t.mu.Unlock()
	}()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	// 5種の HICON を事前生成。
	kinds := []IconKind{IconIdle, IconConnected, IconInGame, IconWorking, IconError}
	icons := make(map[IconKind]uintptr, len(kinds))
	for _, k := range kinds {
		h, err := createHICON(k)
		if err != nil {
			for _, hh := range icons {
				DestroyHICON(hh)
			}
			return err
		}
		icons[k] = h
	}
	t.mu.Lock()
	t.icons = icons
	t.mu.Unlock()
	defer func() {
		for _, h := range icons {
			DestroyHICON(h)
		}
		t.mu.Lock()
		t.icons = make(map[IconKind]uintptr)
		t.mu.Unlock()
	}()

	hInstance := moduleHandle()
	classNamePtr, err := syscall.UTF16PtrFromString(trayClassName)
	if err != nil {
		return err
	}
	wc := wndClassExW{
		CbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		Style:         CS_HREDRAW | CS_VREDRAW | CS_DBLCLKS,
		LpfnWndProc:   trayWndProcAddr,
		HInstance:     hInstance,
		LpszClassName: classNamePtr,
	}
	r1, _, _ := syscall.SyscallN(procRegisterClassExW.Addr(), uintptr(unsafe.Pointer(&wc)))
	if r1 == 0 {
		// ERROR_CLASS_ALREADY_EXISTS (1410) は前回 Run の残りとして許容する。
		// それ以外の場合は実際にウィンドウ作成に失敗するので続行して確認する。
	}

	hwndMsg := ^uintptr(2) // HWND_MESSAGE = (HWND)-3
	titlePtr, _ := syscall.UTF16PtrFromString(trayClassName)
	r1, _, _ = syscall.SyscallN(
		procCreateWindowExW.Addr(),
		0, // dwExStyle
		uintptr(unsafe.Pointer(classNamePtr)),
		uintptr(unsafe.Pointer(titlePtr)),
		0, // dwStyle (hidden)
		0, 0, 0, 0,
		hwndMsg, // hWndParent
		0,       // hMenu
		hInstance,
		0, // lpParam
	)
	if r1 == 0 {
		return fmt.Errorf("tray: CreateWindowExW failed")
	}
	hwnd := r1
	t.mu.Lock()
	t.hwnd = hwnd
	t.mu.Unlock()
	registerTray(hwnd, t)
	defer unregisterTray(hwnd)

	// シェルへアイコン登録。
	st := t.State()
	if !t.addToShell(st) {
		// NIM_ADD 失敗は致命的として扱う（デスクトップなし環境等）。
		syscall.SyscallN(procDestroyWindow.Addr(), hwnd)
		// detatch: WM_DESTROY が PostQuitMessage するがメッセージループは
		// 回っていない。そのため直接クリーンアップして戻る。
		t.mu.Lock()
		t.hwnd = 0
		t.mu.Unlock()
		return fmt.Errorf("tray: Shell_NotifyIconW(NIM_ADD) failed")
	}
	// バージョン設定 (v4: lParam=マウスメッセージ, wParam=ID)。
	nid := t.buildNID(st, false)
	nid.UVersion = NOTIFYICON_VERSION_4
	nid.UFlags = 0
	syscall.SyscallN(procShellNotifyIconW.Addr(), NIM_SETVERSION, uintptr(unsafe.Pointer(&nid)))

	// ctx.Done を監視して WM_CLOSE をポストする。
	go func() {
		select {
		case <-ctx.Done():
			t.postMessage(WM_CLOSE)
		case <-done:
		}
	}()

	// メッセージループ。
	var msg winMsg
	for {
		r1, _, _ := syscall.SyscallN(
			procGetMessageW.Addr(),
			uintptr(unsafe.Pointer(&msg)),
			0, 0, 0,
		)
		if r1 == 0 {
			break // WM_QUIT
		}
		if int32(r1) < 0 {
			break
		}
		syscall.SyscallN(procTranslateMessage.Addr(), uintptr(unsafe.Pointer(&msg)))
		syscall.SyscallN(procDispatchMessageW.Addr(), uintptr(unsafe.Pointer(&msg)))
	}

	t.removeFromShell()
	t.mu.Lock()
	t.hwnd = 0
	t.mu.Unlock()
	return nil
}

// Stop はメッセージループを終了させる（WM_CLOSE をポスト）。
func (t *Tray) Stop() {
	t.postMessage(WM_CLOSE)
}

func (t *Tray) postMessage(msg uint32) {
	t.mu.Lock()
	hwnd := t.hwnd
	t.mu.Unlock()
	if hwnd == 0 {
		return
	}
	syscall.SyscallN(procPostMessageW.Addr(), hwnd, uintptr(msg), 0, 0)
}

// UpdateState はスレッドセーフに状態を更新し、トレイ表示へ反映する。
func (t *Tray) UpdateState(st TrayState) {
	t.mu.Lock()
	t.state = st
	hwnd := t.hwnd
	t.mu.Unlock()
	if hwnd != 0 {
		syscall.SyscallN(procPostMessageW.Addr(), hwnd, WM_TRAYUPDATE, 0, 0)
	}
}

// Notify はスレッドセーフにバルーン通知を発火する。
func (t *Tray) Notify(title, message string) {
	t.mu.Lock()
	t.pendingTitle = title
	t.pendingMsg = message
	t.hasNotify = true
	hwnd := t.hwnd
	t.mu.Unlock()
	if hwnd != 0 {
		syscall.SyscallN(procPostMessageW.Addr(), hwnd, WM_TRAYNOTIFY, 0, 0)
	}
}

func moduleHandle() uintptr {
	r1, _, _ := syscall.SyscallN(procGetModuleHandleW.Addr(), 0)
	return r1
}

func iconForKind(t *Tray, kind IconKind) uintptr {
	t.mu.Lock()
	defer t.mu.Unlock()
	if h, ok := t.icons[kind]; ok {
		return h
	}
	if h, ok := t.icons[IconIdle]; ok {
		return h
	}
	return 0
}

// buildNID は状態から NOTIFYICONDATAW を構築する（notify=true でバルーン付き）。
func (t *Tray) buildNID(st TrayState, notify bool) NOTIFYICONDATAW {
	t.mu.Lock()
	hwnd := t.hwnd
	title := t.pendingTitle
	message := t.pendingMsg
	hasNotify := t.hasNotify
	t.mu.Unlock()
	return t.buildNIDFrom(st, hwnd, notify, title, message, hasNotify)
}

func (t *Tray) buildNIDFrom(st TrayState, hwnd uintptr, notify bool, title, message string, hasNotify bool) NOTIFYICONDATAW {
	nid := NOTIFYICONDATAW{
		CbSize:           uint32(unsafe.Sizeof(NOTIFYICONDATAW{})),
		HWnd:             hwnd,
		UID:              trayUID,
		UCallbackMessage: WM_TRAYICON,
		HIcon:            iconForKind(t, st.Icon),
	}
	nid.UFlags = NIF_MESSAGE | NIF_ICON | NIF_TIP
	copyUTF16(nid.SzTip[:], truncateRunes(st.Tooltip, 127))
	if notify && hasNotify {
		nid.UFlags |= NIF_INFO
		nid.DwInfoFlags = NIIF_INFO
		copyUTF16(nid.SzInfoTitle[:], truncateRunes(title, 63))
		copyUTF16(nid.SzInfo[:], truncateRunes(message, 255))
	}
	return nid
}

func (t *Tray) addToShell(st TrayState) bool {
	nid := t.buildNID(st, false)
	r1, _, _ := syscall.SyscallN(procShellNotifyIconW.Addr(), NIM_ADD, uintptr(unsafe.Pointer(&nid)))
	return r1 != 0
}

func (t *Tray) removeFromShell() {
	t.mu.Lock()
	hwnd := t.hwnd
	t.mu.Unlock()
	if hwnd == 0 {
		return
	}
	nid := NOTIFYICONDATAW{
		CbSize: uint32(unsafe.Sizeof(NOTIFYICONDATAW{})),
		HWnd:   hwnd,
		UID:    trayUID,
	}
	syscall.SyscallN(procShellNotifyIconW.Addr(), NIM_DELETE, uintptr(unsafe.Pointer(&nid)))
}

func (t *Tray) applyStateToIcon() {
	st := t.State()
	nid := t.buildNID(st, false)
	syscall.SyscallN(procShellNotifyIconW.Addr(), NIM_MODIFY, uintptr(unsafe.Pointer(&nid)))
}

func (t *Tray) applyNotify() {
	// pending の取り出しとクリアを同一ロック内で行う（競合時の通知消失防止）。
	t.mu.Lock()
	if !t.hasNotify {
		t.mu.Unlock()
		return
	}
	title := t.pendingTitle
	message := t.pendingMsg
	hwnd := t.hwnd
	t.hasNotify = false
	t.pendingTitle = ""
	t.pendingMsg = ""
	t.mu.Unlock()
	st := t.State()
	nid := t.buildNIDFrom(st, hwnd, true, title, message, true)
	syscall.SyscallN(procShellNotifyIconW.Addr(), NIM_MODIFY, uintptr(unsafe.Pointer(&nid)))
}

// handleTrayCallback はシェルからのコールバック（v4: lParam=マウスメッセージ）を処理する。
// クリック系はメッセージループをブロックしないよう goroutine で呼ぶ。
func (t *Tray) handleTrayCallback(wParam, lParam uintptr) {
	mouseMsg := uint32(lParam & 0xFFFF)
	// v4 では lParam がマウスメッセージ。旧形式で lParam が 0 の場合は wParam を見る互換も持つ。
	switch mouseMsg {
	case WM_RBUTTONUP, WM_CONTEXTMENU:
		// 右クリックはメッセージスレッドでメニューを出す必要があるため同期処理。
		t.showContextMenu()
	case WM_LBUTTONUP, WM_LBUTTONDBLCLK:
		cb := t.cb.OnOpenUI
		if cb != nil {
			go cb()
		}
	}
}

// handleCommand はメニューコマンドを処理する（すべて非同期）。
func (t *Tray) handleCommand(id uint32) {
	switch id {
	case menuIDOpenUI:
		if f := t.cb.OnOpenUI; f != nil {
			go f()
		}
	case menuIDSyncRecent:
		if f := t.cb.OnSyncRecent; f != nil {
			go f()
		}
	case menuIDOpenFolder:
		if f := t.cb.OnOpenFolder; f != nil {
			go f()
		}
	case menuIDToggleAutoStart:
		st := t.State()
		next := !st.AutoStart
		if f := t.cb.OnToggleAutoStart; f != nil {
			go f(next)
		}
	case menuIDQuit:
		if f := t.cb.OnQuit; f != nil {
			go f()
		} else {
			t.postMessage(WM_CLOSE)
		}
	}
}

func (t *Tray) showContextMenu() {
	t.mu.Lock()
	hwnd := t.hwnd
	st := t.state
	t.mu.Unlock()
	if hwnd == 0 {
		return
	}
	syscall.SyscallN(procSetForegroundWindow.Addr(), hwnd)

	r1, _, _ := syscall.SyscallN(procCreatePopupMenu.Addr())
	if r1 == 0 {
		return
	}
	menu := r1
	defer syscall.SyscallN(procDestroyMenu.Addr(), menu)

	appendItem := func(flags uintptr, id uintptr, text string) {
		textPtr, err := syscall.UTF16PtrFromString(text)
		if err != nil {
			return
		}
		syscall.SyscallN(procAppendMenuW.Addr(), menu, flags, id, uintptr(unsafe.Pointer(textPtr)))
	}
	appendSep := func() {
		syscall.SyscallN(procAppendMenuW.Addr(), menu, MF_SEPARATOR, 0, 0)
	}

	statusLine := st.StatusText
	if statusLine == "" {
		statusLine = "状態: 待機中"
	}
	remoteLine := st.RemoteText
	if remoteLine == "" {
		remoteLine = "連携先: —"
	}

	appendItem(MF_STRING|MF_DISABLED|MF_GRAYED, 0, statusLine)
	appendItem(MF_STRING|MF_DISABLED|MF_GRAYED, 0, remoteLine)
	appendSep()
	appendItem(MF_STRING, menuIDOpenUI, "管理画面を開く")
	// 管理画面を開く を太字 (MFS_DEFAULT) にする。
	setMenuItemBold(menu, menuIDOpenUI)
	appendItem(MF_STRING, menuIDSyncRecent, "直近カスタム取り込み")
	appendItem(MF_STRING, menuIDOpenFolder, "保存フォルダを開く")
	appendSep()
	autoFlags := uintptr(MF_STRING | MF_UNCHECKED)
	if st.AutoStart {
		autoFlags = uintptr(MF_STRING | MF_CHECKED)
	}
	appendItem(autoFlags, menuIDToggleAutoStart, "自動起動")
	appendItem(MF_STRING, menuIDQuit, "終了")

	var pt winPoint
	syscall.SyscallN(procGetCursorPos.Addr(), uintptr(unsafe.Pointer(&pt)))
	cmd, _, _ := syscall.SyscallN(
		procTrackPopupMenuEx.Addr(),
		menu,
		uintptr(TPM_RIGHTBUTTON),
		uintptr(pt.X), uintptr(pt.Y),
		hwnd,
		0, // lpTPMParams = NULL
	)
	// メニューが閉じた直後にフォアグラウンド問題回避のため WM_NULL をポスト。
	syscall.SyscallN(procPostMessageW.Addr(), hwnd, WM_NULL, 0, 0)
	if cmd != 0 {
		t.handleCommand(uint32(cmd & 0xFFFF))
	}
}

func setMenuItemBold(menu, id uintptr) {
	textPtr, err := syscall.UTF16PtrFromString("管理画面を開く")
	if err != nil {
		return
	}
	mii := menuItemInfoW{
		CbSize:     uint32(unsafe.Sizeof(menuItemInfoW{})),
		FMask:      MIIM_STATE | MIIM_ID | MIIM_TYPE | MIIM_STRING,
		FType:      MFT_STRING,
		FState:     MFS_DEFAULT,
		WimID:      uint32(id),
		DwTypeData: textPtr,
	}
	syscall.SyscallN(
		procSetMenuItemInfoW.Addr(),
		menu,
		id,
		0, // FALSE: wID はメニューID
		uintptr(unsafe.Pointer(&mii)),
	)
}

// ---- 文字列ユーティリティ ----

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) > max {
		r = r[:max]
	}
	return string(r)
}

func copyUTF16(dst []uint16, s string) {
	if len(dst) == 0 {
		return
	}
	// 先頭からコピーし、残りは 0 (呼び出し側でゼロ初期化済み前提)。
	u16, err := syscall.UTF16FromString(s)
	if err != nil {
		// サロゲート等で失敗した場合はルーン単位でフォールバック。
		for i, rn := range []rune(s) {
			if i >= len(dst)-1 {
				break
			}
			dst[i] = uint16(rn)
		}
		return
	}
	n := len(u16)
	if n > len(dst)-1 {
		n = len(dst) - 1
	}
	copy(dst, u16[:n])
	dst[n] = 0
}
