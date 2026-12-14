package images

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akbxr/tego/internal/llm"
)

func TestFindPaths(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, f := range []string{"a.png", "Screenshot 2026-10-12 at 07.52.02.png", "sub/B.JPG", "it's.gif", "c.webp"} {
		p := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "h.jpeg"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	shot := filepath.Join(dir, "Screenshot 2026-10-12 at 07.52.02.png")
	escaped := strings.ReplaceAll(shot, " ", `\ `)

	tests := []struct {
		name, text string
		want       []string // matched substrings
		paths      []string // resolved paths
	}{
		{"bare", "look at " + dir + "/a.png please", []string{dir + "/a.png"}, []string{dir + "/a.png"}},
		{"relative", "see sub/B.JPG", []string{"sub/B.JPG"}, []string{dir + "/sub/B.JPG"}},
		{"home", "~/h.jpeg", []string{"~/h.jpeg"}, []string{home + "/h.jpeg"}},
		{"escaped", "what is " + escaped + "?", []string{escaped}, []string{shot}},
		{"single", "'" + shot + "' ok", []string{"'" + shot + "'"}, []string{shot}},
		{"double", `x "` + shot + `"`, []string{`"` + shot + `"`}, []string{shot}},
		{"double apostrophe", `"it's.gif"`, []string{`"it's.gif"`}, []string{dir + "/it's.gif"}},
		{"file url", "file://" + strings.ReplaceAll(shot, " ", "%20"), []string{"file://" + strings.ReplaceAll(shot, " ", "%20")}, []string{shot}},
		{"plain spaces", "is " + shot + " ok", []string{shot}, []string{shot}},
		{"punctuation", "(a.png), and c.webp.", []string{"a.png", "c.webp"}, []string{dir + "/a.png", dir + "/c.webp"}},
		{"adjacent", "a.png c.webp", []string{"a.png", "c.webp"}, []string{dir + "/a.png", dir + "/c.webp"}},
		{"missing", "nope.png " + dir + "/missing.png", nil, nil},
		{"not image", "notes.txt " + dir + "/notes.txt", nil, nil},
		{"unbalanced quote", `he said "hi a.png`, []string{"a.png"}, []string{dir + "/a.png"}},
	}
	for _, tt := range tests {
		ms := FindPaths(tt.text, dir)
		var got, paths []string
		last := 0
		for _, m := range ms {
			if m.Start < last {
				t.Errorf("%s: overlapping matches %+v", tt.name, ms)
			}
			last = m.End
			got = append(got, tt.text[m.Start:m.End])
			paths = append(paths, m.Path)
		}
		if strings.Join(got, "|") != strings.Join(tt.want, "|") || strings.Join(paths, "|") != strings.Join(tt.paths, "|") {
			t.Errorf("%s: got %q -> %q; want %q -> %q", tt.name, got, paths, tt.want, tt.paths)
		}
	}
}

func TestResize(t *testing.T) {
	src := image.NewNRGBA(image.Rect(0, 0, 3000, 2000))
	for y := range 2000 {
		for x := range 3000 {
			src.SetNRGBA(x, y, color.NRGBA{uint8(x), uint8(y), uint8(x ^ y), 255})
		}
	}
	var buf bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&buf, src); err != nil {
		t.Fatal(err)
	}
	blk, info, err := FromBytes(buf.Bytes(), "synthetic")
	if err != nil {
		t.Fatal(err)
	}
	if info.Width != 1568 || info.Height != 1045 || info.Bytes > softBytes {
		t.Fatalf("info %+v", info)
	}
	data, err := base64.StdEncoding.DecodeString(blk.Data)
	if err != nil || len(data) != info.Bytes || MediaType(data) != info.MediaType {
		t.Fatalf("block data: %v, %d bytes, %s", err, len(data), info.MediaType)
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 1568 || b.Dy() != 1045 {
		t.Fatalf("decoded %v", b)
	}

	// Area averaging: a uniform image stays uniform, alpha included.
	flat := image.NewNRGBA(image.Rect(0, 0, 1700, 300))
	for i := 0; i < len(flat.Pix); i += 4 {
		copy(flat.Pix[i:], []byte{200, 100, 50, 128})
	}
	out := resize(flat, MaxLongEdge)
	if b := out.Bounds(); b.Dx() != 1568 || b.Dy() != 277 {
		t.Fatalf("flat bounds %v", b)
	}
	for i := 0; i < len(out.Pix); i += 4 {
		if p := out.Pix[i : i+4]; p[0] != 200 || p[1] != 100 || p[2] != 50 || p[3] != 128 {
			t.Fatalf("pixel %d = %v", i/4, p)
		}
	}
}

// Size reads the header only, past what comes before a JPEG's frame.
func TestSize(t *testing.T) {
	enc := func(f func(*bytes.Buffer) error) llm.Block {
		var buf bytes.Buffer
		if err := f(&buf); err != nil {
			t.Fatal(err)
		}
		return llm.Block{Type: llm.BlockImage, Data: base64.StdEncoding.EncodeToString(buf.Bytes())}
	}
	img := image.NewNRGBA(image.Rect(0, 0, 2250, 1326))
	jpg := enc(func(b *bytes.Buffer) error { return jpeg.Encode(b, img, nil) })
	raw, _ := base64.StdEncoding.DecodeString(jpg.Data)
	// A 60 KB APP1 segment (EXIF) between the start and the frame header.
	app1 := append([]byte{0xff, 0xd8, 0xff, 0xe1, 0xea, 0x62}, make([]byte, 0xea60)...)
	exif := llm.Block{Type: llm.BlockImage, Data: base64.StdEncoding.EncodeToString(append(app1, raw[2:]...))}
	for name, b := range map[string]llm.Block{
		"png":  enc(func(b *bytes.Buffer) error { return png.Encode(b, img) }),
		"jpeg": jpg,
		"exif": exif,
		"gif":  enc(func(b *bytes.Buffer) error { return gif.Encode(b, img, nil) }),
	} {
		if w, h, err := Size(b); err != nil || w != 2250 || h != 1326 {
			t.Errorf("%s: %dx%d %v", name, w, h, err)
		}
	}
	if _, _, err := Size(llm.Block{Data: "aGVsbG8="}); err == nil {
		t.Error("text taken for an image")
	}
}

func TestFromBytesPassThrough(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 40, 30))); err != nil {
		t.Fatal(err)
	}
	blk, info, err := FromBytes(buf.Bytes(), "small")
	if err != nil {
		t.Fatal(err)
	}
	if info.Width != 40 || info.Height != 30 || info.MediaType != "image/png" || blk.Data != base64.StdEncoding.EncodeToString(buf.Bytes()) {
		t.Fatalf("pass-through changed image: %+v", info)
	}
	if _, _, err := FromBytes([]byte("hello"), "text"); err == nil {
		t.Fatal("non-image accepted")
	}
}

// render is a PNG like a 3D render or a photo: smooth shapes with grain,
// which a PNG stores at about a byte a channel and a JPEG in a fraction.
func render(w, h, noise int, alpha bool) (image.Image, []byte) {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	seed := uint32(1)
	grain := func() int {
		seed = seed*1664525 + 1013904223
		return int(seed>>24)*noise/255 - noise/2
	}
	clamp := func(v int) uint8 { return uint8(max(0, min(255, v))) }
	for y := range h {
		for x := range w {
			img.SetNRGBA(x, y, color.NRGBA{clamp(x*255/w + grain()), clamp(y*255/h + grain()), clamp((x+y)*255/(w+h) + grain()), 255})
		}
	}
	if alpha {
		img.SetNRGBA(3, 3, color.NRGBA{0, 0, 0, 0})
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return img, buf.Bytes()
}

// speckle is a PNG of black and white pixels, as hard-edged as small text:
// a PNG stores it in bits, and a JPEG in more than that.
func speckle(w, h int) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	seed := uint32(7)
	for y := range h {
		for x := range w {
			seed = seed*1664525 + 1013904223
			v := uint8(seed>>31) * 255
			img.SetNRGBA(x, y, color.NRGBA{v, v, v, 255})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// A large PNG goes as a JPEG when that halves it, and stays a PNG when it
// would not, or when it has transparency to lose.
func TestLargePNGAsJPEG(t *testing.T) {
	_, data := render(900, 700, 12, false)
	if len(data) < slimFrom {
		t.Fatalf("the test's render is only %d bytes", len(data))
	}
	blk, info, err := FromBytes(data, "render")
	if err != nil {
		t.Fatal(err)
	}
	if info.MediaType != "image/jpeg" || blk.MediaType != "image/jpeg" || info.Width != 900 || info.Height != 700 || info.Bytes*2 > len(data) {
		t.Fatalf("a %d-byte render went as %+v", len(data), info)
	}
	raw, _ := base64.StdEncoding.DecodeString(blk.Data)
	got, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil || got.Bounds().Dx() != 900 || got.Bounds().Dy() != 700 {
		t.Fatalf("what went is not the image: %v", err)
	}
	// Close to the original: the grain is there, the picture is the same.
	want, _ := png.Decode(bytes.NewReader(data))
	var off int
	for _, pt := range []image.Point{{10, 10}, {450, 350}, {880, 690}, {100, 600}} {
		r1, g1, b1, _ := want.At(pt.X, pt.Y).RGBA()
		r2, g2, b2, _ := got.At(pt.X, pt.Y).RGBA()
		for _, d := range []int{int(r1>>8) - int(r2>>8), int(g1>>8) - int(g2>>8), int(b1>>8) - int(b2>>8)} {
			off = max(off, d, -d)
		}
	}
	if off > 24 {
		t.Fatalf("a pixel is %d levels off", off)
	}

	for name, data := range map[string][]byte{
		"transparent": func() []byte { _, d := render(900, 700, 12, true); return d }(),
		"hard edges":  speckle(1000, 900),
		"small":       func() []byte { _, d := render(120, 90, 12, false); return d }(),
	} {
		blk, info, err := FromBytes(data, name)
		if err != nil || info.MediaType != "image/png" || blk.Data != base64.StdEncoding.EncodeToString(data) {
			t.Errorf("%s (%d bytes): went as %+v, %v", name, len(data), info, err)
		}
	}
}

// One over the size limit is made smaller, then judged the same way.
func TestResizedPNGAsJPEG(t *testing.T) {
	_, data := render(2000, 500, 12, false)
	_, info, err := FromBytes(data, "wide")
	if err != nil || info.MediaType != "image/jpeg" || info.Width != MaxLongEdge {
		t.Fatalf("%+v, %v", info, err)
	}
	_, data = render(2000, 500, 12, true)
	_, info, err = FromBytes(data, "wide and transparent")
	if err != nil || info.MediaType != "image/png" || info.Width != MaxLongEdge {
		t.Fatalf("%+v, %v", info, err)
	}
}

// Slim does to stored data what FromBytes does to a file.
func TestSlim(t *testing.T) {
	_, data := render(900, 700, 12, false)
	b64 := base64.StdEncoding.EncodeToString(data)
	if !Slimmable(b64[:16]) {
		t.Fatal("a PNG is not slimmable")
	}
	mt, small, ok := Slim(b64)
	blk, _, _ := FromBytes(data, "")
	if !ok || mt != "image/jpeg" || small != blk.Data {
		t.Fatalf("Slim = %s, %d bytes, %v; FromBytes sends %d", mt, len(small), ok, len(blk.Data))
	}
	if _, _, ok := Slim(small); ok || Slimmable(small[:16]) {
		t.Fatal("a JPEG was slimmed")
	}
	_, data = render(900, 700, 12, true)
	if _, _, ok := Slim(base64.StdEncoding.EncodeToString(data)); ok {
		t.Fatal("a transparent PNG was slimmed")
	}
	if _, _, ok := Slim("iVBORw0KGgo" + strings.Repeat("A", slimFrom)); ok {
		t.Fatal("data that is no image was slimmed")
	}
}

func TestParseAppleScriptData(t *testing.T) {
	got, err := parseAppleScriptData([]byte("«data PNGf89504E470D0A1A0A0001»\n"))
	if err != nil || string(got) != "\x89PNG\r\n\x1a\n\x00\x01" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := parseAppleScriptData([]byte("hello")); err != ErrNoClipboardImage {
		t.Fatalf("text clipboard: %v", err)
	}
}
