package vending

import (
	"fmt"
	"image"
	"image/color"
	"strings"

	"gamerpal/internal/database"
	"golang.org/x/image/draw"
	"golang.org/x/text/unicode/norm"
	"golang.org/x/text/unicode/runenames"
)

// The cabinet's 3x5 price-tag alphabet, with a sixth row for descenders.
var shelfLetters = map[rune]string{
	'A': "010/101/111/101/101", 'B': "110/101/110/101/110", 'C': "011/100/100/100/011",
	'D': "110/101/101/101/110", 'E': "111/100/110/100/111", 'F': "111/100/110/100/100",
	'G': "011/100/101/101/011", 'H': "101/101/111/101/101", 'I': "111/010/010/010/111",
	'J': "001/001/001/101/010", 'K': "101/101/110/101/101", 'L': "100/100/100/100/111",
	'M': "10001/11011/10101/10001/10001", 'N': "1001/1101/1011/1001/1001", 'O': "010/101/101/101/010",
	'P': "110/101/110/100/100", 'Q': "010/101/101/111/011", 'R': "110/101/110/101/101",
	'S': "011/100/010/001/110", 'T': "111/010/010/010/010", 'U': "101/101/101/101/111",
	'V': "101/101/101/101/010", 'W': "10001/10001/10101/10101/01010", 'X': "101/101/010/101/101",
	'Y': "101/101/010/010/010", 'Z': "111/001/010/100/111",
	'a': "000/011/101/101/011", 'b': "100/110/101/101/110", 'c': "000/011/100/100/011",
	'd': "001/011/101/101/011", 'e': "000/010/101/110/011", 'f': "011/010/111/010/010",
	'g': "000/011/101/011/001/110", 'h': "100/110/101/101/101", 'i': "1/0/1/1/1",
	'j': "01/00/01/01/01/10", 'k': "100/101/110/101/101", 'l': "10/10/10/10/01",
	'm': "00000/11010/10101/10101/10101", 'n': "000/110/101/101/101", 'o': "000/010/101/101/010",
	'p': "000/110/101/101/110/100", 'q': "000/011/101/101/011/001", 'r': "000/101/110/100/100",
	's': "000/011/110/001/110", 't': "010/111/010/010/001", 'u': "000/101/101/101/011",
	'v': "000/101/101/101/010", 'w': "00000/10001/10101/10101/01010", 'x': "000/101/010/010/101",
	'y': "000/101/101/011/001/110", 'z': "000/111/001/010/111",
	'0': "111/101/101/101/111", '1': "010/110/010/010/111", '2': "110/001/010/100/111",
	'3': "110/001/010/001/110", '4': "101/101/111/001/001", '5': "111/100/110/001/110",
	'6': "011/100/111/101/111", '7': "111/001/010/010/010", '8': "111/101/111/101/111",
	'9': "111/101/111/001/110", ' ': "00/00", '.': "0/0/0/0/1", ',': "00/00/00/00/01/10",
	'!': "1/1/1/0/1", '?': "110/001/010/000/010", '\'': "1/1", '"': "101/101",
	':': "0/1/0/1", ';': "00/01/00/01/10", '-': "000/000/111", '_': "000/000/000/000/111",
	'(': "01/10/10/10/01", ')': "10/01/01/01/10", '/': "001/001/010/100/100",
	'&': "0100/1010/0101/1010/0101", '+': "000/010/111/010", '#': "01010/11111/01010/11111/01010",
	'%': "101/001/010/100/101", '*': "101/010/101", '=': "000/111/000/111",
	'$': "010/111/110/011/111/010", '^': "010/101", '~': "0000/0000/0101/1010",
	'`': "10/01", '\\': "100/100/010/001/001", '|': "1/1/1/1/1",
	'[': "11/10/10/10/11", ']': "11/01/01/01/11", '{': "011/010/100/010/011", '}': "110/010/001/010/110",
	'<': "001/010/100/010/001", '>': "100/010/001/010/100", '@': "01110/10001/10111/10111/10000/01110",
}

func drawShelfNames(panel *image.RGBA, items database.VendingShelf, closed, soldOut bool) {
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
		drawLabel(panel, box, labelText(item.Name), ink)
	}
}

func labelText(name string) string {
	var text strings.Builder
	for _, r := range norm.NFD.String(name) {
		switch r {
		case '\ufe0e', '\ufe0f', '\u200d':
			continue
		case '’', '‘':
			r = '\''
		case '“', '”':
			r = '"'
		}
		if r >= 0x300 && r <= 0x36f {
			continue
		}
		if _, ok := shelfLetters[r]; ok {
			text.WriteRune(r)
		} else if label := runenames.Name(r); label != "" && !strings.HasPrefix(label, "<") {
			text.WriteString(":" + strings.ToLower(label) + ":")
		} else {
			fmt.Fprintf(&text, "U+%04X", r)
		}
	}
	return text.String()
}

func labelWidth(text string) int {
	w := 0
	for _, r := range text {
		w += strings.IndexByte(shelfLetters[r], '/') + 1
	}
	return max(0, w-1)
}

func drawLabel(dst *image.RGBA, box image.Rectangle, name string, ink color.RGBA) {
	lines := []string{name}
	if labelWidth(name)*2 > box.Dx() {
		// Balance the two lines, preferring a space near the midpoint.
		mid := len(name) / 2
		for d := 0; d < len(name)/5; d++ {
			if name[mid-d] == ' ' {
				mid -= d
				break
			}
			if name[mid+d] == ' ' {
				mid += d
				break
			}
		}
		lines = []string{strings.TrimSpace(name[:mid]), strings.TrimSpace(name[mid:])}
	}
	w := 0
	for _, line := range lines {
		w = max(w, labelWidth(line))
	}
	if w == 0 {
		return
	}
	stamp := image.NewRGBA(image.Rect(0, 0, w, 6*len(lines)))
	for n, line := range lines {
		x := 0
		for _, r := range line {
			glyph := shelfLetters[r]
			for j, row := range strings.Split(glyph, "/") {
				for k, bit := range row {
					if bit == '1' {
						stamp.SetRGBA(x+k, n*6+j, ink)
					}
				}
			}
			x += strings.IndexByte(glyph, '/') + 1
		}
	}
	// Match the 3px shelf-code grid. Condense wide lines horizontally
	// before reducing the height for a second line.
	width, height := w*3, 18
	if len(lines) > 1 {
		width, height = w*2, box.Dy()
	}
	at := box.Min.Add(image.Pt(0, (box.Dy()-height)/2))
	target := image.Rect(0, 0, min(width, box.Dx()), height).Add(at)
	draw.NearestNeighbor.Scale(dst, target, stamp, stamp.Bounds(), draw.Over, nil)
}
