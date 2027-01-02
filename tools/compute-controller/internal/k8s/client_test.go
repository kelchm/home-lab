package k8s

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

func TestClientCRUDScalingSubresourceFinalizerRVAndMemguardReadiness(t *testing.T) {
	var seenAuth string
	var seenDeployScalePath string
	var seenLWSScalePath string
	var seenFinalizerPatch map[string]any
	var seenQueuePatch map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/apis/compute.home.kelch.io/v1alpha1/namespaces/compute/computereservations":
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"res-1","namespace":"compute","resourceVersion":"42"},"spec":{"mode":"quiet","targets":["spark-1"],"ttl":"10m","reason":"test"}}]}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/apis/compute.home.kelch.io/v1alpha1/namespaces/compute/computereservations/res-1":
			_ = json.NewDecoder(r.Body).Decode(&seenFinalizerPatch)
			meta := seenFinalizerPatch["metadata"].(map[string]any)
			if meta["resourceVersion"] == "stale-rv" {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"message":"conflict"}`))
				return
			}
			_, _ = w.Write([]byte(`{"metadata":{"name":"res-1","namespace":"compute","resourceVersion":"43","finalizers":["compute.home.kelch.io/reservation-restore"]}}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/apis/apps/v1/namespaces/inference/deployments/glimmer15-mia/scale":
			seenDeployScalePath = r.URL.Path
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodGet && r.URL.Path == "/apis/leaderworkerset.x-k8s.io/v1/namespaces/inference/leaderworkersets/glm53-native-tp2":
			_, _ = w.Write([]byte(`{"spec":{"replicas":1},"status":{"readyReplicas":1}}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/apis/leaderworkerset.x-k8s.io/v1/namespaces/inference/leaderworkersets/glm53-native-tp2/scale":
			seenLWSScalePath = r.URL.Path
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/apis/kueue.x-k8s.io/v1beta2/clusterqueues/spark-exclusive":
			_ = json.NewDecoder(r.Body).Decode(&seenQueuePatch)
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/compute/pods":
			_, _ = w.Write([]byte(`{"items":[
				{"metadata":{"name":"pending-residual","namespace":"compute","labels":{"kueue.x-k8s.io/queue-name":"spark"}},"spec":{"nodeName":"","nodeSelector":{"lab.kelch.io/pool":"compute"}},"status":{"phase":"Pending"}},
				{"metadata":{"name":"gated-exclusive","namespace":"compute","labels":{"kueue.x-k8s.io/queue-name":"spark-exclusive"}},"spec":{"nodeName":"","schedulingGates":[{"name":"kueue.x-k8s.io/admission"}]},"status":{"phase":"Pending"}}
			]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/kube-system/pods":
			// First two pods on spark-1 are terminating or NotReady; only third is Running + Ready=True + non-terminating.
			// spark-2 has only a NotReady pod and must fail discovery.
			_, _ = w.Write([]byte(`{"items":[
				{"metadata":{"name":"spark-memguard-terminating","namespace":"kube-system","deletionTimestamp":"2027-01-02T12:00:00Z"},"spec":{"nodeName":"k8s-prod-spark-1"},"status":{"phase":"Running","podIP":"10.42.1.1","conditions":[{"type":"Ready","status":"True"}]}},
				{"metadata":{"name":"spark-memguard-notready","namespace":"kube-system"},"spec":{"nodeName":"k8s-prod-spark-1"},"status":{"phase":"Running","podIP":"10.42.1.2","conditions":[{"type":"Ready","status":"False"}]}},
				{"metadata":{"name":"spark-memguard-healthy","namespace":"kube-system"},"spec":{"nodeName":"k8s-prod-spark-1"},"status":{"phase":"Running","podIP":"10.42.1.5","conditions":[{"type":"Ready","status":"True"}]}},
				{"metadata":{"name":"spark-memguard-s2-notready","namespace":"kube-system"},"spec":{"nodeName":"k8s-prod-spark-2"},"status":{"phase":"Running","podIP":"10.42.2.2","conditions":[{"type":"Ready","status":"False"}]}}
			]}`))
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

	// Optimistic concurrency on finalizer patch includes metadata.resourceVersion.
	cr := list[0].DeepCopy()
	cr.AddFinalizer(types.FinalizerName)
	updated, err := c.UpdateReservation(ctx, cr)
	if err != nil || updated.Metadata.ResourceVersion != "43" {
		t.Fatalf("UpdateReservation = (%+v, %v)", updated, err)
	}
	metaPatch := seenFinalizerPatch["metadata"].(map[string]any)
	if metaPatch["resourceVersion"] != "42" {
		t.Fatalf("expected resourceVersion=42 in finalizer merge patch, got %+v", metaPatch)
	}

	// Stale resourceVersion returns 409 Conflict error.
	cr.Metadata.ResourceVersion = "stale-rv"
	if _, err := c.UpdateReservation(ctx, cr); err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("expected 409 conflict on stale finalizer patch, got %v", err)
	}

	// Scaling strictly uses /scale subresources (never parent deployments/leaderworkersets).
	if err := c.ScaleDeployment(ctx, "inference", "glimmer15-mia", 0); err != nil {
		t.Fatalf("ScaleDeployment: %v", err)
	}
	if seenDeployScalePath != "/apis/apps/v1/namespaces/inference/deployments/glimmer15-mia/scale" {
		t.Fatalf("ScaleDeployment hit %q, want /scale subresource", seenDeployScalePath)
	}
	if desired, ready, err := c.GetLeaderWorkerSetReplicas(ctx, "inference", "glm53-native-tp2"); err != nil || desired != 1 || ready != 1 {
		t.Fatalf("GetLeaderWorkerSetReplicas = (%d, %d, %v)", desired, ready, err)
	}
	if err := c.ScaleLeaderWorkerSet(ctx, "inference", "glm53-native-tp2", 0); err != nil {
		t.Fatalf("ScaleLeaderWorkerSet: %v", err)
	}
	if seenLWSScalePath != "/apis/leaderworkerset.x-k8s.io/v1/namespaces/inference/leaderworkersets/glm53-native-tp2/scale" {
		t.Fatalf("ScaleLeaderWorkerSet hit %q, want /scale subresource", seenLWSScalePath)
	}

	if err := c.SetClusterQueueStopPolicy(ctx, "spark-exclusive", "HoldAndDrain"); err != nil {
		t.Fatalf("SetClusterQueueStopPolicy: %v", err)
	}
	if seenQueuePatch["spec"].(map[string]any)["stopPolicy"] != "HoldAndDrain" {
		t.Fatalf("unexpected queue patch: %+v", seenQueuePatch)
	}

	// ListPodsOnNodes with nil nodeNames includes Pending unassigned pods and SchedulingGates.
	allPods, err := c.ListPodsOnNodes(ctx, []string{"compute"}, nil)
	if err != nil || len(allPods) != 2 {
		t.Fatalf("ListPodsOnNodes(nil) = (%+v, %v), want 2 pods", allPods, err)
	}
	if allPods[0].NodeName != "" || allPods[0].HasSchedulingGates || allPods[0].NodeSelector["lab.kelch.io/pool"] != "compute" {
		t.Fatalf("unexpected pending-residual pod summary: %+v", allPods[0])
	}
	if !allPods[1].HasSchedulingGates || len(allPods[1].SchedulingGates) != 1 || allPods[1].SchedulingGates[0] != "kueue.x-k8s.io/admission" {
		t.Fatalf("expected gated-exclusive SchedulingGates=[kueue.x-k8s.io/admission]: %+v", allPods[1])
	}

	// DiscoverMemguardPodIP skips terminating and NotReady pods, returning only the healthy Ready=True pod.
	if ip, err := c.DiscoverMemguardPodIP(ctx, types.NodeSpark1); err != nil || ip != "10.42.1.5" {
		t.Fatalf("DiscoverMemguardPodIP(spark-1) = (%q, %v), want (10.42.1.5, nil)", ip, err)
	}
	if _, err := c.DiscoverMemguardPodIP(ctx, types.NodeSpark2); err == nil {
		t.Fatal("DiscoverMemguardPodIP(spark-2) should reject NotReady pod")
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
	if probe.timeout != DefaultSmokeProbeTimeout || probe.client.Timeout != 15*time.Second {
		t.Fatalf("default probe timeout = (%s, %s), want 15s", probe.timeout, probe.client.Timeout)
	}
	ctx := context.Background()

	// Valid standard content response with max_tokens=16.
	replyStatus = http.StatusOK
	replyBody = `{"choices":[{"message":{"content":"OK"}}]}`
	if err := probe.SmokeTest(ctx, types.ModelGLM); err != nil {
		t.Fatalf("expected smoke test pass, got %v", err)
	}
	if seenCacheControl != "no-cache" || seenMaxTokens != 16 || seenTemp != 0 {
		t.Fatalf("unexpected request parameters: cache=%q max_tokens=%d temp=%v", seenCacheControl, seenMaxTokens, seenTemp)
	}

	// Whitespace/control-token choice passes when usage.completion_tokens > 0.
	replyBody = `{"choices":[{"message":{"content":"\n"}}],"usage":{"completion_tokens":1}}`
	if err := probe.SmokeTest(ctx, types.ModelGLM); err != nil {
		t.Fatalf("expected whitespace choice with completion_tokens=1 to pass, got %v", err)
	}

	// Valid reasoning_content response.
	replyBody = `{"choices":[{"message":{"content":"","reasoning_content":"O"}}]}`
	if err := probe.SmokeTest(ctx, types.ModelGLM); err != nil {
		t.Fatalf("expected reasoning_content pass, got %v", err)
	}

	// Empty choice with zero completion tokens fails.
	replyBody = `{"choices":[{"message":{"content":""}}],"usage":{"completion_tokens":0}}`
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

func TestPrometheusScraperFreshnessAndAuth(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 30, 0, time.UTC)

	tfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer read-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("tensorfold:requests_running 2\n"))
	}))
	defer tfSrv.Close()

	var mgBody string
	mgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(mgBody))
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
		NowFunc:          func() time.Time { return now },
	})

	running, err := scraper.GetInferenceRequestsRunning(context.Background(), types.ModelGLM)
	if err != nil || running != 2 {
		t.Fatalf("GetInferenceRequestsRunning = (%d, %v), want (2, nil)", running, err)
	}

	// Fresh sample (5s old <= 15s default) succeeds.
	freshTs := float64(now.Add(-5*time.Second).UnixNano()) / 1e9
	mgBody = fmt.Sprintf("spark_memguard_effective_available_bytes 103079215104\nspark_memguard_last_tick_timestamp_seconds %.3f\n", freshTs)
	avail, err := scraper.GetEffectiveAvailableBytes(context.Background(), types.TargetSpark1)
	if err != nil || avail != 103079215104 {
		t.Fatalf("fresh GetEffectiveAvailableBytes = (%d, %v), want (103079215104, nil)", avail, err)
	}

	// Stale sample (20s old > 15s default) is rejected.
	staleTs := float64(now.Add(-20*time.Second).UnixNano()) / 1e9
	mgBody = fmt.Sprintf("spark_memguard_effective_available_bytes 103079215104\nspark_memguard_last_tick_timestamp_seconds %.3f\n", staleTs)
	if _, err := scraper.GetEffectiveAvailableBytes(context.Background(), types.TargetSpark1); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("expected stale memguard sample rejected, got %v", err)
	}

	// Missing last_tick_timestamp_seconds is rejected.
	mgBody = "spark_memguard_effective_available_bytes 103079215104\n"
	if _, err := scraper.GetEffectiveAvailableBytes(context.Background(), types.TargetSpark1); err == nil || !strings.Contains(err.Error(), "last_tick_timestamp_seconds") {
		t.Fatalf("expected missing last_tick_timestamp_seconds rejected, got %v", err)
	}

	// Zero last_tick_timestamp_seconds is rejected.
	mgBody = "spark_memguard_effective_available_bytes 103079215104\nspark_memguard_last_tick_timestamp_seconds 0\n"
	if _, err := scraper.GetEffectiveAvailableBytes(context.Background(), types.TargetSpark1); err == nil {
		t.Fatal("expected zero last_tick_timestamp_seconds rejected")
	}
}
