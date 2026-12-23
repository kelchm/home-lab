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

## If something is wrong

- **A network never connects.** The network policy allows only public addresses, on ports 443, 6660–6697 and 7000. Add any other port to `networkpolicy.yaml`.
- **Locked out.** Print a single-use sign-in link: `kubectl -n personal exec deploy/lurker -- npm run recovery-link -- <username>`.

Link previews and the bouncer port for other IRC clients are off. Previews need a second container that fetches whatever links people post, and the bouncer needs its own address and firewall rules.
