// Command modbus-proxy is a Modbus TCP proxy in front of the inverter's
// serial server (internal/modbus, Proxy). It listens on port 502 and
// forwards register reads upstream. It has two uses:
//
//   - Read-only (the default): every write is refused with a Modbus
//     exception. Staging points the inverter connection at it instead of at
//     the serial server itself, so a write cannot reach the inverter's
//     registers over the staging connection even if CONTROL_ENABLED were on
//     — defense in depth on top of App.ReadOnly.
//   - Shared (MODBUS_PROXY_WRITES=true): writes are forwarded too, and the
//     upstream sees one connection however many of the app's processes
//     connect. For an adapter that answers one TCP client only, such as a
//     Growatt Shine stick with Modbus TCP firmware.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"solar-planner/internal/app"
	"solar-planner/internal/modbus"
)

func main() { os.Exit(run(os.Args[1:])) }

// writesAllowed reads MODBUS_PROXY_WRITES. Anything but a true value keeps
// the proxy read-only: a typo must not open a staging copy's proxy to writes.
func writesAllowed(v string) bool {
	on, err := strconv.ParseBool(v)
	return err == nil && on
}

func run(args []string) int {
	fs := flag.NewFlagSet("modbus-proxy", flag.ContinueOnError)
	listen := fs.String("listen", app.Env("MODBUS_PROXY_LISTEN", ":502"),
		"listen address (MODBUS_PROXY_LISTEN)")
	upstream := fs.String("upstream", app.Env("MODBUS_UPSTREAM", ""),
		"the serial server to forward to, host or host:port (MODBUS_UPSTREAM)")
	allowWrites := fs.Bool("allow-writes", writesAllowed(app.Env("MODBUS_PROXY_WRITES", "false")),
		"forward writes too instead of refusing them (MODBUS_PROXY_WRITES)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	log.SetFlags(log.LstdFlags)
	if *upstream == "" {
		log.Print("modbus-proxy: no -upstream/MODBUS_UPSTREAM set")
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Printf("modbus-proxy: listen %s: %v", *listen, err)
		return 1
	}
	if *allowWrites {
		log.Printf("modbus-proxy: proxy on %s, reads and writes forwarded to %s", ln.Addr(), *upstream)
	} else {
		log.Printf("modbus-proxy: read-only proxy on %s, reads forwarded to %s, writes refused", ln.Addr(), *upstream)
	}

	p := &modbus.Proxy{Upstream: *upstream, AllowWrites: *allowWrites}
	if err := p.Serve(ctx, ln); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("modbus-proxy: %v", err)
		return 1
	}
	log.Print("modbus-proxy: stopped")
	return 0
}
