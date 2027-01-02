package metrics

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kelchm/home-lab/tools/spark-memguard/internal/mem"
)

type shedKey struct {
	mode          string
	tier          string
	priorityClass string
}

const defaultHealthStaleThreshold = 5 * time.Second

// Registry stores spark-memguard Prometheus gauges and counters with zero
// third-party dependencies.
type Registry struct {
	mu              sync.RWMutex
	memTotal        uint64
	memAvailable    uint64
	parked          uint64
	effectiveAvail  uint64
	psiSomeAvg10    float64
	psiFullAvg10    float64
	lastTickUnix    float64
	lastTickTime    time.Time
	hasTicked       bool
	lastReadOK      bool
	lastReadErr     string
	podCacheSynced  bool
	podCacheEntries int
	shedTotals      map[shedKey]uint64
	staleThreshold  time.Duration
	nowFn           func() time.Time
}

// NewRegistry initializes an empty metrics Registry.
func NewRegistry() *Registry {
	return &Registry{
		shedTotals:     make(map[shedKey]uint64),
		staleThreshold: defaultHealthStaleThreshold,
		nowFn:          time.Now,
	}
}

// RecordTick updates memory gauges, cache status, and the last tick timestamp.
func (r *Registry) RecordTick(now time.Time, snap mem.Snapshot, cacheSynced bool, cacheEntries int) {
	r.mu.Lock()
	r.memTotal = snap.MemTotalBytes
	r.memAvailable = snap.MemAvailableBytes
	r.parked = snap.ParkedBytes
	r.effectiveAvail = snap.EffectiveAvailBytes
	r.psiSomeAvg10 = snap.PSI.Some.Avg10
	r.psiFullAvg10 = snap.PSI.Full.Avg10
	r.lastTickUnix = float64(now.UnixNano()) / 1e9
	r.lastTickTime = now
	r.hasTicked = true
	r.lastReadOK = true
	r.lastReadErr = ""
	r.podCacheSynced = cacheSynced
	r.podCacheEntries = cacheEntries
	r.mu.Unlock()
}

// RecordTickError marks the most recent memory read attempt as failed so
// /healthz returns 503 until a subsequent tick succeeds.
func (r *Registry) RecordTickError(_ time.Time, err error) {
	r.mu.Lock()
	r.lastReadOK = false
	if err != nil {
		r.lastReadErr = err.Error()
	} else {
		r.lastReadErr = "memory read failed"
	}
	r.mu.Unlock()
}

// IncShed increments spark_memguard_shed_total for the given mode, tier, and PriorityClass.
func (r *Registry) IncShed(mode, tier, priorityClass string) {
	if priorityClass == "" {
		priorityClass = "default"
	}
	key := shedKey{
		mode:          mode,
		tier:          tier,
		priorityClass: priorityClass,
	}
	r.mu.Lock()
	r.shedTotals[key]++
	r.mu.Unlock()
}

// ShedCount returns the recorded shed count for a specific label tuple.
func (r *Registry) ShedCount(mode, tier, priorityClass string) uint64 {
	if priorityClass == "" {
		priorityClass = "default"
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.shedTotals[shedKey{mode: mode, tier: tier, priorityClass: priorityClass}]
}

// Render formats all metrics in standard Prometheus text exposition format.
func (r *Registry) Render() string {
	r.mu.RLock()
	memTotal := r.memTotal
	memAvailable := r.memAvailable
	parked := r.parked
	effectiveAvail := r.effectiveAvail
	psiSome := r.psiSomeAvg10
	psiFull := r.psiFullAvg10
	lastTick := r.lastTickUnix
	cacheSynced := r.podCacheSynced
	cacheEntries := r.podCacheEntries

	keys := make([]shedKey, 0, len(r.shedTotals))
	counts := make(map[shedKey]uint64, len(r.shedTotals))
	for k, v := range r.shedTotals {
		keys = append(keys, k)
		counts[k] = v
	}
	r.mu.RUnlock()

	sort.Slice(keys, func(i, j int) bool {
		if keys[i].mode != keys[j].mode {
			return keys[i].mode < keys[j].mode
		}
		if keys[i].tier != keys[j].tier {
			return keys[i].tier < keys[j].tier
		}
		return keys[i].priorityClass < keys[j].priorityClass
	})

	syncedVal := 0
	if cacheSynced {
		syncedVal = 1
	}

	var b strings.Builder
	b.Grow(1024)

	fmt.Fprintf(&b, "# HELP spark_memguard_effective_available_bytes Effective unified memory available (min(MemTotal, MemAvailable + parked per-CPU pages)).\n")
	fmt.Fprintf(&b, "# TYPE spark_memguard_effective_available_bytes gauge\n")
	fmt.Fprintf(&b, "spark_memguard_effective_available_bytes %d\n", effectiveAvail)

	fmt.Fprintf(&b, "# HELP spark_memguard_mem_available_bytes Kernel MemAvailable reported in /proc/meminfo.\n")
	fmt.Fprintf(&b, "# TYPE spark_memguard_mem_available_bytes gauge\n")
	fmt.Fprintf(&b, "spark_memguard_mem_available_bytes %d\n", memAvailable)

	fmt.Fprintf(&b, "# HELP spark_memguard_parked_bytes Per-CPU parked pages summed from /proc/zoneinfo.\n")
	fmt.Fprintf(&b, "# TYPE spark_memguard_parked_bytes gauge\n")
	fmt.Fprintf(&b, "spark_memguard_parked_bytes %d\n", parked)

	fmt.Fprintf(&b, "# HELP spark_memguard_mem_total_bytes Total host memory reported in /proc/meminfo.\n")
	fmt.Fprintf(&b, "# TYPE spark_memguard_mem_total_bytes gauge\n")
	fmt.Fprintf(&b, "spark_memguard_mem_total_bytes %d\n", memTotal)

	fmt.Fprintf(&b, "# HELP spark_memguard_memory_psi_some_avg10 Memory PSI some avg10 percentage.\n")
	fmt.Fprintf(&b, "# TYPE spark_memguard_memory_psi_some_avg10 gauge\n")
	fmt.Fprintf(&b, "spark_memguard_memory_psi_some_avg10 %s\n", strconv.FormatFloat(psiSome, 'f', -1, 64))

	fmt.Fprintf(&b, "# HELP spark_memguard_memory_psi_full_avg10 Memory PSI full avg10 percentage.\n")
	fmt.Fprintf(&b, "# TYPE spark_memguard_memory_psi_full_avg10 gauge\n")
	fmt.Fprintf(&b, "spark_memguard_memory_psi_full_avg10 %s\n", strconv.FormatFloat(psiFull, 'f', -1, 64))

	fmt.Fprintf(&b, "# HELP spark_memguard_shed_total Total shedding decisions by mode, tier, and PriorityClass.\n")
	fmt.Fprintf(&b, "# TYPE spark_memguard_shed_total counter\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "spark_memguard_shed_total{mode=%q,tier=%q,priority_class=%q} %d\n",
			k.mode, k.tier, k.priorityClass, counts[k])
	}

	fmt.Fprintf(&b, "# HELP spark_memguard_last_tick_timestamp_seconds Unix timestamp of the last completed memory sampling tick.\n")
	fmt.Fprintf(&b, "# TYPE spark_memguard_last_tick_timestamp_seconds gauge\n")
	fmt.Fprintf(&b, "spark_memguard_last_tick_timestamp_seconds %s\n", strconv.FormatFloat(lastTick, 'f', 3, 64))

	fmt.Fprintf(&b, "# HELP spark_memguard_pod_cache_synced Whether the local Kubernetes Pod cache has completed its initial list (1 or 0).\n")
	fmt.Fprintf(&b, "# TYPE spark_memguard_pod_cache_synced gauge\n")
	fmt.Fprintf(&b, "spark_memguard_pod_cache_synced %d\n", syncedVal)

	fmt.Fprintf(&b, "# HELP spark_memguard_pod_cache_entries Number of local node pods currently held in the in-memory cache.\n")
	fmt.Fprintf(&b, "# TYPE spark_memguard_pod_cache_entries gauge\n")
	fmt.Fprintf(&b, "spark_memguard_pod_cache_entries %d\n", cacheEntries)

	return b.String()
}

// Handler returns an HTTP mux serving /metrics, /healthz, and /readyz.
func (r *Registry) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write([]byte(r.Render()))
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		ok, reason := r.healthStatus()
		if !ok {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(reason + "\n"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		ok, reason := r.readyStatus()
		if !ok {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(reason + "\n"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}

func (r *Registry) healthStatus() (bool, string) {
	r.mu.RLock()
	hasTicked := r.hasTicked
	lastReadOK := r.lastReadOK
	lastTickTime := r.lastTickTime
	staleThreshold := r.staleThreshold
	nowFn := r.nowFn
	r.mu.RUnlock()

	if !hasTicked {
		return false, "not healthy: no memory tick completed"
	}
	if !lastReadOK {
		return false, "not healthy: last memory read failed"
	}
	if nowFn().Sub(lastTickTime) > staleThreshold {
		return false, "not healthy: last memory tick stale"
	}
	return true, "ok"
}

func (r *Registry) readyStatus() (bool, string) {
	r.mu.RLock()
	synced := r.podCacheSynced
	r.mu.RUnlock()

	if !synced {
		return false, "not ready: pod cache not synced"
	}
	ok, reason := r.healthStatus()
	if !ok {
		return false, "not ready: " + reason
	}
	return true, "ok"
}
