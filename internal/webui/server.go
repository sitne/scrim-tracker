// Package webui は 127.0.0.1 専用のローカル管理画面サーバと embed 同梱 UI を提供します。
package webui

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sitne/scrim-tracker/internal/config"
	"github.com/sitne/scrim-tracker/internal/store"
)

//go:embed static/index.html
var staticFS embed.FS

// AgentStatus はエージェントの実行時状態です（main 側ファサードが返します）。
type AgentStatus struct {
	Version          string    `json:"version"`
	Connected        bool      `json:"connected"`
	GameState        string    `json:"gameState"`
	ActiveMatchID    string    `json:"activeMatchId,omitempty"`
	FetchingMatchIDs []string  `json:"fetchingMatchIds,omitempty"`
	PUUID            string    `json:"puuid,omitempty"`
	Region           string    `json:"region,omitempty"`
	Shard            string    `json:"shard,omitempty"`
	ClientVersion    string    `json:"clientVersion,omitempty"`
	LastError        string    `json:"lastError,omitempty"`
	AuthPaused       bool      `json:"authPaused"`
	AutoStartEnabled bool      `json:"autoStartEnabled"`
	MatchesDir       string    `json:"matchesDir"`
	UpdatedAt        time.Time `json:"updatedAt"`
}

// PingInfo は valo-bot への接続テスト / 連携結果です。
type PingInfo struct {
	OK          bool   `json:"ok"`
	DisplayName string `json:"displayName,omitempty"`
	DiscordID   string `json:"discordId,omitempty"`
	Slug        string `json:"slug,omitempty"`
	LinkedPUUID string `json:"linkedPuuid,omitempty"`
	Message     string `json:"message,omitempty"`
}

// SyncSummary は直近カスタム同期の結果です。
type SyncSummary struct {
	Checked int      `json:"checked"`
	Fetched int      `json:"fetched"`
	Skipped int      `json:"skipped"`
	Failed  int      `json:"failed"`
	Errors  []string `json:"errors,omitempty"`
}

// Service は main から monitor/uploader/config/store/platform を繋ぐ薄いファサードです。
type Service interface {
	Status() AgentStatus
	Config() config.Config
	Stats() store.SummaryStats
	ListMatches(limit int) []store.MatchRecord
	ApplySetupCode(ctx context.Context, code string) (PingInfo, error)
	ApplyManualRemote(ctx context.Context, endpointURL, token, label string) (PingInfo, error)
	ClearRemote() error
	TestConnection(ctx context.Context) (PingInfo, error)
	UpdateSettings(customOnly, autoStart, notifications bool) error
	RequeueMatch(matchID string) error
	SyncRecentCustom(ctx context.Context) (SyncSummary, error)
	OpenMatchesFolder() error
}

// MaskedConfig は Token を含まない設定ビューです。API レスポンスにはこちらだけを返します。
type MaskedConfig struct {
	HasRemote     bool   `json:"hasRemote"`
	EndpointURL   string `json:"endpointUrl,omitempty"`
	AccountLabel  string `json:"accountLabel,omitempty"`
	TokenPreview  string `json:"tokenPreview,omitempty"`
	CustomOnly    bool   `json:"customOnly"`
	AutoStart     bool   `json:"autoStart"`
	Notifications bool   `json:"notifications"`
	SaveLocalCopy bool   `json:"saveLocalCopy"`
}

// MaskConfig は生 Token を一切含まない MaskedConfig を返します。
func MaskConfig(cfg config.Config) MaskedConfig {
	return MaskedConfig{
		HasRemote:     cfg.EndpointURL != "" && cfg.Token != "",
		EndpointURL:   cfg.EndpointURL,
		AccountLabel:  cfg.AccountLabel,
		TokenPreview:  maskToken(cfg.Token),
		CustomOnly:    cfg.CustomOnly,
		AutoStart:     cfg.AutoStart,
		Notifications: cfg.Notifications,
		SaveLocalCopy: cfg.SaveLocalCopy,
	}
}

// maskToken は末尾4文字のみのプレビュー ("...abcd") を返します（原文は返しません）。
// 4文字以下の短いトークンは "..." のみを返します。
func maskToken(token string) string {
	token = strings.TrimSpace(token)
	if token == "" {
		return ""
	}
	runes := []rune(token)
	if len(runes) <= 4 {
		return "..."
	}
	return "..." + string(runes[len(runes)-4:])
}

const (
	requiredHeaderName  = "X-Requested-With"
	requiredHeaderValue = "scrim-tracker"
	maxBodyBytes        = 1 << 20
)

// Server はループバック限定のローカル管理画面サーバです。
type Server struct {
	service Service
	port    int

	mu        sync.Mutex
	listener  net.Listener
	httpSrv   *http.Server
	url       string
	handler   http.Handler
	boundPort int
	started   bool
}

// New は port（0 ならエフェメラルポート）をリッスンする Server を作ります。
func New(service Service, port int) *Server {
	s := &Server{service: service, port: port}
	s.handler = s.buildHandler()
	return s
}

// NewServer は New の別名です。
func NewServer(service Service, port int) *Server { return New(service, port) }

// Handler はルーティング済みハンドラを返します（テスト等で Start 前にも使えます）。
func (s *Server) Handler() http.Handler { return s.handler }

// URL は Start 後に http://127.0.0.1:<port> を返します。起動前は空です。
func (s *Server) URL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.url
}

// Start は 127.0.0.1:<port>（port=0 ならエフェメラル）で待ち受け、ベース URL を返します。
func (s *Server) Start(ctx context.Context) (string, error) {
	if s.service == nil {
		return "", errors.New("webui: service is nil")
	}
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return "", errors.New("webui: server already started")
	}
	s.started = true
	s.mu.Unlock()
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(s.port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		s.mu.Lock()
		s.started = false
		s.mu.Unlock()
		return "", fmt.Errorf("webui: listen %s: %w", addr, err)
	}
	boundPort := s.port
	if ta, ok := ln.Addr().(*net.TCPAddr); ok {
		boundPort = ta.Port
	}
	s.mu.Lock()
	s.listener = ln
	s.url = "http://" + ln.Addr().String() // 127.0.0.1:<port>
	s.boundPort = boundPort
	s.port = boundPort
	s.httpSrv = &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      90 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	srv := s.httpSrv
	url := s.url
	s.mu.Unlock()

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			// 起動済みのためログ相当の処理はせず、Shutdown 側で閉じられる。
			_ = err
		}
	}()
	if ctx != nil {
		go func() {
			<-ctx.Done()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = s.Shutdown(shutdownCtx)
		}()
	}
	return url, nil
}

// Shutdown はサーバを停止します。未起動・二重呼び出しでも nil を返します。
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	srv := s.httpSrv
	s.mu.Unlock()
	if srv == nil {
		return nil
	}
	err := srv.Shutdown(ctx)
	s.mu.Lock()
	s.httpSrv = nil
	s.listener = nil
	s.url = ""
	s.boundPort = 0
	s.started = false
	s.mu.Unlock()
	return err
}

func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /api/state", s.handleState)
	mux.HandleFunc("POST /api/setup-code", s.handleSetupCode)
	mux.HandleFunc("POST /api/remote-manual", s.handleRemoteManual)
	mux.HandleFunc("POST /api/remote-clear", s.handleRemoteClear)
	mux.HandleFunc("POST /api/ping", s.handlePing)
	mux.HandleFunc("POST /api/settings", s.handleSettings)
	mux.HandleFunc("POST /api/sync-recent", s.handleSyncRecent)
	mux.HandleFunc("POST /api/matches/{matchId}/retry", s.handleRetry)
	mux.HandleFunc("POST /api/open-folder", s.handleOpenFolder)
	return s.securityHeaders(s.hostProtect(s.csrfProtect(mux)))
}

// securityHeaders は全レスポンスにセキュリティヘッダを付与します。
func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
		next.ServeHTTP(w, r)
	})
}

// hostProtect は全メソッドで Host ヘッダを検証します（DNS リバインディング対策）。
// Start 後は実際のリスンポートと一致する 127.0.0.1/localhost のみ許可し、
// Start 前も 127.0.0.1/localhost（任意ポート）以外は fail-closed で 403 にします。
func (s *Server) hostProtect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.hostAllowed(r) {
			writeJSONError(w, http.StatusForbidden, "host not allowed")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) hostAllowed(r *http.Request) bool {
	host := strings.TrimSpace(r.Host)
	if host == "" {
		return false
	}
	hname, portStr, err := net.SplitHostPort(host)
	if err != nil {
		// ポート無し形式 (例: "localhost") もホスト名のみで判定する。
		hname = host
		portStr = ""
	}
	hname = strings.ToLower(hname)
	if hname != "127.0.0.1" && hname != "localhost" {
		return false
	}
	s.mu.Lock()
	boundPort := s.boundPort
	started := s.started && s.url != ""
	s.mu.Unlock()
	if started {
		if boundPort <= 0 {
			return false
		}
		return portStr == strconv.Itoa(boundPort)
	}
	return true
}

// csrfProtect は全非 GET リクエストに CSRF チェックを強制します。
func (s *Server) csrfProtect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if r.Header.Get(requiredHeaderName) != requiredHeaderValue {
				writeJSONError(w, http.StatusForbidden, "missing or invalid X-Requested-With header")
				return
			}
			if origin := r.Header.Get("Origin"); origin != "" {
				if !s.originAllowed(r, origin) {
					writeJSONError(w, http.StatusForbidden, "origin not allowed")
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) originAllowed(r *http.Request, origin string) bool {
	allowed := map[string]bool{}
	s.mu.Lock()
	url := s.url
	s.mu.Unlock()
	if url != "" {
		if u, err := parseOriginPort(url); err == nil && u != "" {
			allowed["http://127.0.0.1:"+u] = true
			allowed["http://localhost:"+u] = true
		}
		allowed[url] = true
		return allowed[origin]
	}
	// Start 前（テスト等）: Host と同一オリジンのみ許可する。
	if r.Host != "" {
		allowed["http://"+r.Host] = true
		if strings.HasPrefix(r.Host, "127.0.0.1:") {
			allowed["http://localhost:"+strings.TrimPrefix(r.Host, "127.0.0.1:")] = true
		}
		if strings.HasPrefix(r.Host, "localhost:") {
			allowed["http://127.0.0.1:"+strings.TrimPrefix(r.Host, "localhost:")] = true
		}
	}
	return allowed[origin]
}

func parseOriginPort(url string) (string, error) {
	rest := strings.TrimPrefix(url, "http://")
	rest = strings.TrimPrefix(rest, "https://")
	if i := strings.LastIndex(rest, ":"); i >= 0 {
		return rest[i+1:], nil
	}
	return "", fmt.Errorf("webui: no port in %q", url)
}

// --- handlers ---

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	data, err := fs.ReadFile(staticFS, "static/index.html")
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "static asset not found")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

type stateResponse struct {
	Status  AgentStatus         `json:"status"`
	Config  MaskedConfig        `json:"config"`
	Stats   store.SummaryStats  `json:"stats"`
	Matches []store.MatchRecord `json:"matches"`
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	matches := s.service.ListMatches(50)
	if matches == nil {
		matches = []store.MatchRecord{}
	}
	writeJSON(w, http.StatusOK, stateResponse{
		Status:  s.service.Status(),
		Config:  MaskConfig(s.service.Config()),
		Stats:   s.service.Stats(),
		Matches: matches,
	})
}

func (s *Server) handleSetupCode(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code string `json:"code"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Code) == "" {
		writeJSONError(w, http.StatusBadRequest, "code is empty")
		return
	}
	info, err := s.service.ApplySetupCode(r.Context(), strings.TrimSpace(req.Code))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleRemoteManual(w http.ResponseWriter, r *http.Request) {
	var req struct {
		EndpointURL string `json:"endpointUrl"`
		Token       string `json:"token"`
		Label       string `json:"label"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.EndpointURL) == "" || strings.TrimSpace(req.Token) == "" {
		writeJSONError(w, http.StatusBadRequest, "endpointUrl and token are required")
		return
	}
	info, err := s.service.ApplyManualRemote(r.Context(), req.EndpointURL, req.Token, req.Label)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleRemoteClear(w http.ResponseWriter, r *http.Request) {
	if err := s.service.ClearRemote(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	info, err := s.service.TestConnection(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		CustomOnly    bool `json:"customOnly"`
		AutoStart     bool `json:"autoStart"`
		Notifications bool `json:"notifications"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := s.service.UpdateSettings(req.CustomOnly, req.AutoStart, req.Notifications); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleSyncRecent(w http.ResponseWriter, r *http.Request) {
	summary, err := s.service.SyncRecentCustom(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func (s *Server) handleRetry(w http.ResponseWriter, r *http.Request) {
	matchID := r.PathValue("matchId")
	if strings.TrimSpace(matchID) == "" {
		writeJSONError(w, http.StatusBadRequest, "matchId is empty")
		return
	}
	if err := s.service.RequeueMatch(matchID); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleOpenFolder(w http.ResponseWriter, r *http.Request) {
	if err := s.service.OpenMatchesFolder(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// --- helpers ---

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return false
	}
	// 余剰トークンがないことを確認する (EOF チェック)。
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON: trailing data")
		} else {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		}
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": sanitizeErrorMessage(msg)})
}

// sanitizeErrorMessage は改行・制御文字を除去し最大200文字に制限します。
// ファイルパスや上流 HTML 等の生の内部エラー露出を抑えます。
func sanitizeErrorMessage(msg string) string {
	var b strings.Builder
	for _, rn := range msg {
		if rn == '\r' || rn == '\n' || rn == '\t' {
			b.WriteRune(' ')
			continue
		}
		if unicode.IsControl(rn) {
			continue
		}
		b.WriteRune(rn)
	}
	s := strings.TrimSpace(b.String())
	if utf8.RuneCountInString(s) > 200 {
		r := []rune(s)
		s = string(r[:200])
	}
	return s
}
