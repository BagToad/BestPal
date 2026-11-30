package advent

// Calendar panel renderer, ported from the design spike
// (calendar_renderer_spike.go). The drawing primitives are kept as designed;
// RenderCalendar adds configurable day counts, pre-event/wrap-up/complete
// states and per-render font faces.

import (
	"bytes"
	_ "embed"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"strconv"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// Berkshire Swash is licensed under the SIL Open Font License 1.1; see
// assets/OFL.txt.
//
//go:embed assets/BerkshireSwash-Regular.ttf
var displayTTF []byte

var (
	fontOnce    sync.Once
	displayFont *opentype.Font
	uiFont      *opentype.Font
	fontErr     error
)

func loadFonts() error {
	fontOnce.Do(func() {
		if displayFont, fontErr = opentype.Parse(displayTTF); fontErr != nil {
			return
		}
		uiFont, fontErr = opentype.Parse(gobold.TTF)
	})
	return fontErr
}

// faces creates font faces for one render; opentype faces are not safe for
// concurrent use, so they are never shared between renders.
type faces struct{}

func (faces) display(size float64) font.Face { return newFace(displayFont, size) }
func (faces) ui(size float64) font.Face      { return newFace(uiFont, size) }

func newFace(f *opentype.Font, size float64) font.Face {
	fc, err := opentype.NewFace(f, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull})
	if err != nil {
		// Only fails for invalid sizes, which are constants here.
		panic(err)
	}
	return fc
}

// CalendarPhase is which state the calendar is drawn in.
type CalendarPhase int

const (
	// PhasePre is before Day 1: every door is wrapped.
	PhasePre CalendarPhase = iota
	// PhaseActive is while daily doors open.
	PhaseActive
	// PhaseWrapUp is after the final day while trading stays open.
	PhaseWrapUp
	// PhaseFrozen is after the event locks.
	PhaseFrozen
)

// CalendarData is what the panel image shows.
type CalendarData struct {
	TotalDays     int
	CurrentDay    int
	Phase         CalendarPhase
	DoorsOpened   int64
	SetsCompleted int64
	TradesMade    int64
}

const calendarTitle = "GamerPals Advent Calendar"

func (d CalendarData) subtitle() string {
	switch d.Phase {
	case PhasePre:
		return "Starts Soon!"
	case PhaseWrapUp:
		return "Final Trading Window"
	case PhaseFrozen:
		return "Event Complete  |  Happy Holidays!"
	default:
		return fmt.Sprintf("Day %d of %d", d.CurrentDay, d.TotalDays)
	}
}

// gridCols picks the column count for a calendar length.
func gridCols(totalDays int) int {
	switch {
	case totalDays <= 12:
		return 4
	case totalDays <= 25:
		return 5
	default:
		return 6
	}
}

// RenderCalendarPNG renders the panel image as PNG bytes.
func RenderCalendarPNG(data CalendarData) ([]byte, error) {
	img, err := RenderCalendar(data)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// --- Anti-aliased SDF drawing primitives ---

func clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func blendPixel(img *image.RGBA, x, y int, c color.NRGBA) {
	if c.A == 0 || !image.Pt(x, y).In(img.Bounds()) {
		return
	}
	if c.A == 255 {
		img.SetRGBA(x, y, color.RGBA{c.R, c.G, c.B, 255})
		return
	}
	dst := img.RGBAAt(x, y)
	sa := float64(c.A) / 255.0
	da := float64(dst.A) / 255.0
	outA := sa + da*(1-sa)
	if outA <= 0 {
		return
	}
	outR := (float64(c.R)*sa + float64(dst.R)*da*(1-sa)) / outA
	outG := (float64(c.G)*sa + float64(dst.G)*da*(1-sa)) / outA
	outB := (float64(c.B)*sa + float64(dst.B)*da*(1-sa)) / outA
	img.SetRGBA(x, y, color.RGBA{
		R: uint8(clamp(outR, 0, 255)),
		G: uint8(clamp(outG, 0, 255)),
		B: uint8(clamp(outB, 0, 255)),
		A: uint8(clamp(outA*255, 0, 255)),
	})
}

func lerpColor(a, b color.NRGBA, t float64) color.NRGBA {
	t = clamp(t, 0, 1)
	return color.NRGBA{
		R: uint8(float64(a.R)*(1-t) + float64(b.R)*t),
		G: uint8(float64(a.G)*(1-t) + float64(b.G)*t),
		B: uint8(float64(a.B)*(1-t) + float64(b.B)*t),
		A: uint8(float64(a.A)*(1-t) + float64(b.A)*t),
	}
}

func fillVerticalGradient(img *image.RGBA, r image.Rectangle, top, bot color.NRGBA) {
	h := math.Max(float64(r.Dy()-1), 1)
	for y := r.Min.Y; y < r.Max.Y; y++ {
		c := lerpColor(top, bot, float64(y-r.Min.Y)/h)
		for x := r.Min.X; x < r.Max.X; x++ {
			blendPixel(img, x, y, c)
		}
	}
}

func sdRoundedRect(px, py, cx, cy, hw, hh, rad float64) float64 {
	qx := math.Abs(px-cx) - (hw - rad)
	qy := math.Abs(py-cy) - (hh - rad)
	outside := math.Hypot(math.Max(qx, 0), math.Max(qy, 0))
	inside := math.Min(math.Max(qx, qy), 0)
	return outside + inside - rad
}

func fillRect(img *image.RGBA, x, y, w, h, rad float64, c color.NRGBA) {
	cx, cy := x+w/2, y+h/2
	hw, hh := w/2, h/2
	x0, y0 := int(math.Floor(x-1)), int(math.Floor(y-1))
	x1, y1 := int(math.Ceil(x+w+1)), int(math.Ceil(y+h+1))
	for py := y0; py <= y1; py++ {
		for px := x0; px <= x1; px++ {
			d := sdRoundedRect(float64(px)+0.5, float64(py)+0.5, cx, cy, hw, hh, rad)
			if d < 0.75 {
				cov := clamp(0.5-d, 0, 1)
				cc := c
				cc.A = uint8(float64(c.A) * cov)
				blendPixel(img, px, py, cc)
			}
		}
	}
}

type paperPattern int

const (
	patternSolid paperPattern = iota
	patternDiagonalStripe
	patternPolkaDots
	patternPinstripe
	patternSubtlePlaid
)

func fillPaperRect(img *image.RGBA, x, y, w, h, rad float64, top, bot, patColor color.NRGBA, pat paperPattern) {
	cx, cy := x+w/2, y+h/2
	hw, hh := w/2, h/2
	x0, y0 := int(math.Floor(x-1)), int(math.Floor(y-1))
	x1, y1 := int(math.Ceil(x+w+1)), int(math.Ceil(y+h+1))
	for py := y0; py <= y1; py++ {
		base := lerpColor(top, bot, (float64(py)-y)/math.Max(h, 1))
		for px := x0; px <= x1; px++ {
			d := sdRoundedRect(float64(px)+0.5, float64(py)+0.5, cx, cy, hw, hh, rad)
			if d < 0.75 {
				cov := clamp(0.5-d, 0, 1)
				cc := base
				cc.A = uint8(float64(base.A) * cov)
				blendPixel(img, px, py, cc)

				// Subtle printed wrapping-paper motif clipped inside box
				if pat != patternSolid && d < -0.5 {
					lx := float64(px) - x
					ly := float64(py) - y
					hit := 0.0
					switch pat {
					case patternDiagonalStripe:
						m := math.Mod(lx+ly, 16.0)
						if m < 3.0 {
							hit = 1.0
						}
					case patternPolkaDots:
						gx := math.Mod(lx+6, 16.0) - 8.0
						gy := math.Mod(ly+6, 16.0) - 8.0
						if int((ly+6)/16.0)%2 == 1 {
							gx = math.Mod(lx+14, 16.0) - 8.0
						}
						dist := math.Hypot(gx, gy)
						if dist < 2.3 {
							hit = clamp(2.3-dist, 0, 1)
						}
					case patternPinstripe:
						if math.Mod(lx, 12.0) < 1.5 {
							hit = 1.0
						}
					case patternSubtlePlaid:
						if math.Mod(lx, 18.0) < 2.0 || math.Mod(ly, 18.0) < 2.0 {
							hit = 0.85
						}
					}
					if hit > 0 {
						pc := patColor
						pc.A = uint8(float64(patColor.A) * hit * cov)
						blendPixel(img, px, py, pc)
					}
				}
			}
		}
	}
}

func strokeRect(img *image.RGBA, x, y, w, h, rad, thickness float64, c color.NRGBA) {
	cx, cy := x+w/2, y+h/2
	hw, hh := w/2, h/2
	halfT := thickness / 2
	x0, y0 := int(math.Floor(x-thickness-1)), int(math.Floor(y-thickness-1))
	x1, y1 := int(math.Ceil(x+w+thickness+1)), int(math.Ceil(y+h+thickness+1))
	for py := y0; py <= y1; py++ {
		for px := x0; px <= x1; px++ {
			d := math.Abs(sdRoundedRect(float64(px)+0.5, float64(py)+0.5, cx, cy, hw, hh, rad)) - halfT
			if d < 0.75 {
				cov := clamp(0.5-d, 0, 1)
				cc := c
				cc.A = uint8(float64(c.A) * cov)
				blendPixel(img, px, py, cc)
			}
		}
	}
}

func fillCircle(img *image.RGBA, cx, cy, r float64, c color.NRGBA) {
	x0, y0 := int(math.Floor(cx-r-1)), int(math.Floor(cy-r-1))
	x1, y1 := int(math.Ceil(cx+r+1)), int(math.Ceil(cy+r+1))
	for py := y0; py <= y1; py++ {
		for px := x0; px <= x1; px++ {
			d := math.Hypot(float64(px)+0.5-cx, float64(py)+0.5-cy) - r
			if d < 0.75 {
				cov := clamp(0.5-d, 0, 1)
				cc := c
				cc.A = uint8(float64(c.A) * cov)
				blendPixel(img, px, py, cc)
			}
		}
	}
}

func drawSoftHalo(img *image.RGBA, cx, cy, r, spread float64, c color.NRGBA) {
	x0, y0 := int(math.Floor(cx-r-spread)), int(math.Floor(cy-r-spread))
	x1, y1 := int(math.Ceil(cx+r+spread)), int(math.Ceil(cy+r+spread))
	for py := y0; py <= y1; py++ {
		for px := x0; px <= x1; px++ {
			d := math.Hypot(float64(px)+0.5-cx, float64(py)+0.5-cy) - r
			if d < spread {
				t := 1.0 - clamp(d/spread, 0, 1)
				t = t * t * t
				cc := c
				cc.A = uint8(float64(c.A) * t)
				blendPixel(img, px, py, cc)
			}
		}
	}
}

func drawLine(img *image.RGBA, x0, y0, x1, y1, thickness float64, c color.NRGBA) {
	minX := int(math.Floor(math.Min(x0, x1) - thickness - 1))
	maxX := int(math.Ceil(math.Max(x0, x1) + thickness + 1))
	minY := int(math.Floor(math.Min(y0, y1) - thickness - 1))
	maxY := int(math.Ceil(math.Max(y0, y1) + thickness + 1))
	dx, dy := x1-x0, y1-y0
	l2 := dx*dx + dy*dy
	halfT := thickness / 2
	for py := minY; py <= maxY; py++ {
		for px := minX; px <= maxX; px++ {
			t := 0.0
			if l2 > 0 {
				t = clamp(((float64(px)+0.5-x0)*dx+(float64(py)+0.5-y0)*dy)/l2, 0, 1)
			}
			d := math.Hypot(float64(px)+0.5-(x0+t*dx), float64(py)+0.5-(y0+t*dy)) - halfT
			if d < 0.75 {
				cov := clamp(0.5-d, 0, 1)
				cc := c
				cc.A = uint8(float64(c.A) * cov)
				blendPixel(img, px, py, cc)
			}
		}
	}
}

func pointInPoly(x, y float64, pts [][2]float64) bool {
	inside := false
	j := len(pts) - 1
	for i := 0; i < len(pts); i++ {
		xi, yi := pts[i][0], pts[i][1]
		xj, yj := pts[j][0], pts[j][1]
		if ((yi > y) != (yj > y)) && (x < (xj-xi)*(y-yi)/(yj-yi+1e-12)+xi) {
			inside = !inside
		}
		j = i
	}
	return inside
}

func drawStar(img *image.RGBA, cx, cy, outerR, innerR float64, c color.NRGBA) {
	pts := make([][2]float64, 10)
	for i := 0; i < 10; i++ {
		ang := -math.Pi/2 + float64(i)*math.Pi/5
		r := outerR
		if i%2 == 1 {
			r = innerR
		}
		pts[i] = [2]float64{cx + r*math.Cos(ang), cy + r*math.Sin(ang)}
	}
	x0, y0 := int(math.Floor(cx-outerR-1)), int(math.Floor(cy-outerR-1))
	x1, y1 := int(math.Ceil(cx+outerR+1)), int(math.Ceil(cy+outerR+1))
	for py := y0; py <= y1; py++ {
		for px := x0; px <= x1; px++ {
			hits := 0
			for sy := 0; sy < 2; sy++ {
				for sx := 0; sx < 2; sx++ {
					if pointInPoly(float64(px)+0.25+0.5*float64(sx), float64(py)+0.25+0.5*float64(sy), pts) {
						hits++
					}
				}
			}
			if hits > 0 {
				cc := c
				cc.A = uint8(float64(c.A) * float64(hits) / 4.0)
				blendPixel(img, px, py, cc)
			}
		}
	}
}

func drawBow(img *image.RGBA, cx, cy float64, c, hi color.NRGBA) {
	drawLoop := func(ox, oy, rx, ry, angle float64) {
		cosA, sinA := math.Cos(angle), math.Sin(angle)
		x0, y0 := int(math.Floor(ox-rx-4)), int(math.Floor(oy-rx-4))
		x1, y1 := int(math.Ceil(ox+rx+4)), int(math.Ceil(oy+rx+4))
		for py := y0; py <= y1; py++ {
			for px := x0; px <= x1; px++ {
				dx := float64(px) + 0.5 - ox
				dy := float64(py) + 0.5 - oy
				lx := dx*cosA + dy*sinA
				ly := -dx*sinA + dy*cosA
				e := math.Hypot(lx/rx, ly/ry)
				if e <= 1.05 {
					cov := clamp((1.0-e)*rx*0.8+0.5, 0, 1)
					col := c
					if e < 0.52 {
						col = hi
					}
					col.A = uint8(float64(col.A) * cov)
					blendPixel(img, px, py, col)
				}
			}
		}
	}
	drawLoop(cx-11, cy-4, 12, 5.5, -0.35)
	drawLoop(cx+11, cy-4, 12, 5.5, 0.35)
	fillCircle(img, cx, cy-1, 4.4, hi)
	fillCircle(img, cx, cy-1, 2.8, c)
}

func drawTextCentered(img *image.RGBA, fc font.Face, text string, cx, cy float64, c color.NRGBA) {
	b, adv := font.BoundString(fc, text)
	w := float64(adv) / 64.0
	h := float64(b.Max.Y-b.Min.Y) / 64.0
	dotX := cx - w/2
	dotY := cy - float64(b.Min.Y)/64.0 - h/2
	d := &font.Drawer{
		Dst:  img,
		Src:  image.NewUniform(c),
		Face: fc,
		Dot:  fixed.P(int(math.Round(dotX)), int(math.Round(dotY))),
	}
	d.DrawString(text)
}

func formatInt(n int) string {
	s := strconv.Itoa(n)
	if len(s) <= 3 {
		return s
	}
	var out []byte
	rem := len(s) % 3
	if rem > 0 {
		out = append(out, s[:rem]...)
	}
	for i := rem; i < len(s); i += 3 {
		if len(out) > 0 {
			out = append(out, ',')
		}
		out = append(out, s[i:i+3]...)
	}
	return string(out)
}

// RenderCalendar draws the 900x675 panel image.
func RenderCalendar(data CalendarData) (*image.RGBA, error) {
	if err := loadFonts(); err != nil {
		return nil, err
	}
	if data.TotalDays < 1 {
		data.TotalDays = 1
	}
	var fp faces
	const W, H = 900, 675
	img := image.NewRGBA(image.Rect(0, 0, W, H))

	// Warm deep charcoal-slate background (blends naturally into Discord dark mode)
	fillVerticalGradient(img, img.Bounds(),
		color.NRGBA{0x1D, 0x1E, 0x24, 0xFF},
		color.NRGBA{0x14, 0x15, 0x1A, 0xFF},
	)

	// Delicate champagne-linen hairline frame
	strokeRect(img, 14, 14, W-28, H-28, 2, 1.2, color.NRGBA{0xD6, 0xC7, 0xAE, 0x40})

	// Vintage C7 painted-glass fairy lights across top (warm, non-neon hues)
	bulbColors := []color.NRGBA{
		{0xD6, 0x45, 0x45, 0xFF}, // Vintage cherry red
		{0xF2, 0xDF, 0xB6, 0xFF}, // Warm frosted ivory
		{0x6E, 0xA8, 0x8E, 0xFF}, // Vintage frosted sage
		{0x6D, 0x9D, 0xC5, 0xFF}, // Winter ceramic blue
		{0xDE, 0x88, 0x56, 0xFF}, // Warm copper-amber
	}
	for x := 16; x < W-16; x++ {
		y0 := 24 + 10*math.Sin(float64(x)/76.0)
		y1 := 24 + 10*math.Sin(float64(x+1)/76.0)
		drawLine(img, float64(x), y0, float64(x+1), y1, 1.5, color.NRGBA{0x44, 0x47, 0x52, 0xCC})
	}
	for i := 0; i < 15; i++ {
		bx := 44.0 + float64(i)*58.0
		by := 24 + 10*math.Sin(bx/76.0)
		bc := bulbColors[i%len(bulbColors)]
		fillRect(img, bx-2.5, by-1, 5, 4.5, 1, color.NRGBA{0x2F, 0x33, 0x3B, 0xFF})
		drawSoftHalo(img, bx, by+7, 3.2, 13, color.NRGBA{bc.R, bc.G, bc.B, 0x44})
		fillCircle(img, bx, by+7, 4.2, bc)
		fillCircle(img, bx-1.2, by+5.8, 1.1, color.NRGBA{0xFF, 0xFF, 0xFF, 0xAA})
	}

	// Production-clean header (no debug/font labels)
	drawTextCentered(img, fp.display(38), calendarTitle, W/2, 72, color.NRGBA{0xF7, 0xF1, 0xE5, 0xFF})
	drawTextCentered(img, fp.ui(13), data.subtitle(), W/2, 106, color.NRGBA{0xD6, 0xC5, 0xA7, 0xEE})

	// Curated 7-paper boutique wrapping paper assortment
	type wrapStyle struct {
		top, bot, patColor, rib, ribHi color.NRGBA
		pat                            paperPattern
	}
	wraps := []wrapStyle{
		// 0: Warm Butcher Kraft + Cranberry Ribbon (diagonal stripe)
		{
			color.NRGBA{0xB6, 0x8E, 0x68, 0xFF}, color.NRGBA{0x9B, 0x74, 0x50, 0xFF},
			color.NRGBA{0x70, 0x4E, 0x30, 0x26},
			color.NRGBA{0x96, 0x23, 0x30, 0xFF}, color.NRGBA{0xBD, 0x3F, 0x4D, 0xBB},
			patternDiagonalStripe,
		},
		// 1: Mulled Cranberry + Warm Linen Cream Ribbon (polka dots)
		{
			color.NRGBA{0x8E, 0x26, 0x35, 0xFF}, color.NRGBA{0x72, 0x1C, 0x29, 0xFF},
			color.NRGBA{0xF5, 0xEB, 0xD8, 0x28},
			color.NRGBA{0xEB, 0xE0, 0xCC, 0xFF}, color.NRGBA{0xFF, 0xFA, 0xF0, 0xCC},
			patternPolkaDots,
		},
		// 2: Dusty Eucalyptus Sage + Warm Champagne-Linen Ribbon (pinstripe)
		{
			color.NRGBA{0x4E, 0x6F, 0x5E, 0xFF}, color.NRGBA{0x3D, 0x59, 0x4B, 0xFF},
			color.NRGBA{0xE8, 0xDF, 0xCE, 0x20},
			color.NRGBA{0xE6, 0xD9, 0xC2, 0xFF}, color.NRGBA{0xFA, 0xF4, 0xE8, 0xBB},
			patternPinstripe,
		},
		// 3: Winter Nordic Slate Blue + Spiced Copper Ribbon (subtle plaid)
		{
			color.NRGBA{0x38, 0x56, 0x73, 0xFF}, color.NRGBA{0x2A, 0x42, 0x59, 0xFF},
			color.NRGBA{0xD2, 0xE2, 0xF0, 0x1E},
			color.NRGBA{0xC8, 0x6D, 0x44, 0xFF}, color.NRGBA{0xE2, 0x8E, 0x66, 0xBB},
			patternSubtlePlaid,
		},
		// 4: Spiced Terracotta / Persimmon + Cream Ribbon (diagonal stripe)
		{
			color.NRGBA{0xB5, 0x52, 0x37, 0xFF}, color.NRGBA{0x94, 0x3E, 0x27, 0xFF},
			color.NRGBA{0xFF, 0xEC, 0xD6, 0x22},
			color.NRGBA{0xED, 0xE3, 0xD0, 0xFF}, color.NRGBA{0xFF, 0xFA, 0xF2, 0xCC},
			patternDiagonalStripe,
		},
		// 5: Deep Fig / Mulberry + Soft Blush-Rose Ribbon (polka dots)
		{
			color.NRGBA{0x5E, 0x34, 0x53, 0xFF}, color.NRGBA{0x48, 0x25, 0x3F, 0xFF},
			color.NRGBA{0xF2, 0xD0, 0xC4, 0x24},
			color.NRGBA{0xE0, 0xB3, 0xA1, 0xFF}, color.NRGBA{0xF5, 0xD4, 0xC6, 0xBB},
			patternPolkaDots,
		},
		// 6: Dusty Slate-Teal + Berry Red Ribbon (pinstripe)
		{
			color.NRGBA{0x2F, 0x63, 0x6B, 0xFF}, color.NRGBA{0x23, 0x4D, 0x54, 0xFF},
			color.NRGBA{0xCF, 0xEC, 0xEE, 0x1E},
			color.NRGBA{0xC4, 0x3B, 0x46, 0xFF}, color.NRGBA{0xE3, 0x62, 0x6C, 0xBB},
			patternPinstripe,
		},
	}

	// Deliberate hand-tuned permutation so adjacent tiles never share the same paper
	paperOrder := []int{0, 1, 2, 3, 4, 5, 6, 0, 2, 1, 3, 4, 5, 1, 6, 0, 3, 2, 4, 5, 6, 1, 3, 0, 2}

	cols := gridCols(data.TotalDays)
	rows := (data.TotalDays + cols - 1) / cols
	padX, topY := 52.0, 130.0
	gapX, gapY := 14.0, 15.0
	tileW := (float64(W) - padX*2 - gapX*float64(cols-1)) / float64(cols)
	gridH := 442.0
	tileH := (gridH - gapY*float64(rows-1)) / float64(rows)

	const cornerRad = 1.5

	// Tall grids (26+ days) get smaller tags so they keep their spacing.
	tagScale := 1.0
	if tileH < 64 {
		tagScale = tileH / 64
	}
	numFace := fp.display(math.Round(28 * tagScale))
	todayNumFace := fp.display(math.Round(30 * tagScale))
	pastFace := fp.display(math.Round(20 * tagScale))
	tagSmallFace := fp.ui(math.Max(8, math.Round(10*tagScale)))

	// Which days show as opened (star) and which one is today's gift.
	pastBefore, today := data.CurrentDay, data.CurrentDay
	switch data.Phase {
	case PhasePre:
		pastBefore, today = 1, 0
	case PhaseWrapUp, PhaseFrozen:
		pastBefore, today = data.TotalDays+1, 0
	}
	lastRow := (data.TotalDays - 1) / cols
	lastRowCount := data.TotalDays - lastRow*cols

	for day := 1; day <= data.TotalDays; day++ {
		c := (day - 1) % cols
		r := (day - 1) / cols
		x := padX + float64(c)*(tileW+gapX)
		if r == lastRow && lastRowCount < cols {
			// Center an incomplete final row.
			x += float64(cols-lastRowCount) * (tileW + gapX) / 2
		}
		y := topY + float64(r)*(tileH+gapY)

		switch {
		case day < pastBefore:
			// Recessed opened cubby with muted champagne star
			fillRect(img, x, y, tileW, tileH, cornerRad, color.NRGBA{0x24, 0x25, 0x2E, 0xFF})
			strokeRect(img, x, y, tileW, tileH, cornerRad, 1.1, color.NRGBA{0x44, 0x47, 0x56, 0x99})
			drawStar(img, x+tileW/2, y+tileH*0.38, 11*tagScale, 4.6*tagScale, color.NRGBA{0xD6, 0xC1, 0x9A, 0xCC})
			drawTextCentered(img, pastFace, strconv.Itoa(day), x+tileW/2, y+tileH*0.76, color.NRGBA{0x96, 0x9A, 0xA8, 0xDD})

		case day == today:
			// Crisp elevated Snow-Linen gift box wrapped in Velvet Crimson ribbon (stands out cleanly without neon glow or mustard yellow!)
			fillRect(img, x+3, y+4, tileW, tileH, cornerRad, color.NRGBA{0x07, 0x07, 0x0A, 0xCC})
			fillPaperRect(img, x, y, tileW, tileH, cornerRad,
				color.NRGBA{0xF5, 0xEE, 0xE0, 0xFF},
				color.NRGBA{0xE3, 0xD8, 0xC3, 0xFF},
				color.NRGBA{0xB0, 0x9B, 0x7A, 0x26},
				patternDiagonalStripe,
			)
			// Crossed velvet crimson satin ribbon
			fillRect(img, x+tileW/2-6, y+1, 12, tileH-2, 0.5, color.NRGBA{0xA8, 0x1D, 0x2B, 0xFF})
			fillRect(img, x+tileW/2-1.5, y+1, 3, tileH-2, 0.5, color.NRGBA{0xD4, 0x42, 0x50, 0xBB})
			fillRect(img, x+1, y+tileH/2-5, tileW-2, 10, 0.5, color.NRGBA{0xA8, 0x1D, 0x2B, 0xFF})
			fillRect(img, x+1, y+tileH/2-1.2, tileW-2, 2.4, 0.5, color.NRGBA{0xD4, 0x42, 0x50, 0xBB})

			// Clean double-crisp border + top crimson ribbon bow
			strokeRect(img, x, y, tileW, tileH, cornerRad, 2.2, color.NRGBA{0xFF, 0xFB, 0xF2, 0xFF})
			drawBow(img, x+tileW/2, y+1, color.NRGBA{0xB3, 0x20, 0x2E, 0xFF}, color.NRGBA{0xDE, 0x4C, 0x5A, 0xFF})

			// Deep crimson gift tag with crisp cream typography
			tagW, tagH := 86.0*tagScale, 44.0*tagScale
			tx, ty := x+tileW/2-tagW/2, y+tileH/2-tagH/2
			fillRect(img, tx+1.5, ty+2, tagW, tagH, 1.5, color.NRGBA{0x22, 0x14, 0x10, 0x77})
			fillRect(img, tx, ty, tagW, tagH, 1.5, color.NRGBA{0x8F, 0x18, 0x24, 0xFF})
			strokeRect(img, tx, ty, tagW, tagH, 1.5, 1.4, color.NRGBA{0xF5, 0xEB, 0xD8, 0xEE})
			drawTextCentered(img, todayNumFace, strconv.Itoa(day), x+tileW/2, ty+17*tagScale, color.NRGBA{0xFF, 0xFA, 0xF0, 0xFF})
			drawTextCentered(img, tagSmallFace, "OPEN TODAY", x+tileW/2, ty+35*tagScale, color.NRGBA{0xF2, 0xDF, 0xB8, 0xFF})

		default:
			// Future wrapped gift box with crisp corners, subtle paper pattern, satin ribbon, and neat tag
			ws := wraps[paperOrder[(day-1)%len(paperOrder)]]
			fillRect(img, x+2, y+3, tileW, tileH, cornerRad, color.NRGBA{0x09, 0x09, 0x0E, 0x88})
			fillPaperRect(img, x, y, tileW, tileH, cornerRad, ws.top, ws.bot, ws.patColor, ws.pat)
			// Crossed satin ribbons
			fillRect(img, x+tileW/2-5, y+0.5, 10, tileH-1, 0.5, ws.rib)
			fillRect(img, x+tileW/2-1.2, y+0.5, 2.4, tileH-1, 0.5, ws.ribHi)
			fillRect(img, x+0.5, y+tileH/2-4.5, tileW-1, 9, 0.5, ws.rib)
			fillRect(img, x+0.5, y+tileH/2-1.0, tileW-1, 2.0, 0.5, ws.ribHi)
			strokeRect(img, x, y, tileW, tileH, cornerRad, 1.0, color.NRGBA{0xFF, 0xFF, 0xFF, 0x2A})

			// Crisp charcoal gift tag
			tagW, tagH := 44.0*tagScale, 32.0*tagScale
			tx, ty := x+tileW/2-tagW/2, y+tileH/2-tagH/2
			fillRect(img, tx+1, ty+1.5, tagW, tagH, 1.5, color.NRGBA{0x00, 0x00, 0x00, 0x66})
			fillRect(img, tx, ty, tagW, tagH, 1.5, color.NRGBA{0x1B, 0x1C, 0x22, 0xF5})
			strokeRect(img, tx, ty, tagW, tagH, 1.5, 1.0, color.NRGBA{0xE2, 0xD4, 0xBC, 0x66})
			drawTextCentered(img, numFace, strconv.Itoa(day), x+tileW/2, y+tileH/2-1, color.NRGBA{0xF7, 0xF1, 0xE5, 0xFF})
		}
	}

	// Footer: Live Server Totals strip (warm linen typography, no arbitrary bar)
	footX, footY, footW, footH := 52.0, 594.0, float64(W)-104.0, 48.0
	fillRect(img, footX, footY, footW, footH, 2.0, color.NRGBA{0x23, 0x24, 0x2D, 0xFF})
	strokeRect(img, footX, footY, footW, footH, 2.0, 1.2, color.NRGBA{0xD6, 0xC5, 0xA7, 0x55})

	colW := footW / 3.0
	stats := [][2]string{
		{formatInt(int(data.DoorsOpened)), "DOORS OPENED"},
		{formatInt(int(data.SetsCompleted)), "SETS COMPLETED"},
		{formatInt(int(data.TradesMade)), "TRADES MADE"},
	}
	valFace := fp.display(23)
	lblFace := fp.ui(11)
	for i, st := range stats {
		cx := footX + colW*(float64(i)+0.5)
		drawTextCentered(img, valFace, st[0], cx, footY+17, color.NRGBA{0xF2, 0xE4, 0xC9, 0xFF})
		drawTextCentered(img, lblFace, st[1], cx, footY+36, color.NRGBA{0xB0, 0xB3, 0xC0, 0xDD})
		if i > 0 {
			dx := footX + colW*float64(i)
			drawLine(img, dx, footY+10, dx, footY+footH-10, 1.1, color.NRGBA{0xD6, 0xC5, 0xA7, 0x3A})
		}
	}

	return img, nil
}
