package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDefaultConfig(t *testing.T) {
	c := DefaultConfig()
	if !c.CustomOnly || !c.Notifications || !c.SaveLocalCopy {
		t.Errorf("defaults: %+v", c)
	}
	if c.AutoStart {
		t.Errorf("AutoStart should be false: %+v", c)
	}
}

func TestDefaultDataDir(t *testing.T) {
	d := DefaultDataDir()
	if d == "" {
		t.Fatal("empty DefaultDataDir")
	}
	if !strings.HasSuffix(d, "scrim-tracker") {
		t.Errorf("suffix: %q", d)
	}
	if runtime.GOOS == "windows" {
		if v := os.Getenv("LOCALAPPDATA"); v != "" {
			if want := filepath.Join(v, "scrim-tracker"); d != want {
				t.Errorf("DefaultDataDir = %q, want %q", d, want)
			}
		}
	}
}

func TestNormalizeEndpointURL(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"https://example.com/", "https://example.com", false},
		{"https://example.com/api/", "https://example.com/api", false},
		{"  https://example.com/api  ", "https://example.com/api", false},
		{"http://127.0.0.1:8080/", "http://127.0.0.1:8080", false},
		{"http://localhost:3000", "http://localhost:3000", false},
		{"http://example.com", "", true},
		{"ftp://example.com", "", true},
		{"", "", true},
		{"https://", "", true},
		{"not-a-url", "", true},
	}
	for _, tt := range tests {
		got, err := NormalizeEndpointURL(tt.in)
		if tt.wantErr {
			if err == nil {
				t.Errorf("NormalizeEndpointURL(%q): expected error, got %q", tt.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("NormalizeEndpointURL(%q): %v", tt.in, err)
		} else if got != tt.want {
			t.Errorf("NormalizeEndpointURL(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestSetupCodeRoundTrip(t *testing.T) {
	p := SetupPayload{URL: "https://example.com/", Token: " secret ", Label: " main "}
	code, err := EncodeSetupCode(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(code, "vsa1_") {
		t.Errorf("prefix: %q", code)
	}
	got, err := DecodeSetupCode(" \n" + code + "\n ")
	if err != nil {
		t.Fatal(err)
	}
	if got.URL != "https://example.com" || got.Token != "secret" || got.Label != "main" {
		t.Errorf("roundtrip: %+v", got)
	}
}

func TestSetupCodeErrors(t *testing.T) {
	if _, err := EncodeSetupCode(SetupPayload{URL: "http://example.com", Token: "t"}); err == nil {
		t.Error("expected error for http non-localhost")
	}
	if _, err := EncodeSetupCode(SetupPayload{URL: "https://example.com", Token: " "}); err == nil {
		t.Error("expected error for empty token")
	}
	if _, err := DecodeSetupCode(""); err == nil {
		t.Error("expected error for empty code")
	}
	if _, err := DecodeSetupCode("xxxx_abc"); err == nil {
		t.Error("expected error for bad prefix")
	}
	if _, err := DecodeSetupCode("vsa1_!!!"); err == nil {
		t.Error("expected error for bad base64")
	}
}

func TestManagerLifecycle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	m, err := NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("config file should not be created yet, stat err = %v", err)
	}
	if m.ConfigPath() != path {
		t.Errorf("ConfigPath = %q", m.ConfigPath())
	}
	if m.HasRemote() {
		t.Error("HasRemote should be false initially")
	}
	cfg := m.Get()
	if !cfg.CustomOnly || !cfg.Notifications || !cfg.SaveLocalCopy || cfg.AutoStart {
		t.Errorf("initial defaults: %+v", cfg)
	}

	// ApplyManualRemote
	cfg, err = m.ApplyManualRemote("https://example.com/", "tok123", "account-a")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.EndpointURL != "https://example.com" || cfg.Token != "tok123" || cfg.AccountLabel != "account-a" {
		t.Errorf("after manual: %+v", cfg)
	}
	if !m.HasRemote() {
		t.Error("HasRemote should be true")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("config file should exist after update: %v", err)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Errorf(".tmp should not remain, stat err = %v", err)
	}

	// Reload
	m2, err := NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := m2.Get(); got.Token != "tok123" || got.EndpointURL != "https://example.com" {
		t.Errorf("reloaded: %+v", got)
	}

	// ApplySetupCode
	code, err := EncodeSetupCode(SetupPayload{URL: "http://localhost:9000", Token: "tok2", Label: "b"})
	if err != nil {
		t.Fatal(err)
	}
	cfg, payload, err := m2.ApplySetupCode(code)
	if err != nil {
		t.Fatal(err)
	}
	if payload.Token != "tok2" || cfg.EndpointURL != "http://localhost:9000" || cfg.AccountLabel != "b" {
		t.Errorf("after setup code: cfg=%+v payload=%+v", cfg, payload)
	}

	// Update with invalid URL must fail and not persist.
	if _, err := m2.Update(func(c *Config) error {
		c.EndpointURL = "http://example.com"
		return nil
	}); err == nil {
		t.Error("expected validation error")
	}
	if got := m2.Get(); got.EndpointURL != "http://localhost:9000" {
		t.Errorf("should be unchanged after failed update: %+v", got)
	}

	// Get returns a copy.
	copied := m2.Get()
	copied.Token = "mutated"
	if m2.Get().Token == "mutated" {
		t.Error("Get must return a copy")
	}

	// ClearRemote
	cfg, err = m2.ClearRemote()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.EndpointURL != "" || cfg.Token != "" || cfg.AccountLabel != "" || m2.HasRemote() {
		t.Errorf("after clear: %+v hasRemote=%v", cfg, m2.HasRemote())
	}
}

func TestManagerEffectiveDataDir(t *testing.T) {
	m, err := NewManager(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if got := m.EffectiveDataDir(); got != DefaultDataDir() {
		t.Errorf("EffectiveDataDir = %q, want %q", got, DefaultDataDir())
	}
	custom := filepath.Join(t.TempDir(), "data")
	if _, err := m.Update(func(c *Config) error { c.DataDir = custom; return nil }); err != nil {
		t.Fatal(err)
	}
	if got := m.EffectiveDataDir(); got != custom {
		t.Errorf("EffectiveDataDir = %q, want %q", got, custom)
	}
}

func TestManagerManualRemoteValidation(t *testing.T) {
	m, err := NewManager(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.ApplyManualRemote("http://example.com", "tok", ""); err == nil {
		t.Error("expected error for http non-localhost")
	}
	if _, err := m.ApplyManualRemote("https://example.com", "", ""); err == nil {
		t.Error("expected error for empty token")
	}
}

func TestManagerLoadExisting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	content := `{"endpointUrl":"https://example.com/","token":"tok","customOnly":false}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := m.Get()
	if cfg.EndpointURL != "https://example.com" || cfg.Token != "tok" {
		t.Errorf("loaded: %+v", cfg)
	}
	if cfg.CustomOnly {
		t.Errorf("explicit false customOnly should be preserved: %+v", cfg)
	}
	// Missing bool fields fall back to defaults.
	if !cfg.Notifications || !cfg.SaveLocalCopy {
		t.Errorf("missing fields should use defaults: %+v", cfg)
	}
}
