// teams-status: a single binary that is both the MQTT broker teams-for-linux
// publishes to and the web server that shows the status.
//
//   MQTT :1883       teams-for-linux connects here (status in, commands blocked)
//   GET /            the status page
//   GET /api/state   current state as JSON
//   GET /events      Server-Sent Events stream of the full state on every change
package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/listeners"
	"github.com/mochi-mqtt/server/v2/packets"
)

//go:embed index.html
var indexHTML []byte

// Home-screen icons: square, full-bleed PNGs with the important part in the
// middle 80%, since Android launchers crop them into circles or squircles.
//
//go:embed icon-192.png
var icon192 []byte

//go:embed icon-512.png
var icon512 []byte

//go:embed sw.js
var serviceWorker []byte

const manifest = `{
  "id": "/",
  "name": "Teams status",
  "short_name": "Teams status",
  "description": "Whether I'm on a Teams call right now",
  "start_url": "/",
  "scope": "/",
  "display": "standalone",
  "background_color": "#2c3440",
  "theme_color": "#2c3440",
  "icons": [
    { "src": "/icon-192.png", "sizes": "192x192", "type": "image/png", "purpose": "any" },
    { "src": "/icon-512.png", "sizes": "512x512", "type": "image/png", "purpose": "any" },
    { "src": "/icon-192.png", "sizes": "192x192", "type": "image/png", "purpose": "maskable" },
    { "src": "/icon-512.png", "sizes": "512x512", "type": "image/png", "purpose": "maskable" }
  ]
}`

// ---------------------------------------------------------------- state hub

type entry struct {
	Value   json.RawMessage `json:"value"`
	Updated time.Time       `json:"updated"`
}

// hub holds the last value seen on every topic and fans updates out to browsers.
type hub struct {
	mu    sync.Mutex
	state map[string]entry
	subs  map[chan []byte]struct{}
}

func newHub() *hub {
	return &hub{state: map[string]entry{}, subs: map[chan []byte]struct{}{}}
}

func (h *hub) snapshotLocked() []byte {
	b, err := json.Marshal(h.state) // compact, single line: safe for SSE
	if err != nil {
		return []byte("{}")
	}
	return b
}

func (h *hub) snapshot() []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.snapshotLocked()
}

func (h *hub) set(key string, payload []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if len(payload) == 0 { // an empty retained message clears a topic
		delete(h.state, key)
	} else {
		var val json.RawMessage
		if json.Valid(payload) {
			val = append(json.RawMessage(nil), payload...) // JSON objects, true/false, numbers
		} else {
			val, _ = json.Marshal(string(payload)) // plain text like "busy"
		}
		h.state[key] = entry{Value: val, Updated: time.Now().UTC()}
	}

	snap := h.snapshotLocked()
	for ch := range h.subs {
		// Each browser only needs the latest snapshot: replace anything queued.
		select {
		case ch <- snap:
		default:
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- snap:
			default:
			}
		}
	}
}

func (h *hub) subscribe() (chan []byte, []byte) {
	ch := make(chan []byte, 1)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.subs[ch] = struct{}{}
	return ch, h.snapshotLocked()
}

func (h *hub) unsubscribe(ch chan []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.subs, ch)
}

// ---------------------------------------------------------- broker policy

// policy is a mochi-mqtt hook that turns the broker into a one-way status sink:
// clients may publish status under the prefix, but nothing can ever be
// published to the command topics, so no one on the network can mute you,
// turn on your camera, etc. Optionally only one IP may connect at all.
type policy struct {
	mqtt.HookBase
	prefix  string // e.g. "teams/"
	allowIP net.IP // nil = any address on the network may connect
}

func (p *policy) ID() string { return "teams-status-policy" }

func (p *policy) Provides(b byte) bool {
	return bytes.Contains([]byte{mqtt.OnConnectAuthenticate, mqtt.OnACLCheck}, []byte{b})
}

func (p *policy) OnConnectAuthenticate(cl *mqtt.Client, pk packets.Packet) bool {
	if p.allowIP == nil {
		return true
	}
	host, _, err := net.SplitHostPort(cl.Net.Remote)
	if err != nil {
		host = cl.Net.Remote
	}
	ok := net.ParseIP(host).Equal(p.allowIP)
	if !ok {
		log.Printf("rejected MQTT connection from %s", cl.Net.Remote)
	}
	return ok
}

func (p *policy) OnACLCheck(cl *mqtt.Client, topic string, write bool) bool {
	if !write {
		return true // reading is harmless: it's the same info the web page shows
	}
	if !strings.HasPrefix(topic, p.prefix) {
		return false
	}
	rest := strings.TrimPrefix(topic, p.prefix)
	return rest != "command" && !strings.HasPrefix(rest, "command/")
}

// ------------------------------------------------------------------- main

func main() {
	mqttAddr := flag.String("mqtt", ":1883", "MQTT listen address for teams-for-linux")
	listen := flag.String("listen", ":8080", "HTTP listen address for the status page")
	prefix := flag.String("prefix", "teams", "topicPrefix from your teams-for-linux config")
	allowFrom := flag.String("allow-from", "", "only accept MQTT connections from this IP (optional, e.g. your laptop)")
	flag.Parse()

	p := strings.TrimSuffix(*prefix, "/")
	h := newHub()

	pol := &policy{prefix: p + "/"}
	if *allowFrom != "" {
		pol.allowIP = net.ParseIP(*allowFrom)
		if pol.allowIP == nil {
			log.Fatalf("-allow-from: %q is not a valid IP address", *allowFrom)
		}
	}

	broker := mqtt.New(&mqtt.Options{
		InlineClient: true, // lets this process subscribe directly, without a network client
		Logger:       slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})),
	})
	if err := broker.AddHook(pol, nil); err != nil {
		log.Fatal(err)
	}
	if err := broker.AddListener(listeners.NewTCP(listeners.Config{ID: "tcp", Address: *mqttAddr})); err != nil {
		log.Fatal(err)
	}

	err := broker.Subscribe(p+"/#", 1, func(cl *mqtt.Client, sub packets.Subscription, pk packets.Packet) {
		key := strings.TrimPrefix(pk.TopicName, p+"/")
		if key == "command" || strings.HasPrefix(key, "command/") {
			return
		}
		h.set(key, pk.Payload)
	})
	if err != nil {
		log.Fatal(err)
	}

	go func() {
		if err := broker.Serve(); err != nil {
			log.Fatal(err)
		}
	}()
	log.Printf("MQTT broker on %s (topics %s/#)", *mqttAddr, p)

	mux := http.NewServeMux()

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	})

	png := func(b []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Cache-Control", "public, max-age=86400")
			w.Write(b)
		}
	}
	mux.HandleFunc("GET /icon-192.png", png(icon192))
	mux.HandleFunc("GET /icon-512.png", png(icon512))
	mux.HandleFunc("GET /favicon.ico", png(icon192)) // browsers ask for this on their own

	mux.HandleFunc("GET /sw.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache") // so updates to the worker are picked up
		w.Write(serviceWorker)
	})

	mux.HandleFunc("GET /manifest.webmanifest", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/manifest+json")
		w.Write([]byte(manifest))
	})

	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(h.snapshot())
	})

	mux.HandleFunc("GET /events", func(w http.ResponseWriter, r *http.Request) {
		fl, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")

		ch, snap := h.subscribe()
		defer h.unsubscribe(ch)

		fmt.Fprintf(w, "data: %s\n\n", snap)
		fl.Flush()

		ping := time.NewTicker(25 * time.Second) // keeps proxies from closing the stream
		defer ping.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case s := <-ch:
				fmt.Fprintf(w, "data: %s\n\n", s)
				fl.Flush()
			case <-ping.C:
				fmt.Fprint(w, ": ping\n\n")
				fl.Flush()
			}
		}
	})

	log.Printf("Status page on http://%s", *listen)
	log.Fatal(http.ListenAndServe(*listen, mux))
}
