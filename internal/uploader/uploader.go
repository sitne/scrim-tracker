// Package uploader はローカルに保存された試合詳細を valo-bot VM へ
// アップロードします（docs/VM_API_SPEC.md 準拠）。標準ライブラリのみを使用します。
package uploader

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sitne/scrim-tracker/internal/config"
	"github.com/sitne/scrim-tracker/internal/store"
)

// ErrAuthError は 401/403（トークン失効・権限不足）を表します。
var ErrAuthError = errors.New("uploader: 認証エラー（連携トークンが無効または失効しています。valo-bot で連携コードを再発行してください）")

// DefaultClientVersion は Options.ClientVersion が空の場合の既定値です。
const DefaultClientVersion = "0.1.0"

// PingResult は GET /api/client-matches/ping の結果です。
type PingResult struct {
	OK            bool
	ServerVersion string
	DisplayName   string
	DiscordID     string
	Slug          string
	LinkedPUUID   string
	Message       string
}

// Event は通知コールバック用のイベントです。
// Kind は "uploaded"|"duplicate"|"rejected"|"auth_error"|"retry_scheduled" です。
type Event struct {
	Kind    string
	MatchID string
	Title   string
	Message string
}

// Options は Uploader の生成オプションです。
type Options struct {
	HTTPClient    *http.Client
	ClientVersion string
	Backoffs      []time.Duration
	PollInterval  time.Duration
	OnEvent       func(Event)
}

var defaultBackoffs = []time.Duration{
	30 * time.Second,
	1 * time.Minute,
	2 * time.Minute,
	5 * time.Minute,
	15 * time.Minute,
}

// Uploader は試合詳細のアップロードとバックグラウンド再送を行います。
type Uploader struct {
	cfg    *config.Manager
	st     *store.Store
	client *http.Client

	clientVersion string
	backoffs      []time.Duration
	pollInterval  time.Duration
	onEvent       func(Event)

	wakeCh     chan struct{}
	authPaused atomic.Bool
}

// New は Uploader を作ります。
func New(cfg *config.Manager, st *store.Store, opts Options) *Uploader {
	client := opts.HTTPClient
	if client == nil {
		client = defaultHTTPClient()
	}
	version := opts.ClientVersion
	if version == "" {
		version = DefaultClientVersion
	}
	backoffs := opts.Backoffs
	if len(backoffs) == 0 {
		backoffs = append([]time.Duration(nil), defaultBackoffs...)
	} else {
		backoffs = append([]time.Duration(nil), backoffs...)
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = 15 * time.Second
	}
	return &Uploader{
		cfg:           cfg,
		st:            st,
		client:        client,
		clientVersion: version,
		backoffs:      backoffs,
		pollInterval:  poll,
		onEvent:       opts.OnEvent,
		wakeCh:        make(chan struct{}, 1),
	}
}

// defaultHTTPClient は timeout とリダイレクト拒否を設定した既定クライアントです。
// ErrUseLastResponse により https→http ダウングレードやクロスホストへの
// Bearer トークン漏洩を防ぎます。
func defaultHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// sanitize は設定トークンを伏せ、最大 300 文字にトリムします（LastError / イベント保存前用）。
func (u *Uploader) sanitize(s string) string {
	return sanitizeMessage(s, u.token())
}

func sanitizeMessage(s, token string) string {
	if token != "" {
		s = strings.ReplaceAll(s, token, "[REDACTED]")
		// "Bearer <token>" 形式も念のため（token 置換で通常は消えます）。
		s = strings.ReplaceAll(s, "Bearer "+token, "Bearer [REDACTED]")
	}
	r := []rune(s)
	if len(r) > 300 {
		s = string(r[:300])
	}
	return s
}

func (u *Uploader) emit(ev Event) {
	ev.Message = u.sanitize(ev.Message)
	ev.Title = u.sanitize(ev.Title)
	if u != nil && u.onEvent != nil {
		u.onEvent(ev)
	}
}

func (u *Uploader) deleteRawIfNotSaving(matchID string) {
	if u != nil && u.cfg != nil && !u.cfg.Get().SaveLocalCopy && u.st != nil {
		// ベストエフォート: 削除失敗時はアップロード成功を巻き戻さず、
		// ログ等への影響なく安全に処理する。成功時は DeleteRawMatch が
		// 台帳上の LocalPath もクリアする。
		_ = u.st.DeleteRawMatch(matchID)
	}
}

// IsAuthPaused は認証エラーにより自動送信が一時停止中かどうかを返します。
func (u *Uploader) IsAuthPaused() bool {
	return u != nil && u.authPaused.Load()
}

// Wake はバックグラウンドループに即時の再送確認を要求します。
func (u *Uploader) Wake() {
	if u == nil {
		return
	}
	select {
	case u.wakeCh <- struct{}{}:
	default:
	}
}

// ResumeAfterAuthUpdate は連携コード更新時に認証停止を解除し、再送を再開します。
// 認証エラーになったレコード（およびローカル限定レコード）も Pending に戻します。
func (u *Uploader) ResumeAfterAuthUpdate() {
	if u == nil {
		return
	}
	u.authPaused.Store(false)
	if u.st != nil && u.cfg != nil {
		customOnly := u.cfg.Get().CustomOnly
		_, _ = u.st.RequeueUploadable(customOnly)
	}
	u.Wake()
}

// endpoint は設定中のベース URL（末尾スラッシュなし）を返します。
func (u *Uploader) endpoint() string {
	if u == nil || u.cfg == nil {
		return ""
	}
	return strings.TrimRight(strings.TrimSpace(u.cfg.Get().EndpointURL), "/")
}

func (u *Uploader) token() string {
	if u == nil || u.cfg == nil {
		return ""
	}
	return u.cfg.Get().Token
}

// backoffFor は Attempts（失敗回数）に対応するリトライ間隔を返します。
// 一覧を超えた場合は最終値固定です。
func (u *Uploader) backoffFor(attempts int) time.Duration {
	if len(u.backoffs) == 0 {
		return defaultBackoffs[len(defaultBackoffs)-1]
	}
	if attempts < 0 {
		attempts = 0
	}
	if attempts >= len(u.backoffs) {
		return u.backoffs[len(u.backoffs)-1]
	}
	return u.backoffs[attempts]
}

func parseRetryAfter(v string) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0, false
		}
		d := time.Duration(secs) * time.Second
		if d > time.Hour {
			d = time.Hour
		}
		return d, true
	}
	if t, err := http.ParseTime(v); err == nil {
		d := time.Until(t)
		if d < 0 {
			d = 0
		}
		if d > time.Hour {
			d = time.Hour
		}
		return d, true
	}
	return 0, false
}

type pingResponse struct {
	OK            bool   `json:"ok"`
	ServerVersion string `json:"serverVersion"`
	Error         string `json:"error"`
	Message       string `json:"message"`
	User          struct {
		DiscordID   string `json:"discordId"`
		DisplayName string `json:"displayName"`
		Slug        string `json:"slug"`
	} `json:"user"`
	LinkedPUUID string `json:"linkedPuuid"`
}

type uploadResponse struct {
	Status    string `json:"status"`
	MatchID   string `json:"matchId"`
	MessageID string `json:"messageId"`
	Reason    string `json:"reason"`
	Message   string `json:"message"`
	Error     string `json:"error"`
}

func readBodyLimited(r io.Reader) []byte {
	body, _ := io.ReadAll(io.LimitReader(r, 1<<20))
	return body
}

func bodyMessage(body []byte, fallback string) string {
	var parsed struct {
		Message string `json:"message"`
		Reason  string `json:"reason"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err == nil {
		var parts []string
		if parsed.Reason != "" {
			parts = append(parts, parsed.Reason)
		}
		if parsed.Message != "" {
			parts = append(parts, parsed.Message)
		}
		if parsed.Error != "" && parsed.Error != parsed.Reason && parsed.Error != parsed.Message {
			parts = append(parts, parsed.Error)
		}
		if len(parts) > 0 {
			return strings.Join(parts, ": ")
		}
	}
	if s := strings.TrimSpace(string(body)); s != "" {
		return s
	}
	return fallback
}

// Ping は GET /api/client-matches/ping で疎通・紐付けを確認します。
func (u *Uploader) Ping(ctx context.Context, puuid string) (PingResult, error) {
	if u == nil || u.cfg == nil || u.st == nil {
		return PingResult{}, errors.New("uploader: config/store が未初期化です")
	}
	endpoint := u.endpoint()
	if endpoint == "" {
		return PingResult{}, errors.New("uploader: エンドポイントURLが設定されていません（連携コードを設定してください）")
	}
	token := u.token()
	if token == "" {
		return PingResult{}, fmt.Errorf("%w: トークンが設定されていません", ErrAuthError)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/api/client-matches/ping", nil)
	if err != nil {
		return PingResult{}, fmt.Errorf("uploader: ping request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Client-Version", u.clientVersion)
	if puuid != "" {
		req.Header.Set("X-Riot-PUUID", puuid)
	}
	resp, err := u.client.Do(req)
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return PingResult{}, ctx.Err()
		}
		return PingResult{}, fmt.Errorf("uploader: ping: %w", err)
	}
	defer resp.Body.Close()
	body := readBodyLimited(resp.Body)

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		msg := u.sanitize(bodyMessage(body, "連携トークンが無効または失効しています。valo-bot で再発行してください。"))
		return PingResult{OK: false, Message: msg},
			fmt.Errorf("%w (HTTP %d): %s", ErrAuthError, resp.StatusCode, msg)
	}
	if resp.StatusCode != http.StatusOK {
		return PingResult{}, fmt.Errorf("uploader: ping failed: HTTP %d: %s", resp.StatusCode, u.sanitize(bodyMessage(body, "")))
	}
	// HTTP 200 でも有効 JSON で ok:true でなければエラー（HTML/空ボディ等を成功扱いしない）。
	var parsed pingResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return PingResult{}, fmt.Errorf("uploader: parse ping response: %w", err)
	}
	result := PingResult{
		OK:            parsed.OK,
		ServerVersion: parsed.ServerVersion,
		DisplayName:   parsed.User.DisplayName,
		DiscordID:     parsed.User.DiscordID,
		Slug:          parsed.User.Slug,
		LinkedPUUID:   parsed.LinkedPUUID,
		Message:       parsed.Message,
	}
	if result.Message == "" && parsed.Error != "" {
		result.Message = parsed.Error
	}
	result.Message = u.sanitize(result.Message)
	if !parsed.OK {
		msg := result.Message
		if msg == "" {
			msg = u.sanitize(bodyMessage(body, "ping failed"))
		}
		result.Message = msg
		return result, fmt.Errorf("uploader: ping failed: %s", msg)
	}
	return result, nil
}

type uploadEnvelope struct {
	SchemaVersion int              `json:"schemaVersion"`
	ClientVersion string           `json:"clientVersion"`
	CapturedAt    time.Time        `json:"capturedAt"`
	Uploader      envelopeUploader `json:"uploader"`
	MatchID       string           `json:"matchId"`
	MatchDetails  json.RawMessage  `json:"matchDetails"`
}

type envelopeUploader struct {
	PUUID  string `json:"puuid"`
	Region string `json:"region"`
	Shard  string `json:"shard"`
}

func gzipCompress(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(data); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// UploadMatch は 1 試合分を VM へ送信します。
//
// 戻り値: 取り込み成功・重複・恒久棄却（422/400）は nil。
// 認証エラー（401/403）と一時障害（429/5xx/ネットワーク）はエラーを返し、
// それぞれ AuthError / Pending（再送予定付き）として保存します。
func (u *Uploader) UploadMatch(ctx context.Context, matchID string) error {
	if u == nil || u.cfg == nil || u.st == nil {
		return errors.New("uploader: config/store が未初期化です")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rec, ok := u.st.GetRecord(matchID)
	if !ok {
		return fmt.Errorf("uploader: record %q not found", matchID)
	}
	endpoint := u.endpoint()
	if endpoint == "" {
		return errors.New("uploader: エンドポイントURLが設定されていません（連携コードを設定してください）")
	}
	token := u.token()
	if token == "" {
		u.authPaused.Store(true)
		u.emit(Event{Kind: "auth_error", MatchID: matchID, Title: "認証エラー",
			Message: "連携トークンが設定されていません。連携コードを設定してください。"})
		if err := u.st.MarkUploadResult(matchID, store.StatusAuthError, "", "連携トークンが設定されていません", nil, true); err != nil {
			return err
		}
		return fmt.Errorf("%w: トークンが設定されていません", ErrAuthError)
	}
	raw, err := u.st.ReadRawMatch(matchID)
	if err != nil {
		return fmt.Errorf("uploader: read raw match %q: %w", matchID, err)
	}
	capturedAt := rec.CapturedAt
	if capturedAt.IsZero() {
		capturedAt = time.Now().UTC()
	}
	env := uploadEnvelope{
		SchemaVersion: 1,
		ClientVersion: u.clientVersion,
		CapturedAt:    capturedAt,
		Uploader: envelopeUploader{
			PUUID:  rec.UploaderPUUID,
			Region: rec.Region,
			Shard:  rec.Shard,
		},
		MatchID:      matchID,
		MatchDetails: json.RawMessage(raw),
	}
	payload, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("uploader: marshal envelope: %w", err)
	}
	compressed, err := gzipCompress(payload)
	if err != nil {
		return fmt.Errorf("uploader: gzip: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/api/client-matches", bytes.NewReader(compressed))
	if err != nil {
		return fmt.Errorf("uploader: create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("X-Match-Id", matchID)
	req.Header.Set("X-Client-Version", u.clientVersion)

	resp, err := u.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return u.scheduleRetry(matchID, rec, fmt.Errorf("network error: %w", err), 0)
	}
	defer resp.Body.Close()
	body := readBodyLimited(resp.Body)

	var parsed uploadResponse
	parseErr := json.Unmarshal(body, &parsed)
	status := strings.ToLower(strings.TrimSpace(parsed.Status))
	msg := u.sanitize(bodyMessage(body, fmt.Sprintf("HTTP %d", resp.StatusCode)))
	is200or201 := resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated

	switch {
	case is200or201 && status == "imported":
		if err := u.st.MarkUploadResult(matchID, store.StatusUploaded, parsed.MessageID, "", nil, true); err != nil {
			return err
		}
		u.deleteRawIfNotSaving(matchID)
		u.emit(Event{Kind: "uploaded", MatchID: matchID, Title: "試合を送信しました",
			Message: messageOr(parsed.Message, "アップロードが完了しました")})
		return nil

	case is200or201 && status == "duplicate":
		if err := u.st.MarkUploadResult(matchID, store.StatusDuplicate, parsed.MessageID, "", nil, true); err != nil {
			return err
		}
		u.deleteRawIfNotSaving(matchID)
		u.emit(Event{Kind: "duplicate", MatchID: matchID, Title: "重複した試合です",
			Message: messageOr(parsed.Message, "すでに登録済みの試合です")})
		return nil

	case is200or201 && status == "rejected":
		return u.markRejected(matchID, msg)

	case is200or201:
		// 200/201 でも status が imported/duplicate/rejected でない
		// （空・未知・キャプティブポータル HTML・空ボディ等）場合は
		// 成功扱いせず、一時エラーとして再送予約する。
		reason := "unexpected success response"
		if parseErr != nil {
			reason = "unexpected success response (invalid JSON)"
		} else if status != "" {
			reason = fmt.Sprintf("unexpected success response status=%q", status)
		}
		return u.scheduleRetry(matchID, rec,
			fmt.Errorf("temporary failure: HTTP %d: %s: %s", resp.StatusCode, reason, msg), 0)

	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		u.authPaused.Store(true)
		if err := u.st.MarkUploadResult(matchID, store.StatusAuthError, "", msg, nil, true); err != nil {
			return err
		}
		u.emit(Event{Kind: "auth_error", MatchID: matchID, Title: "認証エラー",
			Message: "連携トークンが無効または失効しています。連携コードを再設定してください。"})
		return fmt.Errorf("%w (HTTP %d): %s", ErrAuthError, resp.StatusCode, msg)

	case resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity:
		return u.markRejected(matchID, msg)

	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout ||
		resp.StatusCode >= 500:
		var retryAfter time.Duration
		if d, ok := parseRetryAfter(resp.Header.Get("Retry-After")); ok {
			retryAfter = d
		}
		return u.scheduleRetry(matchID, rec,
			fmt.Errorf("temporary failure: HTTP %d: %s", resp.StatusCode, msg), retryAfter)

	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		// 上記以外の 4xx は恒久的な棄却として扱う。
		return u.markRejected(matchID, msg)

	default:
		// 200/201 以外の 2xx・3xx 等は成功扱いせず一時障害として再送する。
		return u.scheduleRetry(matchID, rec, fmt.Errorf("temporary failure: HTTP %d: %s", resp.StatusCode, msg), 0)
	}
}

func messageOr(s, fallback string) string {
	if strings.TrimSpace(s) != "" {
		return s
	}
	return fallback
}

func (u *Uploader) markRejected(matchID, reason string) error {
	reason = u.sanitize(reason)
	if err := u.st.MarkUploadResult(matchID, store.StatusRejected, "", reason, nil, true); err != nil {
		return err
	}
	u.emit(Event{Kind: "rejected", MatchID: matchID, Title: "試合が棄却されました", Message: reason})
	return nil
}

func (u *Uploader) scheduleRetry(matchID string, rec store.MatchRecord, cause error, retryAfter time.Duration) error {
	delay := retryAfter
	if delay <= 0 {
		delay = u.backoffFor(rec.Attempts)
	}
	next := time.Now().UTC().Add(delay)
	sanitizedCause := u.sanitize(cause.Error())
	if err := u.st.MarkUploadResult(matchID, store.StatusPending, "", sanitizedCause, &next, true); err != nil {
		return err
	}
	u.emit(Event{
		Kind:    "retry_scheduled",
		MatchID: matchID,
		Title:   "再送を予定しています",
		Message: fmt.Sprintf("%s に再送予定: %s", next.Format(time.RFC3339), sanitizedCause),
	})
	return cause
}

// Run はバックグラウンドループです。ctx が終了するまで
// Wake() と定期ティッカーで期限到来済みの Pending を順番に送信します。
func (u *Uploader) Run(ctx context.Context) {
	if u == nil || u.cfg == nil || u.st == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	u.drain(ctx)

	ticker := time.NewTicker(u.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			u.drain(ctx)
		case <-u.wakeCh:
			u.drain(ctx)
		}
	}
}

func (u *Uploader) drain(ctx context.Context) {
	if u.cfg == nil || !u.cfg.HasRemote() || u.IsAuthPaused() {
		return
	}
	now := time.Now().UTC()
	for _, rec := range u.st.DuePendingRecords(now) {
		if ctx.Err() != nil || u.IsAuthPaused() || !u.cfg.HasRemote() {
			return
		}
		_ = u.UploadMatch(ctx, rec.MatchID)
	}
}
