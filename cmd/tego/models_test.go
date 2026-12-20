package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/akbxr/tego/internal/auth"
	"github.com/akbxr/tego/internal/config"
	"github.com/akbxr/tego/internal/llm"
)

// The model lists are kept for six hours, for the tego that read them. A
// list another build read minutes ago is read again: the build that first
// reached gpt-6.3-astra showed /model without it, from the list of the
// build before it.
func TestModelListIsOfThisBuild(t *testing.T) {
	for _, pc := range config.Presets { // no key of the machine's: only the provider below
		if pc.KeyEnv != "" {
			t.Setenv(pc.KeyEnv, "")
		}
	}
	asked, down := 0, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		if down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"old-model"},{"id":"new-model"}]}`)
	}))
	defer srv.Close()
	dir := t.TempDir()
	store, err := auth.Open(filepath.Join(dir, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Dir: dir, Providers: map[string]*llm.ProviderConfig{"ollama": {Kind: "openai", BaseURL: srv.URL}}}
	a := &app{cfg: cfg, store: store, ui: &termUI{out: io.Discard, diag: io.Discard, atBOL: true}}
	was := version
	version = "1.2.3"
	defer func() { version = was }()
	path := filepath.Join(dir, "models.json")
	keep := func(by string, age time.Duration) {
		t.Helper()
		data, _ := json.Marshal(map[string]modelCacheEntry{"ollama": {Fetched: time.Now().Add(-age).Unix(), Models: []string{"old-model"}, By: by}})
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	list := func() string {
		t.Helper()
		specs, unreachable := a.listModels(false)
		return fmt.Sprint(specs, unreachable)
	}
	const both, old = "[ollama/new-model ollama/old-model] []", "[ollama/old-model] []"

	// Read minutes ago by the build before (which named none), or by another.
	for _, by := range []string{"", "1.2.2"} {
		keep(by, 27*time.Minute)
		n := asked
		if got := list(); got != both || asked != n+1 {
			t.Fatalf("a list by %q: %s, asked %d times", by, got, asked-n)
		}
		var kept map[string]modelCacheEntry
		data, _ := os.ReadFile(path)
		if json.Unmarshal(data, &kept); kept["ollama"].By != "1.2.3" || len(kept["ollama"].Models) != 2 {
			t.Fatalf("kept %s", data)
		}
	}
	// Its own, minutes ago: shown without asking.
	n := asked
	if got := list(); got != both || asked != n {
		t.Fatalf("its own list: %s, asked %d times", got, asked-n)
	}
	// Its own, from before the six hours: read again.
	keep("1.2.3", 7*time.Hour)
	if got := list(); got != both || asked != n+1 {
		t.Fatalf("its own old list: %s, asked %d times", got, asked-n)
	}
	// The provider can't be reached: another build's list is better than none.
	down = true
	keep("1.2.2", time.Minute)
	if got := list(); got != old {
		t.Fatalf("with the provider down: %s", got)
	}
	os.Remove(path)
	if got := list(); got != "[] [ollama]" {
		t.Fatalf("with the provider down and no list: %s", got)
	}
}

func TestSplitThinking(t *testing.T) {
	cases := []struct{ in, model, level string }{
		{"anthropic/claude-opus-4-6:high", "anthropic/claude-opus-4-6", "high"},
		{"opus:off", "opus", "off"},
		// OpenRouter variants use ":" too; only real levels are split off.
		{"openrouter/deepseek/deepseek-r1:free", "openrouter/deepseek/deepseek-r1:free", ""},
		{"sonnet", "sonnet", ""},
	}
	for _, c := range cases {
		if m, l := splitThinking(c.in); m != c.model || l != c.level {
			t.Errorf("splitThinking(%q) = %q, %q; want %q, %q", c.in, m, l, c.model, c.level)
		}
	}
}
