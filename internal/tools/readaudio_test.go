package tools

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akbxr/tego/internal/audio"
	"github.com/akbxr/tego/internal/llm"
)

type fakeWhisper struct{}

func (fakeWhisper) Name() string { return "fake" }
func (fakeWhisper) Transcribe(context.Context, string) ([]audio.Segment, error) {
	return []audio.Segment{{Start: 1.5, End: 2, Text: " hi"}}, nil
}

// read gives a model that takes audio the sound, any other a transcript;
// sound in a WebM (sniffed as video) goes the same way.
func TestReadAudio(t *testing.T) {
	if !audio.Available() {
		t.Skip("no ffmpeg")
	}
	dir := t.TempDir()
	for _, args := range [][]string{
		{"-f", "lavfi", "-i", "sine=duration=3", filepath.Join(dir, "a.mp3")},
		{"-f", "lavfi", "-i", "sine=duration=3", "-c:a", "libopus", filepath.Join(dir, "a.webm")},
	} {
		if out, err := exec.Command("ffmpeg", append([]string{"-v", "error"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg: %v %s", err, out)
		}
	}
	find, cache := audio.Find, audio.CacheDir
	audio.Find, audio.CacheDir, audio.Enabled = func() audio.Transcriber { return fakeWhisper{} }, func() string { return dir }, true
	defer func() { audio.Find, audio.CacheDir, audio.Enabled = find, cache, false }()

	read := &readTool{&Env{Cwd: dir}}
	for _, name := range []string{"a.mp3", "a.webm"} {
		in, _ := json.Marshal(map[string]any{"path": name, "start": 1})
		text, blocks, err := read.RunImages(WithAudio(context.Background()), in)
		if err != nil || len(blocks) != 1 || blocks[0].Type != llm.BlockAudio || blocks[0].MediaType != "audio/mp3" ||
			!strings.HasPrefix(text, "Audio "+name+" (3.0 s): attached as audio, the part 0:01.0 to 0:03.0") {
			t.Fatalf("%s for an audio model: %v %d blocks %q", name, err, len(blocks), text)
		}
		text, blocks, err = read.RunImages(context.Background(), in)
		if err != nil || len(blocks) != 0 || !strings.HasSuffix(text, "\n[0:01.5-0:02.0] hi") {
			t.Fatalf("%s transcribed: %v %d blocks %q", name, err, len(blocks), text)
		}
	}
}

// Frames of a video asked by a model that hears come with the part's sound
// itself, not a transcript (no whisper run).
func TestReadVideoFramesWithSound(t *testing.T) {
	if !audio.Available() {
		t.Skip("no ffmpeg")
	}
	dir := t.TempDir()
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=10:duration=4",
		"-f", "lavfi", "-i", "sine=duration=4", "-shortest", "-pix_fmt", "yuv420p", filepath.Join(dir, "v.mp4")).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
	find := audio.Find
	audio.Find, audio.Enabled = func() audio.Transcriber { t.Fatal("whisper started"); return nil }, true
	defer func() { audio.Find, audio.Enabled = find, false }()
	in, _ := json.Marshal(map[string]any{"path": "v.mp4", "start": 1, "end": 3, "frames": 3})
	text, blocks, err := (&readTool{&Env{Cwd: dir}}).RunImages(WithAudio(WithVideo(context.Background())), in)
	if err != nil || len(blocks) != 4 || blocks[3].Type != llm.BlockAudio || !strings.Contains(text, "sound attached after the frames") {
		t.Fatalf("%v %d blocks %q", err, len(blocks), text)
	}
	if m := audio.ReadMeta(blocks[3]); m.Start != 1 || m.End != 3 {
		t.Fatalf("sound of %+v", m)
	}
}

// A model that hears but takes no video files and fewer forms of sound
// (GPT-6.3 Astra: MP3, WAV and Ogg, 20 minutes a clip) gets a sound file
// in a form it takes, a video's frames with their sound, and for a video
// longer than its clips go the frames and how to hear a part.
func TestReadForAModelThatOnlyHears(t *testing.T) {
	if !audio.Available() {
		t.Skip("no ffmpeg")
	}
	dir := t.TempDir()
	ff := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("ffmpeg", append([]string{"-v", "error"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg: %v %s", err, out)
		}
	}
	ff("-f", "lavfi", "-i", "sine=duration=3", filepath.Join(dir, "a.aiff"))
	ff("-f", "lavfi", "-i", "testsrc2=size=160x120:rate=10:duration=4", "-f", "lavfi", "-i", "sine=duration=4", "-shortest", "-pix_fmt", "yuv420p", filepath.Join(dir, "v.mp4"))
	ff("-f", "lavfi", "-i", "color=c=blue:size=64x64:rate=1:duration=1230", "-f", "lavfi", "-i", "anullsrc=r=8000:cl=mono", "-shortest", "-pix_fmt", "yuv420p", filepath.Join(dir, "long.mp4"))
	find := audio.Find
	audio.Find, audio.Enabled = func() audio.Transcriber { t.Fatal("whisper started"); return nil }, false
	defer func() { audio.Find, audio.Enabled = find, false }()
	gpt := llm.AudioForm{Types: []string{"audio/mp3", "audio/mpeg", "audio/wav", "audio/ogg"}, ClipSeconds: 20 * 60, RequestSeconds: 20 * 60}
	ctx := WithAudioForm(context.Background(), gpt)
	read := func(in map[string]any) (string, []llm.Block) {
		t.Helper()
		raw, _ := json.Marshal(in)
		text, blocks, err := (&readTool{&Env{Cwd: dir}}).RunImages(ctx, raw)
		if err != nil {
			t.Fatalf("%v: %v", in, err)
		}
		return text, blocks
	}
	if !TakesAudio(ctx) || TakesVideo(ctx) || TakesAudio(context.Background()) {
		t.Fatal("the context says what the model takes")
	}

	text, blocks := read(map[string]any{"path": "a.aiff"})
	if len(blocks) != 1 || blocks[0].Type != llm.BlockAudio || blocks[0].MediaType != "audio/mp3" || !strings.Contains(text, "attached as audio") {
		t.Fatalf("aiff: %d blocks, %q", len(blocks), text)
	}
	// Gemini takes the file as it is.
	if _, b, err := (&readTool{&Env{Cwd: dir}}).RunImages(WithAudio(context.Background()), []byte(`{"path":"a.aiff"}`)); err != nil || b[0].MediaType != "audio/aiff" {
		t.Fatalf("aiff for Gemini: %v %+v", err, b)
	}

	text, blocks = read(map[string]any{"path": "v.mp4", "frames": 3})
	if len(blocks) != 4 || blocks[0].Type != llm.BlockImage || blocks[3].Type != llm.BlockAudio || blocks[3].MediaType != "audio/mp3" ||
		!strings.Contains(text, "sound attached after the frames") || strings.Contains(text, "not included") {
		t.Fatalf("video: %d blocks, %q", len(blocks), text)
	}

	text, blocks = read(map[string]any{"path": "long.mp4", "frames": 2})
	if len(blocks) != 2 || blocks[1].Type != llm.BlockImage ||
		!strings.HasSuffix(text, ". Its sound is not attached: it is longer than 20 minutes; read a shorter part with start/end to hear it") {
		t.Fatalf("long video: %d blocks, %q", len(blocks), text)
	}
	text, blocks = read(map[string]any{"path": "long.mp4", "frames": 2, "start": 60, "end": 660})
	if len(blocks) != 3 || blocks[2].Type != llm.BlockAudio || audio.Seconds(blocks[2]) != 600 || !strings.Contains(text, "sound attached after the frames") {
		t.Fatalf("ten minutes of it: %d blocks, %q", len(blocks), text)
	}
}
