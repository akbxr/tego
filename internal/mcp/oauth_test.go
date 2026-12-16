package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// oauthWorld is an MCP server at /mcp that wants a bearer token, and the
// authorization server it names at /as.
type oauthWorld struct {
	srv *httptest.Server

	mu         sync.Mutex
	register   bool // it registers clients
	clientDocs bool // it takes client ID metadata documents
	noMetadata bool // neither document is published: the first spec's fixed paths
	open       bool // the MCP server answers without a login
	valid      map[string]bool
	challenge  string
	authorized url.Values   // the last authorization request
	registered []string     // redirect URIs of the clients registered
	tokenForms []url.Values // the token requests
	issued     int
	bearers    []string // Authorization of the MCP requests
	failToken  bool
}

func newOAuthWorld(t *testing.T) *oauthWorld {
	w := &oauthWorld{register: true, valid: map[string]bool{}}
	mux := http.NewServeMux()
	as := "/as"
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(rw http.ResponseWriter, r *http.Request) {
		if w.noMetadata {
			http.NotFound(rw, r)
			return
		}
		json.NewEncoder(rw).Encode(map[string]any{"resource": w.srv.URL + "/mcp", "authorization_servers": []string{w.srv.URL + as}, "scopes_supported": []string{"all"}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server/as", func(rw http.ResponseWriter, r *http.Request) {
		if w.noMetadata {
			http.NotFound(rw, r)
			return
		}
		meta := map[string]any{"issuer": w.srv.URL + as, "authorization_endpoint": w.srv.URL + as + "/authorize", "token_endpoint": w.srv.URL + as + "/token",
			"code_challenge_methods_supported": []string{"S256"}, "client_id_metadata_document_supported": w.clientDocs}
		if w.register {
			meta["registration_endpoint"] = w.srv.URL + as + "/register"
		}
		json.NewEncoder(rw).Encode(meta)
	})
	register := func(rw http.ResponseWriter, r *http.Request) {
		var body struct {
			Name      string   `json:"client_name"`
			Redirects []string `json:"redirect_uris"`
			Auth      string   `json:"token_endpoint_auth_method"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		if body.Name != "tego" || len(body.Redirects) != 1 || body.Auth != "none" {
			http.Error(rw, "bad registration", http.StatusBadRequest)
			return
		}
		w.mu.Lock()
		w.registered = append(w.registered, body.Redirects[0])
		id := fmt.Sprintf("reg-%d", len(w.registered))
		w.mu.Unlock()
		rw.WriteHeader(http.StatusCreated)
		json.NewEncoder(rw).Encode(map[string]any{"client_id": id})
	}
	authorize := func(rw http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.mu.Lock()
		w.authorized, w.challenge = q, q.Get("code_challenge")
		w.mu.Unlock()
		if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || q.Get("client_id") == "" {
			http.Error(rw, "bad request", http.StatusBadRequest)
			return
		}
		http.Redirect(rw, r, q.Get("redirect_uri")+"?code=code-1&state="+url.QueryEscape(q.Get("state")), http.StatusFound)
	}
	token := func(rw http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		w.mu.Lock()
		defer w.mu.Unlock()
		w.tokenForms = append(w.tokenForms, r.PostForm)
		rw.Header().Set("Content-Type", "application/json")
		fail := func(code string) {
			rw.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(rw).Encode(map[string]any{"error": code, "error_description": "no"})
		}
		if w.failToken {
			fail("invalid_grant")
			return
		}
		switch r.PostForm.Get("grant_type") {
		case "authorization_code":
			sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
			if r.PostForm.Get("code") != "code-1" || base64.RawURLEncoding.EncodeToString(sum[:]) != w.challenge ||
				r.PostForm.Get("client_id") != w.authorized.Get("client_id") || r.PostForm.Get("redirect_uri") != w.authorized.Get("redirect_uri") {
				fail("invalid_grant")
				return
			}
		case "refresh_token":
			if r.PostForm.Get("refresh_token") != fmt.Sprintf("rt-%d", w.issued) {
				fail("invalid_grant")
				return
			}
		default:
			fail("unsupported_grant_type")
			return
		}
		w.issued++
		at := fmt.Sprintf("at-%d", w.issued)
		w.valid = map[string]bool{at: true} // the one before ends
		json.NewEncoder(rw).Encode(map[string]any{"access_token": at, "refresh_token": fmt.Sprintf("rt-%d", w.issued), "expires_in": 3600, "token_type": "Bearer"})
	}
	mux.HandleFunc(as+"/register", register)
	mux.HandleFunc(as+"/authorize", authorize)
	mux.HandleFunc(as+"/token", token)
	mux.HandleFunc("/register", register) // the first spec's
	mux.HandleFunc("/authorize", authorize)
	mux.HandleFunc("/token", token)
	mux.HandleFunc("/mcp", func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			rw.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		auth := r.Header.Get("Authorization")
		w.mu.Lock()
		w.bearers = append(w.bearers, auth)
		ok := w.open || w.valid[strings.TrimPrefix(auth, "Bearer ")]
		w.mu.Unlock()
		if !ok {
			rw.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer error="invalid_token", resource_metadata="%s/.well-known/oauth-protected-resource/mcp", scope="read write"`, w.srv.URL))
			rw.WriteHeader(http.StatusUnauthorized)
			return
		}
		var m fakeMsg
		json.NewDecoder(r.Body).Decode(&m)
		rw.Header().Set("Content-Type", "application/json")
		reply := func(result any) {
			json.NewEncoder(rw).Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": result})
		}
		switch {
		case len(m.ID) == 0:
			rw.WriteHeader(http.StatusAccepted)
		case m.Method == "initialize":
			reply(map[string]any{"protocolVersion": legacyVersion, "capabilities": map[string]any{"tools": map[string]any{}}})
		case m.Method == "tools/list":
			reply(map[string]any{"tools": []any{map[string]any{"name": "draw", "description": "Draws", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}}}})
		case m.Method == "tools/call":
			reply(textResult("drawn"))
		default:
			json.NewEncoder(rw).Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "no such method"}})
		}
	})
	w.srv = httptest.NewServer(mux)
	t.Cleanup(w.srv.Close)
	return w
}

func (w *oauthWorld) cfg() ServerConfig {
	return ServerConfig{Name: "board", Type: "http", URL: w.srv.URL + "/mcp"}
}

// browse plays the user: it opens the sign-in page, which sends the browser
// back to tego with a code.
func browse(u string) {
	go func() {
		if resp, err := http.Get(u); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
}

func login(t *testing.T, w *oauthWorld, home string, cfg ServerConfig) (said string) {
	t.Helper()
	var b strings.Builder
	err := Login(context.Background(), cfg, LoginOptions{Home: home, Open: browse, Wait: 10 * time.Second,
		Say: func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }})
	if err != nil {
		t.Fatalf("Login: %v\n%s", err, b.String())
	}
	return b.String()
}

// A login in the browser, registered as tego; the token goes with the
// server's requests, and one the server no longer takes is renewed in the
// middle of a call.
func TestOAuthLoginConnectsAndRenews(t *testing.T) {
	w, home := newOAuthWorld(t), t.TempDir()
	cfg := w.cfg()

	// Without a login the server is told to need one.
	m := StartWith([]ServerConfig{cfg}, t.TempDir(), "", Options{Home: home})
	m.Wait(10 * time.Second)
	if st := m.Status()[0]; st.State != StateFailed || st.Err != `needs a login: /mcp login board (or "headers" in mcp.json)` {
		t.Fatalf("without a login: %+v", st)
	}
	if LoggedIn(home, cfg) {
		t.Fatal("logged in before a login")
	}

	said := login(t, w, home, cfg)
	if !strings.Contains(said, "signing in to board at "+w.srv.URL+"/as, registered as tego") || !strings.Contains(said, "if no browser opens, open: "+w.srv.URL+"/as/authorize?") {
		t.Fatalf("said:\n%s", said)
	}
	q := w.authorized
	redirect := q.Get("redirect_uri")
	if q.Get("client_id") != "reg-1" || q.Get("resource") != cfg.URL || q.Get("scope") != "read write" || len(q.Get("state")) < 16 ||
		!strings.HasPrefix(redirect, "http://127.0.0.1:") || !strings.HasSuffix(redirect, "/callback") || w.registered[0] != redirect {
		t.Fatalf("authorization request %v, registered for %v", q, w.registered)
	}
	if f := w.tokenForms[0]; f.Get("resource") != cfg.URL || len(f.Get("code_verifier")) < 43 {
		t.Fatalf("token request %v", f)
	}
	st, err := os.Stat(tokenFile(home))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("token file: %v, %v", st, err)
	}
	kept := readTokens(home)[cfg.URL]
	if kept == nil || kept.Access != "at-1" || kept.Refresh != "rt-1" || kept.ClientID != "reg-1" || kept.TokenEndpoint != w.srv.URL+"/as/token" ||
		kept.Resource != cfg.URL || kept.Expires < time.Now().Unix()+3000 || !LoggedIn(home, cfg) {
		t.Fatalf("kept %+v", kept)
	}

	// The server is connected anew with it.
	if !m.Reconnect("board") {
		t.Fatal("Reconnect")
	}
	m.Wait(10 * time.Second)
	defer m.Close()
	if st := m.Status()[0]; st.State != StateConnected || st.Tools != 1 {
		t.Fatalf("after the login: %+v", st)
	}
	tool := toolMap(m)["mcp__board__draw"]
	if got := call(t, tool, `{}`); got != "drawn" {
		t.Fatalf("call: %q", got)
	}

	// The server takes the token no more: renewed, and the call sent again.
	w.mu.Lock()
	w.valid = map[string]bool{}
	before := len(w.bearers)
	w.mu.Unlock()
	if got := call(t, tool, `{}`); got != "drawn" {
		t.Fatalf("call after the token ended: %q", got)
	}
	w.mu.Lock()
	sent := append([]string(nil), w.bearers[before:]...)
	refresh := w.tokenForms[len(w.tokenForms)-1]
	w.mu.Unlock()
	if len(sent) != 2 || sent[0] != "Bearer at-1" || sent[1] != "Bearer at-2" {
		t.Fatalf("the call's requests carried %q", sent)
	}
	if refresh.Get("grant_type") != "refresh_token" || refresh.Get("refresh_token") != "rt-1" || refresh.Get("client_id") != "reg-1" || refresh.Get("resource") != cfg.URL {
		t.Fatalf("refresh request %v", refresh)
	}
	if kept := readTokens(home)[cfg.URL]; kept.Access != "at-2" || kept.Refresh != "rt-2" || kept.ClientID != "reg-1" {
		t.Fatalf("kept after the renewal %+v", kept)
	}

	// Logged out, it needs a login again.
	if had, err := Logout(home, cfg); !had || err != nil || LoggedIn(home, cfg) {
		t.Fatalf("Logout: %v, %v", had, err)
	}
	if had, _ := Logout(home, cfg); had {
		t.Fatal("logged out twice")
	}
	m.Reconnect("board")
	m.Wait(10 * time.Second)
	if st := m.Status()[0]; st.State != StateFailed || !strings.Contains(st.Err, "needs a login") {
		t.Fatalf("after the logout: %+v", st)
	}
}

// A token that has ended is renewed before the server is asked anything;
// one that cannot be renewed says how to sign in again.
func TestOAuthRenewsBeforeConnecting(t *testing.T) {
	w, home := newOAuthWorld(t), t.TempDir()
	cfg := w.cfg()
	login(t, w, home, cfg)
	old := readTokens(home)
	old[cfg.URL].Expires = time.Now().Unix() - 10
	if err := writeTokens(home, old); err != nil {
		t.Fatal(err)
	}
	m := StartWith([]ServerConfig{cfg}, t.TempDir(), "", Options{Home: home})
	m.Wait(10 * time.Second)
	if st := m.Status()[0]; st.State != StateConnected {
		t.Fatalf("with an ended token: %+v", st)
	}
	m.Close()
	w.mu.Lock()
	for _, b := range w.bearers {
		if b == "Bearer at-1" {
			t.Errorf("the ended token was sent: %q", w.bearers)
		}
	}
	w.failToken = true
	w.mu.Unlock()

	old = readTokens(home)
	old[cfg.URL].Expires = time.Now().Unix() - 10
	_ = writeTokens(home, old)
	m = StartWith([]ServerConfig{cfg}, t.TempDir(), "", Options{Home: home})
	m.Wait(10 * time.Second)
	defer m.Close()
	if st := m.Status()[0]; st.State != StateFailed || !strings.Contains(st.Err, "the login could not be renewed: invalid_grant") || !strings.Contains(st.Err, "/mcp login board signs in again") {
		t.Fatalf("with a login that cannot be renewed: %+v", st)
	}
}

// Who tego signs in as: the client mcp.json names, else one registered,
// else the default client document, else an error that says what to set.
func TestOAuthClient(t *testing.T) {
	for name, c := range map[string]struct {
		set    func(w *oauthWorld, cfg *ServerConfig)
		client string
		said   string
		fails  string
	}{
		"registered": {func(*oauthWorld, *ServerConfig) {}, "reg-1", "registered as tego", ""},
		"mcp.json": {func(w *oauthWorld, cfg *ServerConfig) { cfg.OAuth = OAuthConfig{ClientID: "mine", Scope: "one two"} },
			"mine", "the client in mcp.json", ""},
		"client document": {func(w *oauthWorld, cfg *ServerConfig) { w.register, w.clientDocs = false, true },
			DefaultClientID, "as Claude Code", ""},
		"neither":        {func(w *oauthWorld, cfg *ServerConfig) { w.register = false }, "", "", `registers no clients: name one with "oauth"`},
		"the first spec": {func(w *oauthWorld, cfg *ServerConfig) { w.noMetadata = true }, "reg-1", "registered as tego", ""},
	} {
		w, home := newOAuthWorld(t), t.TempDir()
		cfg := w.cfg()
		c.set(w, &cfg)
		var said strings.Builder
		err := Login(context.Background(), cfg, LoginOptions{Home: home, Open: browse, Wait: 10 * time.Second,
			Say: func(f string, a ...any) { fmt.Fprintf(&said, f+"\n", a...) }})
		if c.fails != "" {
			if err == nil || !strings.Contains(err.Error(), c.fails) {
				t.Errorf("%s: err %v", name, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		kept := readTokens(home)[cfg.URL]
		if kept.ClientID != c.client || w.authorized.Get("client_id") != c.client || !strings.Contains(said.String(), c.said) {
			t.Errorf("%s: signed in as %q (asked as %q), said %q", name, kept.ClientID, w.authorized.Get("client_id"), said.String())
		}
		switch name {
		case "mcp.json":
			if w.authorized.Get("scope") != "one two" || len(w.registered) != 0 {
				t.Errorf("%s: scope %q, %d registered", name, w.authorized.Get("scope"), len(w.registered))
			}
		case "the first spec":
			if kept.TokenEndpoint != w.srv.URL+"/token" || !strings.HasPrefix(said.String(), "signing in to board at "+w.srv.URL+",") {
				t.Errorf("%s: token endpoint %q, said %q", name, kept.TokenEndpoint, said.String())
			}
		}
	}
}

// What can go wrong with a sign-in is said, and nothing is kept.
func TestOAuthLoginFails(t *testing.T) {
	w, home := newOAuthWorld(t), t.TempDir()
	cfg := w.cfg()
	back := func(query string) func(string) {
		return func(u string) {
			pu, _ := url.Parse(u)
			q := pu.Query()
			go http.Get(q.Get("redirect_uri") + "?" + strings.ReplaceAll(query, "STATE", url.QueryEscape(q.Get("state"))))
		}
	}
	for name, c := range map[string]struct {
		open func(string)
		want string
	}{
		"refused":       {back("error=access_denied&error_description=the+user+said+no&state=STATE"), "access_denied: the user said no"},
		"another state": {back("code=code-1&state=other"), "not to this sign-in"},
		"no code":       {back("state=STATE"), "no code"},
		"nobody came":   {func(string) {}, "no sign-in within"},
	} {
		err := Login(context.Background(), cfg, LoginOptions{Home: home, Open: c.open, Wait: 300 * time.Millisecond})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	w.mu.Lock()
	w.failToken = true
	w.mu.Unlock()
	if err := Login(context.Background(), cfg, LoginOptions{Home: home, Open: browse, Wait: 10 * time.Second}); err == nil || !strings.Contains(err.Error(), "the code was refused: invalid_grant") {
		t.Errorf("a refused code: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Login(ctx, cfg, LoginOptions{Home: home, Wait: time.Second}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	if LoggedIn(home, cfg) {
		t.Fatal("a failed sign-in was kept")
	}
	// A server that answers anyway has nothing to sign in to; a local one
	// has no login.
	w.mu.Lock()
	w.open = true
	w.mu.Unlock()
	if err := Login(context.Background(), cfg, LoginOptions{Home: home}); !errors.Is(err, ErrNoLogin) {
		t.Errorf("an open server: %v", err)
	}
	if err := Login(context.Background(), ServerConfig{Name: "local", Type: "stdio", Command: "x"}, LoginOptions{Home: home}); err == nil || !strings.Contains(err.Error(), "local server") {
		t.Errorf("a local server: %v", err)
	}
}

// A bearer mcp.json sets itself is left alone.
func TestOAuthLeavesConfiguredAuthorization(t *testing.T) {
	w, home := newOAuthWorld(t), t.TempDir()
	cfg := w.cfg()
	login(t, w, home, cfg)
	w.mu.Lock()
	w.valid["static"] = true
	w.bearers = nil
	w.mu.Unlock()
	cfg.Headers = map[string]string{"authorization": "Bearer static"}
	m := StartWith([]ServerConfig{cfg}, t.TempDir(), "", Options{Home: home})
	m.Wait(10 * time.Second)
	defer m.Close()
	if st := m.Status()[0]; st.State != StateConnected {
		t.Fatalf("%+v", st)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, b := range w.bearers {
		if b != "Bearer static" {
			t.Fatalf("requests carried %q", w.bearers)
		}
	}
}

func TestAuthParam(t *testing.T) {
	h := `Bearer error="invalid_token", resource_metadata="https://x.example/.well-known/oauth-protected-resource/mcp", scope="a b", realm=plain, xscope="no"`
	for name, want := range map[string]string{
		"resource_metadata": "https://x.example/.well-known/oauth-protected-resource/mcp",
		"scope":             "a b",
		"realm":             "plain",
		"error":             "invalid_token",
		"missing":           "",
	} {
		if got := authParam(h, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if got := authParam(`Bearer xscope="no"`, "scope"); got != "" {
		t.Errorf("scope within another name = %q", got)
	}
}

// The "oauth" of a server in mcp.json.
func TestOAuthConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BOARD_CLIENT", "from-env")
	if err := os.WriteFile(home+"/mcp.json", []byte(`{"mcpServers":{"board":{"url":"https://b.example/mcp","oauth":{"client_id":"${BOARD_CLIENT}","scope":"read"}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgs, err := LoadConfig(home, "")
	if err != nil || len(cfgs) != 1 || cfgs[0].OAuth.ClientID != "from-env" || cfgs[0].OAuth.Scope != "read" || cfgs[0].Type != "http" {
		t.Fatalf("%+v, %v", cfgs, err)
	}
}
