package vending

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"slices"
	"time"

	"gamerpal/internal/database"
	"golang.org/x/image/draw"
	"golang.org/x/image/font"
)

const (
	loopTicks  = 400
	tickDelay  = 8 // GIF delays are in hundredths of a second.
	scrollStep = 2 // Two pixels every 80 ms, or 25 px/s.
)

var shelfGlass = image.Rect(86*3, 33*3, 176*3, 159*3)

func panelFilename(st database.VendingMachine, now time.Time) (string, error) {
	if st.Closed(now) {
		return closedPanelImage, nil
	}
	loc, err := time.LoadLocation(st.Settings.Zone)
	if err != nil {
		return "", fmt.Errorf("panel time zone: %w", err)
	}
	switch now.In(loc).Month() {
	case time.December, time.January, time.February:
		return "lillys-pad-winter.gif", nil
	case time.March, time.April, time.May:
		return "lillys-pad-spring.gif", nil
	case time.June, time.July, time.August:
		return "lillys-pad-summer.gif", nil
	default:
		return "lillys-pad-fall.gif", nil
	}
}

type cue struct {
	at    int
	frame *image.Paletted
}

// The embedded loops contain the empty storefront, weather, shop lights
// and keypad. Only the cover and scrolling labels depend on inventory.
type backdrop struct {
	name   string
	cover  *image.Paletted
	motion []cue
	lookup map[color.RGBA]byte
}

func loadBackdrop(name string) (*backdrop, error) {
	f, err := artwork.Open("assets/" + name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	g, err := gif.DecodeAll(f)
	if err != nil {
		return nil, err
	}
	b := &backdrop{name: name, cover: g.Image[0], lookup: make(map[color.RGBA]byte)}
	elapsed := g.Delay[0]
	for i, frame := range g.Image[1:] {
		if frame.Rect.Overlaps(shelfGlass) {
			return nil, fmt.Errorf("%s frame %d overlaps the shelves", name, i+1)
		}
		b.motion = append(b.motion, cue{elapsed, frame})
		elapsed += g.Delay[i+1]
	}
	if elapsed != loopTicks*tickDelay {
		return nil, fmt.Errorf("%s has unexpected duration %d cs", name, elapsed)
	}

	// Match the artwork's weighted palette once for all shelf sprites.
	// Index zero is reserved for transparent pixels in the motion frames.
	art, err := loadArt()
	if err != nil {
		return nil, err
	}
	for y := range art.shelves.Bounds().Dy() / 2 {
		for x := range art.shelves.Bounds().Dx() {
			c := color.RGBAModel.Convert(art.shelves.At(x, y)).(color.RGBA)
			if b.lookup[c] != 0 {
				continue
			}
			best := 1 << 30
			for i, entry := range b.cover.Palette[1:] {
				q := color.RGBAModel.Convert(entry).(color.RGBA)
				dr, dg, db := int(c.R)-int(q.R), int(c.G)-int(q.G), int(c.B)-int(q.B)
				if distance := 2*dr*dr + 3*dg*dg + db*db; distance < best {
					best, b.lookup[c] = distance, byte(i+1)
				}
			}
		}
	}
	return b, nil
}

func (b *backdrop) index(c color.RGBA) byte {
	if idx := b.lookup[c]; idx != 0 {
		return idx
	}
	return byte(1 + b.cover.Palette[1:].Index(c))
}

func (b *backdrop) animate(panel *image.RGBA, items database.VendingShelf) ([]byte, error) {
	if panel.Rect != b.cover.Rect {
		return nil, fmt.Errorf("unexpected %s dimensions: %v", b.name, b.cover.Rect)
	}
	// Frame zero is also the complete, fitted poster for non-autoplay clients.
	cover := image.NewPaletted(panel.Rect, b.cover.Palette)
	copy(cover.Pix, b.cover.Pix)
	for y := shelfGlass.Min.Y; y < shelfGlass.Max.Y; y++ {
		for x := shelfGlass.Min.X; x < shelfGlass.Max.X; x++ {
			cover.SetColorIndex(x, y, b.index(panel.RGBAAt(x, y)))
		}
	}

	face, err := shelfFace()
	if err != nil {
		return nil, err
	}
	defer face.Close()
	soldOut := quantity(items) == 0
	var rows []int
	var names [database.ShelfCount]string
	for i, item := range items {
		names[i] = shelfLabel(item, i, false, soldOut)
		if font.MeasureString(face, names[i]).Ceil()*3/2 > shelfStrip(i).Dx() {
			rows = append(rows, i)
		}
	}
	cues := slices.Clone(b.motion)
	for i, row := range rows {
		first := 14 + i*(loopTicks-20)/len(rows)
		limit := 8 + (i+1)*(loopTicks-20)/len(rows)
		cues = append(cues, b.marquee(cover, face, row, names[row], first, limit)...)
	}
	slices.SortFunc(cues, func(a, b cue) int { return a.at - b.at })

	out := &gif.GIF{Config: image.Config{ColorModel: cover.Palette, Width: cover.Rect.Dx(), Height: cover.Rect.Dy()}}
	out.Image = append(out.Image, cover)
	prev := 0
	for _, c := range cues {
		if c.at-prev < 2 {
			return nil, fmt.Errorf("overlapping GIF cues at %d and %d cs", prev, c.at)
		}
		out.Delay = append(out.Delay, c.at-prev)
		out.Disposal = append(out.Disposal, gif.DisposalNone)
		out.Image = append(out.Image, c.frame)
		prev = c.at
	}
	out.Delay = append(out.Delay, loopTicks*tickDelay-prev)
	out.Disposal = append(out.Disposal, gif.DisposalNone)
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, out); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (b *backdrop) marquee(cover *image.Paletted, face font.Face, row int, name string, first, limit int) []cue {
	box := shelfStrip(row)
	natural := font.MeasureString(face, name).Ceil()
	// Fit the line into its turn instead of speeding it up. The roll-in,
	// holds and roll-out use 27 ticks in addition to the horizontal scan.
	width := min(natural*3/2, box.Dx()+scrollStep*(limit-first-27))
	height := box.Dy()
	rail := image.NewUniform(shelfRail)
	text := image.NewRGBA(image.Rect(0, 0, natural, face.Metrics().Height.Ceil()))
	draw.Draw(text, text.Bounds(), rail, image.Point{}, draw.Src)
	drawLabel(text, text.Bounds(), face, name, shelfInk)
	wide := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(wide, wide.Bounds(), rail, image.Point{}, draw.Src)
	var scaler draw.Scaler = draw.NearestNeighbor
	if width < natural {
		scaler = draw.CatmullRom
	}
	scaler.Scale(wide, image.Rect(0, 1, width, height-1), text, text.Bounds(), draw.Src, nil)
	full := image.NewPaletted(wide.Bounds(), cover.Palette)
	for i := range full.Pix {
		full.Pix[i] = b.index(wide.RGBAAt(i%width, i/width))
	}
	static := cover.SubImage(box).(*image.Paletted)
	window := func(x int) *image.Paletted {
		return full.SubImage(image.Rect(x, 0, x+box.Dx(), height)).(*image.Paletted)
	}
	var frames []cue
	// Roll the fitted label up to reveal the scan, then roll it back in.
	emit := func(t int, top, bottom *image.Paletted, split int) {
		out := image.NewPaletted(box, cover.Palette)
		for y := range height {
			src, pos := top, y+split
			if pos >= height {
				src, pos = bottom, pos-height
			}
			start := src.PixOffset(src.Rect.Min.X, src.Rect.Min.Y+pos)
			copy(out.Pix[y*out.Stride:(y+1)*out.Stride], src.Pix[start:start+out.Stride])
		}
		// Halfway between weather updates, so no two GIF frames share a timestamp.
		frames = append(frames, cue{t*tickDelay + tickDelay/2, out})
	}
	roll := [...]int{3, 9, 15, 21}
	for i, dy := range roll {
		emit(first+i, static, window(0), dy)
	}
	extra := width - box.Dx()
	steps := (extra + scrollStep - 1) / scrollStep
	for i := 1; i <= steps; i++ {
		emit(first+13+i, window(min(scrollStep*i, extra)), nil, 0)
	}
	for i, dy := range roll {
		emit(first+steps+24+i, window(extra), static, dy)
	}
	return frames
}
