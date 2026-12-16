package session

// The summaries a list shows (list.go) are kept on disk too, in
// <base>/cache/session-list.json. Without it the first list of a process
// reads every session file: 2.7 s for 394 sessions (1.9 GB) with the files
// in the system's cache, and 13 to 23 s without, before /resume, tego -r,
// the sessions tool or tego slim showed anything. A summary stands while
// its file's size and modification time do, so a file written to since is
// read again and nothing stale is shown.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// listCacheVersion changes when readSummary reads a file differently: the
// summaries kept by another version are not used.
const listCacheVersion = 1

type diskSummaries struct {
	V    int                               `json:"v"`
	Dirs map[string]map[string]diskSummary `json:"dirs"` // project folder name -> file name
}

type diskSummary struct {
	Size   int64  `json:"s"`
	Mod    int64  `json:"m"`
	Label  string `json:"l,omitempty"`
	Count  int    `json:"n,omitempty"`
	Cwd    string `json:"c,omitempty"`
	ForkOf string `json:"f,omitempty"`
}

// listCache says which bases' summaries were read from disk, and which
// have some to write (by their sessions folder); under summaries' lock.
var listCache = struct {
	loaded map[string]bool
	dirty  map[string]bool
	saving sync.Mutex // one write at a time
}{loaded: map[string]bool{}, dirty: map[string]bool{}}

func listCachePath(base string) string {
	return filepath.Join(base, "cache", "session-list.json")
}

func readListCache(base string) map[string]map[string]diskSummary {
	data, err := os.ReadFile(listCachePath(base))
	if err != nil {
		return nil
	}
	var d diskSummaries
	if json.Unmarshal(data, &d) != nil || d.V != listCacheVersion {
		return nil // damaged or another version's: the files are read
	}
	return d.Dirs
}

// loadSummaries takes in the summaries kept on disk for base, once per
// process. What the process has read itself stands.
func loadSummaries(base string) {
	summaries.Lock()
	defer summaries.Unlock()
	if listCache.loaded[base] {
		return
	}
	listCache.loaded[base] = true
	root := filepath.Join(base, "sessions")
	for name, files := range readListCache(base) {
		dir := filepath.Join(root, name)
		if _, ok := summaries.dirs[dir]; ok {
			continue
		}
		m := make(map[string]cachedSummary, len(files))
		for file, s := range files {
			m[file] = cachedSummary{size: s.Size, mod: s.Mod, sum: summary{label: s.Label, count: s.Count, cwd: s.Cwd, forkOf: s.ForkOf}}
		}
		summaries.dirs[dir] = m
	}
}

// saveSummaries writes the summaries of base's sessions to disk when a
// list read or dropped any since the last write. The project folders this
// process has not listed keep what the file has of them (another tego may
// have written it), while they exist.
func saveSummaries(base string) {
	root := filepath.Join(base, "sessions")
	summaries.Lock()
	if !listCache.dirty[root] {
		summaries.Unlock()
		return
	}
	delete(listCache.dirty, root)
	out := diskSummaries{V: listCacheVersion, Dirs: map[string]map[string]diskSummary{}}
	known := map[string]bool{}
	for dir, files := range summaries.dirs {
		if filepath.Dir(dir) != root {
			continue
		}
		name := filepath.Base(dir)
		known[name] = true
		if len(files) == 0 {
			continue
		}
		m := make(map[string]diskSummary, len(files))
		for file, c := range files {
			m[file] = diskSummary{Size: c.size, Mod: c.mod, Label: c.sum.label, Count: c.sum.count, Cwd: c.sum.cwd, ForkOf: c.sum.forkOf}
		}
		out.Dirs[name] = m
	}
	summaries.Unlock()

	listCache.saving.Lock()
	defer listCache.saving.Unlock()
	for name, files := range readListCache(base) {
		if known[name] {
			continue
		}
		if st, err := os.Stat(filepath.Join(root, name)); err == nil && st.IsDir() {
			out.Dirs[name] = files
		}
	}
	data, err := json.Marshal(out)
	if err != nil {
		return
	}
	path := listCachePath(base)
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	// Beside it, then in its place: a reader never sees half a file.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".session-list-*")
	if err != nil {
		return
	}
	_, werr := tmp.Write(data)
	if cerr := tmp.Close(); werr != nil || cerr != nil || os.Rename(tmp.Name(), path) != nil {
		os.Remove(tmp.Name())
	}
}
