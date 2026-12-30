package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Config はエージェントの設定です。
type Config struct {
	EndpointURL   string `json:"endpointUrl"`
	Token         string `json:"token"`
	AccountLabel  string `json:"accountLabel"`
	CustomOnly    bool   `json:"customOnly"`
	AutoStart     bool   `json:"autoStart"`
	Notifications bool   `json:"notifications"`
	SaveLocalCopy bool   `json:"saveLocalCopy"`
	DataDir       string `json:"dataDir,omitempty"`
}

// DefaultDataDir は既定のデータディレクトリを返します。
// Windows は %LOCALAPPDATA%\scrim-tracker、なければ os.UserConfigDir() 配下です。
func DefaultDataDir() string {
	if runtime.GOOS == "windows" {
		if v := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); v != "" {
			return filepath.Join(v, "scrim-tracker")
		}
	}
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "scrim-tracker")
	}
	// UserConfigDir が失敗する環境向けのフォールバック。
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".scrim-tracker")
	}
	return "scrim-tracker"
}

// DefaultConfig は既定値の Config を返します。
func DefaultConfig() Config {
	return Config{
		CustomOnly:    true,
		AutoStart:     false,
		Notifications: true,
		SaveLocalCopy: true,
	}
}

// validateAndNormalize はコピーされた Config をトリム・正規化し、検証します。
func (c *Config) validateAndNormalize() error {
	c.EndpointURL = strings.TrimSpace(c.EndpointURL)
	c.Token = strings.TrimSpace(c.Token)
	c.AccountLabel = strings.TrimSpace(c.AccountLabel)
	c.DataDir = strings.TrimSpace(c.DataDir)
	if c.Token != "" {
		if err := ValidateToken(c.Token); err != nil {
			return err
		}
	}
	if c.EndpointURL != "" {
		normalized, err := NormalizeEndpointURL(c.EndpointURL)
		if err != nil {
			return err
		}
		c.EndpointURL = normalized
	}
	return nil
}

// MaxTokenLength はトークンの最大長です。
const MaxTokenLength = 4096

// ValidateToken はトークンを検証します。
// 空文字、前後以外の空白、制御文字 (ASCII < 0x20 または 0x7f)、
// 長さ > 4096 を拒否します。前後の空白・改行は許容します（呼び出し側でトリムされる想定）。
func ValidateToken(token string) error {
	t := strings.TrimSpace(token)
	if t == "" {
		return errors.New("config: token is empty")
	}
	if len(t) > MaxTokenLength {
		return errors.New("config: token is too long")
	}
	for _, r := range t {
		if r < 0x20 || r == 0x7f {
			return errors.New("config: token contains control characters or whitespace")
		}
		if r == ' ' || r == '\u00a0' {
			return errors.New("config: token contains whitespace")
		}
		// Unicode 空白全般（内部）は拒否する。
		if r > 0x7f && isUnicodeSpace(r) {
			return errors.New("config: token contains whitespace")
		}
	}
	return nil
}

// validateToken は ValidateToken の別名です。
func validateToken(token string) error { return ValidateToken(token) }

func isUnicodeSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0x85, 0xa0, 0x1680, 0x2000, 0x2001, 0x2002, 0x2003, 0x2004, 0x2005, 0x2006, 0x2007, 0x2008, 0x2009, 0x200a, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000:
		return true
	}
	return false
}

// Manager は config.json の読み書きをスレッドセーフに行います。
type Manager struct {
	mu         sync.RWMutex
	configPath string
	cfg        Config
}

// NewManager は Manager を作ります。
// ファイルが存在しない場合はデフォルト作成せず、メモリ上でデフォルトを保持します。
// configPath が空の場合は <DefaultDataDir>/config.json を使います。
func NewManager(configPath string) (*Manager, error) {
	if strings.TrimSpace(configPath) == "" {
		configPath = filepath.Join(DefaultDataDir(), "config.json")
	}
	m := &Manager{configPath: configPath, cfg: DefaultConfig()}

	data, err := os.ReadFile(configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return m, nil
		}
		return nil, fmt.Errorf("config: read %s: %w", configPath, err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return m, nil
	}
	// DefaultConfig を土台にすることで、欠落フィールドに既定値が効く。
	cfg := DefaultConfig()
	if err := json.Unmarshal(data, &cfg); err != nil {
		// 破損した config.json は起動不能にせず、<path>.corrupt-<unixts> へ
		// ベストエフォートで退避してデフォルト設定で復旧する。
		corruptPath := fmt.Sprintf("%s.corrupt-%d", configPath, time.Now().Unix())
		_ = os.Rename(configPath, corruptPath)
		return m, nil
	}
	if err := cfg.validateAndNormalize(); err != nil {
		return nil, err
	}
	m.cfg = cfg
	return m, nil
}

// Get は現在の Config のコピーを返します。
func (m *Manager) Get() Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg
}

// ConfigPath は設定ファイルのパスを返します。
func (m *Manager) ConfigPath() string {
	return m.configPath
}

// EffectiveDataDir は実際に使うデータディレクトリを返します。
// DataDir が設定されていればそれを、なければ DefaultDataDir() を返します。
func (m *Manager) EffectiveDataDir() string {
	cfg := m.Get()
	if strings.TrimSpace(cfg.DataDir) != "" {
		return cfg.DataDir
	}
	return DefaultDataDir()
}

// HasRemote はリモート接続情報 (EndpointURL + Token) が揃っているか返します。
func (m *Manager) HasRemote() bool {
	cfg := m.Get()
	return cfg.EndpointURL != "" && cfg.Token != ""
}

// Update は fn で Config を変更し、バリデーション後に原子的
// (CreateTemp → Write → Sync → Close → Rename) に書き込みます。
// fn がエラーを返した場合・検証に失敗した場合、変更は保存されません。
//
// 権限について: 作成モード 0600 は POSIX 向けです。Windows では NTFS ACL が
// 適用され 0600 で DACL は設定されないため、保護は %LOCALAPPDATA% 等の
// ユーザーディレクトリの ACL に依存します。
func (m *Manager) Update(fn func(*Config) error) (Config, error) {
	if fn == nil {
		return Config{}, errors.New("config: update function is nil")
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	next := m.cfg
	if err := fn(&next); err != nil {
		return Config{}, err
	}
	if err := next.validateAndNormalize(); err != nil {
		return Config{}, err
	}
	if err := m.persistLocked(next); err != nil {
		return Config{}, err
	}
	m.cfg = next
	return next, nil
}

func (m *Manager) persistLocked(cfg Config) error {
	dir := filepath.Dir(m.configPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("config: create dir %s: %w", dir, err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("config: marshal: %w", err)
	}
	data = append(data, '\n')
	return writeFileAtomic(m.configPath, data)
}

// writeFileAtomic は CreateTemp → Write → Sync → Close → Rename で原子的書き込みをします。
// Windows では 0600 は DACL を設定しないため、保護はユーザーディレクトリの ACL に依存します。
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("config: create temp: %w", err)
	}
	tmpPath := tmp.Name()
	closed := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		_ = os.Remove(tmpPath)
	}()
	// CreateTemp は 0600 で作成されます（Windows では DACL に影響しません）。
	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("config: write tmp: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("config: sync tmp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		closed = true
		return fmt.Errorf("config: close tmp: %w", err)
	}
	closed = true
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("config: rename tmp to %s: %w", path, err)
	}
	return nil
}

// ApplySetupCode は連携コードを適用し、保存後の Config とデコード済み Payload を返します。
func (m *Manager) ApplySetupCode(code string) (Config, SetupPayload, error) {
	payload, err := DecodeSetupCode(code)
	if err != nil {
		return Config{}, SetupPayload{}, err
	}
	if err := ValidateToken(payload.Token); err != nil {
		return Config{}, SetupPayload{}, err
	}
	cfg, err := m.Update(func(c *Config) error {
		c.EndpointURL = payload.URL
		c.Token = payload.Token
		c.AccountLabel = payload.Label
		return nil
	})
	if err != nil {
		return Config{}, SetupPayload{}, err
	}
	return cfg, payload, nil
}

// ApplyManualRemote は手動入力されたリモート接続情報を適用します。
// endpointURL と token は必須です。
func (m *Manager) ApplyManualRemote(endpointURL, token, label string) (Config, error) {
	normalized, err := NormalizeEndpointURL(endpointURL)
	if err != nil {
		return Config{}, err
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return Config{}, errors.New("config: token is empty")
	}
	if err := ValidateToken(token); err != nil {
		return Config{}, err
	}
	label = strings.TrimSpace(label)
	return m.Update(func(c *Config) error {
		c.EndpointURL = normalized
		c.Token = token
		c.AccountLabel = label
		return nil
	})
}

// ClearRemote はリモート接続情報を消去します。
func (m *Manager) ClearRemote() (Config, error) {
	return m.Update(func(c *Config) error {
		c.EndpointURL = ""
		c.Token = ""
		c.AccountLabel = ""
		return nil
	})
}
