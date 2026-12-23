package prices

import (
	"testing"
	"time"
)

// The Prices tab asks for yesterday too: the summary then starts at
// yesterday's midnight; the plain summary still starts today.
func TestSummaryPastStartsYesterday(t *testing.T) {
	s, st, _ := newTestService(t, "Radius")
	yesterday := midnight(time.Now().UTC()).AddDate(0, 0, -1)
	if err := st.SaveSpot("DK2", spotHours(yesterday, 72), yesterday); err != nil {
		t.Fatal(err)
	}
	sum, err := s.SummaryWith(SummaryOptions{Past: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(sum.Series) == 0 || !sum.Series[0].Start.Equal(yesterday) {
		t.Fatalf("first point %v, want yesterday %v", sum.Series[0].Start, yesterday)
	}
	if len(sum.Days) < 2 || sum.Days[0].Label != "Yesterday" || sum.Days[1].Label != "Today" {
		t.Fatalf("days %+v, want Yesterday, Today, …", sum.Days)
	}
	plain, err := s.Summary()
	if err != nil {
		t.Fatal(err)
	}
	if !plain.Series[0].Start.Equal(yesterday.AddDate(0, 0, 1)) || plain.Days[0].Label != "Today" {
		t.Fatalf("plain summary starts %v (%s), want today", plain.Series[0].Start, plain.Days[0].Label)
	}
}

// The plain summary shows the forecast for the day after tomorrow, and with
// every Carnot hour all days; published prices still win.
func TestSummaryAllForecast(t *testing.T) {
	s, st, _ := newTestService(t, "Radius")
	s.SetCarnotKey("key", "user")
	today := midnight(time.Now().UTC())
	published := today.AddDate(0, 0, 2) // today and tomorrow published
	if err := st.SaveSpot("DK2", spotHours(today, 48), today); err != nil {
		t.Fatal(err)
	}
	var fs []SpotForecast
	for h := 0; h < 5*24; h++ { // days 3–7
		fs = append(fs, SpotForecast{Start: published.Add(time.Duration(h) * time.Hour), DKKPerMWh: 400})
	}
	if err := st.SaveForecast("DK2", fs, today); err != nil {
		t.Fatal(err)
	}

	plain, err := s.Summary()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, p := range plain.Series {
		if p.Forecast {
			n++
		}
	}
	if n != 24*4 {
		t.Fatalf("plain summary has %d forecast quarters, want the %d of the day after tomorrow", n, 24*4)
	}

	sum, err := s.SummaryWith(SummaryOptions{AllForecast: true})
	if err != nil {
		t.Fatal(err)
	}
	fc, last := 0, time.Time{}
	for _, p := range sum.Series {
		if !p.Forecast {
			continue
		}
		if p.Start.Before(published) {
			t.Fatalf("forecast at %v overlaps the published prices (until %v)", p.Start, published)
		}
		fc++
		last = p.End
	}
	if fc != 5*24*4 || !last.Equal(published.AddDate(0, 0, 5)) {
		t.Fatalf("%d forecast quarters to %v, want %d to %v", fc, last, 5*24*4, published.AddDate(0, 0, 5))
	}
	if len(sum.Days) != 7 {
		t.Fatalf("%d days, want 7 (today, tomorrow, 5 Carnot days)", len(sum.Days))
	}
	for _, d := range sum.Days[2:] {
		if !d.Forecast {
			t.Errorf("day %s not marked forecast", d.Label)
		}
	}
}
