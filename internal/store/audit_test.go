package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidateMatchIDReservedAndLength(t *testing.T) {
	bad := []string{"CON", "con", "Con", "PRN", "AUX", "NUL", "COM1", "com9", "LPT1", "lpt9", strings.Repeat("a", 129)}
	for _, id := range bad {
		if err := validateMatchID(id); err == nil {
			t.Errorf("validateMatchID(%q) expected error", id)
		}
	}
	good := []string{"COM10", "CON1", "match-1", strings.Repeat("a", 128)}
	for _, id := range good {
		if err := validateMatchID(id); err != nil {
			t.Errorf("validateMatchID(%q) unexpected %v", id, err)
		}
	}
	s, _ := mustStore(t)
	if _, err := s.SaveRawMatch("CON", []byte(`{}`)); err == nil {
		t.Error("SaveRawMatch CON should fail")
	}
}

func TestLoadSkipsInvalidRecords(t *testing.T) {
	dir := t.TempDir()
	// matches dir needed? New creates it.
	content := `[{"matchId":"good-1","status":"pending"},{"matchId":"CON","status":"pending"},{"matchId":"bad/id","status":"pending"},{"matchId":"","status":"pending"}]`
	if err := os.WriteFile(filepath.Join(dir, "records.json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.GetRecord("good-1"); !ok {
		t.Error("good-1 should load")
	}
	if s.Stats().Total != 1 {
		t.Errorf("total=%d want 1", s.Stats().Total)
	}
}

func TestCorruptRecordsRecovery(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "records.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(dir)
	if err != nil {
		t.Fatalf("corrupt records should recover: %v", err)
	}
	if s.Stats().Total != 0 {
		t.Errorf("empty ledger expected, got %+v", s.Stats())
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "records.json.corrupt-*"))
	if len(matches) != 1 {
		t.Fatalf("expected corrupt backup, got %v", matches)
	}
}

func TestDeleteRawMatch(t *testing.T) {
	s, _ := mustStore(t)
	if err := s.DeleteRawMatch("missing-ok"); err != nil {
		t.Errorf("missing should be nil: %v", err)
	}
	if _, err := s.SaveRawMatch("del1", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRawMatch("del1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadRawMatch("del1"); err == nil {
		t.Error("raw should be gone")
	}
	if err := s.DeleteRawMatch("../evil"); err == nil {
		t.Error("invalid id should error")
	}
	if err := s.DeleteRawMatch("NUL"); err == nil {
		t.Error("reserved should error")
	}
}

func TestDeleteRawMatchClearsLocalPath(t *testing.T) {
	s, dir := mustStore(t)
	now := time.Now().UTC()
	path, err := s.SaveRawMatch("delpath1", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	r := rec("delpath1", now, StatusUploaded, true)
	r.LocalPath = path
	if err := s.UpsertRecord(r); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRawMatch("delpath1"); err != nil {
		t.Fatal(err)
	}
	got, ok := s.GetRecord("delpath1")
	if !ok {
		t.Fatal("record missing after DeleteRawMatch")
	}
	if got.LocalPath != "" {
		t.Errorf("LocalPath=%q want empty after delete", got.LocalPath)
	}
	if got.Status != StatusUploaded {
		t.Errorf("status=%s want uploaded (unchanged)", got.Status)
	}
	// 永続化されていること（再オープンしても空）。
	s2, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	got2, ok := s2.GetRecord("delpath1")
	if !ok || got2.LocalPath != "" {
		t.Errorf("reloaded LocalPath=%q ok=%v want empty", got2.LocalPath, ok)
	}
	// raw が既に無い場合も、残った LocalPath はクリアされる。
	r2 := rec("delpath1", now, StatusUploaded, true)
	r2.LocalPath = path
	if err := s.UpsertRecord(r2); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRawMatch("delpath1"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetRecord("delpath1"); got.LocalPath != "" {
		t.Errorf("second delete: LocalPath=%q want empty", got.LocalPath)
	}
}

func TestPersistFailureDoesNotMutateMemory(t *testing.T) {
	// Make records.json a directory would break rename on Windows usually;
	// instead simulate by pointing recordsPath to a path whose dir is a file.
	s, dir := mustStore(t)
	now := time.Now().UTC()
	if err := s.UpsertRecord(rec("orig", now, StatusPending, true)); err != nil {
		t.Fatal(err)
	}
	// Corrupt persistence target: replace records.json with a directory
	// -> rename of temp file onto a directory fails on Windows/POSIX.
	rp := filepath.Join(dir, "records.json")
	_ = os.Remove(rp)
	if err := os.Mkdir(rp, 0o755); err != nil {
		t.Skipf("cannot setup: %v", err)
	}
	err := s.UpsertRecord(rec("orig", now.Add(time.Hour), StatusUploaded, true))
	if err == nil {
		t.Skip("rename onto directory unexpectedly succeeded on this platform")
	}
	got, ok := s.GetRecord("orig")
	if !ok || got.Status != StatusPending {
		t.Errorf("memory mutated despite persist failure: %+v ok=%v", got, ok)
	}
	// No temp leftovers in dir root (atomic cleanup)
	left, _ := filepath.Glob(filepath.Join(dir, ".tmp-*.tmp"))
	if len(left) != 0 {
		t.Errorf("temp leftovers: %v", left)
	}
}
