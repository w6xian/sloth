package stream

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestRunPumpWriteFailureStopsBlockedReader(t *testing.T) {
	local, peer := net.Pipe()
	defer local.Close()
	defer peer.Close()
	ch := NewChannel(nil, local, "", 1)
	ch.PWriteWait = 20 * time.Millisecond
	ch.PRpcCaller <- []byte("blocked write")
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunPump(context.Background(), ch, nil, Metrics{})
	}()
	select {
	case <-done:
		if !ch.IsClosed() {
			t.Fatal("failed connection was not closed")
		}
	case <-time.After(time.Second):
		t.Fatal("reader remained blocked after writer timed out")
	}
}
