package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestValidRedirectURI(t *testing.T) {
	good := []string{
		"https://claude.ai/api/mcp/auth_callback",
		"http://localhost:33418/callback",
		"http://127.0.0.1/cb",
		"http://[::1]:8080/cb",
		"cursor://anysphere.cursor-retrieval/oauth/callback",
	}
	bad := []string{
		"", "/relative", "http://example.com/cb", "javascript:alert(1)",
		"data:text/html,x", "https://example.com/cb#frag", "https://user:pw@example.com/cb",
		"https:///nohost", "file:///etc/passwd",
	}
	for _, s := range good {
		if !validRedirectURI(s) {
			t.Errorf("validRedirectURI(%q) = false, want true", s)
		}
	}
	for _, s := range bad {
		if validRedirectURI(s) {
			t.Errorf("validRedirectURI(%q) = true, want false", s)
		}
	}
}

func TestRedirectURIMatches(t *testing.T) {
	tests := []struct {
		registered []string
		got        string
		want       bool
	}{
		{[]string{"https://a.example/cb"}, "https://a.example/cb", true},
		{[]string{"https://a.example/cb"}, "https://a.example/cb2", false},
		{[]string{"https://a.example/cb"}, "https://a.example:444/cb", false},
		// loopback may vary its port, but nothing else
		{[]string{"http://localhost:1111/cb"}, "http://localhost:2222/cb", true},
		{[]string{"http://localhost:1111/cb"}, "http://localhost:2222/other", false},
		{[]string{"http://localhost:1111/cb"}, "http://127.0.0.1:1111/cb", false},
		// a non-loopback host never gets the port latitude
		{[]string{"http://localhost/cb"}, "http://evil.example/cb", false},
		{[]string{"https://a.example/cb"}, "", false},
	}
	for _, tc := range tests {
		if got := redirectURIMatches(tc.registered, tc.got); got != tc.want {
			t.Errorf("redirectURIMatches(%v, %q) = %v, want %v", tc.registered, tc.got, got, tc.want)
		}
	}
}

func TestPKCEMatches(t *testing.T) {
	// RFC 7636 appendix B
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	challenge := "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	if !pkceMatches(challenge, verifier) {
		t.Error("RFC 7636 example vector rejected")
	}
	if pkceMatches(challenge, verifier+"x") || pkceMatches(challenge, "") {
		t.Error("wrong verifier accepted")
	}
	// plain "verifier == challenge" must not pass
	if pkceMatches(verifier, verifier) {
		t.Error("plain method accepted")
	}
	short := "short"
	sum := sha256.Sum256([]byte(short))
	if pkceMatches(base64.RawURLEncoding.EncodeToString(sum[:]), short) {
		t.Error("verifier shorter than 43 characters accepted")
	}
}

func TestSameOrigin(t *testing.T) {
	tests := []struct {
		site, origin string
		want         bool
	}{
		{"", "", true},
		{"same-origin", "https://editor.intro.nyc", true},
		{"none", "", true},
		{"cross-site", "https://evil.example", false},
		{"same-site", "", false},
		{"", "https://evil.example", false},
	}
	for _, tc := range tests {
		r := httptest.NewRequest("POST", "https://editor.intro.nyc/oauth/authorize", nil)
		if tc.site != "" {
			r.Header.Set("Sec-Fetch-Site", tc.site)
		}
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		if got := sameOrigin(r); got != tc.want {
			t.Errorf("sameOrigin(site=%q origin=%q) = %v, want %v", tc.site, tc.origin, got, tc.want)
		}
	}
}

func TestCleanClientName(t *testing.T) {
	if got := cleanClientName("  Evil\nApp\x00  "); got != "EvilApp" {
		t.Errorf("got %q", got)
	}
	if got := cleanClientName(strings.Repeat("a", 500)); len(got) != maxClientName {
		t.Errorf("length %d, want %d", len(got), maxClientName)
	}
}

func TestDiscoveryMetadata(t *testing.T) {
	app := &App{}
	r := httptest.NewRequest("GET", "https://editor.intro.nyc/.well-known/oauth-protected-resource/mcp", nil)
	w := httptest.NewRecorder()
	oauthEndpoint("GET", app.EditorProtectedResourceMetadata).ServeHTTP(w, r)
	var prm map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &prm); err != nil {
		t.Fatal(err)
	}
	if prm["resource"] != "https://editor.intro.nyc/mcp" {
		t.Errorf("resource = %v", prm["resource"])
	}
	if w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Error("metadata is not readable cross-origin")
	}

	w = httptest.NewRecorder()
	r = httptest.NewRequest("GET", "https://editor.intro.nyc/.well-known/oauth-authorization-server", nil)
	oauthEndpoint("GET", app.EditorAuthorizationServerMetadata).ServeHTTP(w, r)
	var as map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &as); err != nil {
		t.Fatal(err)
	}
	// the resource metadata must name an issuer whose own metadata agrees
	if as["issuer"] != prm["authorization_servers"].([]any)[0] {
		t.Errorf("issuer %v != authorization server %v", as["issuer"], prm["authorization_servers"])
	}
	for _, k := range []string{"authorization_endpoint", "token_endpoint", "registration_endpoint"} {
		if s, _ := as[k].(string); !strings.HasPrefix(s, "https://editor.intro.nyc/oauth/") {
			t.Errorf("%s = %v", k, as[k])
		}
	}
	if m := as["code_challenge_methods_supported"].([]any); len(m) != 1 || m[0] != "S256" {
		t.Errorf("code_challenge_methods_supported = %v", m)
	}
}

func TestOAuthEndpointMethods(t *testing.T) {
	h := oauthEndpoint("POST", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	for method, want := range map[string]int{"POST": 204, "OPTIONS": 204, "GET": 405} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, "/oauth/token", nil))
		if w.Code != want {
			t.Errorf("%s: %d, want %d", method, w.Code, want)
		}
	}
}

// An unauthenticated MCP request must get the challenge that starts the flow.
func TestMCPChallenge(t *testing.T) {
	app := &App{}
	reached := false
	h := app.requireMCPAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached = true }))

	r := httptest.NewRequest("POST", "https://editor.intro.nyc/mcp", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 401 || reached {
		t.Fatalf("status %d reached=%v, want 401 and not reached", w.Code, reached)
	}
	challenge := w.Header().Get("WWW-Authenticate")
	want := `resource_metadata="https://editor.intro.nyc/.well-known/oauth-protected-resource/mcp"`
	if !strings.HasPrefix(challenge, "Bearer ") || !strings.Contains(challenge, want) {
		t.Errorf("WWW-Authenticate = %q", challenge)
	}

	// a token that is not ours is rejected without touching storage
	r = httptest.NewRequest("POST", "https://editor.intro.nyc/mcp", nil)
	r.Header.Set("Authorization", "Bearer sk-nope")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Errorf("foreign token: status %d", w.Code)
	}
}

func TestRegisterRejectsBadMetadata(t *testing.T) {
	app := &App{} // validation fails before storage is touched
	for name, body := range map[string]string{
		"no uris":       `{"client_name":"x"}`,
		"bad uri":       `{"redirect_uris":["javascript:alert(1)"]}`,
		"insecure http": `{"redirect_uris":["http://example.com/cb"]}`,
		"confidential":  `{"redirect_uris":["https://a.example/cb"],"token_endpoint_auth_method":"client_secret_basic"}`,
		"not json":      `nope`,
	} {
		w := httptest.NewRecorder()
		app.EditorOAuthRegister(w, httptest.NewRequest("POST", "/oauth/register", bytes.NewBufferString(body)))
		if w.Code != 400 {
			t.Errorf("%s: status %d, want 400", name, w.Code)
		}
	}
}

func TestOAuthTokensAreKindChecked(t *testing.T) {
	app := &App{tokens: make(map[string]*cachedToken)}
	// a refresh token, or anything else, is not an access token and never
	// reaches the OAuth lookup
	for _, tok := range []string{refreshTokenPrefix + "abc", "introat", ""} {
		if _, err := app.userForToken(t.Context(), tok); err != errNoToken {
			t.Errorf("userForToken(%q) = %v, want errNoToken", tok, err)
		}
	}
}

func TestConsentTemplate(t *testing.T) {
	type field struct{ Name, Value string }
	tmpl := newTemplateWithBase(os.DirFS("."), "editor_base.html", "editor_oauth.html")
	var out bytes.Buffer
	err := tmpl.ExecuteTemplate(&out, "editor_oauth.html", map[string]any{
		"Title":        "Authorize",
		"User":         &SessionUser{UID: "u", Email: "d@example.com"},
		"Client":       &oauthClient{ID: "c1", Name: `<script>alert(1)</script>`},
		"RedirectHost": "localhost:3000",
		"Fields":       []field{{"client_id", "c1"}, {"state", `a"b`}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if strings.Contains(got, "<script>alert(1)</script>") {
		t.Error("client name is not escaped")
	}
	for _, want := range []string{`name="decision" value="allow"`, `name="decision" value="deny"`, `name="client_id" value="c1"`, "localhost:3000", "d@example.com"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q", want)
		}
	}
}

// Registration stores nothing: the client_id carries the registration, and is
// re-validated whenever it is presented.
func TestRegisterAndParseClientID(t *testing.T) {
	app := &App{}
	body := `{"client_name":"My\nTool","redirect_uris":["http://localhost:9000/cb","https://a.example/cb"]}`
	w := httptest.NewRecorder()
	app.EditorOAuthRegister(w, httptest.NewRequest("POST", "/oauth/register", bytes.NewBufferString(body)))
	if w.Code != 201 {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var resp struct {
		ClientID string `json:"client_id"`
	}
	json.Unmarshal(w.Body.Bytes(), &resp)

	c, err := parseClientID(resp.ClientID)
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "MyTool" || len(c.RedirectURIs) != 2 {
		t.Errorf("round trip: %+v", c)
	}
	if !redirectURIMatches(c.RedirectURIs, "http://localhost:12345/cb") {
		t.Error("loopback port latitude lost")
	}
	if c.Key() != mustClient(t, resp.ClientID).Key() || len(c.Key()) != 32 {
		t.Errorf("key unstable: %q", c.Key())
	}
}

func mustClient(t *testing.T, id string) *oauthClient {
	t.Helper()
	c, err := parseClientID(id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A client_id is attacker-controlled input, so one that was not produced by
// registration, or that smuggles an unacceptable redirect, is refused.
func TestParseClientIDRejects(t *testing.T) {
	enc := func(v string) string { return clientIDPrefix + base64.RawURLEncoding.EncodeToString([]byte(v)) }
	for name, id := range map[string]string{
		"empty":         "",
		"wrong prefix":  "abc",
		"not base64":    clientIDPrefix + "!!!",
		"not json":      enc("nope"),
		"no redirects":  enc(`{"n":"x","r":[]}`),
		"js redirect":   enc(`{"n":"x","r":["javascript:alert(1)"]}`),
		"http redirect": enc(`{"n":"x","r":["http://evil.example/cb"]}`),
		"too many":      enc(`{"n":"x","r":["https://a/1","https://a/2","https://a/3","https://a/4","https://a/5","https://a/6"]}`),
		"too long":      clientIDPrefix + strings.Repeat("A", maxClientIDLen),
	} {
		if _, err := parseClientID(id); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
