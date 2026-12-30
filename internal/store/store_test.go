package store

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func rec(id string, captured time.Time, status UploadStatus, custom bool) MatchRecord {
	return MatchRecord{
		MatchID:    id,
		CapturedAt: captured,
		MapID:      "map1",
		MapName:    "Ascent",
		IsCustom:   custom,
		Status:     status,
	}
}

func mustStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func TestNewCreatesDirsAndRecoversUploading(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.MatchesDir()); err != nil {
		t.Fatalf("matches dir: %v", err)
	}
	if filepath.Base(s.MatchesDir()) != "matches" {
		t.Errorf("MatchesDir = %q", s.MatchesDir())
	}

	now := time.Now().UTC()
	if err := s.UpsertRecord(rec("m1", now, StatusUploading, true)); err != nil {
		t.Fatal(err)
	}
	// Reopen: uploading should recover to pending.
	s2, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := s2.GetRecord("m1")
	if !ok || got.Status != StatusPending {
		t.Errorf("recovered record: %+v ok=%v", got, ok)
	}
}

func TestSaveReadRawAndTraversal(t *testing.T) {
	s, _ := mustStore(t)
	path, err := s.SaveRawMatch("match-1_A", []byte(`{"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(s.MatchesDir(), "match-1_A.json") {
		t.Errorf("path = %q", path)
	}
	data, err := s.ReadRawMatch("match-1_A")
	if err != nil || string(data) != `{"a":1}` {
		t.Errorf("read: %q err=%v", data, err)
	}
	bad := []string{"../evil", "a/b", "a\\b", "", "a b", "a.json", ".."}
	for _, id := range bad {
		if _, err := s.SaveRawMatch(id, []byte(`{}`)); err == nil {
			t.Errorf("SaveRawMatch(%q) expected error", id)
		}
		if _, err := s.ReadRawMatch(id); err == nil {
			t.Errorf("ReadRawMatch(%q) expected error", id)
		}
		if s.HasMatch(id) {
			t.Errorf("HasMatch(%q) should be false", id)
		}
	}
	if _, err := s.SaveRawMatch("ok1", []byte(`not json`)); err == nil {
		t.Error("expected error for invalid JSON")
	}
	if _, err := s.SaveRawMatch("ok1", nil); err == nil {
		t.Error("expected error for empty raw")
	}
}

func TestHasMatchSemantics(t *testing.T) {
	s, _ := mustStore(t)
	now := time.Now().UTC()
	if s.HasMatch("nope") {
		t.Error("unknown should be false")
	}
	_ = s.UpsertRecord(rec("failed1", now, StatusFailed, true))
	if s.HasMatch("failed1") {
		t.Error("failed without raw should be false")
	}
	if _, err := s.SaveRawMatch("failed1", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	// 台帳基準: StatusFailed は raw があっても false（再取得で回収できる）。
	if s.HasMatch("failed1") {
		t.Error("failed record => false even if raw exists")
	}
	_ = s.UpsertRecord(rec("pending1", now, StatusPending, false))
	if !s.HasMatch("pending1") {
		t.Error("pending record => true")
	}
	if _, err := s.SaveRawMatch("rawonly", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	// 孤児 raw（台帳なし）は HasMatch == false。再取得がスキップされない。
	if s.HasMatch("rawonly") {
		t.Error("orphan raw only => false (ledger-based HasMatch)")
	}
}

func TestListAndDuePendingOrdering(t *testing.T) {
	s, _ := mustStore(t)
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	_ = s.UpsertRecord(rec("b", base.Add(2*time.Hour), StatusPending, true))
	_ = s.UpsertRecord(rec("a", base, StatusPending, true))
	_ = s.UpsertRecord(rec("c", base.Add(time.Hour), StatusUploaded, true))

	list := s.ListRecords(0)
	if len(list) != 3 || list[0].MatchID != "b" || list[1].MatchID != "c" || list[2].MatchID != "a" {
		t.Errorf("desc order: %+v", list)
	}
	if limited := s.ListRecords(2); len(limited) != 2 || limited[0].MatchID != "b" {
		t.Errorf("limit: %+v", limited)
	}
	if limited := s.ListRecords(-1); len(limited) != 3 {
		t.Errorf("negative limit = all: %+v", limited)
	}

	due := s.DuePendingRecords(base.Add(3 * time.Hour))
	if len(due) != 2 || due[0].MatchID != "a" || due[1].MatchID != "b" {
		t.Errorf("due asc: %+v", due)
	}
	// Future NextRetryAt excludes.
	future := base.Add(10 * time.Hour)
	r, _ := s.GetRecord("a")
	r.NextRetryAt = &future
	_ = s.UpsertRecord(r)
	due = s.DuePendingRecords(base.Add(3 * time.Hour))
	if len(due) != 1 || due[0].MatchID != "b" {
		t.Errorf("due after retry set: %+v", due)
	}
}

func TestRequeueUploadable(t *testing.T) {
	s, _ := mustStore(t)
	now := time.Now().UTC()
	setup := func(id string, status UploadStatus, custom bool, withRaw bool) {
		_ = s.UpsertRecord(rec(id, now, status, custom))
		if withRaw {
			_, _ = s.SaveRawMatch(id, []byte(`{}`))
		}
	}
	setup("local-custom", StatusLocalOnly, true, true)
	setup("local-normal", StatusLocalOnly, false, true)
	setup("auth-custom", StatusAuthError, true, true)
	setup("local-noraw", StatusLocalOnly, true, false)
	setup("done", StatusUploaded, true, true)

	n, err := s.RequeueUploadable(true)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("customOnly requeue count = %d, want 2", n)
	}
	for id, want := range map[string]UploadStatus{
		"local-custom": StatusPending,
		"local-normal": StatusLocalOnly,
		"auth-custom":  StatusPending,
		"local-noraw":  StatusLocalOnly,
		"done":         StatusUploaded,
	} {
		got, _ := s.GetRecord(id)
		if got.Status != want {
			t.Errorf("%s status=%s want %s", id, got.Status, want)
		}
	}

	n, err = s.RequeueUploadable(false)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("all requeue count = %d, want 1 (local-normal)", n)
	}
	if got, _ := s.GetRecord("local-normal"); got.Status != StatusPending || got.NextRetryAt != nil {
		t.Errorf("local-normal: %+v", got)
	}
}

func TestRequeueMatchAndMarkFlow(t *testing.T) {
	s, _ := mustStore(t)
	now := time.Now().UTC()
	r := rec("m1", now, StatusFailed, true)
	r.LastError = "boom"
	_ = s.UpsertRecord(r)

	if err := s.RequeueMatch("m1"); err == nil {
		t.Error("expected error: raw missing")
	}
	if err := s.RequeueMatch("missing"); err == nil {
		t.Error("expected error: record missing")
	}
	_, _ = s.SaveRawMatch("m1", []byte(`{}`))
	future := now.Add(time.Hour)
	_ = s.MarkUploadResult("m1", StatusFailed, "", "boom2", &future, false)
	if err := s.RequeueMatch("m1"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetRecord("m1")
	if got.Status != StatusPending || got.NextRetryAt != nil || got.LastError != "" {
		t.Errorf("after requeue: %+v", got)
	}

	if err := s.MarkUploading("m1"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetRecord("m1"); got.Status != StatusUploading {
		t.Errorf("uploading: %+v", got)
	}
	if err := s.MarkUploading("missing"); err == nil {
		t.Error("expected error for missing MarkUploading")
	}

	retry := now.Add(5 * time.Minute)
	if err := s.MarkUploadResult("m1", StatusPending, "srv1", "net err", &retry, true); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetRecord("m1")
	if got.Status != StatusPending || got.Attempts != 1 || got.ServerMessageID != "srv1" || got.LastError != "net err" || got.NextRetryAt == nil || !got.NextRetryAt.Equal(retry) {
		t.Errorf("after result: %+v", got)
	}
	// Success with empty serverMsgID preserves previous ID, clears error/retry.
	if err := s.MarkUploadResult("m1", StatusUploaded, "", "", nil, false); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetRecord("m1")
	if got.Status != StatusUploaded || got.ServerMessageID != "srv1" || got.LastError != "" || got.NextRetryAt != nil || got.Attempts != 1 {
		t.Errorf("after uploaded: %+v", got)
	}
}

func TestStatsAndPersistence(t *testing.T) {
	s, dir := mustStore(t)
	now := time.Now().UTC()
	_ = s.UpsertRecord(rec("a", now, StatusUploaded, true))
	_ = s.UpsertRecord(rec("b", now, StatusPending, true))
	_ = s.UpsertRecord(rec("c", now, StatusFailed, true))
	_ = s.UpsertRecord(rec("d", now, StatusLocalOnly, false))
	_ = s.UpsertRecord(rec("e", now, StatusDuplicate, true))
	st := s.Stats()
	want := SummaryStats{Total: 5, Uploaded: 1, Pending: 1, Failed: 1, LocalOnly: 1}
	if st != want {
		t.Errorf("stats = %+v, want %+v", st, want)
	}
	if _, err := os.Stat(filepath.Join(dir, "records.json")); err != nil {
		t.Errorf("records.json: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "records.json.tmp")); !os.IsNotExist(err) {
		t.Errorf(".tmp should not remain: %v", err)
	}
	s2, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s2.Stats() != want {
		t.Errorf("reloaded stats = %+v", s2.Stats())
	}
}

func TestUpsertValidationAndDefaults(t *testing.T) {
	s, _ := mustStore(t)
	if err := s.UpsertRecord(rec("../evil", time.Now(), StatusPending, true)); err == nil {
		t.Error("expected error for bad matchID")
	}
	r := rec("ok", time.Now(), "", true)
	if err := s.UpsertRecord(r); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetRecord("ok")
	if got.Status != StatusLocalOnly {
		t.Errorf("empty status default = %s", got.Status)
	}
	if got.UpdatedAt.IsZero() {
		t.Error("UpdatedAt should be set")
	}
}

func TestConcurrentAccess(t *testing.T) {
	s, _ := mustStore(t)
	now := time.Now().UTC()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			id := "m"
			_ = s.UpsertRecord(rec(id, now, StatusPending, true))
			_, _ = s.SaveRawMatch(id, []byte(`{}`))
			_ = s.ListRecords(0)
			_ = s.Stats()
		}(i)
	}
	wg.Wait()
	if _, ok := s.GetRecord("m"); !ok {
		t.Error("record should exist")
	}
}
