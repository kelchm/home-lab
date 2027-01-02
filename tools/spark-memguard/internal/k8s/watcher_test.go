package k8s

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseQuantityBytes(t *testing.T) {
	tests := []struct {
		in   string
		want uint64
		ok   bool
	}{
		{"64Mi", 64 << 20, true},
		{"84Gi", 84 << 30, true},
		{"512Ki", 512 << 10, true},
		{"1000", 1000, true},
		{"2G", 2_000_000_000, true},
		{"bad", 0, false},
	}
	for _, tc := range tests {
		got, ok := ParseQuantityBytes(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("ParseQuantityBytes(%q) = (%d, %v), want (%d, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestWatcherListWatchAndRetainsCacheOnPartition(t *testing.T) {
	var watchCalls atomic.Int32
	var listCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("fieldSelector"); got != "spec.nodeName=k8s-prod-spark-1" {
			http.Error(w, "unexpected fieldSelector: "+got, http.StatusBadRequest)
			return
		}
		if r.URL.Query().Get("watch") == "1" {
			call := watchCalls.Add(1)
			if call > 1 {
				http.Error(w, "apiserver partitioned", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			flusher, _ := w.(http.Flusher)
			fmt.Fprintln(w, `{"type":"ADDED","object":{"metadata":{"uid":"uid-batch","name":"build-1","namespace":"build","creationTimestamp":"2027-01-02T00:05:00Z"},"spec":{"priorityClassName":"compute-batch","priority":-100,"containers":[{"resources":{"requests":{"memory":"8Gi"}}}]}}}`)
			if flusher != nil {
				flusher.Flush()
			}
			fmt.Fprintln(w, `{"type":"DELETED","object":{"metadata":{"uid":"uid-old","name":"old-job","namespace":"build"}}}`)
			if flusher != nil {
				flusher.Flush()
			}
			return
		}

		if listCalls.Add(1) > 1 {
			http.Error(w, "apiserver unreachable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"metadata": {"resourceVersion": "42"},
			"items": [
				{
					"metadata": {"uid": "uid-glm", "name": "glm-0", "namespace": "inference", "labels": {"inference.model": "GLM-5.3-Flash"}, "creationTimestamp": "2027-01-02T00:00:00Z"},
					"spec": {"priorityClassName": "inference-primary", "priority": 500000, "containers": [{"resources": {"requests": {"memory": "84Gi"}}}]}
				},
				{
					"metadata": {"uid": "uid-old", "name": "old-job", "namespace": "build", "creationTimestamp": "2027-01-02T00:01:00Z"},
					"spec": {"priorityClassName": "compute-batch", "priority": -100}
				}
			]
		}`)
	}))
	defer srv.Close()

	cache := NewCache()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	watcher := NewWatcher(WatcherConfig{
		BaseURL:      srv.URL,
		NodeName:     "k8s-prod-spark-1",
		HTTPClient:   srv.Client(),
		WatchTimeout: 10 * time.Second,
		Logger:       logger,
	}, cache)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		watcher.Run(ctx)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		snap, synced := cache.Snapshot()
		if synced && len(snap) == 2 && snap["uid-batch"].Name == "build-1" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	cancel()
	<-done

	snap, synced := cache.Snapshot()
	if !synced {
		t.Fatal("expected cache to remain synced after partition")
	}
	if _, ok := snap["uid-old"]; ok {
		t.Error("expected uid-old to be deleted by watch event")
	}
	glm, ok := snap["uid-glm"]
	if !ok {
		t.Fatal("expected uid-glm to remain cached through API outage")
	}
	if glm.PriorityClassName != "inference-primary" || glm.Priority != 500000 || glm.MemoryRequestBytes != 84<<30 {
		t.Errorf("unexpected glm PodInfo: %+v", glm)
	}
	if glm.Labels["inference.model"] != "GLM-5.3-Flash" {
		t.Errorf("expected inference.model=GLM-5.3-Flash label, got %+v", glm.Labels)
	}
	batch, ok := snap["uid-batch"]
	if !ok {
		t.Fatal("expected uid-batch to be added by watch event")
	}
	if batch.PriorityClassName != "compute-batch" || batch.Priority != -100 || batch.MemoryRequestBytes != 8<<30 {
		t.Errorf("unexpected batch PodInfo: %+v", batch)
	}
}

func TestWatcherClientDeadlineRecyclesStalledWatch(t *testing.T) {
	var watchCalls atomic.Int32
	unblockStall := make(chan struct{})
	defer close(unblockStall)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("watch") == "1" {
			if got := r.URL.Query().Get("timeoutSeconds"); got == "" {
				http.Error(w, "missing timeoutSeconds", http.StatusBadRequest)
				return
			}
			call := watchCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			flusher, _ := w.(http.Flusher)
			if call == 1 {
				// Simulate a half-open TCP stream that sends headers and stalls forever.
				w.WriteHeader(http.StatusOK)
				if flusher != nil {
					flusher.Flush()
				}
				select {
				case <-r.Context().Done():
				case <-unblockStall:
				}
				return
			}
			fmt.Fprintln(w, `{"type":"ADDED","object":{"metadata":{"uid":"uid-after-reconnect","name":"reconnected-pod","namespace":"build"},"spec":{"priorityClassName":"compute-batch","priority":-100}}}`)
			if flusher != nil {
				flusher.Flush()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"metadata":{"resourceVersion":"10"},"items":[]}`)
	}))
	defer srv.Close()

	cache := NewCache()
	watcher := NewWatcher(WatcherConfig{
		BaseURL:      srv.URL,
		NodeName:     "k8s-prod-spark-1",
		HTTPClient:   srv.Client(),
		WatchTimeout: 100 * time.Millisecond,
		WatchGrace:   50 * time.Millisecond,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, cache)

	// Run one watch call directly against the stalled stream and verify it times out promptly.
	start := time.Now()
	err := watcher.watch(context.Background(), "10")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected deadline error on stalled watch stream, got nil")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("stalled watch took too long to cancel: %s", elapsed)
	}

	// Next watch call succeeds and populates the cache.
	if err := watcher.watch(context.Background(), "10"); err != nil {
		t.Fatalf("reconnect watch failed: %v", err)
	}
	snap, _ := cache.Snapshot()
	if _, ok := snap["uid-after-reconnect"]; !ok {
		t.Fatalf("expected uid-after-reconnect in cache after reconnect, got %+v", snap)
	}
}
