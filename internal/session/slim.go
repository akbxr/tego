package session

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"

	"github.com/akbxr/tego/internal/llm"
)

// A session file only grows: what it holds for a subagent to be resumed
// stays when the subagent no longer can be, with every image it looked at.
// In a long session with many subagents that is most of the file. Slim
// writes the file again without it:
//
//   - the records of ended subagents past the latest KeepSubagents of the
//     active path, which is as many as a session takes back to resume;
//   - the media nothing that is left refers to;
//   - media Reencode makes smaller (a large PNG as a JPEG) is stored so,
//     under an alias entry (see the package comment).
//
// Every message, compaction and branch stays as it is, line for line.

// A session file is replaced only while no tego has it open: an open
// session holds a shared lock on its file and a slimming an exclusive one.
// (A tego older than this takes none; cmd/tego asks the running ones which
// sessions they have open.)

// ErrOpen: the session is open in a running tego.
var ErrOpen = errors.New("the session is open in a running tego")

// lockOpen marks f as an open session's file, waiting for a slimming of
// it to end.
func lockOpen(f *os.File) {
	for {
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != syscall.EINTR {
			return // without locks (a file system that has none) it is as before
		}
	}
}

// openHeld opens the session file at path for appending and marks it
// open. A slimming that ended meanwhile put another file there: that one
// is opened then.
func openHeld(path string) (*os.File, error) {
	for try := 0; ; try++ {
		f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0o600)
		if err != nil {
			return nil, err
		}
		lockOpen(f)
		mine, err1 := f.Stat()
		there, err2 := os.Stat(path)
		if err1 != nil || err2 != nil || os.SameFile(mine, there) || try == 4 {
			return f, nil
		}
		f.Close()
	}
}

// SlimOptions say what Slim leaves out.
type SlimOptions struct {
	// KeepSubagents is how many of the active path's latest ended
	// subagents keep their records; negative keeps every record.
	KeepSubagents int
	// Reencode returns base64 media as smaller data of another media type;
	// ok false leaves it. Nil leaves all media as it is.
	Reencode func(data string) (mediaType, smaller string, ok bool)
	// Try reports whether Reencode is worth calling for data that starts
	// with head (its first slimHead bytes); nil tries all.
	Try func(head string) bool
}

// SlimResult is what a slimming took out of a file.
type SlimResult struct {
	Before, After int64 // the file's size
	Subagents     int   // ended subagents whose records were left out
	Records       int   // their records
	RecordBytes   int64
	Blobs         int // media nothing refers to any more
	BlobBytes     int64
	Reencoded     int // media stored smaller
	ReencodedFrom int64
	ReencodedTo   int64
}

// Dead is how many bytes of the file nothing reads.
func (r SlimResult) Dead() int64 { return r.RecordBytes + r.BlobBytes }

// SlimPlan is a file read for slimming: Result says what would be left
// out, and Run does it.
type SlimPlan struct {
	Result SlimResult // After and the re-encoding are known once Run

	path    string
	opts    SlimOptions
	src     *os.File // held: no tego opens the session meanwhile
	stat    os.FileInfo
	s       *Session
	keepRec map[string]bool // subagent records, by id; nil keeps all
	refs    map[string]bool // every sha that what stays refers to
	live    map[string]bool // the blobs that hold them
	aliases map[string]bool // the aliases they go through
}

// slimMsg is what slimming reads of a message: which media it refers to.
type slimMsg struct {
	Blocks []slimBlock `json:"content"`
}

type slimBlock struct {
	Type   llm.BlockType `json:"type"`
	Data   string        `json:"data"`
	Images []slimBlock   `json:"images"`
}

func (p *SlimPlan) refer(msgs []slimMsg) {
	var walk func(bs []slimBlock)
	walk = func(bs []slimBlock) {
		for _, b := range bs {
			walk(b.Images)
			if b.Type == blockRef && len(b.Data) > len(refPrefix) {
				p.refs[b.Data[len(refPrefix):]] = true
			}
		}
	}
	for _, m := range msgs {
		walk(m.Blocks)
	}
}

// PlanSlim reads the session file at path and works out what Slim would
// leave out: ErrOpen when a tego has the session open. The plan holds the
// file until it is Run or Closed.
func PlanSlim(path string, o SlimOptions) (p *SlimPlan, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			f.Close()
		}
	}()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == syscall.EWOULDBLOCK {
		return nil, ErrOpen
	}
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if there, err := os.Stat(path); err != nil || !os.SameFile(st, there) {
		return nil, errors.New("the session file was replaced meanwhile")
	}
	s, err := load(path)
	if err != nil {
		return nil, err
	}
	p = &SlimPlan{path: path, opts: o, src: f, stat: st, s: s, refs: map[string]bool{}, live: map[string]bool{}, aliases: map[string]bool{}}
	p.Result.Before = st.Size()

	// The records that stay: those the latest subagents' histories are
	// built from.
	if o.KeepSubagents >= 0 {
		p.keepRec = map[string]bool{}
		byID := make(map[string]*subRecord, len(s.subs))
		for _, r := range s.subs {
			byID[r.id] = r
		}
		latest := s.Subagents()
		if len(latest) > o.KeepSubagents {
			latest = latest[len(latest)-o.KeepSubagents:]
		}
		for _, l := range latest {
			for r := byID[l.ID]; r != nil && !p.keepRec[r.id]; r = byID[r.prev] {
				p.keepRec[r.id] = true
			}
		}
	}

	// What they and the session's own messages refer to.
	for _, n := range s.nodes {
		if n.off < 0 {
			continue
		}
		buf := make([]byte, n.size)
		var e struct {
			Message  *slimMsg  `json:"message"`
			Messages []slimMsg `json:"messages"`
		}
		if _, err := f.ReadAt(buf, n.off); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(buf, &e); err != nil {
			return nil, fmt.Errorf("message %s: %w", n.ID, err)
		}
		if e.Message != nil {
			p.refer([]slimMsg{*e.Message})
		}
		p.refer(e.Messages)
	}
	keys, kept := map[string]bool{}, map[string]bool{}
	for _, r := range s.subs {
		keys[r.key] = true
		if p.keepRec != nil && !p.keepRec[r.id] {
			p.Result.Records++
			p.Result.RecordBytes += int64(r.size) + 1
			continue
		}
		kept[r.key] = true
		msgs, err := slimRecord(f, r)
		if err != nil {
			return nil, fmt.Errorf("subagent record %s: %w", r.id, err)
		}
		p.refer(msgs)
	}
	p.Result.Subagents = len(keys) - len(kept)
	for sha := range p.refs {
		if _, ok := s.blobs[sha]; ok {
			p.live[sha] = true
		} else if as, ok := s.alias[sha]; ok {
			p.aliases[sha], p.live[as.to] = true, true
		}
	}
	for sha, loc := range s.blobs {
		if !p.live[sha] {
			p.Result.Blobs++
			p.Result.BlobBytes += int64(loc.size) + 1
		}
	}
	return p, nil
}

// slimRecord reads which media record r's messages refer to.
func slimRecord(f *os.File, r *subRecord) ([]slimMsg, error) {
	buf := make([]byte, r.size)
	if _, err := f.ReadAt(buf, r.off); err != nil {
		return nil, err
	}
	var e struct {
		ID   string `json:"id"`
		Gzip string `json:"gzip"`
	}
	if err := json.Unmarshal(buf, &e); err != nil || e.ID != r.id {
		return nil, errors.New("not where it was")
	}
	z, err := base64.StdEncoding.DecodeString(e.Gzip)
	if err != nil {
		return nil, err
	}
	zr, err := gzip.NewReader(bytes.NewReader(z))
	if err != nil {
		return nil, err
	}
	var msgs []slimMsg
	if err := json.NewDecoder(zr).Decode(&msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

var (
	aliasPrefix = []byte(`{"type":"alias",`)
	blobAny     = []byte(`{"type":"blob",`)
)

const (
	slimFrom = 64 << 10 // the shortest blob line Reencode is tried on
	slimHead = 16       // how much of its data Try sees
)

// worth reports whether writing the file again could make it smaller.
func (p *SlimPlan) worth() bool {
	if p.Result.Dead() > 0 {
		return true
	}
	if p.opts.Reencode == nil {
		return false
	}
	f := p.src
	head := make([]byte, slimHead)
	for sha := range p.live {
		loc := p.s.blobs[sha]
		if loc.size < slimFrom {
			continue
		}
		if p.opts.Try == nil {
			return true
		}
		// As blobLine has it; a line written another way is not tried.
		if _, err := f.ReadAt(head, loc.off+int64(len(blobPrefix)+len(sha)+len(blobData))); err == nil && p.opts.Try(string(head)) {
			return true
		}
	}
	return false
}

// Run writes the file again as planned, beside it, and puts it in the
// file's place once it reads back whole and is smaller; the file keeps the
// time it was last written. It is left as it was when that fails, or when
// it was written to since the plan was made.
func (p *SlimPlan) Run() (res SlimResult, err error) {
	defer p.Close()
	res = p.Result
	res.After = res.Before
	if !p.worth() {
		return res, nil
	}
	src := p.src
	if _, err = src.Seek(0, 0); err != nil {
		return res, err
	}
	tmp := filepath.Join(filepath.Dir(p.path), "."+filepath.Base(p.path)+".slim")
	dst, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return res, err
	}
	defer func() {
		if err != nil {
			dst.Close()
			_ = os.Remove(tmp)
		}
	}()

	var (
		mu      sync.Mutex // the writer, written, res and werr
		w       = bufio.NewWriterSize(dst, 1<<20)
		written = map[string]bool{}
		werr    error
		wg      sync.WaitGroup
		slots   = make(chan struct{}, min(max(runtime.NumCPU(), 1), 6))
	)
	put := func(parts ...string) { // mu is held
		for _, s := range parts {
			if _, err := w.WriteString(s); err != nil && werr == nil {
				werr = err
			}
		}
	}
	sc := bufio.NewScanner(src)
	sc.Buffer(make([]byte, 0, 64*1024), 256*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		switch {
		case bytes.HasPrefix(line, blobAny):
			sha, canon := blobLine(line)
			if !canon {
				var e struct {
					SHA string `json:"sha"`
				}
				if json.Unmarshal(line, &e) != nil {
					continue // a torn line: nothing reads it
				}
				sha = e.SHA
			}
			mu.Lock()
			skip := !p.live[sha] || written[sha]
			written[sha] = written[sha] || !skip
			mu.Unlock()
			if skip {
				continue
			}
			if !canon || p.opts.Reencode == nil || len(line) < slimFrom {
				break
			}
			at := len(blobPrefix) + len(sha) + len(blobData)
			if p.opts.Try != nil && !p.opts.Try(string(line[at:at+slimHead])) {
				break
			}
			whole := string(line) // the scanner takes its bytes back
			data := whole[at : len(whole)-len(blobEnd)]
			slots <- struct{}{}
			wg.Add(1)
			go func() {
				defer func() { <-slots; wg.Done() }()
				mt, small, ok := p.opts.Reencode(data)
				mu.Lock()
				defer mu.Unlock()
				if !ok || len(small) >= len(data) {
					put(whole, "\n")
					return
				}
				sum := sha256.Sum256([]byte(small))
				to := hex.EncodeToString(sum[:])
				alias, _ := json.Marshal(entry{Type: "alias", SHA: sha, To: to, MediaType: mt})
				n := len(alias) + 1
				if !written[to] {
					written[to] = true
					put(string(blobPrefix), to, string(blobData), small, string(blobEnd), "\n")
					n += len(blobPrefix) + len(to) + len(blobData) + len(small) + len(blobEnd) + 1
				}
				put(string(alias), "\n")
				res.Reencoded++
				res.ReencodedFrom += int64(len(whole)) + 1
				res.ReencodedTo += int64(n)
			}()
			continue
		case bytes.HasPrefix(line, subagentPrefix):
			var e struct {
				ID string `json:"id"`
			}
			if p.keepRec != nil && (json.Unmarshal(line, &e) != nil || !p.keepRec[e.ID]) {
				continue
			}
		case bytes.HasPrefix(line, aliasPrefix):
			var e struct {
				SHA string `json:"sha"`
			}
			if json.Unmarshal(line, &e) != nil || !p.aliases[e.SHA] {
				continue
			}
		}
		mu.Lock()
		if _, err := w.Write(line); err != nil && werr == nil {
			werr = err
		}
		put("\n")
		mu.Unlock()
	}
	wg.Wait()
	if err = errors.Join(sc.Err(), werr, w.Flush(), dst.Sync()); err != nil {
		return res, err
	}
	if err = dst.Close(); err != nil {
		return res, err
	}
	unchanged := func() (os.FileInfo, error) {
		now, err := os.Stat(p.path)
		if err == nil && (now.Size() != p.stat.Size() || !now.ModTime().Equal(p.stat.ModTime())) {
			err = errors.New("the session was written to meanwhile")
		}
		return now, err
	}
	if _, err = unchanged(); err != nil {
		return res, err
	}
	if err = p.check(tmp); err != nil {
		return res, fmt.Errorf("the slimmed file does not read back as the session: %w", err)
	}
	now, err := unchanged()
	if err != nil {
		return res, err
	}
	out, err := os.Stat(tmp)
	if err != nil {
		return res, err
	}
	if out.Size() >= now.Size() { // nothing gained: the file stays
		res.Subagents, res.Records, res.RecordBytes, res.Blobs, res.BlobBytes = 0, 0, 0, 0, 0
		res.Reencoded, res.ReencodedFrom, res.ReencodedTo = 0, 0, 0
		return res, os.Remove(tmp)
	}
	if err = os.Rename(tmp, p.path); err != nil {
		return res, err
	}
	_ = os.Chtimes(p.path, now.ModTime(), now.ModTime()) // a list sorts sessions by it
	res.After = out.Size()
	return res, nil
}

// Close lets go of the file of a plan that is not Run.
func (p *SlimPlan) Close() {
	if p.src != nil {
		p.src.Close()
		p.src = nil
	}
}

// check reads the slimmed file back: it holds the same tree, the records
// that were to stay, and the data of everything they refer to.
func (p *SlimPlan) check(tmp string) error {
	ns, err := load(tmp)
	if err != nil {
		return err
	}
	old := p.s
	if len(ns.nodes) != len(old.nodes) || ns.leaf != old.leaf {
		return fmt.Errorf("%d messages ending at %q, where the session has %d ending at %q", len(ns.nodes), ns.leaf, len(old.nodes), old.leaf)
	}
	for id, n := range old.nodes {
		if m := ns.nodes[id]; m == nil || m.Parent != n.Parent || m.size != n.size {
			return fmt.Errorf("message %s is not as it was", id)
		}
	}
	if ns.Title != old.Title || ns.goal != old.goal || ns.agent != old.agent || ns.Cwd != old.Cwd || ns.ForkOf != old.ForkOf {
		return errors.New("its title, goal, agent or folder changed")
	}
	want := len(old.subs) - p.Result.Records
	if len(ns.subs) != want {
		return fmt.Errorf("%d subagent records, where %d were to stay", len(ns.subs), want)
	}
	for sha := range p.refs {
		_, had := old.blobs[sha]
		if _, aliased := old.alias[sha]; !had && !aliased {
			continue // it was missing before
		}
		if _, ok := ns.blobs[sha]; ok {
			continue
		}
		if _, ok := ns.blobs[ns.alias[sha].to]; !ok {
			return fmt.Errorf("media %s is missing", sha[:min(12, len(sha))])
		}
	}
	return nil
}

// Slim rewrites the session file at path without what nothing reads any
// more (see SlimOptions). The file must not be open for writing.
func Slim(path string, o SlimOptions) (SlimResult, error) {
	p, err := PlanSlim(path, o)
	if err != nil {
		return SlimResult{}, err
	}
	return p.Run()
}
