package k8s

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	defaultTokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	defaultCAFile    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
)

// WatcherConfig configures the lightweight stdlib Kubernetes Pod list+watch loop.
type WatcherConfig struct {
	BaseURL      string
	NodeName     string
	TokenFile    string
	CAFile       string
	HTTPClient   *http.Client
	WatchTimeout time.Duration
	WatchGrace   time.Duration
	Logger       *slog.Logger
}

// Watcher keeps a local Cache synchronized with Pods scheduled on one node.
type Watcher struct {
	cfg   WatcherConfig
	cache *Cache
}

// NewInClusterWatcher builds a Watcher using the standard Kubernetes pod
// service-account environment and mounted credentials.
func NewInClusterWatcher(nodeName string, cache *Cache, logger *slog.Logger) (*Watcher, error) {
	host := os.Getenv("KUBERNETES_SERVICE_HOST")
	port := os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT must be set")
	}

	caPEM, err := os.ReadFile(defaultCAFile)
	if err != nil {
		return nil, fmt.Errorf("read service account CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("parse service account CA: no certificates found")
	}

	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    pool,
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}

	return NewWatcher(WatcherConfig{
		BaseURL:      "https://" + net.JoinHostPort(host, port),
		NodeName:     nodeName,
		TokenFile:    defaultTokenFile,
		CAFile:       defaultCAFile,
		HTTPClient:   &http.Client{Transport: transport},
		WatchTimeout: 300 * time.Second,
		WatchGrace:   30 * time.Second,
		Logger:       logger,
	}, cache), nil
}

// NewWatcher builds a Watcher from an explicit configuration (used by both
// in-cluster startup and unit tests).
func NewWatcher(cfg WatcherConfig, cache *Cache) *Watcher {
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{}
	}
	if cfg.WatchTimeout <= 0 {
		cfg.WatchTimeout = 300 * time.Second
	}
	if cfg.WatchGrace <= 0 {
		grace := cfg.WatchTimeout / 4
		if grace < 50*time.Millisecond {
			grace = 50 * time.Millisecond
		}
		if grace > 30*time.Second {
			grace = 30 * time.Second
		}
		cfg.WatchGrace = grace
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Watcher{
		cfg:   cfg,
		cache: cache,
	}
}

// Run continuously lists and watches Pods on cfg.NodeName until ctx is canceled.
// Errors never clear the existing cache so local memory protection survives
// control-plane outages.
func (w *Watcher) Run(ctx context.Context) {
	backoff := time.Second
	const maxBackoff = 30 * time.Second

	for {
		if ctx.Err() != nil {
			return
		}

		rv, err := w.list(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			w.cfg.Logger.Warn("pod list failed, keeping cached pods", "error", err.Error(), "retry_in", backoff.String())
			if !sleepContext(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, maxBackoff)
			continue
		}

		backoff = time.Second

		if err := w.watch(ctx, rv); err != nil {
			if ctx.Err() != nil {
				return
			}
			w.cfg.Logger.Warn("pod watch ended, reconnecting", "error", err.Error(), "retry_in", backoff.String())
			if !sleepContext(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, maxBackoff)
		}
	}
}

func (w *Watcher) list(ctx context.Context) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	endpoint := w.podsURL(false, "")
	req, err := w.newRequest(reqCtx, endpoint)
	if err != nil {
		return "", err
	}

	resp, err := w.cfg.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("list pods status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var list apiPodList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return "", fmt.Errorf("decode pod list: %w", err)
	}

	pods := make([]PodInfo, 0, len(list.Items))
	for _, item := range list.Items {
		pods = append(pods, item.toPodInfo())
	}
	w.cache.ReplaceAll(pods)
	return list.Metadata.ResourceVersion, nil
}

func (w *Watcher) watch(ctx context.Context, resourceVersion string) error {
	// Bound the entire watch stream (headers + response body reads) with a
	// client-side deadline slightly beyond the server-side timeoutSeconds so
	// silently blackholed or half-open TCP watches recycle cleanly.
	watchCtx, cancel := context.WithTimeout(ctx, w.cfg.WatchTimeout+w.cfg.WatchGrace)
	defer cancel()

	endpoint := w.podsURL(true, resourceVersion)
	req, err := w.newRequest(watchCtx, endpoint)
	if err != nil {
		return err
	}

	resp, err := w.cfg.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	// Ensure response body reads unblock promptly if watchCtx expires.
	stopClose := context.AfterFunc(watchCtx, func() {
		_ = resp.Body.Close()
	})
	defer stopClose()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("watch pods status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	scanner := bufio.NewScanner(resp.Body)
	// Pods with large annotations or env blocks can exceed the default 64 KiB buffer.
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var evt apiWatchEvent
		if err := json.Unmarshal(line, &evt); err != nil {
			return fmt.Errorf("decode watch event: %w", err)
		}
		switch evt.Type {
		case "ADDED", "MODIFIED":
			var pod apiPod
			if err := json.Unmarshal(evt.Object, &pod); err != nil {
				return fmt.Errorf("decode watch pod: %w", err)
			}
			w.cache.Upsert(pod.toPodInfo())
		case "DELETED":
			var pod apiPod
			if err := json.Unmarshal(evt.Object, &pod); err != nil {
				return fmt.Errorf("decode deleted pod: %w", err)
			}
			w.cache.Delete(pod.Metadata.UID)
		case "BOOKMARK":
			// Nothing to update in cache; bookmark keeps stream alive.
		case "ERROR":
			return fmt.Errorf("watch error event received")
		}
	}
	if err := scanner.Err(); err != nil {
		if watchCtx.Err() != nil && ctx.Err() == nil {
			return fmt.Errorf("watch response body deadline exceeded: %w", watchCtx.Err())
		}
		return err
	}
	if watchCtx.Err() != nil && ctx.Err() == nil {
		return fmt.Errorf("watch response body deadline exceeded: %w", watchCtx.Err())
	}
	return nil
}

func (w *Watcher) podsURL(watch bool, resourceVersion string) string {
	base := strings.TrimRight(w.cfg.BaseURL, "/")
	q := url.Values{}
	if w.cfg.NodeName != "" {
		q.Set("fieldSelector", "spec.nodeName="+w.cfg.NodeName)
	}
	if watch {
		q.Set("watch", "1")
		if resourceVersion != "" {
			q.Set("resourceVersion", resourceVersion)
		}
		q.Set("allowWatchBookmarks", "true")
		timeoutSec := int(w.cfg.WatchTimeout.Seconds())
		if timeoutSec < 1 {
			timeoutSec = 1
		}
		q.Set("timeoutSeconds", fmt.Sprintf("%d", timeoutSec))
	}
	return base + "/api/v1/pods?" + q.Encode()
}

func (w *Watcher) newRequest(ctx context.Context, endpoint string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if w.cfg.TokenFile != "" {
		tokBytes, err := os.ReadFile(w.cfg.TokenFile)
		if err != nil {
			return nil, fmt.Errorf("read service account token: %w", err)
		}
		token := strings.TrimSpace(string(tokBytes))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	return req, nil
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

type apiPodList struct {
	Metadata struct {
		ResourceVersion string `json:"resourceVersion"`
	} `json:"metadata"`
	Items []apiPod `json:"items"`
}

type apiWatchEvent struct {
	Type   string          `json:"type"`
	Object json.RawMessage `json:"object"`
}

type apiPod struct {
	Metadata struct {
		UID               string            `json:"uid"`
		Name              string            `json:"name"`
		Namespace         string            `json:"namespace"`
		Labels            map[string]string `json:"labels"`
		CreationTimestamp time.Time         `json:"creationTimestamp"`
	} `json:"metadata"`
	Spec struct {
		PriorityClassName string `json:"priorityClassName"`
		Priority          *int32 `json:"priority"`
		Containers        []struct {
			Resources struct {
				Requests map[string]string `json:"requests"`
			} `json:"resources"`
		} `json:"containers"`
	} `json:"spec"`
	Status struct {
		Phase string `json:"phase"`
	} `json:"status"`
}

func (p apiPod) toPodInfo() PodInfo {
	var prio int32
	if p.Spec.Priority != nil {
		prio = *p.Spec.Priority
	}
	var reqMem uint64
	for _, c := range p.Spec.Containers {
		if raw, ok := c.Resources.Requests["memory"]; ok {
			if b, ok := ParseQuantityBytes(raw); ok {
				reqMem += b
			}
		}
	}
	var labels map[string]string
	if len(p.Metadata.Labels) > 0 {
		labels = make(map[string]string, len(p.Metadata.Labels))
		for k, v := range p.Metadata.Labels {
			labels[k] = v
		}
	}
	return PodInfo{
		UID:                p.Metadata.UID,
		Name:               p.Metadata.Name,
		Namespace:          p.Metadata.Namespace,
		Labels:             labels,
		PriorityClassName:  p.Spec.PriorityClassName,
		Priority:           prio,
		CreationTimestamp:  p.Metadata.CreationTimestamp,
		MemoryRequestBytes: reqMem,
		Phase:              p.Status.Phase,
	}
}
