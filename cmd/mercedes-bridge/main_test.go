package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"solar-planner/internal/mercedes"
)

// The env fills an empty file; a rotated token in the file survives restarts;
// new tokens in the env replace it.
func TestTokensSurviveRestartsAndCanBeReplaced(t *testing.T) {
	s, err := openStore(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"MERCEDES_VIN": "wx1 test", "MERCEDES_ACCESS_TOKEN": "a1", "MERCEDES_REFRESH_TOKEN": "r1"}
	start := func() state {
		t.Helper()
		file, err := s.load()
		if err != nil {
			t.Fatal(err)
		}
		st, err := resolve(file, func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		if err := s.save(st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	st := start()
	if st.Refresh != "r1" || st.VIN != "WX1TEST" || st.Region != "EMEA" {
		t.Fatalf("first start = %+v", st)
	}
	st.Refresh = "r2" // Mercedes rotated it
	if err := s.save(st); err != nil {
		t.Fatal(err)
	}
	if st = start(); st.Refresh != "r2" {
		t.Fatalf("restart went back to the spent token: %+v", st)
	}
	env["MERCEDES_REFRESH_TOKEN"] = "r3"
	if st = start(); st.Refresh != "r3" {
		t.Fatalf("new env token ignored: %+v", st)
	}
	if _, err := resolve(state{}, func(string) string { return "" }); err == nil {
		t.Fatal("started without a sign-in")
	}
}

type fakeCar struct {
	st  mercedes.Status
	err error
}

func (f fakeCar) Status(context.Context, string) (mercedes.Status, error) { return f.st, f.err }

func TestPoll(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
	}))
	defer srv.Close()
	ctx := context.Background()
	if err := poll(ctx, fakeCar{st: mercedes.Status{SOC: 62, MaxSOC: 80}}, "V", srv.URL); err != nil {
		t.Fatal(err)
	}
	if body != `{"soc":62,"max_soc":80}` {
		t.Fatalf("body %s", body)
	}
	if err := poll(ctx, fakeCar{err: mercedes.ErrNoSOC}, "V", srv.URL); err != nil || body != `{}` {
		t.Fatalf("sleeping car: body %s err %v", body, err)
	}
}

// A running bridge without a sign-in picks up the one login saves, and after a
// rejected token waits for the next.
func TestSignInWhileRunning(t *testing.T) {
	s, err := openStore(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	b := &bridge{store: s, env: func(string) string { return "" },
		connect: func(*state, func()) source { return fakeCar{} }}
	if _, _, err := b.signedIn(); !errors.Is(err, errSignIn) {
		t.Fatalf("empty file: %v", err)
	}
	signIn := func(refresh string) {
		t.Helper()
		if err := s.save(state{VIN: "V", Region: "EMEA", Access: "a", Refresh: refresh}); err != nil {
			t.Fatal(err)
		}
	}
	signIn("r1")
	if _, vin, err := b.signedIn(); err != nil || vin != "V" {
		t.Fatalf("after login: vin %q err %v", vin, err)
	}
	b.rejected = "r1"
	if _, _, err := b.signedIn(); !errors.Is(err, mercedes.ErrTokenRejected) {
		t.Fatalf("rejected token: %v", err)
	}
	signIn("r2")
	if _, _, err := b.signedIn(); err != nil || b.st.Refresh != "r2" {
		t.Fatalf("after the next login: %+v err %v", b.st, err)
	}
}
