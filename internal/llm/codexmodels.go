package llm

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The Codex backend's model catalogue says which models the account is
// offered and how much each reads: 272k for most, 500k for gpt-6.1-sol,
// gpt-6.2-sol and gpt-6.1-terra (December 2026). tego took 272k for all of
// them and compacted those three at about half their window.
const (
	codexCatalogFresh = 24 * time.Hour  // the catalogue is read again after this
	codexCatalogRetry = time.Minute     // ... and after this when the read failed
	codexLookup       = 5 * time.Second // the longest a window waits for the catalogue
)

// codexCatalog is what a read of the catalogue said of the windows, kept
// in the provider and, for the next tego, in its cache folder.
type codexCatalog struct {
	At      int64          `json:"at"`      // when it was read (Unix seconds)
	Client  string         `json:"client"`  // the Codex version it was read as: the backend lists by it
	Windows map[string]int `json:"windows"` // model: the tokens a prompt to it may have
}

func (c *codexCatalog) fresh() bool {
	return c.Client == codexClientVersion && time.Since(time.Unix(c.At, 0)) < codexCatalogFresh
}

// ListModels queries the Codex backend's model catalogue, skipping models
// marked hidden. The windows it gives are kept, of the hidden models too
// (they answer when asked for by name).
func (p *codexProvider) ListModels(ctx context.Context) ([]string, error) {
	token, err := p.oauth.Token(ctx)
	if err != nil {
		return nil, err
	}
	h := p.header(token, "")
	h.Set("Accept", "application/json")
	h.Del("Content-Type")
	endpoint := strings.TrimSuffix(p.url, "/responses") + "/models?client_version=" + url.QueryEscape(codexClientVersion)
	type entry struct {
		Slug       string `json:"slug"`
		ID         string `json:"id"`
		Visibility string `json:"visibility"`
		// The window Codex runs the model with, and the most a user may
		// set it to. Codex takes the first, else the second.
		Window    int `json:"context_window"`
		MaxWindow int `json:"max_context_window"`
	}
	var page struct {
		Models []entry `json:"models"`
		Data   []entry `json:"data"`
	}
	if err := getJSON(ctx, p.name, endpoint, h, &page); err != nil {
		return nil, err
	}
	var ids []string
	cat := &codexCatalog{At: time.Now().Unix(), Client: codexClientVersion, Windows: map[string]int{}}
	for _, m := range append(page.Models, page.Data...) {
		id := m.Slug
		if id == "" {
			id = m.ID
		}
		if id == "" {
			continue
		}
		if m.Window > 0 {
			cat.Windows[id] = m.Window
		} else if m.MaxWindow > 0 {
			cat.Windows[id] = m.MaxWindow
		}
		if v := strings.ToLower(m.Visibility); v == "hide" || v == "hidden" {
			continue
		}
		ids = append(ids, id)
	}
	p.catMu.Lock()
	p.cat = cat
	p.catMu.Unlock()
	p.keepCatalog(cat)
	return ids, nil
}

// ContextWindow is the most tokens a prompt to model may have, as the
// catalogue says; 0 when it does not say (config.ContextWindowFor then has
// 272k). The catalogue is the one this tego or the last one read, so a
// start does not wait for it (the read took 0.3 to 2.2 s of one, measured):
// one older than a day still answers, and is read again beside the
// session for the next time. Only without one, or for a model it lacks,
// or after another Codex version read it, is it read now, for at most
// codexLookup.
func (p *codexProvider) ContextWindow(ctx context.Context, model string) int {
	p.catMu.Lock()
	if p.cat == nil {
		p.cat = p.keptCatalog()
	}
	cat, failed := p.cat, p.catFailed
	p.catMu.Unlock()
	if cat.fresh() || !failed.IsZero() && time.Since(failed) < codexCatalogRetry {
		return cat.Windows[model]
	}
	if w := cat.Windows[model]; w > 0 && cat.Client == codexClientVersion {
		p.refreshCatalog()
		return w
	}
	lctx, cancel := context.WithTimeout(ctx, codexLookup)
	defer cancel()
	_, err := p.ListModels(lctx)
	p.catMu.Lock()
	defer p.catMu.Unlock()
	if err != nil {
		// What an older read said is better than a guess.
		p.catFailed = time.Now()
		return cat.Windows[model]
	}
	p.catFailed = time.Time{}
	return p.cat.Windows[model]
}

// refreshCatalog reads the catalogue beside whatever runs, once at a time.
func (p *codexProvider) refreshCatalog() {
	p.catMu.Lock()
	if p.catReading {
		p.catMu.Unlock()
		return
	}
	p.catReading = true
	p.catMu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*codexLookup)
		defer cancel()
		_, err := p.ListModels(ctx)
		p.catMu.Lock()
		p.catReading = false
		if err != nil {
			p.catFailed = time.Now()
		}
		p.catMu.Unlock()
	}()
}

func (p *codexProvider) catalogPath() string {
	if p.cacheDir == "" {
		return ""
	}
	return filepath.Join(p.cacheDir, p.name+"-models.json")
}

// keptCatalog is the catalogue the last read left in the cache folder, an
// empty one when there is none.
func (p *codexProvider) keptCatalog() *codexCatalog {
	cat := &codexCatalog{}
	if path := p.catalogPath(); path != "" {
		if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, cat) != nil {
			cat = &codexCatalog{}
		}
	}
	return cat
}

// keepCatalog leaves cat for the next tego. The file is replaced whole:
// several sessions may read it while one writes.
func (p *codexProvider) keepCatalog(cat *codexCatalog) {
	path := p.catalogPath()
	if path == "" {
		return
	}
	data, err := json.Marshal(cat)
	if err != nil || os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return
	}
	_, werr := tmp.Write(data)
	if cerr := tmp.Close(); werr != nil || cerr != nil || os.Rename(tmp.Name(), path) != nil {
		os.Remove(tmp.Name())
	}
}
