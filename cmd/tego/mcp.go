package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/akbxr/tego/internal/auth"
	"github.com/akbxr/tego/internal/config"
	"github.com/akbxr/tego/internal/mcp"
)

const mcpUsage = `usage: tego mcp                  the configured MCP servers
       tego mcp login <name>     sign in to a remote server in the browser (OAuth); the login is kept in mcp-auth.json
       tego mcp logout <name>    forget that login`

// cmdMCP is tego mcp: the configured servers, and the login of a remote one.
func cmdMCP(cfg *config.Config, args []string) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	servers, cfgErr := mcp.LoadConfig(cfg.Dir, cwd)
	find := func(name string) (mcp.ServerConfig, error) {
		for _, s := range servers {
			if s.Name == name {
				return s, nil
			}
		}
		return mcp.ServerConfig{}, errors.Join(fmt.Errorf("no MCP server %q in mcp.json", name), cfgErr)
	}
	switch {
	case len(args) == 0:
		if cfgErr != nil {
			fmt.Fprintln(os.Stderr, "mcp config:", cfgErr)
		}
		if len(servers) == 0 {
			fmt.Println("no MCP servers configured (mcpServers in ~/.tego/mcp.json, ./.mcp.json or ./.tego/mcp.json)")
			return nil
		}
		for _, s := range servers {
			what := s.URL
			if s.URL == "" {
				what = strings.TrimSpace(s.Command + " " + strings.Join(s.Args, " "))
			}
			var notes []string
			if s.Disabled {
				notes = append(notes, "disabled")
			}
			if !mcp.Trusted(cfg.Dir, s) {
				notes = append(notes, "not trusted (tego trust)")
			}
			if mcp.LoggedIn(cfg.Dir, s) {
				notes = append(notes, "logged in")
			}
			line := fmt.Sprintf("  %-24s %-5s %s", s.Name, s.Type, what)
			if len(notes) > 0 {
				line += "  (" + strings.Join(notes, ", ") + ")"
			}
			fmt.Println(line)
		}
		return nil
	case len(args) == 2 && args[0] == "login":
		s, err := find(args[1])
		if err != nil {
			return err
		}
		if !mcp.Trusted(cfg.Dir, s) {
			return fmt.Errorf("%s is from this project's %s, which is not trusted: tego trust first", s.Name, filepath.Base(s.Source))
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		err = mcp.Login(ctx, s, mcp.LoginOptions{Home: cfg.Dir, Open: auth.OpenBrowser,
			Say: func(format string, a ...any) { fmt.Printf(format+"\n", a...) }})
		if errors.Is(err, mcp.ErrNoLogin) {
			fmt.Printf("%s answers without a login: nothing to sign in to\n", s.Name)
			return nil
		}
		if err != nil {
			return fmt.Errorf("login to %s: %w", s.Name, err)
		}
		fmt.Printf("logged in to %s; running sessions take it with /mcp login %s or a /restart\n", s.Name, s.Name)
		return nil
	case len(args) == 2 && args[0] == "logout":
		s, err := find(args[1])
		if err != nil {
			return err
		}
		had, err := mcp.Logout(cfg.Dir, s)
		switch {
		case err != nil:
			return err
		case !had:
			fmt.Printf("no login kept for %s\n", s.Name)
		default:
			fmt.Printf("logged out of %s\n", s.Name)
		}
		return nil
	case args[0] == "-h" || args[0] == "--help" || args[0] == "help":
		fmt.Println(mcpUsage)
		return nil
	}
	return errors.New(mcpUsage)
}

// mcpLogin is /mcp login <name>, /mcp logout <name> and /mcp login cancel:
// the sign-in runs beside the session, and the server is connected anew
// when it is done.
func (a *app) mcpLogin(verb, name string) {
	if verb == "login" && name == "cancel" {
		if cancel := a.mcpSignIn.Swap(nil); cancel != nil {
			(*cancel)()
		} else {
			a.ui.Dim("no MCP sign-in under way")
		}
		return
	}
	s, ok := a.mcp.Server(name)
	if !ok {
		var remote []string
		for _, st := range a.mcp.Status() {
			if c, _ := a.mcp.Server(st.Name); c.URL != "" {
				remote = append(remote, st.Name)
			}
		}
		a.ui.Errorf("usage: /mcp %s <name> (remote servers: %s)", verb, cmpOr(strings.Join(remote, ", "), "none configured"))
		return
	}
	if verb == "logout" {
		had, err := mcp.Logout(a.cfg.Dir, s)
		switch {
		case err != nil:
			a.ui.Errorf("%v", err)
		case !had:
			a.ui.Dim("no login kept for %s", name)
		default:
			a.mcp.Reconnect(name)
			a.ui.Dim("logged out of %s", name)
		}
		return
	}
	if !mcp.Trusted(a.cfg.Dir, s) {
		a.ui.Errorf("%s is from this project's config, which is not trusted: /mcp trust first", name)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	if !a.mcpSignIn.CompareAndSwap(nil, &cancel) {
		cancel()
		a.ui.Errorf("an MCP sign-in is under way (/mcp login cancel stops it)")
		return
	}
	// Beside the session, writing as /login's instructions do.
	c := a.ui.c
	say := func(format string, args ...any) {
		fmt.Fprintf(a.out, " %s%s%s\n", c.dim, fmt.Sprintf(format, args...), c.reset)
	}
	go func() {
		err := mcp.Login(ctx, s, mcp.LoginOptions{Home: a.cfg.Dir, Open: auth.OpenBrowser, Say: say})
		a.mcpSignIn.CompareAndSwap(&cancel, nil)
		cancel()
		switch {
		case errors.Is(err, context.Canceled):
			say("sign-in to %s cancelled", name)
		case errors.Is(err, mcp.ErrNoLogin):
			say("%s answers without a login: nothing to sign in to", name)
		case err != nil:
			fmt.Fprintf(a.out, " %serror:%s login to %s: %v\n", c.red, c.reset, name, err)
		default:
			a.mcp.Reconnect(name)
			a.mcp.Wait(15 * time.Second)
			for _, st := range a.mcp.Status() {
				if st.Name != name {
					continue
				}
				if st.State == mcp.StateConnected {
					say("logged in to %s: connected, %d tools", name, st.Tools)
				} else {
					say("logged in to %s, but it is %s: %s", name, st.State, st.Err)
				}
			}
		}
	}()
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// mcpOptions are the MCP manager's options from the config: local servers
// run only while used unless mcp_idle is "off".
func mcpOptions(cfg *config.Config) mcp.Options {
	return mcp.Options{Home: cfg.Dir, IdleAfter: cfg.MCPIdleAfter(), CacheDir: filepath.Join(cfg.Dir, "mcp-cache")}
}

// startMCP connects configured MCP servers in the background; their tools
// join the agent's tool list as they come up. It returns a note for the user
// when some of the project's servers are not trusted yet.
func (a *app) startMCP() string {
	cfgs, err := mcp.LoadConfig(a.cfg.Dir, a.cwd)
	if err != nil {
		a.ui.Errorf("mcp config: %v", err)
	}
	opts := mcpOptions(a.cfg)
	if a.interactive {
		opts.Elicit = a.elicit // tego -p has nobody to ask: servers aren't told it can
	}
	a.mcp = mcp.StartWith(cfgs, a.cwd, filepath.Join(a.cfg.Dir, "logs"), opts)
	a.ag.Dynamic = a.mcp.Tools
	a.ag.MCPTools = a.cfg.MCPTools
	untrusted := untrustedMCP(a.mcp)
	if len(untrusted) == 0 {
		return ""
	}
	if !a.interactive {
		return fmt.Sprintf("this project has %s not trusted yet (%s), which don't run: tego trust here runs them",
			plural(len(untrusted), "MCP server"), strings.Join(untrusted, ", "))
	}
	return fmt.Sprintf("this project has %s not trusted yet (%s): /mcp shows them, /mcp trust runs them",
		plural(len(untrusted), "MCP server"), strings.Join(untrusted, ", "))
}

// mcpDetail says what a server's handshake did: the protocol, tasks, and
// instructions for the model.
func mcpDetail(s mcp.Status) string {
	var parts []string
	if s.Protocol != "" {
		parts = append(parts, "MCP "+s.Protocol)
	}
	if s.Tasks {
		parts = append(parts, "tasks")
	}
	if s.Instructions > 0 {
		parts = append(parts, "instructions")
	}
	return strings.Join(parts, " · ")
}

func untrustedMCP(m *mcp.Manager) []string {
	var out []string
	for _, s := range m.Status() {
		if s.State == mcp.StateUntrusted {
			out = append(out, s.Name)
		}
	}
	return out
}

// waitMCP gives servers still connecting a bounded head start before the
// first request, so their tools are part of it. Later turns never wait.
func (a *app) waitMCP() {
	if a.mcpWaited {
		return
	}
	a.mcpWaited = true
	connecting := 0
	for _, s := range a.mcp.Status() {
		if s.State == "connecting" {
			connecting++
		}
	}
	if connecting == 0 {
		return
	}
	limit := 10 * time.Second
	if !a.interactive {
		limit = 30 * time.Second
	}
	a.ui.Dim("waiting for %d MCP server(s)…", connecting)
	a.mcp.Wait(limit)
	for _, s := range a.mcp.Status() {
		switch s.State {
		case "failed":
			a.ui.Errorf("mcp %s: %s (see /mcp)", s.Name, s.Err)
		case "connecting":
			a.ui.Dim("mcp %s still connecting; its tools will appear when ready", s.Name)
		}
	}
}

func (a *app) mcpCommand(args string) {
	if verb, name, _ := strings.Cut(args, " "); verb == "login" || verb == "logout" {
		a.mcpLogin(verb, strings.TrimSpace(name))
		return
	}
	if args == "trust" {
		names := a.mcp.Trust()
		if len(names) == 0 {
			a.ui.Dim("no untrusted MCP servers")
			return
		}
		a.ui.Dim("trusted %s (until their config changes); starting…", strings.Join(names, ", "))
		a.mcp.Wait(5 * time.Second) // the list below shows any still connecting
	}
	st := a.mcp.Status()
	if len(st) == 0 {
		fmt.Fprintln(a.out, "no MCP servers configured (mcpServers in ~/.tego/mcp.json, ./.mcp.json or ./.tego/mcp.json)")
		return
	}
	c := a.ui.c
	for _, s := range st {
		color := c.dim
		switch s.State {
		case mcp.StateConnected:
			color = c.green
		case mcp.StateFailed:
			color = c.red
		case mcp.StateConnecting, mcp.StateUntrusted:
			color = c.yellow
		}
		line := fmt.Sprintf("  %s●%s %-20s %s%-10s%s %-6s", color, c.reset, s.Name, color, s.State, c.reset, s.Transport)
		if s.State == mcp.StateConnected || s.State == mcp.StateIdle {
			line += fmt.Sprintf(" %d tools", s.Tools)
			if d := mcpDetail(s); d != "" {
				line += c.dim + " · " + d + c.reset
			}
		}
		if s.State == mcp.StateIdle && s.Err == "" {
			line += c.dim + "  not running; starts at its next call" + c.reset
		}
		if s.Err != "" {
			msg := strings.ReplaceAll(s.Err, "\n", " ")
			if s.State == mcp.StateUntrusted {
				msg += "; /mcp trust to run"
			}
			line += "  " + c.dim + msg + c.reset
		}
		fmt.Fprintln(a.out, line)
	}
	a.ui.Dim("server logs: %s", filepath.Join(a.cfg.Dir, "logs"))
}
