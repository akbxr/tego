package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/akbxr/tego/internal/audio"
	"github.com/akbxr/tego/internal/llm"
)

func TestVideoLink(t *testing.T) {
	for _, link := range []string{
		"https://www.youtube.com/watch?v=jNQXAC9IVRw",
		"https://youtube.com/shorts/abc123",
		"https://m.youtube.com/watch?v=abc",
		"https://youtu.be/jNQXAC9IVRw?t=3",
		"https://www.tiktok.com/@someone/video/7301234567890",
		"https://vm.tiktok.com/ZMabc123/",
		"https://vimeo.com/76979871",
		"https://www.instagram.com/reel/Cabc/",
		"https://cdn.example.com/clips/intro.MP4?sig=1",
		"https://example.com/live/stream.m3u8",
	} {
		if !videoLink(link) {
			t.Errorf("%s is not taken for a video", link)
		}
	}
	for _, link := range []string{
		"https://www.youtube.com/",
		"https://www.youtube.com/@channel/videos",
		"https://www.youtube.com/results?search_query=x",
		"https://youtu.be/",
		"https://www.tiktok.com/@someone",
		"https://x.com/someone/status/2117687128444530893",
		"https://www.instagram.com/p/Cabc/",
		"https://github.com/yt-dlp/yt-dlp",
		"https://example.com/watch?v=1",
		"https://code.claude.com/docs/en/code-mode.md",
		"https://notyoutube.com.evil.example/watch?v=1",
		"https://example.com/a.png",
		"://bad",
	} {
		if videoLink(link) {
			t.Errorf("%s is taken for a video", link)
		}
	}
}

// Automatic captions repeat the line before in every cue and time each
// word; a line comes out once, at the time it starts.
func TestVTTLines(t *testing.T) {
	vtt := "WEBVTT\nKind: captions\nLanguage: en\n\n" +
		"00:00:01.200 --> 00:00:03.500 align:start position:0%\n \nall<00:00:01.500><c> right</c><00:00:01.800><c> so</c>\n\n" +
		"00:00:03.500 --> 00:00:03.510 align:start position:0%\nall right so\n \n\n" +
		"00:00:03.510 --> 00:00:06.000 align:start position:0%\nall right so\nhere<00:00:04.000><c> we</c><c> are &amp; go</c>\n\n" +
		"00:01:10.000 --> 00:01:12.000\nthe elephants\n\n" +
		"01:00:00.000 --> 01:00:02.000\nan hour in\n"
	got := strings.Join(vttLines(vtt, 0, 1e12), "|")
	if want := "[0:01.2] all right so|[0:03.5] here we are & go|[1:10.0] the elephants|[1:00:00.0] an hour in"; got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	if got := strings.Join(vttLines(vtt, 60, 80), "|"); got != "[1:10.0] the elephants" {
		t.Fatalf("a part: %q", got)
	}
}

// fakeYtDLP stands in for yt-dlp: it copies $FAKE_VIDEO to where -o says
// and prints the line asked for, writes $FAKE_SUBS as the captions, fails
// when $FAKE_FAIL is set, and logs its arguments to $FAKE_LOG.
const fakeYtDLP = `#!/bin/sh
echo "$*" >> "$FAKE_LOG"
out=""; subs=0; prev=""
for a in "$@"; do
  [ "$prev" = "-o" ] && out="$a"
  [ "$a" = "--skip-download" ] && subs=1
  prev="$a"
done
base=$(printf %s "$out" | sed 's/\.%(ext)s$//')
if [ "$subs" = 1 ]; then
  [ -n "$FAKE_SUBS" ] && cp "$FAKE_SUBS" "$base.en.vtt"
  exit 0
fi
if [ -n "$FAKE_FAIL" ]; then
  echo "WARNING: something" >&2
  echo "ERROR: [youtube] abc: Private video. Sign in if you've been granted access to this video" >&2
  exit 1
fi
cp "$FAKE_VIDEO" "$base.mp4"
printf '%s\t%s\t%s\t%s\t%s\n' "$base.mp4" "4" "NA" "Someone" "A title	with a tab"
`

// A link to a video is downloaded once and read as a video file: frames
// (with the site's captions) for a model that doesn't take video, the
// video for one that does. A part is cut from the download that is there.
func TestReadVideoLink(t *testing.T) {
	if !audio.Available() || runtime.GOOS == "windows" {
		t.Skip("no ffmpeg, or no sh")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=10:duration=4",
		"-f", "lavfi", "-i", "sine=duration=4", "-shortest", "-pix_fmt", "yuv420p", src).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
	bin, subs, log := filepath.Join(dir, "fake-yt-dlp"), filepath.Join(dir, "subs.vtt"), filepath.Join(dir, "log")
	os.WriteFile(bin, []byte(fakeYtDLP), 0o755)
	os.WriteFile(subs, []byte("WEBVTT\n\n00:00:00.500 --> 00:00:01.500\nhello there\n\n00:00:02.500 --> 00:00:03.500\ngoodbye\n"), 0o644)
	tmp := filepath.Join(dir, "tmp")
	os.Mkdir(tmp, 0o755)
	t.Setenv("TMPDIR", tmp)
	t.Setenv("FAKE_VIDEO", src)
	t.Setenv("FAKE_SUBS", subs)
	t.Setenv("FAKE_LOG", log)
	old := ytDLP
	ytDLP = bin
	defer func() { ytDLP = old }()
	downloads := func() int {
		data, _ := os.ReadFile(log)
		n := 0
		for _, l := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if l != "" && !strings.Contains(l, "--skip-download") {
				n++
			}
		}
		return n
	}

	const link = "https://www.youtube.com/watch?v=abc"
	read := &readTool{&Env{Cwd: dir}}
	in, _ := json.Marshal(map[string]any{"path": link})
	text, blocks, err := read.RunImages(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(text, `Video link `+link+`: "A title\twith a tab" by Someone, 0:04.0 long. Downloaded to `+linkDir()) {
		t.Fatalf("text %q", text)
	}
	if len(blocks) == 0 || blocks[0].Type != llm.BlockImage {
		t.Fatalf("%d blocks, want frames", len(blocks))
	}
	if !strings.Contains(text, "The site's captions (en):\n[0:00.5] hello there\n[0:02.5] goodbye") {
		t.Fatalf("no captions: %q", text)
	}

	// A model that takes video gets the video, and no captions: it hears.
	text, blocks, err = read.RunImages(WithAudio(WithVideo(context.Background())), in)
	if err != nil || len(blocks) != 1 || blocks[0].Type != llm.BlockVideo || strings.Contains(text, "captions") {
		t.Fatalf("for a video model: %v %d blocks %q", err, len(blocks), text)
	}
	// A part: cut from the download, times as in the video, its captions.
	in, _ = json.Marshal(map[string]any{"path": link, "start": 2, "end": 4, "frames": 2})
	text, blocks, err = read.RunImages(context.Background(), in)
	if err != nil || len(blocks) != 2 || strings.Contains(text, "that file is the part") ||
		!strings.Contains(text, "times as in the whole video):\n[0:02.5] goodbye") || strings.Contains(text, "hello there") {
		t.Fatalf("a part: %v %d blocks %q", err, len(blocks), text)
	}
	if n := downloads(); n != 1 {
		t.Fatalf("%d downloads, want 1", n)
	}

	// Without the whole video here, only the part is downloaded.
	const other = "https://youtu.be/other"
	in, _ = json.Marshal(map[string]any{"path": other, "start": 1.5, "end": 3})
	text, _, err = read.RunImages(context.Background(), in)
	if err != nil || !strings.Contains(text, "that file is the part from about 0:01.5 to 0:03.0, and the times below count from its start.") {
		t.Fatalf("a downloaded part: %v %q", err, text)
	}
	if data, _ := os.ReadFile(log); !strings.Contains(string(data), "--download-sections *1.5-3 ") || strings.Count(string(data), "--match-filter") != 1 {
		t.Fatalf("yt-dlp was asked: %s", data)
	}

	// yt-dlp's own error is what the model reads.
	t.Setenv("FAKE_FAIL", "1")
	in, _ = json.Marshal(map[string]any{"path": "https://x.com/a/status/1", "video": true})
	if _, _, err := read.RunImages(context.Background(), in); err == nil || !strings.Contains(err.Error(), "yt-dlp could not download https://x.com/a/status/1: [youtube] abc: Private video.") {
		t.Fatalf("a failed download: %v", err)
	}
	// And without yt-dlp, a link asked for as a video says what is missing.
	ytDLP = "no-such-yt-dlp"
	if _, _, err := read.RunImages(context.Background(), in); !errors.Is(err, errNoYtDLP) {
		t.Fatalf("without yt-dlp: %v", err)
	}
}
