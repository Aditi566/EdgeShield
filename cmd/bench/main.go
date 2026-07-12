// GoEdge Load Tester — built-in benchmarking tool.
//
// Runs concurrent HTTP requests against GoEdge and reports:
//   - Total requests, successful, failed
//   - Requests per second (throughput)
//   - Latency: min, mean, p50, p95, p99, max
//   - Cache hit ratio
//   - Rate-limited count
//
// Usage:
//   go run ./cmd/bench/main.go -url http://localhost:8080/api/bench -n 1000 -c 50
package main

import (
	"flag"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"
)

type result struct {
	latency    time.Duration
	statusCode int
	cacheHit   bool
}

func main() {
	url     := flag.String("url", "http://localhost:8080/api/bench", "Target URL")
	total   := flag.Int("n", 1000, "Total number of requests")
	concur  := flag.Int("c", 50, "Concurrent workers")
	flag.Parse()

	fmt.Printf("GoEdge Load Test\n")
	fmt.Printf("  URL:         %s\n", *url)
	fmt.Printf("  Requests:    %d\n", *total)
	fmt.Printf("  Concurrency: %d\n\n", *concur)

	results := make([]result, 0, *total)
	var mu sync.Mutex
	var wg sync.WaitGroup

	client := &http.Client{Timeout: 10 * time.Second}
	jobs := make(chan struct{}, *total)
	for i := 0; i < *total; i++ {
		jobs <- struct{}{}
	}
	close(jobs)

	start := time.Now()

	for i := 0; i < *concur; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range jobs {
				t0 := time.Now()
				resp, err := client.Get(*url)
				latency := time.Since(t0)
				r := result{latency: latency}
				if err != nil {
					r.statusCode = 0
				} else {
					r.statusCode = resp.StatusCode
					r.cacheHit = resp.Header.Get("X-Cache") == "HIT"
					resp.Body.Close()
				}
				mu.Lock()
				results = append(results, r)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)

	// ── Compute stats ─────────────────────────────────────────────────
	var (
		success, failed, cached, rateLimited int
		latencies []float64
	)
	for _, r := range results {
		switch {
		case r.statusCode == 200:
			success++
			latencies = append(latencies, float64(r.latency.Milliseconds()))
			if r.cacheHit { cached++ }
		case r.statusCode == 429:
			rateLimited++
			failed++
		default:
			failed++
		}
	}

	sort.Float64s(latencies)
	p := func(pct float64) float64 {
		if len(latencies) == 0 { return 0 }
		idx := int(float64(len(latencies)) * pct / 100)
		if idx >= len(latencies) { idx = len(latencies) - 1 }
		return latencies[idx]
	}
	mean := func() float64 {
		if len(latencies) == 0 { return 0 }
		var sum float64
		for _, v := range latencies { sum += v }
		return sum / float64(len(latencies))
	}()

	rps := float64(*total) / elapsed.Seconds()
	hitRatio := 0.0
	if success > 0 { hitRatio = float64(cached) / float64(success) * 100 }

	// ── Print report ──────────────────────────────────────────────────
	fmt.Printf("Results\n")
	fmt.Printf("  Duration:          %.2fs\n", elapsed.Seconds())
	fmt.Printf("  Requests/sec:      %.1f\n", rps)
	fmt.Println()
	fmt.Printf("  Total requests:    %d\n", *total)
	fmt.Printf("  Successful (200):  %d\n", success)
	fmt.Printf("  Rate-limited(429): %d\n", rateLimited)
	fmt.Printf("  Failed/other:      %d\n", failed-rateLimited)
	fmt.Println()
	fmt.Printf("  Cache hits:        %d (%.1f%% hit ratio)\n", cached, hitRatio)
	fmt.Println()
	fmt.Printf("Latency (successful requests only, ms)\n")
	fmt.Printf("  Min:   %.1f\n", p(0))
	fmt.Printf("  Mean:  %.1f\n", mean)
	fmt.Printf("  P50:   %.1f\n", p(50))
	fmt.Printf("  P95:   %.1f\n", p(95))
	fmt.Printf("  P99:   %.1f\n", p(99))
	fmt.Printf("  Max:   %.1f\n", p(100))
}
