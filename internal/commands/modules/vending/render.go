package vending

import (
	"bytes"
	"embed"
	"fmt"
	"image"
	"image/png"
	"slices"
	"sync"

	"gamerpal/internal/database"
	"golang.org/x/image/draw"
)

//go:embed assets/*.png assets/*.gif
var artwork embed.FS

// Each sheet has the lit scene above the out-of-order scene. The 90x126
// strips keep the reflections and taped sign aligned across all six rows.
var colours = []string{"Coral", "Gold", "Blue", "Mint", "Lilac", "Pink", "Peach", "Teal"}
var codes = [database.ShelfCount]string{"A1", "A2", "A3", "B1", "B2", "B3"}

type sprites struct{ cabinet, shelves, controls image.Image }

var loadArt = sync.OnceValues(func() (sprites, error) {
	var a sprites
	for name, dst := range map[string]*image.Image{"cabinet": &a.cabinet, "shelves": &a.shelves, "controls": &a.controls} {
		data, err := artwork.ReadFile("assets/" + name + ".png")
		if err != nil {
			return a, err
		}
		*dst, err = png.Decode(bytes.NewReader(data))
		if err != nil {
			return a, err
		}
	}
	return a, nil
})

func enlarge(src image.Image, scale int) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, src.Bounds().Dx()*scale, src.Bounds().Dy()*scale))
	draw.NearestNeighbor.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)
	return dst
}

func encodePNG(img image.Image) ([]byte, error) {
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func render(items database.VendingShelf, closed bool) ([]byte, error) {
	panel, err := renderScene(items, closed)
	if err != nil {
		return nil, err
	}
	return encodePNG(panel)
}

func renderScene(items database.VendingShelf, closed bool) (*image.RGBA, error) {
	a, err := loadArt()
	if err != nil {
		return nil, err
	}
	layer := 0
	if closed {
		layer = 1
	}
	img := image.NewRGBA(image.Rect(0, 0, 288, 236))
	draw.Draw(img, img.Bounds(), a.cabinet, image.Pt(0, layer*236), draw.Src)
	total := 0
	hasOffers := false
	for i, item := range items {
		if item.Name == "" || item.Skipped {
			continue
		}
		hasOffers = true
		y := i * 21
		if item.Left < 0 || item.Left > 6 {
			return nil, fmt.Errorf("invalid quantity on %s", codes[i])
		}
		col := slices.Index(colours, item.Color)
		width := item.Left * 15
		if item.Left == 0 {
			col, width = len(colours), 90
		} else if col < 0 {
			return nil, fmt.Errorf("unknown colour on %s", codes[i])
		}
		total += item.Left
		draw.Draw(img, image.Rect(86, 33+y, 86+width, 54+y), a.shelves, image.Pt(col*90, layer*126+y), draw.Src)
	}
	soldOut := hasOffers && total == 0
	if !closed && soldOut {
		draw.Draw(img, image.Rect(86, 33, 176, 159), a.shelves, image.Pt(810, 0), draw.Src)
	}
	panel := enlarge(img, 3)
	if err := drawShelfNames(panel, items, closed, soldOut); err != nil {
		return nil, fmt.Errorf("draw shelf names: %w", err)
	}
	return panel, nil
}

func keypad(slot int) ([]byte, error) {
	a, err := loadArt()
	if err != nil {
		return nil, err
	}
	key := image.NewRGBA(image.Rect(0, 0, 21, 39))
	draw.Draw(key, key.Bounds(), a.controls, image.Pt(21*slot, 0), draw.Src)
	return encodePNG(enlarge(key, 4))
}
