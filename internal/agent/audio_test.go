package agent

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akbxr/tego/internal/audio"
	"github.com/akbxr/tego/internal/llm"
	"github.com/akbxr/tego/internal/video"
)

type audioProvider struct{ countingProvider }

func (p *audioProvider) TakesAudio(string) bool { return true }

type fakeWhisper struct{ calls *int }

func (fakeWhisper) Name() string { return "fake" }
func (f fakeWhisper) Transcribe(context.Context, string) ([]audio.Segment, error) {
	*f.calls++
	return []audio.Segment{{Start: 0.2, End: 1.4, Text: " Testing, one two."}}, nil
}

// Audio in the history reaches a model that can't hear as its transcript,
// made once; one that can gets the audio. The history keeps the audio.
func TestAudioAsText(t *testing.T) {
	if !audio.Available() {
		t.Skip("no ffmpeg")
	}
	dir := t.TempDir()
	clip := filepath.Join(dir, "a.mp3")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=duration=4", clip).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
	_, aud, err := audio.Encode(context.Background(), clip, "a.mp3", audio.Options{Start: 1})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	find, cache := audio.Find, audio.CacheDir
	audio.Find, audio.CacheDir, audio.Enabled = func() audio.Transcriber { return fakeWhisper{&calls} }, func() string { return dir }, true
	defer func() { audio.Find, audio.CacheDir, audio.Enabled = find, cache, false }()
	history := func() []llm.Message {
		return []llm.Message{
			{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockText, Text: "listen"}, aud}},
			{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockToolUse, ID: "r1", Name: "read", Input: []byte(`{"path":"a.mp3"}`)}}},
			{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockToolResult, ToolUseID: "r1", Content: "Audio a.mp3: attached as audio", Images: []llm.Block{aud}}}},
		}
	}

	prov := &countingProvider{}
	a := &Agent{Provider: prov, UI: nopUI{}, Messages: history()}
	if err := a.Run(context.Background(), "and now?"); err != nil {
		t.Fatal(err)
	}
	sent := prov.last.Messages
	if hasType(sent, llm.BlockAudio) || len(sent[0].Blocks) != 2 || !strings.Contains(sent[0].Blocks[1].Text, "\n[0:01.2-0:02.4] Testing, one two.") ||
		!strings.Contains(sent[0].Blocks[1].Text, "the part 0:01.0 to 0:04.0") {
		t.Fatalf("attached: %d blocks %q", len(sent[0].Blocks), sent[0].Blocks[1].Text)
	}
	if res := sent[2].Blocks[0]; len(res.Images) != 0 || !strings.HasPrefix(res.Content, "Audio a.mp3: attached as audio\nAudio a.mp3 (4.0 s): transcript of the part") {
		t.Fatalf("tool result: %d images, %q", len(res.Images), res.Content)
	}
	if a.Messages[0].Blocks[1].Type != llm.BlockAudio || a.Messages[2].Blocks[0].Images[0].Type != llm.BlockAudio {
		t.Fatal("history lost the audio")
	}
	if err := a.Run(context.Background(), "again"); err != nil {
		t.Fatal(err)
	}
	if prov.last.Messages[0].Blocks[1].Text != sent[0].Blocks[1].Text || calls != 1 {
		t.Fatalf("transcript not reused: %d calls", calls)
	}
	if n := estimateTokens(history()[:1]); n < 3*32 || n > 3*32+50 {
		t.Fatalf("estimate %d tokens for 3 s", n)
	}

	ap := &audioProvider{}
	b := &Agent{Provider: ap, UI: nopUI{}, Messages: history()}
	if err := b.Run(context.Background(), "and now?"); err != nil {
		t.Fatal(err)
	}
	if got := ap.last.Messages; got[0].Blocks[1].Type != llm.BlockAudio || got[2].Blocks[0].Images[0].Type != llm.BlockAudio {
		t.Fatal("a model that takes audio got a transcript")
	}
}

// hearingProvider takes sound as GPT-6.3 Astra does: MP3, WAV and Ogg,
// clips up to clip seconds, and all seconds of it in one request.
type hearingProvider struct {
	countingProvider
	clip, all int
}

func (p *hearingProvider) TakesAudio(string) bool { return true }
func (p *hearingProvider) AudioForm(string) llm.AudioForm {
	return llm.AudioForm{Types: []string{"audio/mp3", "audio/mpeg", "audio/wav", "audio/ogg"}, ClipSeconds: p.clip, RequestSeconds: p.all}
}

// sound is an audio block of seconds of name, as a read returns it.
func sound(name, mediaType string, seconds int) llm.Block {
	return llm.Block{Type: llm.BlockAudio, MediaType: mediaType, Data: name + strings.Repeat("A", 40),
		Input: []byte(fmt.Sprintf(`{"name":%q,"duration":%d,"end":%d}`, name, seconds, seconds))}
}

// soundHistory: a prompt with first attached, then a read of each of rest.
func soundHistory(first llm.Block, rest ...llm.Block) []llm.Message {
	h := []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockText, Text: "listen to [Audio #1: /takes/" + audio.ReadMeta(first).Name + "]"}, first}}}
	for i, b := range rest {
		id := fmt.Sprintf("r%d", i)
		name := audio.ReadMeta(b).Name
		h = append(h,
			llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockToolUse, ID: id, Name: "read", Input: []byte(fmt.Sprintf(`{"path":%q}`, name))}}},
			llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockToolResult, ToolUseID: id, Content: "Audio " + name + ": attached as audio", Images: []llm.Block{b}}}})
	}
	return h
}

// requestSounds lists the names of the clips msgs send, oldest first.
func requestSounds(msgs []llm.Message) []string {
	var out []string
	for _, m := range msgs {
		for _, b := range m.Blocks {
			if b.Type == llm.BlockAudio {
				out = append(out, audio.ReadMeta(b).Name)
			}
			for _, img := range b.Images {
				if img.Type == llm.BlockAudio {
					out = append(out, audio.ReadMeta(img).Name)
				}
			}
		}
	}
	return out
}

// A model that hears keeps the clips it takes. Those from before a switch
// to it that it can't take, in a format it lacks or longer than its clips
// go, reach it as text, as they reach a model that can't hear.
func TestAudioAModelCannotTake(t *testing.T) {
	prov := &hearingProvider{clip: 1200}
	a := &Agent{Provider: prov, UI: nopUI{}, Model: "gpt-6.3-astra",
		Messages: soundHistory(sound("long.mp3", "audio/mp3", 1500), sound("a.mp3", "audio/mp3", 1200), sound("b.flac", "audio/flac", 3), sound("c.ogg", "audio/ogg", 3))}
	if err := a.Run(context.Background(), "and now?"); err != nil {
		t.Fatal(err)
	}
	sent := prov.last.Messages
	if got := fmt.Sprint(requestSounds(sent)); got != "[a.mp3 c.ogg]" {
		t.Fatalf("sent %s", got)
	}
	if b := sent[0].Blocks[1]; b.Type != llm.BlockText || !strings.Contains(b.Text, "long.mp3") {
		t.Fatalf("the clip too long: %+v", b)
	}
	if res := sent[4].Blocks[0]; len(res.Images) != 0 || !strings.HasPrefix(res.Content, "Audio b.flac: attached as audio\n") || !strings.Contains(res.Content[30:], "b.flac") {
		t.Fatalf("the format it lacks: %d sounds, %q", len(res.Images), res.Content)
	}
	if len(requestSounds(a.Messages)) != 4 {
		t.Fatal("the history lost a clip")
	}
	// The same text again: the cache holds.
	first := fmt.Sprint(sent[:5])
	if err := a.Run(context.Background(), "again"); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(prov.last.Messages[:5]) != first {
		t.Fatal("the conversions changed between requests")
	}
}

// With a whisper, a model that gets a video's frames gets its sound
// transcribed too.
func TestVideoSoundTrack(t *testing.T) {
	if !audio.Available() {
		t.Skip("no ffmpeg")
	}
	dir := t.TempDir()
	clip := filepath.Join(dir, "c.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=160x120:rate=10:duration=3", "-f", "lavfi", "-i", "sine=duration=3",
		"-shortest", "-pix_fmt", "yuv420p", clip).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
	_, vid, err := video.Encode(context.Background(), clip, "c.mp4", video.Options{})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	find, cache := audio.Find, audio.CacheDir
	audio.Find, audio.CacheDir, audio.Enabled = func() audio.Transcriber { return fakeWhisper{&calls} }, func() string { return dir }, true
	defer func() { audio.Find, audio.CacheDir, audio.Enabled = find, cache, false }()
	prov := &countingProvider{}
	a := &Agent{Provider: prov, UI: nopUI{}, Messages: []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockText, Text: "watch"}, vid}}}}
	if err := a.Run(context.Background(), "and now?"); err != nil {
		t.Fatal(err)
	}
	got := prov.last.Messages[0].Blocks
	if last := got[len(got)-1]; last.Type != llm.BlockText || !strings.HasPrefix(last.Text, "The sound track of c.mp4 (3.0 s): transcript by local whisper") ||
		!strings.HasSuffix(last.Text, "[0:00.2-0:01.4] Testing, one two.") || got[2].Type != llm.BlockImage {
		t.Fatalf("%d blocks, last %+v", len(got), last)
	}
}
