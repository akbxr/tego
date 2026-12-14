// Package session persists conversations as append-only JSONL files under
// ~/.tego/sessions/<cwd-slug>/.
//
// A session is a tree: every message entry records its parent,
// so jumping back to an earlier point (/tree) and continuing creates a new
// branch while the old path stays in the file. The active path ends at the
// "leaf": the last appended node, or the target of the latest leaf entry.
//
// Media (any block with Data: images, video, audio, a tool result's images)
// is stored once per file. The first write of a given Data appends a blob
// entry, and blocks refer to it (see refBlock):
//
//	{"type":"blob","sha":"<sha256 hex of data>","data":"<base64>"}
//	{"type":"media_ref","name":"image","media_type":"image/png","data":"sha256:<hex>"}
//
// Files without blobs hold the data inline and read as before.
//
// Slim (slim.go) rewrites a file without what nothing reads any more, and
// with its large PNGs as JPEGs. A reference keeps the sha it had, and an
// alias entry says which blob holds the data now, and as what:
//
//	{"type":"alias","sha":"<sha of the PNG>","to":"<sha of the JPEG>","media_type":"image/jpeg"}
package session

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/akbxr/tego/internal/llm"
)

type entry struct {
	Type    string `json:"type"` // header | message | compaction | title | goal | agent | leaf | blob | alias | subagent
	ID      string `json:"id,omitempty"`
	Parent  string `json:"parent,omitempty"`
	Time    int64  `json:"ts,omitempty"`
	Cwd     string `json:"cwd,omitempty"`
	Created string `json:"created,omitempty"`
	ForkOf  string `json:"fork_of,omitempty"` // header: session this one was forked/cloned from
	// message
	Message *llm.Message `json:"message,omitempty"`
	// compaction: the path's history up to here is replaced by Messages.
	Messages []llm.Message `json:"messages,omitempty"`
	// title
	Title string `json:"title,omitempty"`
	// goal: the /goal condition set ("" once it is cleared)
	Goal string `json:"goal,omitempty"`
	// agent: the agent the session runs as ("" once it runs as none)
	Agent string `json:"agent,omitempty"`
	// blob: a media block's Data, referenced by its sha256
	SHA  string `json:"sha,omitempty"`
	Data string `json:"data,omitempty"`
	// alias: what refers to SHA gets blob To, of type MediaType
	To        string `json:"to,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	// subagent (subagents.go): Parent is the node it ended after
	Key   string          `json:"key,omitempty"`
	Prev  string          `json:"prev,omitempty"`
	From  int             `json:"from,omitempty"`
	Count int             `json:"count,omitempty"`
	Meta  json.RawMessage `json:"meta,omitempty"`
	Gzip  string          `json:"gzip,omitempty"`
}

// A reference block keeps every field of the block but Data, and its type
// in Name. Its type is one no provider sends, so an older tego reading the
// file leaves the media out instead of sending empty data, and keeps the
// reference whole when it copies the block (compaction, fork).
const (
	blockRef  llm.BlockType = "media_ref"
	refPrefix               = "sha256:"
	minBlob                 = 1024 // shorter data stays inline
)

// blobLoc is where a blob entry's line is in the file.
type blobLoc struct {
	off  int64
	size int
}

// blobAlias is the blob that stands for another, and its media type.
type blobAlias struct {
	to, mediaType string
}

// Node is one message (or compaction) in the session tree.
//
// Nodes stay small whatever the session holds: Message is an outline of
// the message (its role, text blocks and the types of the others), enough
// to show it. The whole message, and a compaction's history, are read from
// the file when History or Replacement asks for them.
type Node struct {
	ID       string
	Parent   string
	Time     time.Time
	Message  *llm.Message // message node: outline (role, text blocks, block types)
	Children []*Node

	compaction bool
	off        int64 // where the node's line starts in the file; -1 = not written
	size       int   // its length, without the newline
	// What could not be written (the file was closed) is kept here.
	full *llm.Message
	repl []llm.Message
}

// IsCompaction reports whether n replaces the history before it
// (Session.Replacement holds what with).
func (n *Node) IsCompaction() bool { return n.compaction }

type Session struct {
	ID   string
	Path string
	f    *os.File

	nodes map[string]*Node
	roots []*Node
	leaf  string // "" = before the first node

	mu     sync.Mutex           // serialises writes
	torn   bool                 // the file may end in part of a line: mend it before writing (under mu)
	blobs  map[string]blobLoc   // sha -> blob entry in the file (under mu)
	alias  map[string]blobAlias // sha of a blob Slim replaced -> the one that holds it now (under mu)
	subs   []*subRecord         // subagent records, in file order (under mu)
	Title  string               // generated title ("" = none yet)
	goal   string               // the /goal condition (under mu)
	agent  string               // the agent the session runs as (under mu)
	Cwd    string               // working directory the session was started in ("" in files without a header)
	ForkOf string               // id of the session this one was forked or cloned from ("" = none)
}

type Info struct {
	ID       string
	Path     string
	Modified time.Time
	Preview  string // the session title, else the first user message on the active path
	Count    int
	Cwd      string // working directory the session was started in
	Size     int64  // file size in bytes
	ForkOf   string // id of the session this one was forked or cloned from
}

// Dir is the per-project session directory. The cwd is symlink-resolved so
// /tmp vs /private/tmp (or a symlinked checkout) share one history.
func Dir(base, cwd string) string {
	if real, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = real
	}
	slug := strings.Trim(strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ':' {
			return '-'
		}
		return r
	}, cwd), "-")
	return filepath.Join(base, "sessions", slug)
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func New(base, cwd string) (*Session, error) { return create(base, cwd, "", "") }

// NewID is the id of a new session, as New makes them.
func NewID() string { return time.Now().Format("20060102-150405") + "-" + randHex(3) }

var idPattern = regexp.MustCompile(`^\d{8}-\d{6}-[0-9a-f]{6}$`)

// NewWithID is New with the session's id chosen before (NewID), so that
// another process knows it; "" makes one. An id in use is an error.
func NewWithID(base, cwd, id string) (*Session, error) {
	if id != "" && !idPattern.MatchString(id) {
		return nil, fmt.Errorf("session id %q is not one tego makes", id)
	}
	return create(base, cwd, "", id)
}

func create(base, cwd, forkOf, id string) (*Session, error) {
	dir := Dir(base, cwd)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	flags := os.O_CREATE | os.O_RDWR | os.O_APPEND
	if id == "" {
		id = NewID()
	} else {
		flags |= os.O_EXCL
	}
	path := filepath.Join(dir, id+".jsonl")
	// Read as well: History reads the messages back (and still can once the
	// file is moved or deleted).
	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, err
	}
	lockOpen(f)
	s := &Session{ID: id, Path: path, f: f, nodes: map[string]*Node{}, Cwd: cwd, ForkOf: forkOf}
	_, _, err = s.write(entry{Type: "header", ID: id, Cwd: cwd, Created: time.Now().Format(time.RFC3339), ForkOf: forkOf})
	return s, err
}

// NewFrom starts a new session holding history (fork/clone of forkOf).
func NewFrom(base, cwd string, history []llm.Message, forkOf string) (*Session, error) {
	s, err := create(base, cwd, forkOf, "")
	if err != nil {
		return nil, err
	}
	for _, m := range history {
		if err := s.Append(m); err != nil {
			s.Close()
			return nil, err
		}
	}
	return s, nil
}

// Open loads an existing session, reopens it for appending and returns the
// active path's history. A line left torn at the end of the file (tego
// stopped in the middle of writing it) is cut off first: load skipped it,
// and the next line appended would join it and be lost with it.
func Open(path string) (*Session, []llm.Message, error) {
	// The file is held before it is read: a Slim under way is waited for,
	// and none starts while the session is open (slim.go).
	f, err := openHeld(path)
	if err != nil {
		return nil, nil, err
	}
	s, err := load(path)
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	s.f = f
	s.torn = mendTail(f) != nil // else the first write tries again
	return s, s.History(s.leaf), nil
}

// mendTail makes f end with a whole line. A last line without its newline
// is cut off when it is not JSON, a write torn in the middle; when it is
// whole (a file written by hand, say), its newline is added. Either way
// the file then holds what load read of it.
func mendTail(f *os.File) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	size := fi.Size()
	if size == 0 {
		return nil
	}
	var last [1]byte
	if _, err := f.ReadAt(last[:], size-1); err != nil {
		return err
	}
	if last[0] == '\n' {
		return nil
	}
	start, err := lastLineStart(f, size)
	if err != nil {
		return err
	}
	tail := make([]byte, size-start)
	if _, err := f.ReadAt(tail, start); err != nil {
		return err
	}
	if json.Valid(tail) {
		_, err = f.Write([]byte{'\n'})
		return err
	}
	return f.Truncate(start)
}

// lastLineStart is where the last line of f, size bytes long, starts: past
// its last newline, else at 0.
func lastLineStart(f *os.File, size int64) (int64, error) {
	buf := make([]byte, 64*1024)
	for end := size; end > 0; {
		start := max(end-int64(len(buf)), 0)
		chunk := buf[:end-start]
		if _, err := f.ReadAt(chunk, start); err != nil {
			return 0, err
		}
		if i := bytes.LastIndexByte(chunk, '\n'); i >= 0 {
			return start + int64(i) + 1, nil
		}
		end = start
	}
	return 0, nil
}

// lightEntry is what load reads of an entry: no compaction history, and
// of a message only its outline. The rest is skipped without being kept.
type lightEntry struct {
	Type    string        `json:"type"`
	ID      string        `json:"id"`
	Parent  string        `json:"parent"`
	Time    int64         `json:"ts"`
	Cwd     string        `json:"cwd"`
	ForkOf  string        `json:"fork_of"`
	Title   string        `json:"title"`
	Goal    string        `json:"goal"`
	Agent   string        `json:"agent"`
	SHA     string        `json:"sha"`
	To      string        `json:"to"`
	Media   string        `json:"media_type"`
	Message *outlineEntry `json:"message"`
	// subagent: all but its history
	Key   string          `json:"key"`
	Prev  string          `json:"prev"`
	From  int             `json:"from"`
	Count int             `json:"count"`
	Meta  json.RawMessage `json:"meta"`
}

type outlineEntry struct {
	Role   llm.Role `json:"role"`
	Blocks []struct {
		Type llm.BlockType `json:"type"`
		Text string        `json:"text"`
		ID   string        `json:"id"`
		Name string        `json:"name"`
	} `json:"content"`
}

func (o *outlineEntry) message() *llm.Message {
	if o == nil {
		return nil
	}
	m := &llm.Message{Role: o.Role, Blocks: make([]llm.Block, len(o.Blocks))}
	for i, b := range o.Blocks {
		if b.Type == blockRef {
			b.Type, b.Name = llm.BlockType(b.Name), ""
		}
		m.Blocks[i] = outlineBlock(llm.Block{Type: b.Type, Text: b.Text, ID: b.ID, Name: b.Name})
	}
	return m
}

// outline is what a node keeps of m: its role, text blocks, and the type
// (and tool call id and name) of every other block.
func outline(m *llm.Message) *llm.Message {
	if m == nil {
		return nil
	}
	o := &llm.Message{Role: m.Role, Blocks: make([]llm.Block, len(m.Blocks))}
	for i, b := range m.Blocks {
		o.Blocks[i] = outlineBlock(b)
	}
	return o
}

func outlineBlock(b llm.Block) llm.Block {
	o := llm.Block{Type: b.Type, ID: b.ID, Name: b.Name}
	if b.Type == llm.BlockText {
		o.Text = b.Text
	}
	return o
}

func load(path string) (*Session, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	s := &Session{ID: strings.TrimSuffix(filepath.Base(path), ".jsonl"), Path: path, nodes: map[string]*Node{}}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 256*1024*1024)
	legacy := 0
	var pos int64
	for sc.Scan() {
		line := sc.Bytes()
		off := pos
		pos += int64(len(line)) + 1 // tego writes \n line ends
		// A blob's data is read when a message needs it, not decoded now.
		if sha, ok := blobLine(line); ok {
			if _, ok := s.blobs[sha]; !ok {
				if s.blobs == nil {
					s.blobs = map[string]blobLoc{}
				}
				s.blobs[sha] = blobLoc{off, len(line)}
			}
			continue
		}
		var e lightEntry
		if json.Unmarshal(line, &e) != nil {
			continue // tolerate a torn line
		}
		switch e.Type {
		case "header":
			s.Cwd, s.ForkOf = e.Cwd, e.ForkOf
		case "message", "compaction":
			if e.ID == "" { // pre-tree files: a linear chain
				legacy++
				e.ID, e.Parent = fmt.Sprintf("legacy-%d", legacy), s.leaf
			}
			s.add(&Node{ID: e.ID, Parent: e.Parent, Time: time.Unix(e.Time, 0), Message: e.Message.message(),
				compaction: e.Type == "compaction", off: off, size: len(line)})
		case "blob":
			if _, ok := s.blobs[e.SHA]; !ok && e.SHA != "" {
				if s.blobs == nil {
					s.blobs = map[string]blobLoc{}
				}
				s.blobs[e.SHA] = blobLoc{off, len(line)}
			}
		case "alias":
			if e.SHA != "" && e.To != "" {
				if s.alias == nil {
					s.alias = map[string]blobAlias{}
				}
				s.alias[e.SHA] = blobAlias{e.To, e.Media}
			}
		case "title":
			s.Title = e.Title
		case "goal":
			s.goal = e.Goal
		case "agent":
			s.agent = e.Agent
		case "subagent":
			if e.ID != "" && e.Key != "" {
				s.subs = append(s.subs, &subRecord{id: e.ID, key: e.Key, prev: e.Prev, anchor: e.Parent, from: e.From,
					count: e.Count, meta: e.Meta, time: time.Unix(e.Time, 0), off: off, size: len(line)})
			}
		case "leaf":
			if _, ok := s.nodes[e.ID]; ok || e.ID == "" {
				s.leaf = e.ID
			}
		}
	}
	return s, sc.Err()
}

func (s *Session) add(n *Node) *Node {
	s.nodes[n.ID] = n
	if p, ok := s.nodes[n.Parent]; ok {
		p.Children = append(p.Children, n)
	} else {
		n.Parent = ""
		s.roots = append(s.roots, n)
	}
	s.mu.Lock() // a subagent record takes the leaf from another goroutine
	s.leaf = n.ID
	s.mu.Unlock()
	return n
}

// write appends e and says where its line is: off -1 when the session has
// no file open.
func (s *Session) write(e entry) (off int64, size int, err error) {
	if s == nil {
		return -1, 0, nil
	}
	s.mu.Lock() // titles are written from another goroutine than messages
	defer s.mu.Unlock()
	if s.f == nil {
		return -1, 0, nil
	}
	// Media first: the blobs a message refers to are in the file before it.
	if e.Message != nil {
		m := *e.Message
		if m.Blocks, err = s.refBlocks(m.Blocks); err != nil {
			return -1, 0, err
		}
		e.Message = &m
	}
	if e.Messages != nil {
		msgs := slices.Clone(e.Messages)
		for i := range msgs {
			if msgs[i].Blocks, err = s.refBlocks(msgs[i].Blocks); err != nil {
				return -1, 0, err
			}
		}
		e.Messages = msgs
	}
	data, err := json.Marshal(e)
	if err != nil {
		return -1, 0, err
	}
	return s.writeLine(data)
}

// writeLine appends data as a line; s.mu is held. A line written only in
// part (the disk is full, say) is cut off again, so that the next one
// does not join it: a torn line is skipped when the file is read.
func (s *Session) writeLine(data []byte) (off int64, size int, err error) {
	if s.torn {
		if err := mendTail(s.f); err != nil {
			return -1, 0, fmt.Errorf("the session file ends in a torn line: %w", err)
		}
		s.torn = false
	}
	if n, err := s.f.Write(append(data, '\n')); err != nil {
		if n > 0 {
			s.torn = cutWrite(s.f, n) != nil
		}
		return -1, 0, err
	}
	// The file is opened for appending: the offset is now the end of this
	// line, even when another process appended to the file.
	end, err := s.f.Seek(0, io.SeekCurrent)
	if err != nil {
		return -1, 0, nil
	}
	return end - int64(len(data)) - 1, len(data), nil
}

// cutWrite takes back the n bytes the last write to f appended, unless
// another process wrote after them.
func cutWrite(f *os.File, n int) error {
	end, err := f.Seek(0, io.SeekCurrent) // appending: the end of what was written
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if fi.Size() != end {
		return errors.New("the file was written since")
	}
	return f.Truncate(end - int64(n))
}

// refBlocks is blocks with their media replaced by references, the blobs
// written first where the file lacks them. blocks is copied on the first
// change: the caller's are shared with the agent. s.mu is held.
func (s *Session) refBlocks(blocks []llm.Block) ([]llm.Block, error) {
	var out []llm.Block
	for i, b := range blocks {
		nb, changed, err := s.refBlock(b)
		if err != nil {
			return nil, err
		}
		if changed {
			if out == nil {
				out = slices.Clone(blocks)
			}
			out[i] = nb
		}
	}
	if out == nil {
		return blocks, nil
	}
	return out, nil
}

// refBlock keys on Data, whatever the block's type. A block that uses Name
// stays inline: the reference keeps the type there.
func (s *Session) refBlock(b llm.Block) (llm.Block, bool, error) {
	changed := false
	if len(b.Images) > 0 {
		imgs, err := s.refBlocks(b.Images)
		if err != nil {
			return b, false, err
		}
		if &imgs[0] != &b.Images[0] {
			b.Images, changed = imgs, true
		}
	}
	if len(b.Data) < minBlob || b.Name != "" || b.Type == blockRef {
		return b, changed, nil
	}
	sum := sha256.Sum256([]byte(b.Data))
	sha := hex.EncodeToString(sum[:])
	if _, ok := s.blobs[sha]; !ok {
		line, err := json.Marshal(entry{Type: "blob", SHA: sha, Data: b.Data})
		if err != nil {
			return b, false, err
		}
		off, size, err := s.writeLine(line)
		if err != nil {
			return b, false, err
		}
		if off < 0 { // where it went is unknown: keep the data inline
			return b, changed, nil
		}
		if s.blobs == nil {
			s.blobs = map[string]blobLoc{}
		}
		s.blobs[sha] = blobLoc{off, size}
	}
	b.Type, b.Name, b.Data = blockRef, string(b.Type), refPrefix+sha
	return b, true, nil
}

// fileReader reads the session file back: through the open file, or
// (closed, or loaded only) the file opened again until the reader is
// closed.
type fileReader struct {
	s       *Session
	g       *os.File
	blobs   map[string]string // read so far: the messages of one History share each blob's data
	noMedia bool              // leave media as references (Transcript)
}

func (s *Session) reader() *fileReader { return &fileReader{s: s} }

func (r *fileReader) readAt(buf []byte, off int64) error {
	if r.g == nil {
		r.s.mu.Lock()
		f := r.s.f
		r.s.mu.Unlock()
		if f != nil {
			if _, err := f.ReadAt(buf, off); err == nil {
				return nil
			}
		}
		g, err := os.Open(r.s.Path)
		if err != nil {
			return err
		}
		r.g = g
	}
	_, err := r.g.ReadAt(buf, off)
	return err
}

func (r *fileReader) close() {
	if r.g != nil {
		r.g.Close()
	}
}

// read reads n's entry back from the file.
func (r *fileReader) read(n *Node) (entry, bool) {
	var e entry
	if n.off < 0 {
		return e, false
	}
	buf := make([]byte, n.size)
	if r.readAt(buf, n.off) != nil {
		return e, false
	}
	if json.Unmarshal(buf, &e) != nil || (e.ID != "" && e.ID != n.ID) {
		return entry{}, false
	}
	if e.Message != nil {
		r.resolve(e.Message.Blocks)
	}
	for _, m := range e.Messages {
		r.resolve(m.Blocks)
	}
	return e, true
}

// resolve puts the data of the blobs that blocks refer to back in place.
// A blob the file lacks (a copy made by an older tego) leaves a note.
func (r *fileReader) resolve(blocks []llm.Block) {
	if r.noMedia {
		return
	}
	for i := range blocks {
		b := &blocks[i]
		r.resolve(b.Images)
		if b.Type != blockRef {
			continue
		}
		sha := strings.TrimPrefix(b.Data, refPrefix)
		data, ok := r.blob(sha)
		if !ok {
			r.s.mu.Lock()
			as, aliased := r.s.alias[sha]
			r.s.mu.Unlock()
			if aliased {
				if data, ok = r.blob(as.to); ok && as.mediaType != "" {
					b.MediaType = as.mediaType
				}
			}
		}
		if !ok {
			*b = llm.Block{Type: llm.BlockText, Text: fmt.Sprintf("[%s %s is missing from the session file]", b.Name, b.MediaType)}
			continue
		}
		b.Type, b.Name, b.Data = llm.BlockType(b.Name), "", data
	}
}

func (r *fileReader) blob(sha string) (string, bool) {
	if d, ok := r.blobs[sha]; ok {
		return d, true
	}
	r.s.mu.Lock()
	loc, ok := r.s.blobs[sha]
	r.s.mu.Unlock()
	if !ok {
		return "", false
	}
	buf := make([]byte, loc.size)
	if r.readAt(buf, loc.off) != nil {
		return "", false
	}
	var e struct {
		Type string `json:"type"`
		SHA  string `json:"sha"`
		Data string `json:"data"`
	}
	if json.Unmarshal(buf, &e) != nil || e.Type != "blob" || e.SHA != sha {
		return "", false
	}
	if r.blobs == nil {
		r.blobs = map[string]string{}
	}
	r.blobs[sha] = e.Data
	return e.Data, true
}

// message is n's whole message.
func (r *fileReader) message(n *Node) llm.Message {
	if n.full != nil {
		return *n.full
	}
	if e, ok := r.read(n); ok && e.Message != nil {
		return *e.Message
	}
	return *n.Message // the file is gone: its outline is all there is
}

func (r *fileReader) replacement(n *Node) []llm.Message {
	if n.repl != nil {
		return n.repl
	}
	if e, ok := r.read(n); ok && e.Messages != nil {
		return e.Messages
	}
	return []llm.Message{}
}

// Replacement is the history compaction node n replaced the path's with.
func (s *Session) Replacement(n *Node) []llm.Message {
	if s == nil || n == nil || !n.compaction {
		return nil
	}
	r := s.reader()
	defer r.close()
	return r.replacement(n)
}

// SetTitle records a (generated) session title; the last one wins.
// Rename sets the title of the session file at path without loading it.
func Rename(path, title string) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	return (&Session{Path: path, f: f, torn: true}).SetTitle(title) // torn: its end is checked first
}

func (s *Session) SetTitle(title string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.Title = title
	s.mu.Unlock()
	_, _, err := s.write(entry{Type: "title", Title: title, Time: time.Now().Unix()})
	return err
}

// SetGoal records the /goal condition, "" when it is cleared, so a resumed
// session keeps working toward it.
func (s *Session) SetGoal(cond string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.goal == cond {
		s.mu.Unlock()
		return nil
	}
	s.goal = cond
	s.mu.Unlock()
	_, _, err := s.write(entry{Type: "goal", Goal: cond, Time: time.Now().Unix()})
	return err
}

// SetAgent records the agent the session runs as (tego --agent), "" when
// it runs as none, so a resumed session goes on as that agent.
func (s *Session) SetAgent(name string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.agent == name {
		s.mu.Unlock()
		return nil
	}
	s.agent = name
	s.mu.Unlock()
	_, _, err := s.write(entry{Type: "agent", Agent: name, Time: time.Now().Unix()})
	return err
}

// Agent is the agent the session runs as, "" if none.
func (s *Session) Agent() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.agent
}

// Goal is the /goal condition set, "" if none.
func (s *Session) Goal() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.goal
}

func (s *Session) appendNode(e entry) error {
	if s == nil {
		return nil
	}
	e.ID, e.Parent, e.Time = randHex(4), s.leaf, time.Now().Unix()
	for s.nodes[e.ID] != nil {
		e.ID = randHex(4)
	}
	off, size, err := s.write(e)
	if err != nil {
		return err
	}
	n := &Node{ID: e.ID, Parent: e.Parent, Time: time.Unix(e.Time, 0), Message: outline(e.Message),
		compaction: e.Type == "compaction", off: off, size: size}
	if off < 0 { // not in a file: kept whole
		n.full = e.Message
		if n.compaction {
			n.repl = append([]llm.Message{}, e.Messages...)
		}
	}
	s.add(n)
	return nil
}

// Append adds m as a child of the leaf and makes it the new leaf.
func (s *Session) Append(m llm.Message) error {
	return s.appendNode(entry{Type: "message", Message: &m})
}

// Compacted records that the active path's history was replaced wholesale.
func (s *Session) Compacted(msgs []llm.Message) error {
	return s.appendNode(entry{Type: "compaction", Messages: msgs})
}

// LeafTime is when the active path's last node was written (zero if
// unknown).
func (s *Session) LeafTime() time.Time {
	if s == nil {
		return time.Time{}
	}
	if n := s.nodes[s.leaf]; n != nil && n.Time.Unix() > 0 {
		return n.Time
	}
	return time.Time{}
}

// Leaf is the id of the active path's last node.
func (s *Session) Leaf() string {
	if s == nil {
		return ""
	}
	return s.leaf
}

// History is the conversation along the path ending at id ("" = empty).
func (s *Session) History(id string) []llm.Message {
	if s == nil {
		return nil
	}
	return s.history(id, false)
}

// history is History, or with outlines only the messages after the last
// compaction (the compaction is still read whole).
func (s *Session) history(id string, outlines bool) []llm.Message {
	r := s.reader()
	defer r.close()
	var rev []*Node
	var base []llm.Message
	for n := s.nodes[id]; n != nil; n = s.nodes[n.Parent] {
		if n.compaction {
			base = r.replacement(n)
			break
		}
		rev = append(rev, n)
	}
	out := make([]llm.Message, 0, len(base)+len(rev))
	out = append(out, base...)
	for i := len(rev) - 1; i >= 0; i-- {
		if outlines {
			out = append(out, *rev[i].Message)
		} else {
			out = append(out, r.message(rev[i]))
		}
	}
	return out
}

// Checkout moves the leaf to id ("" = start over) and returns that path's
// history. The next Append branches from there; nothing is deleted.
func (s *Session) Checkout(id string) ([]llm.Message, error) {
	if id != "" {
		if _, ok := s.nodes[id]; !ok {
			return nil, fmt.Errorf("no node %q in session", id)
		}
	}
	if _, _, err := s.write(entry{Type: "leaf", ID: id}); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.leaf = id
	s.mu.Unlock()
	return s.History(id), nil
}

// TreeRow is one node in depth-first display order.
type TreeRow struct {
	Node   *Node
	Depth  int  // increases below nodes with more than one child
	OnPath bool // part of the active path
	Branch bool // first node of a branch (its parent has several children)
}

// ActivePath returns the nodes of the active path after its last compaction
// node (inclusive), oldest first. History(Leaf()) is the compaction's
// replacement messages followed by these nodes' messages.
func (s *Session) ActivePath() []*Node {
	if s == nil {
		return nil
	}
	var rev []*Node
	for n := s.nodes[s.leaf]; n != nil; n = s.nodes[n.Parent] {
		rev = append(rev, n)
		if n.compaction {
			break
		}
	}
	out := make([]*Node, len(rev))
	for i, n := range rev {
		out[len(rev)-1-i] = n
	}
	return out
}

// ContinueFrom is the node to check out to continue right after n. For an
// assistant message with tool calls that is its tool-results child (on the
// active path if possible), so no call is left without a result; when it
// has none (tego stopped while the calls ran), n itself, and the agent marks
// them interrupted.
func (s *Session) ContinueFrom(n *Node) (string, error) {
	m := n.Message
	if m == nil || m.Role != llm.RoleAssistant {
		return n.ID, nil
	}
	calls := false
	for _, b := range m.Blocks {
		calls = calls || b.Type == llm.BlockToolUse
	}
	if !calls {
		return n.ID, nil
	}
	onPath := map[string]bool{}
	for p := s.nodes[s.leaf]; p != nil; p = s.nodes[p.Parent] {
		onPath[p.ID] = true
	}
	var pick *Node
	for _, c := range n.Children {
		if c.Message == nil || c.Message.Role != llm.RoleUser {
			continue
		}
		if pick == nil || onPath[c.ID] {
			pick = c
		}
	}
	if pick == nil {
		return n.ID, nil
	}
	return pick.ID, nil
}

// Tree lists every node depth-first, children in creation order.
func (s *Session) Tree() []TreeRow {
	onPath := map[string]bool{}
	for n := s.nodes[s.leaf]; n != nil; n = s.nodes[n.Parent] {
		onPath[n.ID] = true
	}
	var rows []TreeRow
	var walk func(nodes []*Node, depth int)
	walk = func(nodes []*Node, depth int) {
		for _, n := range nodes {
			branch := len(nodes) > 1
			d := depth
			if branch {
				d++
			}
			// Iterate linear chains without recursion to keep deep sessions cheap.
			for {
				rows = append(rows, TreeRow{Node: n, Depth: d, OnPath: onPath[n.ID], Branch: branch})
				branch = false
				if len(n.Children) != 1 {
					break
				}
				n = n.Children[0]
			}
			if len(n.Children) > 1 {
				walk(n.Children, d)
			}
		}
	}
	walk(s.roots, 0)
	return rows
}

func (s *Session) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		return nil
	}
	err := s.f.Close()
	s.f = nil
	return err
}

// Delete moves a session file to the Trash when it can (see CanTrash), else
// removes it. Only files inside base's session store are deleted.
func Delete(base, path string) error {
	root, err := filepath.Abs(filepath.Join(base, "sessions"))
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(root, abs); err != nil || strings.HasPrefix(rel, "..") || !strings.HasSuffix(abs, ".jsonl") {
		return fmt.Errorf("%s is not a tego session", path)
	}
	if !moveToTrash(abs) {
		if err := os.Remove(abs); err != nil {
			return err
		}
	}
	_ = os.Remove(filepath.Dir(abs)) // drop the project folder once it is empty
	return nil
}

// CanTrash reports whether Delete moves sessions to the Trash (a `trash`
// command exists, as on macOS 15+) rather than removing them for good.
func CanTrash() bool {
	if trashCommand == "" {
		return false
	}
	_, err := exec.LookPath(trashCommand)
	return err == nil
}

// trashCommand moves files to the Trash; tests clear it.
var trashCommand = "trash"

func moveToTrash(path string) bool {
	if !CanTrash() {
		return false
	}
	bin, _ := exec.LookPath(trashCommand)
	return exec.Command(bin, path).Run() == nil
}

// FirstPrompt is the first user text in msgs, whitespace-collapsed and
// truncated to max runes.
func FirstPrompt(msgs []llm.Message, max int) string {
	for _, m := range msgs {
		if m.Role != llm.RoleUser {
			continue
		}
		for _, b := range m.Blocks {
			if b.Type == llm.BlockText && b.Text != "" {
				return Oneline(b.Text, max)
			}
		}
	}
	return ""
}

// Oneline collapses whitespace and truncates to max runes.
func Oneline(s string, max int) string {
	t := strings.Join(strings.Fields(s), " ")
	if r := []rune(t); len(r) > max {
		t = string(r[:max-1]) + "…"
	}
	return t
}
