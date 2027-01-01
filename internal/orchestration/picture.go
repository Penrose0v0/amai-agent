package orchestration

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"os"

	"golang.org/x/image/draw"
	"golang.org/x/image/math/f64"
	_ "golang.org/x/image/webp"

	"amai-agent/internal/execution"
)

// What a model takes as a picture. Claude refuses a whole conversation over one
// that is larger than 2000 pixels if there are many, or 5 MB in base64.
const (
	maxSide      = 2000
	maxPicture   = 3_500_000
	maxPixels    = 50_000_000 // to be made smaller here
	photoQuality = 85
)

// picture prepares an image file for a model: upright, and not too large. It
// reports false for what is not a picture that can be prepared here.
func picture(path string) (execution.Image, bool) {
	var none execution.Image
	data, err := os.ReadFile(path)
	if err != nil {
		return none, false
	}
	size, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || size.Width <= 0 || size.Height <= 0 || size.Width > maxPixels/size.Height {
		return none, false
	}
	turned := 1
	if format == "jpeg" {
		turned = orientation(data)
	}
	if max(size.Width, size.Height) <= maxSide && len(data) <= maxPicture && turned == 1 {
		return execution.Image{MIME: "image/" + format, Data: data}, true
	}
	in, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return none, false
	}
	out := upright(in, turned)
	var b bytes.Buffer
	if format != "jpeg" && png.Encode(&b, out) == nil && b.Len() <= maxPicture {
		return execution.Image{MIME: "image/png", Data: b.Bytes()}, true
	}
	b.Reset()
	if jpeg.Encode(&b, out, &jpeg.Options{Quality: photoQuality}) != nil || b.Len() > maxPicture {
		return none, false
	}
	return execution.Image{MIME: "image/jpeg", Data: b.Bytes()}, true
}

// upright scales a picture down to maxSide and turns it as its EXIF orientation says.
func upright(in image.Image, turned int) image.Image {
	r := in.Bounds()
	w, h := float64(r.Dx()), float64(r.Dy())
	s := min(1, maxSide/max(w, h))
	size := image.Pt(max(1, int(s*w)), max(1, int(s*h)))
	if turned >= 5 {
		size.X, size.Y = size.Y, size.X
	}
	// Each row gives x and y of the output for x and y of the input.
	m := map[int]f64.Aff3{
		1: {s, 0, 0, 0, s, 0},
		2: {-s, 0, s * w, 0, s, 0},
		3: {-s, 0, s * w, 0, -s, s * h},
		4: {s, 0, 0, 0, -s, s * h},
		5: {0, s, 0, s, 0, 0},
		6: {0, -s, s * h, s, 0, 0},
		7: {0, -s, s * h, -s, 0, s * w},
		8: {0, s, 0, -s, 0, s * w},
	}[turned]
	m[2] -= m[0]*float64(r.Min.X) + m[1]*float64(r.Min.Y)
	m[5] -= m[3]*float64(r.Min.X) + m[4]*float64(r.Min.Y)
	out := image.NewRGBA(image.Rectangle{Max: size})
	draw.Draw(out, out.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src) // JPEG has no transparency
	draw.CatmullRom.Transform(out, m, in, r, draw.Over, nil)
	return out
}

// orientation is how a camera was held, as the EXIF data of a JPEG says: 1 to 8,
// where 1 is upright.
func orientation(data []byte) int {
	for p := 2; p+4 <= len(data) && data[p] == 0xff && data[p+1] != 0xda; { // the picture itself follows
		end := p + 2 + int(binary.BigEndian.Uint16(data[p+2:]))
		if end > len(data) {
			break
		}
		if body, ok := bytes.CutPrefix(data[p+4:max(end, p+4)], []byte("Exif\x00\x00")); ok && data[p+1] == 0xe1 {
			return tiffOrientation(body)
		}
		p = end
	}
	return 1
}

func tiffOrientation(data []byte) int {
	var order binary.ByteOrder = binary.BigEndian
	if bytes.HasPrefix(data, []byte("II")) {
		order = binary.LittleEndian
	}
	if len(data) < 8 {
		return 1
	}
	at := int64(order.Uint32(data[4:]))
	if at+2 > int64(len(data)) {
		return 1
	}
	entries := data[at+2:]
	for n := int(order.Uint16(data[at:])); n > 0 && len(entries) >= 12; n, entries = n-1, entries[12:] {
		if v := order.Uint16(entries[8:]); order.Uint16(entries) == 0x0112 && v >= 1 && v <= 8 {
			return int(v)
		}
	}
	return 1
}
