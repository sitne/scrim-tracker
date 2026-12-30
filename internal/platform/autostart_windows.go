//go:build windows

package platform

import (
	"fmt"
	"strings"
	"syscall"
	"unsafe"
)

// 自動起動レジストリ設定。
const (
	autoStartSubKey = `Software\Microsoft\Windows\CurrentVersion\Run`
	// AutoStartValueName は Run キー配下の値名。
	AutoStartValueName = "ScrimTracker"
)

const (
	hkeyCurrentUser   uintptr = 0x80000001
	keyQueryValue     uintptr = 0x0001
	keySetValue       uintptr = 0x0002
	regSz             uint32  = 1
	errorFileNotFound         = 2
	errorSuccess              = 0
)

var (
	advapi32Auto         = syscall.NewLazyDLL("advapi32.dll")
	procRegOpenKeyExW    = advapi32Auto.NewProc("RegOpenKeyExW")
	procRegQueryValueExW = advapi32Auto.NewProc("RegQueryValueExW")
	procRegSetValueExW   = advapi32Auto.NewProc("RegSetValueExW")
	procRegDeleteValueW  = advapi32Auto.NewProc("RegDeleteValueW")
	procRegCloseKey      = advapi32Auto.NewProc("RegCloseKey")
)

func utf16Ptr(s string) (*uint16, error) {
	return syscall.UTF16PtrFromString(s)
}

// IsAutoStartEnabled は appName の値が Run キーに存在するかを返す。
// 値が存在しない場合は (false, nil)。
func IsAutoStartEnabled(appName string) (bool, error) {
	if strings.TrimSpace(appName) == "" {
		return false, fmt.Errorf("autostart: appName is empty")
	}
	if strings.ContainsRune(appName, '"') || strings.ContainsRune(appName, '\x00') {
		return false, fmt.Errorf("autostart: appName contains forbidden characters")
	}
	subPtr, err := utf16Ptr(autoStartSubKey)
	if err != nil {
		return false, err
	}
	var hKey uintptr
	// RegOpenKeyExW(hkcu, sub, ulOptions=0, samDesired, &hKey)
	r1, _, _ := syscall.SyscallN(
		procRegOpenKeyExW.Addr(),
		hkeyCurrentUser,
		uintptr(unsafe.Pointer(subPtr)),
		0,
		keyQueryValue,
		uintptr(unsafe.Pointer(&hKey)),
	)
	if r1 != errorSuccess {
		return false, fmt.Errorf("autostart: RegOpenKeyExW failed: %d", r1)
	}
	defer func() {
		_, _, _ = syscall.SyscallN(procRegCloseKey.Addr(), hKey)
	}()

	namePtr, err := utf16Ptr(appName)
	if err != nil {
		return false, err
	}
	var typ uint32
	var cb uint32
	// サイズ取得のみ (lpData=NULL)
	r1, _, _ = syscall.SyscallN(
		procRegQueryValueExW.Addr(),
		hKey,
		uintptr(unsafe.Pointer(namePtr)),
		0,
		uintptr(unsafe.Pointer(&typ)),
		0,
		uintptr(unsafe.Pointer(&cb)),
	)
	if r1 == errorFileNotFound {
		return false, nil
	}
	if r1 != errorSuccess {
		return false, fmt.Errorf("autostart: RegQueryValueExW failed: %d", r1)
	}
	return cb > 0, nil
}

// SetAutoStart は自動起動を有効/無効にする。
// enabled=true のとき値データは "\"<exePath>\" <args>"（args 空なら exe のみ）。
// enabled=false のとき値を削除する（未存在エラーは無視）。
func SetAutoStart(appName string, enabled bool, exePath string, args string) error {
	if err := validateAutoStartInput(appName, enabled, exePath); err != nil {
		return err
	}
	if strings.ContainsRune(args, '\x00') {
		return fmt.Errorf("autostart: args contains forbidden characters")
	}
	subPtr, err := utf16Ptr(autoStartSubKey)
	if err != nil {
		return err
	}
	var hKey uintptr
	r1, _, _ := syscall.SyscallN(
		procRegOpenKeyExW.Addr(),
		hkeyCurrentUser,
		uintptr(unsafe.Pointer(subPtr)),
		0,
		keyQueryValue|keySetValue,
		uintptr(unsafe.Pointer(&hKey)),
	)
	if r1 != errorSuccess {
		return fmt.Errorf("autostart: RegOpenKeyExW failed: %d", r1)
	}
	defer func() {
		_, _, _ = syscall.SyscallN(procRegCloseKey.Addr(), hKey)
	}()

	namePtr, err := utf16Ptr(appName)
	if err != nil {
		return err
	}

	if !enabled {
		r1, _, _ = syscall.SyscallN(
			procRegDeleteValueW.Addr(),
			hKey,
			uintptr(unsafe.Pointer(namePtr)),
		)
		if r1 == errorSuccess || r1 == errorFileNotFound {
			return nil
		}
		return fmt.Errorf("autostart: RegDeleteValueW failed: %d", r1)
	}

	dataStr := `"` + exePath + `"`
	if strings.TrimSpace(args) != "" {
		dataStr += " " + strings.TrimSpace(args)
	}
	// UTF-16 エンコード済みデータで cb を正確に計算する（日本語パス等の非 ASCII 対策）。
	utf16Data := encodeUTF16NUL(dataStr)
	cb := uint32(len(utf16Data) * 2)
	r1, _, _ = syscall.SyscallN(
		procRegSetValueExW.Addr(),
		hKey,
		uintptr(unsafe.Pointer(namePtr)),
		0,
		uintptr(regSz),
		uintptr(unsafe.Pointer(&utf16Data[0])),
		uintptr(cb),
	)
	if r1 != errorSuccess {
		return fmt.Errorf("autostart: RegSetValueExW failed: %d", r1)
	}
	return nil
}
