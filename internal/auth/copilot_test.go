package auth

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeGitHub is github.com and api.github.com for the device flow: the
// token comes on the poll numbered ready, after answers that say to wait.
type fakeGitHub struct {
	*httptest.Server
	polls   atomic.Int32
	ready   int32
	refuse  string // the error of the poll numbered ready, instead of a token
	user    string // the body of /copilot_internal/user
	userErr int    // its status, when not 200
	forms   []string
	opened  []string        // what the login showed in the browser
	waits   []time.Duration // the waits between its polls
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	g := &fakeGitHub{ready: 3, user: `{"login":"octo","copilot_plan":"individual","chat_enabled":true,
		"endpoints":{"api":"https://api.individual.githubcopilot.com/"}}`}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login/device/code":
			body, _ := io.ReadAll(r.Body)
			g.forms = append(g.forms, string(body))
			io.WriteString(w, `{"device_code":"dev-1","user_code":"ABCD-1234","verification_uri":"https://github.com/login/device","interval":5,"expires_in":900}`)
		case "/login/oauth/access_token":
			body, _ := io.ReadAll(r.Body)
			g.forms = append(g.forms, string(body))
			switch n := g.polls.Add(1); {
			case n == 2:
				io.WriteString(w, `{"error":"slow_down","error_description":"too fast","interval":7}`)
			case n < g.ready:
				io.WriteString(w, `{"error":"authorization_pending"}`)
			case g.refuse != "":
				io.WriteString(w, `{"error":"`+g.refuse+`","error_description":"no"}`)
			default:
				io.WriteString(w, `{"access_token":"gho_token","token_type":"bearer","scope":"read:user"}`)
			}
		case "/copilot_internal/user":
			if r.Header.Get("Authorization") != "Bearer gho_token" || r.Header.Get("X-GitHub-Api-Version") == "" {
				http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
				return
			}
			if g.userErr != 0 {
				w.WriteHeader(g.userErr)
				io.WriteString(w, `{"message":"Not Found"}`)
				return
			}
			io.WriteString(w, g.user)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(g.Close)
	oldHub, oldAPI, oldAfter, oldOpen := copilotGitHub, copilotGitHubAPI, copilotAfter, openBrowser
	copilotGitHub, copilotGitHubAPI = g.URL, g.URL
	openBrowser = func(u string) { g.opened = append(g.opened, u) }
	// The waits between polls, taken down and cut to nothing.
	copilotAfter = func(d time.Duration) <-chan time.Time {
		g.waits = append(g.waits, d)
		return time.After(time.Millisecond)
	}
	t.Cleanup(func() { copilotGitHub, copilotGitHubAPI, copilotAfter, openBrowser = oldHub, oldAPI, oldAfter, oldOpen })
	return g
}

// The device flow: a code to enter on github.com, polls that wait while
// GitHub says to, and an account stored under its GitHub login with the
// API host of its plan. The token neither expires nor is refreshed.
func TestCopilotLogin(t *testing.T) {
	g := newFakeGitHub(t)
	s, err := Open(filepath.Join(t.TempDir(), "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Login(context.Background(), s, CopilotProvider, nil, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"https://github.com/login/device", "code: ABCD-1234", `authorize "OpenCode"`, "Logged in to github-copilot as octo, plan individual (1 account(s))."} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if len(g.opened) != 1 || g.opened[0] != "https://github.com/login/device" {
		t.Errorf("opened %q", g.opened)
	}
	if len(g.forms) != 4 || g.forms[0] != "client_id="+copilotClientID+"&scope=read%3Auser" ||
		!strings.Contains(g.forms[1], "device_code=dev-1") || !strings.Contains(g.forms[1], "grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Adevice_code") {
		t.Errorf("forms %q", g.forms)
	}
	// GitHub's interval and the margin; its longer one after slow_down.
	if w := g.waits; len(w) != 3 || w[0] != 8*time.Second || w[1] != 8*time.Second || w[2] != 10*time.Second {
		t.Errorf("waited %v, want 8s, 8s and 10s after slow_down", w)
	}
	accts := s.Accounts(CopilotProvider)
	if len(accts) != 1 || accts[0].Type != "oauth" || accts[0].Access != "gho_token" || accts[0].Email != "octo" ||
		accts[0].Endpoint != "https://api.individual.githubcopilot.com" || accts[0].Expires != 0 || accts[0].Refresh != "" {
		t.Fatalf("stored %+v", accts)
	}
	if tok, err := s.TokenSource(CopilotProvider, accts[0].ID).Token(context.Background()); err != nil || tok != "gho_token" {
		t.Fatalf("token %q, %v", tok, err)
	}

	// The same account again replaces it.
	g.polls.Store(0)
	out.Reset()
	if err := Login(context.Background(), s, CopilotProvider, nil, &out); err != nil {
		t.Fatal(err)
	}
	if n := len(s.Accounts(CopilotProvider)); n != 1 || !strings.Contains(out.String(), "updated existing account") {
		t.Fatalf("%d accounts after a second login:\n%s", n, out.String())
	}
}

func TestCopilotLoginRefusals(t *testing.T) {
	for _, c := range []struct {
		name, refuse, user string
		userErr            int
		want               string
	}{
		{name: "denied on GitHub", refuse: "access_denied", want: "the authorization was refused on GitHub"},
		{name: "code expired", refuse: "expired_token", want: "the code expired before it was entered"},
		{name: "no Copilot", user: `{"login":"octo","chat_enabled":false,"can_signup_for_limited":false}`, want: "has no Copilot access: it needs a Copilot plan"},
		{name: "may sign up", user: `{"login":"octo","chat_enabled":false,"can_signup_for_limited":true}`, want: "is not signed up for Copilot"},
		{name: "not found", userErr: http.StatusNotFound, want: "has no Copilot access (HTTP 404"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newFakeGitHub(t)
			g.ready, g.refuse, g.userErr = 1, c.refuse, c.userErr
			if c.user != "" {
				g.user = c.user
			}
			s, err := Open(filepath.Join(t.TempDir(), "auth.json"))
			if err != nil {
				t.Fatal(err)
			}
			err = Login(context.Background(), s, CopilotProvider, nil, io.Discard)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
			if n := len(s.Accounts(CopilotProvider)); n != 0 {
				t.Fatalf("%d accounts stored", n)
			}
		})
	}
}

// Cancelling (/login cancel, Ctrl+C) ends the wait at once.
func TestCopilotLoginCancel(t *testing.T) {
	g := newFakeGitHub(t)
	copilotAfter = time.After // the real 8 seconds, which the cancel cuts short
	s, err := Open(filepath.Join(t.TempDir(), "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	if err := Login(ctx, s, CopilotProvider, nil, io.Discard); !errors.Is(err, context.Canceled) || time.Since(start) > 5*time.Second {
		t.Fatalf("err = %v after %s", err, time.Since(start))
	}
	if g.polls.Load() != 0 {
		t.Fatalf("%d polls after the cancel", g.polls.Load())
	}
}
