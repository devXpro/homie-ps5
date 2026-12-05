// Package psn resolves a PlayStation Network account from an npsso token and lists the games of the account.
//
// The flow follows the community PSN clients, none of which Sony documents:
//
//   - psn-api (JS, achievements-app): src/authenticate/exchangeNpssoForAccessCode.ts,
//     exchangeAccessCodeForAuthTokens.ts, exchangeRefreshTokenForAuthTokens.ts, src/user/getUserPlayedGames.ts
//     https://github.com/achievements-app/psn-api
//   - PSNAWP (Python): src/psnawp_api/core/authenticator.py, models/client.py (account_id), models/title_stats.py,
//     utils/endpoints.py https://github.com/isFakeAccount/psnawp
//   - the account ID byte order (8 bytes, little endian, base64) is the one chiaki-ng
//     (scripts/psn-account-id.py, gui/src/psnaccountid.cpp) and pyremoteplay (oauth.py) feed to Remote Play
//     registration.
//
// The npsso token is used once, to get an authorization code. It is never stored: the persisted state is a [Link]
// that holds the OAuth tokens. Tokens, the npsso and response bodies never appear in errors or logs.
package psn

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	neturl "net/url"
	"strconv"
	"strings"
	"time"

	"github.com/devXpro/homie-ps5/ps5"
)

// Default endpoints. See docs/progress/P6.md for where each one comes from.
const (
	DefaultAuthURL    = "https://ca.account.sony.com/api/authz/v3/oauth"
	DefaultAccountURL = "https://dms.api.playstation.com/api"
	DefaultGamesURL   = "https://m.np.playstation.com/api/gamelist/v2"
)

// The PlayStation app (Android) OAuth client, public in psn-api and PSNAWP.
const (
	clientID     = "09515159-7237-4370-9b40-3806e67c0891"
	clientSecret = "ucPjka5tntB2KqsP" //nolint:gosec // public client secret of the PlayStation Android app, shipped in psn-api and PSNAWP.
	redirectURI  = "com.scee.psxandroid.scecompcall://redirect"
	scope        = "psn:mobile.v2.core psn:clientapp"
	tokenUA      = "com.sony.snei.np.android.sso.share.oauth.versa.USER_AGENT" //nolint:gosec // a User-Agent string, not a credential.
)

const (
	maxBody        = 8 << 20
	accessSkew     = time.Minute // refresh this long before the access token expires
	pageSize       = 100
	maxPages       = 50
	npssoSetupHint = "Open https://ca.account.sony.com/api/v1/ssocookie in a browser where you are signed in to PlayStation, " +
		"copy the npsso value and link the account again."
)

// Tokens are the OAuth tokens of a linked account. Serialize them to store them; they are secrets.
type Tokens struct {
	Access         string    `json:"access"`
	AccessExpires  time.Time `json:"access_expires"`
	Refresh        string    `json:"refresh"`
	RefreshExpires time.Time `json:"refresh_expires"`
}

// String hides the secrets.
func (Tokens) String() string { return "psn.Tokens{redacted}" }

// GoString hides the secrets.
func (Tokens) GoString() string { return "psn.Tokens{redacted}" }

// LogValue hides the secrets from slog.
func (Tokens) LogValue() slog.Value { return slog.StringValue("redacted") }

// Link is what the tools layer stores after linking: the Remote Play account ID and the tokens to read the game list.
// It carries no npsso. A Link is a value: Games and Refresh return an updated copy that must be stored again.
type Link struct {
	// AccountID is the Remote Play account ID: base64 of the 8-byte little-endian numeric PSN account ID.
	// This is the string ps5.Credentials.AccountID and the register tool expect.
	AccountID string `json:"account_id"`
	// NumericID is the decimal PSN account ID, used in the game list URL.
	NumericID string `json:"numeric_id"`
	// Tokens are the OAuth tokens.
	Tokens Tokens `json:"tokens"`
}

// LogValue keeps a Link out of logs entirely.
func (Link) LogValue() slog.Value { return slog.StringValue("redacted") }

// Game is one title of the account's library.
type Game struct {
	TitleID    string    // for example "PPSA01234_00"
	Name       string    // display name
	Platform   string    // "PS5", "PS4" or "PC"; empty when unknown
	LastPlayed time.Time // zero when never played or unknown
}

// Config sets the base URLs, so tests can point the client at fakes. Zero fields take the defaults.
type Config struct {
	AuthURL    string // base of /authorize and /token
	AccountURL string // base of /v1/devices/accounts/me
	GamesURL   string // base of /users/{id}/titles
	HTTPClient *http.Client
	Now        func() time.Time
}

// Client talks to PSN. It holds no state and is safe for concurrent use.
type Client struct {
	authURL, accountURL, gamesURL string
	http                          *http.Client // follows redirects
	noRedirect                    *http.Client // returns 3xx as is
	now                           func() time.Time
}

// New returns a Client.
func New(cfg Config) *Client {
	c := &Client{
		authURL:    strings.TrimRight(orDefault(cfg.AuthURL, DefaultAuthURL), "/"),
		accountURL: strings.TrimRight(orDefault(cfg.AccountURL, DefaultAccountURL), "/"),
		gamesURL:   strings.TrimRight(orDefault(cfg.GamesURL, DefaultGamesURL), "/"),
		now:        cfg.Now,
	}
	base := cfg.HTTPClient
	if base == nil {
		base = &http.Client{Timeout: 30 * time.Second}
	}
	c.http = base
	nr := *base
	nr.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.noRedirect = &nr
	if c.now == nil {
		c.now = time.Now
	}
	return c
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

// AccountIDFromNumeric converts the decimal PSN account ID to the Remote Play form: base64 of the 8-byte
// little-endian integer (chiaki-ng scripts/psn-account-id.py: user_id.to_bytes(8, "little")).
func AccountIDFromNumeric(numeric string) (string, error) {
	n, err := strconv.ParseUint(strings.TrimSpace(numeric), 10, 64)
	if err != nil {
		return "", fmt.Errorf("psn: account id is not a number")
	}
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], n)
	return base64.StdEncoding.EncodeToString(b[:]), nil
}

// Link turns an npsso token into a Link: authorization code, OAuth tokens, then the account ID.
func (c *Client) Link(ctx context.Context, npsso string) (Link, error) {
	token, err := cleanNpsso(npsso)
	if err != nil {
		return Link{}, err
	}
	code, err := c.authorizeCode(ctx, token)
	if err != nil {
		return Link{}, err
	}
	tokens, err := c.tokenRequest(ctx, "authorization_code", code)
	if err != nil {
		return Link{}, err
	}
	numeric, err := c.accountNumericID(ctx, tokens.Access)
	if err != nil {
		return Link{}, err
	}
	id, err := AccountIDFromNumeric(numeric)
	if err != nil {
		return Link{}, err
	}
	return Link{AccountID: id, NumericID: numeric, Tokens: tokens}, nil
}

// Refresh returns the link with fresh tokens when the access token is expired or about to be; otherwise it returns
// the link unchanged. It fails with a *ps5.UserError when the refresh token is gone.
func (c *Client) Refresh(ctx context.Context, l Link) (Link, error) {
	if l.Tokens.Access != "" && c.now().Add(accessSkew).Before(l.Tokens.AccessExpires) {
		return l, nil
	}
	return c.forceRefresh(ctx, l)
}

func (c *Client) forceRefresh(ctx context.Context, l Link) (Link, error) {
	if l.Tokens.Refresh == "" || (!l.Tokens.RefreshExpires.IsZero() && !c.now().Before(l.Tokens.RefreshExpires)) {
		return l, relinkError()
	}
	t, err := c.tokenRequest(ctx, "refresh_token", l.Tokens.Refresh)
	if err != nil {
		return l, err
	}
	if t.Refresh == "" {
		t.Refresh, t.RefreshExpires = l.Tokens.Refresh, l.Tokens.RefreshExpires
	}
	l.Tokens = t
	return l, nil
}

func relinkError() error {
	return &ps5.UserError{Msg: "The PlayStation Network link has expired or was revoked. " + npssoSetupHint}
}

// cleanNpsso accepts the bare value, "npsso=value" or the JSON page Sony shows ({"npsso":"value"}).
func cleanNpsso(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "{") {
		var v struct {
			Npsso string `json:"npsso"`
		}
		if json.Unmarshal([]byte(s), &v) == nil {
			s = v.Npsso
		}
	}
	s = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "npsso="))
	bad := s == "" || strings.ContainsAny(s, " \t\r\n;,\"'{}=")
	if bad {
		return "", &ps5.UserError{Msg: "The npsso token is empty or malformed. " + npssoSetupHint}
	}
	return s, nil
}

// authorizeCode asks the authorize endpoint for a code with the npsso cookie. A valid cookie gets a 302 to the
// app's redirect URI with ?code=...; an expired one gets ?error=...&error_code=4165 (PSNAWP) or no code at all.
func (c *Client) authorizeCode(ctx context.Context, npsso string) (string, error) {
	q := urlValues(
		"access_type", "offline",
		"client_id", clientID,
		"redirect_uri", redirectURI,
		"response_type", "code",
		"scope", scope,
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.authURL+"/authorize?"+q, nil)
	if err != nil {
		return "", fmt.Errorf("psn: build authorize request: %w", err)
	}
	req.Header.Set("Cookie", "npsso="+npsso)
	resp, err := c.noRedirect.Do(req)
	if err != nil {
		return "", transportError("authorize", err)
	}
	defer closeBody(resp)
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return "", rateLimited()
	case resp.StatusCode >= 500:
		return "", fmt.Errorf("psn: authorize answered HTTP %d", resp.StatusCode)
	}
	loc := resp.Header.Get("Location")
	if loc == "" {
		return "", &ps5.UserError{Msg: "PlayStation Network did not accept the npsso token. " + npssoSetupHint}
	}
	code := queryValue(loc, "code")
	if code == "" {
		return "", &ps5.UserError{Msg: "The npsso token has expired or is wrong. " + npssoSetupHint}
	}
	return code, nil
}

type tokenResponse struct {
	AccessToken      string `json:"access_token"`
	ExpiresIn        int64  `json:"expires_in"`
	RefreshToken     string `json:"refresh_token"`
	RefreshExpiresIn int64  `json:"refresh_token_expires_in"`
}

// tokenRequest posts grant_type=authorization_code (value = code) or refresh_token (value = the refresh token).
func (c *Client) tokenRequest(ctx context.Context, grant, value string) (Tokens, error) {
	form := []string{"grant_type", grant, "token_format", "jwt", "scope", scope}
	if grant == "authorization_code" {
		form = append(form, "code", value, "redirect_uri", redirectURI)
	} else {
		form = append(form, "refresh_token", value)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.authURL+"/token", strings.NewReader(urlValues(form...)))
	if err != nil {
		return Tokens{}, fmt.Errorf("psn: build token request: %w", err)
	}
	req.SetBasicAuth(clientID, clientSecret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", tokenUA)
	start := c.now()
	resp, err := c.http.Do(req)
	if err != nil {
		return Tokens{}, transportError("token", err)
	}
	defer closeBody(resp)
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return Tokens{}, transportError("token", err)
	}
	if resp.StatusCode != http.StatusOK {
		switch {
		case resp.StatusCode == http.StatusTooManyRequests:
			return Tokens{}, rateLimited()
		case resp.StatusCode >= 500:
			return Tokens{}, fmt.Errorf("psn: token endpoint answered HTTP %d", resp.StatusCode)
		}
		// 400 invalid_grant / 401: the code was used up or the refresh token expired or was revoked.
		return Tokens{}, relinkError()
	}
	var tr tokenResponse
	if err := json.Unmarshal(body, &tr); err != nil || tr.AccessToken == "" {
		return Tokens{}, errors.New("psn: token endpoint answered with an unexpected body")
	}
	t := Tokens{
		Access:        tr.AccessToken,
		AccessExpires: start.Add(time.Duration(tr.ExpiresIn) * time.Second),
		Refresh:       tr.RefreshToken,
	}
	if tr.RefreshToken != "" && tr.RefreshExpiresIn > 0 {
		t.RefreshExpires = start.Add(time.Duration(tr.RefreshExpiresIn) * time.Second)
	}
	return t, nil
}

// accountNumericID reads the decimal account ID of the token owner (PSNAWP Client.account_id).
func (c *Client) accountNumericID(ctx context.Context, access string) (string, error) {
	var out struct {
		AccountID string `json:"accountId"`
	}
	status, err := c.getJSON(ctx, c.accountURL+"/v1/devices/accounts/me", access, &out)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK || out.AccountID == "" {
		return "", apiStatusError("account", status)
	}
	return out.AccountID, nil
}

// getJSON does an authorized GET and decodes a 200 body into out. Any other status is returned for the caller.
func (c *Client) getJSON(ctx context.Context, url, access string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, fmt.Errorf("psn: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, transportError("api", err)
	}
	defer closeBody(resp)
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return 0, transportError("api", err)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return 0, errors.New("psn: API answered with an unexpected body")
	}
	return resp.StatusCode, nil
}

func apiStatusError(what string, status int) error {
	switch status {
	case http.StatusUnauthorized:
		return relinkError()
	case http.StatusTooManyRequests:
		return rateLimited()
	case http.StatusForbidden:
		return &ps5.UserError{Msg: "PlayStation Network refused to share the " + what + ". Check the privacy settings of the account " +
			"(games and trophies visible), then try again."}
	}
	return fmt.Errorf("psn: %s request answered HTTP %d", what, status)
}

func rateLimited() error {
	return &ps5.UserError{Msg: "PlayStation Network is rate limiting requests. Wait a few minutes and try again."}
}

// transportError keeps the cause (context cancellation stays detectable) without the request URL.
func transportError(what string, err error) error {
	var ue *neturl.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return fmt.Errorf("psn: %s request failed: %w", what, err)
}

// urlValues encodes key, value pairs as a query string or form body, in the given order.
func urlValues(kv ...string) string {
	v := neturl.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		v.Add(kv[i], kv[i+1])
	}
	return v.Encode()
}

// queryValue reads one query parameter of a redirect location such as "com.scee...://redirect/?code=v3.x".
func queryValue(location, key string) string {
	u, err := neturl.Parse(location)
	if err != nil {
		return ""
	}
	return u.Query().Get(key)
}

func closeBody(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	_ = resp.Body.Close()
}
