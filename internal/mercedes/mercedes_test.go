package mercedes

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// putTag and its friends encode protobuf by hand in the tests.
func putTag(b []byte, field, wire int) []byte {
	return appendVarint(b, uint64(field<<3|wire))
}

func appendVarint(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

func putStr(b []byte, field int, s string) []byte {
	b = putTag(b, field, 2)
	b = appendVarint(b, uint64(len(s)))
	return append(b, s...)
}

// testUpdate encodes a VEPUpdate like the vehicleattributes endpoint sends
// it: emit_timestamp_in_ms, then one attributes field-11 occurrence per map
// entry.
func testUpdate(t *testing.T, soc, socAtMs, rangeKm int64) []byte {
	t.Helper()
	attr := func(intField, ms int64) []byte {
		a := putTag(nil, 4, 0) // int_value
		a = appendVarint(a, uint64(intField))
		a = putTag(a, 10, 0) // timestamp_in_ms
		a = appendVarint(a, uint64(ms))
		// An unknown field the decoder must skip: display_value = 11.
		return putStr(a, 11, "62 %")
	}
	entry := func(k string, v []byte) []byte {
		e := putStr(nil, 1, k) // entry.key
		e = putTag(e, 2, 2)    // entry.value
		e = appendVarint(e, uint64(len(v)))
		return append(e, v...)
	}
	wrap := func(e []byte) []byte {
		out := putTag(nil, 11, 2) // VEPUpdate.attributes
		out = appendVarint(out, uint64(len(e)))
		return append(out, e...)
	}
	var body []byte
	body = putTag(body, 14, 0) // emit_timestamp_in_ms
	body = appendVarint(body, uint64(socAtMs))
	body = append(body, wrap(entry("soc", attr(soc, socAtMs)))...)
	body = append(body, wrap(entry("rangeelectric", attr(rangeKm, socAtMs)))...)
	return body
}

func TestDecodeUpdate(t *testing.T) {
	u, err := decodeUpdate(testUpdate(t, 62, 1766600000000, 284))
	if err != nil {
		t.Fatal(err)
	}
	if u.vin != "" {
		t.Errorf("vin = %q, want empty", u.vin)
	}
	if got := u.attrs["soc"]; !got.hasInt || got.intVal != 62 {
		t.Errorf("soc = %+v, want 62", got)
	}
	if got := u.attrs["rangeelectric"]; got.intVal != 284 {
		t.Errorf("rangeelectric = %+v, want 284", got)
	}
}

func TestDecodeUpdateVINAndBool(t *testing.T) {
	// vin = 2, plus a bool attribute the decoder keeps as boolVal.
	vin := putStr(nil, 2, "WX1TEST")
	entry := putStr(nil, 1, "chargingactive")
	entry = putTag(entry, 2, 2)
	attr := putTag(nil, 5, 0)
	attr = appendVarint(attr, 1)
	entry = appendVarint(entry, uint64(len(attr)))
	entry = append(entry, attr...)
	body := append(vin, putTag(nil, 11, 2)...)
	body = appendVarint(body, uint64(len(entry)))
	body = append(body, entry...)
	u, err := decodeUpdate(body)
	if err != nil {
		t.Fatal(err)
	}
	if u.vin != "WX1TEST" {
		t.Errorf("vin = %q", u.vin)
	}
	if got := u.attrs["chargingactive"]; got.boolVal != true {
		t.Errorf("chargingactive = %+v", got)
	}
}

func TestDecodeUpdateMissingSOC(t *testing.T) {
	// Only an unknown attribute: the soc lookup must fail cleanly.
	entry := putStr(nil, 1, "precondNow")
	entry = putTag(entry, 2, 2)
	attr := putTag(nil, 5, 0)
	attr = appendVarint(attr, 1)
	entry = appendVarint(entry, uint64(len(attr)))
	entry = append(entry, attr...)
	body := putTag(nil, 11, 2)
	body = appendVarint(body, uint64(len(entry)))
	body = append(body, entry...)
	u, err := decodeUpdate(body)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := u.attrs["soc"]; ok {
		t.Error("soc present, want absent")
	}
}

func TestDecodeUpdateGarbage(t *testing.T) {
	if _, err := decodeUpdate([]byte{0x0f}); err == nil { // field 1, wire 7
		t.Error("garbage accepted")
	}
}

func TestClientStatusAndRefresh(t *testing.T) {
	// The widget endpoint: require the Authorization header, answer with the
	// protobuf body. The token endpoint: require the refresh grant, answer
	// with an access token.
	widget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/vehicle/WX1TEST/vehicleattributes" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") == "" {
			t.Error("no Authorization header")
			w.WriteHeader(401)
			return
		}
		if r.Header.Get("Ris-Os-Name") != "ios" {
			t.Error("app identity headers missing")
		}
		_, _ = w.Write(testUpdate(t, 62, 1766600000000, 284))
	}))
	defer widget.Close()
	id := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "rt1" {
			t.Errorf("form = %v", r.Form)
		}
		_, _ = w.Write([]byte(`{"access_token":"at1","expires_in":3600}`))
	}))
	defer id.Close()

	c := New(RegionEMEA, "rt1")
	c.id, c.bff, c.widget = id.URL, widget.URL, widget.URL
	st, err := c.Status(context.Background(), "WX1TEST")
	if err != nil {
		t.Fatal(err)
	}
	if st.SOC != 62 || st.RangeKm != 284 {
		t.Errorf("status = %+v", st)
	}
	want := "2025-12-24T18:13:20Z" // 1766600000 s
	if got := st.SOCAt.UTC().Format("2006-01-02T15:04:05Z"); got != want {
		t.Errorf("SOCAt = %s, want %s", got, want)
	}
	// The second call reuses the access token (the token server is closed).
	id.Close()
	if _, err := c.Status(context.Background(), "WX1TEST"); err != nil {
		t.Errorf("second status: %v", err)
	}
}

func TestClientVehicles(t *testing.T) {
	bff := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/vehicles" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if r.Header.Get("User-Agent") == "" {
			t.Error("no user agent")
		}
		_, _ = w.Write([]byte(`{"AssignedVehicles":[{"Vin":"WX1AAA"},{"Fin":"FIN1"}],"Fleets":[{"BookedVehicles":[{"Vin":"WX1BBB"}]}]}`))
	}))
	defer bff.Close()
	c := New(RegionEMEA, "rt1")
	c.bff = bff.URL
	c.mu.Lock()
	c.token = "at"
	c.exp = time.Now().Add(time.Hour)
	c.mu.Unlock()
	vs, err := c.Vehicles(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 3 || vs[0].VIN != "WX1AAA" || vs[2].VIN != "WX1BBB" {
		t.Errorf("vehicles = %+v", vs)
	}
}

func TestClientBadJSON(t *testing.T) {
	bff := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html>blocked</html>"))
	}))
	defer bff.Close()
	c := New(RegionEMEA, "rt1")
	c.bff = bff.URL
	c.mu.Lock()
	c.token = "at"
	c.exp = time.Now().Add(time.Hour)
	c.mu.Unlock()
	if _, err := c.Vehicles(context.Background()); err == nil {
		t.Error("HTML accepted as JSON")
	}
}

func TestTokenRefreshErrorCarriesTheBody(t *testing.T) {
	id := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer id.Close()
	c := New(RegionEMEA, "expired")
	c.id = id.URL
	_, err := c.access(context.Background())
	if err == nil {
		t.Fatal("no error")
	}
	if s := err.Error(); s != `token refresh: HTTP 401: {"error":"invalid_grant"}` {
		t.Errorf("err = %q", s)
	}
}

func TestRefreshTokenRotation(t *testing.T) {
	id := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"at2","refresh_token":"rt2","expires_in":10}`))
	}))
	defer id.Close()
	c := New(RegionEMEA, "rt1")
	c.id = id.URL
	if _, err := c.access(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	rt := c.RefreshToken
	c.mu.Unlock()
	if rt != "rt2" {
		t.Errorf("refresh token = %q, want the rotated rt2", rt)
	}
}

func TestValidRegion(t *testing.T) {
	for _, r := range []string{RegionEMEA, RegionAPAC, RegionNORAM} {
		if !ValidRegion(r) {
			t.Errorf("ValidRegion(%q) = false", r)
		}
	}
	if ValidRegion("eu") {
		t.Error("eu accepted")
	}
}

// socUpdate encodes a VEPUpdate with one "soc" attribute built by attr, and
// an emit time different from the attribute's own.
func socUpdate(attr []byte) []byte {
	e := putStr(nil, 1, "soc")
	e = putTag(e, 2, 2)
	e = appendVarint(e, uint64(len(attr)))
	e = append(e, attr...)
	b := putTag(nil, 14, 0)
	b = appendVarint(b, 1766700000000) // emit time: later than the value
	b = putTag(b, 11, 2)
	b = appendVarint(b, uint64(len(e)))
	return append(b, e...)
}

func statusFrom(t *testing.T, body []byte) (Status, error) {
	t.Helper()
	widget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	t.Cleanup(widget.Close)
	c := New(RegionEMEA, "rt")
	c.SetEndpoints("unused", widget.URL, widget.URL)
	c.SetFreshAccessToken("at")
	return c.Status(context.Background(), "WX1TEST")
}

// A soc attribute without a valid value is no reading, never 0 %.
func TestStatusRejectsAnUnavailableSOC(t *testing.T) {
	status := putTag(nil, 3, 0) // status = 4 (not available), no value
	status = appendVarint(status, 4)
	notValid := putTag(nil, 3, 0) // status 3 with a stale int value
	notValid = appendVarint(notValid, 3)
	notValid = putTag(notValid, 4, 0)
	notValid = appendVarint(notValid, 55)
	nilValue := putTag(nil, 8, 0) // nil_value = true
	nilValue = appendVarint(nilValue, 1)
	onlyText := putStr(nil, 11, "--") // display_value only
	for name, attr := range map[string][]byte{"status": status, "invalid": notValid, "nil": nilValue, "no value": onlyText} {
		if _, err := statusFrom(t, socUpdate(attr)); !errors.Is(err, ErrNoSOC) {
			t.Errorf("%s: err = %v, want ErrNoSOC", name, err)
		}
	}
}

func TestStatusReadsADoubleSOCAndTheCarsTimestamp(t *testing.T) {
	attr := putTag(nil, 7, 1) // double_value = 61.5
	var d [8]byte
	binary.LittleEndian.PutUint64(d[:], math.Float64bits(61.5))
	attr = append(attr, d[:]...)
	attr = putTag(attr, 1, 0) // timestamp (seconds) only
	attr = appendVarint(attr, 1766600000)
	st, err := statusFrom(t, socUpdate(attr))
	if err != nil {
		t.Fatal(err)
	}
	if st.SOC != 61.5 {
		t.Errorf("SOC = %v, want 61.5", st.SOC)
	}
	// The attribute's own time, not the later emit time.
	if !st.SOCAt.Equal(time.Unix(1766600000, 0)) {
		t.Errorf("SOCAt = %v, want the attribute's timestamp", st.SOCAt)
	}
}

func TestOnTokensSeesTheRotatedPair(t *testing.T) {
	id := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"at2","refresh_token":"rt2","expires_in":3600}`))
	}))
	defer id.Close()
	c := New(RegionEMEA, "rt1")
	c.id = id.URL
	var got []string
	c.OnTokens = func(access, refresh string) {
		// The callback runs outside the client's lock: using the client
		// here must not deadlock.
		c.SetEndpoints("", "", "")
		got = append(got, access, refresh)
	}
	for i := 0; i < 2; i++ { // the second call reuses the token: no callback
		if _, err := c.access(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 2 || got[0] != "at2" || got[1] != "rt2" {
		t.Fatalf("OnTokens got %v, want one call with at2, rt2", got)
	}
}

// chargeLimitUpdate encodes a VEPUpdate with soc 70, a chargePrograms
// attribute holding programs (program, max_soc pairs) and, when sel >= 0,
// a selectedChargeProgram attribute.
func chargeLimitUpdate(programs [][2]int64, sel int64) []byte {
	entry := func(k string, v []byte) []byte {
		e := putStr(nil, 1, k)
		e = putTag(e, 2, 2)
		e = appendVarint(e, uint64(len(v)))
		e = append(e, v...)
		out := putTag(nil, 11, 2)
		out = appendVarint(out, uint64(len(e)))
		return append(out, e...)
	}
	intAttr := func(v int64) []byte {
		return appendVarint(putTag(nil, 4, 0), uint64(v))
	}
	var list []byte
	for _, p := range programs {
		var pp []byte
		if p[0] != 0 { // proto3 leaves the default program out
			pp = appendVarint(putTag(pp, 1, 0), uint64(p[0]))
		}
		pp = appendVarint(putTag(pp, 2, 0), uint64(p[1]))
		pp = appendVarint(putTag(pp, 3, 0), 1) // auto_unlock: skipped
		list = putTag(list, 1, 2)
		list = appendVarint(list, uint64(len(pp)))
		list = append(list, pp...)
	}
	cp := putTag(nil, 31, 2) // charge_programs_value
	cp = appendVarint(cp, uint64(len(list)))
	cp = append(cp, list...)
	body := entry("soc", intAttr(70))
	body = append(body, entry("chargePrograms", cp)...)
	if sel >= 0 {
		body = append(body, entry("selectedChargeProgram", intAttr(sel))...)
	}
	return body
}

func TestStatusReadsTheChargeLimitOfTheSelectedProgram(t *testing.T) {
	cases := []struct {
		name     string
		programs [][2]int64
		sel      int64
		want     float64
	}{
		{"default program, no selection", [][2]int64{{0, 90}, {2, 80}}, -1, 90},
		{"home program", [][2]int64{{0, 100}, {2, 80}, {3, 70}}, 2, 80},
		{"by position when the program field is missing", [][2]int64{{0, 100}, {0, 90}}, 1, 90},
		{"no entry for the selection", [][2]int64{{0, 90}}, 3, 0},
		{"no limit set", [][2]int64{{0, 0}}, 0, 0},
	}
	for _, c := range cases {
		st, err := statusFrom(t, chargeLimitUpdate(c.programs, c.sel))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if st.SOC != 70 || st.MaxSOC != c.want {
			t.Errorf("%s: SOC %v, MaxSOC %v, want 70 and %v", c.name, st.SOC, st.MaxSOC, c.want)
		}
	}
	// No chargePrograms at all: unknown, and the SOC still reads.
	st, err := statusFrom(t, socUpdate(appendVarint(putTag(nil, 4, 0), 70)))
	if err != nil || st.MaxSOC != 0 {
		t.Fatalf("without chargePrograms: %+v, %v; want MaxSOC 0", st, err)
	}
}
