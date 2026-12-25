package vending

import (
	"bytes"
	"errors"
	"image"
	"image/gif"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"gamerpal/internal/database"
	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/require"
)

func TestSeasonsChangeAtLocalMidnight(t *testing.T) {
	st := database.VendingMachine{
		Settings: database.VendingSettings{Channel: "2", Admin: "3", Zone: "America/Chicago"},
		Next:     friday.Unix(),
	}
	loc, err := time.LoadLocation(st.Settings.Zone)
	require.NoError(t, err)
	for _, tc := range []struct {
		month         time.Month
		before, after string
	}{
		{time.March, "winter", "spring"},
		{time.June, "spring", "summer"},
		{time.September, "summer", "fall"},
		{time.December, "fall", "winter"},
	} {
		midnight := time.Date(2026, tc.month, 1, 0, 0, 0, 0, loc).UTC()
		for when, season := range map[time.Time]string{midnight.Add(-time.Second): tc.before, midnight: tc.after} {
			name, err := panelFilename(st, when)
			require.NoError(t, err)
			require.Equal(t, "lillys-pad-"+season+".gif", name)
		}
	}
}

func TestPanelLoopsWithOneScrollingLabelAtATime(t *testing.T) {
	m := testMachine(t)
	st, err := m.db.Vending("1")
	require.NoError(t, err)
	st.Items[0].Name = "warm cinnamon roll + icing"
	st.Items[2].Name, st.Items[2].Skipped = "this shelf is taking the week off", true
	st.Items[3].Name = strings.Repeat("🐸", 100)
	st.Items[5].Name = "emotional support ducks"
	msg, err := m.panelMessage(st, m.now())
	require.NoError(t, err)
	require.Equal(t, "image/gif", msg.Files[0].ContentType)
	require.Equal(t, "attachment://"+msg.Files[0].Name, msg.Embeds[0].Image.URL)
	data, err := io.ReadAll(msg.Files[0].Reader)
	require.NoError(t, err)
	require.Less(t, len(data), 8<<20)
	loop, err := gif.DecodeAll(bytes.NewReader(data))
	require.NoError(t, err)
	require.Zero(t, loop.LoopCount)
	cover := loop.Image[0]
	require.Equal(t, image.Rect(0, 0, 864, 708), cover.Rect)
	still, err := renderScene(st.Items, false)
	require.NoError(t, err)
	for y := shelfGlass.Min.Y; y < shelfGlass.Max.Y; y++ {
		for x := shelfGlass.Min.X; x < shelfGlass.Max.X; x++ {
			if cover.ColorIndexAt(x, y) != m.backdrop.index(still.RGBAAt(x, y)) {
				t.Fatalf("autoplay-off frame differs from the live shelves at %d,%d", x, y)
			}
		}
	}

	var rows []int
	var last *image.Paletted
	elapsed, previous, shifts := 0, 0, 0
	checkReset := func() {
		if last == nil {
			return
		}
		for y := last.Rect.Min.Y; y < last.Rect.Max.Y; y++ {
			for x := last.Rect.Min.X; x < last.Rect.Max.X; x++ {
				if last.ColorIndexAt(x, y) != cover.ColorIndexAt(x, y) {
					t.Fatalf("label did not reset before the next turn at %d,%d", x, y)
				}
			}
		}
	}
	for i, im := range loop.Image {
		require.GreaterOrEqual(t, loop.Delay[i], 2)
		require.Equal(t, byte(gif.DisposalNone), loop.Disposal[i])
		if i > 0 && im.Rect.Overlaps(shelfGlass) {
			if last == nil || last.Rect != im.Rect {
				checkReset()
				for j := range codes {
					if im.Rect == shelfStrip(j) {
						rows = append(rows, j)
						break
					}
				}
				require.NotEmpty(t, rows)
				require.Equal(t, shelfStrip(rows[len(rows)-1]), im.Rect, "only a label can move inside the glass")
			} else if im.Rect == shelfStrip(0) && elapsed-previous == 8 {
				// Every row of pixels moves left by two pixels over 80 ms.
				shifted := true
				for y := range im.Rect.Dy() {
					a, b := y*im.Stride, y*last.Stride
					if !bytes.Equal(im.Pix[a:a+im.Rect.Dx()-2], last.Pix[b+2:b+im.Rect.Dx()]) {
						shifted = false
						break
					}
				}
				if shifted {
					shifts++
				}
			}
			last, previous = im, elapsed
		}
		elapsed += loop.Delay[i]
	}
	checkReset()
	require.Equal(t, []int{0, 3, 5}, rows)
	require.GreaterOrEqual(t, shifts, 45)
	require.Equal(t, 3200, elapsed)
}

func TestQuietPanelRetriesSeasonChangeWithoutRestocking(t *testing.T) {
	m := testMachine(t)
	boundary := time.Date(2027, time.June, 1, 5, 0, 0, 0, time.UTC)
	now := boundary.Add(-time.Minute)
	m.now = func() time.Time { return now }
	m.panelFile = "lillys-pad-spring.gif"
	require.NoError(t, m.db.UpdateVending("1", func(st *database.VendingMachine) error {
		st.Settings.Zone = "America/Chicago"
		st.Next = boundary.Add(24 * time.Hour).Unix()
		st.Panel.Dirty, st.Review.Dirty = false, false
		return nil
	}))
	before, err := m.db.Vending("1")
	require.NoError(t, err)
	s, err := discordgo.New("")
	require.NoError(t, err)
	m.session = s
	var uploads []string
	s.Client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodPatch, r.Method)
		require.True(t, strings.HasSuffix(r.URL.Path, "/channels/2/messages/4"))
		require.NoError(t, r.ParseMultipartForm(4<<20))
		defer r.MultipartForm.RemoveAll()
		file := r.MultipartForm.File["files[0]"][0]
		require.Equal(t, "image/gif", file.Header.Get("Content-Type"))
		require.Contains(t, r.FormValue("payload_json"), "attachment://"+file.Filename)
		uploads = append(uploads, file.Filename)
		if len(uploads) == 1 {
			return nil, errors.New("offline")
		}
		return jsonResponse(`{"id":"4","channel_id":"2"}`), nil
	})
	require.NoError(t, m.tick())
	require.Empty(t, uploads)
	now = boundary
	require.ErrorContains(t, m.tick(), "offline")
	require.NoError(t, m.tick())
	require.NoError(t, m.tick())
	require.Equal(t, []string{"lillys-pad-summer.gif", "lillys-pad-summer.gif"}, uploads)
	after, err := m.db.Vending("1")
	require.NoError(t, err)
	require.Equal(t, before, after)
}
