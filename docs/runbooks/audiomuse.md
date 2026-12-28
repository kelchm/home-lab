# AudioMuse

[AudioMuse-AI](https://github.com/NeptuneHub/AudioMuse-AI) analyzes how the music in Navidrome sounds. Its Navidrome plugin then supplies similar songs (Instant Mix) and similar artists, in the web player and in Subsonic apps that ask for them. The map, song paths, text search and playlist tools are in its own web app, `https://audiomuse.home.kelch.io`, behind Kanidm sign-in for `arr-admins`.

The web app and its PostgreSQL run in `media/audiomuse` on the regular nodes. The worker, which does the analysis, is `media/audiomuse-worker` on `k8s-prod-spark-1`. Neither has internet access or touches the NAS; the worker downloads each track from Navidrome. Its own login is off, so the admin gateway and the [network policy](../../kubernetes/apps/media/audiomuse/app/networkpolicy.yaml) are what keep people out.

## First setup

1. In Navidrome, open **Users** from the user menu and create a user named `audiomuse` with a new password. Leave **Is Admin** off. Playlists AudioMuse makes belong to this user and are public, so everyone sees them.
2. Open `https://audiomuse.home.kelch.io`. The setup page has the server type and address filled in. Enter the `audiomuse` user and password, leave authentication off, and save.
3. Start an analysis from **Analysis and Clustering**. Set **Number of Recent Albums** to try part of the library first; 0 means all of it. Similar songs work once it finishes.
4. In Navidrome, open **Plugins** from the user menu, then **AudioMuse-AI Instant Mix**. Set the API URL to `http://audiomuse.media.svc.cluster.local:8000`, leave the token empty, save, and switch the plugin on.
5. Pick an analyzed song in Navidrome and choose **Instant Mix**.

New music is analyzed only when an analysis runs. To do that on a schedule, use **Scheduled Tasks** in AudioMuse.

## How long an analysis takes

The worker downloads and listens to every song once, on two of spark-1's CPU cores. It does not use the GPU. Later runs skip songs already done, so an interrupted analysis can simply be started again.

Measured on spark-1 with three real songs, on its fast cores unless noted:

| | Per song | Worker memory |
|---|---|---|
| Two cores, no lyrics (as deployed) | 5 s | 1.3 GiB |
| Four cores, no lyrics | 5 s | 1.4 GiB |
| Four slow cores, no lyrics | 8 s | 1.4 GiB |
| Four cores, with lyrics | 25 s | 2.5 GiB |

That is 1.5 to 2.5 hours per 1,000 songs as deployed, or about 7 with lyrics. Worker memory is from a full run on another arm64 machine. Building the search indexes afterwards takes about a minute, even for thousands of songs, and the database stays small.

spark-1 also runs GLM, builds and experiments. The worker waits for 8 GiB of free memory before it starts and stops itself below 4 GiB, so a big build can interrupt an analysis. To clear spark-1 for a benchmark, cancel the analysis in AudioMuse first and start it again afterwards; an idle worker uses about 300 MiB.

Lyrics are off. They add lyrics search, the instrumental filter, album creation and the plugin's *Lyrics by Song* mode. Similar songs, similar artists, the map, song paths and text search work without them. To add them, switch lyrics on under **Machine Learning Models** on the setup page and run another analysis; it fills in only the missing part.

## Updating

AudioMuse asks for its server, its plugin and Navidrome to be kept current together. Renovate updates the server and Navidrome. The plugin is updated by hand: change `VERSION` and `SHA256` together in the `audiomuse-plugin` init container of [Navidrome's HelmRelease](../../kubernetes/apps/media/navidrome/app/helmrelease.yaml). GitHub shows the checksum next to `audiomuseai.ndp` on the [release page](https://github.com/NeptuneHub/AudioMuse-AI-NV-plugin/releases).

Navidrome starts even if the new plugin could not be downloaded or its checksum was wrong, so check that it was installed:

```sh
kubectl -n media logs deploy/navidrome -c audiomuse-plugin
```

If it was not, fix the cause and restart Navidrome to try again. Navidrome switches a plugin off when its file changes, but keeps its settings, so switch it back on after an update.

Settings saved on AudioMuse's setup page are kept in its database and win over the environment variables in the HelmRelease.

## Stopping it

Stop both pods before restoring the database volume or removing the app. The worker is a separate client of the database, and once the network policy is gone nothing guards the web app.

```sh
kubectl -n media scale deployment/audiomuse deployment/audiomuse-worker --replicas=0
```

After a restore, scale both back to 1.

## Removing

Stop it first. Then delete the plugin's init container and the `ND_AGENTS` line from Navidrome, the `audiomuse` rules from its network policy, and the `audiomuse` app with its gateway rule and callback URL. That deletes the analysis. Then delete `/data/plugins/audiomuseai.ndp` from Navidrome's volume and restart it.
