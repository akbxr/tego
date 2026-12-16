package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/akbxr/tego/internal/audio"
	"github.com/akbxr/tego/internal/llm"
	"github.com/akbxr/tego/internal/video"
)

// A link to a video (YouTube, TikTok, a video file) is watched, not read as
// a page: yt-dlp downloads it, and read goes on as for a local video. The
// file stays in the temporary folder for a day, and the result names it, so
// that a later step (ffmpeg, another read of a part) uses it too.

const (
	linkEdge     = 720              // the height asked for: frames and clips are sent smaller
	linkMaxBytes = "500M"           // yt-dlp stops at a larger file
	linkMaxSecs  = 2 * 60 * 60      // a whole video longer than this is refused: a part is asked for
	linkTimeout  = 15 * time.Minute // one download
	linkKept     = 24 * time.Hour   // how long a downloaded video stays
	captionsMax  = 24 << 10         // bytes of captions in one result
)

// ytDLP is the downloader's command (tests name a stand-in).
var ytDLP = "yt-dlp"

var errNoYtDLP = errors.New("watching a video link needs yt-dlp on PATH (macOS: brew install yt-dlp; else: pipx install yt-dlp)")

// videoHosts are sites whose pages are a video; value: the paths that are
// one ("" any).
var videoHosts = map[string][]string{
	"youtube.com":       {"/watch", "/shorts/", "/live/", "/embed/", "/clip/"},
	"music.youtube.com": {"/watch"},
	"youtu.be":          {""},
	"tiktok.com":        {"/video/", "/t/"},
	"vm.tiktok.com":     {""},
	"vt.tiktok.com":     {""},
	"vimeo.com":         {""},
	"player.vimeo.com":  {"/video/"},
	"dailymotion.com":   {"/video/"},
	"twitch.tv":         {"/videos/", "/clip/"},
	"clips.twitch.tv":   {""},
	"streamable.com":    {""},
	"instagram.com":     {"/reel/", "/reels/", "/tv/"},
	"facebook.com":      {"/watch", "/reel/", "/videos/"},
	"fb.watch":          {""},
	"bilibili.com":      {"/video/"},
	"v.redd.it":         {""},
}

// videoLink reports a URL that is a video to watch: a page of a video
// site, or a link to a video file.
func videoLink(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, p := range []string{"www.", "m.", "mobile."} {
		host = strings.TrimPrefix(host, p)
	}
	if paths, ok := videoHosts[host]; ok {
		for _, p := range paths {
			if p == "" && len(u.Path) > 1 || p != "" && strings.Contains(u.Path, p) {
				return true
			}
		}
		return false
	}
	return video.HasExt(u.Path) || strings.HasSuffix(strings.ToLower(u.Path), ".m3u8")
}

// linkedVideo is a downloaded video link.
type linkedVideo struct {
	path                  string
	title, uploader, lang string
	duration              float64 // of the whole video, 0 unknown
	start, end            float64 // the part downloaded; both 0: all of it
}

func linkDir() string { return filepath.Join(os.TempDir(), "tego-links") }

// pruneLinks removes downloads older than linkKept.
func pruneLinks(dir string, now time.Time) {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if fi, err := e.Info(); err == nil && now.Sub(fi.ModTime()) > linkKept {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// fetchVideo downloads the video at link, or start..end seconds of it (end
// 0: to the end), unless a download of the same is still kept.
func fetchVideo(ctx context.Context, link string, start, end float64) (*linkedVideo, error) {
	bin, err := exec.LookPath(ytDLP)
	if err != nil {
		return nil, errNoYtDLP
	}
	dir := linkDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	pruneLinks(dir, time.Now())
	if v := keptVideo(link, start, end); v != nil {
		return v, nil
	}
	key := linkKey(link, start, end)
	meta := filepath.Join(dir, key+".meta")
	ctx, cancel := context.WithTimeout(ctx, linkTimeout)
	defer cancel()
	args := []string{"--no-playlist", "--no-warnings", "--no-progress",
		"-S", fmt.Sprintf("res:%d,ext:mp4:m4a", linkEdge), "--merge-output-format", "mp4", "--max-filesize", linkMaxBytes,
		"-o", filepath.Join(dir, key+".%(ext)s"), "--no-simulate",
		"--print", "after_move:%(filepath)s\t%(duration)s\t%(language)s\t%(uploader)s\t%(title)s"}
	if start > 0 || end > 0 {
		to := "inf"
		if end > 0 {
			to = strconv.FormatFloat(end, 'f', -1, 64)
		}
		args = append(args, "--download-sections", fmt.Sprintf("*%s-%s", strconv.FormatFloat(max(start, 0), 'f', -1, 64), to))
	} else {
		args = append(args, "--match-filter", fmt.Sprintf("duration<=?%d", linkMaxSecs))
	}
	cmd := exec.CommandContext(ctx, bin, append(args, "--", link)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("downloading %s took longer than %v: read a part of it with start and end", link, linkTimeout)
	}
	line := lastLine(stdout.String(), "\t")
	v := parseLinkMeta(line)
	if v == nil {
		why := ytError(stderr.String() + "\n" + stdout.String())
		switch {
		case strings.Contains(stdout.String()+stderr.String(), "does not pass filter"):
			return nil, fmt.Errorf("%s is longer than %d hours: read a part of it with start and end (seconds)", link, linkMaxSecs/3600)
		case why != "":
			return nil, fmt.Errorf("yt-dlp could not download %s: %s", link, why)
		case runErr != nil:
			return nil, fmt.Errorf("yt-dlp could not download %s: %v", link, runErr)
		}
		return nil, fmt.Errorf("yt-dlp downloaded nothing from %s (no video there, or it is larger than %s: read a part of it with start and end)", link, linkMaxBytes)
	}
	if _, err := os.Stat(v.path); err != nil {
		return nil, fmt.Errorf("yt-dlp did not leave the video it reported (%s)", v.path)
	}
	os.WriteFile(meta, []byte(line), 0o600)
	v.start, v.end = start, end
	return v, nil
}

func linkKey(link string, start, end float64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%g\x00%g", link, start, end)))
	return hex.EncodeToString(sum[:8])
}

// keptVideo is the download of start..end of link that is still kept, or
// nil; it is then kept another day.
func keptVideo(link string, start, end float64) *linkedVideo {
	meta := filepath.Join(linkDir(), linkKey(link, start, end)+".meta")
	data, err := os.ReadFile(meta)
	if err != nil {
		return nil
	}
	v := parseLinkMeta(string(data))
	if v == nil {
		return nil
	}
	if _, err := os.Stat(v.path); err != nil {
		return nil
	}
	now := time.Now()
	os.Chtimes(v.path, now, now)
	os.Chtimes(meta, now, now)
	v.start, v.end = start, end
	return v
}

// parseLinkMeta reads the line fetchVideo has yt-dlp print.
func parseLinkMeta(line string) *linkedVideo {
	f := strings.SplitN(strings.TrimSpace(line), "\t", 5)
	if len(f) != 5 || f[0] == "" {
		return nil
	}
	na := func(s string) string {
		if s == "NA" {
			return ""
		}
		return s
	}
	v := &linkedVideo{path: f[0], lang: na(f[2]), uploader: na(f[3]), title: na(f[4])}
	v.duration, _ = strconv.ParseFloat(f[1], 64)
	return v
}

// lastLine is the last line of s that contains has.
func lastLine(s, has string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.Contains(lines[i], has) {
			return lines[i]
		}
	}
	return ""
}

// ytError is yt-dlp's last error line, without its prefix.
func ytError(out string) string {
	line := lastLine(out, "ERROR:")
	_, msg, _ := strings.Cut(line, "ERROR:")
	if r := []rune(strings.TrimSpace(msg)); len(r) > 400 {
		return string(r[:400]) + "…"
	}
	return strings.TrimSpace(msg)
}

// describe is the line before what was read of v: what the link is and
// where its file is.
func (v *linkedVideo) describe(link string) string {
	var b strings.Builder
	b.WriteString("Video link " + link)
	if v.title != "" {
		fmt.Fprintf(&b, ": %q", v.title)
	}
	if v.uploader != "" {
		b.WriteString(" by " + v.uploader)
	}
	if v.duration > 0 {
		b.WriteString(", " + video.Stamp(v.duration) + " long")
	}
	b.WriteString(". Downloaded to " + v.path + " (kept for a day)")
	if v.start > 0 || v.end > 0 {
		to := "the end"
		if v.end > 0 {
			to = video.Stamp(v.end)
		}
		fmt.Fprintf(&b, ": that file is the part from about %s to %s, and the times below count from its start", video.Stamp(max(v.start, 0)), to)
	}
	return b.String() + ".\n"
}

// readLink downloads the video at link and reads it as read does a video
// file. start and end choose the part downloaded.
func (t *readTool) readLink(ctx context.Context, link string, o video.Options) (string, []llm.Block, error) {
	if !video.Available() {
		return "", nil, video.ErrNoFFmpeg
	}
	// The part asked for is cut from the whole video when that is here
	// already; else only the part is downloaded.
	v, part := keptVideo(link, 0, 0), video.Options{Start: o.Start, End: o.End, Frames: o.Frames}
	if v == nil {
		var err error
		if v, err = fetchVideo(ctx, link, o.Start, o.End); err != nil {
			return "", nil, err
		}
		part = video.Options{Frames: o.Frames}
	}
	text, blocks, err := t.readVideo(ctx, v.path, part)
	if errors.Is(err, video.ErrNoVideo) { // sound only
		text, blocks, err = t.readAudio(ctx, v.path, audio.Options{Start: part.Start, End: part.End})
	}
	if err != nil {
		return "", nil, err
	}
	text = v.describe(link) + text
	// A model that neither hears the sound nor gets a transcript of it
	// gets the site's captions, where it has some.
	if !TakesAudio(ctx) && !audio.CanTranscribe() {
		c := *v
		c.start, c.end = o.Start, o.End
		text += captions(ctx, link, &c)
	}
	return text, blocks, nil
}

// captions is the captions of the video at link for the part v is, after
// a newline; "" when the site has none or they can't be had (YouTube often
// refuses them for a while).
func captions(ctx context.Context, link string, v *linkedVideo) string {
	bin, err := exec.LookPath(ytDLP)
	if err != nil {
		return ""
	}
	lang := v.lang
	if lang == "" {
		lang = "en"
	}
	base := strings.TrimSuffix(v.path, filepath.Ext(v.path)) + ".subs"
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--no-playlist", "--no-warnings", "--no-progress", "--skip-download",
		"--write-subs", "--write-auto-subs", "--sub-langs", lang, "--sub-format", "vtt", "-o", base+".%(ext)s", "--", link)
	cmd.Run() // a failure leaves no file
	files, _ := filepath.Glob(base + ".*.vtt")
	if len(files) == 0 {
		return ""
	}
	data, err := os.ReadFile(files[0])
	for _, f := range files {
		os.Remove(f)
	}
	if err != nil {
		return ""
	}
	end := v.end
	if end <= 0 {
		end = 1e12
	}
	lines := vttLines(string(data), v.start, end)
	if len(lines) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\nThe site's captions (%s", lang)
	if v.start > 0 || v.end > 0 {
		b.WriteString("; times as in the whole video")
	}
	b.WriteString("):\n")
	for i, l := range lines {
		if b.Len()+len(l) > captionsMax {
			fmt.Fprintf(&b, "[%d more caption lines: read a part with start and end for them]\n", len(lines)-i)
			break
		}
		b.WriteString(l + "\n")
	}
	return strings.TrimSuffix(b.String(), "\n")
}

var (
	vttCueRe = regexp.MustCompile(`^(?:(\d+):)?(\d\d):(\d\d\.\d+) --> (?:(\d+):)?(\d\d):(\d\d\.\d+)`)
	vttTagRe = regexp.MustCompile(`<[^>]*>`)
)

// vttLines is the text of a WebVTT file between from and to seconds, a
// line for each new line of caption with the time it starts. Automatic
// captions repeat the line before in every cue: a line is given once.
func vttLines(vtt string, from, to float64) []string {
	var out []string
	at, in := 0.0, false
	last := ""
	for _, l := range strings.Split(strings.ReplaceAll(vtt, "\r\n", "\n"), "\n") {
		if m := vttCueRe.FindStringSubmatch(l); m != nil {
			n := func(i int) float64 { v, _ := strconv.ParseFloat(m[i], 64); return v }
			at = n(1)*3600 + n(2)*60 + n(3)
			endAt := n(4)*3600 + n(5)*60 + n(6)
			in = endAt >= from && at <= to
			continue
		}
		if l == "" { // a cue ends at an empty line; automatic captions have lines of one space inside
			in = false
			continue
		}
		if !in {
			continue
		}
		text := strings.TrimSpace(strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">", "&nbsp;", " ").Replace(vttTagRe.ReplaceAllString(l, "")))
		if text == "" || text == last {
			continue
		}
		last = text
		out = append(out, "["+video.Stamp(at)+"] "+text)
	}
	return out
}
