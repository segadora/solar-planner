package app

import "testing"

// PriceArea: saved setting > PRICE_AREA > DK2.
func TestPriceArea(t *testing.T) {
	for _, tc := range []struct {
		saved, env, want string
	}{
		{"DK1", "DK2", "DK1"},
		{"", "DK1", "DK1"},
		{"", "dk1", "DK1"},
		{"", "", "DK2"},
		{"", "nope", "DK2"},
		{"nope", "DK1", "DK1"},
	} {
		t.Setenv("PRICE_AREA", tc.env)
		if got := PriceArea(tc.saved); got != tc.want {
			t.Errorf("PriceArea(%q) with PRICE_AREA=%q = %q, want %q", tc.saved, tc.env, got, tc.want)
		}
	}
}
