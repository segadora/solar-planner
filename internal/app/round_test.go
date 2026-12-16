package app

import "testing"

// TestRoundHandlesNegativeValues is the regression test for the rounding
// helpers: the AI rows now format a signed net grid exchange, and the old
// int(f*10+0.5) form truncated toward zero, so -0.16 became -0.1 and -0.06
// became 0 instead of -0.2 and -0.1.
func TestRoundHandlesNegativeValues(t *testing.T) {
	for _, c := range []struct{ in, one, two float64 }{
		{-0.16, -0.2, -0.16},
		{-0.06, -0.1, -0.06},
		{-1.25, -1.3, -1.25},
		{0.16, 0.2, 0.16},
		{2.45, 2.5, 2.45},
		{0, 0, 0},
	} {
		if got := round1(c.in); got != c.one {
			t.Errorf("round1(%v) = %v, want %v", c.in, got, c.one)
		}
		if got := round2(c.in); got != c.two {
			t.Errorf("round2(%v) = %v, want %v", c.in, got, c.two)
		}
	}
}
