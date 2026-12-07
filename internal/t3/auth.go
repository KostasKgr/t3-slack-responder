package t3

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// The OAuth flow from docs/t3-mcp-auth.md: dynamic registration of a public
// client, then an authorization code grant with PKCE. An operator approves
// the grant in a browser; the adapter keeps only the resulting bearer token.

const (
	// DefaultRedirectURI is the loopback callback registered for the adapter.
	DefaultRedirectURI = "http://127.0.0.1:3878/callback"
	authScopes         = "orchestration:read orchestration:operate"
	authClientName     = "Slack Responder"
)

// AuthState is what the flow keeps between creating the approval link and
// exchanging the code. It holds the PKCE verifier, so store it privately.
type AuthState struct {
	Origin        string    `json:"origin"`
	Issuer        string    `json:"issuer"`
	Resource      string    `json:"resource"`
	TokenEndpoint string    `json:"token_endpoint"`
	ClientID      string    `json:"client_id"`
	RedirectURI   string    `json:"redirect_uri"`
	Verifier      string    `json:"verifier"`
	State         string    `json:"state"`
	CreatedAt     time.Time `json:"created_at"`
}

// Token is the result of a successful exchange.
type Token struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int64  `json:"expires_in"`
	Scope       string `json:"scope"`
}

func getJSON(ctx context.Context, client *http.Client, rawURL string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}

	return doJSON(client, req, out)
}

func doJSON(client *http.Client, req *http.Request, out any) error {
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}

	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: %s: %s", req.Method, req.URL.Path, resp.Status, strings.TrimSpace(string(body)))
	}

	return json.Unmarshal(body, out)
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}

	return hex.EncodeToString(b), nil
}

// PKCEChallenge is the S256 code challenge of a verifier.
func PKCEChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))

	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// BeginAuth discovers the endpoints of the T3 server at origin, registers a
// public client and returns the state to keep and the approval link.
func BeginAuth(ctx context.Context, client *http.Client, origin, redirectURI string) (AuthState, string, error) {
	origin = strings.TrimRight(origin, "/")

	var protected struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
	}
	if err := getJSON(ctx, client, origin+"/.well-known/oauth-protected-resource/mcp", &protected); err != nil {
		return AuthState{}, "", fmt.Errorf("discover protected resource: %w", err)
	}
	if protected.Resource == "" || len(protected.AuthorizationServers) == 0 {
		return AuthState{}, "", errors.New("protected resource metadata has no resource or authorization server")
	}

	var server struct {
		Issuer                string `json:"issuer"`
		AuthorizationEndpoint string `json:"authorization_endpoint"`
		TokenEndpoint         string `json:"token_endpoint"`
		RegistrationEndpoint  string `json:"registration_endpoint"`
	}
	issuer := strings.TrimRight(protected.AuthorizationServers[0], "/")
	if err := getJSON(ctx, client, issuer+"/.well-known/oauth-authorization-server", &server); err != nil {
		return AuthState{}, "", fmt.Errorf("discover authorization server: %w", err)
	}
	if server.AuthorizationEndpoint == "" || server.TokenEndpoint == "" || server.RegistrationEndpoint == "" {
		return AuthState{}, "", errors.New("authorization server metadata is missing endpoints")
	}

	registration, _ := json.Marshal(map[string]any{
		"client_name":                authClientName,
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.RegistrationEndpoint, bytes.NewReader(registration))
	if err != nil {
		return AuthState{}, "", err
	}
	req.Header.Set("Content-Type", "application/json")

	var registered struct {
		ClientID string `json:"client_id"`
	}
	if err := doJSON(client, req, &registered); err != nil {
		return AuthState{}, "", fmt.Errorf("register client: %w", err)
	}
	if registered.ClientID == "" {
		return AuthState{}, "", errors.New("registration returned no client_id")
	}

	verifier, err := randomHex(32)
	if err != nil {
		return AuthState{}, "", err
	}
	state, err := randomHex(24)
	if err != nil {
		return AuthState{}, "", err
	}

	st := AuthState{
		Origin:        origin,
		Issuer:        server.Issuer,
		Resource:      protected.Resource,
		TokenEndpoint: server.TokenEndpoint,
		ClientID:      registered.ClientID,
		RedirectURI:   redirectURI,
		Verifier:      verifier,
		State:         state,
		CreatedAt:     time.Now().UTC(),
	}

	link, err := url.Parse(server.AuthorizationEndpoint)
	if err != nil {
		return AuthState{}, "", err
	}
	link.RawQuery = url.Values{
		"client_id":             {st.ClientID},
		"redirect_uri":          {redirectURI},
		"response_type":         {"code"},
		"code_challenge":        {PKCEChallenge(verifier)},
		"code_challenge_method": {"S256"},
		"scope":                 {authScopes},
		"resource":              {st.Resource},
		"state":                 {state},
	}.Encode()

	return st, link.String(), nil
}

// FinishAuth checks the browser's redirect against the state and exchanges
// the authorization code for a bearer token.
func FinishAuth(ctx context.Context, client *http.Client, st AuthState, redirectURL string) (Token, error) {
	redirect, err := url.Parse(strings.TrimSpace(redirectURL))
	if err != nil {
		return Token{}, fmt.Errorf("parse redirect URL: %w", err)
	}
	q := redirect.Query()

	if e := q.Get("error"); e != "" {
		return Token{}, fmt.Errorf("authorization denied: %s %s", e, q.Get("error_description"))
	}
	if q.Get("state") != st.State {
		return Token{}, errors.New("redirect state does not match; start again")
	}
	if iss := q.Get("iss"); iss != "" && st.Issuer != "" && strings.TrimRight(iss, "/") != strings.TrimRight(st.Issuer, "/") {
		return Token{}, fmt.Errorf("redirect issuer %q does not match %q", iss, st.Issuer)
	}
	code := q.Get("code")
	if code == "" {
		return Token{}, errors.New("redirect URL has no code")
	}

	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {st.ClientID},
		"redirect_uri":  {st.RedirectURI},
		"code":          {code},
		"code_verifier": {st.Verifier},
		"resource":      {st.Resource},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, st.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return Token{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	var tok Token
	if err := doJSON(client, req, &tok); err != nil {
		return Token{}, fmt.Errorf("exchange code: %w", err)
	}
	if tok.AccessToken == "" {
		return Token{}, errors.New("token response has no access_token")
	}

	return tok, nil
}
