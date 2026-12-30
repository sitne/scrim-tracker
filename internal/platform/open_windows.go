//go:build windows

package platform

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

var (
	shell32Open       = syscall.NewLazyDLL("shell32.dll")
	procShellExecuteW = shell32Open.NewProc("ShellExecuteW")
	user32Open        = syscall.NewLazyDLL("user32.dll")
	procMessageBoxW   = user32Open.NewProc("MessageBoxW")
)

const (
	swShowNormal = 1
	mbOK         = 0x00000000
	mbIconError  = 0x00000010
)

// OpenURL は http:// または https:// の URL のみを既定ブラウザで開く。
// それ以外のスキーム（javascript:, file:, 等）は拒否する。
// 空白・制御文字・" を拒否し、u.String() で正規化してから開きます。
func OpenURL(rawURL string) error {
	normalized, err := validateAndNormalizeHTTPURL(rawURL)
	if err != nil {
		return err
	}
	return shellExecuteOpen(normalized)
}

// ShowErrorDialog はエラーメッセージをダイアログで表示します（Windows: MessageBoxW）。
func ShowErrorDialog(title, message string) {
	textPtr, err := syscall.UTF16PtrFromString(message)
	if err != nil {
		return
	}
	captionPtr, err := syscall.UTF16PtrFromString(title)
	if err != nil {
		return
	}
	// MessageBoxW(hwnd=NULL, lpText, lpCaption, uType=MB_OK|MB_ICONERROR)
	_, _, _ = syscall.SyscallN(
		procMessageBoxW.Addr(),
		0,
		uintptr(unsafe.Pointer(textPtr)),
		uintptr(unsafe.Pointer(captionPtr)),
		uintptr(mbOK|mbIconError),
	)
}

// OpenFolder はディレクトリをエクスプローラで開く。
func OpenFolder(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("open: not a directory: %s", dir)
	}
	return shellExecuteOpen(dir)
}

func shellExecuteOpen(target string) error {
	verbPtr, err := syscall.UTF16PtrFromString("open")
	if err != nil {
		return err
	}
	filePtr, err := syscall.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	// ShellExecuteW(hwnd=NULL, lpOperation, lpFile, lpParameters=NULL,
	//               lpDirectory=NULL, nShowCmd)
	r1, _, _ := syscall.SyscallN(
		procShellExecuteW.Addr(),
		0,
		uintptr(unsafe.Pointer(verbPtr)),
		uintptr(unsafe.Pointer(filePtr)),
		0,
		0,
		swShowNormal,
	)
	// 戻り値 > 32 が成功、それ以下はエラーコード。
	if r1 <= 32 {
		return fmt.Errorf("open: ShellExecuteW failed (code %d)", r1)
	}
	return nil
}
