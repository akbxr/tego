// Package images turns image files, clipboard contents and paths pasted into
// a prompt into llm image blocks sized for the providers' limits.
package images

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"runtime/debug"
	"strings"

	"github.com/akbxr/tego/internal/llm"
)

const (
	// MaxLongEdge is the long edge Anthropic recommends; larger images are
	// downscaled server-side anyway, costing latency and tokens.
	MaxLongEdge = 1568
	// ManyEdge is the longest edge Anthropic takes in a request with more
	// than 20 images; it refuses the whole request over one larger image.
	ManyEdge    = 2000
	softBytes   = 15 << 18   // 3.75 MiB: re-encode above this
	hardBytes   = 5 << 20    // provider limit per image (decoded)
	hardEdge    = 8000       // provider limit per edge
	maxInput    = 64 << 20   // refuse to read larger files
	maxPixels   = 50_000_000 // refuse to decode larger images (~200 MB RGBA)
	jpegQuality = 85

	// A PNG of a render or a photo is ten times its JPEG: the session file
	// keeps it and every request uploads it again. One of slimFrom bytes or
	// more goes as a JPEG of slimQuality when that is at most half of it
	// (a screenshot of text or a diagram is not, and stays a PNG) and it has
	// no transparency, which a JPEG cannot keep.
	slimFrom    = 256 << 10
	slimQuality = 90
)

// Info describes an image as it will be sent. Bytes is the size of the
// (possibly re-encoded) image data before base64.
type Info struct {
	Source        string
	Width, Height int
	Bytes         int
	MediaType     string
}

// MediaType detects an image type from its leading bytes (at least 12 are
// needed for WebP) and returns "" for anything else.
func MediaType(head []byte) string {
	switch {
	case bytes.HasPrefix(head, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(head, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg"
	case bytes.HasPrefix(head, []byte("GIF87a")), bytes.HasPrefix(head, []byte("GIF89a")):
		return "image/gif"
	case len(head) >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}

// Load reads an image file and returns a normalized image block.
func Load(path string) (llm.Block, Info, error) {
	f, err := os.Open(path)
	if err != nil {
		return llm.Block{}, Info{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return llm.Block{}, Info{}, err
	}
	if st.Size() > maxInput {
		return llm.Block{}, Info{}, fmt.Errorf("%s: image file too large (%d MB)", path, st.Size()>>20)
	}
	data := make([]byte, st.Size())
	if _, err := io.ReadFull(f, data); err != nil {
		return llm.Block{}, Info{}, err
	}
	return FromBytes(data, path)
}

// FromBlock normalizes an image block (base64 data, as an MCP server or an
// editor sends it) as FromBytes does.
func FromBlock(b llm.Block, source string) (llm.Block, Info, error) {
	data, err := base64.StdEncoding.DecodeString(b.Data)
	if err != nil {
		return llm.Block{}, Info{}, fmt.Errorf("%s: bad base64 image data: %v", source, err)
	}
	return FromBytes(data, source)
}

// Size is an image block's width and height, read from its header without
// decoding the rest.
func Size(b llm.Block) (int, int, error) {
	r := base64.NewDecoder(base64.StdEncoding, strings.NewReader(b.Data))
	head := make([]byte, 30)
	n, _ := io.ReadFull(r, head)
	head = head[:n]
	mt := MediaType(head)
	if mt == "" {
		return 0, 0, errors.New("not a PNG, JPEG, GIF or WebP image")
	}
	if mt == "image/webp" {
		return webpSize(head)
	}
	var cfg image.Config
	var err error
	rest := io.MultiReader(bytes.NewReader(head), r)
	switch mt {
	case "image/png":
		cfg, err = png.DecodeConfig(rest)
	case "image/jpeg":
		cfg, err = jpeg.DecodeConfig(rest)
	case "image/gif":
		cfg, err = gif.DecodeConfig(rest)
	}
	return cfg.Width, cfg.Height, err
}

// FromBytes normalizes encoded image data (PNG, JPEG, GIF or WebP, detected
// by magic bytes). Images within the limits pass through unchanged; larger
// ones are downscaled to MaxLongEdge and re-encoded as PNG, or JPEG when the
// PNG is still too big. source labels the image in Info and errors.
func FromBytes(data []byte, source string) (llm.Block, Info, error) {
	mt := MediaType(data)
	if mt == "" {
		return llm.Block{}, Info{}, fmt.Errorf("%s: not a PNG, JPEG, GIF or WebP image", source)
	}
	w, h, err := dimensions(data, mt)
	if err != nil {
		return llm.Block{}, Info{}, fmt.Errorf("%s: %v", source, err)
	}
	info := Info{Source: source, Width: w, Height: h, Bytes: len(data), MediaType: mt}
	if mt == "image/webp" {
		// The standard library cannot decode WebP; send it as is if allowed.
		if len(data) > hardBytes || w > hardEdge || h > hardEdge {
			return llm.Block{}, Info{}, fmt.Errorf("%s: WebP image (%dx%d, %d KB) exceeds the 5 MB / %d px limit and cannot be resized; convert it to PNG or JPEG",
				source, w, h, len(data)>>10, hardEdge)
		}
		return block(data, mt), info, nil
	}
	if max(w, h) <= MaxLongEdge && len(data) <= softBytes {
		if small, ok := slimPNG(data, mt); ok {
			return finish(small, "image/jpeg", info)
		}
		return block(data, mt), info, nil
	}
	if w*h > maxPixels {
		return llm.Block{}, Info{}, fmt.Errorf("%s: image too large to decode (%dx%d)", source, w, h)
	}
	blk, info, err := reencode(data, mt, source, info)
	// Decoding/resizing a large screenshot briefly needs tens of MB; hand it
	// back to the OS now instead of keeping the heap inflated.
	debug.FreeOSMemory()
	return blk, info, err
}

// reencode decodes, downscales to MaxLongEdge if needed and re-encodes.
func reencode(data []byte, mt, source string, info Info) (llm.Block, Info, error) {
	w, h := info.Width, info.Height
	img, err := decode(data, mt)
	if err != nil {
		return llm.Block{}, Info{}, fmt.Errorf("%s: %v", source, err)
	}
	if max(w, h) > MaxLongEdge {
		img = resize(img, MaxLongEdge)
	}
	b := img.Bounds()
	info.Width, info.Height = b.Dx(), b.Dy()
	var buf bytes.Buffer
	if mt != "image/jpeg" { // a photo re-encoded as PNG only grows
		if err := png.Encode(&buf, img); err != nil {
			return llm.Block{}, Info{}, fmt.Errorf("%s: encode png: %v", source, err)
		}
		if buf.Len() <= softBytes {
			if small, ok := slimJPEG(img, buf.Len()); ok {
				return finish(small, "image/jpeg", info)
			}
			return finish(buf.Bytes(), "image/png", info)
		}
		buf.Reset()
	}
	if err := jpeg.Encode(&buf, flatten(img), &jpeg.Options{Quality: jpegQuality}); err != nil {
		return llm.Block{}, Info{}, fmt.Errorf("%s: encode jpeg: %v", source, err)
	}
	if buf.Len() > hardBytes {
		return llm.Block{}, Info{}, fmt.Errorf("%s: image still %d KB after re-encoding", source, buf.Len()>>10)
	}
	return finish(buf.Bytes(), "image/jpeg", info)
}

// slimPNG is the PNG data as a JPEG, when that is worth it (see slimFrom).
func slimPNG(data []byte, mt string) ([]byte, bool) {
	if mt != "image/png" || len(data) < slimFrom {
		return nil, false
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, false
	}
	return slimJPEG(img, len(data))
}

// slimJPEG is img, a PNG of size bytes, as a JPEG at most half of that.
func slimJPEG(img image.Image, size int) ([]byte, bool) {
	if size < slimFrom {
		return nil, false
	}
	if o, ok := img.(interface{ Opaque() bool }); !ok || !o.Opaque() {
		return nil, false
	}
	// Opaque, its pixels are the same as an RGBA image's, which the encoder
	// reads several times faster.
	if n, ok := img.(*image.NRGBA); ok {
		img = &image.RGBA{Pix: n.Pix, Stride: n.Stride, Rect: n.Rect}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: slimQuality}); err != nil || buf.Len()*2 > size {
		return nil, false
	}
	return buf.Bytes(), true
}

// Slim is base64 image data as a smaller image of another type: a large
// PNG as a JPEG, as FromBytes sends one. ok is false when the data is best
// left as it is.
func Slim(data string) (mediaType, slim string, ok bool) {
	if len(data) < slimFrom || !Slimmable(data) {
		return "", "", false
	}
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return "", "", false
	}
	small, ok := slimPNG(raw, MediaType(raw))
	if !ok {
		return "", "", false
	}
	return "image/jpeg", base64.StdEncoding.EncodeToString(small), true
}

// Slimmable reports whether base64 data that starts with head may be an
// image Slim makes smaller: a PNG, by its first bytes.
func Slimmable(head string) bool { return strings.HasPrefix(head, "iVBORw0KGgo") }

func finish(data []byte, mt string, info Info) (llm.Block, Info, error) {
	info.Bytes, info.MediaType = len(data), mt
	return block(data, mt), info, nil
}

func block(data []byte, mt string) llm.Block {
	return llm.Block{Type: llm.BlockImage, MediaType: mt, Data: base64.StdEncoding.EncodeToString(data)}
}

func dimensions(data []byte, mt string) (int, int, error) {
	var cfg image.Config
	var err error
	switch mt {
	case "image/png":
		cfg, err = png.DecodeConfig(bytes.NewReader(data))
	case "image/jpeg":
		cfg, err = jpeg.DecodeConfig(bytes.NewReader(data))
	case "image/gif":
		cfg, err = gif.DecodeConfig(bytes.NewReader(data))
	case "image/webp":
		return webpSize(data)
	}
	return cfg.Width, cfg.Height, err
}

// decode returns the image (the first frame of an animated GIF).
func decode(data []byte, mt string) (image.Image, error) {
	r := bytes.NewReader(data)
	switch mt {
	case "image/png":
		return png.Decode(r)
	case "image/jpeg":
		return jpeg.Decode(r)
	case "image/gif":
		return gif.Decode(r)
	}
	return nil, fmt.Errorf("cannot decode %s", mt)
}

var errWebP = errors.New("malformed WebP header")

// webpSize reads the canvas size from a VP8, VP8L or VP8X WebP header.
func webpSize(d []byte) (int, int, error) {
	if len(d) < 30 {
		return 0, 0, errWebP
	}
	switch string(d[12:16]) {
	case "VP8X":
		w := int(d[24]) | int(d[25])<<8 | int(d[26])<<16
		h := int(d[27]) | int(d[28])<<8 | int(d[29])<<16
		return w + 1, h + 1, nil
	case "VP8 ":
		if d[23] != 0x9d || d[24] != 0x01 || d[25] != 0x2a {
			return 0, 0, errWebP
		}
		w := binary.LittleEndian.Uint16(d[26:]) & 0x3fff
		h := binary.LittleEndian.Uint16(d[28:]) & 0x3fff
		return int(w), int(h), nil
	case "VP8L":
		if d[20] != 0x2f {
			return 0, 0, errWebP
		}
		bits := binary.LittleEndian.Uint32(d[21:])
		return int(bits&0x3fff) + 1, int(bits>>14&0x3fff) + 1, nil
	}
	return 0, 0, errWebP
}
