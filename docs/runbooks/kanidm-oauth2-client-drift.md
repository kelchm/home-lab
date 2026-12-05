# Recovering a KanidmOAuth2Client when its K8s secret drifts from kanidm

## When this happens

After creating or modifying a `KanidmOAuth2Client`, an OIDC callback to a gated host can fail with these symptoms.

- Browser: "Failed to exchange auth code"
- `traefik-admin` logs: `[ERROR] [traefik-oidc-auth] exchangeAuthCode:
  received bad HTTP response from Provider (Status: 401)`

One cause is a `CLIENT_SECRET` that Kanidm rejects when the app exchanges the authorization code. The recovery checks distinguish a rejected credential from a pending operator verification or a stale credential in the app process.

## Why it happens

Kanidm replicates changes asynchronously. Older Kaniop releases sent OAuth reconciliation requests through the headless Service, so consecutive operations could read and write different replicas before they agreed. That could leave the Kubernetes Secret holding a different credential from Kanidm. [Kanidm replication](https://kanidm.github.io/kanidm/stable/repl/index.html)

Kaniop 0.26.0 persists a writer on the `Kanidm` resource and sends management requests through a Service that selects that pod. It checks that the OAuth entry and credential agree across the local replicas before publishing a repaired or rotated Secret. A confidential client's `SecretInitialized=True` condition with reason `SecretVerified` confirms that its Kubernetes Secret matches the replicas. `SecretUnverified` means verification or replication is pending. `SecretCredentialMismatch` means the Secret has a mismatched client ID, client secret, or configured alias. [Upstream writer change](https://github.com/pando85/kaniop/commit/6eeae260553fb8d76d6533b85af695fbf47ececd)

## Recovery

1. **Read the client condition.** If it reports `SecretUnverified`, check that the management writer endpoint and other Kanidm replicas are Ready, then let Kaniop reconcile. If it reports `SecretVerified` and the app still gets 401, check that the app has loaded the current Secret.

   ```sh
   namespace=network
   client=arr-suite
   redirect_uri=https://sonarr.home.kelch.io/oidc/callback
   kubectl -n "$namespace" get kanidmoauth2client "$client" \
     -o jsonpath='{.status.conditions[?(@.type=="SecretInitialized")]}{"\n"}'
   ```

2. **Confirm the credential at the token endpoint.** Probe with the Kubernetes Secret and a deliberately invalid authorization code. Kanidm 1.12.2 returned HTTP 400 (`invalid_request`) for the accepted client credentials during the rollout and HTTP 401 for an incorrect client credential. Use the client's registered redirect URI and keep TLS verification enabled.

   ```bash
   (
     set -o pipefail
     curl_config=$(
       kubectl -n "$namespace" get secret "$client-kanidm-oauth2-credentials" \
         -o jsonpath='{.data.CLIENT_SECRET}' \
         | base64 -d \
         | jq -Rers --arg client "$client" 'select(length > 0) | "user = " + (($client + ":" + .) | @json)'
     ) || exit
     printf '%s\n' "$curl_config" \
       | curl --config - --silent --show-error --output /dev/null \
         --write-out '%{http_code}\n' https://auth.home.kelch.io/oauth2/token \
         --data-urlencode 'grant_type=authorization_code' \
         --data-urlencode 'code=rollout-smoke-invalid' \
         --data-urlencode "redirect_uri=$redirect_uri"
   )
   ```

3. **Rotate a persistently rejected credential.** Once the replicas agree and the operator has had a chance to repair the Secret, request a rotation if the credential still needs replacing. Kaniop resets the credential on the writer and publishes the new value once the replicas agree. It then clears the force and pending annotations.

   ```sh
   kubectl -n "$namespace" annotate kanidmoauth2client "$client" \
     kaniop.rs/force-secret-rotation=true --overwrite
   ```

4. **Verify recovery.** Wait for the rotation annotations to clear and for `SecretVerified`. Repeat the token probe and confirm the application loaded the updated Secret. Sign in to the gated host in a private window and confirm the redirect completes.

## Notes

- Apply the annotation to the live resource. Committing it to Git would re-trigger rotation on Flux reconciliation.
- Stakater Reloader watches the credential Secrets used by `traefik-admin`. When Kaniop updates one, the replacement Traefik pods load the rotated credential in their environment.
- Rotation changes the OAuth client credential. Existing Traefik sessions use a separate cookie encryption key.
