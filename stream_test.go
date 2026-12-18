package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func resetStreamResolverTestState() {
	streamCacheMu.Lock()
	streamCache = make(map[string]StreamCacheItem)
	streamCacheMu.Unlock()
	resolveFlights.Range(func(key, _ any) bool { resolveFlights.Delete(key); return true })
}

func TestStreamResolverCacheHitAvoidsRepeatedResolve(t *testing.T) {
	resetStreamResolverTestState()
	oldResolver := audioURLResolver
	defer func() { audioURLResolver = oldResolver; resetStreamResolverTestState() }()
	var calls atomic.Int32
	audioURLResolver = func(context.Context, string, string) (string, error) {
		calls.Add(1)
		return "https://cdn.example/audio?expire=4102444800", nil
	}

	first, err := resolveAudioURLContext(context.Background(), "video:cache-test", "target", "standard")
	if err != nil {
		t.Fatal(err)
	}
	second, err := resolveAudioURLContext(context.Background(), "video:cache-test", "target", "standard")
	if err != nil {
		t.Fatal(err)
	}
	if first != second || calls.Load() != 1 {
		t.Fatalf("cache calls=%d first=%q second=%q", calls.Load(), first, second)
	}
}

func TestStreamResolverSingleflightForConcurrentRequests(t *testing.T) {
	resetStreamResolverTestState()
	oldResolver := audioURLResolver
	defer func() { audioURLResolver = oldResolver; resetStreamResolverTestState() }()
	var calls atomic.Int32
	audioURLResolver = func(context.Context, string, string) (string, error) {
		calls.Add(1)
		time.Sleep(50 * time.Millisecond)
		return "https://cdn.example/audio?expire=4102444800", nil
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := resolveAudioURLContext(context.Background(), "video:flight-test", "target", "standard"); err != nil {
				t.Errorf("resolve: %v", err)
			}
		}()
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("resolver called %d times, want 1", calls.Load())
	}
}

func TestStreamResolverFailedResultIsNotCached(t *testing.T) {
	resetStreamResolverTestState()
	oldResolver := audioURLResolver
	defer func() { audioURLResolver = oldResolver; resetStreamResolverTestState() }()
	var calls atomic.Int32
	audioURLResolver = func(context.Context, string, string) (string, error) {
		calls.Add(1)
		return "", errors.New("temporary failure")
	}
	for i := 0; i < 2; i++ {
		if _, err := resolveAudioURLContext(context.Background(), "video:error-test", "target", "standard"); err == nil {
			t.Fatal("expected resolver error")
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("failed result was cached, calls=%d", calls.Load())
	}
}

func TestStreamResolverCanceledWaiterDoesNotCancelSharedResolve(t *testing.T) {
	resetStreamResolverTestState()
	oldResolver := audioURLResolver
	defer func() { audioURLResolver = oldResolver; resetStreamResolverTestState() }()
	started := make(chan struct{})
	audioURLResolver = func(context.Context, string, string) (string, error) {
		close(started)
		time.Sleep(80 * time.Millisecond)
		return "https://cdn.example/audio?expire=4102444800", nil
	}

	firstDone := make(chan error, 1)
	go func() {
		_, err := resolveAudioURLContext(context.Background(), "video:cancel-test", "target", "standard")
		firstDone <- err
	}()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := resolveAudioURLContext(ctx, "video:cancel-test", "target", "standard"); err == nil {
		t.Fatal("canceled waiter should return an error")
	}
	if err := <-firstDone; err != nil {
		t.Fatalf("shared resolver was canceled: %v", err)
	}
}

func TestStreamURLExpiryNeverUsesExpiredSourceURL(t *testing.T) {
	if expiry := streamURLExpiry("https://cdn.example/audio?expire=1"); !expiry.Before(time.Now()) {
		t.Fatalf("expired source URL got future cache expiry: %v", expiry)
	}
}
