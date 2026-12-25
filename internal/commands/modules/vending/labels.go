package vending

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"image"
	"image/color"
	"io"
	"strings"
	"sync"
	"unicode"

	"gamerpal/internal/database"
	"github.com/steelseries/unifont"
	"golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/math/fixed"
	"golang.org/x/text/unicode/norm"
)

// The combined bitmap includes supplementary planes such as emoji.
// See assets/Unifont-OFL.txt for the source and license.
//
//go:embed assets/unifont_all-18.0.02.hex.gz
var shelfFontData []byte

var loadShelfFont = sync.OnceValues(func() (*unifont.Unifont, error) {
	z, err := gzip.NewReader(bytes.NewReader(shelfFontData))
	if err != nil {
		return nil, err
	}
	defer z.Close()
	data, err := io.ReadAll(z)
	if err != nil {
		return nil, err
	}
	return unifont.ParseHex(bytes.NewReader(data))
})

func drawShelfNames(panel *image.RGBA, items database.VendingShelf, closed, soldOut bool) error {
	f, err := loadShelfFont()
	if err != nil {
		return err
	}
	face, err := unifont.NewFace(f, 1)
	if err != nil {
		return err
	}
	defer face.Close()
	rail, ink := color.RGBA{0x20, 0x43, 0x40, 0xff}, color.RGBA{0xff, 0xf4, 0xcb, 0xff}
	if closed {
		rail, ink = color.RGBA{0x16, 0x34, 0x40, 0xff}, color.RGBA{0xa1, 0xb4, 0xa7, 0xff}
	}
	for j, item := range items {
		// Don't paint over the taped sign or the smaller sold-out sign.
		if item.Name == "" || item.Skipped || (closed && j >= 1 && j <= 3) || (soldOut && j == 2) {
			continue
		}
		y := (47 + j*21) * 3
		strip := image.Rect(101*3, y, 175*3, y+21)
		draw.Draw(panel, strip, image.NewUniform(rail), image.Point{}, draw.Src)
		box := image.Rect(strip.Min.X+6, y+1, strip.Max.X-3, y+20)
		drawLabel(panel, box, face, item.Name, ink)
	}
	return nil
}

func labelLines(face font.Face, name string, width int) []string {
	total := font.MeasureString(face, name).Ceil()
	if total <= width*3/2 {
		return []string{name}
	}
	// Balance by pixel width, not UTF-8 byte length. Prefer a space in the
	// middle third, but still split long unbroken names between glyphs.
	split, best, x := 0, total, 0
	for pos, r := range name {
		diff := max(total-2*x, 2*x-total)
		if r != ' ' {
			diff += total / 3
		}
		if diff < best {
			best, split = diff, pos
		}
		advance, _ := face.GlyphAdvance(r)
		x += advance.Ceil()
	}
	return []string{strings.TrimSpace(name[:split]), strings.TrimSpace(name[split:])}
}

func drawLabel(dst *image.RGBA, box image.Rectangle, face font.Face, name string, ink color.RGBA) {
	// Unifont draws visible diagnostic cells for joiners and variation selectors.
	name = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Variation_Selector, r) {
			return -1
		}
		return r
	}, norm.NFC.String(name))
	if name == "" {
		return
	}
	lines := labelLines(face, name, box.Dx())
	w := 0
	for _, line := range lines {
		w = max(w, font.MeasureString(face, line).Ceil())
	}
	metrics := face.Metrics()
	h := metrics.Height.Ceil()
	stamp := image.NewRGBA(image.Rect(0, 0, w, h*len(lines)))
	d := font.Drawer{Dst: stamp, Face: face, Src: image.NewUniform(ink)}
	for i, line := range lines {
		d.Dot = fixed.P(0, i*h+metrics.Ascent.Ceil())
		d.DrawString(line)
	}
	// Give single-pixel strokes a little weight at Discord's preview size.
	draw.DrawMask(stamp, stamp.Bounds().Add(image.Pt(1, 0)), stamp, image.Point{}, image.NewUniform(color.Alpha{A: 128}), image.Point{}, draw.Over)
	height := min(box.Dy(), stamp.Bounds().Dy())
	at := box.Min.Add(image.Pt(0, (box.Dy()-height)/2))
	target := image.Rect(0, 0, min(w, box.Dx()), height).Add(at)
	draw.CatmullRom.Scale(dst, target, stamp, stamp.Bounds(), draw.Over, nil)
}
