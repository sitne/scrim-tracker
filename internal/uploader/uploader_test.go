package uploader

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sitne/scrim-tracker/internal/config"
	"github.com/sitne/scrim-tracker/internal/store"
)

type eventCollector struct {
	mu     sync.Mutex
	events []Event
}

func (c *eventCollector) add(ev Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, ev)
}

func (c *eventCollector) kinds() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.events))
	for _, e := range c.events {
		out = append(out, e.Kind)
	}
	return out
}

func (c *eventCollector) has(kind string) bool {
	for _, k := range c.kinds() {
		if k == kind {
			return true
		}
	}
	return false
}

func mustConfig(t *testing.T, endpoint, token string) *config.Manager {
	t.Helper()
	m, err := config.NewManager(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if endpoint != "" || token != "" {
		if _, err := m.Update(func(c *config.Config) error {
			c.EndpointURL = endpoint
			c.Token = token
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

func mustStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

const testRaw = `{"matchInfo":{"matchId":"m1"},"players":[],"teams":[]}`

func seedPending(t *testing.T, st *store.Store, matchID string) {
	t.Helper()
	path, err := st.SaveRawMatch(matchID, []byte(testRaw))
	if err != nil {
		t.Fatal(err)
	}
	err = st.UpsertRecord(store.MatchRecord{
		MatchID:       matchID,
		CapturedAt:    time.Date(2026, 12, 30, 18, 30, 0, 0, time.UTC),
		IsCustom:      true,
		Status:        store.StatusPending,
		LocalPath:     path,
		UploaderPUUID: "puuid-me",
		Region:        "ap",
		Shard:         "ap",
	})
	if err != nil {
		t.Fatal(err)
	}
}

type capturedRequest struct {
	method     string
	path       string
	header     http.Header
	body       []byte // decoded (gunzip if needed)
	rawBody    []byte
	contentEnc string
}

func gunzip(b []byte) []byte {
	r, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return b
	}
	defer r.Close()
	out, _ := io.ReadAll(r)
	return out
}

// TestPingSuccess はヘッダとレスポンス解析を確認します。
func TestPingSuccess(t *testing.T) {
	var capReq capturedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capReq.method = r.Method
		capReq.path = r.URL.Path
		capReq.header = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"serverVersion":"valo-bot","user":{"discordId":"123","displayName":"PlayerA","slug":"playera"},"linkedPuuid":"puuid-me"}`))
	}))
	defer srv.Close()

	cfg := mustConfig(t, srv.URL, "vsa_live_secret")
	up := New(cfg, mustStore(t), Options{ClientVersion: "0.1.0"})
	res, err := up.Ping(context.Background(), "puuid-me")
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK || res.ServerVersion != "valo-bot" || res.DisplayName != "PlayerA" ||
		res.DiscordID != "123" || res.Slug != "playera" || res.LinkedPUUID != "puuid-me" {
		t.Errorf("res=%+v", res)
	}
	if capReq.path != "/api/client-matches/ping" || capReq.method != http.MethodGet {
		t.Errorf("req=%s %s", capReq.method, capReq.path)
	}
	if got := capReq.header.Get("Authorization"); got != "Bearer vsa_live_secret" {
		t.Errorf("Authorization=%q", got)
	}
	if got := capReq.header.Get("X-Client-Version"); got != "0.1.0" {
		t.Errorf("X-Client-Version=%q", got)
	}
	if got := capReq.header.Get("X-Riot-PUUID"); got != "puuid-me" {
		t.Errorf("X-Riot-PUUID=%q", got)
	}

	// puuid が空ならヘッダを付けない。
	capReq.header = nil
	if _, err := up.Ping(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if got := capReq.header.Get("X-Riot-PUUID"); got != "" {
		t.Errorf("X-Riot-PUUID should be absent, got %q", got)
	}
}

func TestPingAuthError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"ok":false,"error":"invalid_token","message":"連携トークンが無効または失効しています。valo-bot で再発行してください。"}`))
	}))
	defer srv.Close()
	up := New(mustConfig(t, srv.URL, "bad"), mustStore(t), Options{ClientVersion: "0.1.0"})
	_, err := up.Ping(context.Background(), "")
	if err == nil {
		t.Fatal("expected auth error")
	}
	if !errors.Is(err, ErrAuthError) {
		t.Errorf("err should wrap ErrAuthError: %v", err)
	}
	if !strings.Contains(err.Error(), "401") {
		t.Errorf("err should mention 401: %v", err)
	}
}

// newUploadServer は指定ステータス/本文を返すサーバとキャプチャを返します。
func newUploadServer(t *testing.T, status int, body string, extra func(w http.ResponseWriter)) (*httptest.Server, *capturedRequest) {
	t.Helper()
	capReq := &capturedRequest{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capReq.method = r.Method
		capReq.path = r.URL.Path
		capReq.header = r.Header.Clone()
		capReq.contentEnc = r.Header.Get("Content-Encoding")
		raw, _ := io.ReadAll(r.Body)
		capReq.rawBody = raw
		if capReq.contentEnc == "gzip" {
			capReq.body = gunzip(raw)
		} else {
			capReq.body = raw
		}
		if extra != nil {
			extra(w)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, capReq
}

func TestUploadImported(t *testing.T) {
	srv, capReq := newUploadServer(t, http.StatusCreated,
		`{"status":"imported","matchId":"m1","messageId":"match:m1"}`, nil)
	st := mustStore(t)
	seedPending(t, st, "m1")
	events := &eventCollector{}
	up := New(mustConfig(t, srv.URL, "tok123"), st, Options{
		ClientVersion: "0.1.0",
		Backoffs:      []time.Duration{5 * time.Millisecond},
		OnEvent:       events.add,
	})

	if err := up.UploadMatch(context.Background(), "m1"); err != nil {
		t.Fatal(err)
	}
	rec, ok := st.GetRecord("m1")
	if !ok || rec.Status != store.StatusUploaded || rec.ServerMessageID != "match:m1" {
		t.Errorf("rec=%+v ok=%v", rec, ok)
	}
	if !events.has("uploaded") {
		t.Errorf("events=%v", events.kinds())
	}
	// ヘッダ検証
	if got := capReq.header.Get("Authorization"); got != "Bearer tok123" {
		t.Errorf("Authorization=%q", got)
	}
	if capReq.contentEnc != "gzip" {
		t.Errorf("Content-Encoding=%q", capReq.contentEnc)
	}
	if got := capReq.header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type=%q", got)
	}
	if got := capReq.header.Get("X-Match-Id"); got != "m1" {
		t.Errorf("X-Match-Id=%q", got)
	}
	if got := capReq.header.Get("X-Client-Version"); got != "0.1.0" {
		t.Errorf("X-Client-Version=%q", got)
	}
	if capReq.path != "/api/client-matches" || capReq.method != http.MethodPost {
		t.Errorf("req=%s %s", capReq.method, capReq.path)
	}
	// envelope 検証
	var env struct {
		SchemaVersion int    `json:"schemaVersion"`
		ClientVersion string `json:"clientVersion"`
		CapturedAt    string `json:"capturedAt"`
		Uploader      struct {
			PUUID  string `json:"puuid"`
			Region string `json:"region"`
			Shard  string `json:"shard"`
		} `json:"uploader"`
		MatchID      string          `json:"matchId"`
		MatchDetails json.RawMessage `json:"matchDetails"`
	}
	if err := json.Unmarshal(capReq.body, &env); err != nil {
		t.Fatalf("envelope parse: %v body=%s", err, capReq.body)
	}
	if env.SchemaVersion != 1 || env.ClientVersion != "0.1.0" || env.MatchID != "m1" {
		t.Errorf("env=%+v", env)
	}
	if env.Uploader.PUUID != "puuid-me" || env.Uploader.Region != "ap" || env.Uploader.Shard != "ap" {
		t.Errorf("uploader=%+v", env.Uploader)
	}
	if string(env.MatchDetails) != testRaw {
		t.Errorf("matchDetails=%s want %s", env.MatchDetails, testRaw)
	}
	if env.CapturedAt != "2026-12-30T18:30:00Z" {
		t.Errorf("capturedAt=%q", env.CapturedAt)
	}
}

func TestUploadDuplicate(t *testing.T) {
	srv, _ := newUploadServer(t, http.StatusOK, `{"status":"duplicate","matchId":"m1","messageId":"match:m1"}`, nil)
	st := mustStore(t)
	seedPending(t, st, "m1")
	events := &eventCollector{}
	up := New(mustConfig(t, srv.URL, "tok"), st, Options{OnEvent: events.add})
	if err := up.UploadMatch(context.Background(), "m1"); err != nil {
		t.Fatal(err)
	}
	rec, _ := st.GetRecord("m1")
	if rec.Status != store.StatusDuplicate {
		t.Errorf("status=%s", rec.Status)
	}
	if rec.ServerMessageID != "match:m1" {
		t.Errorf("messageId=%q", rec.ServerMessageID)
	}
	if !events.has("duplicate") {
		t.Errorf("events=%v", events.kinds())
	}
}

func TestUploadRejected(t *testing.T) {
	srv, _ := newUploadServer(t, http.StatusUnprocessableEntity,
		`{"status":"rejected","matchId":"m1","reason":"insufficient_roster_players","message":"ロスター登録メンバーが味方に3人未満のため集計対象外としました"}`, nil)
	st := mustStore(t)
	seedPending(t, st, "m1")
	events := &eventCollector{}
	up := New(mustConfig(t, srv.URL, "tok"), st, Options{OnEvent: events.add})
	if err := up.UploadMatch(context.Background(), "m1"); err != nil {
		t.Fatalf("rejected is terminal, err=%v", err)
	}
	rec, _ := st.GetRecord("m1")
	if rec.Status != store.StatusRejected {
		t.Errorf("status=%s", rec.Status)
	}
	if !strings.Contains(rec.LastError, "insufficient_roster_players") ||
		!strings.Contains(rec.LastError, "3人未満") {
		t.Errorf("LastError=%q", rec.LastError)
	}
	if !events.has("rejected") {
		t.Errorf("events=%v", events.kinds())
	}
}

func TestUploadAuthErrorPausesAndResume(t *testing.T) {
	srv, _ := newUploadServer(t, http.StatusUnauthorized,
		`{"status":"unauthorized","message":"トークン失効"}`, nil)
	st := mustStore(t)
	seedPending(t, st, "m1")
	events := &eventCollector{}
	up := New(mustConfig(t, srv.URL, "tok"), st, Options{OnEvent: events.add})

	err := up.UploadMatch(context.Background(), "m1")
	if err == nil {
		t.Fatal("expected auth error")
	}
	if !errors.Is(err, ErrAuthError) {
		t.Errorf("err=%v", err)
	}
	rec, _ := st.GetRecord("m1")
	if rec.Status != store.StatusAuthError {
		t.Errorf("status=%s", rec.Status)
	}
	if !up.IsAuthPaused() {
		t.Error("authPaused should be true")
	}
	if !events.has("auth_error") {
		t.Errorf("events=%v", events.kinds())
	}

	up.ResumeAfterAuthUpdate()
	if up.IsAuthPaused() {
		t.Error("authPaused should be cleared")
	}
	rec, _ = st.GetRecord("m1")
	if rec.Status != store.StatusPending {
		t.Errorf("after resume status=%s want pending (requeued)", rec.Status)
	}
}

func TestUploadServerErrorSchedulesBackoff(t *testing.T) {
	srv, _ := newUploadServer(t, http.StatusInternalServerError, `{"message":"boom"}`, nil)
	st := mustStore(t)
	seedPending(t, st, "m1")
	events := &eventCollector{}
	up := New(mustConfig(t, srv.URL, "tok"), st, Options{
		Backoffs: []time.Duration{5 * time.Second, 10 * time.Second},
		OnEvent:  events.add,
	})
	before := time.Now().UTC()
	err := up.UploadMatch(context.Background(), "m1")
	after := time.Now().UTC()
	if err == nil {
		t.Fatal("expected retryable error")
	}
	rec, _ := st.GetRecord("m1")
	if rec.Status != store.StatusPending {
		t.Errorf("status=%s", rec.Status)
	}
	if rec.Attempts != 1 {
		t.Errorf("attempts=%d", rec.Attempts)
	}
	if rec.NextRetryAt == nil {
		t.Fatal("NextRetryAt nil")
	}
	lo := before.Add(4 * time.Second)
	hi := after.Add(6 * time.Second)
	if rec.NextRetryAt.Before(lo) || rec.NextRetryAt.After(hi) {
		t.Errorf("NextRetryAt=%v want [%v,%v]", rec.NextRetryAt, lo, hi)
	}
	if !events.has("retry_scheduled") {
		t.Errorf("events=%v", events.kinds())
	}
}

func TestUploadTooManyRequestsRetryAfter(t *testing.T) {
	srv, _ := newUploadServer(t, http.StatusTooManyRequests, `{}`, func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "120")
	})
	st := mustStore(t)
	seedPending(t, st, "m1")
	up := New(mustConfig(t, srv.URL, "tok"), st, Options{
		Backoffs: []time.Duration{time.Second},
	})
	before := time.Now().UTC()
	_ = up.UploadMatch(context.Background(), "m1")
	after := time.Now().UTC()
	rec, _ := st.GetRecord("m1")
	if rec.Status != store.StatusPending || rec.NextRetryAt == nil {
		t.Fatalf("rec=%+v", rec)
	}
	lo := before.Add(119 * time.Second)
	hi := after.Add(121 * time.Second)
	if rec.NextRetryAt.Before(lo) || rec.NextRetryAt.After(hi) {
		t.Errorf("NextRetryAt=%v want approx +120s [%v,%v]", rec.NextRetryAt, lo, hi)
	}
}

func TestUploadNetworkErrorSchedulesRetry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close() // 接続拒否にする

	st := mustStore(t)
	seedPending(t, st, "m1")
	events := &eventCollector{}
	up := New(mustConfig(t, url, "tok"), st, Options{
		Backoffs: []time.Duration{5 * time.Millisecond},
		OnEvent:  events.add,
	})
	before := time.Now().UTC()
	err := up.UploadMatch(context.Background(), "m1")
	if err == nil {
		t.Fatal("expected network error")
	}
	rec, _ := st.GetRecord("m1")
	if rec.Status != store.StatusPending || rec.NextRetryAt == nil {
		t.Fatalf("rec=%+v", rec)
	}
	if rec.NextRetryAt.Before(before) {
		t.Errorf("NextRetryAt=%v before=%v", rec.NextRetryAt, before)
	}
	if !events.has("retry_scheduled") {
		t.Errorf("events=%v", events.kinds())
	}
}

func TestDefaultBackoffsAndVersion(t *testing.T) {
	up := New(mustConfig(t, "http://127.0.0.1:9", "tok"), mustStore(t), Options{})
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute, 15 * time.Minute}
	if len(up.backoffs) != len(want) {
		t.Fatalf("backoffs=%v", up.backoffs)
	}
	for i, w := range want {
		if up.backoffs[i] != w {
			t.Errorf("backoffs[%d]=%v want %v", i, up.backoffs[i], w)
		}
	}
	if got := up.backoffFor(10); got != 15*time.Minute {
		t.Errorf("overflow backoff=%v want 15m", got)
	}
	if up.clientVersion != "0.1.0" {
		t.Errorf("clientVersion=%q", up.clientVersion)
	}
	if up.pollInterval != 15*time.Second {
		t.Errorf("pollInterval=%v", up.pollInterval)
	}
}

func TestRunDrainsPendingViaWake(t *testing.T) {
	srv, capReq := newUploadServer(t, http.StatusCreated, `{"status":"imported","messageId":"match:m1"}`, nil)
	st := mustStore(t)
	seedPending(t, st, "m1")
	events := &eventCollector{}
	up := New(mustConfig(t, srv.URL, "tok"), st, Options{
		PollInterval: 10 * time.Millisecond,
		Backoffs:     []time.Duration{5 * time.Millisecond},
		OnEvent:      events.add,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go up.Run(ctx)
	up.Wake()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rec, _ := st.GetRecord("m1")
		if rec.Status == store.StatusUploaded {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	rec, _ := st.GetRecord("m1")
	if rec.Status != store.StatusUploaded {
		t.Errorf("status=%s capPath=%s", rec.Status, capReq.path)
	}
}

func TestRunSkipsWithoutRemote(t *testing.T) {
	st := mustStore(t)
	seedPending(t, st, "m1")
	up := New(mustConfig(t, "", ""), st, Options{PollInterval: 10 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go up.Run(ctx)
	up.Wake()
	time.Sleep(60 * time.Millisecond)
	rec, _ := st.GetRecord("m1")
	if rec.Status != store.StatusPending {
		t.Errorf("status=%s want pending (unchanged)", rec.Status)
	}
}
