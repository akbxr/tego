package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/akbxr/tego/internal/llm"
)

// The system prompt has the instruction files of the folder the session
// works in and of its parents (LoadContextFiles). A subfolder's are not in
// it: a session started in ~/projects/games never read
// games/duel/AGENTS.md. Those reach the model when a tool first works in
// the subfolder (reads, edits or searches a file there, or a shell command
// names one), once per conversation and beside the tool results: the system
// prompt and its cache stay as they are. A compaction carries them over,
// read again from disk.
//
// A rule the user adds with /remember goes the same way for the session it
// is added in (Remember): the file it is written to is in the system prompt
// only from the next session on.

const (
	folderNoteOpen   = `<folder-instructions path=`
	rememberNoteOpen = `<remembered path=`
	// carriedHeading starts what a compaction carries over of both, inside
	// its summary and before the todo list.
	carriedHeading = "\n\nInstructions given during the conversation, as they are now (they hold as before):\n"
)

var folderNoteRe = regexp.MustCompile(`<folder-instructions path="([^"]+)">`)

// skippedFolder reports a folder whose instruction files are not passed on:
// dependencies and hidden folders hold other people's files, and an
// AGENTS.md there was not written for this project.
func skippedFolder(name string) bool {
	switch name {
	case "node_modules", "vendor", "third_party", "site-packages", "venv", "Pods", "bower_components":
		return true
	}
	return strings.HasPrefix(name, ".")
}

// touched is the paths call works on, as the model wrote them: the path of
// a file tool, and for a shell command every word that could be one.
func touched(call llm.Block) []string {
	switch call.Name {
	case "read", "edit", "write", "grep", "glob":
		var in struct {
			Path string `json:"path"`
		}
		if json.Unmarshal(call.Input, &in) != nil || in.Path == "" || strings.Contains(in.Path, "://") {
			return nil
		}
		return []string{in.Path}
	case "bash":
		var in struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(call.Input, &in) != nil {
			return nil
		}
		return shellWords(in.Command)
	}
	return nil
}

// shellWordsMax bounds the words of one command looked at.
const shellWordsMax = 48

// shellWords is the words of a shell command that may name a file or a
// folder: split at spaces, quotes and operators, without options, globs
// and variables.
func shellWords(cmd string) []string {
	var out []string
	seen := map[string]bool{}
	for _, w := range strings.FieldsFunc(cmd, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("\"'`;|&()<>=,:", r)
	}) {
		if len(w) > 256 || strings.HasPrefix(w, "-") || strings.ContainsAny(w, "*?$[]{}\\") || seen[w] {
			continue
		}
		seen[w] = true
		if out = append(out, w); len(out) == shellWordsMax {
			break
		}
	}
	return out
}

// foldersOf is the folders below root that p lies in, outermost first: for
// root/a/b/c.go, root/a and root/a/b. None when p is not below root, or
// lies in a folder that is skipped.
func foldersOf(root, p string) []string {
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[2:])
		}
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(root, p)
	}
	p = filepath.Clean(p)
	if st, err := os.Stat(p); err != nil || !st.IsDir() {
		p = filepath.Dir(p)
	}
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil
	}
	var out []string
	d := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if skippedFolder(part) {
			return nil
		}
		d = filepath.Join(d, part)
		out = append(out, d)
	}
	return out
}

// instructionFiles is the instruction files a folder has, as
// LoadContextFiles takes them: AGENTS.md or else CLAUDE.md, and
// .tego/AGENTS.md.
func instructionFiles(dir string) []ContextFile {
	var out []ContextFile
	f, ok := loadContextFile(filepath.Join(dir, "AGENTS.md"))
	if !ok {
		f, ok = loadContextFile(filepath.Join(dir, "CLAUDE.md"))
	}
	if ok {
		out = append(out, f)
	}
	if f, ok := loadContextFile(filepath.Join(dir, ".tego", "AGENTS.md")); ok {
		out = append(out, f)
	}
	return out
}

// folderNote is f as the model gets it.
func (a *Agent) folderNote(f ContextFile) string {
	dir := filepath.Dir(f.Path)
	if filepath.Base(dir) == ".tego" {
		dir = filepath.Dir(dir)
	}
	if rel, err := filepath.Rel(a.Folder, dir); err == nil {
		dir = rel
	}
	return fmt.Sprintf("<folder-instructions path=%q>\nThe instruction file of the folder %s, which tego passes on now that you work there. "+
		"Follow it for work in that folder; there it takes precedence over the project instructions in the system prompt.\n\n%s\n</folder-instructions>",
		f.Path, filepath.ToSlash(dir)+"/", strings.TrimSpace(f.Content))
}

// folderNotes is the instruction files of the subfolders call works in
// that the conversation has not had, marked as had; "" when there are
// none, as for an agent without a folder.
func (a *Agent) folderNotes(call llm.Block) string {
	if a.Folder == "" {
		return ""
	}
	paths := touched(call)
	if len(paths) == 0 {
		return ""
	}
	var notes []string
	looked := map[string]bool{}
	for _, p := range paths {
		for _, dir := range foldersOf(a.Folder, p) {
			if looked[dir] {
				continue
			}
			looked[dir] = true
			for _, f := range instructionFiles(dir) {
				a.toolMu.Lock()
				had := a.ruled[f.Path]
				if !had {
					if a.ruled == nil {
						a.ruled = map[string]bool{}
					}
					a.ruled[f.Path] = true
				}
				a.toolMu.Unlock()
				if !had {
					notes = append(notes, a.folderNote(f))
				}
			}
		}
	}
	return strings.Join(notes, "\n\n")
}

// FolderInstructions lists the subfolders' instruction files the
// conversation has, sorted.
func (a *Agent) FolderInstructions() []string {
	a.toolMu.Lock()
	defer a.toolMu.Unlock()
	out := make([]string, 0, len(a.ruled))
	for p := range a.ruled {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// Remember passes on a rule the user added to the instruction file at
// path: with the next request, and again after a compaction or a rewind
// that leaves it out, as the system prompt of this session was written
// before it.
func (a *Agent) Remember(path, rule string) {
	note := fmt.Sprintf("<remembered path=%q>\nThe user added this to their instructions (%s). Follow it from now on:\n%s\n</remembered>", path, path, strings.TrimSpace(rule))
	a.toolMu.Lock()
	a.remembered = append(a.remembered, note)
	a.heldNotes = append(a.heldNotes, note)
	a.toolMu.Unlock()
}

// carriedNotes is what a compaction that keeps tail verbatim carries over
// of the instructions given during the conversation: the subfolders' files,
// read again, and the rules remembered, less those tail still has. A file
// that is gone is forgotten.
func (a *Agent) carriedNotes(tail []llm.Message) string {
	kept := historyText(tail, folderNoteOpen, rememberNoteOpen)
	var notes []string
	for _, p := range a.FolderInstructions() {
		if strings.Contains(kept, fmt.Sprintf("%s%q>", folderNoteOpen, p)) {
			continue
		}
		f, ok := loadContextFile(p)
		if !ok {
			a.toolMu.Lock()
			delete(a.ruled, p)
			a.toolMu.Unlock()
			continue
		}
		notes = append(notes, a.folderNote(f))
	}
	a.toolMu.Lock()
	for _, n := range a.remembered {
		if !strings.Contains(kept, n) {
			notes = append(notes, n)
		}
	}
	a.toolMu.Unlock()
	if len(notes) == 0 {
		return ""
	}
	return carriedHeading + strings.Join(notes, "\n\n")
}

// historyText joins the texts of msgs that contain one of marks.
func historyText(msgs []llm.Message, marks ...string) string {
	var b strings.Builder
	for _, m := range msgs {
		for _, bl := range m.Blocks {
			text := bl.Content
			if bl.Type == llm.BlockText {
				text = bl.Text
			}
			for _, mark := range marks {
				if strings.Contains(text, mark) {
					b.WriteString(text)
					b.WriteByte('\n')
					break
				}
			}
		}
	}
	return b.String()
}

// ruledFromHistory takes the subfolders' instruction files msgs carry as
// had (a resumed or branched conversation, a rewind), with those held for
// the next request, and holds the remembered rules msgs lack for it.
func (a *Agent) ruledFromHistory(msgs []llm.Message) {
	text := historyText(msgs, folderNoteOpen, rememberNoteOpen)
	ruled := map[string]bool{}
	a.toolMu.Lock()
	text += strings.Join(a.heldNotes, "\n")
	for _, m := range folderNoteRe.FindAllStringSubmatch(text, -1) {
		ruled[m[1]] = true
	}
	a.ruled = ruled
	for _, n := range a.remembered {
		if !strings.Contains(text, n) {
			a.heldNotes = append(a.heldNotes, n)
		}
	}
	a.toolMu.Unlock()
}
