package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateTokenRejectsBad(t *testing.T) {
	bad := []string{"", "   ", "a b", "a\tb", "a\nb", "a\rb", "a\x00b", "a\x1fb", "a\x7fb", strings.Repeat("x", 4097)}
	for _, tok := range bad {
		if err := ValidateToken(tok); err == nil {
			t.Errorf("ValidateToken(%q) expected error", tok)
		}
	}
	good := []string{"tok", "tok-123_ABC.xyz", "  padded  ", strings.Repeat("x", 4096)}
	for _, tok := range good {
		if err := ValidateToken(tok); err != nil {
			t.Errorf("ValidateToken(%q) unexpected: %v", tok, err)
		}
	}
	// Update (non-empty) validates
	m, err := NewManager(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Update(func(c *Config) error { c.Token = "a\x01b"; return nil }); err == nil {
		t.Error("Update with control char token should fail")
	}
	if _, err := m.ApplyManualRemote("https://example.com", "a b", ""); err == nil {
		t.Error("ApplyManualRemote with space token should fail")
	}
	// DecodeSetupCode with bad token: craft via manual JSON (bypass Encode validation)
	if _, err := EncodeSetupCode(SetupPayload{URL: "https://example.com", Token: "a\nb"}); err == nil {
		t.Error("EncodeSetupCode with control token should fail")
	}
}

func TestNormalizeEndpointURLDoesNotLeakUserinfo(t *testing.T) {
	secret := "supersecretuser:password123"
	cases := []string{
		"https://" + secret + "@example.com/path?token=abc#frag",
		"http://" + secret + "@example.com",
		"ftp://" + secret + "@example.com",
	}
	for _, tc := range cases {
		_, err := NormalizeEndpointURL(tc)
		if err == nil {
			t.Errorf("expected error for %q", tc)
			continue
		}
		if strings.Contains(err.Error(), "supersecretuser") || strings.Contains(err.Error(), "password123") || strings.Contains(err.Error(), "token=abc") {
			t.Errorf("error leaks userinfo/query: %q (in=%q)", err.Error(), tc)
		}
	}
}

func TestNewManagerCorruptRecovery(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte("{not json!!!"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(path)
	if err != nil {
		t.Fatalf("corrupt config should recover, got %v", err)
	}
	if !m.Get().SaveLocalCopy || !m.Get().CustomOnly {
		t.Errorf("defaults expected: %+v", m.Get())
	}
	matches, _ := filepath.Glob(path + ".corrupt-*")
	if len(matches) != 1 {
		t.Fatalf("expected 1 corrupt backup, got %v", matches)
	}
	data, _ := os.ReadFile(matches[0])
	if string(data) != "{not json!!!" {
		t.Errorf("backup content=%q", data)
	}
	// After recovery a subsequent Update works and no .config-*.tmp remains.
	if _, err := m.Update(func(c *Config) error { c.Token = "tok"; return nil }); err != nil {
		t.Fatal(err)
	}
	left, _ := filepath.Glob(filepath.Join(dir, ".config-*.tmp"))
	if len(left) != 0 {
		t.Errorf("temp leftovers: %v", left)
	}
}
