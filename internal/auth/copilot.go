package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/akbxr/tego/internal/llm"
)

// GitHub Copilot login: GitHub's device flow. The user opens a page on
// github.com and types a short code there; tego asks GitHub for the token
// meanwhile. The token is a GitHub one that neither expires nor is
// exchanged: it is the bearer of every request to the Copilot API.
const (
	CopilotProvider = llm.CopilotKind

	// copilotClientID is the OAuth app the login runs as. tego has none
	// registered with GitHub, and Copilot's API serves only the apps
	// GitHub lets in, so this is OpenCode's, as omp uses it: it asks for
	// read:user and nothing of the user's repositories.
	copilotClientID = "Ov23li8tweQw6odWQebz"
	copilotScope    = "read:user"
)

// copilotPollMargin is waited on top of the interval GitHub names between
// polls: a clock that runs a little fast is told to slow down otherwise.
const copilotPollMargin = 3 * time.Second

// Where the device flow talks to, and its timer (variables for tests).
var (
	copilotGitHub    = "https://github.com"
	copilotGitHubAPI = "" // llm's default: api.github.com
	copilotAfter     = time.After
)

type copilotDevice struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	Interval        int    `json:"interval"`
	ExpiresIn       int    `json:"expires_in"`
}

type copilotToken struct {
	AccessToken string `json:"access_token"`
	Error       string `json:"error"`
	Description string `json:"error_description"`
	Interval    int    `json:"interval"`
}

// githubForm posts a form to github.com and decodes the JSON it answers
// with (errors of the device flow come with status 200).
func githubForm(ctx context.Context, endpoint string, form url.Values, out any) error {
	ctx, cancel := context.WithTimeout(ctx, tokenRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "tego/"+llm.ClientVersion)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("bad response: %w", err)
	}
	return nil
}

// loginCopilot runs the device flow and stores the account.
func loginCopilot(ctx context.Context, s *Store, out io.Writer) error {
	var dev copilotDevice
	if err := githubForm(ctx, copilotGitHub+"/login/device/code", url.Values{"client_id": {copilotClientID}, "scope": {copilotScope}}, &dev); err != nil {
		return fmt.Errorf("auth: %s login: asking GitHub for a code: %w", CopilotProvider, err)
	}
	if dev.DeviceCode == "" || dev.UserCode == "" || dev.VerificationURI == "" {
		return fmt.Errorf("auth: %s login: GitHub gave no code", CopilotProvider)
	}
	fmt.Fprintf(out, "Open this page and enter the code to log in:\n\n  %s\n  code: %s\n\n", dev.VerificationURI, dev.UserCode)
	fmt.Fprintln(out, "GitHub asks to authorize \"OpenCode\": tego logs in as that app, which may use Copilot. Waiting for you there…")
	openBrowser(dev.VerificationURI)

	token, err := pollCopilot(ctx, dev)
	if err != nil {
		return fmt.Errorf("auth: %s login: %w", CopilotProvider, err)
	}
	cred, plan, err := copilotCredential(ctx, token)
	if err != nil {
		return fmt.Errorf("auth: %s login: %w", CopilotProvider, err)
	}
	stored, replaced, err := s.Add(CopilotProvider, cred)
	if err != nil {
		return err
	}
	n := len(s.Accounts(CopilotProvider))
	what := ""
	if plan != "" {
		what = ", plan " + plan
	}
	if replaced {
		fmt.Fprintf(out, "Logged in to %s as %s%s (updated existing account; %d account(s)).\n", CopilotProvider, stored.Label(), what, n)
	} else {
		fmt.Fprintf(out, "Logged in to %s as %s%s (%d account(s)).\n", CopilotProvider, stored.Label(), what, n)
	}
	return nil
}

// pollCopilot asks GitHub for the token until the user has entered the
// code, refused, or the code expired.
func pollCopilot(ctx context.Context, dev copilotDevice) (string, error) {
	interval := max(time.Duration(dev.Interval)*time.Second, time.Second)
	life := time.Duration(dev.ExpiresIn) * time.Second
	if life <= 0 {
		life = 15 * time.Minute
	}
	deadline := time.Now().Add(life)
	for {
		wait := interval + copilotPollMargin
		if time.Now().Add(wait).After(deadline) {
			return "", errors.New("the code expired before it was entered; run the login again")
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-copilotAfter(wait):
		}
		var tok copilotToken
		err := githubForm(ctx, copilotGitHub+"/login/oauth/access_token", url.Values{
			"client_id":   {copilotClientID},
			"device_code": {dev.DeviceCode},
			"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		}, &tok)
		switch {
		case ctx.Err() != nil:
			return "", ctx.Err()
		case err != nil:
			continue // a request that failed: the next poll asks again, until the code expires
		case tok.AccessToken != "":
			return tok.AccessToken, nil
		}
		switch tok.Error {
		case "authorization_pending":
		case "slow_down":
			if tok.Interval > 0 {
				interval = time.Duration(tok.Interval) * time.Second
			} else {
				interval += 5 * time.Second
			}
		case "expired_token":
			return "", errors.New("the code expired before it was entered; run the login again")
		case "access_denied":
			return "", errors.New("the authorization was refused on GitHub")
		default:
			return "", fmt.Errorf("GitHub answered %q: %s", tok.Error, tok.Description)
		}
	}
}

// copilotCredential checks that token's account may use Copilot and makes
// its credential: the GitHub login as the account's name, and the API host
// of its plan. plan is the plan's name, for the message.
func copilotCredential(ctx context.Context, token string) (cred Credential, plan string, err error) {
	a, err := llm.FetchCopilotAccount(ctx, copilotGitHubAPI, token)
	var ue *llm.UsageError
	switch {
	case errors.As(err, &ue) && (ue.Status == http.StatusForbidden || ue.Status == http.StatusNotFound):
		return Credential{}, "", fmt.Errorf("this GitHub account has no Copilot access (%v)", err)
	case err != nil:
		return Credential{}, "", fmt.Errorf("reading the account's Copilot access: %w", err)
	case a.ChatEnabled != nil && !*a.ChatEnabled && a.CanSignUp:
		return Credential{}, "", errors.New("this GitHub account is not signed up for Copilot; Copilot Free is at https://github.com/features/copilot/plans")
	case a.ChatEnabled != nil && !*a.ChatEnabled:
		return Credential{}, "", errors.New("this GitHub account has no Copilot access: it needs a Copilot plan, or a seat from an organization")
	case a.Login == "":
		return Credential{}, "", errors.New("GitHub did not say whose account this is")
	}
	return Credential{Type: "oauth", Access: token, Email: a.Login, Endpoint: a.Endpoint}, a.Plan, nil
}
