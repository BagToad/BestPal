package advent

import (
	"bytes"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRenderCalendar_States(t *testing.T) {
	cases := []CalendarData{
		{TotalDays: 25, Phase: PhasePre},
		{TotalDays: 25, CurrentDay: 1, Phase: PhaseActive},
		{TotalDays: 25, CurrentDay: 12, Phase: PhaseActive, DoorsOpened: 1420, SetsCompleted: 63, TradesMade: 89},
		{TotalDays: 25, CurrentDay: 25, Phase: PhaseActive},
		{TotalDays: 25, CurrentDay: 26, Phase: PhaseWrapUp},
		{TotalDays: 25, CurrentDay: 26, Phase: PhaseFrozen},
		{TotalDays: 12, CurrentDay: 5, Phase: PhaseActive},
		{TotalDays: 1, CurrentDay: 1, Phase: PhaseActive},
		{TotalDays: 23, CurrentDay: 23, Phase: PhaseActive},
		{TotalDays: 31, CurrentDay: 31, Phase: PhaseActive},
	}
	// ADVENT_RENDER_DIR saves the images for eyeballing against the mockups.
	outDir := os.Getenv("ADVENT_RENDER_DIR")
	for _, data := range cases {
		t.Run(fmt.Sprintf("%d-days-day-%d-phase-%d", data.TotalDays, data.CurrentDay, data.Phase), func(t *testing.T) {
			start := time.Now()
			raw, err := RenderCalendarPNG(data)
			require.NoError(t, err)
			t.Logf("rendered in %v", time.Since(start))
			img, err := png.Decode(bytes.NewReader(raw))
			require.NoError(t, err)
			require.Equal(t, 900, img.Bounds().Dx())
			require.Equal(t, 675, img.Bounds().Dy())
			if outDir != "" {
				name := fmt.Sprintf("advent_%d_%02d_%d.png", data.TotalDays, data.CurrentDay, data.Phase)
				require.NoError(t, os.WriteFile(filepath.Join(outDir, name), raw, 0o644))
			}
		})
	}
}

func TestGridCols(t *testing.T) {
	require.Equal(t, 4, gridCols(12))
	require.Equal(t, 5, gridCols(13))
	require.Equal(t, 5, gridCols(25))
	require.Equal(t, 6, gridCols(26))
	require.Equal(t, 6, gridCols(31))
}
