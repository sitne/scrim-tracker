package riot

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	maxMatchDetailsBytes = 16 << 20 // 16 MiB
	maxRemoteBytes       = 2 << 20  // 2 MiB
)

// noRedirect はリダイレクトを辿らず、そのままの 3xx レスポンスを返します。
// これにより Authorization / X-Riot-Entitlements-JWT の漏洩を防ぎます。
func noRedirect(req *http.Request, via []*http.Request) error {
	return http.ErrUseLastResponse
}

func defaultLocalHTTPClient() *http.Client {
	return &http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: noRedirect,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // ローカル自己署名証明書のため必須
		},
	}
}

func defaultRemoteHTTPClient() *http.Client {
	return &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: noRedirect,
	}
}

// sanitizeEndpoint はクエリ・userinfo・フラグメントを除去し、
// パス中の UUID（36文字）セグメントをマスクします。
func sanitizeEndpoint(endpoint string) string {
	if endpoint == "" {
		return ""
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		// パース不能時はクエリ以降を落とし、UUID をマスクする。
		s := endpoint
		if i := strings.IndexByte(s, '?'); i >= 0 {
			s = s[:i]
		}
		if i := strings.IndexByte(s, '#'); i >= 0 {
			s = s[:i]
		}
		return maskUUIDsInText(s)
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	parts := strings.Split(u.Path, "/")
	for i, p := range parts {
		if isUUIDLike(p) {
			parts[i] = "***"
		}
	}
	u.Path = strings.Join(parts, "/")
	u.RawPath = ""
	return strings.ReplaceAll(u.String(), "%2A%2A%2A", "***")
}

func maskUUIDsInText(s string) string {
	// '/' 等の区切りごとに UUID をマスクする簡易版。
	parts := strings.FieldsFunc(s, func(r rune) bool {
		return r == '/' || r == '?' || r == '&' || r == '='
	})
	_ = parts
	// 全体走査で 36 文字 UUID を置換する。
	var b strings.Builder
	runes := []rune(s)
	for i := 0; i < len(runes); {
		if i+36 <= len(runes) {
			cand := string(runes[i : i+36])
			if isUUIDLike(cand) {
				b.WriteString("***")
				i += 36
				continue
			}
		}
		b.WriteRune(runes[i])
		i++
	}
	return b.String()
}

func isUUIDLike(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			isHex := (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')
			if !isHex {
				return false
			}
		}
	}
	return true
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func newAPIError(status int, body []byte, endpoint string) *APIError {
	return &APIError{StatusCode: status, Body: string(body), Endpoint: sanitizeEndpoint(endpoint)}
}

// ClientPlatformB64 は X-Riot-ClientPlatform ヘッダ用の Base64 文字列です。
const ClientPlatformB64 = "eyJwbGF0Zm9ybVR5cGUiOiJQQyIsInBsYXRmb3JtT1MiOiJXaW5kb3dzIiwicGxhdGZvcm1PU1ZlcnNpb24iOiIxMC4wLjE5MDQ0LjEuMjU2LjY0Yml0IiwicGxhdGZvcm1DaGlwc2V0IjoiVW5rbm93biJ9"

// APIError は Riot API の非 200 レスポンスを表します。
type APIError struct {
	StatusCode int
	Body       string
	Endpoint   string
}

func (e *APIError) Error() string {
	body := truncateRunes(e.Body, 256)
	if e.Endpoint != "" {
		return fmt.Sprintf("riot api error: status=%d endpoint=%s body=%s", e.StatusCode, sanitizeEndpoint(e.Endpoint), body)
	}
	return fmt.Sprintf("riot api error: status=%d body=%s", e.StatusCode, body)
}

// IsStatus は指定ステータスコードかどうかを返します。
func (e *APIError) IsStatus(code int) bool {
	return e != nil && e.StatusCode == code
}

// Identity は接続中のアカウント情報を表します。
type Identity struct {
	PUUID, Region, Shard, ClientVersion string
}

// MatchHistoryEntry は match-history の1件です。
type MatchHistoryEntry struct {
	MatchID             string
	GameStartTimeMillis int64
	QueueID             string
}

// Options は Client の生成オプションです。テスト時にモックURLや
// カスタム HTTP クライアントを注入できます。
type Options struct {
	LockfilePath     string
	LogFilePath      string
	LocalBaseURL     string
	PDBaseURL        string
	GLZBaseURL       string
	VersionAPIURL    string
	LocalHTTPClient  *http.Client
	RemoteHTTPClient *http.Client
}

// Client は Riot Client ローカル API / PD API / GLZ API のクライアントです。
type Client struct {
	opts Options

	mu                sync.Mutex
	lockfile          Lockfile
	accessToken       string
	entitlementsToken string
	puuid             string
	region            string
	shard             string
	clientVersion     string
	connected         bool
}

// NewClient は Options から Client を生成します。
func NewClient(opts Options) *Client {
	c := &Client{opts: opts}
	if c.opts.LockfilePath == "" {
		c.opts.LockfilePath = DefaultLockfilePath()
	}
	if c.opts.LogFilePath == "" {
		c.opts.LogFilePath = DefaultLogFilePath()
	}
	if c.opts.VersionAPIURL == "" {
		c.opts.VersionAPIURL = "https://valorant-api.com/v1/version"
	}
	if c.opts.LocalHTTPClient == nil {
		c.opts.LocalHTTPClient = defaultLocalHTTPClient()
	}
	if c.opts.RemoteHTTPClient == nil {
		c.opts.RemoteHTTPClient = defaultRemoteHTTPClient()
	}
	return c
}

// New は NewClient のエイリアスです。
func New(opts Options) *Client { return NewClient(opts) }

// RemoteHTTPClientOrDefault は RemoteHTTPClient が未設定なら通常の TLS 検証を行う
// デフォルトクライアントを設定します（Local のような InsecureSkipVerify は使いません）。
// 後方互換のため公開シグネチャを維持しますが、内部はロック下で書き換えます。
func (c *Client) RemoteHTTPClientOrDefault() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.opts.RemoteHTTPClient == nil {
		c.opts.RemoteHTTPClient = defaultRemoteHTTPClient()
	}
}

// --- URL 解決 ---

func (c *Client) localBaseURL() string {
	if strings.TrimSpace(c.opts.LocalBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(c.opts.LocalBaseURL), "/")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lockfile.Port != 0 {
		return fmt.Sprintf("https://127.0.0.1:%d", c.lockfile.Port)
	}
	return ""
}

func (c *Client) pdBaseURL() string {
	if strings.TrimSpace(c.opts.PDBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(c.opts.PDBaseURL), "/")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.region != "" {
		return fmt.Sprintf("https://pd.%s.a.pvp.net", c.region)
	}
	return ""
}

func (c *Client) glzBaseURL() string {
	if strings.TrimSpace(c.opts.GLZBaseURL) != "" {
		return strings.TrimRight(strings.TrimSpace(c.opts.GLZBaseURL), "/")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.region != "" && c.shard != "" {
		return fmt.Sprintf("https://glz-%s-1.%s.a.pvp.net", c.region, c.shard)
	}
	return ""
}

func (c *Client) remoteClient() *http.Client {
	c.mu.Lock()
	cl := c.opts.RemoteHTTPClient
	c.mu.Unlock()
	if cl != nil {
		return cl
	}
	return defaultRemoteHTTPClient()
}

func (c *Client) localClient() *http.Client {
	c.mu.Lock()
	cl := c.opts.LocalHTTPClient
	c.mu.Unlock()
	if cl != nil {
		return cl
	}
	return defaultLocalHTTPClient()
}

// --- 接続 ---

// Connect は lockfile 読込、entitlements 取得、ログからの region/shard/version 抽出を行います。
func (c *Client) Connect(ctx context.Context) error {
	lf, err := ReadLockfile(c.opts.LockfilePath)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.lockfile = lf
	c.mu.Unlock()

	if err := c.fetchEntitlements(ctx); err != nil {
		return err
	}

	// ShooterGame.log から抽出（失敗しても接続自体は継続し、バージョンのみフォールバックする）。
	logPath := c.opts.LogFilePath
	if info, err := ReadLogFile(logPath); err == nil {
		c.mu.Lock()
		if info.Region != "" {
			c.region = info.Region
		}
		if info.Shard != "" {
			c.shard = info.Shard
		}
		if info.ClientVersion != "" {
			c.clientVersion = info.ClientVersion
		}
		c.mu.Unlock()
	}

	c.mu.Lock()
	needVersion := c.clientVersion == ""
	versionURL := c.opts.VersionAPIURL
	c.mu.Unlock()
	if needVersion && versionURL != "" {
		if v, err := c.fetchClientVersion(ctx, versionURL); err == nil && v != "" {
			c.mu.Lock()
			c.clientVersion = v
			c.mu.Unlock()
		}
	}

	c.mu.Lock()
	c.connected = true
	c.mu.Unlock()
	return nil
}

func (c *Client) fetchClientVersion(ctx context.Context, versionURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, versionURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := c.remoteClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxRemoteBytes))
	if resp.StatusCode != http.StatusOK {
		return "", newAPIError(resp.StatusCode, body, versionURL)
	}
	var parsed struct {
		Data struct {
			RiotClientVersion string `json:"riotClientVersion"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", err
	}
	return parsed.Data.RiotClientVersion, nil
}

// RefreshEntitlements はトークンキャッシュを更新します。
func (c *Client) RefreshEntitlements(ctx context.Context) error {
	// lockfile が差し替わっていれば取り込む。
	if lf, err := ReadLockfile(c.opts.LockfilePath); err == nil {
		c.mu.Lock()
		c.lockfile = lf
		c.mu.Unlock()
	}
	return c.fetchEntitlements(ctx)
}

func (c *Client) fetchEntitlements(ctx context.Context) error {
	base := c.localBaseURL()
	if base == "" {
		return fmt.Errorf("local base URL is not configured (lockfile not read?)")
	}
	endpoint := base + "/entitlements/v1/token"
	c.mu.Lock()
	lf := c.lockfile
	c.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth("riot", lf.Password)
	req.Header.Set("Accept", "application/json")

	resp, err := c.localClient().Do(req)
	if err != nil {
		return fmt.Errorf("entitlements request: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxRemoteBytes))
	if resp.StatusCode != http.StatusOK {
		return newAPIError(resp.StatusCode, body, endpoint)
	}
	var parsed struct {
		AccessToken string `json:"accessToken"`
		Token       string `json:"token"`
		Subject     string `json:"subject"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return fmt.Errorf("parse entitlements: %w", err)
	}
	puuid := strings.TrimSpace(parsed.Subject)
	if puuid == "" && parsed.AccessToken != "" {
		puuid = jwtSubject(parsed.AccessToken)
	}
	if puuid == "" && parsed.Token != "" {
		// フォールバックとして entitlements JWT からも取得を試みる。
		puuid = jwtSubject(parsed.Token)
	}
	c.mu.Lock()
	c.accessToken = parsed.AccessToken
	c.entitlementsToken = parsed.Token
	if puuid != "" {
		c.puuid = puuid
	}
	c.connected = true
	c.mu.Unlock()
	return nil
}

// jwtSubject は JWT の payload から sub を取得します。
// RawURLEncoding -> StdEncoding の順にフォールバックします。
func jwtSubject(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return ""
	}
	payloadSeg := strings.TrimSpace(parts[1])
	decoded, err := decodeBase64Flex(payloadSeg)
	if err != nil {
		return ""
	}
	var claims map[string]any
	if err := json.Unmarshal(decoded, &claims); err != nil {
		return ""
	}
	if s, ok := claims["sub"].(string); ok {
		return s
	}
	return ""
}

// LockfileChanged は現在の lockfile と保持中の lockfile を比較します。
func (c *Client) LockfileChanged() (bool, error) {
	current, err := ReadLockfile(c.opts.LockfilePath)
	if err != nil {
		return false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lockfile == (Lockfile{}) {
		return true, nil
	}
	return !current.Equal(c.lockfile), nil
}

// Identity は現在の接続情報を返します。
func (c *Client) Identity() Identity {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Identity{PUUID: c.puuid, Region: c.region, Shard: c.shard, ClientVersion: c.clientVersion}
}

// IsConnected は接続中かどうかを返します。
func (c *Client) IsConnected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected
}

// Disconnect はトークンと接続状態をクリアします。
func (c *Client) Disconnect() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.accessToken = ""
	c.entitlementsToken = ""
	c.puuid = ""
	c.region = ""
	c.shard = ""
	c.clientVersion = ""
	c.lockfile = Lockfile{}
	c.connected = false
}

// --- 認証ヘッダ共通 ---

func (c *Client) setRemoteHeaders(req *http.Request) {
	c.mu.Lock()
	at := c.accessToken
	et := c.entitlementsToken
	cv := c.clientVersion
	c.mu.Unlock()
	if at != "" {
		req.Header.Set("Authorization", "Bearer "+at)
	}
	if et != "" {
		req.Header.Set("X-Riot-Entitlements-JWT", et)
	}
	if cv != "" {
		req.Header.Set("X-Riot-ClientVersion", cv)
	}
	req.Header.Set("X-Riot-ClientPlatform", ClientPlatformB64)
	req.Header.Set("Accept", "application/json")
}

func (c *Client) setLocalHeaders(req *http.Request) {
	c.mu.Lock()
	at := c.accessToken
	c.mu.Unlock()
	if at != "" {
		req.Header.Set("Authorization", "Bearer "+at)
	}
	req.Header.Set("Accept", "application/json")
}

// doRemote は PD/GLZ 向け GET を実行し、401 時は再認証して1回だけリトライします。
// 戻り値はステータスコードと本文です。
func (c *Client) doRemote(ctx context.Context, endpoint string) (int, []byte, error) {
	return c.doRemoteLimit(ctx, endpoint, maxRemoteBytes)
}

func (c *Client) doRemoteLimit(ctx context.Context, endpoint string, limit int64) (int, []byte, error) {
	doOnce := func() (int, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return 0, nil, err
		}
		c.setRemoteHeaders(req)
		resp, err := c.remoteClient().Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, limit))
		return resp.StatusCode, body, nil
	}
	status, body, err := doOnce()
	if err != nil {
		return status, body, err
	}
	if status == http.StatusUnauthorized {
		if rerr := c.RefreshEntitlements(ctx); rerr != nil {
			return status, body, rerr
		}
		status, body, err = doOnce()
		if err != nil {
			return status, body, err
		}
	}
	return status, body, nil
}

func (c *Client) doLocal(ctx context.Context, endpoint string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, nil, err
	}
	c.setLocalHeaders(req)
	resp, err := c.localClient().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxRemoteBytes))
	return resp.StatusCode, body, nil
}

// --- API メソッド ---

// GetPresence は GET /chat/v4/presences を呼び、自プレゼンスを返します。
func (c *Client) GetPresence(ctx context.Context) (PresenceInfo, error) {
	base := c.localBaseURL()
	if base == "" {
		return PresenceInfo{}, fmt.Errorf("local base URL is not configured")
	}
	endpoint := base + "/chat/v4/presences"
	status, body, err := c.doLocal(ctx, endpoint)
	if err != nil {
		return PresenceInfo{}, err
	}
	if status != http.StatusOK {
		return PresenceInfo{}, newAPIError(status, body, endpoint)
	}
	c.mu.Lock()
	puuid := c.puuid
	c.mu.Unlock()
	return ParsePresences(body, puuid)
}

// GetCurrentGameMatchID は GLZ の core-game から現在の試合IDを取得します。
// 試合中でない場合は ("", nil) を返します。401 時は自動再認証して1回リトライします。
func (c *Client) GetCurrentGameMatchID(ctx context.Context) (string, error) {
	base := c.glzBaseURL()
	if base == "" {
		return "", fmt.Errorf("glz base URL is not configured")
	}
	c.mu.Lock()
	puuid := c.puuid
	c.mu.Unlock()
	endpoint := fmt.Sprintf("%s/core-game/v1/players/%s", base, url.PathEscape(puuid))
	status, body, err := c.doRemote(ctx, endpoint)
	if err != nil {
		return "", err
	}
	if status == http.StatusNotFound {
		return "", nil
	}
	if status != http.StatusOK {
		return "", newAPIError(status, body, endpoint)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return "", fmt.Errorf("parse core-game response: %w", err)
	}
	return getStringAny(m, "matchId", "MatchID", "matchID"), nil
}

// GetMatchDetails は PD の match-details の生 JSON バイト列を返します。
// 401 時は自動再認証して1回リトライし、非200は *APIError を返します。
func (c *Client) GetMatchDetails(ctx context.Context, matchID string) ([]byte, error) {
	base := c.pdBaseURL()
	if base == "" {
		return nil, fmt.Errorf("pd base URL is not configured")
	}
	endpoint := fmt.Sprintf("%s/match-details/v1/matches/%s", base, url.PathEscape(matchID))
	status, body, err := c.doRemoteLimit(ctx, endpoint, maxMatchDetailsBytes)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, newAPIError(status, body, endpoint)
	}
	return body, nil
}

// GetRecentCustomMatches はカスタム試合の履歴を取得します。
// 401 時は自動再認証して1回リトライします。
func (c *Client) GetRecentCustomMatches(ctx context.Context, limit int) ([]MatchHistoryEntry, error) {
	base := c.pdBaseURL()
	if base == "" {
		return nil, fmt.Errorf("pd base URL is not configured")
	}
	c.mu.Lock()
	puuid := c.puuid
	c.mu.Unlock()
	endpoint := fmt.Sprintf("%s/match-history/v1/history/%s?startIndex=0&endIndex=%d&queue=custom", base, url.PathEscape(puuid), limit)
	status, body, err := c.doRemote(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, newAPIError(status, body, endpoint)
	}
	return parseMatchHistory(body), nil
}

func parseMatchHistory(body []byte) []MatchHistoryEntry {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return nil
	}
	// "Matches" / "matches" 両対応。
	var raw any
	var ok bool
	if raw, ok = m["Matches"]; !ok {
		if raw, ok = m["matches"]; !ok {
			for k, v := range m {
				if strings.EqualFold(k, "matches") {
					raw, ok = v, true
					break
				}
			}
		}
	}
	if !ok {
		return nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	entries := make([]MatchHistoryEntry, 0, len(arr))
	for _, item := range arr {
		em, ok := item.(map[string]any)
		if !ok {
			continue
		}
		e := MatchHistoryEntry{
			MatchID: getStringAny(em, "MatchID", "matchId", "matchID"),
			QueueID: getStringAny(em, "QueueID", "queueID", "queueId"),
		}
		if n, ok := getNumber(em, "GameStartTimeMillis", "gameStartTimeMillis"); ok {
			e.GameStartTimeMillis = int64(n)
		}
		entries = append(entries, e)
	}
	return entries
}
