package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestValidMetadataURL(t *testing.T) {
	for _, s := range []string{
		"https://app.example.com/oauth/client.json",
		"https://app.example.com/client-metadata",
		"https://app.example.com:8443/c.json?v=1",
	} {
		if validMetadataURL(s) != nil {
			t.Errorf("rejected %q", s)
		}
	}
	for _, s := range []string{
		"http://app.example.com/c.json", "https://app.example.com", "https://app.example.com/",
		"https://app.example.com/a/../c.json", "https://app.example.com/./c.json",
		"https://u:p@app.example.com/c.json", "https://app.example.com/c.json#x",
		"https://app.example.com//c.json", "ftp://app.example.com/c.json",
	} {
		if validMetadataURL(s) == nil {
			t.Errorf("accepted %q", s)
		}
	}
}

func TestClientFromMetadata(t *testing.T) {
	id := "https://app.example.com/client.json"
	ok := `{"client_id":"` + id + `","client_name":"Example","redirect_uris":["https://app.example.com/cb"],"token_endpoint_auth_method":"none"}`
	c, err := clientFromMetadata(id, []byte(ok))
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "Example" || c.Origin != "app.example.com" || c.ID != id {
		t.Errorf("%+v", c)
	}

	bad := map[string]string{
		"id mismatch":  `{"client_id":"https://evil.example/client.json","redirect_uris":["https://a.example/cb"]}`,
		"no id":        `{"redirect_uris":["https://a.example/cb"]}`,
		"secret":       `{"client_id":"` + id + `","client_secret":"x","redirect_uris":["https://a.example/cb"]}`,
		"basic auth":   `{"client_id":"` + id + `","token_endpoint_auth_method":"client_secret_basic","redirect_uris":["https://a.example/cb"]}`,
		"no redirects": `{"client_id":"` + id + `"}`,
		"bad redirect": `{"client_id":"` + id + `","redirect_uris":["javascript:alert(1)"]}`,
		"not json":     `<html>`,
	}
	for name, body := range bad {
		if _, err := clientFromMetadata(id, []byte(body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	// a document without a name falls back to its host
	c, err = clientFromMetadata(id, []byte(`{"client_id":"`+id+`","redirect_uris":["https://a.example/cb"]}`))
	if err != nil || c.Name != "app.example.com" {
		t.Errorf("fallback name: %+v %v", c, err)
	}
}

func TestPublicIP(t *testing.T) {
	for _, s := range []string{"8.8.8.8", "1.1.1.1", "2606:4700:4700::1111"} {
		if !publicIP(net.ParseIP(s)) {
			t.Errorf("%s should be public", s)
		}
	}
	for _, s := range []string{
		"127.0.0.1", "::1", "10.0.0.1", "172.16.0.1", "192.168.1.1", "169.254.169.254",
		"100.64.0.1", "0.0.0.0", "224.0.0.1", "fe80::1", "fc00::1", "::ffff:127.0.0.1", "::ffff:10.0.0.1",
	} {
		if publicIP(net.ParseIP(s)) {
			t.Errorf("%s should not be public", s)
		}
	}
	if publicIP(nil) {
		t.Error("nil is public")
	}
}

func TestMetadataTTL(t *testing.T) {
	tests := map[string]time.Duration{
		"":                  metadataDefaultTTL,
		"max-age=600":       10 * time.Minute,
		"public, max-age=5": metadataMinTTL,
		"max-age=999999":    metadataMaxTTL,
		"no-store":          metadataMinTTL,
		"max-age=junk":      metadataDefaultTTL,
	}
	for in, want := range tests {
		if got := metadataTTL(in); got != want {
			t.Errorf("metadataTTL(%q) = %v, want %v", in, got, want)
		}
	}
}

// The default client must refuse loopback even though the URL is valid https.
func TestSafeClientBlocksLoopback(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("request reached a loopback server")
	}))
	defer srv.Close()
	app := &App{}
	_, err := app.resolveClient(context.Background(), srv.URL+"/client.json")
	if !errors.Is(err, errClientFetch) {
		t.Fatalf("err = %v, want errClientFetch", err)
	}
	if !strings.Contains(err.Error(), errBlockedAddress.Error()) {
		t.Errorf("not blocked by address check: %v", err)
	}
}

func TestResolveClientFetch(t *testing.T) {
	hits := 0
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		switch r.URL.Path {
		case "/client.json":
			w.Header().Set("Cache-Control", "max-age=600")
			fmt.Fprintf(w, `{"client_id":"%s/client.json","client_name":"Fetched","redirect_uris":["http://localhost:7000/cb"]}`, srv.URL)
		case "/other.json": // claims a different id
			fmt.Fprint(w, `{"client_id":"https://elsewhere.example/x.json","redirect_uris":["https://a.example/cb"]}`)
		case "/redirect.json":
			http.Redirect(w, r, "/client.json", 302)
		case "/big.json":
			fmt.Fprint(w, strings.Repeat(" ", maxMetadataBytes+10)+"{}")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	app := &App{oauthClientHTTP: srv.Client()}
	ctx := context.Background()

	c, err := app.resolveClient(ctx, srv.URL+"/client.json")
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "Fetched" || !redirectURIMatches(c.RedirectURIs, "http://localhost:9999/cb") {
		t.Errorf("%+v", c)
	}
	// second resolution is served from cache
	if _, err := app.resolveClient(ctx, srv.URL+"/client.json"); err != nil || hits != 1 {
		t.Errorf("hits = %d, err = %v; want 1 fetch", hits, err)
	}

	for path, want := range map[string]error{
		"/other.json":   errNoClient,
		"/big.json":     errNoClient,
		"/missing.json": errClientFetch,
	} {
		if _, err := app.resolveClient(ctx, srv.URL+path); !errors.Is(err, want) {
			t.Errorf("%s: err = %v, want %v", path, err, want)
		}
	}
	// redirects are never followed (the injected client follows by default,
	// so check the production policy directly)
	if err := safeHTTPClient.CheckRedirect(nil, nil); err != http.ErrUseLastResponse {
		t.Errorf("CheckRedirect = %v", err)
	}
}

func TestAuthorizeWithMetadataClient(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"client_id":"%s/client.json","client_name":"CIMD App","redirect_uris":["https://app.example/cb"]}`, srv.URL)
	}))
	defer srv.Close()
	app := &App{oauthClientHTTP: srv.Client()}

	v := url.Values{
		"client_id":             {srv.URL + "/client.json"},
		"redirect_uri":          {"https://app.example/cb"},
		"response_type":         {"code"},
		"code_challenge":        {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"},
		"code_challenge_method": {"S256"},
	}
	req, oerr := app.parseAuthorize(context.Background(), v, "https://editor.intro.nyc/mcp")
	if oerr != nil {
		t.Fatalf("%+v", oerr)
	}
	if req.Client.Name != "CIMD App" || req.Client.Origin == "" {
		t.Errorf("%+v", req.Client)
	}

	// a redirect_uri the document does not list is fatal, never redirected to
	v.Set("redirect_uri", "https://evil.example/cb")
	if _, oerr := app.parseAuthorize(context.Background(), v, "https://editor.intro.nyc/mcp"); oerr == nil || !oerr.Fatal {
		t.Errorf("unlisted redirect_uri: %+v", oerr)
	}
}
