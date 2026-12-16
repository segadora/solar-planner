package solar

import "testing"

// Every reader of a battery level must agree on what a level is.
func TestUsableSOC(t *testing.T) {
	for _, v := range []any{float64(0), 11, int64(39), float32(50), "55", " 60 ", 100} {
		if pct, ok := UsableSOC(v); !ok || pct < 0 || pct > 100 {
			t.Fatalf("%v: usable = %v (%v)", v, pct, ok)
		}
	}
	for _, v := range []any{nil, "", " ", "abc", "NaN", "+Inf", -3, 250, true, []string{"11"}} {
		if pct, ok := UsableSOC(v); ok {
			t.Fatalf("%v: usable = %v, want no level", v, pct)
		}
	}
}
