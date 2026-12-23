package evopt

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOptimizeRejectsWhatIsNoSchedule(t *testing.T) {
	good := `{"status":"Optimal","grid_export":[0,0],"batteries":[{"charging_power":[1,0],"discharging_power":[0,0],"state_of_charge":[5,5]}]}`
	for _, c := range []struct {
		name string
		code int
		body string
		ok   bool
	}{
		{"schedule", 200, good, true},
		{"infeasible", 200, `{"status":"Infeasible","batteries":[]}`, false},
		{"no solution", 200, `{"status":"Not Solved","batteries":[]}`, false},
		{"battery missing", 200, `{"status":"Optimal","grid_export":[0,0],"batteries":[]}`, false},
		{"step missing", 200, `{"status":"Optimal","grid_export":[0,0],"batteries":[{"charging_power":[1],"discharging_power":[0,0],"state_of_charge":[5,5]}]}`, false},
		{"not JSON", 200, `<html>`, false},
		{"refused", 400, `{"message":"bad"}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/optimize/charge-schedule" {
					t.Errorf("path %s", r.URL.Path)
				}
				w.WriteHeader(c.code)
				_, _ = w.Write([]byte(c.body))
			}))
			defer s.Close()
			_, err := New(s.URL+"/").Optimize(t.Context(), Request{Batteries: make([]Battery, 1), TimeSeries: TimeSeries{Seconds: []int{1800, 1800}}})
			if c.ok && err != nil || !c.ok && !errors.Is(err, ErrUnavailable) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}
