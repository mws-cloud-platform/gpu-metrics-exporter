package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.mws.cloud/gpu-metrics-exporter/pkg/exporterupdate"
	"go.mws.cloud/gpu-metrics-exporter/pkg/gpumetrics"
	"go.mws.cloud/gpu-metrics-exporter/pkg/vsock/client"
	"go.uber.org/zap"
)

func main() {
	mode := flag.String("mode", "metrics", "metrics or update")
	port := flag.Int("port", 9999, "host vsock port")
	requests := flag.Int("requests", 80, "total request attempts")
	workers := flag.Int("workers", 8, "concurrent workers")
	instanceID := flag.String("id", "rate-limit-e2e", "metrics instance ID")
	flag.Parse()
	if *requests <= 0 || *workers <= 0 || *port <= 0 {
		fmt.Fprintln(os.Stderr, "requests, workers and port must be positive")
		os.Exit(2)
	}

	switch *mode {
	case "metrics":
		runMetrics(*port, *requests, *workers, *instanceID)
	case "update":
		runUpdate(*port, *requests, *workers)
	default:
		fmt.Fprintf(os.Stderr, "unknown mode %q\n", *mode)
		os.Exit(2)
	}
}

func runMetrics(port, requests, workers int, instanceID string) {
	metrics := gpumetrics.NewGpuMetrics()
	metrics.Source.InstanceID = instanceID
	payload, err := metrics.ToBytes()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	var next atomic.Int64
	var attempts, sent, failures atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				n := next.Add(1)
				if n > int64(requests) {
					return
				}
				attempts.Add(1)
				conn, err := client.NewClientConnection(zap.NewNop(), port)
				if err != nil {
					failures.Add(1)
					continue
				}
				_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
				err = conn.SendData(payload)
				if err == nil {
					err = conn.SendData(nil)
				}
				_ = conn.Close()
				if err != nil {
					failures.Add(1)
				} else {
					sent.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	fmt.Printf("metrics attempts=%d sent=%d errors=%d\n", attempts.Load(), sent.Load(), failures.Load())
}

func runUpdate(port, requests, workers int) {
	var next atomic.Int64
	var attempts, succeeded, limited, failures atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := client.NewClientConnection(zap.NewNop(), port)
			if err != nil {
				failures.Add(1)
				return
			}
			defer func() { _ = conn.Close() }()
			for {
				n := next.Add(1)
				if n > int64(requests) {
					return
				}
				attempts.Add(1)
				_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
				if err := exporterupdate.WriteRequest(conn, exporterupdate.Request{Command: exporterupdate.CommandGetVersion}); err != nil {
					failures.Add(1)
					return
				}
				resp, err := exporterupdate.ReadResponse(conn)
				if err != nil {
					failures.Add(1)
					return
				}
				if resp.Status == exporterupdate.StatusOK {
					succeeded.Add(1)
					continue
				}
				if resp.Status == exporterupdate.StatusUnavailable && strings.Contains(string(resp.Payload), "rate limit") {
					limited.Add(1)
				} else {
					failures.Add(1)
				}
				return
			}
		}()
	}
	wg.Wait()
	fmt.Printf("update attempts=%d ok=%d rate_limited=%d errors=%d\n", attempts.Load(), succeeded.Load(), limited.Load(), failures.Load())
}
