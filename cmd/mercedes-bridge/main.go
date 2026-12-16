// Command mercedes-bridge reads one Mercedes car's state of charge and pushes
// it to solar-planner.
//
//	mercedes-bridge login [-email you@example.com]
//	mercedes-bridge run
//
// Mercedes rotates the refresh token, so the tokens live in a SQLite file
// (STATE_DB), put there by login. run waits for a sign-in when there is none,
// or when Mercedes rejects the token, and picks up a new one by itself, so
// login can be run next to it (kubectl exec). MERCEDES_VIN,
// MERCEDES_ACCESS_TOKEN and MERCEDES_REFRESH_TOKEN can fill the file instead;
// the file then wins until the refresh token in the env changes.
//
// run also needs SOLAR_PLANNER_URL and CAR_ID (the car's number under
// Settings → Car). Optional: MERCEDES_REGION (EMEA),
// POLL_INTERVAL (5m), STATE_DB (/data/mercedes.db).
//
// Only one bridge may run per Mercedes account: two rotate each other's
// refresh token.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	_ "modernc.org/sqlite"

	"solar-planner/internal/mercedes"
)

// state is the one row of the SQLite file.
type state struct {
	VIN, Region, Access, Refresh string
	// EnvSeen is the hash of the env refresh token last taken or seen.
	EnvSeen string
}

type store struct{ db *sql.DB }

func openStore(path string) (*store, error) {
	// The file holds account credentials: owner only.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	// login may write while run holds the file.
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS state (id INTEGER PRIMARY KEY CHECK (id = 1),
		vin TEXT NOT NULL, region TEXT NOT NULL, access TEXT NOT NULL, refresh TEXT NOT NULL, env_seen TEXT NOT NULL)`)
	return &store{db}, err
}

// load returns the zero state for an empty file.
func (s *store) load() (st state, err error) {
	err = s.db.QueryRow(`SELECT vin, region, access, refresh, env_seen FROM state WHERE id = 1`).
		Scan(&st.VIN, &st.Region, &st.Access, &st.Refresh, &st.EnvSeen)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return st, err
}

func (s *store) save(st state) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO state (id, vin, region, access, refresh, env_seen) VALUES (1, ?, ?, ?, ?, ?)`,
		st.VIN, st.Region, st.Access, st.Refresh, st.EnvSeen)
	return err
}

func hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func cleanVIN(v string) string { return strings.ToUpper(strings.ReplaceAll(v, " ", "")) }

// resolve is the state run starts from: the file's, or the env's tokens when
// the file is empty or the env holds a refresh token it has not seen.
func resolve(file state, env func(string) string) (state, error) {
	st := file
	if v := cleanVIN(env("MERCEDES_VIN")); v != "" {
		st.VIN = v
	}
	if v := env("MERCEDES_REGION"); v != "" {
		st.Region = v
	}
	if st.Region == "" {
		st.Region = "EMEA"
	}
	refresh, access := env("MERCEDES_REFRESH_TOKEN"), env("MERCEDES_ACCESS_TOKEN")
	if refresh != "" && hash(refresh) != file.EnvSeen {
		st.Refresh, st.Access, st.EnvSeen = refresh, access, hash(refresh)
		log.Print("using the tokens from the environment")
	}
	if st.VIN == "" || st.Refresh == "" || (file.Refresh == "" && st.Access == "") {
		return st, errSignIn
	}
	return st, nil
}

func login(ctx context.Context, s *store, args []string) error {
	fl := flag.NewFlagSet("login", flag.ExitOnError)
	vin := fl.String("vin", os.Getenv("MERCEDES_VIN"), "the car's VIN")
	region := fl.String("region", os.Getenv("MERCEDES_REGION"), "EMEA (default), APAC or NORAM")
	access := fl.String("access-token", os.Getenv("MERCEDES_ACCESS_TOKEN"), "access token")
	refresh := fl.String("refresh-token", os.Getenv("MERCEDES_REFRESH_TOKEN"), "refresh token")
	email := fl.String("email", "", "sign in with the account's email and password instead of tokens")
	_ = fl.Parse(args)
	if *region == "" {
		*region = "EMEA"
	}
	if cleanVIN(*vin) == "" {
		return errors.New("-vin (or MERCEDES_VIN) is needed")
	}
	if *email != "" {
		in := bufio.NewReader(os.Stdin)
		ask := func(prompt string) string {
			fmt.Print(prompt)
			line, _ := in.ReadString('\n')
			return strings.TrimRight(line, "\r\n")
		}
		password := os.Getenv("MERCEDES_PASSWORD")
		if password == "" {
			password = ask("Password (shown as typed): ")
		}
		tok, paused, err := mercedes.Login(ctx, *region, *email, password, "")
		if err == nil && paused != nil {
			tok, err = paused.Finish(ctx, strings.TrimSpace(ask("Code Mercedes sent you: ")))
		}
		if err != nil {
			return err
		}
		*access, *refresh = tok.Access, tok.Refresh
	}
	if *access == "" || *refresh == "" {
		return errors.New("an access and a refresh token are needed (or -email)")
	}
	st := state{VIN: cleanVIN(*vin), Region: *region, Access: *access, Refresh: *refresh}
	// Tokens still in the env must not replace this sign-in at the next run.
	if v := os.Getenv("MERCEDES_REFRESH_TOKEN"); v != "" {
		st.EnvSeen = hash(v)
	}
	if err := s.save(st); err != nil {
		return err
	}
	fmt.Println("signed in; tokens saved")
	return nil
}

// reading is the body of PUT /api/cars/{id}/state.
type reading struct {
	SOC    *float64   `json:"soc,omitempty"`
	SOCAt  *time.Time `json:"soc_at,omitempty"`
	MaxSOC float64    `json:"max_soc,omitempty"`
}

func push(ctx context.Context, url string, r reading) error {
	body, err := json.Marshal(r)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 200))
		return fmt.Errorf("solar-planner: HTTP %d: %s", res.StatusCode, bytes.TrimSpace(msg))
	}
	return nil
}

type source interface {
	Status(ctx context.Context, vin string) (mercedes.Status, error)
}

// poll reads the car once and pushes what it said. A sleeping car (no SOC)
// is still pushed, so solar-planner sees the bridge is alive.
func poll(ctx context.Context, src source, vin, url string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	st, err := src.Status(ctx, vin)
	var r reading
	switch {
	case errors.Is(err, mercedes.ErrNoSOC):
		log.Print(err)
	case err != nil:
		return err
	default:
		r.SOC, r.MaxSOC = &st.SOC, st.MaxSOC
		if !st.SOCAt.IsZero() {
			r.SOCAt = &st.SOCAt
		}
	}
	return push(ctx, url, r)
}

func run(ctx context.Context, s *store) error {
	base, id := os.Getenv("SOLAR_PLANNER_URL"), os.Getenv("CAR_ID")
	if base == "" || id == "" {
		return errors.New("SOLAR_PLANNER_URL and CAR_ID are needed")
	}
	interval := 5 * time.Minute
	if v := os.Getenv("POLL_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Minute {
			return errors.New("POLL_INTERVAL must be a duration of at least 1m")
		}
		interval = d
	}
	url := strings.TrimRight(base, "/") + "/api/cars/" + id + "/state"
	log.Printf("pushing car %s to %s every %s", id, base, interval)
	b := &bridge{store: s, env: os.Getenv, connect: connect}
	retry, waiting := 30*time.Second, ""
	working := false // the last poll got through
	for {
		wait := interval
		src, vin, err := b.signedIn()
		if err == nil {
			err = poll(ctx, src, vin, url)
		}
		if err != nil {
			working = false
		}
		switch {
		case errors.Is(err, errSignIn) || errors.Is(err, mercedes.ErrTokenRejected):
			if errors.Is(err, mercedes.ErrTokenRejected) {
				b.rejected = b.st.Refresh
			}
			if err.Error() != waiting { // once, not at every look
				waiting = err.Error()
				log.Printf("%v\nwaiting for a sign-in: run `mercedes-bridge login`", err)
			}
			wait = signInCheck
		case err != nil && ctx.Err() == nil:
			log.Print(err)
			wait, retry = retry, min(retry*2, 15*time.Minute)
		case err == nil:
			if !working { // at the start and after trouble, not at every poll
				log.Print("signed in: the car's state reached solar-planner")
				working = true
			}
			retry, waiting = 30*time.Second, ""
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

// signInCheck is how often a bridge without a working sign-in looks for one.
const signInCheck = 15 * time.Second

var errSignIn = errors.New("not signed in")

// bridge is the signed-in client, replaced when the file gets a new sign-in.
type bridge struct {
	store    *store
	env      func(string) string
	connect  func(st *state, save func()) source
	st       state
	src      source
	rejected string // the refresh token Mercedes refused
}

// signedIn returns the client for the file's current sign-in and its VIN.
func (b *bridge) signedIn() (source, string, error) {
	file, err := b.store.load()
	if err != nil {
		return nil, "", err
	}
	st, err := resolve(file, b.env)
	if err != nil {
		return nil, "", err
	}
	if st.Refresh == b.rejected {
		return nil, "", mercedes.ErrTokenRejected
	}
	if b.src == nil || st.Refresh != b.st.Refresh || st.VIN != b.st.VIN || st.Region != b.st.Region {
		if err := b.store.save(st); err != nil {
			return nil, "", err
		}
		b.st = st
		b.src = b.connect(&b.st, func() {
			if err := b.store.save(b.st); err != nil {
				log.Printf("saving the new tokens: %v", err)
			}
		})
	}
	return b.src, b.st.VIN, nil
}

// connect makes the Mercedes client; it keeps st's tokens current and saves
// them.
func connect(st *state, save func()) source {
	cl := mercedes.New(st.Region, st.Refresh)
	cl.SetAccessToken(st.Access)
	cl.OnTokens = func(access, refresh string) {
		st.Access, st.Refresh = access, refresh
		save()
	}
	return cl
}

func main() {
	if len(os.Args) < 2 || (os.Args[1] != "login" && os.Args[1] != "run") {
		fmt.Fprintln(os.Stderr, "usage: mercedes-bridge login|run")
		os.Exit(2)
	}
	path := os.Getenv("STATE_DB")
	if path == "" {
		path = "/data/mercedes.db"
	}
	s, err := openStore(path)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if os.Args[1] == "login" {
		err = login(ctx, s, os.Args[2:])
	} else {
		err = run(ctx, s)
	}
	if err != nil {
		log.Fatal(err)
	}
}
