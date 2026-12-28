# AudioMuse

[AudioMuse-AI](https://github.com/NeptuneHub/AudioMuse-AI) analyzes how the music in Navidrome sounds. Its Navidrome plugin then supplies similar songs (Instant Mix) and similar artists, in the web player and in Subsonic apps that ask for them. The map, song paths, text search and playlist tools are in its own web app, `https://audiomuse.home.kelch.io`, behind Kanidm sign-in for `arr-admins`.

Everything runs in one pod, `media/audiomuse`: the web app, the worker and their PostgreSQL. It has no internet access and never touches the NAS; it downloads each track from Navidrome. Its own login is off, so the admin gateway and the [network policy](../../kubernetes/apps/media/audiomuse/app/networkpolicy.yaml) are what keep people out.

## First setup

1. In Navidrome, open **Users** from the user menu and create a user named `audiomuse` with a new password. Leave **Is Admin** off. Playlists AudioMuse makes belong to this user and are public, so everyone sees them.
2. Open `https://audiomuse.home.kelch.io`. The setup page has the server type and address filled in. Enter the `audiomuse` user and password, leave authentication off, and save.
3. Start an analysis from **Analysis and Clustering**. Similar songs work once it finishes. It is limited to four CPU cores and continues where it stopped after a restart.
4. In Navidrome, open **Plugins** from the user menu, then **AudioMuse-AI Instant Mix**. Set the API URL to `http://audiomuse.media.svc.cluster.local:8000`, leave the token empty, save, and switch the plugin on.
5. Pick an analyzed song in Navidrome and choose **Instant Mix**.

New music is analyzed only when an analysis runs. To do that on a schedule, use **Scheduled Tasks** in AudioMuse.

## Updating

AudioMuse asks for its server, its plugin and Navidrome to be kept current together. Renovate updates the server and Navidrome. The plugin is updated by hand: change `VERSION` and `SHA256` together in the `audiomuse-plugin` init container of [Navidrome's HelmRelease](../../kubernetes/apps/media/navidrome/app/helmrelease.yaml). GitHub shows the checksum next to `audiomuseai.ndp` on the [release page](https://github.com/NeptuneHub/AudioMuse-AI-NV-plugin/releases).

Navidrome starts even if the new plugin could not be downloaded or its checksum was wrong, so check that it was installed:

```sh
kubectl -n media logs deploy/navidrome -c audiomuse-plugin
```

If it was not, fix the cause and restart Navidrome to try again. Navidrome switches a plugin off when its file changes, but keeps its settings, so switch it back on after an update.

Settings saved on AudioMuse's setup page are kept in its database and win over the environment variables in the HelmRelease.

## Removing

Delete the plugin's init container and the `ND_AGENTS` line from Navidrome, both `audiomuse` rules from its network policy, and the `audiomuse` app with its gateway rule and callback URL. That deletes the analysis. Then delete `/data/plugins/audiomuseai.ndp` from Navidrome's volume and restart it.
