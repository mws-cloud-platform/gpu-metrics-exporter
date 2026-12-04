package gpumetricsreceiver

import (
	"sync"
	"time"
)

const (
	rateLimiterCleanupInterval = time.Minute
	rateLimiterIdleTTL         = 10 * time.Minute
)

type cidRateLimiter struct {
	mu          sync.Mutex
	rate        float64
	burst       float64
	buckets     map[uint32]*cidTokenBucket
	now         func() time.Time
	lastCleanup time.Time
}

type cidTokenBucket struct {
	tokens  float64
	updated time.Time
}

func newCIDRateLimiter(rate int) *cidRateLimiter {
	if rate <= 0 {
		return nil
	}
	l := &cidRateLimiter{
		rate:    float64(rate),
		burst:   float64(rate),
		buckets: make(map[uint32]*cidTokenBucket),
		now:     time.Now,
	}
	l.lastCleanup = l.now()
	return l
}

func (l *cidRateLimiter) allow(cid uint32) bool {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	if now.Sub(l.lastCleanup) >= rateLimiterCleanupInterval {
		for cid, bucket := range l.buckets {
			if now.Sub(bucket.updated) >= rateLimiterIdleTTL {
				delete(l.buckets, cid)
			}
		}
		l.lastCleanup = now
	}

	bucket, ok := l.buckets[cid]
	if !ok {
		bucket = &cidTokenBucket{tokens: l.burst, updated: now}
		l.buckets[cid] = bucket
	}
	if elapsed := now.Sub(bucket.updated); elapsed > 0 {
		bucket.tokens += elapsed.Seconds() * l.rate
		if bucket.tokens > l.burst {
			bucket.tokens = l.burst
		}
		bucket.updated = now
	}
	if bucket.tokens < 1 {
		return false
	}
	bucket.tokens--
	return true
}
