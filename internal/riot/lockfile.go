package riot

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Lockfile は Riot Client の lockfile の内容を表します。
// 形式: name:pid:port:password:protocol
type Lockfile struct {
	Name     string
	PID      int
	Port     int
	Password string
	Protocol string
}

// DefaultLockfilePath は既定の lockfile パスを返します。
// %LOCALAPPDATA%\Riot Games\Riot Client\Config\lockfile
func DefaultLockfilePath() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		home, err := os.UserHomeDir()
		if err == nil && home != "" {
			base = filepath.Join(home, "AppData", "Local")
		}
	}
	return filepath.Join(base, "Riot Games", "Riot Client", "Config", "lockfile")
}

// ReadLockfile は path の lockfile を読み込みます。
func ReadLockfile(path string) (Lockfile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Lockfile{}, fmt.Errorf("read lockfile: %w", err)
	}
	return ParseLockfile(string(data))
}

// ParseLockfile は lockfile の文字列をパースします。
func ParseLockfile(content string) (Lockfile, error) {
	trimmed := strings.TrimSpace(content)
	parts := strings.Split(trimmed, ":")
	if len(parts) != 5 {
		return Lockfile{}, fmt.Errorf("invalid lockfile format: expected 5 fields, got %d", len(parts))
	}
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	pid, err := strconv.Atoi(parts[1])
	if err != nil {
		return Lockfile{}, fmt.Errorf("invalid lockfile pid %q: %w", parts[1], err)
	}
	port, err := strconv.Atoi(parts[2])
	if err != nil {
		return Lockfile{}, fmt.Errorf("invalid lockfile port %q: %w", parts[2], err)
	}
	return Lockfile{
		Name:     parts[0],
		PID:      pid,
		Port:     port,
		Password: parts[3],
		Protocol: parts[4],
	}, nil
}

// String はパスワードを *** で伏せて返します。
func (l Lockfile) String() string {
	return fmt.Sprintf("%s:%d:%d:***:%s", l.Name, l.PID, l.Port, l.Protocol)
}

// Equal は再起動による port/password 等の変化を検知するために使います。
func (l Lockfile) Equal(other Lockfile) bool {
	return l == other
}
