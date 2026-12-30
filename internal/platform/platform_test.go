package platform

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"
)

func allKinds() []IconKind {
	return []IconKind{IconIdle, IconConnected, IconInGame, IconWorking, IconError}
}

// pixelAt はトップダウン座標 (x,y) の BGRA を返す。
func pixelAt(ico []byte, x, y int) (b, g, r, a uint8) {
	row := 31 - y // ボトムアップ
	off := 62 + (row*32+x)*4
	return ico[off], ico[off+1], ico[off+2], ico[off+3]
}

func TestBuildIconBytesStructure(t *testing.T) {
	const wantLen = 6 + 16 + 40 + 4096 + 128 // 4286
	for _, kind := range allKinds() {
		ico := BuildIconBytes(kind)
		if len(ico) != wantLen {
			t.Fatalf("%s: len = %d, want %d", kind, len(ico), wantLen)
		}
		// ICONDIR
		if got := binary.LittleEndian.Uint16(ico[0:]); got != 0 {
			t.Errorf("%s: reserved = %d", kind, got)
		}
		if got := binary.LittleEndian.Uint16(ico[2:]); got != 1 {
			t.Errorf("%s: type = %d, want 1", kind, got)
		}
		if got := binary.LittleEndian.Uint16(ico[4:]); got != 1 {
			t.Errorf("%s: count = %d, want 1", kind, got)
		}
		// ICONDIRENTRY
		e := ico[6:22]
		if e[0] != 32 || e[1] != 32 {
			t.Errorf("%s: entry size = %dx%d, want 32x32", kind, e[0], e[1])
		}
		if got := binary.LittleEndian.Uint16(e[6:]); got != 32 {
			t.Errorf("%s: bitcount = %d, want 32", kind, got)
		}
		if got := binary.LittleEndian.Uint32(e[8:]); got != 4264 {
			t.Errorf("%s: bytesInRes = %d, want 4264", kind, got)
		}
		if got := binary.LittleEndian.Uint32(e[12:]); got != 22 {
			t.Errorf("%s: imageOffset = %d, want 22", kind, got)
		}
		// BITMAPINFOHEADER
		h := ico[22:62]
		if got := binary.LittleEndian.Uint32(h[0:]); got != 40 {
			t.Errorf("%s: biSize = %d, want 40", kind, got)
		}
		if got := binary.LittleEndian.Uint32(h[4:]); got != 32 {
			t.Errorf("%s: biWidth = %d, want 32", kind, got)
		}
		if got := binary.LittleEndian.Uint32(h[8:]); got != 64 {
			t.Errorf("%s: biHeight = %d, want 64 (XOR+AND)", kind, got)
		}
		if got := binary.LittleEndian.Uint16(h[14:]); got != 32 {
			t.Errorf("%s: biBitCount = %d, want 32", kind, got)
		}
		if got := binary.LittleEndian.Uint32(h[20:]); got != 4224 {
			t.Errorf("%s: biSizeImage = %d, want 4224", kind, got)
		}
		// 非ゼロピクセルがあること & V マークの白ピクセル
		nonZero := 0
		for i := 62; i < 62+4096; i += 4 {
			if ico[i+3] != 0 {
				nonZero++
			}
		}
		if nonZero == 0 {
			t.Errorf("%s: no opaque pixels", kind)
		}
		if nonZero >= 32*32 {
			t.Errorf("%s: all pixels opaque (corners should be transparent)", kind)
		}
		// 角は透明
		if _, _, _, a := pixelAt(ico, 0, 0); a != 0 {
			t.Errorf("%s: corner (0,0) alpha = %d, want 0", kind, a)
		}
		// 中央付近の V 下端は白
		b, g, r, a := pixelAt(ico, 15, 22)
		if a != 0xFF || r != 0xFF || g != 0xFF || b != 0xFF {
			t.Errorf("%s: V pixel (15,22) = BGRA(%d,%d,%d,%d), want white opaque", kind, b, g, r, a)
		}
		// ANDマスク: 左上角バイトにビットが立つこと
		mask := ico[62+4096:]
		if mask[(31)*4+0]&0x80 == 0 {
			t.Errorf("%s: AND mask corner bit not set", kind)
		}
	}
}

func TestBuildIconBytesColorsDifferPerKind(t *testing.T) {
	seen := map[string]IconKind{}
	for _, kind := range allKinds() {
		ico := BuildIconBytes(kind)
		// バッジ上部中央 (16,4) は背景色のはず (Vの上)。
		b, g, r, a := pixelAt(ico, 16, 4)
		if a != 0xFF || r == 0xFF && g == 0xFF && b == 0xFF {
			t.Fatalf("%s: badge pixel unexpected BGRA(%d,%d,%d,%d)", kind, b, g, r, a)
		}
		key := fmt.Sprintf("%d,%d,%d", r, g, b)
		if prev, dup := seen[key]; dup {
			t.Errorf("kinds %s and %s share badge color %s", prev, kind, key)
		}
		seen[key] = kind
	}
	// VALORANT レッドの正確性
	ico := BuildIconBytes(IconInGame)
	b, g, r, _ := pixelAt(ico, 16, 4)
	if r != 0xFF || g != 0x46 || b != 0x55 {
		t.Errorf("IconInGame badge = RGB(%d,%d,%d), want (255,70,85)", r, g, b)
	}
}

func TestRuntimeInfoRoundTrip(t *testing.T) {
	dir := t.TempDir()
	started := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	info := RuntimeInfo{PID: 4242, UIURL: "http://127.0.0.1:8765/", StartedAt: started}
	if err := WriteRuntimeInfo(dir, info); err != nil {
		t.Fatalf("WriteRuntimeInfo: %v", err)
	}
	got, err := ReadRuntimeInfo(dir)
	if err != nil {
		t.Fatalf("ReadRuntimeInfo: %v", err)
	}
	if got.PID != 4242 || got.UIURL != info.UIURL || !got.StartedAt.Equal(started) {
		t.Fatalf("round trip mismatch: %+v", got)
	}
	// 上書き
	info2 := RuntimeInfo{PID: 777, UIURL: "http://127.0.0.1:9999/", StartedAt: started.Add(time.Hour)}
	if err := WriteRuntimeInfo(dir, info2); err != nil {
		t.Fatal(err)
	}
	got, _ = ReadRuntimeInfo(dir)
	if got.PID != 777 {
		t.Fatalf("overwrite failed: %+v", got)
	}
	// テンポラリファイルが残っていないこと
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("temporary file left behind: %s", e.Name())
		}
	}
	RemoveRuntimeInfo(dir)
	if _, err := ReadRuntimeInfo(dir); err == nil {
		t.Fatal("ReadRuntimeInfo after remove should error")
	}
	// 存在しないファイルの Remove はクラッシュしない
	RemoveRuntimeInfo(dir)
}

func TestOpenURLRejectsDangerousSchemes(t *testing.T) {
	bad := []string{
		"javascript:alert(1)",
		"JaVaScRiPt:alert(1)",
		"file:///C:/Windows/win.ini",
		"ftp://example.com/file",
		"data:text/html,<script>1</script>",
		"vbscript:msgbox(1)",
		"mshta:http://example.com",
		"",
		"://missing-scheme",
		"https://",
		"http://",
		"/relative/path",
		"example.com/no-scheme",
	}
	for _, u := range bad {
		if err := OpenURL(u); err == nil {
			t.Errorf("OpenURL(%q) should be rejected", u)
		}
	}
}

func TestOpenFolderRejectsMissing(t *testing.T) {
	if err := OpenFolder(filepathJoinTemp(t, "does-not-exist-xyz")); err == nil {
		t.Fatal("OpenFolder for missing dir should error")
	}
}

func TestUTF16ByteLenJapanese(t *testing.T) {
	// 日本語パス: UTF-8 バイト数ではなく UTF-16 (NUL終端込み) で計算されること。
	s := `C:\Users\日本語ユーザー\ScrimTracker.exe`
	u16 := encodeUTF16NUL(s)
	if u16[len(u16)-1] != 0 {
		t.Fatal("last uint16 should be NUL")
	}
	want := uint32(len(u16) * 2)
	if got := utf16ByteLen(s); got != want {
		t.Errorf("utf16ByteLen = %d, want %d", got, want)
	}
	// UTF-8 len+1 *2 では日本語分だけ短くなり不一致になること（旧バグの再発防止）。
	utf8Based := uint32(len(s)+1) * 2
	if utf16ByteLen(s) == utf8Based {
		t.Errorf("utf16ByteLen equals utf8-based len for Japanese path; encoding not applied")
	}
	// ASCII の場合は従来通り (len+1)*2。
	if got := utf16ByteLen("abc"); got != 8 {
		t.Errorf("ascii utf16ByteLen = %d, want 8", got)
	}
}

func TestValidateAutoStartInput(t *testing.T) {
	if err := validateAutoStartInput("", true, `C:\app.exe`); err == nil {
		t.Error("empty appName should error")
	}
	if err := validateAutoStartInput("App", true, ""); err == nil {
		t.Error("empty exePath when enabled should error")
	}
	if err := validateAutoStartInput("App", true, `C:\bad"path.exe`); err == nil {
		t.Error("quote in exePath should error")
	}
	if err := validateAutoStartInput("App", true, "C:\\bad\x00path.exe"); err == nil {
		t.Error("NUL in exePath should error")
	}
	if err := validateAutoStartInput(`Bad"Name`, true, `C:\app.exe`); err == nil {
		t.Error("quote in appName should error")
	}
	if err := validateAutoStartInput("App", false, ""); err != nil {
		t.Errorf("disabled with empty exePath should be ok: %v", err)
	}
	if _, err := IsAutoStartEnabled(""); err == nil {
		t.Error("IsAutoStartEnabled empty should error")
	}
}

func TestOpenURLRejectsForbiddenChars(t *testing.T) {
	for _, u := range []string{
		"http://127.0.0.1:8765/ path",
		"http://127.0.0.1:8765/\t",
		"http://127.0.0.1:8765/\"evil",
		"http://127.0.0.1:8765/\n",
	} {
		if _, err := validateAndNormalizeHTTPURL(u); err == nil {
			t.Errorf("validateAndNormalizeHTTPURL(%q) should error", u)
		}
	}
	norm, err := validateAndNormalizeHTTPURL("http://127.0.0.1:8765")
	if err != nil || norm != "http://127.0.0.1:8765" {
		t.Errorf("normalize = %q, %v", norm, err)
	}
}

func TestReadRuntimeInfoRejectsNonLoopbackURL(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "runtime.json"), []byte(`{"pid":1,"ui_url":"https://evil.example.com/steal","started_at":"2026-01-02T03:04:05Z"}`), 0o644)
	info, err := ReadRuntimeInfo(dir)
	if err != nil {
		// エラー返却も許容仕様だが、本実装はクリアを選択する。
		t.Logf("ReadRuntimeInfo error (acceptable): %v", err)
		return
	}
	if info.UIURL != "" {
		t.Errorf("non-loopback UIURL should be cleared, got %q", info.UIURL)
	}
	// 正常なループバックは保持される。
	_ = os.WriteFile(filepath.Join(dir, "runtime.json"), []byte(`{"pid":2,"ui_url":"http://localhost:8765","started_at":"2026-01-02T03:04:05Z"}`), 0o644)
	info, err = ReadRuntimeInfo(dir)
	if err != nil || info.UIURL != "http://localhost:8765" {
		t.Errorf("loopback UIURL should be kept: %+v err=%v", info, err)
	}
}

func TestInstanceLockDoubleReleaseSafe(t *testing.T) {
	lock := &InstanceLock{}
	lock.Release()
	lock.Release()
	var nilLock *InstanceLock
	nilLock.Release()
}

func filepathJoinTemp(t *testing.T, name string) string {
	t.Helper()
	return t.TempDir() + string(os.PathSeparator) + name
}

func TestNOTIFYICONDATAWLayout(t *testing.T) {
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		t.Skipf("layout check only for 64-bit, GOARCH=%s", runtime.GOARCH)
	}
	size := unsafe.Sizeof(NOTIFYICONDATAW{})
	if size != 976 {
		t.Fatalf("sizeof(NOTIFYICONDATAW) = %d, want 976 on 64-bit", size)
	}
	offsets := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"CbSize", unsafe.Offsetof(NOTIFYICONDATAW{}.CbSize), 0},
		{"HWnd", unsafe.Offsetof(NOTIFYICONDATAW{}.HWnd), 8},
		{"UID", unsafe.Offsetof(NOTIFYICONDATAW{}.UID), 16},
		{"UFlags", unsafe.Offsetof(NOTIFYICONDATAW{}.UFlags), 20},
		{"UCallbackMessage", unsafe.Offsetof(NOTIFYICONDATAW{}.UCallbackMessage), 24},
		{"HIcon", unsafe.Offsetof(NOTIFYICONDATAW{}.HIcon), 32},
		{"SzTip", unsafe.Offsetof(NOTIFYICONDATAW{}.SzTip), 40},
		{"DwState", unsafe.Offsetof(NOTIFYICONDATAW{}.DwState), 296},
		{"DwStateMask", unsafe.Offsetof(NOTIFYICONDATAW{}.DwStateMask), 300},
		{"SzInfo", unsafe.Offsetof(NOTIFYICONDATAW{}.SzInfo), 304},
		{"UVersion", unsafe.Offsetof(NOTIFYICONDATAW{}.UVersion), 816},
		{"SzInfoTitle", unsafe.Offsetof(NOTIFYICONDATAW{}.SzInfoTitle), 820},
		{"DwInfoFlags", unsafe.Offsetof(NOTIFYICONDATAW{}.DwInfoFlags), 948},
		{"GuidItem", unsafe.Offsetof(NOTIFYICONDATAW{}.GuidItem), 952},
		{"HBalloonIcon", unsafe.Offsetof(NOTIFYICONDATAW{}.HBalloonIcon), 968},
	}
	for _, o := range offsets {
		if o.got != o.want {
			t.Errorf("offsetof(%s) = %d, want %d", o.name, o.got, o.want)
		}
	}
	nid := NOTIFYICONDATAW{CbSize: uint32(size)}
	if nid.CbSize != 976 {
		t.Errorf("CbSize field = %d", nid.CbSize)
	}
}

func TestSingleInstanceWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows only")
	}
	name := fmt.Sprintf("ScrimTrackerTest_%d_%d", os.Getpid(), time.Now().UnixNano())
	lock1, ok, err := AcquireSingleInstance(name)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if !ok || lock1 == nil {
		t.Fatal("first acquire should succeed")
	}
	lock2, ok2, err := AcquireSingleInstance(name)
	if err != nil {
		t.Fatalf("second acquire err: %v", err)
	}
	if ok2 || lock2 != nil {
		t.Fatalf("second acquire should fail (double instance), got ok=%v lock=%v", ok2, lock2)
	}
	lock1.Release()
	lock3, ok3, err := AcquireSingleInstance(name)
	if err != nil {
		t.Fatalf("re-acquire: %v", err)
	}
	if !ok3 || lock3 == nil {
		t.Fatal("re-acquire after release should succeed")
	}
	lock3.Release()
	// 二重 Release が安全なこと
	lock3.Release()
}

func TestMakeHICONWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows only")
	}
	for _, kind := range allKinds() {
		h, err := MakeHICON(kind)
		if err != nil {
			t.Fatalf("%s: MakeHICON: %v", kind, err)
		}
		if h == 0 {
			t.Fatalf("%s: MakeHICON returned NULL handle", kind)
		}
		if !DestroyHICON(h) {
			t.Errorf("%s: DestroyIcon failed for handle %#x", kind, h)
		}
	}
	// CreateIconFromICOBytes 経由
	h, err := CreateIconFromICOBytes(BuildIconBytes(IconInGame))
	if err != nil || h == 0 {
		t.Fatalf("CreateIconFromICOBytes(InGame) = %#x, %v", h, err)
	}
	DestroyHICON(h)
	// 不正データはエラー
	if _, err := CreateIconFromICOBytes([]byte{1, 2}); err == nil {
		t.Fatal("short icon data should error")
	}
}

func TestAutoStartWindowsRoundTrip(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows only")
	}
	appName := fmt.Sprintf("ScrimTrackerTest_%d", os.Getpid())
	// 読み取りパスは常に検証する（存在しない値 -> false, nil）。
	_ = SetAutoStart(appName, false, "", "") // 前回残りの掃除（失敗してもよい）
	on, err := IsAutoStartEnabled(appName)
	if err != nil {
		t.Fatalf("IsAutoStartEnabled(absent): %v", err)
	}
	if on {
		t.Fatalf("auto-start should be absent initially")
	}
	exe := os.Args[0]
	if err := SetAutoStart(appName, true, exe, "--test"); err != nil {
		if strings.Contains(err.Error(), "failed: 5") {
			t.Skipf("registry write denied in this environment (sandbox?): %v", err)
		}
		t.Fatalf("SetAutoStart(true): %v", err)
	}
	defer SetAutoStart(appName, false, "", "") // cleanup

	on, err = IsAutoStartEnabled(appName)
	if err != nil {
		t.Fatal(err)
	}
	if !on {
		t.Fatal("expected auto-start enabled after set")
	}
	if err := SetAutoStart(appName, false, "", ""); err != nil {
		t.Fatalf("SetAutoStart(false): %v", err)
	}
	on, err = IsAutoStartEnabled(appName)
	if err != nil {
		t.Fatal(err)
	}
	if on {
		t.Fatal("expected auto-start disabled after delete")
	}
	// 未存在状態での再削除はエラーにならない
	if err := SetAutoStart(appName, false, "", ""); err != nil {
		t.Fatalf("delete non-existent should be ignored: %v", err)
	}
}

func TestTrayRunAndStopWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows only")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opened := make(chan struct{}, 1)
	tray := NewTray(TrayState{
		Icon: IconIdle, Tooltip: "ScrimTracker", StatusText: "状態: 待機中",
		RemoteText: "連携先: —", AutoStart: false,
	}, TrayCallbacks{
		OnOpenUI: func() { opened <- struct{}{} },
	})

	errCh := make(chan error, 1)
	go func() { errCh <- tray.Run(ctx) }()

	// ウィンドウ作成待ち。デスクトップのない環境ではスキップ。
	deadline := time.Now().Add(3 * time.Second)
	for tray.Hwnd() == 0 {
		select {
		case err := <-errCh:
			t.Skipf("tray Run could not start in this environment: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			tray.Stop()
			t.Skip("tray window not created within timeout")
		}
		time.Sleep(10 * time.Millisecond)
	}

	tray.UpdateState(TrayState{
		Icon: IconConnected, Tooltip: "接続中", StatusText: "状態: 接続中",
		RemoteText: "連携先: テスト", AutoStart: true,
	})
	if got := tray.State(); got.Icon != IconConnected || !got.AutoStart {
		t.Errorf("state not updated: %+v", got)
	}
	tray.Notify("テスト通知", "メッセージ")
	time.Sleep(100 * time.Millisecond) // NIM_MODIFY 反映猶予

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("Run returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		tray.Stop()
		t.Fatal("Run did not return after ctx cancel")
	}
}
