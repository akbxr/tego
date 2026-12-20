package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"image/jpeg"
	"strings"
	"testing"

	"github.com/akbxr/tego/internal/images"
	"github.com/akbxr/tego/internal/llm"
)

// limitedProvider refuses requests over its image limit, as Anthropic does.
type limitedProvider struct {
	countingProvider
	images, bytes int
	sent          []int // images per request
}

func (p *limitedProvider) MaxMedia(string) (int, int) { return p.images, p.bytes }

func (p *limitedProvider) Stream(ctx context.Context, req *llm.Request, ev func(llm.Event)) (*llm.Message, error) {
	n := len(requestImages(req.Messages))
	p.sent = append(p.sent, n)
	if n > p.images {
		return nil, &llm.APIError{Provider: "fake", Status: 400, Body: fmt.Sprintf("Too much media: 0 document pages + %d images > %d", n, p.images)}
	}
	return p.countingProvider.Stream(ctx, req, ev)
}

// requestImages lists the data of the images msgs send, oldest first.
func requestImages(msgs []llm.Message) []string {
	var out []string
	for _, m := range msgs {
		for _, b := range m.Blocks {
			if b.Type == llm.BlockImage && b.Data != "" {
				out = append(out, b.Data)
			}
			for _, img := range b.Images {
				if img.Type == llm.BlockImage && img.Data != "" {
					out = append(out, img.Data)
				}
			}
		}
	}
	return out
}

func frame(i int) llm.Block {
	return llm.Block{Type: llm.BlockImage, MediaType: "image/jpeg", Data: fmt.Sprintf("img%03d", i)}
}

// framesHistory: a prompt with two attached images, then reads of a video
// returning frames frames each.
func framesHistory(reads, frames int) []llm.Message {
	h := []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{
		{Type: llm.BlockText, Text: "compare [Image #1: /refs/a.png] and [Image #2: /refs/b.png]"}, frame(0), frame(1)}}}
	n := 2
	for r := range reads {
		id := fmt.Sprintf("r%d", r)
		h = append(h, llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{
			{Type: llm.BlockToolUse, ID: id, Name: "read", Input: []byte(fmt.Sprintf(`{"path":"render%d.mp4"}`, r))}}})
		res := llm.Block{Type: llm.BlockToolResult, ToolUseID: id, Content: fmt.Sprintf("Video render%d.mp4: %d frames", r, frames)}
		for range frames {
			res.Images = append(res.Images, frame(n))
			n++
		}
		h = append(h, llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{res}})
	}
	return h
}

func TestMediaDrop(t *testing.T) {
	sizes := func(n, each int) []int {
		s := make([]int, n)
		for i := range s {
			s[i] = each
		}
		return s
	}
	for _, c := range []struct {
		n, each, maxN, maxB, want int
	}{
		{0, 1, 600, 1000, 0}, // no images at all
		{600, 1, 600, 0, 0},
		{601, 1, 600, 0, 150}, // a quarter of the limit at a time
		{750, 1, 600, 0, 150},
		{751, 1, 600, 0, 300},
		{10, 100, 0, 1000, 0},
		{11, 100, 0, 1000, 3},        // 100 bytes over, a step is 250: 3 images make it
		{20, 100, 0, 1000, 10},       // 1000 over: 4 steps
		{3, 5000, 0, 1000, 2},        // the newest stays, however big
		{700, 100, 600, 50_000, 250}, // the bytes ask for more than the count
	} {
		if got := mediaDrop(sizes(c.n, c.each), c.maxN, c.maxB); got != c.want {
			t.Errorf("mediaDrop(%d×%d, %d, %d) = %d, want %d", c.n, c.each, c.maxN, c.maxB, got, c.want)
		}
	}
}

func TestMediaBudget(t *testing.T) {
	prov := &limitedProvider{images: 8}
	ui := &infoUI{}
	h := framesHistory(3, 3) // 2 + 9 = 11 images
	a := &Agent{Provider: prov, UI: ui, Model: "m", Messages: h}
	if err := a.Run(context.Background(), "what changed?"); err != nil {
		t.Fatalf("refused: %v (sent %v)", err, prov.sent)
	}
	sent := prov.last.Messages
	// 11 over 8 by 3, in steps of 2: the 4 oldest go.
	if imgs := requestImages(sent); len(imgs) != 7 || imgs[0] != "img004" {
		t.Fatalf("sent %d images from %v", len(imgs), imgs[:1])
	}
	if got := sent[0].Blocks[1].Text; got != "[image elided: /refs/a.png; read it again if needed]" || sent[0].Blocks[2].Text != "[image elided: /refs/b.png; read it again if needed]" {
		t.Errorf("attachment stubs %q %q", got, sent[0].Blocks[2].Text)
	}
	if res := sent[2].Blocks[0]; len(res.Images) != 1 || !strings.HasSuffix(res.Content, "\n[2 images elided: render0.mp4; read it again if needed]") {
		t.Errorf("tool result: %d images, %q", len(res.Images), res.Content)
	}
	if len(requestImages(a.Messages)) != 11 {
		t.Error("the history lost images")
	}
	if len(ui.infos) != 1 || !strings.Contains(ui.infos[0], "11 images in the context, more than m takes in one request: the oldest 4") {
		t.Fatalf("notices %q", ui.infos)
	}

	// One more image, still within the step: the same are left out, so the
	// request starts as the last one did and the cache holds.
	a.Messages = append(a.Messages, llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockText, Text: "and this"}, frame(99)}})
	first := fmt.Sprint(sent[:3])
	if err := a.Run(context.Background(), "go on"); err != nil {
		t.Fatal(err)
	}
	if got := prov.last.Messages; fmt.Sprint(got[:3]) != first || len(requestImages(got)) != 8 {
		t.Errorf("the prefix moved: %d images", len(requestImages(got)))
	}
	if len(ui.infos) != 1 {
		t.Errorf("told again: %q", ui.infos)
	}

	// No images: the request goes as it is.
	none := &limitedProvider{images: 8, bytes: 100}
	c := &Agent{Provider: none, UI: nopUI{}, Model: "m"}
	if err := c.Run(context.Background(), "hi"); err != nil || none.sent[0] != 0 {
		t.Fatalf("no images: %v", err)
	}

	// Without a limit nothing changes.
	free := &countingProvider{}
	b := &Agent{Provider: free, UI: nopUI{}, Messages: framesHistory(3, 3)}
	if err := b.Run(context.Background(), "x"); err != nil || len(requestImages(free.last.Messages)) != 11 {
		t.Fatalf("no limit: %v", err)
	}
}

// A model that watches videos as files gets them in the request: they
// count toward its byte limit with the images, and the oldest go first,
// a video as one. Antigravity refused a session of 136 MB of screenshots
// ("Request payload size exceeds the limit: 134217728 bytes") on every
// request after.
type mediaBytesProvider struct {
	videoProvider
	bytes int
	sent  []int // media bytes per request
}

func (p *mediaBytesProvider) MaxMedia(string) (int, int) { return 0, p.bytes }

func (p *mediaBytesProvider) Stream(ctx context.Context, req *llm.Request, ev func(llm.Event)) (*llm.Message, error) {
	n := 0
	for _, m := range req.Messages {
		for _, b := range m.Blocks {
			n += len(b.Data)
			for _, img := range b.Images {
				n += len(img.Data)
			}
		}
	}
	p.sent = append(p.sent, n)
	if n > p.bytes {
		return nil, &llm.APIError{Provider: "fake", Status: 400, Body: "Request payload size exceeds the limit"}
	}
	return p.videoProvider.Stream(ctx, req, ev)
}

func TestMediaBudgetCountsVideos(t *testing.T) {
	vid := llm.Block{Type: llm.BlockVideo, MediaType: "video/mp4", Data: strings.Repeat("v", 600)}
	shot := func(i int) llm.Block {
		return llm.Block{Type: llm.BlockImage, MediaType: "image/png", Data: fmt.Sprintf("%03d", i) + strings.Repeat("i", 97)}
	}
	h := []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockText, Text: "copy the moves of [Video #1: /dl/fight.mp4]"}, vid}}}
	for i := range 6 {
		id := fmt.Sprintf("s%d", i)
		h = append(h,
			llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockToolUse, ID: id, Name: "screenshot", Input: []byte(`{}`)}}},
			llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockToolResult, ToolUseID: id, Content: "screenshot", Images: []llm.Block{shot(i)}}}})
	}
	prov := &mediaBytesProvider{bytes: 1000} // 600 + 6×100 = 1200
	ui := &infoUI{}
	a := &Agent{Provider: prov, UI: ui, Model: "gemini-4-neon", Messages: h}
	if err := a.Run(context.Background(), "next move"); err != nil {
		t.Fatalf("refused: %v (sent %v)", err, prov.sent)
	}
	sent := prov.last.Messages
	if prov.sent[0] != 600 || sent[0].Blocks[1].Text != "[video elided: /dl/fight.mp4; read it again if needed]" {
		t.Fatalf("sent %v bytes, first message %+v", prov.sent, sent[0].Blocks[1:])
	}
	if len(ui.infos) != 1 || !strings.Contains(ui.infos[0], "7 images, videos and sound files in the context, more than gemini-4-neon takes in one request: the oldest 1 are left out") {
		t.Fatalf("notices %q", ui.infos)
	}
	if a.Messages[0].Blocks[1].Data != vid.Data {
		t.Fatal("the history lost the video")
	}
}

// The sound of one request has a bound of its own where the provider has
// one (GPT-6.3 Astra: 20 minutes, earlier turns included, and every
// request over it is refused as audio_too_large): the oldest clips are
// left out in steps, and the images stay.
func TestMediaBudgetForSound(t *testing.T) {
	prov := &hearingProvider{clip: 1200, all: 1200}
	ui := &infoUI{}
	clips := []llm.Block{sound("a.mp3", "audio/mp3", 400), sound("b.mp3", "audio/mp3", 400), sound("c.mp3", "audio/mp3", 400), sound("d.mp3", "audio/mp3", 400), sound("e.mp3", "audio/mp3", 400)}
	h := soundHistory(clips[0], clips[1:]...)
	h[0].Blocks = append(h[0].Blocks, frame(1))
	a := &Agent{Provider: prov, UI: ui, Model: "gpt-6.3-astra", Messages: h}
	if err := a.Run(context.Background(), "which take is best?"); err != nil {
		t.Fatal(err)
	}
	sent := prov.last.Messages
	// 2000 s over 1200 by 800, in steps of 300: 900 and more go, so 3 clips.
	if got := fmt.Sprint(requestSounds(sent)); got != "[d.mp3 e.mp3]" || len(requestImages(sent)) != 1 {
		t.Fatalf("sent %s and %d images", got, len(requestImages(sent)))
	}
	if got := sent[0].Blocks[1].Text; got != "[audio elided: /takes/a.mp3; read it again if needed]" {
		t.Errorf("attachment stub %q", got)
	}
	if res := sent[2].Blocks[0]; len(res.Images) != 0 || !strings.HasSuffix(res.Content, "\n[audio elided: b.mp3; read it again if needed]") {
		t.Errorf("tool result: %d sounds, %q", len(res.Images), res.Content)
	}
	if len(ui.infos) != 1 || ui.infos[0] != "34 minutes of sound in the context, and gpt-6.3-astra takes 20 in one request: the oldest 3 clips are left out of the requests (read them again to hear them)" {
		t.Fatalf("notices %q", ui.infos)
	}
	if len(requestSounds(a.Messages)) != 5 {
		t.Fatal("the history lost clips")
	}

	// One more clip within the step: the same are left out, and said once.
	a.Messages = append(a.Messages, llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockText, Text: "and this"}, sound("f.mp3", "audio/mp3", 300)}})
	first := fmt.Sprint(sent[:9])
	if err := a.Run(context.Background(), "go on"); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(requestSounds(prov.last.Messages)); got != "[d.mp3 e.mp3 f.mp3]" || fmt.Sprint(prov.last.Messages[:9]) != first || len(ui.infos) != 1 {
		t.Fatalf("sent %s, notices %q", got, ui.infos)
	}

	// A model without the bound gets them all.
	all := &audioProvider{}
	b := &Agent{Provider: all, UI: ui, Model: "gemini-4-neon", Messages: soundHistory(clips[0], clips[1:]...)}
	if err := b.Run(context.Background(), "which take is best?"); err != nil {
		t.Fatal(err)
	}
	if len(requestSounds(all.last.Messages)) != 5 || len(ui.infos) != 1 {
		t.Fatalf("Gemini got %v", requestSounds(all.last.Messages))
	}
}

// A history already over the limit, as the subagent's that Anthropic
// refused, goes through on the next request.
func TestMediaBudgetRevivesRefusedHistory(t *testing.T) {
	prov := &limitedProvider{images: 600}
	a := &Agent{Provider: prov, UI: nopUI{}, Model: "claude-opus-5-5", Messages: framesHistory(13, 48)} // 626 images
	if err := a.Run(context.Background(), "go on"); err != nil {
		t.Fatalf("refused: %v", err)
	}
	if prov.sent[0] != 476 {
		t.Errorf("sent %v images", prov.sent)
	}
}

// An image over images.ManyEdge in the history (an MCP server's 4K render,
// sent before tego sized those) is downscaled in every request, the same
// way each time, and the history keeps it.
func TestFitImages(t *testing.T) {
	enc := func(w, h int) llm.Block {
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, w, h)), nil); err != nil {
			t.Fatal(err)
		}
		return llm.Block{Type: llm.BlockImage, MediaType: "image/jpeg", Data: base64.StdEncoding.EncodeToString(buf.Bytes())}
	}
	big, small := enc(2160, 3840), enc(1800, 1000)
	msgs := []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockText, Text: "look"}, small}},
		{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockToolResult, ToolUseID: "1", Content: "here", Images: []llm.Block{small, big}}}},
		{Role: llm.RoleUser, Blocks: []llm.Block{big}},
	}
	a := &Agent{}
	out := a.fitImages(msgs)
	if &out[0] == &msgs[0] || out[0].Blocks[1].Data != small.Data {
		t.Fatal("first message")
	}
	fit := out[1].Blocks[0].Images[1]
	if w, h, err := images.Size(fit); err != nil || w != 882 || h != 1568 || out[1].Blocks[0].Images[0].Data != small.Data {
		t.Fatalf("tool result image: %dx%d %v", w, h, err)
	}
	if out[2].Blocks[0].Data != fit.Data {
		t.Fatal("the same image downscaled twice differently")
	}
	if msgs[1].Blocks[0].Images[1].Data != big.Data || msgs[2].Blocks[0].Data != big.Data {
		t.Fatal("history changed")
	}
	if again := a.fitImages(msgs); again[2].Blocks[0].Data != fit.Data {
		t.Fatal("next request differs")
	}
	if fine := msgs[:1]; &a.fitImages(fine)[0] != &fine[0] {
		t.Fatal("copied messages with no large image")
	}
}
