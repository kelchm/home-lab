package k8s

import (
	"strconv"
	"strings"
	"sync"
	"time"
)

// PodInfo holds the subset of Kubernetes Pod metadata needed by spark-memguard.
type PodInfo struct {
	UID                string
	Name               string
	Namespace          string
	Labels             map[string]string
	PriorityClassName  string
	Priority           int32
	CreationTimestamp  time.Time
	MemoryRequestBytes uint64
	Phase              string
}

// Cache is a thread-safe in-memory Pod cache indexed by Pod UID.
// The 250 ms hot loop reads exclusively from this cache so control-plane
// partitions or API latency never block local memory protection.
type Cache struct {
	mu     sync.RWMutex
	synced bool
	pods   map[string]PodInfo
}

// NewCache creates an empty Pod cache.
func NewCache() *Cache {
	return &Cache{
		pods: make(map[string]PodInfo),
	}
}

// ReplaceAll atomically replaces the cache contents after a full Pod list and
// marks the cache synced.
func (c *Cache) ReplaceAll(pods []PodInfo) {
	next := make(map[string]PodInfo, len(pods))
	for _, p := range pods {
		if p.UID == "" {
			continue
		}
		next[p.UID] = p
	}
	c.mu.Lock()
	c.pods = next
	c.synced = true
	c.mu.Unlock()
}

// Upsert inserts or updates a single Pod in the cache.
func (c *Cache) Upsert(p PodInfo) {
	if p.UID == "" {
		return
	}
	c.mu.Lock()
	c.pods[p.UID] = p
	c.mu.Unlock()
}

// Delete removes a Pod by UID from the cache.
func (c *Cache) Delete(uid string) {
	if uid == "" {
		return
	}
	c.mu.Lock()
	delete(c.pods, uid)
	c.mu.Unlock()
}

// Snapshot returns a copy of all cached pods plus whether an initial list has
// succeeded.
func (c *Cache) Snapshot() (map[string]PodInfo, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make(map[string]PodInfo, len(c.pods))
	for k, v := range c.pods {
		out[k] = v
	}
	return out, c.synced
}

// Synced reports whether at least one full Pod list has populated the cache.
func (c *Cache) Synced() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.synced
}

// Len returns the number of Pods currently cached.
func (c *Cache) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.pods)
}

// ParseQuantityBytes parses a Kubernetes memory quantity string (for example
// "64Mi", "84Gi", "500M", "1048576") into bytes.
func ParseQuantityBytes(raw string) (uint64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}

	type suffixUnit struct {
		suffix string
		mult   uint64
	}
	units := []suffixUnit{
		{"Ki", 1 << 10},
		{"Mi", 1 << 20},
		{"Gi", 1 << 30},
		{"Ti", 1 << 40},
		{"Pi", 1 << 50},
		{"k", 1_000},
		{"M", 1_000_000},
		{"G", 1_000_000_000},
		{"T", 1_000_000_000_000},
		{"P", 1_000_000_000_000_000},
	}

	for _, u := range units {
		if strings.HasSuffix(s, u.suffix) {
			numStr := strings.TrimSuffix(s, u.suffix)
			if v, err := strconv.ParseUint(numStr, 10, 64); err == nil {
				return v * u.mult, true
			}
			if f, err := strconv.ParseFloat(numStr, 64); err == nil && f >= 0 {
				return uint64(f * float64(u.mult)), true
			}
			return 0, false
		}
	}

	if v, err := strconv.ParseUint(s, 10, 64); err == nil {
		return v, true
	}
	return 0, false
}
