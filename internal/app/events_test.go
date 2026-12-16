package app

import (
	"strings"
	"testing"
)

func TestCompactError(t *testing.T) {
	long := strings.Repeat("x", 500)
	for _, tc := range []struct{ name, in, want string }{
		{"plain", "write rejected", "write rejected"},
		{"html 502", "get metrics: API error 502: <html>\r\n<head><title>502 Bad Gateway</title></head>\r\n<body>\r\n<center><h1>502 Bad Gateway</h1></center>\r\n<hr><center>nginx</center>\r\n</body>\r\n</html>\r\n",
			"get metrics: API error 502: 502 Bad Gateway"},
		{"html no title", "boom <html><body>x</body></html> end", "boom (HTML response) end"},
		{"crlf and runs", "a\r\nb  \t c\n\n d", "a b c d"},
		{"empty", "", ""},
	} {
		if got := compactError(tc.in); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
	got := compactError(long)
	if r := []rune(got); len(r) != maxErrorLen || !strings.HasSuffix(got, "…") {
		t.Errorf("long: len %d %q", len(r), got[len(got)-5:])
	}
}
