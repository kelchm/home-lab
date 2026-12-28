# eBay MCP

Read-only search and lookup of public eBay listings for agents, through [`ebay-mcp`](https://github.com/YosefHayim/ebay-mcp) and eBay's Browse API. It uses app keys only. It has no eBay account sign-in, so it cannot buy, bid, sell, or see an account. Listing text is written by sellers and is untrusted.

**It is switched off** until eBay approves the developer account: `../kustomization.yaml` leaves it out, so Flux deploys nothing, and MCPHub does not know about it.

## Image

`ebay-mcp` only speaks stdio, and MCPHub reaches every backend over HTTP. [`image/server.mjs`](image/server.mjs) loads the package in-process and serves it as stateless Streamable HTTP with the MCP SDK the package already uses. The [workflow](../../../../.github/workflows/ebay-mcp-image.yaml) builds it for `linux/amd64`, runs [`smoke.sh`](image/smoke.sh), and publishes `ghcr.io/kelchm/home-lab/ebay-mcp` from `main`.

The image fixes `EBAY_MCP_TOOLS=buy-browse` and `EBAY_READ_ONLY=true`. The smoke test fails if the tool list is anything but the seven Browse tools and `ebay_ping`.

To update, change `ebay-mcp` in `image/package.json` along with the lockfile, or start from Renovate's PR. If the build paths that `server.mjs` imports have moved, the smoke test fails and they need correcting; 4.6.0 renames `build/ebay/ebay-client.js` to `build/ebay/client.js`. Raise `VERSION` in the workflow in the same PR. After it publishes, pin the new tag and digest in `helmrelease.yaml`.

## Turn it on

1. **eBay keys.** Create a production keyset. eBay keeps it disabled until you subscribe to [account deletion notifications](https://developer.ebay.com/marketplace-account-deletion) or opt out; this server stores no eBay data, which is what the opt-out is for.
2. **Browse access.** Check that the keys may call Browse, because eBay's [Buy API requirements](https://developer.ebay.com/api-docs/buy/static/buy-requirements.html) describe an approval through its Partner Network. Get a token for the base scope and run one search. `curl` reads the keys from its standard input, so they stay off the command line:

   ```sh
   read -r EBAY_ID; read -rs EBAY_SECRET
   token="$(printf 'user = "%s:%s"\n' "$EBAY_ID" "$EBAY_SECRET" | curl -fsS -K - \
     -d grant_type=client_credentials --data-urlencode scope=https://api.ebay.com/oauth/api_scope \
     https://api.ebay.com/identity/v1/oauth2/token | jq -r .access_token)"
   printf 'header = "Authorization: Bearer %s"\n' "$token" | curl -sS -K - -H 'X-EBAY-C-MARKETPLACE-ID: EBAY_US' \
     'https://api.ebay.com/buy/browse/v1/item_summary/search?q=thinkpad&limit=1' | jq '{total, errors}'
   ```

   A `total` means they may. If eBay answers with an error about permissions, stop here and apply for access.
3. **Image.** The eBay MCP Image workflow publishes from `main` and prints the reference to pin. Put its digest in `helmrelease.yaml`. Make the `home-lab/ebay-mcp` package public if the cluster cannot pull it.
4. **Secret.** Create `app/secret.sops.yaml` with `sops`, holding a Secret named `ebay-mcp-secrets` with `stringData` keys `EBAY_CLIENT_ID` and `EBAY_CLIENT_SECRET`. Add `EBAY_BUYER_LOCATION`, such as `country=US,zip=19406`, for shipping costs to one address; this repository is public, so keep a real ZIP code in the Secret. List the file in `app/kustomization.yaml`.
5. **MCPHub.** In `mcp_settings.json` inside `mcphub/app/secret.sops.yaml`:
   - Add the server to `mcpServers`:

     ```json
     "ebay": {"type": "streamable-http", "url": "http://ebay-mcp.ai.svc.cluster.local:8000/mcp", "enabled": true, "owner": "admin", "proxySkills": false}
     ```

   - Add the group to `groups`, with a new UUID. It leaves out `ebay_ping`, and `ebay_get_items`, which needs the Limited Release scope `buy.item.bulk`:

     ```json
     {"id": "<uuid>", "name": "shopping", "description": "Read-only search of public marketplace listings", "owner": "admin", "servers": [{"name": "ebay", "tools": ["ebay_search", "ebay_search_by_image", "ebay_get_item", "ebay_get_item_by_legacy_id", "ebay_get_items_by_item_group", "ebay_check_compatibility"]}]}
     ```

   - Add `shopping` to `allowedGroups` for each key that should have it.
   - Add the group and its principals to the [MCPHub guide](../mcphub/README.md), and the new counts to the root `README.md`.
6. **Switch it on.** In the same PR as steps 3 to 5, uncomment `./ebay-mcp/ks.yaml` in `../kustomization.yaml` and add `ebay-mcp` to `dependsOn` in `mcphub/ks.yaml`. Not before: MCPHub would stop reconciling while it waits for a dependency that does not exist.
7. **Check.** After Flux reconciles, call `ebay-ebay_search` through `https://mcphub.home.kelch.io/mcp/shopping` and get listings back, then add the `shopping` connection to each client. Confirm that a principal without the group gets HTTP 401.
