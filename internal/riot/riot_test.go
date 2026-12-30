package riot

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// ---------- lockfile ----------

func TestReadLockfile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "lockfile")
	if err := os.WriteFile(p, []byte("  Riot Client:1234:54321:s3cret-pw:https\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	lf, err := ReadLockfile(p)
	if err != nil {
		t.Fatal(err)
	}
	want := Lockfile{Name: "Riot Client", PID: 1234, Port: 54321, Password: "s3cret-pw", Protocol: "https"}
	if lf != want {
		t.Fatalf("got %+v want %+v", lf, want)
	}
	if !lf.Equal(want) {
		t.Fatal("Equal should be true")
	}
	other := want
	other.Port = 9999
	if lf.Equal(other) {
		t.Fatal("Equal should detect port change")
	}
}

func TestReadLockfileErrors(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "lockfile")
	for _, content := range []string{"only:four:fields:here", "a:notanint:123:pw:https", "a:1:notaport:pw:https", ""} {
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadLockfile(p); err == nil {
			t.Errorf("expected error for %q", content)
		}
	}
	if _, err := ReadLockfile(filepath.Join(dir, "missing")); err == nil {
		t.Error("expected error for missing file")
	}
}

func TestDefaultPaths(t *testing.T) {
	lp := DefaultLockfilePath()
	if !strings.HasSuffix(lp, filepath.Join("Riot Games", "Riot Client", "Config", "lockfile")) {
		t.Errorf("unexpected lockfile path: %s", lp)
	}
	gp := DefaultLogFilePath()
	if !strings.HasSuffix(gp, filepath.Join("VALORANT", "Saved", "Logs", "ShooterGame.log")) {
		t.Errorf("unexpected log path: %s", gp)
	}
}

// ---------- logfile ----------

func TestParseLogReaderLastMatchWins(t *testing.T) {
	content := strings.Join([]string{
		"connecting to https://glz-ap-1.ap.a.pvp.net ...",
		"CI server version: release-12.01-5-1111111",
		"--- new session ---",
		"connecting to https://glz-na-1.na.a.pvp.net ...",
		"CI server version: release-13.11-12-6022148",
		"unrelated line",
	}, "\n")
	info, err := ParseLogReader(strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	if info.Region != "na" || info.Shard != "na" {
		t.Errorf("region/shard = %q/%q, want na/na", info.Region, info.Shard)
	}
	if info.ClientVersion != "release-13.11-shipping-12-6022148" {
		t.Errorf("clientVersion = %q", info.ClientVersion)
	}
}

func TestParseLogReaderShippingAlreadyPresentAndLowercase(t *testing.T) {
	content := "CI server version: release-13.11-shipping-12-6022148\nhttps://glz-AP-1.EU.a.pvp.net\n"
	info, err := ParseLogReader(strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	if info.ClientVersion != "release-13.11-shipping-12-6022148" {
		t.Errorf("clientVersion = %q", info.ClientVersion)
	}
	if info.Region != "ap" || info.Shard != "eu" {
		t.Errorf("region/shard lowercased = %q/%q, want ap/eu", info.Region, info.Shard)
	}
}

func TestParseLogReaderLongLine(t *testing.T) {
	long := strings.Repeat("x", 2*1024*1024) // 2MB single line
	content := long + "\nhttps://glz-kr-1.kr.a.pvp.net\nCI server version: release-13.11-12-6022148\n"
	info, err := ParseLogReader(strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	if info.Region != "kr" || info.ClientVersion != "release-13.11-shipping-12-6022148" {
		t.Errorf("unexpected info %+v", info)
	}
}

func TestNormalizeClientVersion(t *testing.T) {
	cases := map[string]string{
		"release-13.11-12-6022148":            "release-13.11-shipping-12-6022148",
		"release-13.11-shipping-12-6022148":   "release-13.11-shipping-12-6022148",
		"release-13.11-shipping-12-6022148-x": "release-13.11-shipping-12-6022148-x",
		"":                                    "",
	}
	for in, want := range cases {
		if got := normalizeClientVersion(in); got != want {
			t.Errorf("normalize(%q)=%q want %q", in, got, want)
		}
	}
}

func TestReadLogFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "ShooterGame.log")
	if err := os.WriteFile(p, []byte("https://glz-ap-1.ap.a.pvp.net\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := ReadLogFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if info.Region != "ap" {
		t.Errorf("region=%q", info.Region)
	}
	if _, err := ReadLogFile(filepath.Join(dir, "missing.log")); err == nil {
		t.Error("expected error for missing log")
	}
}

// ---------- presence ----------

func b64Std(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
func b64RawURL(s string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(s))
}

func presenceJSON(t *testing.T, puuid, b64 string) []byte {
	t.Helper()
	v := map[string]any{"presences": []any{map[string]any{"puuid": puuid, "private": b64}}}
	b, _ := json.Marshal(v)
	return b
}

func TestParsePresencesTopLevelINGAME(t *testing.T) {
	priv := `{"sessionLoopState":"INGAME","matchId":"match-123"}`
	info, err := ParsePresences(presenceJSON(t, "me", b64Std(priv)), "me")
	if err != nil {
		t.Fatal(err)
	}
	if info.State != StateInGame || info.MatchID != "match-123" || info.RawLoopState != "INGAME" {
		t.Errorf("unexpected %+v", info)
	}
}

func TestParsePresencesMatchPresenceData(t *testing.T) {
	priv := `{"matchPresenceData":{"sessionLoopState":"PREGAME","matchId":"m-2"}}`
	info, err := ParsePresences(presenceJSON(t, "me", b64RawURL(priv)), "me")
	if err != nil {
		t.Fatal(err)
	}
	if info.State != StatePregame || info.MatchID != "m-2" {
		t.Errorf("unexpected %+v", info)
	}
}

func TestParsePresencesPartyFallbackAndTopMatchID(t *testing.T) {
	priv := `{"partyPresenceData":{"partyOwnerSessionLoopState":"inGame","matchId":"m-3"},"matchId":"m-top"}`
	info, err := ParsePresences(presenceJSON(t, "me", b64RawURL(priv)), "me")
	if err != nil {
		t.Fatal(err)
	}
	if info.State != StateInGame || info.RawLoopState != "inGame" {
		t.Errorf("unexpected %+v", info)
	}
	// partyPresenceData.matchId が top-level matchId より優先される。
	if info.MatchID != "m-3" {
		t.Errorf("matchID=%q want m-3", info.MatchID)
	}

	priv2 := `{"partyOwnerSessionLoopState":"MENUS","matchId":"m-top-only"}`
	info2, _ := ParsePresences(presenceJSON(t, "me", b64Std(priv2)), "me")
	if info2.MatchID != "m-top-only" || info2.State != StateMenus {
		t.Errorf("unexpected %+v", info2)
	}
}

func TestParsePresencesNullEmptyAndNotFound(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
	}{
		{"null private", []byte(`{"presences":[{"puuid":"me","private":null}]}`)},
		{"empty private", []byte(`{"presences":[{"puuid":"me","private":""}]}`)},
		{"not found", []byte(`{"presences":[{"puuid":"someone-else","private":"e30="}]}`)},
		{"no presences", []byte(`{"presences":[]}`)},
	}
	for _, tc := range cases {
		info, err := ParsePresences(tc.raw, "me")
		if err != nil {
			t.Errorf("%s: unexpected error %v", tc.name, err)
		}
		if info.State != StateMenus {
			t.Errorf("%s: state=%q want MENUS", tc.name, info.State)
		}
	}
}

func TestParsePresencesUnknownStateAndPriority(t *testing.T) {
	priv := `{"sessionLoopState":"SOMEUNKNOWN","matchPresenceData":{"sessionLoopState":"INGAME"}}`
	info, _ := ParsePresences(presenceJSON(t, "me", b64Std(priv)), "me")
	// top-level sessionLoopState が最優先され、未知は MENUS に正規化される。
	if info.State != StateMenus || info.RawLoopState != "SOMEUNKNOWN" {
		t.Errorf("unexpected %+v", info)
	}
}

func TestParsePresencesInvalidJSON(t *testing.T) {
	if _, err := ParsePresences([]byte("not json"), "me"); err == nil {
		t.Error("expected error for invalid JSON")
	}
}

func TestDecodeBase64FlexVariants(t *testing.T) {
	s := `{"a":1}`
	variants := []string{
		base64.StdEncoding.EncodeToString([]byte(s)),
		base64.RawStdEncoding.EncodeToString([]byte(s)),
		base64.URLEncoding.EncodeToString([]byte(s)),
		base64.RawURLEncoding.EncodeToString([]byte(s)),
	}
	for _, v := range variants {
		b, err := decodeBase64Flex(v)
		if err != nil || string(b) != s {
			t.Errorf("variant %q -> %q err=%v", v, b, err)
		}
	}
}

// ---------- summary ----------

func TestMapDisplayName(t *testing.T) {
	cases := map[string]string{
		"/Game/Maps/Ascent/Ascent":               "Ascent",
		"/Game/Maps/Duality/Duality":             "Bind",
		"/Game/Maps/Triad/Triad":                 "Haven",
		"/Game/Maps/Bonsai/Bonsai":               "Split",
		"/Game/Maps/Port/Port":                   "Icebox",
		"/Game/Maps/Foxtrot/Foxtrot":             "Breeze",
		"/Game/Maps/Canyon/Canyon":               "Fracture",
		"/Game/Maps/Pitt/Pitt":                   "Pearl",
		"/Game/Maps/Jam/Jam":                     "Lotus",
		"/Game/Maps/Juliett/Juliett":             "Sunset",
		"/Game/Maps/Infinity/Infinity":           "Abyss",
		"/Game/Maps/Rook/Rook":                   "Corrode",
		"/Game/Maps/HURM_Alley/HURM_Alley":       "District",
		"/Game/Maps/HURM_Bowl/HURM_Bowl":         "Kasbah",
		"/Game/Maps/HURM_Yard/HURM_Yard":         "Piazza",
		"/Game/Maps/HURM_Helix/HURM_Helix":       "Drift",
		"/Game/Maps/HURM_HighTide/HURM_HighTide": "Glitch",
		"/Game/Maps/Range/Range":                 "The Range",
		"/Game/Maps/SomeNewMap/SomeNewMap":       "SomeNewMap",
		"Ascent":                                 "Ascent",
		"":                                       "",
	}
	for in, want := range cases {
		if got := MapDisplayName(in); got != want {
			t.Errorf("MapDisplayName(%q)=%q want %q", in, got, want)
		}
	}
}

const sampleMatchDetails = `{
  "matchInfo": {
    "matchId": "match-1",
    "mapId": "/Game/Maps/Ascent/Ascent",
    "queueID": null,
    "provisioningFlowID": "CustomGame",
    "gameMode": "CustomGame",
    "gameLength": 2145
  },
  "players": [
    {"puuid": "me-puuid", "teamId": "Blue"},
    {"puuid": "other", "teamId": "Red"}
  ],
  "teams": [
    {"teamId": "Red", "roundsWon": 11},
    {"teamId": "Blue", "roundsWon": 13}
  ]
}`

func TestExtractSummaryCustom(t *testing.T) {
	s, err := ExtractSummary([]byte(sampleMatchDetails))
	if err != nil {
		t.Fatal(err)
	}
	if s.MatchID != "match-1" || s.MapID != "/Game/Maps/Ascent/Ascent" || s.MapName != "Ascent" {
		t.Errorf("unexpected %+v", s)
	}
	if s.QueueID != "" {
		t.Errorf("queueID (null) = %q want empty", s.QueueID)
	}
	if !s.IsCustom {
		t.Error("expected custom")
	}
	if s.ScoreText != "13 - 11" {
		t.Errorf("score=%q want 13 - 11 (descending)", s.ScoreText)
	}
	if s.DurationSec != 2145 {
		t.Errorf("duration=%d", s.DurationSec)
	}
}

func TestExtractSummaryForPlayer(t *testing.T) {
	// Blue (me) = 13 を左、Red = 11 を右。
	s, err := ExtractSummaryForPlayer([]byte(sampleMatchDetails), "me-puuid")
	if err != nil {
		t.Fatal(err)
	}
	if s.ScoreText != "13 - 11" {
		t.Errorf("score=%q want 13 - 11", s.ScoreText)
	}
	// Red の選手なら 11 - 13 になる。
	s2, _ := ExtractSummaryForPlayer([]byte(sampleMatchDetails), "other")
	if s2.ScoreText != "11 - 13" {
		t.Errorf("score for Red player=%q want 11 - 13", s2.ScoreText)
	}
	// 不明な選手は降順フォールバック。
	s3, _ := ExtractSummaryForPlayer([]byte(sampleMatchDetails), "unknown")
	if s3.ScoreText != "13 - 11" {
		t.Errorf("fallback score=%q", s3.ScoreText)
	}
}

func TestExtractSummaryNonCustomAndExclusions(t *testing.T) {
	competitive := `{"matchInfo":{"matchId":"m","mapId":"/Game/Maps/Duality/Duality","queueID":"competitive","provisioningFlowID":"Matchmaking","gameMode":"competitive","gameLengthMillis":1800000},"players":[],"teams":[{"teamId":"Red","roundsWon":13},{"teamId":"Blue","roundsWon":7}]}`
	s, err := ExtractSummary([]byte(competitive))
	if err != nil {
		t.Fatal(err)
	}
	if s.IsCustom {
		t.Error("competitive should not be custom")
	}
	if s.MapName != "Bind" || s.DurationSec != 1800 {
		t.Errorf("unexpected %+v", s)
	}

	rangeMatch := `{"matchInfo":{"matchId":"m","mapId":"/Game/Maps/Range/Range","queueID":"","provisioningFlowID":"","gameMode":"ShootingRange"},"teams":[]}`
	s2, _ := ExtractSummary([]byte(rangeMatch))
	if s2.IsCustom {
		t.Error("shooting range should not be custom")
	}
	if s2.MapName != "The Range" {
		t.Errorf("range map name=%q", s2.MapName)
	}

	npe := `{"matchInfo":{"matchId":"m","mapId":"/Game/Maps/Ascent/Ascent","queueID":null,"gameMode":"NPE"},"teams":[]}`
	s3, _ := ExtractSummary([]byte(npe))
	if s3.IsCustom {
		t.Error("NPE should not be custom")
	}

	emptyQueueNoMode := `{"matchInfo":{"matchId":"m","mapId":"/Game/Maps/Jam/Jam","queueID":"","provisioningFlowID":"SomethingElse"},"teams":[]}`
	s4, _ := ExtractSummary([]byte(emptyQueueNoMode))
	if !s4.IsCustom {
		t.Error("empty queue without range/npe should be custom per spec")
	}
}

func TestExtractSummarySparseAndInvalid(t *testing.T) {
	s, err := ExtractSummary([]byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if s.MatchID != "" || s.ScoreText != "" {
		t.Errorf("unexpected %+v", s)
	}
	if _, err := ExtractSummary([]byte("not json")); err == nil {
		t.Error("expected error for invalid JSON")
	}
}

// ---------- client ----------

func makeJWT(sub string) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"sub":%q}`, sub)))
	sig := base64.RawURLEncoding.EncodeToString([]byte("sig"))
	return header + "." + payload + "." + sig
}

type clientTestEnv struct {
	srv            *httptest.Server
	lockfile       string
	logfile        string
	entCalls       atomic.Int32
	detailCalls    atomic.Int32
	detail401Once  bool
	coreCalls      atomic.Int32
	historyQuery   string
	lastAuthHeader string
	lastBasicUser  string
	lastBasicPass  string
}

func newClientTestEnv(t *testing.T, opts func(*clientTestEnv)) *clientTestEnv {
	t.Helper()
	env := &clientTestEnv{}
	dir := t.TempDir()
	env.lockfile = filepath.Join(dir, "lockfile")
	env.logfile = filepath.Join(dir, "ShooterGame.log")
	if err := os.WriteFile(env.lockfile, []byte("Riot Client:111:2222:testpassword:https"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env.logfile, []byte("[x] https://glz-ap-1.ap.a.pvp.net\nCI server version: release-13.11-12-6022148\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if opts != nil {
		opts(env)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/entitlements/v1/token", func(w http.ResponseWriter, r *http.Request) {
		n := env.entCalls.Add(1)
		u, p, _ := r.BasicAuth()
		env.lastBasicUser, env.lastBasicPass = u, p
		token := "ent-token-1"
		if n > 1 {
			token = "ent-token-2"
		}
		// subject は空にして JWT fallback を検証する構成は個別テストで差し替え可能。
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"accessToken":%q,"token":%q,"subject":"me-puuid"}`, makeJWT("me-puuid"), token)
	})
	mux.HandleFunc("/chat/v4/presences", func(w http.ResponseWriter, r *http.Request) {
		env.lastAuthHeader = r.Header.Get("Authorization")
		priv := b64Std(`{"sessionLoopState":"MENUS"}`)
		fmt.Fprintf(w, `{"presences":[{"puuid":"me-puuid","private":%q}]}`, priv)
	})
	mux.HandleFunc("/core-game/v1/players/", func(w http.ResponseWriter, r *http.Request) {
		env.coreCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"matchId":"core-match-9"}`)
	})
	mux.HandleFunc("/match-details/v1/matches/", func(w http.ResponseWriter, r *http.Request) {
		n := env.detailCalls.Add(1)
		if env.detail401Once && n == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"message":"expired"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, sampleMatchDetails)
	})
	mux.HandleFunc("/match-history/v1/history/", func(w http.ResponseWriter, r *http.Request) {
		env.historyQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"Matches":[{"MatchID":"h1","GameStartTimeMillis":1700000000000,"QueueID":"custom"},{"MatchID":"h2","GameStartTimeMillis":1700000100000,"QueueID":"custom"}]}`)
	})
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"riotClientVersion":"release-99.01-shipping-1-2"}}`)
	})
	env.srv = httptest.NewServer(mux)
	t.Cleanup(env.srv.Close)
	return env
}

func (e *clientTestEnv) client() *Client {
	return NewClient(Options{
		LockfilePath:  e.lockfile,
		LogFilePath:   e.logfile,
		LocalBaseURL:  e.srv.URL,
		PDBaseURL:     e.srv.URL,
		GLZBaseURL:    e.srv.URL,
		VersionAPIURL: e.srv.URL + "/version",
	})
}

func TestClientConnectAndIdentity(t *testing.T) {
	env := newClientTestEnv(t, nil)
	c := env.client()
	if c.IsConnected() {
		t.Fatal("should not be connected before Connect")
	}
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !c.IsConnected() {
		t.Fatal("should be connected")
	}
	id := c.Identity()
	if id.PUUID != "me-puuid" || id.Region != "ap" || id.Shard != "ap" {
		t.Errorf("identity=%+v", id)
	}
	if id.ClientVersion != "release-13.11-shipping-12-6022148" {
		t.Errorf("clientVersion=%q", id.ClientVersion)
	}
	if env.lastBasicUser != "riot" || env.lastBasicPass != "testpassword" {
		t.Errorf("basic auth = %q/%q", env.lastBasicUser, env.lastBasicPass)
	}
	c.Disconnect()
	if c.IsConnected() {
		t.Error("should be disconnected after Disconnect")
	}
}

func TestClientConnectJWTSubjectFallback(t *testing.T) {
	dir := t.TempDir()
	lock := filepath.Join(dir, "lockfile")
	logf := filepath.Join(dir, "ShooterGame.log")
	_ = os.WriteFile(lock, []byte("Riot Client:1:2:pw:https"), 0o644)
	_ = os.WriteFile(logf, []byte("https://glz-eu-1.eu.a.pvp.net\nCI server version: release-13.11-shipping-12-9\n"), 0o644)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"accessToken":%q,"token":"ent","subject":""}`, makeJWT("jwt-puuid-42"))
	}))
	defer srv.Close()
	c := NewClient(Options{LockfilePath: lock, LogFilePath: logf, LocalBaseURL: srv.URL, PDBaseURL: srv.URL, GLZBaseURL: srv.URL, VersionAPIURL: srv.URL + "/version"})
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if id := c.Identity(); id.PUUID != "jwt-puuid-42" {
		t.Errorf("puuid=%q want jwt-puuid-42", id.PUUID)
	}
}

func TestClientVersionAPIFallback(t *testing.T) {
	env := newClientTestEnv(t, nil)
	// ログに CI version が無いファイルを上書き。
	if err := os.WriteFile(env.logfile, []byte("https://glz-ap-1.ap.a.pvp.net\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := env.client()
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if v := c.Identity().ClientVersion; v != "release-99.01-shipping-1-2" {
		t.Errorf("clientVersion fallback=%q", v)
	}
}

func TestClientGetPresence(t *testing.T) {
	env := newClientTestEnv(t, nil)
	c := env.client()
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	info, err := c.GetPresence(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.State != StateMenus {
		t.Errorf("state=%q", info.State)
	}
	if !strings.HasPrefix(env.lastAuthHeader, "Bearer ") {
		t.Errorf("authorization header=%q", env.lastAuthHeader)
	}
}

func TestClientGetCurrentGameMatchID(t *testing.T) {
	env := newClientTestEnv(t, nil)
	c := env.client()
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	id, err := c.GetCurrentGameMatchID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if id != "core-match-9" {
		t.Errorf("matchID=%q", id)
	}
}

func TestClientGetMatchDetailsAnd401Retry(t *testing.T) {
	env := newClientTestEnv(t, func(e *clientTestEnv) { e.detail401Once = true })
	c := env.client()
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	entBefore := env.entCalls.Load()
	body, err := c.GetMatchDetails(context.Background(), "match-1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "match-1") {
		t.Errorf("unexpected body %s", body)
	}
	if env.detailCalls.Load() != 2 {
		t.Errorf("detailCalls=%d want 2 (401 retry)", env.detailCalls.Load())
	}
	if env.entCalls.Load() <= entBefore {
		t.Error("expected entitlements refresh on 401")
	}
}

func TestClientGetMatchDetailsAPIError(t *testing.T) {
	dir := t.TempDir()
	lock := filepath.Join(dir, "lockfile")
	logf := filepath.Join(dir, "log")
	_ = os.WriteFile(lock, []byte("Riot Client:1:2:pw:https"), 0o644)
	_ = os.WriteFile(logf, []byte("https://glz-ap-1.ap.a.pvp.net\nCI server version: release-13.11-12-1-2\n"), 0o644)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/entitlements") {
			fmt.Fprintf(w, `{"accessToken":%q,"token":"e","subject":"me"}`, makeJWT("me"))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, "boom")
	}))
	defer srv.Close()
	c := NewClient(Options{LockfilePath: lock, LogFilePath: logf, LocalBaseURL: srv.URL, PDBaseURL: srv.URL, GLZBaseURL: srv.URL})
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, err := c.GetMatchDetails(context.Background(), "x")
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError, got %T (%v)", err, err)
	}
	if !apiErr.IsStatus(500) || apiErr.IsStatus(200) {
		t.Errorf("IsStatus wrong: %+v", apiErr)
	}
	if apiErr.Endpoint == "" || !strings.Contains(apiErr.Error(), "500") {
		t.Errorf("APIError fields wrong: %+v %q", apiErr, apiErr.Error())
	}
}

func TestClientGetRecentCustomMatches(t *testing.T) {
	env := newClientTestEnv(t, nil)
	c := env.client()
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	entries, err := c.GetRecentCustomMatches(context.Background(), 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].MatchID != "h1" || entries[0].GameStartTimeMillis != 1700000000000 || entries[1].QueueID != "custom" {
		t.Errorf("entries=%+v", entries)
	}
	if env.historyQuery != "startIndex=0&endIndex=5&queue=custom" {
		t.Errorf("query=%q", env.historyQuery)
	}
}

func TestClientLockfileChangedAndRefresh(t *testing.T) {
	env := newClientTestEnv(t, nil)
	c := env.client()
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	changed, err := c.LockfileChanged()
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Error("lockfile should not be changed yet")
	}
	if err := os.WriteFile(env.lockfile, []byte("Riot Client:111:3333:newpw:https"), 0o644); err != nil {
		t.Fatal(err)
	}
	changed, _ = c.LockfileChanged()
	if !changed {
		t.Error("lockfile change (port/password) should be detected")
	}
	before := env.entCalls.Load()
	if err := c.RefreshEntitlements(context.Background()); err != nil {
		t.Fatal(err)
	}
	if env.entCalls.Load() != before+1 {
		t.Error("RefreshEntitlements should call entitlements endpoint")
	}
	if env.lastBasicPass != "newpw" {
		t.Errorf("refresh should use new password, got %q", env.lastBasicPass)
	}
}

func TestClientConnectMissingLockfile(t *testing.T) {
	c := NewClient(Options{LockfilePath: filepath.Join(t.TempDir(), "nope"), LogFilePath: filepath.Join(t.TempDir(), "nope.log")})
	if err := c.Connect(context.Background()); err == nil {
		t.Error("expected error for missing lockfile")
	}
}
