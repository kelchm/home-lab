package k8s

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kelchm/home-lab/tools/compute-controller/internal/types"
)

func TestParsePrometheusMetric(t *testing.T) {
	sample := `
# HELP tensorfold:requests_running Active requests
# TYPE tensorfold:requests_running gauge
tensorfold:requests_running{model="GLM-5.3-Flash",note="a \"quoted\" } value"} 3
# HELP spark_memguard_effective_available_bytes Effective avail
spark_memguard_effective_available_bytes 107374182400
`
	running, ok, err := ParsePrometheusMetric(sample, "tensorfold:requests_running", "requests_running")
	if err != nil || !ok || running != 3 {
		t.Fatalf("requests_running = (%v, %v, %v), want (3, true, nil)", running, ok, err)
	}

	avail, ok, err := ParsePrometheusMetric(sample, "spark_memguard_effective_available_bytes")
	if err != nil || !ok || int64(avail) != 107374182400 {
		t.Fatalf("effective_available_bytes = (%v, %v, %v), want (107374182400, true, nil)", avail, ok, err)
	}

	if _, ok, err := ParsePrometheusMetric(sample, "nonexistent_metric"); err != nil || ok {
		t.Fatalf("nonexistent = (%v, %v), want (false, nil)", ok, err)
	}

	if _, _, err := ParsePrometheusMetric("requests_running NaN\n", "requests_running"); err == nil {
		t.Fatal("expected NaN sample to return parse error")
	}
}

func TestClientCRUDScalingAndClusterQueue(t *testing.T) {
	var seenAuth string
	var seenPatchBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/apis/compute.home.kelch.io/v1alpha1/namespaces/compute/computereservations":
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"res-1","namespace":"compute"},"spec":{"mode":"quiet","targets":["spark-1"],"ttl":"10m","reason":"test"}}]}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/inference/deployments/glimmer15-mia":
			_ = json.NewDecoder(r.Body).Decode(&seenPatchBody)
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodGet && r.URL.Path == "/apis/leaderworkerset.x-k8s.io/v1/namespaces/inference/leaderworkersets/glm53-native-tp2":
			_, _ = w.Write([]byte(`{"spec":{"replicas":1},"status":{"readyReplicas":1}}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/apis/kueue.x-k8s.io/v1beta2/clusterqueues/spark-exclusive":
			_ = json.NewDecoder(r.Body).Decode(&seenPatchBody)
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/kube-system/pods":
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"spark-memguard-1","namespace":"kube-system"},"spec":{"nodeName":"k8s-prod-spark-1"},"status":{"phase":"Running","podIP":"10.42.1.5"}}]}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/namespaces/compute/pods/gone":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tokFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokFile, []byte("test-sa-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	c := NewClient(ClientConfig{BaseURL: srv.URL, TokenFile: tokFile})
	ctx := context.Background()

	list, err := c.ListReservations(ctx, "compute")
	if err != nil || len(list) != 1 || list[0].Metadata.Name != "res-1" {
		t.Fatalf("ListReservations = (%+v, %v)", list, err)
	}
	if seenAuth != "Bearer test-sa-token" {
		t.Fatalf("Authorization = %q, want Bearer test-sa-token", seenAuth)
	}

	if err := c.ScaleDeployment(ctx, "inference", "glimmer15-mia", 0); err != nil {
		t.Fatalf("ScaleDeployment: %v", err)
	}
	if desired, ready, err := c.GetLeaderWorkerSetReplicas(ctx, "inference", "glm53-native-tp2"); err != nil || desired != 1 || ready != 1 {
		t.Fatalf("GetLeaderWorkerSetReplicas = (%d, %d, %v)", desired, ready, err)
	}
	if err := c.SetClusterQueueStopPolicy(ctx, "spark-exclusive", "Hold"); err != nil {
		t.Fatalf("SetClusterQueueStopPolicy: %v", err)
	}
	if ip, err := c.DiscoverMemguardPodIP(ctx, types.NodeSpark1); err != nil || ip != "10.42.1.5" {
		t.Fatalf("DiscoverMemguardPodIP = (%q, %v)", ip, err)
	}
	if err := c.DeletePod(ctx, "compute", "gone"); err != nil {
		t.Fatalf("DeletePod on 404 should succeed cleanly, got %v", err)
	}
}

func TestHTTPSmokeProbe(t *testing.T) {
	var seenCacheControl string
	var seenMaxTokens int
	var seenTemp float64
	var replyBody string
	var replyStatus int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenCacheControl = r.Header.Get("Cache-Control")
		var req chatCompletionRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		seenMaxTokens = req.MaxTokens
		seenTemp = req.Temperature
		w.WriteHeader(replyStatus)
		_, _ = w.Write([]byte(replyBody))
	}))
	defer srv.Close()

	probe := NewHTTPSmokeProbe(SmokeProbeConfig{
		BaseURLs: map[string]string{types.ModelGLM: srv.URL},
	})
	ctx := context.Background()

	// Valid standard content response.
	replyStatus = http.StatusOK
	replyBody = `{"choices":[{"message":{"content":"OK"}}]}`
	if err := probe.SmokeTest(ctx, types.ModelGLM); err != nil {
		t.Fatalf("expected smoke test pass, got %v", err)
	}
	if seenCacheControl != "no-cache" || seenMaxTokens != 1 || seenTemp != 0 {
		t.Fatalf("unexpected request parameters: cache=%q max_tokens=%d temp=%v", seenCacheControl, seenMaxTokens, seenTemp)
	}

	// Valid reasoning_content response (for thinking models with max_tokens: 1).
	replyBody = `{"choices":[{"message":{"content":"","reasoning_content":"O"}}]}`
	if err := probe.SmokeTest(ctx, types.ModelGLM); err != nil {
		t.Fatalf("expected reasoning_content pass, got %v", err)
	}

	// Empty choice fails.
	replyBody = `{"choices":[{"message":{"content":""}}]}`
	if err := probe.SmokeTest(ctx, types.ModelGLM); err == nil || !strings.Contains(err.Error(), "empty choice") {
		t.Fatalf("expected empty choice failure, got %v", err)
	}

	// Non-200 fails.
	replyStatus = http.StatusServiceUnavailable
	replyBody = `{"error":"loading"}`
	if err := probe.SmokeTest(ctx, types.ModelGLM); err == nil || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("expected HTTP 503 failure, got %v", err)
	}
}

func TestPrometheusScraperEndToEnd(t *testing.T) {
	tfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer read-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("tensorfold:requests_running 2\n"))
	}))
	defer tfSrv.Close()

	mgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("spark_memguard_effective_available_bytes 103079215104\n"))
	}))
	defer mgSrv.Close()

	keyFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(keyFile, []byte("read-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	scraper := NewPrometheusScraper(ScraperConfig{
		ModelMetricsURLs: map[string]string{types.ModelGLM: tfSrv.URL + "/metrics"},
		ModelAPIKeyFiles: map[string]string{types.ModelGLM: keyFile},
		MemguardURLs:     map[string]string{types.TargetSpark1: mgSrv.URL + "/metrics"},
	})

	running, err := scraper.GetInferenceRequestsRunning(context.Background(), types.ModelGLM)
	if err != nil || running != 2 {
		t.Fatalf("GetInferenceRequestsRunning = (%d, %v), want (2, nil)", running, err)
	}
	avail, err := scraper.GetEffectiveAvailableBytes(context.Background(), types.TargetSpark1)
	if err != nil || avail != 103079215104 {
		t.Fatalf("GetEffectiveAvailableBytes = (%d, %v), want (103079215104, nil)", avail, err)
	}
}
