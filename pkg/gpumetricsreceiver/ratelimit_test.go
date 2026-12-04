package gpumetricsreceiver

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestCIDRateLimiter(t *testing.T) {
	now := time.Unix(100, 0)
	limiter := newCIDRateLimiter(2)
	limiter.now = func() time.Time { return now }

	for range 2 {
		if !limiter.allow(7) {
			t.Fatal("initial burst was rejected")
		}
	}
	if limiter.allow(7) {
		t.Fatal("request above the burst was accepted")
	}
	if !limiter.allow(8) {
		t.Fatal("one CID consumed another CID's allowance")
	}

	now = now.Add(500 * time.Millisecond)
	if !limiter.allow(7) {
		t.Fatal("allowance did not refill")
	}
	if limiter.allow(7) {
		t.Fatal("more than one token refilled in half a second")
	}
}

func TestCIDRateLimiterRemovesIdleBuckets(t *testing.T) {
	now := time.Unix(100, 0)
	limiter := newCIDRateLimiter(1)
	limiter.now = func() time.Time { return now }
	limiter.lastCleanup = now
	if !limiter.allow(7) {
		t.Fatal("initial request was rejected")
	}

	now = now.Add(rateLimiterIdleTTL + rateLimiterCleanupInterval)
	if !limiter.allow(8) {
		t.Fatal("request from another CID was rejected")
	}
	if _, ok := limiter.buckets[7]; ok {
		t.Fatal("idle CID bucket was not removed")
	}
	if _, ok := limiter.buckets[8]; !ok {
		t.Fatal("active CID bucket is missing")
	}
}

func TestCIDRateLimiterConcurrent(t *testing.T) {
	now := time.Unix(100, 0)
	limiter := newCIDRateLimiter(8)
	limiter.now = func() time.Time { return now }

	var allowed atomic.Int32
	var wg sync.WaitGroup
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if limiter.allow(7) {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := allowed.Load(); got != 8 {
		t.Fatalf("concurrent requests accepted %d, want the burst of 8", got)
	}
}

func TestReceiverRateLimitConfig(t *testing.T) {
	config := GpuMetricsReceiverConfig{Log: zap.NewNop(), MetricsConsumer: &recordingConsumer{}}
	r := NewGpuMetricsReceiver(config)
	if r.config.MetricsPerSecond != defaultMetricsPerSecond || r.config.UpdateRequestsPerSecond != defaultUpdateRequestsPerSecond {
		t.Fatalf("rate defaults = %d metrics/s, %d updates/s", r.config.MetricsPerSecond, r.config.UpdateRequestsPerSecond)
	}
	if r.metricsLimiter == nil || r.updateLimiter == nil {
		t.Fatal("default receiver has an unbounded request path")
	}

	config.MetricsPerSecond = -1
	config.UpdateRequestsPerSecond = -1
	r = NewGpuMetricsReceiver(config)
	if r.metricsLimiter != nil || r.updateLimiter != nil {
		t.Fatal("negative rates did not disable the limiters")
	}
}
