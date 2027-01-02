package k8s

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/kelchm/home-lab/tools/compute-controller/internal/types"
)

const DefaultMemguardMaxStaleness = 15 * time.Second

// MemguardDiscoverer resolves the spark-memguard pod IP on a Kubernetes node.
type MemguardDiscoverer interface {
	DiscoverMemguardPodIP(ctx context.Context, nodeName string) (string, error)
}

// ScraperConfig configures Prometheus metric scraping for TensorFold and spark-memguard.
type ScraperConfig struct {
	// ModelMetricsURLs maps canonical model IDs to their /metrics endpoint URLs.
	ModelMetricsURLs map[string]string
	// ModelAPIKeyFiles maps canonical model IDs to optional Bearer token file paths.
	ModelAPIKeyFiles map[string]string
	// MemguardURLs maps targets ("spark-1", "spark-2") to explicit spark-memguard
	// /metrics URLs. When absent for a target, Discoverer is used.
	MemguardURLs map[string]string
	MemguardPort int
	// MemguardMaxStaleness rejects spark-memguard samples whose
	// spark_memguard_last_tick_timestamp_seconds is older than this threshold.
	// Defaults to DefaultMemguardMaxStaleness (15s).
	MemguardMaxStaleness time.Duration
	Discoverer           MemguardDiscoverer
	HTTPClient           *http.Client
	NowFunc              func() time.Time
}

// PrometheusScraper implements reconciler.MetricsClient using stdlib HTTP.
type PrometheusScraper struct {
	cfg    ScraperConfig
	client *http.Client
	nowFn  func() time.Time
}

// NewPrometheusScraper creates a PrometheusScraper.
func NewPrometheusScraper(cfg ScraperConfig) *PrometheusScraper {
	if cfg.MemguardPort <= 0 {
		cfg.MemguardPort = 9464
	}
	if cfg.MemguardMaxStaleness <= 0 {
		cfg.MemguardMaxStaleness = DefaultMemguardMaxStaleness
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Second}
	}
	nowFn := cfg.NowFunc
	if nowFn == nil {
		nowFn = time.Now
	}
	return &PrometheusScraper{cfg: cfg, client: hc, nowFn: nowFn}
}

// GetInferenceRequestsRunning scrapes TensorFold /metrics for requests_running.
func (s *PrometheusScraper) GetInferenceRequestsRunning(ctx context.Context, model string) (int, error) {
	canon := types.NormalizeModel(model)
	endpoint, ok := s.cfg.ModelMetricsURLs[canon]
	if !ok || endpoint == "" {
		return 0, fmt.Errorf("no metrics URL configured for model %s", canon)
	}
	keyFile := s.cfg.ModelAPIKeyFiles[canon]
	body, err := s.fetchText(ctx, endpoint, keyFile)
	if err != nil {
		return 0, fmt.Errorf("scrape %s metrics: %w", canon, err)
	}
	val, found, err := ParsePrometheusMetric(body,
		"tensorfold:requests_running",
		"tensorfold_requests_running",
		"requests_running",
	)
	if err != nil {
		return 0, fmt.Errorf("parse %s requests_running: %w", canon, err)
	}
	if !found {
		return 0, fmt.Errorf("metric requests_running missing from %s /metrics", canon)
	}
	return int(math.Round(val)), nil
}

// GetEffectiveAvailableBytes scrapes spark_memguard_effective_available_bytes
// from the target Spark's spark-memguard pod.
func (s *PrometheusScraper) GetEffectiveAvailableBytes(ctx context.Context, target string) (int64, error) {
	endpoint := s.cfg.MemguardURLs[target]
	if endpoint == "" {
		if s.cfg.Discoverer == nil {
			return 0, fmt.Errorf("no spark-memguard URL or discoverer configured for target %s", target)
		}
		nodeName := types.NodeNameForTarget(target)
		podIP, err := s.cfg.Discoverer.DiscoverMemguardPodIP(ctx, nodeName)
		if err != nil {
			return 0, err
		}
		endpoint = fmt.Sprintf("http://%s/metrics", net.JoinHostPort(podIP, strconv.Itoa(s.cfg.MemguardPort)))
	}

	body, err := s.fetchText(ctx, endpoint, "")
	if err != nil {
		return 0, fmt.Errorf("scrape spark-memguard on %s: %w", target, err)
	}
	val, found, err := ParsePrometheusMetric(body, "spark_memguard_effective_available_bytes")
	if err != nil {
		return 0, fmt.Errorf("parse spark_memguard_effective_available_bytes on %s: %w", target, err)
	}
	if !found {
		return 0, fmt.Errorf("metric spark_memguard_effective_available_bytes missing on %s", target)
	}
	lastTick, tickFound, err := ParsePrometheusMetric(body, "spark_memguard_last_tick_timestamp_seconds")
	if err != nil {
		return 0, fmt.Errorf("parse spark_memguard_last_tick_timestamp_seconds on %s: %w", target, err)
	}
	if !tickFound || lastTick <= 0 {
		return 0, fmt.Errorf("metric spark_memguard_last_tick_timestamp_seconds missing or uninitialized on %s", target)
	}
	sec, frac := math.Modf(lastTick)
	sampleTime := time.Unix(int64(sec), int64(frac*1e9))
	age := s.nowFn().Sub(sampleTime)
	if age > s.cfg.MemguardMaxStaleness {
		return 0, fmt.Errorf("spark-memguard metrics on %s are stale (age=%s > max=%s)",
			target, age.Round(time.Millisecond), s.cfg.MemguardMaxStaleness)
	}
	return int64(val), nil
}

func (s *PrometheusScraper) fetchText(ctx context.Context, endpoint, apiKeyFile string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "text/plain")
	if apiKeyFile != "" {
		raw, err := os.ReadFile(apiKeyFile)
		if err != nil {
			return "", fmt.Errorf("read metrics auth key file: %w", err)
		}
		if key := strings.TrimSpace(string(raw)); key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d from %s", resp.StatusCode, endpoint)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// ParsePrometheusMetric parses standard Prometheus 0.0.4 text exposition format
// and sums all finite sample values matching any metric name in names.
// Supports colon-delimited names such as "tensorfold:requests_running".
func ParsePrometheusMetric(body string, names ...string) (float64, bool, error) {
	wanted := make(map[string]struct{}, len(names))
	for _, n := range names {
		wanted[n] = struct{}{}
	}

	var total float64
	found := false
	scanner := bufio.NewScanner(strings.NewReader(body))
	scanner.Buffer(make([]byte, 16*1024), 1024*1024)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, rest, ok := splitMetricSample(line)
		if !ok {
			continue
		}
		if _, match := wanted[name]; !match {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return 0, false, fmt.Errorf("missing value for metric %s", name)
		}
		v, err := strconv.ParseFloat(fields[0], 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false, fmt.Errorf("invalid float value %q for metric %s", fields[0], name)
		}
		total += v
		found = true
	}
	if err := scanner.Err(); err != nil {
		return 0, false, err
	}
	return total, found, nil
}

func splitMetricSample(line string) (name string, rest string, ok bool) {
	i := 0
	for i < len(line) && line[i] != '{' && line[i] != ' ' && line[i] != '\t' {
		i++
	}
	if i == 0 || i >= len(line) {
		return "", "", false
	}
	name = line[:i]
	if line[i] == '{' {
		// Advance past matching '}' respecting quoted label values.
		inQuotes := false
		escaped := false
		i++
		for i < len(line) {
			ch := line[i]
			if escaped {
				escaped = false
			} else if ch == '\\' && inQuotes {
				escaped = true
			} else if ch == '"' {
				inQuotes = !inQuotes
			} else if ch == '}' && !inQuotes {
				i++
				break
			}
			i++
		}
		if i > len(line) {
			return "", "", false
		}
	}
	return name, strings.TrimSpace(line[i:]), true
}
