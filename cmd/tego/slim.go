package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"strings"

	"github.com/akbxr/tego/internal/agent"
	"github.com/akbxr/tego/internal/config"
	"github.com/akbxr/tego/internal/images"
	"github.com/akbxr/tego/internal/peer"
	"github.com/akbxr/tego/internal/session"
)

// A session file keeps what a subagent would be resumed from, with every
// image it read, long after it can be: in a session with hundreds of
// subagents that is nearly all of the file. session.Slim writes the file
// again without it; here is when: `tego slim`, and by itself when a
// session with much of it is opened.

var (
	slimOpenFrom int64 = 64 << 20 // the smallest file looked at when it is opened
	slimOpenDead int64 = 32 << 20 // ... and how much of it nothing reads, at least a quarter of it, for it to be slimmed
)

const slimUsage = `usage: tego slim [-n] [session…]

Writes session files again without what nothing reads any more:
  - the records of ended subagents that can no longer be resumed (a session
    takes back its latest ` + "8" + `), and the images, video and sound only they saw
  - large PNGs become JPEGs where that halves them
Messages, compactions and branches stay as they are. Without a session,
every session of every project is done; one open in a running tego is
skipped (it is slimmed when it is next opened).

  -n, --dry-run   say what would be left out, and change nothing`

func slimOptions() session.SlimOptions {
	return session.SlimOptions{KeepSubagents: agent.ResumableSubagents, Reencode: images.Slim, Try: images.Slimmable}
}

// openElsewhere is the sessions the running tegos have open, by id.
func openElsewhere(base string) map[string]bool {
	open := map[string]bool{}
	for _, o := range peer.List(context.Background(), base) {
		if o.PID != os.Getpid() {
			open[o.ID] = true
		}
	}
	return open
}

func fmtSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GB", float64(n)/(1<<30))
	case n >= 10<<20:
		return fmt.Sprintf("%d MB", n>>20)
	}
	return fmtBytes(int(n))
}

// slimSaid is what a slimming took out, for one line.
func slimSaid(r session.SlimResult) string {
	var parts []string
	if r.Subagents > 0 {
		parts = append(parts, "the records of "+plural(r.Subagents, "ended subagent"))
	}
	if r.Blobs > 0 {
		parts = append(parts, plural(r.Blobs, "media file")+" nothing refers to")
	}
	if r.Reencoded > 0 {
		parts = append(parts, plural(r.Reencoded, "PNG")+" stored as JPEG")
	}
	return strings.Join(parts, ", ")
}

func cmdSlim(cfg *config.Config, args []string) error {
	dry := false
	var refs []string
	for _, a := range args {
		switch {
		case a == "-h" || a == "--help":
			fmt.Println(slimUsage)
			return nil
		case a == "-n" || a == "--dry-run":
			dry = true
		case strings.HasPrefix(a, "-"):
			return fmt.Errorf("unknown flag %q\n\n%s", a, slimUsage)
		default:
			refs = append(refs, a)
		}
	}
	var files []session.Info
	if len(refs) == 0 {
		var err error
		if files, err = session.Files(cfg.Dir, ""); err != nil {
			return err
		}
	} else {
		cwd, _ := os.Getwd()
		for _, ref := range refs {
			path, err := session.Find(cfg.Dir, cwd, ref)
			if err != nil {
				return err
			}
			st, err := os.Stat(path)
			if err != nil {
				return err
			}
			files = append(files, session.Info{Path: path, Size: st.Size()})
		}
	}
	open := openElsewhere(cfg.Dir)
	var before, after int64
	var done, skipped int
	for _, f := range files {
		if len(refs) == 0 && f.Size < 1<<20 {
			continue // nothing in it to leave out
		}
		session.Describe(&f)
		name := f.Preview
		id := strings.TrimSuffix(f.Path[strings.LastIndexByte(f.Path, os.PathSeparator)+1:], ".jsonl")
		if name == "" {
			name = id
		}
		var p *session.SlimPlan
		err := session.ErrOpen
		if !open[id] {
			p, err = session.PlanSlim(f.Path, slimOptions())
		}
		if errors.Is(err, session.ErrOpen) {
			skipped++
			fmt.Printf("  %s (%s): open in a running tego, skipped\n", name, fmtSize(f.Size))
			continue
		}
		if err != nil {
			fmt.Printf("  %s: %v\n", name, err)
			continue
		}
		if dry {
			r := p.Result
			p.Close()
			if r.Dead() > 0 {
				fmt.Printf("  %s: %s, of which %s is %s; large PNGs would be tried as JPEG\n", name, fmtSize(r.Before), fmtSize(r.Dead()), slimSaid(r))
				before, after, done = before+r.Before, after+r.Before-r.Dead(), done+1
			}
			continue
		}
		r, err := p.Run()
		debug.FreeOSMemory() // re-encoding images takes tens of MB at a time
		if err != nil {
			fmt.Printf("  %s: %v\n", name, err)
			continue
		}
		if r.After < r.Before {
			fmt.Printf("  %s: %s → %s (%s)\n", name, fmtSize(r.Before), fmtSize(r.After), slimSaid(r))
			before, after, done = before+r.Before, after+r.After, done+1
		}
	}
	switch {
	case done == 0 && skipped > 0:
	case done == 0:
		fmt.Println("nothing to leave out")
	case dry:
		fmt.Printf("%s would shrink: %s → at most %s\n", plural(done, "session"), fmtSize(before), fmtSize(after))
	default:
		fmt.Printf("%s slimmed: %s → %s\n", plural(done, "session"), fmtSize(before), fmtSize(after))
	}
	if skipped > 0 {
		fmt.Printf("%s open in a running tego: each is slimmed when it is next opened (/restart there), if much of it is dead weight\n", plural(skipped, "session"))
	}
	return nil
}

// slimOnOpen slims the session file at path before it is opened, when it
// is large and much of it is read by nothing. say gets a line about it.
func slimOnOpen(cfg *config.Config, path string, say func(format string, a ...any)) {
	if !cfg.SlimEnabled() {
		return
	}
	st, err := os.Stat(path)
	if err != nil || st.Size() < slimOpenFrom {
		return
	}
	id := strings.TrimSuffix(st.Name(), ".jsonl")
	if openElsewhere(cfg.Dir)[id] {
		return
	}
	p, err := session.PlanSlim(path, slimOptions())
	if err != nil {
		return
	}
	if dead := p.Result.Dead(); dead < slimOpenDead || dead < st.Size()/4 {
		p.Close()
		return
	}
	say("slimming the session file (%s, of which %s is read by nothing)…", fmtSize(st.Size()), fmtSize(p.Result.Dead()))
	r, err := p.Run()
	debug.FreeOSMemory()
	if err != nil {
		say("the session file was left as it is: %v", err)
		return
	}
	say("session file %s → %s: without %s (tego slim does this for other sessions; \"slim_sessions\": false turns it off)", fmtSize(r.Before), fmtSize(r.After), slimSaid(r))
}
