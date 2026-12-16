// Command modbus-proxy is a read-only Modbus TCP proxy in front of the
// inverter's serial server: it listens on port 502, forwards register reads
// upstream and refuses every write with a Modbus exception (internal/modbus,
// Proxy). Staging points the inverter connection at it instead of at the
// serial server itself, so a write cannot reach the inverter's registers over
// the staging connection even if CONTROL_ENABLED were on — defense in depth
// on top of App.ReadOnly. Production is not touched: it talks to the serial
// server directly.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"os"
	"os/signal"
	"syscall"

	"solar-planner/internal/app"
	"solar-planner/internal/modbus"
)

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	fs := flag.NewFlagSet("modbus-proxy", flag.ContinueOnError)
	listen := fs.String("listen", app.Env("MODBUS_PROXY_LISTEN", ":502"),
		"listen address (MODBUS_PROXY_LISTEN)")
	upstream := fs.String("upstream", app.Env("MODBUS_UPSTREAM", ""),
		"the serial server to forward reads to, host or host:port (MODBUS_UPSTREAM)")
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
	log.Printf("modbus-proxy: read-only proxy on %s, reads forwarded to %s, writes refused", ln.Addr(), *upstream)

	p := &modbus.Proxy{Upstream: *upstream}
	if err := p.Serve(ctx, ln); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("modbus-proxy: %v", err)
		return 1
	}
	log.Print("modbus-proxy: stopped")
	return 0
}
