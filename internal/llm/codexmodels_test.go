package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// codexCatalogue is a Codex backend that serves the model catalogue as the
// real one did in December 2026 (plan team), and counts the reads.
type codexCatalogue struct {
	*httptest.Server
	asked atomic.Int32
	down  atomic.Bool
}

func (c *codexCatalogue) reads() int { return int(c.asked.Load()) }

func newCodexCatalogue(t *testing.T) *codexCatalogue {
	c := &codexCatalogue{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/codex/models" || r.URL.Query().Get("client_version") != codexClientVersion {
			t.Errorf("asked %s", r.URL)
		}
		c.asked.Add(1)
		if c.down.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"models":[
		  {"slug":"gpt-6.3-astra","visibility":"list","context_window":272000,"max_context_window":872000},
		  {"slug":"gpt-6.2-sol","visibility":"list","context_window":500000,"max_context_window":872000},
		  {"slug":"gpt-6.1-terra","visibility":"list","context_window":500000,"max_context_window":872000},
		  {"slug":"gpt-5.6-terra","visibility":"hide","context_window":272000,"max_context_window":872000},
		  {"slug":"gpt-only-max","visibility":"list","context_window":null,"max_context_window":640000},
		  {"slug":"gpt-says-nothing","visibility":"list"}]}`)
	}))
	t.Cleanup(c.Close)
	return c
}

func (c *codexCatalogue) provider(t *testing.T, cacheDir string) Provider {
	t.Helper()
	p, err := New(ProviderConfig{Name: "openai-codex", Kind: "openai-codex", BaseURL: c.URL, OAuth: staticToken("tok"), CacheDir: cacheDir})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A model's window is what the backend's catalogue says, not 272k for all
// of them: gpt-6.2-sol and gpt-6.1-terra read 500k. The catalogue is read
// once and kept for the next tego, which starts without asking.
func TestCodexWindowsComeFromTheCatalogue(t *testing.T) {
	srv := newCodexCatalogue(t)
	dir := filepath.Join(t.TempDir(), "cache")
	ctx := context.Background()
	want := map[string]int{
		"gpt-6.3-astra": 272_000, "gpt-6.2-sol": 500_000, "gpt-6.1-terra": 500_000,
		"gpt-5.6-terra":    272_000, // hidden, and it answers by name
		"gpt-only-max":     640_000, // as Codex does: the window, else the most it may be
		"gpt-says-nothing": 0, "gpt-not-there": 0,
	}
	check := func(p Provider, what string) {
		t.Helper()
		for model, w := range want {
			if got := ContextWindow(ctx, p, model); got != w {
				t.Errorf("%s: %s reads %d, want %d", what, model, got, w)
			}
		}
	}

	p := srv.provider(t, dir)
	check(p, "the first tego")
	if srv.reads() != 1 {
		t.Fatalf("the catalogue was read %d times", srv.reads())
	}
	// /model reads it again, the hidden model left out, and keeps what it says.
	ids, err := p.(ModelLister).ListModels(ctx)
	if err != nil || fmt.Sprint(ids) != "[gpt-6.3-astra gpt-6.2-sol gpt-6.1-terra gpt-only-max gpt-says-nothing]" || srv.reads() != 2 {
		t.Fatalf("%v %v, read %d times", ids, err, srv.reads())
	}
	// The next tego has it from the cache folder.
	check(srv.provider(t, dir), "the next tego")
	if srv.reads() != 2 {
		t.Fatalf("the next tego read the catalogue (%d reads)", srv.reads())
	}
	// Without a cache folder each tego reads it once.
	check(srv.provider(t, ""), "without a cache folder")
	if srv.reads() != 3 {
		t.Fatalf("%d reads", srv.reads())
	}

	path := filepath.Join(dir, "openai-codex-models.json")
	keep := func(cat codexCatalog) {
		t.Helper()
		data, _ := json.Marshal(cat)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	kept := func() (cat codexCatalog) {
		data, _ := os.ReadFile(path)
		json.Unmarshal(data, &cat)
		return cat
	}
	old := time.Now().Add(-25 * time.Hour).Unix()

	// A catalogue read as another Codex version (the backend lists by it)
	// is read again before it answers.
	keep(codexCatalog{At: time.Now().Unix(), Client: "0.159.0", Windows: map[string]int{"gpt-6.2-sol": 272_000}})
	n := srv.reads()
	check(srv.provider(t, dir), "another version")
	if srv.reads() != n+1 {
		t.Fatalf("another version: %d reads", srv.reads()-n)
	}

	// One a day old answers at once, so the start does not wait, and is
	// read again beside it, once, for the next tego.
	keep(codexCatalog{At: old, Client: codexClientVersion, Windows: map[string]int{"gpt-6.2-sol": 480_000, "gpt-6.3-astra": 272_000}})
	n = srv.reads()
	p = srv.provider(t, dir)
	if a, b := ContextWindow(ctx, p, "gpt-6.2-sol"), ContextWindow(ctx, p, "gpt-6.3-astra"); a != 480_000 || b != 272_000 {
		t.Fatalf("from a day-old catalogue: %d and %d", a, b)
	}
	for end := time.Now().Add(5 * time.Second); kept().At == old && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
	if srv.reads() != n+1 || kept().Windows["gpt-6.2-sol"] != 500_000 {
		t.Fatalf("read beside it: %d reads, kept %+v", srv.reads()-n, kept())
	}
	check(p, "once it is read again")
	check(srv.provider(t, dir), "the tego after")
	// ... but not for a model it lacks: that is asked for now.
	keep(codexCatalog{At: old, Client: codexClientVersion, Windows: map[string]int{"gpt-6.3-astra": 272_000}})
	if got := ContextWindow(ctx, srv.provider(t, dir), "gpt-6.2-sol"); got != 500_000 || srv.reads() != n+2 {
		t.Fatalf("a model the old catalogue lacks: %d, %d reads", got, srv.reads()-n)
	}

	// The backend can't be reached: what an older read said, and it is not
	// asked again for every window.
	srv.down.Store(true)
	keep(codexCatalog{At: old, Client: codexClientVersion, Windows: map[string]int{"gpt-6.2-sol": 500_000}})
	n = srv.reads()
	p = srv.provider(t, dir)
	if a, b, c := ContextWindow(ctx, p, "gpt-6.3-astra"), ContextWindow(ctx, p, "gpt-6.2-sol"), ContextWindow(ctx, p, "gpt-6.1-terra"); a != 0 || b != 500_000 || c != 0 || srv.reads() != n+1 {
		t.Fatalf("with the backend down: %d, %d and %d, %d reads", a, b, c, srv.reads()-n)
	}
	// A file that is not a catalogue is none.
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ContextWindow(ctx, srv.provider(t, dir), "gpt-6.2-sol"); got != 0 {
		t.Fatalf("from a broken file: %d", got)
	}
	// Back up: read and kept again.
	srv.down.Store(false)
	check(srv.provider(t, dir), "after the outage")
	if k := kept(); k.Client != codexClientVersion || k.Windows["gpt-6.1-terra"] != 500_000 {
		t.Fatalf("kept %+v", k)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", fi.Mode(), err)
	}
}
