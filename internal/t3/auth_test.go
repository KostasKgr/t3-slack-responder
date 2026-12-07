package t3

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// fakeAuthServer mimics T3's OAuth endpoints and checks PKCE on exchange.
func fakeAuthServer(t *testing.T) (*httptest.Server, *url.Values) {
	t.Helper()

	var (
		srv       *httptest.Server
		challenge string
		exchanged url.Values
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"resource": srv.URL + "/mcp", "authorization_servers": []string{srv.URL}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"issuer": srv.URL, "authorization_endpoint": srv.URL + "/oauth/mcp/authorize",
			"token_endpoint": srv.URL + "/oauth/mcp/token", "registration_endpoint": srv.URL + "/oauth/mcp/register",
		})
	})
	mux.HandleFunc("/oauth/mcp/register", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if body["client_name"] != "Slack Responder" {
			t.Errorf("registered client name = %q, want Slack Responder", body["client_name"])
		}
		if body["token_endpoint_auth_method"] != "none" {
			http.Error(w, "public clients only", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"client_id": "client-1"})
	})
	mux.HandleFunc("/oauth/mcp/authorize", func(_ http.ResponseWriter, r *http.Request) {
		challenge = r.URL.Query().Get("code_challenge")
	})
	mux.HandleFunc("/oauth/mcp/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		exchanged = r.PostForm
		if PKCEChallenge(r.PostForm.Get("code_verifier")) != challenge || r.PostForm.Get("code") != "code-1" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"access_token": "secret-token", "token_type": "Bearer", "expires_in": 2592000})
	})

	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return srv, &exchanged
}

func TestAuthFlow(t *testing.T) {
	srv, exchanged := fakeAuthServer(t)
	client := srv.Client()

	st, link, err := BeginAuth(ctx(t), client, srv.URL+"/", DefaultRedirectURI)
	if err != nil {
		t.Fatal(err)
	}

	approval, _ := url.Parse(link)
	q := approval.Query()
	if q.Get("client_id") != "client-1" || q.Get("resource") != srv.URL+"/mcp" || q.Get("scope") != "orchestration:read orchestration:operate" ||
		q.Get("code_challenge_method") != "S256" || q.Get("redirect_uri") != DefaultRedirectURI || q.Get("state") != st.State {
		t.Fatalf("approval link = %s", link)
	}

	// The browser visits the approval page, then lands on the callback.
	if _, err := client.Get(link); err != nil {
		t.Fatal(err)
	}
	callback := DefaultRedirectURI + "?code=code-1&state=" + st.State + "&iss=" + url.QueryEscape(srv.URL)

	tok, err := FinishAuth(ctx(t), client, st, callback)
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != "secret-token" || tok.ExpiresIn != 2592000 {
		t.Fatalf("token = %+v", tok)
	}
	if exchanged.Get("resource") != srv.URL+"/mcp" || exchanged.Get("redirect_uri") != DefaultRedirectURI {
		t.Fatalf("exchange form = %v", *exchanged)
	}
}

func TestFinishAuthRejectsBadRedirects(t *testing.T) {
	srv, _ := fakeAuthServer(t)
	client := srv.Client()

	st, link, err := BeginAuth(ctx(t), client, srv.URL, DefaultRedirectURI)
	if err != nil {
		t.Fatal(err)
	}
	client.Get(link)

	for name, redirect := range map[string]string{
		"state mismatch": DefaultRedirectURI + "?code=code-1&state=other",
		"wrong issuer":   DefaultRedirectURI + "?code=code-1&state=" + st.State + "&iss=http://evil.example",
		"denied":         DefaultRedirectURI + "?error=access_denied&state=" + st.State,
		"no code":        DefaultRedirectURI + "?state=" + st.State,
		"bad code":       DefaultRedirectURI + "?code=nope&state=" + st.State,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := FinishAuth(ctx(t), client, st, redirect)
			if err == nil {
				t.Fatal("expected an error")
			}
			if strings.Contains(err.Error(), st.Verifier) {
				t.Fatal("error leaks the PKCE verifier")
			}
		})
	}
}
