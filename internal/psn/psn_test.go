package psn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devXpro/homie-ps5/ps5"
)

var fakeNow = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

const (
	fakeNpsso   = "NPSSOFAKEFAKEFAKEFAKEFAKEFAKEFAKEFAKEFAKEFAKEFAKEFAKEFAKEFAKE0000"
	fakeAccess  = "access-token-alice-1"
	fakeRefresh = "refresh-token-alice-1"
)

// fakePSN is a recorded-shape fake of the three PSN hosts, all behind one server.
type fakePSN struct {
	*httptest.Server

	mu        sync.Mutex
	requests  []string // "METHOD path"
	forms     []url.Values
	authQuery url.Values

	// behavior
	authorize  func(w http.ResponseWriter, r *http.Request)
	token      func(w http.ResponseWriter, r *http.Request)
	account    func(w http.ResponseWriter, r *http.Request)
	titles     func(w http.ResponseWriter, r *http.Request)
	cookie     string
	basicUser  string
	basicPass  string
	tokenAgent string
}

func newFake(t *testing.T) *fakePSN {
	t.Helper()
	f := &fakePSN{}
	f.authorize = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "com.scee.psxandroid.scecompcall://redirect/?code=v3.FAKECODE&cid=0a1b")
		w.WriteHeader(http.StatusFound)
	}
	f.token = func(w http.ResponseWriter, r *http.Request) {
		access, refresh := fakeAccess, fakeRefresh
		if r.Form.Get("grant_type") == "refresh_token" {
			access, refresh = "access-token-alice-2", "refresh-token-alice-2"
		}
		writeJSON(w, http.StatusOK, map[string]any{ //nolint:gosec // fake token response
			"access_token": access, "expires_in": 3599, "id_token": "id.jwt.fake",
			"refresh_token": refresh, "refresh_token_expires_in": 5183999,
			"scope": scope, "token_type": "bearer",
		})
	}
	f.account = func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"accountId": "4294967297", "country": "PL", "language": "en-US"})
	}
	f.titles = func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"titles": []any{}, "totalItemCount": 0})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /auth/authorize", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.authQuery = r.URL.Query()
		f.cookie = r.Header.Get("Cookie")
		f.mu.Unlock()
		f.record(r)
		f.authorize(w, r)
	})
	mux.HandleFunc("POST /auth/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		f.forms = append(f.forms, r.PostForm)
		f.basicUser, f.basicPass, _ = r.BasicAuth()
		f.tokenAgent = r.Header.Get("User-Agent")
		f.mu.Unlock()
		f.record(r)
		f.token(w, r)
	})
	mux.HandleFunc("GET /dms/v1/devices/accounts/me", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		f.account(w, r)
	})
	mux.HandleFunc("GET /games/users/{id}/titles", func(w http.ResponseWriter, r *http.Request) {
		f.record(r)
		f.titles(w, r)
	})
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func (f *fakePSN) record(r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path+"|"+r.Header.Get("Authorization"))
}

func (f *fakePSN) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}

func (f *fakePSN) client() *Client {
	return New(Config{
		AuthURL: f.URL + "/auth", AccountURL: f.URL + "/dms", GamesURL: f.URL + "/games",
		Now: func() time.Time { return fakeNow },
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func userError(t *testing.T, err error) *ps5.UserError {
	t.Helper()
	var ue *ps5.UserError
	if !errors.As(err, &ue) {
		t.Fatalf("want *ps5.UserError, got %T: %v", err, err)
	}
	if ue.Msg == "" {
		t.Fatal("empty UserError message")
	}
	return ue
}

func noSecrets(t *testing.T, err error) {
	t.Helper()
	for _, s := range []string{fakeNpsso, fakeAccess, fakeRefresh, "access-token-alice-2", "refresh-token-alice-2", "FAKECODE"} {
		if strings.Contains(err.Error(), s) {
			t.Fatalf("error leaks a secret %q: %v", s, err)
		}
	}
}

func TestAccountIDFromNumeric(t *testing.T) {
	// Vectors computed independently: int.to_bytes(8, "little") as in chiaki-ng scripts/psn-account-id.py.
	tests := map[string]string{
		"4294967297":          "AQAAAAEAAAA=", // 0x0000000100000001
		"1234567890123456789": "FYHpffQQIhE=", // 0x112210F47DE98115
		"1":                   "AQAAAAAAAAA=",
	}
	for in, want := range tests {
		got, err := AccountIDFromNumeric(in)
		if err != nil || got != want {
			t.Errorf("AccountIDFromNumeric(%s) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "abc", "-1", "18446744073709551616"} {
		if _, err := AccountIDFromNumeric(bad); err == nil {
			t.Errorf("AccountIDFromNumeric(%q): want error", bad)
		}
	}
}

func TestLink(t *testing.T) {
	f := newFake(t)
	l, err := f.client().Link(context.Background(), fakeNpsso)
	if err != nil {
		t.Fatal(err)
	}
	if l.AccountID != "AQAAAAEAAAA=" || l.NumericID != "4294967297" {
		t.Errorf("account ids = %q / %q", l.AccountID, l.NumericID)
	}
	if l.Tokens.Access != fakeAccess || l.Tokens.Refresh != fakeRefresh {
		t.Error("tokens not stored")
	}
	if want := fakeNow.Add(3599 * time.Second); !l.Tokens.AccessExpires.Equal(want) {
		t.Errorf("access expiry = %v, want %v", l.Tokens.AccessExpires, want)
	}
	if want := fakeNow.Add(5183999 * time.Second); !l.Tokens.RefreshExpires.Equal(want) {
		t.Errorf("refresh expiry = %v, want %v", l.Tokens.RefreshExpires, want)
	}
	if f.cookie != "npsso="+fakeNpsso {
		t.Error("authorize did not send the npsso cookie")
	}
	for k, want := range map[string]string{
		"client_id": clientID, "redirect_uri": redirectURI, "response_type": "code",
		"scope": scope, "access_type": "offline",
	} {
		if got := f.authQuery.Get(k); got != want {
			t.Errorf("authorize %s = %q, want %q", k, got, want)
		}
	}
	form := f.forms[0]
	for k, want := range map[string]string{
		"grant_type": "authorization_code", "code": "v3.FAKECODE", "redirect_uri": redirectURI, "token_format": "jwt", "scope": scope,
	} {
		if got := form.Get(k); got != want {
			t.Errorf("token form %s = %q, want %q", k, got, want)
		}
	}
	if f.basicUser != clientID || f.basicPass != clientSecret {
		t.Error("token request lacks the client basic auth")
	}
	if f.tokenAgent != tokenUA {
		t.Errorf("token user agent = %q", f.tokenAgent)
	}
	if f.count("GET /dms/v1/devices/accounts/me|Bearer "+fakeAccess) != 1 {
		t.Errorf("account request not made with the bearer token: %v", f.requests)
	}
	// The Link round-trips through JSON, which is how the store keeps it.
	raw, err := json.Marshal(l)
	if err != nil {
		t.Fatal(err)
	}
	var back Link
	if err := json.Unmarshal(raw, &back); err != nil || back != l {
		t.Errorf("link JSON round trip: %+v, %v", back, err)
	}
	if strings.Contains(string(raw), fakeNpsso) {
		t.Error("link JSON contains the npsso")
	}
}

func TestLinkNpssoForms(t *testing.T) {
	for name, in := range map[string]string{
		"bare":   fakeNpsso,
		"spaces": "  " + fakeNpsso + "\n",
		"prefix": "npsso=" + fakeNpsso,
		"json":   `{"npsso":"` + fakeNpsso + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			if _, err := f.client().Link(context.Background(), in); err != nil {
				t.Fatal(err)
			}
			if f.cookie != "npsso="+fakeNpsso {
				t.Errorf("cookie = %q", f.cookie)
			}
		})
	}
	for name, in := range map[string]string{"empty": "", "blank": "   ", "two words": "abc def", "semicolon": "a;b", "empty json": `{"npsso":""}`} {
		t.Run("bad "+name, func(t *testing.T) {
			f := newFake(t)
			_, err := f.client().Link(context.Background(), in)
			_ = userError(t, err)
			if len(f.requests) != 0 {
				t.Error("a malformed npsso must not reach the network")
			}
		})
	}
}

func TestLinkExpiredNpsso(t *testing.T) {
	cases := map[string]func(http.ResponseWriter, *http.Request){
		"error redirect": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "com.scee.psxandroid.scecompcall://redirect/?error=login_required&error_code=4165&error_description=Not+logged+in")
			w.WriteHeader(http.StatusFound)
		},
		"login page": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html>sign in</html>"))
		},
		"web redirect": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "https://my.account.sony.com/sonyacct/signin/")
			w.WriteHeader(http.StatusFound)
		},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			f.authorize = h
			_, err := f.client().Link(context.Background(), fakeNpsso)
			ue := userError(t, err)
			noSecrets(t, err)
			if !strings.Contains(ue.Msg, "npsso") || !strings.Contains(ue.Msg, "ssocookie") {
				t.Errorf("message does not say what to do: %q", ue.Msg)
			}
			if f.count("POST") != 0 {
				t.Error("must stop before the token request")
			}
		})
	}
}

func TestLinkTokenRejected(t *testing.T) {
	f := newFake(t)
	f.token = func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": "code FAKECODE used"})
	}
	_, err := f.client().Link(context.Background(), fakeNpsso)
	_ = userError(t, err)
	noSecrets(t, err)
}

func TestLinkServerErrorsAreNotUserErrors(t *testing.T) {
	f := newFake(t)
	f.token = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }
	_, err := f.client().Link(context.Background(), fakeNpsso)
	var ue *ps5.UserError
	if err == nil || errors.As(err, &ue) {
		t.Fatalf("want a plain error, got %v", err)
	}
	noSecrets(t, err)
}

func TestLinkBadAccountBody(t *testing.T) {
	f := newFake(t)
	f.account = func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"accountId": "not-a-number"})
	}
	if _, err := f.client().Link(context.Background(), fakeNpsso); err == nil {
		t.Fatal("want error")
	}
	f.account = func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusUnauthorized, map[string]any{}) }
	_, err := f.client().Link(context.Background(), fakeNpsso)
	_ = userError(t, err)
}

func TestLinkContextCancel(t *testing.T) {
	f := newFake(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := f.client().Link(ctx, fakeNpsso)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	noSecrets(t, err)
}

func validLink() Link {
	return Link{
		AccountID: "AQAAAAEAAAA=", NumericID: "4294967297",
		Tokens: Tokens{
			Access: fakeAccess, AccessExpires: fakeNow.Add(30 * time.Minute),
			Refresh: fakeRefresh, RefreshExpires: fakeNow.Add(24 * time.Hour),
		},
	}
}

func TestRefreshNotNeeded(t *testing.T) {
	f := newFake(t)
	l, err := f.client().Refresh(context.Background(), validLink())
	if err != nil || l != validLink() {
		t.Fatalf("link changed: %+v, %v", l, err)
	}
	if len(f.requests) != 0 {
		t.Error("an unexpired token must not hit the network")
	}
}

func TestRefreshExpired(t *testing.T) {
	for name, exp := range map[string]time.Duration{"expired": -time.Hour, "inside skew": 30 * time.Second} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			in := validLink()
			in.Tokens.AccessExpires = fakeNow.Add(exp)
			l, err := f.client().Refresh(context.Background(), in)
			if err != nil {
				t.Fatal(err)
			}
			if l.Tokens.Access != "access-token-alice-2" || l.Tokens.Refresh != "refresh-token-alice-2" {
				t.Error("tokens not replaced")
			}
			if l.AccountID != in.AccountID || l.NumericID != in.NumericID {
				t.Error("account ids must survive a refresh")
			}
			form := f.forms[0]
			if form.Get("grant_type") != "refresh_token" || form.Get("refresh_token") != fakeRefresh || form.Get("token_format") != "jwt" || form.Get("scope") != scope {
				t.Errorf("refresh form = %v", form)
			}
			if form.Has("code") {
				t.Error("refresh must not send a code")
			}
		})
	}
}

func TestRefreshKeepsOldRefreshTokenWhenOmitted(t *testing.T) {
	f := newFake(t)
	f.token = func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"access_token": "access-token-alice-2", "expires_in": 3599})
	}
	in := validLink()
	in.Tokens.AccessExpires = fakeNow.Add(-time.Hour)
	l, err := f.client().Refresh(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if l.Tokens.Refresh != fakeRefresh || !l.Tokens.RefreshExpires.Equal(in.Tokens.RefreshExpires) {
		t.Errorf("refresh token lost: %+v", l.Tokens)
	}
}

func TestRefreshDead(t *testing.T) {
	f := newFake(t)
	expiredRefresh := validLink()
	expiredRefresh.Tokens.AccessExpires = fakeNow.Add(-time.Hour)
	expiredRefresh.Tokens.RefreshExpires = fakeNow.Add(-time.Minute)
	_, err := f.client().Refresh(context.Background(), expiredRefresh)
	ue := userError(t, err)
	if !strings.Contains(ue.Msg, "ssocookie") {
		t.Errorf("message = %q", ue.Msg)
	}
	if len(f.requests) != 0 {
		t.Error("a known-expired refresh token must not hit the network")
	}

	_, err = f.client().Refresh(context.Background(), Link{})
	_ = userError(t, err)

	// Revoked: Sony rejects a refresh token we think is fine.
	f.token = func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
	}
	revoked := validLink()
	revoked.Tokens.AccessExpires = fakeNow.Add(-time.Hour)
	_, err = f.client().Refresh(context.Background(), revoked)
	_ = userError(t, err)
	noSecrets(t, err)
}

func page(offset, n int, next int, total int) map[string]any {
	titles := make([]any, 0, n)
	for i := range n {
		cat := "ps5_native_game"
		if i%2 == 1 {
			cat = "ps4_game"
		}
		titles = append(titles, map[string]any{
			"titleId": fmt.Sprintf("PPSA%05d_00", offset+i), "name": fmt.Sprintf("Game %d", offset+i),
			"localizedName": "x", "imageUrl": "https://img.example/x.png", "category": cat, "service": "none_purchased",
			"playCount": 3, "firstPlayedDateTime": "2025-01-01T10:00:00Z",
			"lastPlayedDateTime": "2026-11-30T18:30:00.12Z", "playDuration": "PT1H2M3S",
		})
	}
	m := map[string]any{"titles": titles, "totalItemCount": total}
	if next > 0 {
		m["nextOffset"] = next
	}
	return m
}

func TestGamesPaging(t *testing.T) {
	f := newFake(t)
	var offsets []string
	f.titles = func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("categories") != "ps4_game,ps5_native_game" || q.Get("limit") != "100" || r.PathValue("id") != "4294967297" {
			t.Errorf("unexpected request %s", r.URL)
		}
		offsets = append(offsets, q.Get("offset"))
		switch q.Get("offset") {
		case "0":
			writeJSON(w, http.StatusOK, page(0, 3, 3, 5))
		case "3":
			writeJSON(w, http.StatusOK, page(3, 2, 0, 5)) // last page: no nextOffset
		default:
			t.Errorf("unexpected offset %q", q.Get("offset"))
		}
	}
	games, l, err := f.client().Games(context.Background(), validLink())
	if err != nil {
		t.Fatal(err)
	}
	if len(games) != 5 || strings.Join(offsets, ",") != "0,3" {
		t.Fatalf("games = %d, offsets = %v", len(games), offsets)
	}
	if l != validLink() {
		t.Error("link must be unchanged when no refresh was needed")
	}
	g := games[0]
	if g.TitleID != "PPSA00000_00" || g.Name != "Game 0" || g.Platform != "PS5" || games[1].Platform != "PS4" {
		t.Errorf("game = %+v / %+v", g, games[1])
	}
	if want := time.Date(2026, 11, 30, 18, 30, 0, 120_000_000, time.UTC); !g.LastPlayed.Equal(want) {
		t.Errorf("last played = %v", g.LastPlayed)
	}
	if f.count("GET /games/users/4294967297/titles|Bearer "+fakeAccess) != 2 {
		t.Errorf("requests = %v", f.requests)
	}
}

func TestGamesSkipsBrokenAndUnknown(t *testing.T) {
	f := newFake(t)
	f.titles = func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"titles": []any{
			map[string]any{"titleId": "PPSA00001_00", "name": "Alice's Game", "category": "unknown", "lastPlayedDateTime": "garbage"},
			map[string]any{"titleId": "", "name": "No id"},
			map[string]any{"titleId": "PPSA00002_00", "name": ""},
		}, "totalItemCount": 3})
	}
	games, _, err := f.client().Games(context.Background(), validLink())
	if err != nil {
		t.Fatal(err)
	}
	if len(games) != 1 || games[0].Platform != "" || !games[0].LastPlayed.IsZero() {
		t.Errorf("games = %+v", games)
	}
}

func TestGamesPagingStopsOnStuckOffset(t *testing.T) {
	f := newFake(t)
	calls := 0
	f.titles = func(w http.ResponseWriter, _ *http.Request) {
		calls++
		writeJSON(w, http.StatusOK, page(0, 2, 0, 99)) // no progress: nextOffset absent
		if calls > 3 {
			t.Error("runaway paging")
		}
	}
	if _, _, err := f.client().Games(context.Background(), validLink()); err != nil {
		t.Fatal(err)
	}
	f2 := newFake(t)
	calls = 0
	f2.titles = func(w http.ResponseWriter, _ *http.Request) {
		calls++
		writeJSON(w, http.StatusOK, page(0, 2, 1, 99)) // nextOffset always 1 -> second call offset 1 -> next 1 <= offset: stop
	}
	if _, _, err := f2.client().Games(context.Background(), validLink()); err != nil || calls != 2 {
		t.Fatalf("calls = %d, err = %v", calls, err)
	}
}

func TestGamesRefreshesExpiredAccessFirst(t *testing.T) {
	f := newFake(t)
	f.titles = func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, page(0, 1, 0, 1)) }
	in := validLink()
	in.Tokens.AccessExpires = fakeNow.Add(-time.Minute)
	games, l, err := f.client().Games(context.Background(), in)
	if err != nil || len(games) != 1 {
		t.Fatalf("%v %v", games, err)
	}
	if l.Tokens.Access != "access-token-alice-2" {
		t.Error("returned link is not the refreshed one")
	}
	if f.count("GET /games/users/4294967297/titles|Bearer access-token-alice-2") != 1 {
		t.Errorf("requests = %v", f.requests)
	}
}

func TestGamesRetriesOnceOn401(t *testing.T) {
	f := newFake(t)
	f.titles = func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer "+fakeAccess {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]any{"message": "Invalid token", "referenceId": "r-1"}})
			return
		}
		writeJSON(w, http.StatusOK, page(0, 1, 0, 1))
	}
	games, l, err := f.client().Games(context.Background(), validLink())
	if err != nil || len(games) != 1 {
		t.Fatalf("%v %v", games, err)
	}
	if l.Tokens.Access != "access-token-alice-2" || len(f.forms) != 1 {
		t.Error("expected exactly one refresh")
	}
}

func TestGamesUnauthorizedAfterRefresh(t *testing.T) {
	f := newFake(t)
	f.titles = func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusUnauthorized, map[string]any{}) }
	_, _, err := f.client().Games(context.Background(), validLink())
	_ = userError(t, err)
	if len(f.forms) != 1 {
		t.Errorf("refreshed %d times, want 1", len(f.forms))
	}
}

func TestGamesRevokedRefresh(t *testing.T) {
	f := newFake(t)
	f.titles = func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusUnauthorized, map[string]any{}) }
	f.token = func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
	}
	_, l, err := f.client().Games(context.Background(), validLink())
	_ = userError(t, err)
	noSecrets(t, err)
	if l != validLink() {
		t.Error("on failure the previous link must come back unchanged")
	}
}

func TestGamesStatusMapping(t *testing.T) {
	tests := []struct {
		status int
		user   bool
	}{
		{http.StatusForbidden, true},
		{http.StatusTooManyRequests, true},
		{http.StatusNotFound, false},
		{http.StatusInternalServerError, false},
	}
	for _, tc := range tests {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			f := newFake(t)
			f.titles = func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, tc.status, map[string]any{"error": map[string]any{"message": "boom"}})
			}
			_, _, err := f.client().Games(context.Background(), validLink())
			var ue *ps5.UserError
			if err == nil || errors.As(err, &ue) != tc.user {
				t.Fatalf("err = %v, user = %v", err, tc.user)
			}
			noSecrets(t, err)
		})
	}
}

func TestGamesUsesMeWithoutNumericID(t *testing.T) {
	f := newFake(t)
	f.titles = func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != "me" {
			t.Errorf("id = %q", r.PathValue("id"))
		}
		writeJSON(w, http.StatusOK, page(0, 1, 0, 1))
	}
	in := validLink()
	in.NumericID = ""
	if _, _, err := f.client().Games(context.Background(), in); err != nil {
		t.Fatal(err)
	}
}

func TestTokensNeverPrint(t *testing.T) {
	l := validLink()
	var sb strings.Builder
	h := slog.NewTextHandler(&sb, nil)
	slog.New(h).Info("link", "tokens", l.Tokens, "link", l)
	out := sb.String() + fmt.Sprintf("%v %+v %#v %s", l.Tokens, l.Tokens, l.Tokens, l.Tokens)
	for _, s := range []string{fakeAccess, fakeRefresh} {
		if strings.Contains(out, s) {
			t.Errorf("secret %q printed: %s", s, out)
		}
	}
}

func TestDefaultsAndTrailingSlash(t *testing.T) {
	c := New(Config{AuthURL: "http://x/auth/"})
	if c.authURL != "http://x/auth" || c.accountURL != DefaultAccountURL || c.gamesURL != DefaultGamesURL {
		t.Errorf("%+v", c)
	}
}
