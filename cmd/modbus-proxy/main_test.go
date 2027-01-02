package main

import "testing"

// TestWritesAllowed: only a value that parses as true forwards writes; a typo
// keeps the proxy read-only, like CONTROL_ENABLED.
func TestWritesAllowed(t *testing.T) {
	for v, want := range map[string]bool{
		"": false, "false": false, "0": false, "ture": false, "yes": false,
		"true": true, "1": true, "TRUE": true,
	} {
		if got := writesAllowed(v); got != want {
			t.Errorf("writesAllowed(%q) = %v, want %v", v, got, want)
		}
	}
}
