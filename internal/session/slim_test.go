package session

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/akbxr/tego/internal/llm"
)

// big is media large enough for Slim to try it: "PNG…" is what the test's
// Reencode makes smaller.
func big(tag string) string { return media(tag, slimFrom+1000) }

func imageMsg(role llm.Role, text string, data ...string) llm.Message {
	m := textMsg(role, text)
	for _, d := range data {
		m.Blocks = append(m.Blocks, llm.Block{Type: llm.BlockImage, MediaType: "image/png", Data: d})
	}
	return m
}

// asJPEG stands for images.Slim: data that starts with "PNG" becomes a
// tenth of it, as a JPEG.
func asJPEG(data string) (string, string, bool) {
	if !strings.HasPrefix(data, "PNG") {
		return "", "", false
	}
	return "image/jpeg", "JPG" + data[3:len(data)/10], true
}

var slimTest = SlimOptions{KeepSubagents: 2, Reencode: asJPEG, Try: func(head string) bool { return strings.HasPrefix(head, "PNG") }}

// slimmed is what a history reads as once Slim stored its PNGs as JPEGs.
func slimmed(msgs []llm.Message) []llm.Message {
	out := make([]llm.Message, len(msgs))
	for i, m := range msgs {
		out[i] = m
		out[i].Blocks = make([]llm.Block, len(m.Blocks))
		for j, b := range m.Blocks {
			if mt, small, ok := asJPEG(b.Data); ok && len(b.Data) >= slimFrom {
				b.MediaType, b.Data = mt, small
			}
			out[i].Blocks[j] = b
		}
	}
	return out
}

// slimSession is a session with a branch, a compaction, and five ended
// subagents that each read images of their own; the last one's history is
// in two records. It returns the file's path, closed.
func slimSession(t *testing.T) (path string, hist []llm.Message, branch string, subs map[string][]llm.Message) {
	t.Helper()
	s, err := New(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.Append(imageMsg(llm.RoleUser, "look", big("PNGmine"), big("JPGkept"))))
	must(s.Append(textMsg(llm.RoleAssistant, "seen")))
	fork := s.Leaf()
	must(s.Append(imageMsg(llm.RoleUser, "a branch left behind", big("PNGbranch"))))
	branch = s.Leaf()
	if _, err := s.Checkout(fork); err != nil {
		t.Fatal(err)
	}
	subs = map[string][]llm.Message{}
	for i := 1; i <= 5; i++ {
		key := fmt.Sprintf("k%d", i)
		h := []llm.Message{textMsg(llm.RoleUser, "task "+key), imageMsg(llm.RoleAssistant, "read", big("PNGsub"+key), big("JPGsub"+key))}
		rec, err := s.SaveSubagent(key, "", 0, nil, h)
		must(err)
		if i == 5 {
			more := []llm.Message{textMsg(llm.RoleUser, "go on"), imageMsg(llm.RoleAssistant, "more", big("PNGlate"))}
			_, err := s.SaveSubagent(key, rec, len(h), nil, more)
			must(err)
			h = append(h, more...)
		}
		subs[key] = h
		must(s.Append(textMsg(llm.RoleAssistant, key+" ran")))
	}
	must(s.Compacted([]llm.Message{imageMsg(llm.RoleUser, "summary", big("PNGmine"))}))
	must(s.Append(imageMsg(llm.RoleUser, "and now", big("PNGnow"))))
	must(s.SetTitle("slim me"))
	hist = s.History(s.Leaf())
	must(s.Close())
	return s.Path, hist, branch, subs
}

// Slim leaves out the records of subagents that can't be resumed and the
// media only they saw, and stores the rest's PNGs as JPEGs; everything
// else reads as it did.
func TestSlim(t *testing.T) {
	path, hist, branch, subs := slimSession(t)
	old := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	p, err := PlanSlim(path, slimTest)
	if err != nil {
		t.Fatal(err)
	}
	// k1..k3 go: three records and their six images.
	if r := p.Result; r.Subagents != 3 || r.Records != 3 || r.Blobs != 6 || r.BlobBytes < 6*slimFrom || r.Dead() != r.RecordBytes+r.BlobBytes {
		t.Fatalf("plan = %+v", r)
	}
	res, err := p.Run()
	if err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(path)
	// Stored as JPEG: mine, branch, now, sub k4, sub k5, late.
	if res.After != st.Size() || res.After >= res.Before/2 || res.Reencoded != 6 || res.ReencodedTo*5 > res.ReencodedFrom {
		t.Fatalf("result = %+v, file %d", res, st.Size())
	}
	if !st.ModTime().Equal(old) {
		t.Fatalf("the file's time = %v, was %v: a list would show the session as just used", st.ModTime(), old)
	}
	raw, _ := os.ReadFile(path)
	for _, gone := range []string{"PNGsubk1", "JPGsubk2", "PNGsubk3", "task k1", "PNGmine", "PNGsubk5"} {
		if strings.Contains(string(raw), gone) {
			t.Errorf("%q is still in the file", gone)
		}
	}
	if _, err := os.Stat(path + ".slim"); err == nil {
		t.Error("a file was left beside the session")
	}

	s, got, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !reflect.DeepEqual(got, slimmed(hist)) {
		t.Fatalf("history after slimming:\n%s\nwant\n%s", brief(got), brief(slimmed(hist)))
	}
	if s.Title != "slim me" {
		t.Fatalf("title = %q", s.Title)
	}
	if b := s.History(branch); len(b) != 3 || b[2].Blocks[1].MediaType != "image/jpeg" || !strings.HasPrefix(b[2].Blocks[1].Data, "JPGbranch") {
		t.Fatalf("the branch = %s", brief(b))
	}
	recs := s.Subagents()
	if len(recs) != 2 || recs[0].Key != "k4" || recs[1].Key != "k5" {
		t.Fatalf("subagents = %+v", recs)
	}
	for _, r := range recs {
		h, err := s.SubagentHistory(r.ID)
		if err != nil || !reflect.DeepEqual(h, slimmed(subs[r.Key])) {
			t.Fatalf("%s: %v\n%s\nwant\n%s", r.Key, err, brief(h), brief(slimmed(subs[r.Key])))
		}
	}

	// The session goes on: the image it had as a PNG comes again, and what
	// is written reads back.
	again := imageMsg(llm.RoleUser, "once more", big("PNGmine"), big("JPGkept"))
	if err := s.Append(again); err != nil {
		t.Fatal(err)
	}
	if h := s.History(s.Leaf()); !reflect.DeepEqual(h[len(h)-1], again) {
		t.Fatalf("appended after slimming: %s", brief(h[len(h)-1:]))
	}
}

func brief(msgs []llm.Message) string {
	var sb strings.Builder
	for _, m := range msgs {
		fmt.Fprintf(&sb, "  %s:", m.Role)
		for _, b := range m.Blocks {
			fmt.Fprintf(&sb, " [%s %s %.12s %d %.20s]", b.Type, b.MediaType, b.Data, len(b.Data), b.Text)
		}
		sb.WriteByte('\n')
	}
	return sb.String()
}

// A slimmed file slimmed again stays as it is, byte for byte, and one with
// nothing to leave out is not written at all.
func TestSlimAgain(t *testing.T) {
	path, hist, _, _ := slimSession(t)
	if _, err := Slim(path, slimTest); err != nil {
		t.Fatal(err)
	}
	first, _ := os.ReadFile(path)
	res, err := Slim(path, slimTest)
	if err != nil || res.After != res.Before || res.Reencoded != 0 || res.Dead() != 0 {
		t.Fatalf("a second slimming = %+v, %v", res, err)
	}
	if second, _ := os.ReadFile(path); string(first) != string(second) {
		t.Fatal("a second slimming changed the file")
	}
	// Without the records' limit and without re-encoding, the aliases a
	// slimming wrote still stand for the data.
	if _, err := Slim(path, SlimOptions{KeepSubagents: 0}); err != nil {
		t.Fatal(err)
	}
	s, got, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !reflect.DeepEqual(got, slimmed(hist)) || len(s.Subagents()) != 0 {
		t.Fatalf("after dropping every record: %d subagents\n%s", len(s.Subagents()), brief(got))
	}

	plain, err := New(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_ = plain.Append(imageMsg(llm.RoleUser, "hi", big("JPGonly")))
	plain.Close()
	before, _ := os.Stat(plain.Path)
	res, err = Slim(plain.Path, slimTest)
	after, _ := os.Stat(plain.Path)
	if err != nil || res.After != res.Before || !os.SameFile(before, after) {
		t.Fatalf("a file with nothing to leave out: %+v, %v, same file %v", res, err, os.SameFile(before, after))
	}
}

// Negative KeepSubagents keeps every record and what they refer to.
func TestSlimKeepsAllRecords(t *testing.T) {
	path, _, _, subs := slimSession(t)
	res, err := Slim(path, SlimOptions{KeepSubagents: -1, Reencode: asJPEG})
	if err != nil || res.Records != 0 || res.Blobs != 0 || res.Reencoded != 9 {
		t.Fatalf("result = %+v, %v", res, err)
	}
	s, err := Peek(path)
	if err != nil {
		t.Fatal(err)
	}
	recs := s.Subagents()
	if len(recs) != 5 {
		t.Fatalf("%d subagents", len(recs))
	}
	for _, r := range recs {
		if h, err := s.SubagentHistory(r.ID); err != nil || !reflect.DeepEqual(h, slimmed(subs[r.Key])) {
			t.Fatalf("%s: %v\n%s", r.Key, err, brief(h))
		}
	}
}

// A session a tego has open is not slimmed, and opening one waits for no
// slimming that is over.
func TestSlimOpenSession(t *testing.T) {
	path, hist, _, _ := slimSession(t)
	s, _, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	if _, err := PlanSlim(path, slimTest); !errors.Is(err, ErrOpen) {
		t.Fatalf("PlanSlim of an open session: %v", err)
	}
	if _, err := Slim(path, slimTest); !errors.Is(err, ErrOpen) {
		t.Fatalf("Slim of an open session: %v", err)
	}
	if after, _ := os.ReadFile(path); string(before) != string(after) {
		t.Fatal("an open session's file changed")
	}
	s.Close()

	// A new session's file is held from the start.
	fresh, err := New(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PlanSlim(fresh.Path, slimTest); !errors.Is(err, ErrOpen) {
		t.Fatalf("PlanSlim of a new session: %v", err)
	}
	fresh.Close()

	// A plan holds the file: Open waits until it is run, then reads the
	// file that took its place.
	p, err := PlanSlim(path, slimTest)
	if err != nil {
		t.Fatal(err)
	}
	type opened struct {
		s    *Session
		msgs []llm.Message
		err  error
	}
	ch := make(chan opened, 1)
	go func() {
		s, msgs, err := Open(path)
		ch <- opened{s, msgs, err}
	}()
	select {
	case o := <-ch:
		t.Fatalf("Open did not wait for the slimming: %v", o.err)
	case <-time.After(150 * time.Millisecond):
	}
	if _, err := p.Run(); err != nil {
		t.Fatal(err)
	}
	o := <-ch
	if o.err != nil {
		t.Fatal(o.err)
	}
	defer o.s.Close()
	if !reflect.DeepEqual(o.msgs, slimmed(hist)) {
		t.Fatalf("opened during a slimming:\n%s", brief(o.msgs))
	}
	if err := o.s.Append(textMsg(llm.RoleUser, "after")); err != nil {
		t.Fatal(err)
	}
	back, err := Peek(path)
	if err != nil {
		t.Fatal(err)
	}
	if h := back.History(back.Leaf()); len(h) != len(hist)+1 || h[len(h)-1].Blocks[0].Text != "after" {
		t.Fatalf("what was appended after the slimming is not in the file at the path: %d messages", len(h))
	}
}

// A file that was written to after the plan is left alone.
func TestSlimWrittenMeanwhile(t *testing.T) {
	path, _, _, _ := slimSession(t)
	p, err := PlanSlim(path, slimTest)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600) // a tego from before the lock
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"type":"title","title":"late"}` + "\n")
	f.Close()
	before, _ := os.ReadFile(path)
	if _, err := p.Run(); err == nil || !strings.Contains(err.Error(), "written to meanwhile") {
		t.Fatalf("Run = %v", err)
	}
	if after, _ := os.ReadFile(path); string(before) != string(after) {
		t.Fatal("the file changed")
	}
	if _, err := os.Stat(path + ".slim"); err == nil {
		t.Error("a file was left beside the session")
	}
}

// A session list still shows a slimmed session's first prompt.
func TestSlimSummary(t *testing.T) {
	base := t.TempDir()
	cwd := t.TempDir()
	s, err := New(base, cwd)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Append(imageMsg(llm.RoleUser, "", big("PNGonly")))
	_ = s.Append(textMsg(llm.RoleAssistant, "an image"))
	s.Close()
	before, _ := List(base, cwd)
	if res, err := Slim(s.Path, slimTest); err != nil || res.Reencoded != 1 {
		t.Fatalf("%+v, %v", res, err)
	}
	// Slim keeps the file's time, so make it a file the list reads again.
	later := time.Now().Add(time.Hour)
	_ = os.Chtimes(s.Path, later, later)
	after, _ := List(base, cwd)
	if len(before) != 1 || len(after) != 1 || before[0].Preview != after[0].Preview || before[0].Count != after[0].Count {
		t.Fatalf("listed %+v, then %+v", before, after)
	}
}
