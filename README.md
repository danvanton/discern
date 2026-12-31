# DISCERN

**D**isc **I**dentification, **S**election, **C**apture, **E**xtraction, **R**ipping and **N**aming.

Put a disc in the tray, get a correctly named movie in your library. Discern works with Radarr (and soon Sonarr), and can also file movies for Plex or Jellyfin on its own.

Discern watches your optical drive, works out which titles on a Blu-ray, UHD or DVD are the actual movie (even on discs that hide it among hundreds of fake playlists), rips only those with MakeMKV, and hands them to Radarr. You can also have it file them for Plex or Jellyfin itself. It imports on its own only when the evidence agrees. Otherwise it asks you.

> **Status: early development (v0.1 in progress).** It runs end to end against stand-ins for MakeMKV and Radarr, but it has not yet ripped a real disc. The design is in [docs/DESIGN.md](docs/DESIGN.md).

## Why another ripper?

Tools like [ARM](https://github.com/automatic-ripping-machine/automatic-ripping-machine), [Rexarr](https://github.com/MoonlightLaboratory/rexarr), [BluForge](https://github.com/JohnPostlethwait/BluForge) and [Engram](https://github.com/Jsakkos/engram) already rip discs. Discern focuses on two things none of them publish numbers for:

- **Picking the right title, measurably.** A benchmark over [TheDiscDB](https://thediscdb.com)'s catalogue scores every change, and CI fails a change that picks more wrong titles. On 3,367 movie discs, "take the longest title" gives the wrong film on 5.0%. Discern's selector, on discs TheDiscDB doesn't know, is wrong on none of the 2,985 it would pick alone, and asks you on 11.3%; on discs TheDiscDB knows, it is right on 97.0%, asks on the rest and is never wrong ([details](docs/DESIGN.md#8-measuring-it-the-benchmark)). Unless you turn auto-import on, it only pre-selects: you approve every disc.
- **Safe automation.** Discern imports on its own only when the evidence agrees. A watchdog catches rips that stall without an error, and retries them a different way.

## Try it without a drive

Two stand-ins let you run and click through the whole app on any machine with Go 1.27. `fake-makemkvcon` plays a disc; `fake-radarr` plays Radarr and really moves the imported file into a library folder.

```sh
go build -o bin/ ./cmd/...
./bin/fake-radarr -listen 127.0.0.1:17878 -staging dev/staging -library dev/library &
```

```sh
export DISCERN_LISTEN=127.0.0.1:18790
export DISCERN_DATA_DIR=dev/config DISCERN_STAGING_DIR=dev/staging
export DISCERN_RADARR_URL=http://127.0.0.1:17878 DISCERN_RADARR_API_KEY=dev-key DISCERN_RADARR_ROOT_FOLDER=/movies
export DISCERN_INSECURE_NO_AUTH=true
export DISCERN_MAKEMKVCON=./bin/fake-makemkvcon
export FAKE_MAKEMKVCON='{"info":{"file":"testdata/makemkv/info-demo-small.txt"},"mkv":{"title_name":"The Matrix","total_bytes":39845888,"chunk_bytes":262144,"chunk_delay_ms":40}}'
./bin/discern
```

Open http://127.0.0.1:18790 and press **Scan disc**. The demo disc is identified as The Matrix and title 0 is suggested. Press **Rip and import**: the progress bar runs for a few seconds, then the job imports into `dev/library` and shows **In Radarr**. The demo fetches The Matrix's poster from TMDb's image server; offline, the card shows the title's first letter instead.

To try the Library target without Radarr, leave out the three `DISCERN_RADARR_` settings and `fake-radarr`, and set `DISCERN_LIBRARY_DIR=dev/library` (it must exist). Without a movie search the demo disc isn't recognised: on the review page, search for "matrix" in TheDiscDB's film list (downloaded a second after start) and pick The Matrix, or type a title and year. **Rip and import** then moves the file into `dev/library/The Matrix (1999) {tmdb-603}/`. Settings lets you pick Jellyfin's naming instead.

To try the Backup + remux route as well, build `cmd/fake-mkvmerge`, put it on the `PATH` as `mkvmerge`, and add a `backup` scenario (for example `"backup":{"total_bytes":39845888,"playlists":["00800.mpls"]}`). On the review page, choose **Rip with backup + remux**.

## Run it with Docker

The image is `ghcr.io/danvanton/discern`, for amd64 and arm64. [`deploy/compose.yaml`](deploy/compose.yaml) is a complete example, and [`deploy/README.md`](deploy/README.md) explains the drive passthrough, the folders and TrueNAS SCALE.

At the first start, Discern downloads MakeMKV's `makemkvcon` from makemkv.com into `/config/makemkv`. It does this only if you set `MAKEMKV_ACCEPT_EULA=yes`, and it checks the download against a hash pinned in the release. The image holds only MakeMKV's open-source libraries.

## Settings

What the container needs to start is set with environment variables, below. Secrets can also come from a file: set `NAME_FILE` instead of `NAME`.

Everything else is on the web UI's **Settings** page, saved in Discern's database: where finished rips go (Radarr, or your library folder named for Plex or Jellyfin; a target whose settings aren't there can't be chosen, and the page says why), auto-import, whether to open the tray when a disc is done, and which audio and subtitle languages to keep (until you choose, MakeMKV's own default selection applies). Auto-import starts off. On trial, every disc still waits for you, and the dashboard shows how often you chose what Discern would have; on, a disc TheDiscDB knows, whose own name finds the same movie, with nothing in doubt and not yet where it would go, is ripped and imported without asking. `DISCERN_EJECT` was replaced by the Settings page in v0.1.3; if it is still set, its value is copied to the page once.

| Variable | Default | |
|---|---|---|
| `DISCERN_RADARR_URL` | (none) | e.g. `http://radarr:7878`. The three Radarr settings come all or none; Discern needs Radarr, a library folder, or both |
| `DISCERN_RADARR_API_KEY` | (none) | or `_FILE` |
| `DISCERN_RADARR_ROOT_FOLDER` | (none) | where Radarr adds new movies, as Radarr sees it |
| `DISCERN_USERNAME`, `DISCERN_PASSWORD` | (required) | web UI login; the password needs at least 12 characters; or `_FILE` |
| `DISCERN_API_KEY` | (none) | key for scripts reading `/api/v1/` and Prometheus reading `/metrics`, sent as `Authorization: Bearer <key>`; at least 24 characters; or `_FILE`. Without it, both answer only a signed-in browser |
| `DISCERN_SECURE_COOKIE` | `false` | mark the login cookie Secure; set it only when Discern is reached over HTTPS (a reverse proxy), or signing in stops working |
| `DISCERN_LISTEN` | `:8790` | |
| `DISCERN_DATA_DIR` | `/config` | the database |
| `DISCERN_STAGING_DIR` | `/media/staging` | rips wait here; put it on the same filesystem as the library. Relative paths are made absolute |
| `DISCERN_RADARR_STAGING_DIR` | same as staging | the staging folder as Radarr's container sees it; must be absolute |
| `DISCERN_LIBRARY_DIR` | (none) | the movie library as Discern sees it. It makes the Library target available: Discern names each film's folder and file for Plex or Jellyfin and moves the rip there itself, which needs staging on the same filesystem. Discern also warns at start-up when they aren't. With Radarr as the target, it must be Radarr's root folder as Discern sees it; Discern then puts the extras you choose (trailers, deleted scenes) in the film's own folder there |
| `DISCERN_TMDB_TOKEN` | (none) | TMDb's API Read Access Token (not the v3 API key), or `_FILE`. Without Radarr, it gives the movie search, posters and film lengths; without either, Discern finds only the films TheDiscDB lists, and any other is typed in by title and year |
| `DISCERN_RADARR_QUALITY_PROFILE` | `Any` | profile for movies Discern adds (always unmonitored) |
| `MAKEMKV_ACCEPT_EULA` | (none) | set to `yes` once you have read and accept [MakeMKV's licence](https://www.makemkv.com/eula/); until then Discern installs nothing and stops |
| `MAKEMKV_KEY` | (none) | your MakeMKV key, written into MakeMKV's settings at start; or `_FILE` |
| `DISCERN_MAKEMKV_DIR` | `/config/makemkv` | where Discern installs MakeMKV |
| `DISCERN_MAKEMKVCON` | (none) | use this makemkvcon instead of installing MakeMKV (development, with the fake) |
| `DISCERN_DRIVES` | `/dev/sr0` | comma-separated |
| `DISCERN_DRIVE_POLL` | `2s` | |
| `DISCERN_DISCDB_URL` | Discern's daily TheDiscDB index | where to download [TheDiscDB](https://github.com/TheDiscDb/data)'s disc data from, once a day (a few MB, `https://` only); `off` to not download it. The index must be signed with Discern's own key, so another address can only be a copy of Discern's published files (index, `.sha256` and `.sig`), not an index built elsewhere |
| `DISCERN_INSECURE_NO_AUTH` | `false` | development only: turns the login off |

## Metrics

Discern has Prometheus metrics at `/metrics`: discs done and failed, where the time goes, rip speeds, the drive's state. The totals come from its saved history, so they survive restarts. `deploy/grafana/` has a Grafana dashboard and alerts; [how to set them up](deploy/README.md#metrics-and-alerts).

## Legal

Discern is for copying discs you own into your own library. It works with any disc MakeMKV can read, including discs with no copy protection, such as home-made Blu-rays.

- **The law where you live applies to you.** In many countries, including the United States and the United Kingdom, getting around a disc's copy protection is unlawful even for a disc you own, and owning it isn't a defence. You are responsible for checking whether you may copy a given disc. This section isn't legal advice.
- **Discern doesn't decrypt anything itself.** It runs MakeMKV, which you download from makemkv.com through Discern after accepting [MakeMKV's licence](https://www.makemkv.com/eula/). You supply your own MakeMKV key: Discern never ships, fetches or looks up one.
- **The image holds none of MakeMKV's program.** It contains only MakeMKV's open-source libraries, and each release links their source. Their `libmmbd`, a decryption library for other players, is left out.
- **Discern doesn't share or download films.** It has no download, indexer or sharing features, and it never asks Radarr to search for or download anything.
- **Diagnostics bundles hold no keys.** The bundle offered after a stalled rip, meant for MakeMKV's forum, has your MakeMKV key removed. It never includes anything from the disc's key folder.

## How it's built

The design and every decision in it are the author's; the code is written with [Claude Code](https://claude.com/claude-code). Every design decision and its reasoning is in [docs/DESIGN.md](docs/DESIGN.md#17-decision-log).

## Licence

[GPL-3.0](LICENSE). Disc metadata from [TheDiscDB](https://thediscdb.com) (MIT). Movie details and posters from [TMDB](https://www.themoviedb.org/): this product uses TMDB and the TMDB APIs but is not endorsed, certified, or otherwise approved by TMDB. MakeMKV is proprietary software by GuinpinSoft and is not part of this project.
