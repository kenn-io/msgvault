// Command diag-lost-reply checks whether net/http alone loses loopback replies.
// It contains no msgvault code. Each round starts a server and sends a few
// requests over one keep-alive connection, as the daemon startup tests do.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime/pprof"
	"sync/atomic"
	"time"
)

func main() {
	duration := flag.Duration("duration", time.Minute, "how long to run")
	workers := flag.Int("workers", 8, "concurrent rounds")
	flag.Parse()
	deadline := time.Now().Add(*duration)
	var rounds, requests, lost atomic.Int64
	done := make(chan struct{})
	for range *workers {
		go func() {
			defer func() { done <- struct{}{} }()
			for time.Now().Before(deadline) {
				round(&requests, &lost)
				rounds.Add(1)
			}
		}()
	}
	for range *workers {
		<-done
	}
	fmt.Printf("NETHTTP rounds=%d requests=%d lost=%d\n", rounds.Load(), requests.Load(), lost.Load())
}

func round(requests, lost *atomic.Int64) {
	ctx := context.Background()
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Println("listen:", err)
		return
	}
	var served atomic.Int64
	srv := &http.Server{ReadTimeout: 15 * time.Second, WriteTimeout: 65 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok"}`)
		served.Add(1)
	})}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: 2 * time.Second, Transport: transport}
	for i := range 6 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+ln.Addr().String()+"/", nil)
		if err != nil {
			fmt.Println("request:", err)
			return
		}
		start := time.Now()
		resp, err := client.Do(req)
		requests.Add(1)
		if err != nil {
			fmt.Printf("NETHTTP LOST request=%d served=%d after=%s err=%v\n", i, served.Load(), time.Since(start), err)
			if lost.Add(1) <= 3 {
				_ = pprof.Lookup("goroutine").WriteTo(os.Stdout, 1)
			}
			return
		}
		// Close the body unread, as the startup test helpers do.
		_ = resp.Body.Close()
		if i > 2 {
			time.Sleep(20 * time.Millisecond)
		}
	}
}
