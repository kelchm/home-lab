package k8s

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kelchm/home-lab/tools/compute-controller/internal/reconciler"
	"github.com/kelchm/home-lab/tools/compute-controller/internal/types"
)

const (
	defaultTokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	defaultCAFile    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
)

// ClientConfig configures the zero-dependency Kubernetes REST client.
type ClientConfig struct {
	BaseURL    string
	TokenFile  string
	HTTPClient *http.Client
}

// Client talks directly to the Kubernetes apiserver via stdlib net/http.
type Client struct {
	baseURL    string
	tokenFile  string
	httpClient *http.Client
}

// NewInClusterClient builds a Client using the pod's mounted ServiceAccount token and CA bundle.
func NewInClusterClient() (*Client, error) {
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

	return NewClient(ClientConfig{
		BaseURL:    "https://" + net.JoinHostPort(host, port),
		TokenFile:  defaultTokenFile,
		HTTPClient: &http.Client{Transport: transport, Timeout: 30 * time.Second},
	}), nil
}

// NewClient creates a Client from an explicit configuration (used in tests).
func NewClient(cfg ClientConfig) *Client {
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{
		baseURL:    strings.TrimRight(cfg.BaseURL, "/"),
		tokenFile:  cfg.TokenFile,
		httpClient: hc,
	}
}

// ListReservations lists ComputeReservations in namespace.
func (c *Client) ListReservations(ctx context.Context, namespace string) ([]types.ComputeReservation, error) {
	path := fmt.Sprintf("/apis/%s/%s/namespaces/%s/%s",
		types.APIGroup, types.APIVersion, url.PathEscape(namespace), types.ResourcePlural)
	var list types.ComputeReservationList
	if err := c.doJSON(ctx, http.MethodGet, path, "", nil, &list); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// UpdateReservation patches metadata.finalizers on a ComputeReservation with
// optimistic concurrency via metadata.resourceVersion when present.
func (c *Client) UpdateReservation(ctx context.Context, cr *types.ComputeReservation) (*types.ComputeReservation, error) {
	ns := cr.Metadata.Namespace
	if ns == "" {
		return nil, errors.New("ComputeReservation metadata.namespace is required")
	}
	path := fmt.Sprintf("/apis/%s/%s/namespaces/%s/%s/%s",
		types.APIGroup, types.APIVersion, url.PathEscape(ns), types.ResourcePlural, url.PathEscape(cr.Metadata.Name))
	finalizers := cr.Metadata.Finalizers
	if finalizers == nil {
		finalizers = []string{}
	}
	meta := map[string]any{
		"finalizers": finalizers,
	}
	if cr.Metadata.ResourceVersion != "" {
		meta["resourceVersion"] = cr.Metadata.ResourceVersion
	}
	patch := map[string]any{
		"metadata": meta,
	}
	var out types.ComputeReservation
	if err := c.doJSON(ctx, http.MethodPatch, path, "application/merge-patch+json", patch, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateReservationStatus updates the /status subresource on a ComputeReservation.
func (c *Client) UpdateReservationStatus(ctx context.Context, cr *types.ComputeReservation) (*types.ComputeReservation, error) {
	ns := cr.Metadata.Namespace
	if ns == "" {
		return nil, errors.New("ComputeReservation metadata.namespace is required")
	}
	path := fmt.Sprintf("/apis/%s/%s/namespaces/%s/%s/%s/status",
		types.APIGroup, types.APIVersion, url.PathEscape(ns), types.ResourcePlural, url.PathEscape(cr.Metadata.Name))
	payload := *cr
	if payload.APIVersion == "" {
		payload.APIVersion = types.APIGroup + "/" + types.APIVersion
	}
	if payload.Kind == "" {
		payload.Kind = types.ResourceKind
	}
	var out types.ComputeReservation
	if err := c.doJSON(ctx, http.MethodPut, path, "application/json", &payload, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

type workloadScaleObject struct {
	Spec struct {
		Replicas *int32 `json:"replicas"`
	} `json:"spec"`
	Status struct {
		ReadyReplicas int32 `json:"readyReplicas"`
	} `json:"status"`
}

// GetDeploymentReplicas reads desired and ready replicas for apps/v1 Deployment.
func (c *Client) GetDeploymentReplicas(ctx context.Context, namespace, name string) (int32, int32, error) {
	path := fmt.Sprintf("/apis/apps/v1/namespaces/%s/deployments/%s", url.PathEscape(namespace), url.PathEscape(name))
	var obj workloadScaleObject
	if err := c.doJSON(ctx, http.MethodGet, path, "", nil, &obj); err != nil {
		return 0, 0, err
	}
	desired := int32(1)
	if obj.Spec.Replicas != nil {
		desired = *obj.Spec.Replicas
	}
	return desired, obj.Status.ReadyReplicas, nil
}

// ScaleDeployment patches the /scale subresource on an apps/v1 Deployment.
func (c *Client) ScaleDeployment(ctx context.Context, namespace, name string, replicas int32) error {
	path := fmt.Sprintf("/apis/apps/v1/namespaces/%s/deployments/%s/scale", url.PathEscape(namespace), url.PathEscape(name))
	patch := map[string]any{
		"spec": map[string]any{
			"replicas": replicas,
		},
	}
	return c.doJSON(ctx, http.MethodPatch, path, "application/merge-patch+json", patch, nil)
}

// GetLeaderWorkerSetReplicas reads desired and ready replicas for leaderworkerset.x-k8s.io/v1 LeaderWorkerSet.
func (c *Client) GetLeaderWorkerSetReplicas(ctx context.Context, namespace, name string) (int32, int32, error) {
	path := fmt.Sprintf("/apis/leaderworkerset.x-k8s.io/v1/namespaces/%s/leaderworkersets/%s", url.PathEscape(namespace), url.PathEscape(name))
	var obj workloadScaleObject
	if err := c.doJSON(ctx, http.MethodGet, path, "", nil, &obj); err != nil {
		return 0, 0, err
	}
	desired := int32(1)
	if obj.Spec.Replicas != nil {
		desired = *obj.Spec.Replicas
	}
	return desired, obj.Status.ReadyReplicas, nil
}

// ScaleLeaderWorkerSet patches the /scale subresource on a LeaderWorkerSet.
func (c *Client) ScaleLeaderWorkerSet(ctx context.Context, namespace, name string, replicas int32) error {
	path := fmt.Sprintf("/apis/leaderworkerset.x-k8s.io/v1/namespaces/%s/leaderworkersets/%s/scale", url.PathEscape(namespace), url.PathEscape(name))
	patch := map[string]any{
		"spec": map[string]any{
			"replicas": replicas,
		},
	}
	return c.doJSON(ctx, http.MethodPatch, path, "application/merge-patch+json", patch, nil)
}

type apiContainer struct {
	Resources struct {
		Limits   map[string]json.RawMessage `json:"limits"`
		Requests map[string]json.RawMessage `json:"requests"`
	} `json:"resources"`
}

type apiToleration struct {
	Key      string `json:"key"`
	Operator string `json:"operator"`
	Value    string `json:"value"`
	Effect   string `json:"effect"`
}

type apiPodList struct {
	Items []struct {
		Metadata struct {
			Name              string            `json:"name"`
			Namespace         string            `json:"namespace"`
			Labels            map[string]string `json:"labels"`
			DeletionTimestamp *time.Time        `json:"deletionTimestamp"`
		} `json:"metadata"`
		Spec struct {
			NodeName           string            `json:"nodeName"`
			ServiceAccountName string            `json:"serviceAccountName"`
			RuntimeClassName   string            `json:"runtimeClassName"`
			NodeSelector       map[string]string `json:"nodeSelector"`
			SchedulingGates    []struct {
				Name string `json:"name"`
			} `json:"schedulingGates"`
			Containers     []apiContainer  `json:"containers"`
			InitContainers []apiContainer  `json:"initContainers"`
			Tolerations    []apiToleration `json:"tolerations"`
			Affinity       *struct {
				NodeAffinity *struct {
					RequiredDuringSchedulingIgnoredDuringExecution *struct {
						NodeSelectorTerms []struct {
							MatchExpressions []struct {
								Key      string   `json:"key"`
								Operator string   `json:"operator"`
								Values   []string `json:"values"`
							} `json:"matchExpressions"`
						} `json:"nodeSelectorTerms"`
					} `json:"requiredDuringSchedulingIgnoredDuringExecution"`
				} `json:"nodeAffinity"`
			} `json:"affinity"`
		} `json:"spec"`
		Status struct {
			Phase      string `json:"phase"`
			PodIP      string `json:"podIP"`
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
		} `json:"status"`
	} `json:"items"`
}

func podRequestsGPU(containers, initContainers []apiContainer) bool {
	for _, c := range containers {
		if containerRequestsGPU(c) {
			return true
		}
	}
	for _, c := range initContainers {
		if containerRequestsGPU(c) {
			return true
		}
	}
	return false
}

func containerRequestsGPU(c apiContainer) bool {
	return rawQuantityAtLeastOne(c.Resources.Limits["nvidia.com/gpu"]) ||
		rawQuantityAtLeastOne(c.Resources.Requests["nvidia.com/gpu"])
}

func rawQuantityAtLeastOne(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return parseQuantityAtLeastOne(s)
	}
	var n float64
	if err := json.Unmarshal(raw, &n); err == nil {
		return !math.IsNaN(n) && !math.IsInf(n, 0) && n >= 1
	}
	return false
}

func parseQuantityAtLeastOne(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	mult := 1.0
	switch {
	case strings.HasSuffix(s, "Ki"):
		mult = 1024
		s = s[:len(s)-2]
	case strings.HasSuffix(s, "Mi"):
		mult = 1024 * 1024
		s = s[:len(s)-2]
	case strings.HasSuffix(s, "Gi"):
		mult = 1024 * 1024 * 1024
		s = s[:len(s)-2]
	case strings.HasSuffix(s, "Ti"):
		mult = 1024 * 1024 * 1024 * 1024
		s = s[:len(s)-2]
	case strings.HasSuffix(s, "Pi"):
		mult = 1024 * 1024 * 1024 * 1024 * 1024
		s = s[:len(s)-2]
	case strings.HasSuffix(s, "Ei"):
		mult = 1024 * 1024 * 1024 * 1024 * 1024 * 1024
		s = s[:len(s)-2]
	case strings.HasSuffix(s, "m"):
		s = s[:len(s)-1]
		v, err := strconv.ParseFloat(s, 64)
		return err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 1000
	case strings.HasSuffix(s, "k"):
		mult = 1e3
		s = s[:len(s)-1]
	case strings.HasSuffix(s, "M"):
		mult = 1e6
		s = s[:len(s)-1]
	case strings.HasSuffix(s, "G"):
		mult = 1e9
		s = s[:len(s)-1]
	case strings.HasSuffix(s, "T"):
		mult = 1e12
		s = s[:len(s)-1]
	case strings.HasSuffix(s, "P"):
		mult = 1e15
		s = s[:len(s)-1]
	case strings.HasSuffix(s, "E"):
		mult = 1e18
		s = s[:len(s)-1]
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return false
	}
	return v*mult >= 1
}

// toleratesSparkGPU matches compute-pod-guardrails toleration rules:
// NoSchedule or empty effect with Exists on empty key or nvidia.com/gpu,
// or Equal (the default operator) on nvidia.com/gpu with empty value.
func toleratesSparkGPU(tolerations []apiToleration) bool {
	for _, t := range tolerations {
		if t.Effect != "" && t.Effect != "NoSchedule" {
			continue
		}
		op := t.Operator
		if op == "" {
			op = "Equal"
		}
		if op == "Exists" && (t.Key == "" || t.Key == "nvidia.com/gpu") {
			return true
		}
		if op == "Equal" && t.Key == "nvidia.com/gpu" && t.Value == "" {
			return true
		}
	}
	return false
}

// ListPodsOnNodes lists pods in namespaces; when nodeNames is non-empty, only
// pods scheduled onto a listed node are returned. Pass nil/empty nodeNames to
// include Pending unassigned pods (spec.nodeName == "").
func (c *Client) ListPodsOnNodes(ctx context.Context, namespaces []string, nodeNames []string) ([]reconciler.PodSummary, error) {
	var results []reconciler.PodSummary
	for _, ns := range namespaces {
		path := fmt.Sprintf("/api/v1/namespaces/%s/pods", url.PathEscape(ns))
		var list apiPodList
		if err := c.doJSON(ctx, http.MethodGet, path, "", nil, &list); err != nil {
			return nil, err
		}
		for _, item := range list.Items {
			if len(nodeNames) > 0 && !slices.Contains(nodeNames, item.Spec.NodeName) {
				continue
			}
			var gateNames []string
			if len(item.Spec.SchedulingGates) > 0 {
				gateNames = make([]string, 0, len(item.Spec.SchedulingGates))
				for _, g := range item.Spec.SchedulingGates {
					if g.Name != "" {
						gateNames = append(gateNames, g.Name)
					}
				}
			}
			var affinityTerms []reconciler.NodeSelectorTerm
			var affinityTargetsSpark bool
			if item.Spec.Affinity != nil &&
				item.Spec.Affinity.NodeAffinity != nil &&
				item.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
				rawTerms := item.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
				if len(rawTerms) > 0 {
					affinityTerms = make([]reconciler.NodeSelectorTerm, 0, len(rawTerms))
					for _, t := range rawTerms {
						exprs := make([]reconciler.NodeSelectorRequirement, 0, len(t.MatchExpressions))
						for _, e := range t.MatchExpressions {
							exprs = append(exprs, reconciler.NodeSelectorRequirement{
								Key:      e.Key,
								Operator: e.Operator,
								Values:   slices.Clone(e.Values),
							})
						}
						affinityTerms = append(affinityTerms, reconciler.NodeSelectorTerm{
							MatchExpressions: exprs,
						})
					}
					_, affinityTargetsSpark = reconciler.EvalRequiredNodeAffinity(affinityTerms, nil)
				}
			}
			results = append(results, reconciler.PodSummary{
				Namespace:                        item.Metadata.Namespace,
				Name:                             item.Metadata.Name,
				NodeName:                         item.Spec.NodeName,
				ServiceAccountName:               item.Spec.ServiceAccountName,
				RuntimeClassName:                 item.Spec.RuntimeClassName,
				NodeSelector:                     item.Spec.NodeSelector,
				Phase:                            item.Status.Phase,
				Labels:                           item.Metadata.Labels,
				DeletionTimestamp:                item.Metadata.DeletionTimestamp,
				HasSchedulingGates:               len(item.Spec.SchedulingGates) > 0,
				SchedulingGates:                  gateNames,
				RequestsGPU:                      podRequestsGPU(item.Spec.Containers, item.Spec.InitContainers),
				ToleratesSparkGPU:                toleratesSparkGPU(item.Spec.Tolerations),
				RequiredNodeAffinityTargetsSpark: affinityTargetsSpark,
				RequiredNodeAffinityTerms:        affinityTerms,
			})
		}
	}
	return results, nil
}

// DiscoverMemguardPodIP finds a Running, Ready=True, non-terminating
// spark-memguard pod IP on nodeName in kube-system.
func (c *Client) DiscoverMemguardPodIP(ctx context.Context, nodeName string) (string, error) {
	q := url.Values{}
	q.Set("labelSelector", "app.kubernetes.io/name=spark-memguard")
	path := "/api/v1/namespaces/kube-system/pods?" + q.Encode()
	var list apiPodList
	if err := c.doJSON(ctx, http.MethodGet, path, "", nil, &list); err != nil {
		return "", err
	}
	for _, item := range list.Items {
		if item.Spec.NodeName != nodeName {
			continue
		}
		if item.Metadata.DeletionTimestamp != nil {
			continue
		}
		if item.Status.Phase != "Running" || item.Status.PodIP == "" {
			continue
		}
		ready := false
		for _, cond := range item.Status.Conditions {
			if cond.Type == "Ready" && cond.Status == "True" {
				ready = true
				break
			}
		}
		if !ready {
			continue
		}
		return item.Status.PodIP, nil
	}
	return "", fmt.Errorf("no running, ready, non-terminating spark-memguard pod found on node %s", nodeName)
}

// DeletePod deletes a pod, treating 404 NotFound as already deleted.
func (c *Client) DeletePod(ctx context.Context, namespace, name string) error {
	path := fmt.Sprintf("/api/v1/namespaces/%s/pods/%s", url.PathEscape(namespace), url.PathEscape(name))
	err := c.doJSON(ctx, http.MethodDelete, path, "", nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

type apiClusterQueue struct {
	Spec struct {
		StopPolicy string `json:"stopPolicy"`
	} `json:"spec"`
}

// GetClusterQueueStopPolicy reads spec.stopPolicy on a Kueue v1beta2 ClusterQueue.
func (c *Client) GetClusterQueueStopPolicy(ctx context.Context, name string) (string, error) {
	path := fmt.Sprintf("/apis/kueue.x-k8s.io/v1beta2/clusterqueues/%s", url.PathEscape(name))
	var cq apiClusterQueue
	if err := c.doJSON(ctx, http.MethodGet, path, "", nil, &cq); err != nil {
		return "", err
	}
	if cq.Spec.StopPolicy == "" {
		return reconciler.StopPolicyNone, nil
	}
	return cq.Spec.StopPolicy, nil
}

// SetClusterQueueStopPolicy patches spec.stopPolicy on a Kueue v1beta2 ClusterQueue.
func (c *Client) SetClusterQueueStopPolicy(ctx context.Context, name string, stopPolicy string) error {
	path := fmt.Sprintf("/apis/kueue.x-k8s.io/v1beta2/clusterqueues/%s", url.PathEscape(name))
	patch := map[string]any{
		"spec": map[string]any{
			"stopPolicy": stopPolicy,
		},
	}
	return c.doJSON(ctx, http.MethodPatch, path, "application/merge-patch+json", patch, nil)
}

// ErrNotFound is returned when the Kubernetes API replies with 404.
var ErrNotFound = errors.New("kubernetes resource not found")

func (c *Client) doJSON(ctx context.Context, method, path, contentType string, reqBody any, respOut any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal request body: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.tokenFile != "" {
		tokBytes, err := os.ReadFile(c.tokenFile)
		if err != nil {
			return fmt.Errorf("read service account token: %w", err)
		}
		if token := strings.TrimSpace(string(tokBytes)); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("%s %s failed with status %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	if respOut == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(respOut); err != nil {
		return fmt.Errorf("decode %s %s response: %w", method, path, err)
	}
	return nil
}
