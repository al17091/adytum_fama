package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/al17091/adytum_fama/pkg/storage"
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

func TestHandleReadyz(t *testing.T) {
	tests := []struct {
		name string
		db   *storage.DB
		ping func(context.Context, *storage.DB) error
		want int
	}{
		{"nil db", nil, nil, http.StatusServiceUnavailable},
		{"ping fails", &storage.DB{}, func(context.Context, *storage.DB) error { return errors.New("down") }, http.StatusServiceUnavailable},
		{"healthy", &storage.DB{}, func(context.Context, *storage.DB) error { return nil }, http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := &Server{pingDB: tt.ping}
			srv.setDB(tt.db)
			rec := httptest.NewRecorder()
			srv.handleReadyz(rec, httptest.NewRequest(http.MethodGet, "/guardinfo/api/readyz", nil))
			if rec.Code != tt.want {
				t.Fatalf("got %d, want %d", rec.Code, tt.want)
			}
		})
	}
}

func TestHandleHealthz_IndependentOfDB(t *testing.T) {
	srv := &Server{}
	rec := httptest.NewRecorder()
	srv.handleHealthz(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d, want 200", rec.Code)
	}
}
