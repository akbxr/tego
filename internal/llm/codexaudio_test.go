package llm

import (
	"encoding/json"
	"strings"
	"testing"
)

// GPT-6.3 Astra hears, on the Codex backend: an audio block goes as an
// input_audio part, in a message and in a tool's output. The models
// before it get none (the backend answers "Audio input is not supported by
// this model"), nor does a Responses API that is not Codex's.
func TestCodexAudio(t *testing.T) {
	for id, want := range map[string]bool{
		"gpt-6.3-astra": true, "GPT-6.3-Astra": true, "gpt-6.3-astra-healthcare": true, "gpt-6.4-astra": true, "gpt-6.10-astra": true, "gpt-7-astra": true,
		"gpt-6.2-astra": false, "gpt-6-astra": false, "gpt-6.3-sol": false, "gpt-6-luna": false, "gpt-5.6": false, "gpt-astra-latest": false, "astra": false,
	} {
		if got := codexAudioModel(id); got != want {
			t.Errorf("codexAudioModel(%s) = %v, want %v", id, got, want)
		}
	}
	p := &codexProvider{name: "openai-codex"}
	pool := NewPool("openai-codex", StrategyFallback, []PoolMember{{Label: "a", Provider: p}, {Label: "b", Provider: p}})
	for _, prov := range []Provider{p, pool} {
		if !TakesAudio(prov, "gpt-6.3-astra") || TakesAudio(prov, "gpt-6.2-astra") || TakesVideo(prov, "gpt-6.3-astra") {
			t.Fatalf("%T: 6.3 hears, 6.2 does not, neither takes video files", prov)
		}
		f := AudioFormOf(prov, "gpt-6.3-astra")
		if !f.Fits("audio/mp3", 1200) || !f.Fits("audio/wav", 3) || !f.Fits("audio/ogg", 3) || f.Fits("audio/mp3", 1201) ||
			f.Fits("audio/flac", 3) || f.Fits("audio/aac", 3) || f.Fits("audio/aiff", 3) || f.RequestSeconds != 1200 {
			t.Fatalf("%T: form %+v", prov, f)
		}
	}
	// Gemini's form: every clip there is.
	if f := AudioFormOf(&antigravityProvider{}, "gemini-4-neon"); !f.Fits("audio/flac", 3599) || f.RequestSeconds != 0 {
		t.Fatalf("antigravity form %+v", f)
	}

	clip := Block{Type: BlockAudio, MediaType: "audio/mp3", Data: "QUJD"}
	ogg := Block{Type: BlockAudio, MediaType: "audio/ogg", Data: "T0dH"}
	img := Block{Type: BlockImage, MediaType: "image/png", Data: "UE5H"}
	msgs := []Message{
		{Role: RoleUser, Blocks: []Block{{Type: BlockText, Text: "what does it say?"}, clip}},
		{Role: RoleAssistant, Blocks: []Block{{Type: BlockToolUse, ID: "c1", Name: "read", Input: json.RawMessage(`{"path":"take.mp4"}`)}}},
		{Role: RoleUser, Blocks: []Block{{Type: BlockToolResult, ToolUseID: "c1", Content: "Video take.mp4: 1 frame, sound attached after the frames", Images: []Block{img, ogg}}}},
	}
	type item struct {
		Type    string           `json:"type"`
		Content []map[string]any `json:"content"`
		Output  json.RawMessage  `json:"output"`
	}
	input := func(body []byte) []item {
		var r struct {
			Input []item `json:"input"`
		}
		if err := json.Unmarshal(body, &r); err != nil {
			t.Fatal(err)
		}
		return r.Input
	}
	body, err := codexBody(&Request{Model: "gpt-6.3-astra", Thinking: ThinkingXHigh, Messages: msgs})
	if err != nil {
		t.Fatal(err)
	}
	in := input(body)
	if c := in[0].Content; len(c) != 2 || c[0]["type"] != "input_text" || c[1]["type"] != "input_audio" || c[1]["audio_url"] != "data:audio/mpeg;base64,QUJD" || len(c[1]) != 2 {
		t.Fatalf("message: %v", in[0].Content)
	}
	var out []map[string]any
	if err := json.Unmarshal(in[2].Output, &out); err != nil || len(out) != 3 || out[0]["type"] != "input_text" || out[1]["type"] != "input_image" ||
		out[2]["type"] != "input_audio" || out[2]["audio_url"] != "data:audio/ogg;base64,T0dH" {
		t.Fatalf("tool output: %v %s", err, in[2].Output)
	}
	if !strings.Contains(string(body), `"reasoning":{"effort":"xhigh"`) {
		t.Fatalf("effort: %s", body)
	}

	for name, body := range map[string]func() ([]byte, error){
		"gpt-6.2-astra on Codex": func() ([]byte, error) { return codexBody(&Request{Model: "gpt-6.2-astra", Messages: msgs}) },
		"another Responses API": func() ([]byte, error) {
			return responsesBody(&Request{Model: "gpt-6.3-astra", Messages: msgs}, "low", "github-copilot", false)
		},
	} {
		b, err := body()
		if err != nil {
			t.Fatal(err)
		}
		in := input(b)
		if strings.Contains(string(b), "input_audio") || strings.Contains(string(b), "audio_url") || len(in[0].Content) != 1 {
			t.Fatalf("%s got the sound: %s", name, b)
		}
		if err := json.Unmarshal(in[2].Output, &out); err != nil || len(out) != 2 || out[1]["type"] != "input_image" {
			t.Fatalf("%s: tool output %s", name, in[2].Output)
		}
	}
}
