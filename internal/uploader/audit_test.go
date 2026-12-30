package uploader

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sitne/scrim-tracker/internal/config"
	"github.com/sitne/scrim-tracker/internal/store"
)

func TestDefaultClientHardened(t *testing.T) {
	up := New(mustConfig(t, "http://127.0.0.1:9", "tok"), mustStore(t), Options{})
	if up.client.Timeout != 30*time.Second {
		t.Errorf("timeout=%v", up.client.Timeout)
	}
	if up.client.CheckRedirect == nil {
		t.Fatal("CheckRedirect nil")
	}
	req, _ := http.NewRequest("GET", "http://evil.example/", nil)
	if err := up.client.CheckRedirect(req, []*http.Request{req}); err != http.ErrUseLastResponse {
		t.Errorf("CheckRedirect=%v", err)
	}
}

func TestUpload200HTMLNotSuccess(t *testing.T) {
	srv, _ := newUploadServer(t, http.StatusOK, `<html><head><title>portal</title></head><body>login</body></html>`, nil)
	st := mustStore(t)
	seedPending(t, st, "m1")
	up := New(mustConfig(t, srv.URL, "tok-secret-123"), st, Options{Backoffs: []time.Duration{time.Second}})
	err := up.UploadMatch(context.Background(), "m1")
	if err == nil {
		t.Fatal("HTML 200 should be temporary error")
	}
	rec, _ := st.GetRecord("m1")
	if rec.Status != store.StatusPending {
		t.Errorf("status=%s want pending (retry)", rec.Status)
	}
	// raw must remain for retry
	if _, err := st.ReadRawMatch("m1"); err != nil {
		t.Errorf("raw should remain on retry: %v", err)
	}
}

func TestUpload201WithoutImportedNotSuccess(t *testing.T) {
	srv, _ := newUploadServer(t, http.StatusCreated, `{"status":"something"}`, nil)
	st := mustStore(t)
	seedPending(t, st, "m1")
	up := New(mustConfig(t, srv.URL, "tok"), st, Options{Backoffs: []time.Duration{time.Second}})
	if err := up.UploadMatch(context.Background(), "m1"); err == nil {
		t.Fatal("201 without imported/duplicate should fail")
	}
	rec, _ := st.GetRecord("m1")
	if rec.Status != store.StatusPending {
		t.Errorf("status=%s", rec.Status)
	}
}

func TestUpload200EmptyNotSuccess(t *testing.T) {
	srv, _ := newUploadServer(t, http.StatusOK, ``, nil)
	st := mustStore(t)
	seedPending(t, st, "m1")
	up := New(mustConfig(t, srv.URL, "tok"), st, Options{Backoffs: []time.Duration{time.Second}})
	if err := up.UploadMatch(context.Background(), "m1"); err == nil {
		t.Fatal("empty 200 should fail")
	}
}

func TestPing200HTMLFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "<html>portal</html>")
	}))
	defer srv.Close()
	up := New(mustConfig(t, srv.URL, "tok"), mustStore(t), Options{})
	if _, err := up.Ping(context.Background(), ""); err == nil {
		t.Fatal("Ping HTML 200 should error")
	}
	// ok:false JSON also error
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"ok":false,"message":"no"}`)
	}))
	defer srv2.Close()
	up2 := New(mustConfig(t, srv2.URL, "tok"), mustStore(t), Options{})
	res, err := up2.Ping(context.Background(), "")
	if err == nil || res.OK {
		t.Errorf("ok:false ping res=%+v err=%v", res, err)
	}
}

func TestRetryAfterCap(t *testing.T) {
	d, ok := parseRetryAfter("7200")
	if !ok || d != time.Hour {
		t.Errorf("7200s -> %v ok=%v want 1h", d, ok)
	}
	d, ok = parseRetryAfter("999999")
	if !ok || d != time.Hour {
		t.Errorf("huge -> %v", d)
	}
	future := time.Now().Add(3 * time.Hour).UTC().Format(http.TimeFormat)
	d, ok = parseRetryAfter(future)
	if !ok || d > time.Hour {
		t.Errorf("date +3h -> %v ok=%v", d, ok)
	}
	d, _ = parseRetryAfter("120")
	if d != 120*time.Second {
		t.Errorf("120 -> %v", d)
	}
	// Integration: 429 with Retry-After 7200 schedules <=1h
	srv, _ := newUploadServer(t, http.StatusTooManyRequests, `{}`, func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "7200")
	})
	st := mustStore(t)
	seedPending(t, st, "m1")
	up := New(mustConfig(t, srv.URL, "tok"), st, Options{Backoffs: []time.Duration{time.Second}})
	before := time.Now().UTC()
	_ = up.UploadMatch(context.Background(), "m1")
	rec, _ := st.GetRecord("m1")
	if rec.NextRetryAt == nil || rec.NextRetryAt.After(before.Add(time.Hour+time.Minute)) {
		t.Errorf("NextRetryAt=%v want <= +1h", rec.NextRetryAt)
	}
}

func TestSanitizeRedactsTokenAndTruncates(t *testing.T) {
	tok := "super-secret-token-xyz"
	srv, _ := newUploadServer(t, http.StatusInternalServerError, `{"message":"failed for `+tok+` and Bearer `+tok+` `+strings.Repeat("X", 500)+`"}`, nil)
	st := mustStore(t)
	seedPending(t, st, "m1")
	events := &eventCollector{}
	up := New(mustConfig(t, srv.URL, tok), st, Options{OnEvent: events.add, Backoffs: []time.Duration{time.Second}})
	_ = up.UploadMatch(context.Background(), "m1")
	rec, _ := st.GetRecord("m1")
	if strings.Contains(rec.LastError, tok) {
		t.Errorf("LastError leaks token: %q", rec.LastError)
	}
	if len([]rune(rec.LastError)) > 300 {
		t.Errorf("LastError too long: %d", len([]rune(rec.LastError)))
	}
	for _, ev := range events.events {
		if strings.Contains(ev.Message, tok) {
			t.Errorf("event leaks token: %+v", ev)
		}
	}
	// Direct helper
	if got := sanitizeMessage("x "+tok+" y", tok); strings.Contains(got, tok) || !strings.Contains(got, "[REDACTED]") {
		t.Errorf("sanitizeMessage=%q", got)
	}
}

func TestSaveLocalCopyFalseDeletesRawOnSuccess(t *testing.T) {
	srv, _ := newUploadServer(t, http.StatusOK, `{"status":"imported","messageId":"match:m1"}`, nil)
	st := mustStore(t)
	seedPending(t, st, "m1")
	cfg := mustConfig(t, srv.URL, "tok")
	// mustConfig sets endpoint/token via Update; now set SaveLocalCopy=false
	if _, err := cfg.Update(func(c *config.Config) error { c.SaveLocalCopy = false; return nil }); err != nil {
		t.Fatal(err)
	}
	up := New(cfg, st, Options{})
	if err := up.UploadMatch(context.Background(), "m1"); err != nil {
		t.Fatal(err)
	}
	rec, _ := st.GetRecord("m1")
	if rec.Status != store.StatusUploaded {
		t.Fatalf("status=%s", rec.Status)
	}
	if _, err := st.ReadRawMatch("m1"); err == nil {
		t.Error("raw should be deleted when SaveLocalCopy=false")
	}
	if rec.LocalPath != "" {
		t.Errorf("LocalPath=%q want empty after SaveLocalCopy=false upload", rec.LocalPath)
	}
}

func TestSaveLocalCopyFalseDeleteFailureIsSafe(t *testing.T) {
	st := mustStore(t)
	seedPending(t, st, "m1")
	rawPath := filepath.Join(st.MatchesDir(), "m1.json")
	// サーバー応答時に raw ファイルを「削除できない非空ディレクトリ」へ
	// 置き換え、DeleteRawMatch の失敗を再現する。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = os.Remove(rawPath)
		_ = os.MkdirAll(rawPath, 0o755)
		_ = os.WriteFile(filepath.Join(rawPath, "inner"), []byte("x"), 0o600)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"status":"imported","messageId":"match:m1"}`)
	}))
	defer srv.Close()
	cfg := mustConfig(t, srv.URL, "tok")
	if _, err := cfg.Update(func(c *config.Config) error { c.SaveLocalCopy = false; return nil }); err != nil {
		t.Fatal(err)
	}
	up := New(cfg, st, Options{})
	// 削除失敗でもアップロード成功は巻き戻らず、エラーも伝播しない。
	if err := up.UploadMatch(context.Background(), "m1"); err != nil {
		t.Fatalf("delete failure must be safe, got err: %v", err)
	}
	rec, _ := st.GetRecord("m1")
	if rec.Status != store.StatusUploaded {
		t.Errorf("status=%s want uploaded despite delete failure", rec.Status)
	}
}

func TestSaveLocalCopyTrueKeepsRawOnSuccess(t *testing.T) {
	srv, _ := newUploadServer(t, http.StatusCreated, `{"status":"imported","messageId":"match:m1"}`, nil)
	st := mustStore(t)
	seedPending(t, st, "m1")
	cfg := mustConfig(t, srv.URL, "tok") // SaveLocalCopy defaults true
	up := New(cfg, st, Options{})
	if err := up.UploadMatch(context.Background(), "m1"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReadRawMatch("m1"); err != nil {
		t.Errorf("raw should be kept by default: %v", err)
	}
}

func TestUploadRedirectNotFollowed(t *testing.T) {
	var evilHit bool
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHit = true
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"status":"imported"}`)
	}))
	defer evil.Close()
	main := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evil.URL+"/api/client-matches", http.StatusTemporaryRedirect)
	}))
	defer main.Close()
	st := mustStore(t)
	seedPending(t, st, "m1")
	cfg := mustConfig(t, main.URL, "tok")
	up := New(cfg, st, Options{Backoffs: []time.Duration{time.Second}})
	_ = up.UploadMatch(context.Background(), "m1")
	if evilHit {
		t.Error("redirect target was hit - Bearer may leak")
	}
	rec, _ := st.GetRecord("m1")
	if rec.Status == store.StatusUploaded {
		t.Error("redirect must not be treated as uploaded")
	}
}
