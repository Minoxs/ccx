package main

import (
	"fmt"
	"math"
	"slices"
	"strings"
)

// columnChart draws one column per value over a zero baseline, with first and
// last naming the ends of the time axis. It sticks to half blocks because
// common Windows console fonts lack the finer ones
func columnChart(values []int64, rows int, first, last string) []string {
	peak := max(slices.Max(values), 1)
	halves := make([]int, len(values))
	for i, v := range values {
		halves[i] = int(math.Round(float64(v) / float64(peak) * float64(rows*2)))
		if v > 0 {
			halves[i] = max(halves[i], 1)
		}
	}

	lines := make([]string, 0, rows+2)
	for row := rows - 1; row >= 0; row-- {
		label := ""
		if row == rows-1 {
			label = compactCount(peak)
		}
		var cells strings.Builder
		for _, h := range halves {
			cells.WriteString(columnCell(h - row*2))
		}
		lines = append(lines, fmt.Sprintf("  %7s │%s", label, cells.String()))
	}
	width := len(values) * 2
	lines = append(lines, fmt.Sprintf("  %7s └%s", "0", strings.Repeat("─", width)))
	gap := max(width-len(first)-len(last), 1)
	return append(lines, fmt.Sprintf("  %7s  %s%s%s", "", first, strings.Repeat(" ", gap), last))
}

func columnCell(halves int) string {
	switch {
	case halves >= 2:
		return "█ "
	case halves == 1:
		return "▄ "
	default:
		return "  "
	}
}

func compactCount(n int64) string {
	switch {
	case n >= 999_950_000:
		return fmt.Sprintf("%.2fB", float64(n)/1e9)
	case n >= 999_950:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1000:
		return fmt.Sprintf("%.1fK", float64(n)/1e3)
	default:
		return fmt.Sprint(n)
	}
}
