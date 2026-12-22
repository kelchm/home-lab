# AI/MCP reliability and containment

This runbook records the baseline behind issues #294 and #295, the allowed
dependency graph, and the post-deploy checks for the reliability and network
policy changes.

MetaMCP and MarkItDown were retired in September 2026. MCPHub is the remaining gateway; its configuration and client access model are described in the [MCPHub guide](../../kubernetes/apps/ai/mcphub/README.md).

## Allowed dependency matrix

| Source | Allowed destination | Ports | Reason |
| --- | --- | --- | --- |
| All AI workloads | CoreDNS pods | UDP/TCP 53 | Cluster DNS |
| MCPHub | Nine exact MCP pod identities | Each backend's MCP port | Tool aggregation |
| MCPHub | `mcphub-db` CNPG pods in `ai` | TCP 5432 | OAuth clients/tokens, Better Auth sessions, and synced config |
| MCPHub | `traefik-services` Service in `network` | TCP 8443 | Kanidm OIDC discovery and token exchange (`auth.home.kelch.io`) |
| Grafana MCP | Grafana pods in `observability` | TCP 3000 | Read-only Grafana API |
| LEMON manuals MCP | `lemon-website` pods in `lemon-manuals` | TCP 8080 | Self-hosted manual page retrieval |
| Kubernetes/Flux MCP | Cilium `kube-apiserver` entity | API server ports | Read-only cluster APIs |
| Grafana functional probe | Admin Traefik pods in `network` | TCP 8443 (Service 443) | HTTPS gateway, scoped bearer auth, tool call and session cleanup |
| Weather, news, and parts MCPs | Public IPv4 only | TCP 80/443 | Untrusted web/API fetches |
| X Search MCP | `auth.x.ai`, `api.x.ai`, `cli-chat-proxy.grok.com` (FQDN) | TCP 443 | X Subscription OAuth, xAI Responses API (`x_search`), and billing status |

The public-egress rule explicitly excludes pod/Service space, all RFC 1918
space, loopback, link-local, CGNAT, benchmarking, documentation, multicast, and
reserved IPv4 ranges. IPv6 is disabled in Cilium; equivalent exclusions must be
added before enabling it.

MCPHub egress names the exact backend pod identities and ports; each backend's ingress policy admits MCPHub only on that server's MCP port. Cilium requires both policies to allow a connection. When adding a backend, update MCPHub's settings and egress policy together with the backend ingress policy.

## Functional checks

The `grafana-mcp-functional-probe` CronJob runs every five minutes through `https://mcphub.home.kelch.io/mcp/homelab-read`, following the admin gateway's HTTPS route into MCPHub. It initializes MCP, calls `grafana-list_datasources` (which must reach Grafana), validates the datasource list and deletes the MCP session when one was issued. Its own SOPS Secret supplies a dedicated system bearer key scoped to `homelab-read`; a key-specific tool policy permits only Grafana's `list_datasources`. It cannot reach the Grafana MCP backend directly. A TCP-only success cannot satisfy the check. Session-lifetime policy is intentionally outside this probe.

Changing MCPHub's settings Secret triggers Stakater Reloader and a single-pod `Recreate` rollout; clients briefly lose their in-memory sessions and must reconnect. The new key and tool policy leave existing principals and groups unchanged. After rollout, wait for the next scheduled probe to succeed and confirm existing clients can still list their normal tools. The new key and in-cluster gateway policy need this post-merge acceptance; a workstation check cannot prove pod egress.

### Merge window and alert timing

Flux applies the probe CronJob/Secret and the MCPHub settings through separate Kustomizations; MCPHub depends on grafana-mcp, but the CronJob scheduler does not wait for the new gateway key to load. After the settings Secret changes, Stakater Reloader asynchronously restarts MCPHub using its single-pod `Recreate` strategy. There is no guaranteed restart duration or ordering relative to a probe run. Merge just after a successful scheduled run if practical, leaving almost five minutes before the next run at wall-clock minutes :00, :05, :10, and so on.

- **Stale success, critical (`GrafanaMCPFunctionalProbeFailed`):** the two-minute `for` timer starts when vmalert first observes a `lastSuccessfulTime` older than twelve minutes (two consecutive missed or failed five-minute runs plus the 120-second Job retry deadline). A single transient `503` during a brief single-replica `Recreate` restart does not page on its own as long as the next scheduled run succeeds, even if it uses its retry. With uninterrupted evaluation across the twelve-minute threshold, firing is just over fourteen minutes after the last success. If a newly loaded rule or newly observed series is already stale, firing can instead begin about two minutes after that first observation, regardless of how old the success is. A timer already pending before merge retains its elapsed time; merge does not grant a fresh two-minute hold. A fresh success resets the alert. If the CronJob is recreated and has no prior `lastSuccessfulTime`, `GrafanaMCPFunctionalProbeMissing` (`warning`) covers the absence instead.
- **Missing success metric, warning (`GrafanaMCPFunctionalProbeMissing`):** twelve continuous minutes without a last-success series fires the missing alert.

These times precede scrape/evaluation and notification delays; the metrics evaluator runs every 30 seconds and Alertmanager normally waits 30 seconds before a group's first notification. Timers already pending before merge do not acquire a new grace period.

For the quickest diagnosis, compare the probe Job's logs and start time with MCPHub's pod replacement/readiness and the CronJob's `lastSuccessfulTime`. A single 502/503 during a replacement gap followed by a successful scheduled run recovers before the twelve-minute stale-success threshold; a repeated failure after the replacement pod is Ready needs investigation: 401/403 suggests key loading or tool authorization, 404 suggests the route/tool name, and DNS/TLS/timeouts suggest name resolution or the network path. Read Job events for scheduling or missing-Secret failures. Confirm existing clients reconnect and still list their normal tools. Do not infer recovery merely from the gateway pod being Ready: the functional check must succeed.

Read-only commands for that window (add the explicit main-checkout `--kubeconfig` path when running from a T3 worktree). Prefer the newest retained Job with failed pods and no success, falling back to the newest probe Job when none matches, so a later recovery does not hide the failed Job's logs:

```sh
kubectl -n ai get pods -l app.kubernetes.io/name=mcphub -o wide
kubectl -n ai get cronjob grafana-mcp-functional-probe -o yaml
kubectl -n ai get jobs --sort-by=.metadata.creationTimestamp
PROBE_JOB=$(kubectl -n ai get jobs -o json | jq -r '
  [.items[] | select(any(.metadata.ownerReferences[]?;
    .kind == "CronJob" and .name == "grafana-mcp-functional-probe"))]
  | map(select((.status.failed // 0) > 0 and (.status.succeeded // 0) == 0)) as $failed
  | (if ($failed | length) > 0 then $failed else . end)
  | max_by(.metadata.creationTimestamp) | .metadata.name // empty')
if [ -n "$PROBE_JOB" ]; then
  kubectl -n ai logs "job/$PROBE_JOB" --all-containers=true --prefix=true
  kubectl -n ai describe job "$PROBE_JOB"
else
  printf '%s\n' 'No retained functional-probe Job was found.'
fi
```

After rollout, an optional manual check follows the existing procedure:

```sh
kubectl -n ai wait --for=condition=available deployment/mcphub deployment/grafana-mcp --timeout=5m
kubectl -n ai create job --from=cronjob/grafana-mcp-functional-probe grafana-mcp-manual-probe
kubectl -n ai wait --for=condition=complete job/grafana-mcp-manual-probe --timeout=2m
kubectl -n ai logs job/grafana-mcp-manual-probe
```

## Connectivity test matrix

Use a disposable pod carrying the same label as a public-fetch workload. A
successful connection to any negative target is a policy failure.

```sh
kubectl -n ai run ai-egress-test --rm -i --restart=Never \
  --image=docker.io/curlimages/curl:8.16.0 \
  --labels=app.kubernetes.io/name=open-meteo-mcp -- \
  sh -eu -c '
    curl -fsSI --connect-timeout 5 https://example.com >/dev/null
    ! nc -z -w 3 10.43.0.1 443
    ! nc -z -w 3 10.32.30.8 6443
    ! nc -z -w 3 10.32.25.5 2049
  '
```

| Test | Expected |
| --- | --- |
| Public HTTPS (`example.com`) | Allowed |
| Unrelated ClusterIP (`10.43.0.1`) | Blocked |
| Node/management API VIP (`10.32.30.8`) | Blocked |
| Storage/NAS address (`10.32.25.5`) | Blocked |
| Scheduled Grafana MCP tool call | Allowed |
| MCPHub to each configured backend | Allowed |
| Kubernetes/Flux MCP read calls | Allowed |

Remove a manual probe Job after reviewing it:

```sh
kubectl -n ai delete job grafana-mcp-manual-probe
```

### X Search rollout check

`x-search-mcp` starts Ready (`/healthz` returns 200) and lists `x-search-x_search`, `x-search-x_read_thread`, and `x-search-x_search_result` through MCPHub before OAuth credentials exist. After Flux reconciles `x-search-mcp` and `mcphub`, confirm `kubectl exec -n ai deploy/x-search-mcp -- x-search-mcp status` reports valid credentials. Run the interactive device login (`kubectl exec -it -n ai deploy/x-search-mcp -- x-search-mcp login`) if credentials are missing or expired.

Use an authorized principal on `https://mcphub.home.kelch.io/mcp/research`. Run a `quick` search and check that it returns citations and usage counters (`x_search_calls` and `x_posts_fetched`). Run a `deep` search and, if it hands off after 45 seconds, poll `x-search-x_search_result` with the returned `job_id` until it finishes. The Deployment uses one replica and `Recreate` because search jobs live in pod memory and are lost when the pod restarts.

Upstream SSE streaming is enabled by default. If the terminal SSE response omits citations or usage, set `X_SEARCH_MCP_STREAM: "false"` in the HelmRelease to restore upstream JSON responses on the next rollout, then repeat the checks.

### MCPHub database and OAuth cutover

`kubernetes/apps/ai/mcphub/ks.yaml` splits the prerequisites into a readiness-gated `mcphub-deps` `Kustomization` (`./kubernetes/apps/ai/mcphub/deps`) so `mcphub`'s `Recreate` rollout does not terminate the live file-mode pod while `mcphub-db-app` or `mcphub-kanidm-oauth2-credentials` are still provisioning. Flux waits for `Cluster/mcphub-db` (`Ready=True` with `readyInstances == spec.instances`) and `KanidmOAuth2Client/mcphub` (`SecretInitialized=True`, `RedirectUrlUpdated=True`, `ScopeMapUpdated=True`) before reconciling `Kustomization/mcphub`.

When switching MCPHub from file mode (`USE_DB=false`) to PostgreSQL (`USE_DB=true`), MCPHub's startup migrator (`initializeDatabaseMode` + `MCPHUB_SETTINGS_SYNC=prune`) seeds `users`, `system_config`, `bearer_keys`, `servers`, and `groups` into `mcphub-db`. While `servers.id` preserves Grafana's declared UUID, `groups.id` and `bearer_keys.id` receive new UUIDs in PostgreSQL, and MCPHub 1.3.15+ reconciles `systemConfig.toolPolicies` verbatim from `/tmp/mcp_settings.json` on every startup. That leaves `system_config."toolPolicies"` pointing at the old file-mode IDs. Because MCPHub's `toolPolicy` evaluator filters allow rules by `keyId` and permits requests when no allow rule matches, `grafana-mcp-functional-probe` temporarily **loses its single-tool restriction** (falling back to all `homelab-read` tools) until remapped, even though `probe.py` still passes.

Immediately after the cutover pod seeds `mcphub-db`, remap `system_config."toolPolicies"` inside a guarded transaction (using the local `postgres` peer role against the `mcphub` database, failing closed if the expected group, key, or policy count differs from 1), record the printed live `groupId` and `keyId`, and verify the manual probe. Because `SystemConfigDaoDbImpl.get()` reads `system_config` from PostgreSQL on each request, the remap takes effect immediately without restarting `deploy/mcphub` — do **not** restart `deploy/mcphub` before updating `secret.sops.yaml`, or `MCPHUB_SETTINGS_SYNC=prune` will overwrite `system_config."toolPolicies"` back to the pre-migration UUIDs:

```sh
(
  set -eu
  PRIMARY=$(kubectl -n ai get cluster mcphub-db -o jsonpath='{.status.currentPrimary}')
  [ -n "$PRIMARY" ] || { echo "mcphub-db currentPrimary is empty" >&2; exit 1; }
  kubectl -n ai exec -i "$PRIMARY" -c postgres -- psql -U postgres -d mcphub -v ON_ERROR_STOP=1 <<'SQL'
DO $$
DECLARE
  v_group_id text;
  v_key_id text;
  v_policy_count integer;
  v_updated jsonb;
BEGIN
  SELECT id::text INTO STRICT v_group_id FROM groups WHERE name = 'homelab-read';
  SELECT id::text INTO STRICT v_key_id FROM bearer_keys WHERE name = 'grafana-mcp-functional-probe';

  SELECT count(*) INTO v_policy_count
  FROM system_config, jsonb_array_elements("toolPolicies"::jsonb) AS elem
  WHERE id = 'default' AND elem->>'tool' = 'list_datasources';
  IF v_policy_count <> 1 THEN
    RAISE EXCEPTION 'Expected exactly 1 list_datasources toolPolicy, found %', v_policy_count;
  END IF;

  SELECT jsonb_agg(
    CASE
      WHEN elem->>'tool' = 'list_datasources' THEN
        jsonb_set(
          jsonb_set(elem, '{groupId}', to_jsonb(v_group_id)),
          '{keyId}', to_jsonb(v_key_id)
        )
      ELSE elem
    END
  ) INTO v_updated
  FROM system_config, jsonb_array_elements("toolPolicies"::jsonb) AS elem
  WHERE id = 'default';

  UPDATE system_config
  SET "toolPolicies" = v_updated::text
  WHERE id = 'default';

  RAISE NOTICE 'Remapped toolPolicies: groupId=% keyId=%', v_group_id, v_key_id;
END $$;
SQL
  kubectl -n ai create job --from=cronjob/grafana-mcp-functional-probe grafana-mcp-manual-probe
  kubectl -n ai wait --for=condition=complete job/grafana-mcp-manual-probe --timeout=2m
  kubectl -n ai logs job/grafana-mcp-manual-probe
  kubectl -n ai delete job grafana-mcp-manual-probe
)
```

Confirm the probe principal's tool policy is active right away by verifying `tools/list` on `https://mcphub.home.kelch.io/mcp/homelab-read` with the probe bearer Secret returns only `grafana-list_datasources`. Then immediately update `systemConfig.toolPolicies[0].groupId` and `keyId` in `kubernetes/apps/ai/mcphub/app/secret.sops.yaml` to the printed live DB UUIDs and push to `main`: Stakater Reloader restarts `deploy/mcphub`, `MCPHUB_SETTINGS_SYNC=prune` confirms `systemConfig.toolPolicies unchanged (1 rules)`, and future pod restarts keep the live policy intact. Re-verify `tools/list` with the probe Secret after that restart, confirm OAuth discovery (`curl -fsS https://mcphub.home.kelch.io/.well-known/oauth-authorization-server` and `curl -fsS https://mcphub.home.kelch.io/.well-known/oauth-protected-resource/mcp/research`), and complete a live Kanidm OAuth login from T3 Code against `https://mcphub.home.kelch.io/mcp/research`.

## Alerts and memory monitoring

`ai-mcp-reliability` reports a failed/stale gateway check or twelve minutes with no probe success metric. `GrafanaMCPFunctionalProbeFailed` remains `critical` and `GrafanaMCPFunctionalProbeMissing` remains `warning`, using their existing Pushover routes. Inspect the scheduled Job logs, bearer Secret, gateway route and MCPHub backend connection when one appears.
