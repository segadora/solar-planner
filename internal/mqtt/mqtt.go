// Package mqtt connects the planner to an MQTT broker the user already runs
// (e.g. Home Assistant's Mosquitto). It is the transport only: the app decides
// what to publish and what a command means (internal/app/mqtt.go).
//
// The topic layout:
//
//	<prefix>/total/pv_power/state              a value (retained)
//	<prefix>/inverter_1/battery_first_charge_rate/set   a command
//	<prefix>/status                            online | offline (last will)
//
// Home Assistant discovery configs go to <discovery prefix>/<component>/…
// (retained) and are sent again whenever Home Assistant announces itself on
// <discovery prefix>/status.
package mqtt

import (
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
)

// Defaults for the settings card.
const (
	DefaultPrefix          = "solar_planner"
	DefaultDiscoveryPrefix = "homeassistant"
)

// Config is one broker connection. An empty Broker is off.
type Config struct {
	Broker          string // host[:port], or a tcp:// mqtt:// ssl:// mqtts:// ws:// wss:// URL
	Username        string
	Password        string
	Prefix          string // topic prefix (DefaultPrefix when empty)
	DiscoveryPrefix string // Home Assistant discovery prefix; empty = no discovery
	ClientID        string
}

// Configured reports whether a broker is entered.
func (c Config) Configured() bool { return strings.TrimSpace(c.Broker) != "" }

// PrefixOrDefault is the topic prefix in use.
func (c Config) PrefixOrDefault() string {
	if p := strings.Trim(strings.TrimSpace(c.Prefix), "/"); p != "" {
		return p
	}
	return DefaultPrefix
}

// BrokerURL turns what a user types into the URL paho dials: a bare host gets
// tcp:// and port 1883, mqtt:// is tcp://, mqtts:// and tls:// are ssl://
// (port 8883 when none is given).
func BrokerURL(broker string) (string, error) {
	b := strings.TrimSpace(broker)
	if b == "" {
		return "", errors.New("no MQTT broker address")
	}
	if !strings.Contains(b, "://") {
		b = "tcp://" + b
	}
	u, err := url.Parse(b)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("the MQTT broker %q is not an address (host, host:port or tcp://host:port)", broker)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "tcp", "mqtt":
		scheme = "tcp"
	case "ssl", "tls", "mqtts":
		scheme = "ssl"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("the MQTT broker scheme %q is not supported (tcp, mqtt, mqtts, ssl, ws or wss)", u.Scheme)
	}
	host := u.Host
	if u.Port() == "" && (scheme == "tcp" || scheme == "ssl") {
		port := "1883"
		if scheme == "ssl" {
			port = "8883"
		}
		host = net.JoinHostPort(u.Hostname(), port)
	}
	out := scheme + "://" + host
	if scheme == "ws" || scheme == "wss" {
		out += u.EscapedPath()
	}
	return out, nil
}

var prefixRe = regexp.MustCompile(`^[A-Za-z0-9_\-]+(/[A-Za-z0-9_\-]+)*$`)

// ValidPrefix checks a topic prefix: letters, digits, _ and -, in levels
// separated by single slashes (no wildcards, no empty level).
func ValidPrefix(p string) bool { return prefixRe.MatchString(p) }

// Status is the connection state shown on the settings card.
type Status struct {
	State  string    `json:"state"` // off | connecting | connected | error
	Error  string    `json:"error,omitempty"`
	Since  time.Time `json:"since"`
	Broker string    `json:"broker,omitempty"`
}

// Handler is what the app hooks into the connection. Every callback runs on
// the client's own goroutines, never under its lock.
type Handler struct {
	// OnConnect runs after every (re)connect, once the client is subscribed:
	// the place to publish discovery and the full state again.
	OnConnect func()
	// OnCommand runs for a message on <prefix>/<rel>/set, one at a time in
	// arrival order; rel is e.g. "planner/auto_control".
	OnCommand func(rel, payload string)
	// OnHABirth runs when Home Assistant announces itself (online on
	// <discovery prefix>/status): it has forgotten non-retained state.
	OnHABirth func()
}

type command struct{ rel, payload string }

// Client is the broker connection. Its zero value is not usable; use New.
type Client struct {
	h    Handler
	cmds chan command

	mu     sync.Mutex
	cfg    Config
	cli    paho.Client
	gen    int // bumped on every Configure; stale callbacks check it
	stop   chan struct{}
	status Status
	last   map[string]string // payload last published per topic, cleared on connect
}

// New returns an unconfigured client.
func New(h Handler) *Client {
	c := &Client{h: h, cmds: make(chan command, 64), status: Status{State: "off"}, last: map[string]string{}}
	go c.commandLoop()
	return c
}

const (
	minRetry     = 2 * time.Second
	maxRetry     = 2 * time.Minute
	maxPayload   = 1024 // a command larger than this is not ours
	statusOnline = "online"
	statusOff    = "offline"
)

// Configure (re)connects with cfg, or disconnects when cfg has no broker. The
// same config again changes nothing.
func (c *Client) Configure(cfg Config) error {
	var brokerURL string
	if cfg.Configured() {
		u, err := BrokerURL(cfg.Broker)
		if err != nil {
			return err
		}
		brokerURL = u
	}
	c.mu.Lock()
	if cfg == c.cfg && (c.cli != nil) == cfg.Configured() {
		c.mu.Unlock()
		return nil
	}
	old, oldStop, oldPrefix := c.cli, c.stop, c.cfg.PrefixOrDefault()
	c.gen++
	c.cfg, c.cli, c.stop = cfg, nil, nil
	c.last = map[string]string{}
	if !cfg.Configured() {
		c.setStatusLocked("off", "")
		c.status.Broker = ""
	} else {
		c.status.Broker = brokerURL
		c.setStatusLocked("connecting", "")
		c.cli = paho.NewClient(c.options(cfg, brokerURL, c.gen))
		c.stop = make(chan struct{})
		go c.connectLoop(c.cli, c.stop, c.gen)
	}
	c.mu.Unlock()
	if oldStop != nil {
		close(oldStop)
	}
	if old != nil {
		goodbye(old, oldPrefix)
	}
	return nil
}

// goodbye publishes offline (a clean disconnect sends no last will) and
// disconnects.
func goodbye(cli paho.Client, prefix string) {
	if cli.IsConnectionOpen() {
		t := cli.Publish(prefix+"/status", 1, true, statusOff)
		t.WaitTimeout(time.Second)
	}
	cli.Disconnect(250)
}

// Close disconnects for good.
func (c *Client) Close() {
	_ = c.Configure(Config{})
}

func (c *Client) options(cfg Config, brokerURL string, gen int) *paho.ClientOptions {
	prefix := cfg.PrefixOrDefault()
	id := cfg.ClientID
	if id == "" {
		id = "solar-planner-" + strings.ReplaceAll(prefix, "/", "-")
	}
	o := paho.NewClientOptions().
		AddBroker(brokerURL).
		SetClientID(id).
		SetUsername(cfg.Username).
		SetPassword(cfg.Password).
		SetCleanSession(true).
		SetKeepAlive(30*time.Second).
		SetConnectTimeout(10*time.Second).
		SetAutoReconnect(true).
		SetMaxReconnectInterval(maxRetry).
		SetConnectRetry(false). // the first connection is retried by connectLoop, which sees the error
		SetOrderMatters(false).
		SetWill(prefix+"/status", statusOff, 1, true)
	if strings.HasPrefix(brokerURL, "ssl://") || strings.HasPrefix(brokerURL, "wss://") {
		o.SetTLSConfig(&tls.Config{MinVersion: tls.VersionTLS12})
	}
	o.SetOnConnectHandler(func(cli paho.Client) { c.onConnect(cli, gen) })
	o.SetConnectionLostHandler(func(_ paho.Client, err error) {
		c.setStatus(gen, "error", fmt.Sprintf("connection lost: %v (reconnecting)", err))
		log.Printf("mqtt: connection lost: %v", err)
	})
	o.SetReconnectingHandler(func(paho.Client, *paho.ClientOptions) {
		c.mu.Lock()
		defer c.mu.Unlock()
		// Keep the reason the connection was lost visible while it retries.
		if gen == c.gen && c.status.State != "error" {
			c.setStatusLocked("connecting", "")
		}
	})
	return o
}

// connectLoop makes the first connection, retrying with backoff; paho's own
// auto-reconnect takes over once it is up.
func (c *Client) connectLoop(cli paho.Client, stop chan struct{}, gen int) {
	wait := minRetry
	for {
		t := cli.Connect()
		t.Wait()
		err := t.Error()
		if err == nil {
			return
		}
		c.setStatus(gen, "error", fmt.Sprintf("%v (retrying in %s)", err, wait))
		log.Printf("mqtt: connect: %v (retry in %s)", err, wait)
		select {
		case <-stop:
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, maxRetry)
	}
}

func (c *Client) onConnect(cli paho.Client, gen int) {
	c.mu.Lock()
	if gen != c.gen {
		c.mu.Unlock()
		return
	}
	cfg := c.cfg
	c.last = map[string]string{} // a fresh session: publish everything again
	c.mu.Unlock()
	prefix := cfg.PrefixOrDefault()
	cli.Publish(prefix+"/status", 1, true, statusOnline)
	subs := map[string]byte{prefix + "/+/+/set": 1}
	if cfg.DiscoveryPrefix != "" {
		subs[cfg.DiscoveryPrefix+"/status"] = 1
	}
	t := cli.SubscribeMultiple(subs, func(_ paho.Client, m paho.Message) { c.onMessage(gen, m) })
	if t.WaitTimeout(10*time.Second) && t.Error() != nil {
		c.setStatus(gen, "error", fmt.Sprintf("subscribe: %v", t.Error()))
		log.Printf("mqtt: subscribe: %v", t.Error())
		return
	}
	c.setStatus(gen, "connected", "")
	log.Printf("mqtt: connected to %s as %s/…", c.Status().Broker, prefix)
	if c.h.OnConnect != nil {
		go c.h.OnConnect()
	}
}

func (c *Client) onMessage(gen int, m paho.Message) {
	c.mu.Lock()
	cfg, cur := c.cfg, c.gen
	c.mu.Unlock()
	if gen != cur || m.Retained() {
		// A retained /set is an old command someone left on the broker;
		// replaying it on every connect would undo later changes.
		return
	}
	payload := string(m.Payload())
	if cfg.DiscoveryPrefix != "" && m.Topic() == cfg.DiscoveryPrefix+"/status" {
		if strings.EqualFold(strings.TrimSpace(payload), statusOnline) && c.h.OnHABirth != nil {
			go c.h.OnHABirth()
		}
		return
	}
	rel, ok := CommandTopic(cfg.PrefixOrDefault(), m.Topic())
	// An empty payload is someone clearing a retained message, not a command.
	if !ok || strings.TrimSpace(payload) == "" || len(payload) > maxPayload {
		return
	}
	select {
	case c.cmds <- command{rel, payload}:
	default:
		log.Printf("mqtt: command queue full, dropped %s", m.Topic())
	}
}

// CommandTopic is the relative name of a command topic: "planner/auto_control"
// for <prefix>/planner/auto_control/set.
func CommandTopic(prefix, topic string) (string, bool) {
	rest, ok := strings.CutPrefix(topic, prefix+"/")
	if !ok {
		return "", false
	}
	rel, ok := strings.CutSuffix(rest, "/set")
	if !ok || rel == "" || strings.Count(rel, "/") != 1 {
		return "", false
	}
	return rel, true
}

func (c *Client) commandLoop() {
	for cmd := range c.cmds {
		if c.h.OnCommand != nil {
			c.h.OnCommand(cmd.rel, cmd.payload)
		}
	}
}

func (c *Client) setStatus(gen int, state, errText string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if gen == c.gen {
		c.setStatusLocked(state, errText)
	}
}

func (c *Client) setStatusLocked(state, errText string) {
	if state != c.status.State {
		c.status.Since = time.Now()
	}
	c.status.State, c.status.Error = state, errText
}

// Status is the connection state.
func (c *Client) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status
}

// Config is the configuration in use.
func (c *Client) Config() Config {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cfg
}

// Connected reports whether messages can be published now.
func (c *Client) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cli != nil && c.status.State == "connected" && c.cli.IsConnectionOpen()
}

// State publishes a value under the prefix: <prefix>/<rel>/state, retained.
// A payload equal to the last one sent on this connection is skipped.
func (c *Client) State(rel, payload string) {
	c.publish(rel+"/state", payload, true, true, true, 0)
}

// Publish sends payload to <prefix>/<rel> (e.g. an event), not deduplicated.
func (c *Client) Publish(rel, payload string, retain bool) {
	c.publish(rel, payload, true, false, retain, 0)
}

// Discovery sends a retained Home Assistant discovery config to the absolute
// topic, once per connection unless it changes.
func (c *Client) Discovery(topic string, payload []byte) {
	c.publish(topic, string(payload), false, true, true, 1)
}

// ForgetDiscovery makes the next Discovery calls send their configs again
// (Home Assistant restarted).
func (c *Client) ForgetDiscovery() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p := c.cfg.DiscoveryPrefix; p != "" {
		for t := range c.last {
			if strings.HasPrefix(t, p+"/") {
				delete(c.last, t)
			}
		}
	}
}

func (c *Client) publish(topic, payload string, prefixed, dedupe, retain bool, qos byte) {
	c.mu.Lock()
	cli := c.cli
	if cli == nil || c.status.State != "connected" {
		c.mu.Unlock()
		return
	}
	if prefixed {
		topic = c.cfg.PrefixOrDefault() + "/" + topic
	}
	if dedupe {
		if prev, ok := c.last[topic]; ok && prev == payload {
			c.mu.Unlock()
			return
		}
		c.last[topic] = payload
	}
	c.mu.Unlock()
	// Not waited for: a slow broker must not hold up the caller. A message
	// lost on a dropped connection is sent again after the reconnect, which
	// clears the dedupe cache.
	cli.Publish(topic, qos, retain, payload)
}
