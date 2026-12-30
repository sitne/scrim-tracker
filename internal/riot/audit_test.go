package riot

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
)

func TestDefaultClientsTimeoutAndNoRedirect(t *testing.T) {
	c := NewClient(Options{})
	if c.opts.LocalHTTPClient == nil || c.opts.LocalHTTPClient.Timeout != 15*time.Second {
		t.Errorf("local timeout=%v", c.opts.LocalHTTPClient)
	}
	if c.opts.RemoteHTTPClient == nil || c.opts.RemoteHTTPClient.Timeout != 30*time.Second {
		t.Errorf("remote timeout=%v", c.opts.RemoteHTTPClient)
	}
	for _, cl := range []*http.Client{c.opts.LocalHTTPClient, c.opts.RemoteHTTPClient} {
		if cl.CheckRedirect == nil {
			t.Fatal("CheckRedirect nil")
		}
		req, _ := http.NewRequest("GET", "https://example.com/evil", nil)
		via := []*http.Request{req}
		if err := cl.CheckRedirect(req, via); err != http.ErrUseLastResponse {
			t.Errorf("CheckRedirect err=%v want ErrUseLastResponse", err)
		}
	}
	// Fallbacks also hardened
	zero := &Client{}
	if zero.remoteClient().Timeout != 30*time.Second || zero.localClient().Timeout != 15*time.Second {
		t.Error("fallback clients not hardened")
	}
}

func TestRedirectDoesNotLeakHeaders(t *testing.T) {
	var redirectHit bool
	var evilAuth, evilEnt string
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectHit = true
		evilAuth = r.Header.Get("Authorization")
		evilEnt = r.Header.Get("X-Riot-Entitlements-JWT")
		fmt.Fprint(w, `{"matchId":"evil"}`)
	}))
	defer evil.Close()
	main := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/entitlements") {
			fmt.Fprintf(w, `{"accessToken":%q,"token":"ent-secret","subject":"me-puuid"}`, makeJWT("me-puuid"))
			return
		}
		http.Redirect(w, r, evil.URL+"/steal", http.StatusFound)
	}))
	defer main.Close()
	dir := t.TempDir()
	lock := filepath.Join(dir, "lockfile")
	logf := filepath.Join(dir, "log")
	_ = os.WriteFile(lock, []byte("Riot Client:1:2:pw:https"), 0o644)
	_ = os.WriteFile(logf, []byte("https://glz-ap-1.ap.a.pvp.net\nCI server version: release-13.11-12-1-2\n"), 0o644)
	c := NewClient(Options{LockfilePath: lock, LogFilePath: logf, LocalBaseURL: main.URL, PDBaseURL: main.URL, GLZBaseURL: main.URL})
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, err := c.GetMatchDetails(context.Background(), "x")
	if err == nil {
		t.Fatal("3xx should not be treated as success")
	}
	if redirectHit {
		t.Errorf("redirect target hit! auth=%q ent=%q", evilAuth, evilEnt)
	}
}

func TestAPIErrorRedactionAndTruncation(t *testing.T) {
	puuid := "11111111-2222-3333-4444-555555555555"
	e := &APIError{StatusCode: 500, Body: strings.Repeat("B", 1000), Endpoint: "https://user:pass@pd.ap.pvp.net/core-game/v1/players/" + puuid + "?secret=queryval"}
	s := e.Error()
	if strings.Contains(s, puuid) || strings.Contains(s, "secret=queryval") || strings.Contains(s, "user:pass") {
		t.Errorf("leak in %q", s)
	}
	if strings.Contains(s, "***") == false {
		t.Errorf("expected mask in %q", s)
	}
	// body truncated to 256 runes
	if strings.Count(s, "B") > 256 {
		t.Errorf("body not truncated, B count >256")
	}
	// sanitize at construction
	e2 := newAPIError(404, []byte("nope"), "https://pd.ap.pvp.net/match-history/v1/history/"+puuid)
	if strings.Contains(e2.Endpoint, puuid) {
		t.Errorf("stored endpoint leaks: %q", e2.Endpoint)
	}
}

func TestLockfileStringMasksPassword(t *testing.T) {
	lf := Lockfile{Name: "Riot Client", PID: 1, Port: 2, Password: "super-secret-pw", Protocol: "https"}
	s := lf.String()
	if strings.Contains(s, "super-secret-pw") || !strings.Contains(s, "***") {
		t.Errorf("String()=%q", s)
	}
	if strings.Contains(fmt.Sprintf("%v", lf), "super-secret-pw") {
		t.Errorf("%%v leaks: %v", lf)
	}
}

func TestLimitReaderCapsBody(t *testing.T) {
	// Server returns >2MiB for history/core (2MiB cap) - body truncated, parse may fail but no huge alloc.
	// Directly verify doRemoteLimit caps GetMatchDetails at 16MiB and history at 2MiB via size checks.
	big := strings.Repeat("A", 3<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/entitlements") {
			fmt.Fprintf(w, `{"accessToken":%q,"token":"e","subject":"me"}`, makeJWT("me"))
			return
		}
		fmt.Fprint(w, big)
	}))
	defer srv.Close()
	dir := t.TempDir()
	lock := filepath.Join(dir, "lockfile")
	logf := filepath.Join(dir, "log")
	_ = os.WriteFile(lock, []byte("Riot Client:1:2:pw:https"), 0o644)
	_ = os.WriteFile(logf, []byte("https://glz-ap-1.ap.a.pvp.net\nCI server version: release-13.11-12-1-2\n"), 0o644)
	c := NewClient(Options{LockfilePath: lock, LogFilePath: logf, LocalBaseURL: srv.URL, PDBaseURL: srv.URL, GLZBaseURL: srv.URL})
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	body, err := c.GetMatchDetails(context.Background(), "m1")
	if err != nil {
		t.Fatal(err)
	}
	if len(body) != 3<<20 {
		t.Errorf("16MiB cap should allow 3MiB, got %d", len(body))
	}
	_, body2, err := c.doRemote(context.Background(), srv.URL+"/anything")
	if err != nil {
		t.Fatal(err)
	}
	if len(body2) != maxRemoteBytes {
		t.Errorf("2MiB cap expected %d got %d", maxRemoteBytes, len(body2))
	}
}
