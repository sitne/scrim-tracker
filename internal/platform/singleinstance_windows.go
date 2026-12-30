//go:build windows

package platform

import (
	"fmt"
	"sync"
	"syscall"
	"unsafe"
)

// InstanceLock は単一インスタンス用ミュータックスハンドルを保持する。
type InstanceLock struct {
	mu     sync.Mutex
	handle syscall.Handle
}

var (
	kernel32Single         = syscall.NewLazyDLL("kernel32.dll")
	procCreateMutexW       = kernel32Single.NewProc("CreateMutexW")
	procCloseHandleSingle  = kernel32Single.NewProc("CloseHandle")
	procSetLastErrorSingle = kernel32Single.NewProc("SetLastError")
)

const errorAlreadyExists = 183

// AcquireSingleInstance は名前付きミュータックスを取得しようとする。
// 取得できたら (lock, true, nil)。既に存在する場合はハンドルを閉じて
// (nil, false, nil) を返す。その他の失敗はエラーを返す。
func AcquireSingleInstance(name string) (*InstanceLock, bool, error) {
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return nil, false, fmt.Errorf("singleinstance: invalid name: %w", err)
	}
	syscall.SyscallN(procSetLastErrorSingle.Addr(), 0)
	// CreateMutexW(lpMutexAttributes=NULL, bInitialOwner=FALSE, lpName)
	r1, _, errno := syscall.SyscallN(
		procCreateMutexW.Addr(),
		0, // NULL
		0, // FALSE
		uintptr(unsafe.Pointer(namePtr)),
	)
	if r1 == 0 {
		return nil, false, fmt.Errorf("singleinstance: CreateMutexW failed: %v", errno)
	}
	if errno == errorAlreadyExists {
		// 既存インスタンスあり。ハンドルを閉じて false を返す。
		_, _, _ = syscall.SyscallN(procCloseHandleSingle.Addr(), r1)
		return nil, false, nil
	}
	return &InstanceLock{handle: syscall.Handle(r1)}, true, nil
}

// Release はミュータックスハンドルを解放する。二重解放しても安全。
func (l *InstanceLock) Release() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.handle == 0 {
		return
	}
	_, _, _ = syscall.SyscallN(procCloseHandleSingle.Addr(), uintptr(l.handle))
	l.handle = 0
}

// Handle は基底ハンドルを返す（テスト/デバッグ用）。
func (l *InstanceLock) Handle() syscall.Handle {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.handle
}
