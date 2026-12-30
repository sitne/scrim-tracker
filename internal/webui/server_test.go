package webui

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sitne/scrim-tracker/internal/config"
	"github.com/sitne/scrim-tracker/internal/store"
)

type fakeService struct {
	cfg     config.Config
	matches []store.MatchRecord
	err     error

	setupCode   string
	manualURL   string
	manualToken string
	manualLabel string
	cleared     bool
	settings    [3]bool
	settingsSet bool
	requeued    string
	synced      bool
	opened      bool
	pinged      bool
	lastLimit   int
}

func (f *fakeService) Status() AgentStatus {
	return AgentStatus{Version: "0.1.0", Connected: true, GameState: "in_match", UpdatedAt: time.Now()}
}
func (f *fakeService) Config() config.Config { return f.cfg }
func (f *fakeService) Stats() store.SummaryStats {
	return store.SummaryStats{Total: len(f.matches)}
}
func (f *fakeService) ListMatches(limit int) []store.MatchRecord {
	f.lastLimit = limit
	if len(f.matches) > limit {
		return f.matches[:limit]
	}
	return f.matches
}
func (f *fakeService) ApplySetupCode(_ context.Context, code string) (PingInfo, error) {
	f.setupCode = code
	if f.err != nil {
		return PingInfo{}, f.err
	}
	return PingInfo{OK: true, DisplayName: "Tester"}, nil
}
func (f *fakeService) ApplyManualRemote(_ context.Context, u, t, l string) (PingInfo, error) {
	f.manualURL, f.manualToken, f.manualLabel = u, t, l
	if f.err != nil {
		return PingInfo{}, f.err
	}
	return PingInfo{OK: true}, nil
}
func (f *fakeService) ClearRemote() error { f.cleared = true; return f.err }
func (f *fakeService) TestConnection(_ context.Context) (PingInfo, error) {
	f.pinged = true
	return PingInfo{OK: true, DisplayName: "Tester"}, f.err
}
func (f *fakeService) UpdateSettings(c, a, n bool) error {
	f.settings, f.settingsSet = [3]bool{c, a, n}, true
	return f.err
}
func (f *fakeService) RequeueMatch(id string) error { f.requeued = id; return f.err }
func (f *fakeService) SyncRecentCustom(_ context.Context) (SyncSummary, error) {
	f.synced = true
	return SyncSummary{Checked: 3, Fetched: 1, Skipped: 1, Failed: 1, Errors: []string{"boom"}}, f.err
}
func (f *fakeService) OpenMatchesFolder() error { f.opened = true; return f.err }

const secretToken = "vsa_secret_token_abcd"

func newFake() *fakeService {
	return &fakeService{
		cfg: config.Config{
			EndpointURL: "https://bot.example.com", Token: secretToken,
			AccountLabel: "tester", CustomOnly: true, Notifications: true,
		},
		matches: []store.MatchRecord{{
			MatchID: "m1", MapName: "Ascent", ScoreText: "13-9", IsCustom: true,
			Status: store.StatusUploaded, CapturedAt: time.Now(),
		}},
	}
}

func doReq(t *testing.T, h http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Host = "127.0.0.1:54321"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func postHeaders() map[string]string {
	return map[string]string{"X-Requested-With": "scrim-tracker"}
}

func TestIndexHTML(t *testing.T) {
	s := New(newFake(), 0)
	rec := doReq(t, s.Handler(), http.MethodGet, "/", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{"scrim-tracker", "連携して開始", "最近の試合ログ", "/api/state", "X-Requested-With"} {
		if !strings.Contains(body, want) {
			t.Errorf("index.html missing %q", want)
		}
	}
}

func TestStateMasksToken(t *testing.T) {
	f := newFake()
	s := New(f, 0)
	rec := doReq(t, s.Handler(), http.MethodGet, "/api/state", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/state = %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, secretToken) {
		t.Fatal("raw token leaked in /api/state")
	}
	var st struct {
		Config struct {
			HasRemote    bool   `json:"hasRemote"`
			EndpointURL  string `json:"endpointUrl"`
			TokenPreview string `json:"tokenPreview"`
			CustomOnly   bool   `json:"customOnly"`
		} `json:"config"`
		Matches []store.MatchRecord `json:"matches"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.Config.HasRemote || st.Config.EndpointURL != "https://bot.example.com" {
		t.Errorf("masked config wrong: %+v", st.Config)
	}
	if st.Config.TokenPreview != "...abcd" {
		t.Errorf("tokenPreview = %q", st.Config.TokenPreview)
	}
	if f.lastLimit != 50 {
		t.Errorf("ListMatches limit = %d, want 50", f.lastLimit)
	}
	if len(st.Matches) != 1 || st.Matches[0].MapName != "Ascent" {
		t.Errorf("matches = %+v", st.Matches)
	}
}

func TestStateEmptyMatchesNotNull(t *testing.T) {
	f := newFake()
	f.matches = nil
	s := New(f, 0)
	rec := doReq(t, s.Handler(), http.MethodGet, "/api/state", "", nil)
	if !strings.Contains(rec.Body.String(), `"matches":[]`) {
		t.Errorf("expected empty matches array, got %s", rec.Body.String())
	}
}

func TestCSRFProtection(t *testing.T) {
	s := New(newFake(), 0)
	h := s.Handler()

	// ヘッダなし → 403
	rec := doReq(t, h, http.MethodPost, "/api/ping", "{}", nil)
	if rec.Code != http.StatusForbidden {
		t.Errorf("no header: got %d, want 403", rec.Code)
	}
	// 値違い → 403
	rec = doReq(t, h, http.MethodPost, "/api/ping", "{}", map[string]string{"X-Requested-With": "other"})
	if rec.Code != http.StatusForbidden {
		t.Errorf("wrong header: got %d, want 403", rec.Code)
	}
	// Origin 不一致 → 403
	hdr := postHeaders()
	hdr["Origin"] = "https://evil.example.com"
	rec = doReq(t, h, http.MethodPost, "/api/ping", "{}", hdr)
	if rec.Code != http.StatusForbidden {
		t.Errorf("bad origin: got %d, want 403", rec.Code)
	}
	// 自オリジン → OK
	hdr = postHeaders()
	hdr["Origin"] = "http://127.0.0.1:54321"
	rec = doReq(t, h, http.MethodPost, "/api/ping", "{}", hdr)
	if rec.Code != http.StatusOK {
		t.Errorf("good origin: got %d, want 200 body=%s", rec.Code, rec.Body.String())
	}
	// GET はヘッダ不要
	rec = doReq(t, h, http.MethodGet, "/api/state", "", nil)
	if rec.Code != http.StatusOK {
		t.Errorf("GET without header: got %d, want 200", rec.Code)
	}
}

func TestEndpoints(t *testing.T) {
	f := newFake()
	s := New(f, 0)
	h := s.Handler()

	cases := []struct {
		name       string
		path, body string
		check      func(t *testing.T)
	}{
		{"setup-code", "/api/setup-code", `{"code":"vsa1_abc"}`, func(t *testing.T) {
			if f.setupCode != "vsa1_abc" {
				t.Errorf("setupCode = %q", f.setupCode)
			}
		}},
		{"remote-manual", "/api/remote-manual", `{"endpointUrl":"https://x.example.com","token":"tok","label":"L"}`, func(t *testing.T) {
			if f.manualURL != "https://x.example.com" || f.manualToken != "tok" || f.manualLabel != "L" {
				t.Errorf("manual = %q %q %q", f.manualURL, f.manualToken, f.manualLabel)
			}
		}},
		{"remote-clear", "/api/remote-clear", `{}`, func(t *testing.T) {
			if !f.cleared {
				t.Error("ClearRemote not called")
			}
		}},
		{"ping", "/api/ping", `{}`, func(t *testing.T) {
			if !f.pinged {
				t.Error("TestConnection not called")
			}
		}},
		{"settings", "/api/settings", `{"customOnly":true,"autoStart":true,"notifications":false}`, func(t *testing.T) {
			if !f.settingsSet || f.settings != [3]bool{true, true, false} {
				t.Errorf("settings = %v set=%v", f.settings, f.settingsSet)
			}
		}},
		{"sync-recent", "/api/sync-recent", `{}`, func(t *testing.T) {
			if !f.synced {
				t.Error("SyncRecentCustom not called")
			}
		}},
		{"retry", "/api/matches/match-123/retry", `{}`, func(t *testing.T) {
			if f.requeued != "match-123" {
				t.Errorf("requeued = %q", f.requeued)
			}
		}},
		{"open-folder", "/api/open-folder", `{}`, func(t *testing.T) {
			if !f.opened {
				t.Error("OpenMatchesFolder not called")
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doReq(t, h, http.MethodPost, tc.path, tc.body, postHeaders())
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: got %d body=%s", tc.name, rec.Code, rec.Body.String())
			}
			tc.check(t)
		})
	}
}

func TestValidationAndServiceError(t *testing.T) {
	f := newFake()
	s := New(f, 0)
	h := s.Handler()

	rec := doReq(t, h, http.MethodPost, "/api/setup-code", `{"code":"  "}`, postHeaders())
	if rec.Code != http.StatusBadRequest {
		t.Errorf("empty code: got %d, want 400", rec.Code)
	}
	rec = doReq(t, h, http.MethodPost, "/api/remote-manual", `{"endpointUrl":"","token":""}`, postHeaders())
	if rec.Code != http.StatusBadRequest {
		t.Errorf("empty manual: got %d, want 400", rec.Code)
	}
	rec = doReq(t, h, http.MethodPost, "/api/setup-code", `{bad json`, postHeaders())
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad json: got %d, want 400", rec.Code)
	}

	f.err = errors.New("boom")
	rec = doReq(t, h, http.MethodPost, "/api/ping", `{}`, postHeaders())
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("service error: got %d, want 500", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "boom") {
		t.Errorf("error body = %s", rec.Body.String())
	}
}

func TestMaskToken(t *testing.T) {
	cases := map[string]string{
		"":                      "",
		"ab":                    "...",
		"abcd":                  "...",
		"vsa_secret_token_abcd": "...abcd",
		"abcd1234wxyz":          "...wxyz",
		"short12x":              "...t12x",
		"あいうえお":                 "...いうえお",
	}
	for in, want := range cases {
		if got := maskToken(in); got != want {
			t.Errorf("maskToken(%q) = %q, want %q", in, got, want)
		}
		if in != "" && strings.Contains(maskToken(in), in) && len(in) > 4 {
			t.Errorf("maskToken(%q) leaks original", in)
		}
	}
}

func TestHostHeaderRejected(t *testing.T) {
	s := New(newFake(), 0)
	h := s.Handler()
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		req := httptest.NewRequest(method, "/api/state", nil)
		req.Host = "evil.example.com"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s evil Host: got %d, want 403", method, rec.Code)
		}
	}
	// localhost（任意ポート）は Start 前に許可。
	req := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	req.Host = "localhost:12345"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("localhost Host before Start: got %d, want 200", rec.Code)
	}
	// Host 空は fail-closed。
	req = httptest.NewRequest(http.MethodGet, "/api/state", nil)
	req.Host = ""
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("empty Host: got %d, want 403", rec.Code)
	}
}

func TestHostHeaderAfterStartRequiresBoundPort(t *testing.T) {
	s := New(newFake(), 0)
	url, err := s.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Shutdown(context.Background()) }()
	// 正: 実際のポート
	req := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	req.URL, _ = req.URL.Parse(url + "/api/state")
	req.Host = strings.TrimPrefix(url, "http://")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("bound host: got %d, want 200 body=%s", rec.Code, rec.Body.String())
	}
	// 誤: ポート不一致
	req = httptest.NewRequest(http.MethodGet, "/api/state", nil)
	req.Host = "127.0.0.1:1"
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("wrong port host: got %d, want 403", rec.Code)
	}
	// 誤: 攻撃者ドメイン
	req = httptest.NewRequest(http.MethodGet, "/api/state", nil)
	req.Host = "attacker.example.com" + req.Host
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("evil host after Start: got %d, want 403", rec.Code)
	}
}

func TestSecurityHeaders(t *testing.T) {
	s := New(newFake(), 0)
	rec := doReq(t, s.Handler(), http.MethodGet, "/api/state", "", nil)
	want := map[string]string{
		"X-Content-Type-Options":  "nosniff",
		"Referrer-Policy":         "no-referrer",
		"X-Frame-Options":         "DENY",
		"Content-Security-Policy": "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'",
	}
	for k, v := range want {
		if got := rec.Header().Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
}

func TestErrorSanitizedAndTruncated(t *testing.T) {
	f := newFake()
	long := "C:\\secret\\path\n<html>boom</html>\r\n" + strings.Repeat("x", 500)
	f.err = errors.New(long)
	s := New(f, 0)
	rec := doReq(t, s.Handler(), http.MethodPost, "/api/ping", "{}", postHeaders())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("got %d", rec.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body["error"], "\n") || strings.Contains(body["error"], "\r") {
		t.Errorf("error contains newline: %q", body["error"])
	}
	if len([]rune(body["error"])) > 200 {
		t.Errorf("error length %d > 200 runes", len([]rune(body["error"])))
	}
}

func TestDecodeJSONRejectsTrailingData(t *testing.T) {
	s := New(newFake(), 0)
	rec := doReq(t, s.Handler(), http.MethodPost, "/api/setup-code", `{"code":"abc"} {"extra":1}`, postHeaders())
	if rec.Code != http.StatusBadRequest {
		t.Errorf("trailing data: got %d, want 400 body=%s", rec.Code, rec.Body.String())
	}
}

func TestStartDoubleCallGuard(t *testing.T) {
	s := New(newFake(), 0)
	if _, err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Shutdown(context.Background()) }()
	if _, err := s.Start(context.Background()); err == nil {
		t.Fatal("second Start should error")
	}
	if s.httpSrv == nil || s.httpSrv.ReadTimeout != 15*time.Second || s.httpSrv.WriteTimeout != 90*time.Second || s.httpSrv.IdleTimeout != 60*time.Second || s.httpSrv.ReadHeaderTimeout != 5*time.Second {
		t.Errorf("server timeouts = %+v", s.httpSrv)
	}
}

func TestStartServeShutdownLoopback(t *testing.T) {
	s := New(newFake(), 0)
	if s.URL() != "" {
		t.Fatalf("URL before Start = %q", s.URL())
	}
	url, err := s.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	if !strings.HasPrefix(url, "http://127.0.0.1:") {
		t.Fatalf("url = %q, want loopback", url)
	}
	if s.URL() != url {
		t.Errorf("URL() = %q, Start returned %q", s.URL(), url)
	}

	resp, err := http.Get(url + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || strings.Contains(string(body), secretToken) {
		t.Errorf("live state: %d containsToken=%v", resp.StatusCode, strings.Contains(string(body), secretToken))
	}

	// 実オリジンでの POST は通る（ブラウザ相当）。
	req, _ := http.NewRequest(http.MethodPost, url+"/api/ping", strings.NewReader("{}"))
	req.Header.Set("X-Requested-With", "scrim-tracker")
	req.Header.Set("Origin", url)
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("live POST with own origin = %d, want 200", resp2.StatusCode)
	}
}

func TestMethodNotAllowed(t *testing.T) {
	s := New(newFake(), 0)
	rec := doReq(t, s.Handler(), http.MethodGet, "/api/ping", "", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /api/ping = %d, want 405", rec.Code)
	}
}
