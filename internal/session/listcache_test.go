package session

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// newProcess forgets what this process has read of sessions, as a tego
// started now has.
func newProcess() {
	summaries.Lock()
	summaries.dirs = map[string]map[string]cachedSummary{}
	listCache.loaded, listCache.dirty = map[string]bool{}, map[string]bool{}
	summaries.Unlock()
}

// What a list read is on disk for the next tego: it reads only the files
// written to since, and forgets those gone.
func TestListSummariesKeptOnDisk(t *testing.T) {
	base := t.TempDir()
	a := sessionWith(t, base, "/proj/a", "", "first a", "answer")
	b := sessionWith(t, base, "/proj/a", "", "first b")
	c := sessionWith(t, base, "/proj/c", "", "first c", "answer", "more")
	reads := recordReads(t)
	want, err := ListAll(base)
	if err != nil || len(want) != 3 {
		t.Fatalf("list %+v %v", want, err)
	}
	if got := reads(); !reflect.DeepEqual(got, sortedPaths(a, b, c)) {
		t.Fatalf("first list read %v", got)
	}
	if st, err := os.Stat(listCachePath(base)); err != nil || st.Mode().Perm()&0o077 != 0 {
		t.Fatalf("the summaries on disk: %v, %v", st, err)
	}

	newProcess()
	all, _ := ListAll(base)
	one, _ := List(base, "/proj/c")
	path, err := Find(base, "/proj/a", a.ID)
	latest, _ := Latest(base, "/proj/c")
	if got := reads(); len(got) != 0 {
		t.Fatalf("a new process read %v", got)
	}
	if !reflect.DeepEqual(all, want) || len(one) != 1 || one[0].Preview != "first c" || one[0].Count != 3 || one[0].Cwd != "/proj/c" ||
		path != a.Path || err != nil || latest != c.Path {
		t.Fatalf("from disk:\n%+v\nwant\n%+v\none %+v, found %q (%v), latest %q", all, want, one, path, err, latest)
	}

	// Written to since: read again, and only it.
	s, _, err := Open(b.Path)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Append(msg("assistant", "an answer for b"))
	s.Close()
	newProcess()
	all, _ = ListAll(base)
	if got := reads(); !reflect.DeepEqual(got, []string{b.Path}) {
		t.Fatalf("after a write, read %v", got)
	}
	if countOf(all, b.ID) != 2 {
		t.Fatalf("b has %d messages", countOf(all, b.ID))
	}
	newProcess()
	if ListAll(base); len(reads()) != 0 {
		t.Fatal("what was read again was not kept")
	}

	// A file and a project gone leave the copy on disk with the next list.
	if err := os.Remove(a.Path); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(c.Path)); err != nil {
		t.Fatal(err)
	}
	if all, _ = ListAll(base); len(all) != 1 || all[0].ID != b.ID {
		t.Fatalf("after deletes %+v", all)
	}
	disk := readListCache(base)
	if len(disk) != 1 || len(disk[filepath.Base(filepath.Dir(b.Path))]) != 1 {
		t.Fatalf("on disk after deletes: %+v", disk)
	}
}

// A project this process has not listed keeps what another wrote of it.
func TestListSummariesOfOtherProjectsStay(t *testing.T) {
	base := t.TempDir()
	a := sessionWith(t, base, "/proj/a", "", "first a")
	c := sessionWith(t, base, "/proj/c", "", "first c")
	if _, err := ListAll(base); err != nil {
		t.Fatal(err)
	}
	newProcess()
	// Only /proj/a is listed, after a write to it.
	s, _, _ := Open(a.Path)
	_ = s.Append(msg("assistant", "answer"))
	s.Close()
	if _, err := List(base, "/proj/a"); err != nil {
		t.Fatal(err)
	}
	newProcess()
	reads := recordReads(t)
	if all, _ := ListAll(base); len(all) != 2 || len(reads()) != 0 {
		t.Fatalf("%d sessions, read again", len(all))
	}
	_ = c
}

// A copy that cannot be used is passed over: the files are read, and it is
// written anew.
func TestListSummariesDamaged(t *testing.T) {
	for name, content := range map[string]string{
		"damaged":         `{"v":1,"dirs":{"x":`,
		"another version": `{"v":0,"dirs":{}}`,
		"empty":           ``,
	} {
		base := t.TempDir()
		a := sessionWith(t, base, "/proj/a", "", "first a")
		if err := os.MkdirAll(filepath.Dir(listCachePath(base)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(listCachePath(base), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		newProcess()
		reads := recordReads(t)
		list, err := List(base, "/proj/a")
		if err != nil || len(list) != 1 || list[0].Preview != "first a" {
			t.Fatalf("%s: list %+v %v", name, list, err)
		}
		if got := reads(); !reflect.DeepEqual(got, []string{a.Path}) {
			t.Fatalf("%s: read %v", name, got)
		}
		if disk := readListCache(base); len(disk) != 1 {
			t.Fatalf("%s: not written anew: %+v", name, disk)
		}
	}
}

// A summary on disk for a file of the same size with another time is not
// used.
func TestListSummariesGoByTime(t *testing.T) {
	base := t.TempDir()
	a := sessionWith(t, base, "/proj/a", "", "first a")
	List(base, "/proj/a")
	then := time.Now().Add(time.Hour)
	if err := os.Chtimes(a.Path, then, then); err != nil {
		t.Fatal(err)
	}
	newProcess()
	reads := recordReads(t)
	if List(base, "/proj/a"); !reflect.DeepEqual(reads(), []string{a.Path}) {
		t.Fatal("a file with another time was not read again")
	}
}
