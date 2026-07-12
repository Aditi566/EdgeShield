// Mock origin server — simulates a real backend API.
//
// This is a tiny HTTP server that GoEdge proxies to. It returns a JSON
// response with some metadata so you can see WHICH origin served the request
// (useful for verifying round-robin load balancing works).
//
// Each origin has a configurable delay to simulate real-world latency differences.
// Run three instances on ports 9001, 9002, 9003 to test load balancing.
//
// Usage:
//   go run ./origins/origin/main.go -port 9001 -name "origin-1" -delay 10ms
//   go run ./origins/origin/main.go -port 9002 -name "origin-2" -delay 50ms
//   go run ./origins/origin/main.go -port 9003 -name "origin-3" -delay 200ms
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"time"
)

// Response is the JSON body returned by the mock origin.
type Response struct {
	Origin    string    `json:"origin"`    // which server responded
	Path      string    `json:"path"`      // the requested path
	Timestamp time.Time `json:"timestamp"` // when the response was generated
	Message   string    `json:"message"`
}

func main() {
	// Command-line flags let us run multiple instances with different configs
	port  := flag.Int("port", 9001, "Port to listen on")
	name  := flag.String("name", "origin-1", "Name of this origin (shown in response)")
	delay := flag.Duration("delay", 10*time.Millisecond, "Artificial response delay")
	flag.Parse()

	mux := http.NewServeMux()

	// /health — health check endpoint (GoEdge pings this)
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprintln(w, "OK")
	})

	// / — catch-all handler: simulate work with a delay, return JSON
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// Simulate processing time (database query, computation, etc.)
		time.Sleep(*delay)

		// Return JSON response with Cache-Control so GoEdge caches it
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=30") // cache for 30 seconds

		resp := Response{
			Origin:    *name,
			Path:      r.URL.Path,
			Timestamp: time.Now(),
			Message:   fmt.Sprintf("Hello from %s! (delay: %v)", *name, *delay),
		}

		if err := json.NewEncoder(w).Encode(resp); err != nil {
			log.Printf("encode error: %v", err)
		}
	})

	addr := fmt.Sprintf(":%d", *port)
	log.Printf("[%s] listening on %s (delay: %v)", *name, addr, *delay)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatalf("server error: %v", err)
	}
}
