package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// OAuth Client ID Metadata Documents: a client_id that is an https URL, whose
// document (served by the client's own site) declares its name and redirect
// URIs. That makes the identifier something the client's operator controls,
// rather than something anyone can mint, and the consent screen can show the
// domain it came from.
//
// The server fetches a URL chosen by an unauthenticated caller, so the fetch is
// hardened against SSRF: only public addresses are dialed (checked at connect
// time, which also defeats DNS rebinding), redirects are not followed, and the
// response is bounded in size and time.

const (
	maxMetadataBytes   = 5 << 10
	metadataTimeout    = 5 * time.Second
	metadataDefaultTTL = 5 * time.Minute
	metadataMinTTL     = time.Minute
	metadataMaxTTL     = time.Hour
)

var errClientFetch = errors.New("could not fetch client metadata")

type cachedOAuthClient struct {
	client  *oauthClient
	expires time.Time
}

// resolveClient turns a client_id into a client: a metadata document URL, or a
// registered (self-describing) id. errNoClient means the id is not acceptable;
// errClientFetch means the document could not be retrieved right now.
func (a *App) resolveClient(ctx context.Context, id string) (*oauthClient, error) {
	if !strings.HasPrefix(id, "https://") {
		return parseClientID(id)
	}
	if err := validMetadataURL(id); err != nil {
		return nil, errNoClient
	}

	a.oauthClientMutex.Lock()
	cached, ok := a.oauthClientCache[id]
	a.oauthClientMutex.Unlock()
	if ok && time.Now().Before(cached.expires) {
		return cached.client, nil
	}

	client, ttl, err := a.fetchClientMetadata(ctx, id)
	if err != nil {
		return nil, err
	}
	a.oauthClientMutex.Lock()
	if a.oauthClientCache == nil || len(a.oauthClientCache) > 1000 {
		a.oauthClientCache = make(map[string]cachedOAuthClient)
	}
	a.oauthClientCache[id] = cachedOAuthClient{client: client, expires: time.Now().Add(ttl)}
	a.oauthClientMutex.Unlock()
	return client, nil
}

// validMetadataURL applies the URL rules of the specification: https, a path,
// no fragment or credentials, and no dot segments.
func validMetadataURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" || len(s) > 512 {
		return errNoClient
	}
	if u.Path == "" || u.Path == "/" || path.Clean(u.Path) != strings.TrimSuffix(u.Path, "/") {
		return errNoClient
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." {
			return errNoClient
		}
	}
	return nil
}

func (a *App) metadataHTTPClient() *http.Client {
	if a.oauthClientHTTP != nil {
		return a.oauthClientHTTP
	}
	return safeHTTPClient
}

func (a *App) fetchClientMetadata(ctx context.Context, id string) (*oauthClient, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, metadataTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", id, nil)
	if err != nil {
		return nil, 0, errNoClient
	}
	req.Header.Set("Accept", "application/json")
	resp, err := a.metadataHTTPClient().Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %s", errClientFetch, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("%w: status %d", errClientFetch, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataBytes+1))
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %s", errClientFetch, err)
	}
	if len(body) > maxMetadataBytes {
		return nil, 0, errNoClient
	}
	client, err := clientFromMetadata(id, body)
	if err != nil {
		return nil, 0, err
	}
	return client, metadataTTL(resp.Header.Get("Cache-Control")), nil
}

// clientFromMetadata validates a fetched document against the URL it came from.
func clientFromMetadata(id string, body []byte) (*oauthClient, error) {
	var doc struct {
		ClientID     string   `json:"client_id"`
		ClientName   string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
		AuthMethod   string   `json:"token_endpoint_auth_method"`
		ClientSecret string   `json:"client_secret"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, errNoClient
	}
	// The document must claim the very URL it was served from, or any site
	// could point at someone else's document.
	if doc.ClientID != id {
		return nil, errNoClient
	}
	// Public clients only: no shared secrets.
	if doc.ClientSecret != "" || (doc.AuthMethod != "" && doc.AuthMethod != "none") {
		return nil, errNoClient
	}
	if len(doc.RedirectURIs) == 0 || len(doc.RedirectURIs) > maxRedirectURIs {
		return nil, errNoClient
	}
	for _, u := range doc.RedirectURIs {
		if !validRedirectURI(u) {
			return nil, errNoClient
		}
	}
	u, _ := url.Parse(id)
	name := cleanClientName(doc.ClientName)
	if name == "" {
		name = u.Host
	}
	return &oauthClient{ID: id, Name: name, Origin: u.Host, RedirectURIs: doc.RedirectURIs}, nil
}

// metadataTTL honors Cache-Control max-age, bounded so a client's change of
// redirect URIs takes effect promptly and a hostile value cannot pin the cache.
func metadataTTL(cacheControl string) time.Duration {
	ttl := metadataDefaultTTL
	for _, d := range strings.Split(cacheControl, ",") {
		d = strings.TrimSpace(strings.ToLower(d))
		if d == "no-store" || d == "no-cache" {
			return metadataMinTTL
		}
		if v, ok := strings.CutPrefix(d, "max-age="); ok {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				ttl = time.Duration(n) * time.Second
			}
		}
	}
	return min(max(ttl, metadataMinTTL), metadataMaxTTL)
}

/* ------------------------------------------------------------------ SSRF */

var errBlockedAddress = errors.New("address is not publicly routable")

var cgnat = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

// publicIP reports whether ip is an ordinary internet address. Loopback,
// private, link-local (including the cloud metadata address), multicast,
// unspecified and carrier-grade NAT ranges are not.
func publicIP(ip net.IP) bool {
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	if v4 := ip.To4(); v4 != nil && cgnat.Contains(v4) {
		return false
	}
	return true
}

// safeHTTPClient dials only public addresses. The check runs after DNS
// resolution, on the address actually being connected to.
var safeHTTPClient = &http.Client{
	Timeout: metadataTimeout,
	Transport: &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout: metadataTimeout,
			Control: func(network, address string, _ syscall.RawConn) error {
				host, _, err := net.SplitHostPort(address)
				if err != nil || !publicIP(net.ParseIP(host)) {
					return errBlockedAddress
				}
				return nil
			},
		}).DialContext,
		TLSHandshakeTimeout:   metadataTimeout,
		ResponseHeaderTimeout: metadataTimeout,
		DisableKeepAlives:     true,
	},
	// A document that redirects is not the document at its client_id.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}
