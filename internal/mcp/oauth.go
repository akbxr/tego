package mcp

// A login for remote MCP servers, as the MCP authorization spec has it: a
// server that answers 401 names its authorization server (RFC 9728), whose
// metadata (RFC 8414, or OpenID's) gives the endpoints; the user signs in
// in the browser (authorization code with PKCE, a loopback redirect), and
// the token goes with every request to the server and is refreshed when it
// ends. Tokens are kept in <home>/mcp-auth.json by the server's URL.
//
// The client tego signs in as is, in order: the one mcp.json names for the
// server ("oauth": {"client_id": …}); one registered then and there where
// the authorization server registers clients (RFC 7591), as "tego"; and
// where it takes a client ID metadata document instead, DefaultClientID.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// DefaultClientID is the client ID metadata document tego signs in with
// where a server takes only those: Claude Code's. tego has none of its own
// (it would have to be served from a public URL), so the consent screen
// names Claude Code, as GitHub's names OpenCode for the Copilot login.
// "oauth": {"client_id": …} in mcp.json names another.
const DefaultClientID = "https://claude.ai/oauth/claude-code-client-metadata"

// OAuthConfig is a server's "oauth" in mcp.json; all of it optional.
type OAuthConfig struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	Scope        string `json:"scope"`
}

// oauthToken is what is kept of a login.
type oauthToken struct {
	Access        string `json:"access"`
	Refresh       string `json:"refresh,omitempty"`
	Expires       int64  `json:"expires,omitempty"` // unix seconds; 0 = not told
	ClientID      string `json:"client_id"`
	ClientSecret  string `json:"client_secret,omitempty"`
	TokenEndpoint string `json:"token_endpoint"`
	Resource      string `json:"resource,omitempty"`
	Scope         string `json:"scope,omitempty"`
}

// oauthHTTP talks to authorization servers (httpClient has no timeout).
var oauthHTTP = &http.Client{Timeout: 30 * time.Second}

// ErrNoLogin: the server did not ask for one.
var ErrNoLogin = errors.New("the server answers without a login")

func tokenFile(home string) string { return filepath.Join(home, "mcp-auth.json") }

func readTokens(home string) map[string]*oauthToken {
	out := map[string]*oauthToken{}
	if home == "" {
		return out
	}
	data, err := os.ReadFile(tokenFile(home))
	if err != nil {
		return out
	}
	_ = json.Unmarshal(data, &out)
	return out
}

func writeTokens(home string, m map[string]*oauthToken) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(home, ".mcp-auth-*")
	if err != nil {
		return err
	}
	_ = tmp.Chmod(0o600)
	_, werr := tmp.Write(data)
	if cerr := tmp.Close(); werr != nil || cerr != nil {
		os.Remove(tmp.Name())
		return errors.Join(werr, cerr)
	}
	return os.Rename(tmp.Name(), tokenFile(home))
}

// lockTokens holds the token file against other tegos while do changes it:
// a refresh token is good once, and two refreshing at once would leave one
// with a dead one.
func lockTokens(home string, do func() error) error {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(home, "mcp-auth.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return do()
	}
	defer f.Close()
	for syscall.Flock(int(f.Fd()), syscall.LOCK_EX) == syscall.EINTR {
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return do()
}

// LoggedIn reports whether a login for cfg's server is kept in home.
func LoggedIn(home string, cfg ServerConfig) bool {
	return cfg.URL != "" && readTokens(home)[cfg.URL] != nil
}

// Logout forgets the login for cfg's server; false when there was none.
func Logout(home string, cfg ServerConfig) (bool, error) {
	had := false
	err := lockTokens(home, func() error {
		m := readTokens(home)
		if _, had = m[cfg.URL]; !had {
			return nil
		}
		delete(m, cfg.URL)
		return writeTokens(home, m)
	})
	return had, err
}

// bearer is the access token to send to the server at serverURL, refreshed
// when it is about to end; "" without a login. stale, when set, is a token
// the server just refused: another is returned, or none.
func bearer(ctx context.Context, home, serverURL, stale string) (string, error) {
	if home == "" || serverURL == "" {
		return "", nil
	}
	t := readTokens(home)[serverURL]
	if t == nil {
		return "", nil
	}
	fresh := func(t *oauthToken) bool {
		return t.Access != stale && (t.Expires == 0 || time.Now().Unix() < t.Expires-60)
	}
	if fresh(t) {
		return t.Access, nil
	}
	var access string
	err := lockTokens(home, func() error {
		m := readTokens(home)
		t := m[serverURL]
		switch {
		case t == nil:
			return nil
		case fresh(t): // another tego refreshed it meanwhile
			access = t.Access
			return nil
		case t.Refresh == "":
			return errors.New("the login has ended")
		}
		form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {t.Refresh}, "client_id": {t.ClientID}}
		if t.Resource != "" {
			form.Set("resource", t.Resource)
		}
		nt, err := tokenRequest(ctx, t.TokenEndpoint, form, t.ClientSecret)
		if err != nil {
			return fmt.Errorf("the login could not be renewed: %w", err)
		}
		if nt.Refresh == "" {
			nt.Refresh = t.Refresh // not rotated
		}
		if nt.Scope == "" {
			nt.Scope = t.Scope
		}
		nt.ClientID, nt.ClientSecret, nt.TokenEndpoint, nt.Resource = t.ClientID, t.ClientSecret, t.TokenEndpoint, t.Resource
		m[serverURL] = nt
		access = nt.Access
		return writeTokens(home, m)
	})
	return access, err
}

// tokenRequest posts form to a token endpoint.
func tokenRequest(ctx context.Context, endpoint string, form url.Values, secret string) (*oauthToken, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if secret != "" {
		req.SetBasicAuth(url.QueryEscape(form.Get("client_id")), url.QueryEscape(secret))
	}
	resp, err := oauthHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var r struct {
		Access    string  `json:"access_token"`
		Refresh   string  `json:"refresh_token"`
		ExpiresIn float64 `json:"expires_in"`
		Scope     string  `json:"scope"`
		Error     string  `json:"error"`
		Desc      string  `json:"error_description"`
	}
	_ = json.Unmarshal(body, &r)
	switch {
	case r.Error != "":
		return nil, fmt.Errorf("%s%s", r.Error, bodySuffix(r.Desc))
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return nil, fmt.Errorf("HTTP %d%s", resp.StatusCode, bodySuffix(string(body)))
	case r.Access == "":
		return nil, errors.New("the token endpoint gave no access token")
	}
	t := &oauthToken{Access: r.Access, Refresh: r.Refresh, Scope: r.Scope}
	if r.ExpiresIn > 0 {
		t.Expires = time.Now().Unix() + int64(r.ExpiresIn)
	}
	return t, nil
}

// authServer is where to sign in for an MCP server.
type authServer struct {
	Resource      string   // what the token is for
	Scopes        []string // asked for
	Issuer        string
	Authorize     string
	Token         string
	Register      string // "": it registers no clients
	ClientIDDocs  bool   // it takes a client ID metadata document
	ChallengeS256 bool
}

// challenge is what a 401's WWW-Authenticate says.
func challenge(h http.Header) (resourceMetadata, scope string) {
	for _, v := range h.Values("WWW-Authenticate") {
		resourceMetadata = cmp(resourceMetadata, authParam(v, "resource_metadata"))
		scope = cmp(scope, authParam(v, "scope"))
	}
	return
}

func cmp(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// authParam is the value of name in a WWW-Authenticate header.
func authParam(h, name string) string {
	for rest := h; ; {
		i := strings.Index(rest, name+"=")
		if i < 0 {
			return ""
		}
		if i > 0 && rest[i-1] != ' ' && rest[i-1] != ',' {
			rest = rest[i+len(name):]
			continue
		}
		v := rest[i+len(name)+1:]
		if strings.HasPrefix(v, `"`) {
			if j := strings.IndexByte(v[1:], '"'); j >= 0 {
				return v[1 : 1+j]
			}
			return ""
		}
		if j := strings.IndexAny(v, ", "); j >= 0 {
			return v[:j]
		}
		return v
	}
}

func getJSON(ctx context.Context, u string, into any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := oauthHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(into)
}

// wellKnown are the URLs of the well-known document name for u: with u's
// path after it (RFC 8414), and without.
func wellKnown(u *url.URL, name string) []string {
	origin := u.Scheme + "://" + u.Host
	out := []string{}
	if p := strings.TrimSuffix(u.Path, "/"); p != "" {
		out = append(out, origin+"/.well-known/"+name+p)
	}
	return append(out, origin+"/.well-known/"+name)
}

// discoverAuth asks the server at cfg.URL, without a login, where to sign
// in: ErrNoLogin when it answers anyway.
func discoverAuth(ctx context.Context, cfg ServerConfig) (*authServer, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("the server's url %q is not one", cfg.URL)
	}
	probe := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"tego","version":"1"}}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.URL, strings.NewReader(probe))
	if err != nil {
		return nil, err
	}
	for k, v := range cfg.Headers {
		if !strings.EqualFold(k, "Authorization") {
			req.Header.Set(k, v)
		}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := oauthHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		return nil, ErrNoLogin
	}
	metaURL, scope := challenge(resp.Header)

	a := &authServer{Resource: cfg.URL}
	var prm struct {
		Resource string   `json:"resource"`
		Servers  []string `json:"authorization_servers"`
		Scopes   []string `json:"scopes_supported"`
	}
	candidates := wellKnown(u, "oauth-protected-resource")
	if metaURL != "" {
		candidates = append([]string{metaURL}, candidates...)
	}
	for _, c := range candidates {
		if getJSON(ctx, c, &prm) == nil && len(prm.Servers) > 0 {
			break
		}
	}
	issuer := u.Scheme + "://" + u.Host // before RFC 9728: the server's own origin
	if len(prm.Servers) > 0 {
		issuer = prm.Servers[0]
	}
	if prm.Resource != "" {
		a.Resource = prm.Resource
	}
	switch {
	case cfg.OAuth.Scope != "":
		a.Scopes = strings.Fields(cfg.OAuth.Scope)
	case scope != "":
		a.Scopes = strings.Fields(scope)
	default:
		a.Scopes = prm.Scopes
	}

	iu, err := url.Parse(issuer)
	if err != nil || iu.Host == "" {
		return nil, fmt.Errorf("the authorization server %q is not a url", issuer)
	}
	var meta struct {
		Issuer    string   `json:"issuer"`
		Authorize string   `json:"authorization_endpoint"`
		Token     string   `json:"token_endpoint"`
		Register  string   `json:"registration_endpoint"`
		Methods   []string `json:"code_challenge_methods_supported"`
		Docs      bool     `json:"client_id_metadata_document_supported"`
	}
	urls := append(wellKnown(iu, "oauth-authorization-server"), wellKnown(iu, "openid-configuration")...)
	if p := strings.TrimSuffix(iu.Path, "/"); p != "" {
		urls = append(urls, iu.Scheme+"://"+iu.Host+p+"/.well-known/openid-configuration")
	}
	found := false
	for _, c := range urls {
		if getJSON(ctx, c, &meta) == nil && meta.Authorize != "" && meta.Token != "" {
			found = true
			break
		}
	}
	a.Issuer = issuer
	if !found {
		if len(prm.Servers) > 0 {
			return nil, fmt.Errorf("the authorization server %s publishes no metadata", issuer)
		}
		if resp.StatusCode != http.StatusUnauthorized {
			return nil, fmt.Errorf("the server answered HTTP %d and names no authorization server", resp.StatusCode)
		}
		// The first MCP authorization spec: fixed paths on the server's origin.
		a.Authorize, a.Token, a.Register, a.ChallengeS256 = issuer+"/authorize", issuer+"/token", issuer+"/register", true
		return a, nil
	}
	a.Authorize, a.Token, a.Register, a.ClientIDDocs = meta.Authorize, meta.Token, meta.Register, meta.Docs
	a.ChallengeS256 = len(meta.Methods) == 0
	for _, m := range meta.Methods {
		a.ChallengeS256 = a.ChallengeS256 || m == "S256"
	}
	if !a.ChallengeS256 {
		return nil, fmt.Errorf("the authorization server %s does not take PKCE with S256", issuer)
	}
	return a, nil
}

// client is who tego signs in as at a: mcp.json's, one registered now for
// redirect, or DefaultClientID. how says which, for the user.
func (a *authServer) client(ctx context.Context, cfg ServerConfig, redirect string) (id, secret, how string, err error) {
	if cfg.OAuth.ClientID != "" {
		return cfg.OAuth.ClientID, cfg.OAuth.ClientSecret, "the client in mcp.json", nil
	}
	var regErr error
	if a.Register != "" {
		body, _ := json.Marshal(map[string]any{
			"client_name": "tego", "redirect_uris": []string{redirect},
			"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
			"token_endpoint_auth_method": "none", "application_type": "native",
		})
		req, rerr := http.NewRequestWithContext(ctx, http.MethodPost, a.Register, bytes.NewReader(body))
		if rerr != nil {
			return "", "", "", rerr
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		resp, rerr := oauthHTTP.Do(req)
		if rerr == nil {
			defer resp.Body.Close()
			var r struct {
				ID     string `json:"client_id"`
				Secret string `json:"client_secret"`
			}
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			if json.Unmarshal(raw, &r) == nil && r.ID != "" && resp.StatusCode < 300 {
				return r.ID, r.Secret, "registered as tego", nil
			}
			rerr = fmt.Errorf("HTTP %d%s", resp.StatusCode, bodySuffix(string(raw)))
		}
		regErr = fmt.Errorf("registering tego as a client failed: %w", rerr)
	}
	if a.ClientIDDocs {
		return DefaultClientID, "", "as Claude Code (tego has no client document of its own)", nil
	}
	if regErr != nil {
		return "", "", "", regErr
	}
	return "", "", "", fmt.Errorf(`%s registers no clients: name one with "oauth": {"client_id": …} for the server in mcp.json`, a.Issuer)
}

func randomURL(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// LoginOptions are what Login needs of its caller.
type LoginOptions struct {
	Home string
	Open func(url string)                 // shows the sign-in page; nil: the URL is only said
	Say  func(format string, args ...any) // tells the user what goes on
	// Wait is how long the sign-in may take; 0 = 5 minutes.
	Wait time.Duration
}

// Login signs in to cfg's server in the browser and keeps the token.
func Login(ctx context.Context, cfg ServerConfig, o LoginOptions) error {
	if o.Say == nil {
		o.Say = func(string, ...any) {}
	}
	if cfg.URL == "" {
		return fmt.Errorf("%s is a local server (no url): it has no login", cfg.Name)
	}
	if o.Home == "" {
		return errors.New("no home to keep the login in")
	}
	a, err := discoverAuth(ctx, cfg)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer ln.Close()
	redirect := fmt.Sprintf("http://127.0.0.1:%d/callback", ln.Addr().(*net.TCPAddr).Port)
	id, secret, how, err := a.client(ctx, cfg, redirect)
	if err != nil {
		return err
	}

	verifier, state := randomURL(48), randomURL(16)
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type": {"code"}, "client_id": {id}, "redirect_uri": {redirect}, "state": {state},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
		"resource": {a.Resource},
	}
	if len(a.Scopes) > 0 {
		q.Set("scope", strings.Join(a.Scopes, " "))
	}
	sep := "?"
	if strings.Contains(a.Authorize, "?") {
		sep = "&"
	}
	authURL := a.Authorize + sep + q.Encode()

	type result struct {
		code string
		err  error
	}
	got := make(chan result, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		v := r.URL.Query()
		res := result{code: v.Get("code")}
		switch {
		case v.Get("error") != "":
			res.err = fmt.Errorf("%s%s", v.Get("error"), bodySuffix(v.Get("error_description")))
		case v.Get("state") != state:
			res.err = errors.New("the answer is not to this sign-in (state differs)")
		case res.code == "":
			res.err = errors.New("the answer carries no code")
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if res.err != nil {
			fmt.Fprintf(w, "<p>The sign-in for tego failed: %s</p>", htmlEscape(res.err.Error()))
		} else {
			fmt.Fprintf(w, "<p>Signed in to %s for tego. You can close this tab.</p>", htmlEscape(cfg.Name))
		}
		select {
		case got <- res:
		default:
		}
	})}
	go srv.Serve(ln)
	defer srv.Close()

	o.Say("signing in to %s at %s, %s", cfg.Name, a.Issuer, how)
	o.Say("if no browser opens, open: %s", authURL)
	if o.Open != nil {
		o.Open(authURL)
	}
	wait := o.Wait
	if wait <= 0 {
		wait = 5 * time.Minute
	}
	var res result
	select {
	case res = <-got:
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(wait):
		return fmt.Errorf("no sign-in within %s", wait)
	}
	if res.err != nil {
		return res.err
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {res.code}, "redirect_uri": {redirect},
		"client_id": {id}, "code_verifier": {verifier}, "resource": {a.Resource}}
	t, err := tokenRequest(ctx, a.Token, form, secret)
	if err != nil {
		return fmt.Errorf("the code was refused: %w", err)
	}
	t.ClientID, t.ClientSecret, t.TokenEndpoint, t.Resource = id, secret, a.Token, a.Resource
	return lockTokens(o.Home, func() error {
		m := readTokens(o.Home)
		m[cfg.URL] = t
		return writeTokens(o.Home, m)
	})
}

func htmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}
