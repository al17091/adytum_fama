package main

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestServer_GetSetDB(t *testing.T) {
	srv := &Server{}
	if srv.getDB() != nil {
		t.Fatal("expected nil db initially")
	}

	var wg sync.WaitGroup
	// Concurrently test getDB and setDB
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = srv.getDB()
		}()
		go func() {
			defer wg.Done()
			srv.setDB(nil)
		}()
	}
	wg.Wait()
}

func TestServer_ReconnectLoop_Cancel(t *testing.T) {
	srv := &Server{}
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct{})
	go func() {
		// Use invalid DSN to trigger reconnect failures
		srv.reconnectLoop(ctx, "postgres://invalid:invalid@localhost:59999/invalid")
		close(done)
	}()

	// Allow loop to tick at least once or run
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case <-done:
		// Clean exit on ctx cancel
	case <-time.After(2 * time.Second):
		t.Fatal("reconnectLoop did not exit after context cancellation")
	}
}
