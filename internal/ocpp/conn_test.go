package ocpp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// A call whose write fails because the socket is gone reports the charger as
// disconnected, like one that finds the connection closed: the reader may
// not have seen the loss yet. Reported as any other error, it made
// repeatLimit forget the limit of a charger that merely reconnected, which
// then wasn't set again (TestReconnectDuringACharge failed in CI on "write:
// broken pipe").
func TestCallOnABrokenSocketIsDisconnected(t *testing.T) {
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = ws.Close() }()
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	c := newConn(ws, time.Second)
	_ = ws.Close() // the socket is gone; c.done is still open
	err = c.call(context.Background(), "SetChargingProfile", map[string]any{}, nil)
	if !errors.Is(err, errClosed) {
		t.Fatalf("err = %v, want errClosed", err)
	}
}
