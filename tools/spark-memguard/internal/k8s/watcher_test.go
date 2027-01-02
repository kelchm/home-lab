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
					"metadata": {"uid": "uid-glm", "name": "glm-0", "namespace": "inference", "creationTimestamp": "2027-01-02T00:00:00Z"},
					"spec": {"priorityClassName": "inference-primary", "priority": 1000000, "containers": [{"resources": {"requests": {"memory": "84Gi"}}}]}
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
	if glm.PriorityClassName != "inference-primary" || glm.Priority != 1000000 || glm.MemoryRequestBytes != 84<<30 {
		t.Errorf("unexpected glm PodInfo: %+v", glm)
	}
	batch, ok := snap["uid-batch"]
	if !ok {
		t.Fatal("expected uid-batch to be added by watch event")
	}
	if batch.PriorityClassName != "compute-batch" || batch.Priority != -100 || batch.MemoryRequestBytes != 8<<30 {
		t.Errorf("unexpected batch PodInfo: %+v", batch)
	}
}
