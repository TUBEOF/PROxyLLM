// Command streamsim runs the streaming upstream simulator for local testing.
// It is a test utility, never part of the product binary or release.
package main

import (
	"flag"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/tubeof/proxyllm/internal/testutil/streamsim"
)

func main() {
	cfg := streamsim.DefaultConfig()
	addr := flag.String("addr", "127.0.0.1:18080", "listen address")
	flag.DurationVar(&cfg.TTFT, "ttft", cfg.TTFT, "long-TTFT delay before the first content token")
	flag.DurationVar(&cfg.InterToken, "inter-token", cfg.InterToken, "gap between streamed token deltas")
	flag.DurationVar(&cfg.KeepaliveInterval, "keepalive-interval", cfg.KeepaliveInterval, "keepalive cadence during a long TTFT")
	flag.DurationVar(&cfg.FragmentDelay, "fragment-delay", cfg.FragmentDelay, "delay between partial frame writes")
	flag.DurationVar(&cfg.RetryAfter, "retry-after", cfg.RetryAfter, "Retry-After delay for the 429/529 scenarios")
	flag.IntVar(&cfg.LongTokens, "long-tokens", cfg.LongTokens, "token count for long_output")
	flag.Parse()

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("streamsim: listen %s: %v", *addr, err)
	}
	srv := &http.Server{
		Handler:           streamsim.New(cfg),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("streamsim listening on http://%s", ln.Addr())
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Fatalf("streamsim: serve: %v", err)
	}
}
