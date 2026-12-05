package nrpc

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestServeReconnectShortConnectionsBuildBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		start := time.Now()
		var calls []time.Duration
		ServeReconnect(ctx, ReconnectConfig{
			Dial: func(context.Context) (<-chan struct{}, error) {
				calls = append(calls, time.Since(start))
				done := make(chan struct{})
				switch len(calls) {
				case 3:
					go func() {
						time.Sleep(31 * time.Second)
						close(done)
					}()
				case 4:
					cancel()
					close(done)
				default:
					close(done)
				}
				return done, nil
			},
		})
		if len(calls) != 4 {
			t.Fatalf("got %d dials, want 4", len(calls))
		}
		first := calls[0]
		second := calls[1] - calls[0]
		third := calls[2] - calls[1]
		reset := calls[3] - calls[2] - 31*time.Second
		if first < 375*time.Millisecond || first > 500*time.Millisecond ||
			second < 750*time.Millisecond || second > time.Second ||
			third < 1500*time.Millisecond || third > 2*time.Second ||
			reset < 375*time.Millisecond || reset > 500*time.Millisecond {
			t.Fatalf("unexpected dial waits: %v, %v, %v; after stable connection: %v", first, second, third, reset)
		}
	})
}

func TestBackoffCapsJitter(t *testing.T) {
	for i := 0; i < 256; i++ {
		for _, attempt := range []int{7, int(^uint(0) >> 1)} {
			if d := Backoff(attempt); d < 22500*time.Millisecond || d > 30*time.Second {
				t.Fatalf("Backoff(%d) = %v, outside capped window", attempt, d)
			}
		}
	}
}
