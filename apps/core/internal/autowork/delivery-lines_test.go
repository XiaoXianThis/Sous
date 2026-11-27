package autowork

import (
	"strings"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestDeliveryLineCounts(t *testing.T) {
	c := newDeliveryLineCounter()
	c.add(nil, []byte("first\nlast"))
	c.add([]byte("gone\n\n"), nil)
	c.add([]byte("keep\nreplace\nlast"), []byte("keep\nnew\nlast\n"))
	c.add([]byte("a\nb\na\n"), []byte("b\na\n"))
	if got := c.result(); got == nil || *got != (store.DeliveryLineCounts{Added: 4, Removed: 5}) {
		t.Fatalf("whole-line changes = %+v", got)
	}
}

func TestDeliveryLineCountsOmitNonTextAndOverLimitTotals(t *testing.T) {
	for _, tc := range []struct{ before, after string }{
		{"", "some\x00bytes"},
		{"\xff", "text"},
		{strings.Repeat("a\n", 2001), strings.Repeat("b\n", 2000)},
	} {
		c := newDeliveryLineCounter()
		c.add(nil, []byte("known text\n"))
		c.add([]byte(tc.before), []byte(tc.after))
		if c.result() != nil {
			t.Fatal("a missing file count must hide the whole total")
		}
	}
}
