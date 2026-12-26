# Lurker

[Lurker](https://github.com/amiantos/lurker) is an always-on IRC client and bouncer at `https://lurker.home.kelch.io`. It stays connected to IRC and keeps the history while your devices are away. It is private: the household gateway serves it at home, and NetBird's existing permit to that gateway serves it away.

One pod in `personal` runs it. Accounts, networks and history are on its `lurker` Longhorn volume, which is in the [nightly backups](longhorn-backup-restore.md). Passwords in a network's settings are encrypted with `SECRET_KEY` from `secret.sops.yaml`, so a restore needs that same key. Message history is not encrypted. Account exports contain readable passwords, so they are kept off the volume and are lost when the pod restarts; download one as soon as it is ready.

## First start

1. Open the site as soon as the pod is Ready and create the admin account. Until then, anyone who can reach the gateway could claim it.
2. Add a passkey under **Settings → Account → Passkeys**. Lurker cannot sign in through Kanidm.
3. Add networks in the app. Use TLS on 6697, and put your NickServ account in the SASL fields. Don't identify with `/msg NickServ` or a connect command: Lurker keeps sent messages, password included, in the unencrypted history.
4. Choose where pasted images go under **Settings → Uploads**. The default is x0.at, a public third-party host. **Local disk** keeps them on the backed-up volume instead. Anyone who can reach the gateway can open those links without signing in, and nobody else can.

## Phones

Add the site to the home screen from the browser and turn on notifications in its settings. That works without an account elsewhere. The native iOS and Android apps also work against this server, but their push notifications need a paid relay, [push.lurker.chat](https://push.lurker.chat).

## Upgrades

Every upgrade restarts the pod, so IRC disconnects and reconnects. The database migrates at start, and an older version may not read a newer database. So Flux keeps retrying a failed upgrade instead of rolling back; to go back a version, restore the volume from before the upgrade as well. If the reconnects become a nuisance, Lurker's separate [engine](https://docs.lurker.chat/SELF_HOSTING#irc-engine-upgrade-without-dropping-irc) keeps the connections open across upgrades.

## Built-in IRC bouncer

Lurker's built-in IRC bouncer listens with TLS on `irc.home.kelch.io:6697` (`10.32.140.30`, `services-prod` LoadBalancer with `externalTrafficPolicy: Local`). cert-manager issues a Let's Encrypt certificate (`irc-home-kelch-io` → Secret `lurker-bouncer-tls`) mounted at `/certs`, and Lurker polls it every 6 hours to hot-reload renewals without dropping IRC. For external clients and ordinary cluster pods, Cilium admits port `6697` only from Main (`10.32.10.0/24`) and the NetBird routing peers (`10.32.19.103`, `10.32.19.104`); Cilium's default local-host policy still permits traffic originating on the hosting node.

1. Add your IRC networks in the Lurker web app first (networks cannot be created from a bouncer client).
2. Create a **read-write API token** under **Settings → API tokens** for each client rather than reusing your Lurker account password. Revoking a token disconnects that client immediately.
3. Open **Settings → Bouncer** for the address (`irc.home.kelch.io`, port `6697`, TLS on) and exact login format.
4. In a modern IRCv3 client with `soju.im/bouncer-networks` (such as Vela or Halloy), connect over TLS to `irc.home.kelch.io:6697` using SASL PLAIN with username `<lurker-username>` and password `<api-token>` (select bouncer type `soju` where offered). Older clients without network discovery use `<lurker-username>/<network-name>` as the username or `<lurker-username>/<network-name>:<api-token>` as the server password.

### Away-from-home bouncer access (manual NetBird + UniFi setup)

At home on Main Wi-Fi, `irc.home.kelch.io:6697` works immediately after deployment. Away-from-home access over NetBird is **not applied automatically by GitOps**; apply these manual changes when you want native IRC clients away from home (follow the snapshot and read-back procedure in [netbird-remote-access.md](netbird-remote-access.md)):

1. **NetBird Cloud:** create a dedicated resource group (for example `lurker-bouncer-resources` — do not share `home-resources`), add enabled resource `lurker-bouncer` at `10.32.140.30/32` in the `home` network, and add a direct-resource policy from `clients` to `lurker-bouncer` for TCP `6697` with the `exclude-home-main` posture check.
2. **UniFi:** create IPv4 Network List `Lurker Bouncer` (`10.32.140.30`) and Port Network List `IRC TLS` (`6697`), then add forward policy `NetBird to Lurker Bouncer` from zone `Remote Admin` (list `NetBird Routers`) to zone `Internal` (list `Lurker Bouncer`, port `IRC TLS`, IPv4 TCP, Allow, with generated return), matching `NetBird to Services Ingress`.
3. Verify end-to-end from a real away client on cellular (a `qm guest exec` probe from `netbird-router-1`/`netbird-router-2` checks only the UniFi path, not NetBird route distribution, posture evaluation, or client policy), and update the applied-state tables in `network/unifi/README.md` and [netbird-remote-access.md](netbird-remote-access.md).

## If something is wrong

- **A network never connects.** The network policy allows only public addresses, on ports 443, 6660–6697 and 7000. Add any other port to `networkpolicy.yaml`.
- **Locked out.** Print a single-use sign-in link: `kubectl -n personal exec deploy/lurker -- npm run recovery-link -- <username>`.
- **Bouncer lockout.** Ten failed bouncer logins from one client IP within 15 minutes lock it out for 15 minutes; clear it early under **Admin → Lockouts**. Because NetBird masquerades through its routing peers, away clients sharing a router share one lockout bucket.
- **Bouncer presents a self-signed cert.** Check `kubectl -n personal describe certificate irc-home-kelch-io` and `kubectl -n personal logs deploy/lurker | grep bouncer`. If Lurker fell back to self-signed at startup, fix the certificate and restart `deploy/lurker`.

Link previews are off; they need a second container that fetches whatever links people post.
