package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/iterator"
)

// OAuth 2.1 for the MCP endpoint. The editor is both the protected resource
// (/mcp) and its own authorization server, so an MCP client given only the URL
// can discover everything it needs, register itself, send the drafter through
// the normal sign-in, and receive a token that works exactly like an API key.
//
//	RFC 9728  protected resource metadata   /.well-known/oauth-protected-resource
//	RFC 8414  authorization server metadata /.well-known/oauth-authorization-server
//	RFC 7591  dynamic client registration   POST /oauth/register
//	RFC 7636  PKCE (S256 only)              required on every authorization
//	RFC 8707  resource indicators           checked when sent
//
// Clients are public (no secret); PKCE is what binds a code to its client.
// Authorization codes and tokens are stored only as SHA-256 hashes, so a
// database read does not yield a usable credential.

const (
	oauthCodeCollection  = "editor_oauth_codes"
	oauthTokenCollection = "editor_oauth_tokens"

	accessTokenPrefix  = "introat_"
	refreshTokenPrefix = "intrort_"

	oauthScope      = "editor"
	oauthCodeTTL    = time.Minute
	oauthAccessTTL  = time.Hour
	oauthRefreshTTL = time.Hour * 24 * 90

	maxRedirectURIs = 5
	maxClientName   = 100
)

var errInvalidGrant = errors.New("invalid grant")
var errNoClient = errors.New("unknown client")

const clientIDPrefix = "c1."
const maxClientIDLen = 4096

// oauthClient is not stored. Its client_id is its registration: the name and
// redirect URIs encoded into the identifier itself. Registration is open to
// anyone, so a stored record would add no trust over this; the identifier is
// simply re-validated, as untrusted input, on every request.
type oauthClient struct {
	ID   string
	Name string
	// Origin is the host serving a metadata document; empty for a registered id.
	Origin       string
	RedirectURIs []string
}

type clientMeta struct {
	Name         string   `json:"n"`
	RedirectURIs []string `json:"r"`
}

func newClientID(name string, redirectURIs []string) string {
	b, _ := json.Marshal(clientMeta{Name: name, RedirectURIs: redirectURIs})
	return clientIDPrefix + base64.RawURLEncoding.EncodeToString(b)
}

// parseClientID decodes and re-validates a client_id.
func parseClientID(id string) (*oauthClient, error) {
	raw, ok := strings.CutPrefix(id, clientIDPrefix)
	if !ok || len(id) > maxClientIDLen {
		return nil, errNoClient
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, errNoClient
	}
	var m clientMeta
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, errNoClient
	}
	if len(m.RedirectURIs) == 0 || len(m.RedirectURIs) > maxRedirectURIs {
		return nil, errNoClient
	}
	for _, u := range m.RedirectURIs {
		if !validRedirectURI(u) {
			return nil, errNoClient
		}
	}
	name := cleanClientName(m.Name)
	if name == "" {
		name = "An MCP client"
	}
	return &oauthClient{ID: id, Name: name, RedirectURIs: m.RedirectURIs}, nil
}

// Key is a short stable identifier stored on codes and tokens in place of the
// full client_id.
func (c *oauthClient) Key() string { return tokenKey(c.ID)[:32] }

type oauthCode struct {
	UID         UID       `firestore:"UID"`
	ClientKey   string    `firestore:"ClientKey"`
	RedirectURI string    `firestore:"RedirectURI"`
	Challenge   string    `firestore:"Challenge"`
	Expires     time.Time `firestore:"Expires"`
}

// oauthToken is one issued credential, access or refresh. Kind is recorded as
// well as implied by the prefix, so a refresh token can never be replayed as
// an access token.
type oauthToken struct {
	UID        UID       `firestore:"UID"`
	ClientKey  string    `firestore:"ClientKey"`
	ClientName string    `firestore:"ClientName"`
	Kind       string    `firestore:"Kind"`
	Created    time.Time `firestore:"Created"`
	Expires    time.Time `firestore:"Expires"`
}

/* ------------------------------------------------------------- discovery */

func (a *App) mcpResource(r *http.Request) string { return editorBaseURL(r) + "/mcp" }

// resourceMetadataURL is what a 401 from /mcp points clients at.
func (a *App) resourceMetadataURL(r *http.Request) string {
	return editorBaseURL(r) + "/.well-known/oauth-protected-resource/mcp"
}

// oauthEndpoint adds CORS (browser-based MCP clients call these directly) and
// method checking.
func oauthEndpoint(method string, h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, MCP-Protocol-Version")
		w.Header().Set("Access-Control-Allow-Methods", method+", OPTIONS")
		switch r.Method {
		case http.MethodOptions:
			w.WriteHeader(http.StatusNoContent)
		case method:
			h(w, r)
		default:
			w.Header().Set("Allow", method+", OPTIONS")
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		}
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// EditorProtectedResourceMetadata serves RFC 9728 metadata.
func (a *App) EditorProtectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "public, max-age=3600")
	writeJSON(w, 200, map[string]any{
		"resource":                 a.mcpResource(r),
		"authorization_servers":    []string{editorBaseURL(r)},
		"scopes_supported":         []string{oauthScope},
		"bearer_methods_supported": []string{"header"},
		"resource_name":            "intro.nyc bill editor",
		"resource_documentation":   editorBaseURL(r) + "/profile#integrations",
	})
}

// EditorAuthorizationServerMetadata serves RFC 8414 metadata.
func (a *App) EditorAuthorizationServerMetadata(w http.ResponseWriter, r *http.Request) {
	base := editorBaseURL(r)
	w.Header().Set("Cache-Control", "public, max-age=3600")
	writeJSON(w, 200, map[string]any{
		"issuer":                                base,
		"authorization_endpoint":                base + "/oauth/authorize",
		"token_endpoint":                        base + "/oauth/token",
		"registration_endpoint":                 base + "/oauth/register",
		"scopes_supported":                      []string{oauthScope},
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
		// RFC 9207: the redirect carries iss, defending against mix-up attacks.
		"authorization_response_iss_parameter_supported": true,
		// client_id may be the https URL of a client metadata document.
		"client_id_metadata_document_supported": true,
	})
}

// requireMCPAuth answers an unauthenticated /mcp request with the challenge
// that starts the OAuth flow, rather than letting it reach a tool and fail
// there. A valid session, API key or OAuth token all pass.
func (a *App) requireMCPAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions || a.User(r).SignedIn() {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("WWW-Authenticate",
			`Bearer resource_metadata="`+a.resourceMetadataURL(r)+`", scope="`+oauthScope+`"`)
		http.Error(w, "401 Authentication required", http.StatusUnauthorized)
	})
}

/* ---------------------------------------------------------- registration */

// validRedirectURI accepts what RFC 8252 and OAuth 2.1 allow: https, http on a
// loopback address (native apps), or a private-use scheme such as cursor://.
// Fragments are forbidden, and schemes that execute or read content are not
// redirect targets.
func validRedirectURI(s string) bool {
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || u.Fragment != "" || u.User != nil || len(s) > 2000 {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return u.Host != ""
	case "http":
		return isLoopback(u)
	case "javascript", "data", "file", "vbscript", "blob", "about", "ftp", "ws", "wss":
		return false
	}
	return u.Host != "" || u.Opaque != "" || u.Path != ""
}

func isLoopback(u *url.URL) bool {
	if u.Scheme != "http" {
		return false
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// redirectURIMatches is exact comparison, except that a loopback redirect may
// vary its port (RFC 8252 section 7.3): native apps bind an ephemeral one.
func redirectURIMatches(registered []string, got string) bool {
	gu, gerr := url.Parse(got)
	for _, reg := range registered {
		if reg == got {
			return true
		}
		ru, rerr := url.Parse(reg)
		if gerr != nil || rerr != nil || !isLoopback(ru) || !isLoopback(gu) {
			continue
		}
		if ru.Hostname() == gu.Hostname() && ru.Path == gu.Path && ru.RawQuery == gu.RawQuery {
			return true
		}
	}
	return false
}

// EditorOAuthRegister implements RFC 7591 for public clients. It is
// unauthenticated by design, so everything it stores is bounded; the consent
// screen shows the drafter the registered name and where the code will go.
func (a *App) EditorOAuthRegister(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ClientName   string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
		AuthMethod   string   `json:"token_endpoint_auth_method"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<14)).Decode(&body); err != nil {
		oauthJSONError(w, 400, "invalid_client_metadata", "body must be JSON")
		return
	}
	if len(body.RedirectURIs) == 0 || len(body.RedirectURIs) > maxRedirectURIs {
		oauthJSONError(w, 400, "invalid_redirect_uri", "provide between 1 and 5 redirect_uris")
		return
	}
	for _, u := range body.RedirectURIs {
		if !validRedirectURI(u) {
			oauthJSONError(w, 400, "invalid_redirect_uri", "unacceptable redirect_uri")
			return
		}
	}
	if body.AuthMethod != "" && body.AuthMethod != "none" {
		oauthJSONError(w, 400, "invalid_client_metadata", "only public clients (token_endpoint_auth_method none) are supported")
		return
	}
	name := cleanClientName(body.ClientName)
	if name == "" {
		name = "An MCP client"
	}

	id := newClientID(name, body.RedirectURIs)
	if len(id) > maxClientIDLen {
		oauthJSONError(w, 400, "invalid_client_metadata", "registration is too large")
		return
	}
	issued := time.Now().Unix()
	writeJSON(w, 201, map[string]any{
		"client_id":                  id,
		"client_name":                name,
		"redirect_uris":              body.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
		"client_id_issued_at":        issued,
	})
}

// cleanClientName makes the name safe to show: printable, one line, bounded.
func cleanClientName(s string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if rs := []rune(out); len(rs) > maxClientName {
		out = string(rs[:maxClientName])
	}
	return out
}

/* ------------------------------------------------------------ authorize */

type oauthError struct {
	Code        string
	Description string
	// Fatal errors concern the client or redirect_uri themselves, so the
	// browser must not be redirected to it (RFC 6749 section 4.1.2.1).
	Fatal  bool
	Status int
}

type authorizeRequest struct {
	Client      *oauthClient
	RedirectURI string
	State       string
	Challenge   string
}

var pkceChallenge = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// parseAuthorize validates an authorization request. The returned request is
// populated far enough to redirect an error whenever the error is not Fatal.
func (a *App) parseAuthorize(ctx context.Context, v url.Values, resource string) (*authorizeRequest, *oauthError) {
	client, err := a.resolveClient(ctx, v.Get("client_id"))
	if err != nil {
		if errors.Is(err, errClientFetch) {
			log.Printf("oauth client metadata: %s", err)
			return nil, &oauthError{Code: "temporarily_unavailable", Description: "Could not retrieve this application's metadata. Try again shortly.", Fatal: true, Status: 502}
		}
		return nil, &oauthError{Code: "invalid_client", Description: "This application's registration is not valid.", Fatal: true, Status: 400}
	}
	req := &authorizeRequest{Client: client, RedirectURI: v.Get("redirect_uri"), State: v.Get("state")}
	if req.RedirectURI == "" && len(client.RedirectURIs) == 1 {
		req.RedirectURI = client.RedirectURIs[0]
	}
	if !redirectURIMatches(client.RedirectURIs, req.RedirectURI) {
		return nil, &oauthError{Code: "invalid_request", Description: "The redirect address does not match this application's registration.", Fatal: true, Status: 400}
	}

	if v.Get("response_type") != "code" {
		return req, &oauthError{Code: "unsupported_response_type", Description: "only response_type=code is supported"}
	}
	if v.Get("code_challenge_method") != "S256" || !pkceChallenge.MatchString(v.Get("code_challenge")) {
		return req, &oauthError{Code: "invalid_request", Description: "PKCE with code_challenge_method=S256 is required"}
	}
	req.Challenge = v.Get("code_challenge")
	for _, scope := range strings.Fields(v.Get("scope")) {
		if scope != oauthScope {
			return req, &oauthError{Code: "invalid_scope", Description: "unsupported scope " + scope}
		}
	}
	if got := strings.TrimRight(v.Get("resource"), "/"); got != "" && got != resource && got != strings.TrimSuffix(resource, "/mcp") {
		return req, &oauthError{Code: "invalid_target", Description: "resource must be " + resource}
	}
	return req, nil
}

// redirectWith returns to the client with the given parameters. iss is always
// sent (RFC 9207).
func redirectWith(w http.ResponseWriter, r *http.Request, req *authorizeRequest, issuer string, params map[string]string) {
	u, err := url.Parse(req.RedirectURI)
	if err != nil {
		http.Error(w, "Bad Request", 400)
		return
	}
	q := u.Query()
	for k, v := range params {
		q.Set(k, v)
	}
	if req.State != "" {
		q.Set("state", req.State)
	}
	q.Set("iss", issuer)
	u.RawQuery = q.Encode()
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (a *App) authorizeError(w http.ResponseWriter, r *http.Request, req *authorizeRequest, e *oauthError) {
	if e.Fatal {
		a.renderEditorStatus(w, r, e.Status, "editor_error.html", map[string]any{
			"Title": "Cannot authorize", "Code": e.Status, "Message": e.Description,
		})
		return
	}
	redirectWith(w, r, req, editorBaseURL(r), map[string]string{
		"error": e.Code, "error_description": e.Description,
	})
}

// EditorOAuthAuthorize starts the flow: sign in if needed, then ask the
// drafter to approve the client.
func (a *App) EditorOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	// A consent page must never be framed: that is clickjacking.
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
	w.Header().Set("Cache-Control", "no-store")

	req, oerr := a.parseAuthorize(r.Context(), r.URL.Query(), a.mcpResource(r))
	if oerr != nil {
		a.authorizeError(w, r, req, oerr)
		return
	}
	user := a.User(r)
	if !user.SignedIn() {
		http.Redirect(w, r, "/sign_in?return="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
		return
	}
	redirectHost := ""
	if u, err := url.Parse(req.RedirectURI); err == nil {
		redirectHost = u.Host
		if redirectHost == "" {
			redirectHost = u.Scheme + "://"
		}
	}
	// Carried through the consent form verbatim and re-validated on POST.
	type field struct{ Name, Value string }
	var fields []field
	q := r.URL.Query()
	for _, name := range []string{"client_id", "redirect_uri", "response_type", "code_challenge", "code_challenge_method", "state", "scope", "resource"} {
		fields = append(fields, field{name, q.Get(name)})
	}
	a.renderEditor(w, r, "editor_oauth.html", map[string]any{
		"Title":        "Authorize " + req.Client.Name,
		"User":         user,
		"Client":       req.Client,
		"RedirectHost": redirectHost,
		"ClientHost":   req.Client.Origin,
		"Fields":       fields,
	})
}

// sameOrigin rejects cross-site form posts. SameSite=Lax cookies already keep
// the session off most of them; this is the second layer.
func sameOrigin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
	default:
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		return err == nil && u.Host == r.Host
	}
	return true
}

// EditorOAuthAuthorizePost records the drafter's decision. Everything is
// validated again from the posted fields; nothing from the GET is trusted.
func (a *App) EditorOAuthAuthorizePost(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
	w.Header().Set("Cache-Control", "no-store")

	user := a.User(r)
	if !user.SignedIn() || !sameOrigin(r) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad Request", 400)
		return
	}
	req, oerr := a.parseAuthorize(r.Context(), r.PostForm, a.mcpResource(r))
	if oerr != nil {
		a.authorizeError(w, r, req, oerr)
		return
	}
	if r.PostForm.Get("decision") != "allow" {
		a.authorizeError(w, r, req, &oauthError{Code: "access_denied", Description: "The user declined."})
		return
	}

	code, err := randomToken("", 32)
	if err != nil {
		a.authorizeError(w, r, req, &oauthError{Code: "server_error"})
		return
	}
	_, err = a.firestore.Collection(oauthCodeCollection).Doc(tokenKey(code)).Set(r.Context(), oauthCode{
		UID:         user.UID,
		ClientKey:   req.Client.Key(),
		RedirectURI: req.RedirectURI,
		Challenge:   req.Challenge,
		Expires:     time.Now().Add(oauthCodeTTL).UTC(),
	})
	if err != nil {
		log.Printf("oauth code: %s", err)
		a.authorizeError(w, r, req, &oauthError{Code: "server_error"})
		return
	}
	redirectWith(w, r, req, editorBaseURL(r), map[string]string{"code": code})
}

/* ---------------------------------------------------------------- token */

func oauthJSONError(w http.ResponseWriter, status int, code, description string) {
	body := map[string]string{"error": code}
	if description != "" {
		body["error_description"] = description
	}
	writeJSON(w, status, body)
}

func (a *App) EditorOAuthToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Pragma", "no-cache")
	if err := r.ParseForm(); err != nil {
		oauthJSONError(w, 400, "invalid_request", "")
		return
	}
	v := r.PostForm
	ctx := r.Context()

	client, err := a.resolveClient(ctx, v.Get("client_id"))
	if err != nil {
		if errors.Is(err, errClientFetch) {
			log.Printf("oauth client metadata: %s", err)
			oauthJSONError(w, 503, "temporarily_unavailable", "could not retrieve client metadata")
			return
		}
		oauthJSONError(w, 400, "invalid_client", "invalid client_id")
		return
	}

	var uid UID
	switch v.Get("grant_type") {
	case "authorization_code":
		uid, err = a.redeemCode(ctx, client, v)
	case "refresh_token":
		uid, err = a.redeemRefresh(ctx, client, v.Get("refresh_token"))
	default:
		oauthJSONError(w, 400, "unsupported_grant_type", "")
		return
	}
	if err != nil {
		if err == errInvalidGrant {
			oauthJSONError(w, 400, "invalid_grant", "the code or refresh token is invalid, expired or already used")
			return
		}
		log.Printf("oauth token: %s", err)
		oauthJSONError(w, 500, "server_error", "")
		return
	}

	resp, err := a.issueOAuthTokens(ctx, uid, client)
	if err != nil {
		log.Printf("oauth issue: %s", err)
		oauthJSONError(w, 500, "server_error", "")
		return
	}
	writeJSON(w, 200, resp)
}

// consume reads and deletes a one-time document. The delete requires that the
// document still exist, so of two concurrent redemptions only one succeeds.
func (a *App) consume(ctx context.Context, collection, key string, out any) error {
	ref := a.firestore.Collection(collection).Doc(key)
	snapshot, err := ref.Get(ctx)
	if err != nil {
		if isNotFound(err) {
			return errInvalidGrant
		}
		return err
	}
	if err := snapshot.DataTo(out); err != nil {
		return err
	}
	if _, err := ref.Delete(ctx, firestore.Exists); err != nil {
		if isNotFound(err) {
			return errInvalidGrant
		}
		return err
	}
	return nil
}

func (a *App) redeemCode(ctx context.Context, client *oauthClient, v url.Values) (UID, error) {
	code := v.Get("code")
	if code == "" {
		return "", errInvalidGrant
	}
	var c oauthCode
	if err := a.consume(ctx, oauthCodeCollection, tokenKey(code), &c); err != nil {
		return "", err
	}
	if time.Now().After(c.Expires) || c.ClientKey != client.Key() || c.RedirectURI != v.Get("redirect_uri") {
		return "", errInvalidGrant
	}
	if !pkceMatches(c.Challenge, v.Get("code_verifier")) {
		return "", errInvalidGrant
	}
	return c.UID, nil
}

// refresh tokens rotate: redeeming one consumes it and issues a new pair.
func (a *App) redeemRefresh(ctx context.Context, client *oauthClient, token string) (UID, error) {
	if !strings.HasPrefix(token, refreshTokenPrefix) {
		return "", errInvalidGrant
	}
	var t oauthToken
	if err := a.consume(ctx, oauthTokenCollection, tokenKey(token), &t); err != nil {
		return "", err
	}
	if t.Kind != "refresh" || t.ClientKey != client.Key() || time.Now().After(t.Expires) {
		return "", errInvalidGrant
	}
	return t.UID, nil
}

var pkceVerifier = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)

// pkceMatches checks an S256 code_verifier against the stored challenge.
func pkceMatches(challenge, verifier string) bool {
	if !pkceVerifier.MatchString(verifier) {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	want := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(want), []byte(challenge)) == 1
}

func randomToken(prefix string, n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b), nil
}

func (a *App) issueOAuthTokens(ctx context.Context, uid UID, client *oauthClient) (map[string]any, error) {
	access, err := randomToken(accessTokenPrefix, 32)
	if err != nil {
		return nil, err
	}
	refresh, err := randomToken(refreshTokenPrefix, 32)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	tokens := a.firestore.Collection(oauthTokenCollection)
	if _, err := tokens.Doc(tokenKey(refresh)).Set(ctx, oauthToken{
		UID: uid, ClientKey: client.Key(), ClientName: client.Name, Kind: "refresh", Created: now, Expires: now.Add(oauthRefreshTTL),
	}); err != nil {
		return nil, err
	}
	if _, err := tokens.Doc(tokenKey(access)).Set(ctx, oauthToken{
		UID: uid, ClientKey: client.Key(), ClientName: client.Name, Kind: "access", Created: now, Expires: now.Add(oauthAccessTTL),
	}); err != nil {
		return nil, err
	}
	return map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(oauthAccessTTL.Seconds()),
		"refresh_token": refresh,
		"scope":         oauthScope,
	}, nil
}

/* --------------------------------------------------------- verification */

// userForOAuthToken resolves an OAuth access token to its owner.
func (a *App) userForOAuthToken(ctx context.Context, token string) (*SessionUser, error) {
	key := tokenKey(token)
	a.tokenMutex.RLock()
	cached, ok := a.tokens[key]
	a.tokenMutex.RUnlock()
	if ok && time.Since(cached.loaded) < tokenCacheTTL && time.Now().Before(cached.expires) {
		return cached.user, nil
	}

	snapshot, err := a.firestore.Collection(oauthTokenCollection).Doc(key).Get(ctx)
	if err != nil {
		if isNotFound(err) {
			return nil, errNoToken
		}
		return nil, err
	}
	var t oauthToken
	if err := snapshot.DataTo(&t); err != nil {
		return nil, err
	}
	if t.Kind != "access" || !time.Now().Before(t.Expires) {
		return nil, errNoToken
	}

	doc, err := a.firestore.Collection(profileCollection).Doc(string(t.UID)).Get(ctx)
	if err != nil {
		if isNotFound(err) {
			return nil, errNoToken
		}
		return nil, err
	}
	var profile Profile
	if err := doc.DataTo(&profile); err != nil {
		return nil, err
	}
	user := &SessionUser{UID: profile.UID, Email: profile.Email, Name: profile.Name}
	a.tokenMutex.Lock()
	a.tokens[key] = &cachedToken{user: user, loaded: time.Now(), expires: t.Expires}
	a.tokenMutex.Unlock()
	return user, nil
}

/* ----------------------------------------------------- managing grants */

// oauthGrant is one application a drafter has connected.
type oauthGrant struct {
	ClientKey string
	Name      string
	Created   time.Time
}

// oauthGrants lists the applications holding a refresh token for the user.
func (a *App) oauthGrants(ctx context.Context, uid UID) ([]oauthGrant, error) {
	iter := a.firestore.Collection(oauthTokenCollection).
		Where("UID", "==", string(uid)).Where("Kind", "==", "refresh").Documents(ctx)
	defer iter.Stop()

	byClient := make(map[string]oauthGrant)
	for {
		snapshot, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
		var t oauthToken
		if err := snapshot.DataTo(&t); err != nil || time.Now().After(t.Expires) {
			continue
		}
		if g, ok := byClient[t.ClientKey]; !ok || t.Created.After(g.Created) {
			byClient[t.ClientKey] = oauthGrant{ClientKey: t.ClientKey, Name: t.ClientName, Created: t.Created}
		}
	}
	grants := make([]oauthGrant, 0, len(byClient))
	for _, g := range byClient {
		grants = append(grants, g)
	}
	sort.Slice(grants, func(i, j int) bool { return grants[i].Created.After(grants[j].Created) })
	return grants, nil
}

// revokeOAuthClient deletes every token a client holds for the user.
func (a *App) revokeOAuthClient(ctx context.Context, uid UID, clientKey string) error {
	iter := a.firestore.Collection(oauthTokenCollection).
		Where("UID", "==", string(uid)).Where("ClientKey", "==", clientKey).Documents(ctx)
	defer iter.Stop()
	for {
		snapshot, err := iter.Next()
		if err == iterator.Done {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := snapshot.Ref.Delete(ctx); err != nil && !isNotFound(err) {
			return err
		}
		a.tokenMutex.Lock()
		delete(a.tokens, snapshot.Ref.ID)
		a.tokenMutex.Unlock()
	}
}
