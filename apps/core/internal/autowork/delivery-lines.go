package autowork

import (
	"bytes"
	"strings"
	"unicode/utf8"

	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// Count whole lines, including their terminator, from verified artifact bytes.
// A binary change or a diff above the work limit makes the complete total
// unavailable. Never substitute a partial or approximate total in the UI.
type deliveryLineCounter struct {
	counts    store.DeliveryLineCounts
	remaining int
	unknown   bool
}

func newDeliveryLineCounter() deliveryLineCounter {
	return deliveryLineCounter{remaining: 4_000_000}
}

func countTextLines(body []byte) int {
	n := bytes.Count(body, []byte{'\n'})
	if len(body) != 0 && body[len(body)-1] != '\n' {
		n++
	}
	return n
}

func (c *deliveryLineCounter) add(before, after []byte) {
	if c.unknown {
		return
	}
	if !utf8.Valid(before) || !utf8.Valid(after) || bytes.IndexByte(before, 0) >= 0 || bytes.IndexByte(after, 0) >= 0 {
		c.unknown = true
		return
	}
	n, m := countTextLines(before), countTextLines(after)
	if n == 0 || m == 0 {
		c.counts.Added += m
		c.counts.Removed += n
		return
	}
	if n+m > 100_000 || n > c.remaining/m {
		c.unknown = true
		return
	}
	c.remaining -= n * m
	// Intern each line once, so the bounded LCS compares integers rather
	// than repeatedly comparing arbitrarily long lines.
	lines := make(map[string]int)
	parse := func(body []byte, size int) []int {
		out := make([]int, 0, size)
		for line := range strings.SplitAfterSeq(string(body), "\n") {
			if line == "" {
				continue
			}
			id, ok := lines[line]
			if !ok {
				id = len(lines)
				lines[line] = id
			}
			out = append(out, id)
		}
		return out
	}
	x, y := parse(before, n), parse(after, m)
	if len(y) > len(x) {
		x, y = y, x
	}
	row := make([]int, len(y)+1)
	for _, a := range x {
		diagonal := 0
		for j, b := range y {
			old := row[j+1]
			if a == b {
				row[j+1] = diagonal + 1
			} else {
				row[j+1] = max(row[j], old)
			}
			diagonal = old
		}
	}
	common := row[len(y)]
	c.counts.Added += m - common
	c.counts.Removed += n - common
}

func (c *deliveryLineCounter) result() *store.DeliveryLineCounts {
	if c.unknown {
		return nil
	}
	return &c.counts
}
