# Discern: design

**Status:** draft, 2026-11-13. Decisions D1–D26 were accepted by the owner on 2026-11-13 and 14, and D27 to D71 on 2026-11-15 to 17. A new decision starts as **Proposed** and becomes **Accepted** once the owner approves it. The decision log (section 17) holds the reasons.

Discern turns a disc in a drive into a correctly named file in your library, with no clicks when it is sure and one question when it is not. It runs MakeMKV, works out which titles on the disc are the movie or the episodes, rips only those, and hands them to Radarr or Sonarr, or files them itself.

---

## 1. Goals and non-goals

**Goals**

1. **Pick the right titles.** Pick the main feature on discs that hide it among hundreds of fake playlists. This is the core of the project, and it is measured (section 8), not claimed.
2. **Be safe when automatic.** Import on its own only when the evidence agrees; otherwise stop and ask. A wrong import costs more than a question.
3. **Work with or without the \*arr stack.** Two import targets, chosen in settings:
   - **Radarr/Sonarr:** import through their own Manual Import, check that it worked, and add missing movies as unmonitored.
   - **Library:** for users without Radarr or Sonarr, Discern renames and moves the files itself, with Plex/Jellyfin naming.
4. **Run like infrastructure.** A small container, a clean shutdown, recovery from a crash, Prometheus metrics, health checks, signed releases.
5. **Stay legally clean to publish.** MakeMKV's proprietary part is never in the repo or the image; each user installs it, accepts its EULA and brings a key. The image holds only MakeMKV's open-source libraries, which its licence lets anyone redistribute (decision D14).

**Non-goals (for v1)**

- Transcoding. Rips stay as remuxes. Tools like Tdarr or Rexarr do encoding.
- Audio CDs, data discs, game discs.
- Windows and macOS hosts. Discern runs in a Linux container.
- Anything that downloads or shares media. Discern only reads discs you put in.
- Writing our own decryption. MakeMKV does that (decision D2).

---

## 2. The big picture

```mermaid
flowchart LR
    D[Disc inserted] --> W[Drive watcher]
    W --> S[Scan<br/>makemkvcon info]
    S --> I[Identify<br/>disc label + TheDiscDB + Radarr lookup]
    I --> P[Select titles<br/>evidence + confidence]
    P -->|confident| R[Rip selected titles<br/>makemkvcon mkv]
    P -->|unsure| Q[Needs you<br/>web UI]
    Q -->|you choose| R
    R --> V[Verify files<br/>length, size, streams]
    V --> M{Import target}
    M -->|Radarr / Sonarr| A[Manual Import + check]
    M -->|Library| F[Rename + move<br/>Plex / Jellyfin naming]
    A --> E[Eject + notify]
    F --> E
```

Each box is a step in a **job**. A job is one disc's trip through this flow, and it is saved to a database after every step, so a restart picks up where it stopped (section 6).

---

## 3. Background you need

Short versions of the concepts the rest of the document relies on.

**How a Blu-ray is laid out.** The video sits in **clips** (`BDMV/STREAM/00012.m2ts`). A **playlist** (`BDMV/PLAYLIST/00800.mpls`) says which clips to play in which order. The movie is a playlist. So is each extra, the play-all, and each trailer. MakeMKV calls each playlist a **title**, and the list of clips it uses is its **segment map** (for example `"3,13,15,1"`).

**Fake playlists (obfuscation).** Some studios put hundreds of playlists on a disc. Each one is about the movie's length and uses the same clips in a shuffled order. Only one plays the film correctly; the disc's Java menu (BD-J) knows which. A ripper that picks "the longest title" gets a jumbled film. In TheDiscDB's data (November 2026) the longest title is not the main movie on **233 of 2,819** movie discs with one main movie (**8.3%**). On 104 of them it is the same video through another playlist, which rips the same film, so on **129 (4.6%)** "the longest title" gives a wrong file: a decoy, a long making-of, or a variant playlist. (The benchmark, section 8, scores 2,818 of these discs and finds 128: it leaves out one whose answer in TheDiscDB looks wrong.) The worst discs have 400–528 titles (*Despicable Me*, *La La Land*, *Toy Story 4*, *Coco*).

**makemkvcon and robot mode.** `makemkvcon` is MakeMKV's command-line engine (closed source). With `-r` it prints one machine-readable line per fact:

```
TCOUNT:42                          how many titles
TINFO:3,9,0,"1:58:12"              title 3, attribute 9 (duration)
TINFO:3,16,0,"00800.mpls"          title 3, attribute 16 (source playlist)
TINFO:3,26,0,"3,13,15,1"           title 3, attribute 26 (segment map)
SINFO:3,1,19,0,"1920x1080"         title 3, stream 1, attribute 19 (resolution)
MSG:5010,0,0,"Failed to open disc" a message with a numeric code
PRGV:120,450,65536                 progress (current, total, max)
```

Attribute numbers come from `apdefs.h` in the open-source `makemkv-oss` package. Discern parses these lines; it never scrapes human-readable text.

**MakeMKV's own main-feature guess.** On fake-playlist discs MakeMKV can run the disc's Java menu and mark the title the menu would play. The output file name then contains `SEG_MainFeature`. It needs a Java runtime in the container, and it is a strong hint, not proof.

**TheDiscDB.** A community, MIT-licensed catalogue of specific disc releases. For each disc it lists every title MakeMKV shows, with its playlist file, segment map, duration and size, and says what each title is (`MainMovie`, `Episode`, `Extra`, ...). It also stores a `ContentHash` per disc. 3,114 movie discs and 255 series are in the dataset today. The repository is laid out as `data/movie/<Title (Year)>/<release>/discNN.json`, with the movie's TMDb id in the folder's `metadata.json` (`ExternalIds.Tmdb`). Each title has `SourceFile`, `SegmentMap`, `Duration`, `Size` and, when someone classified it, `Item.Type` (`MainMovie`, ...) and `Item.Title`, which names cuts ("Alien Director's Cut"). A disc can list two `MainMovie` titles, one per cut. The repository is about 1.6 GB with its images and history. This lets you identify a disc **by its shape** (which playlists, how long), which is far more reliable than its label.

**Radarr/Sonarr Manual Import.** The API the web UI's "Manual Import" button uses: scan a folder (`GET /api/v3/manualimport?folder=…`), then send a `ManualImport` command naming the movie (or episodes), the quality and `importMode: move`. Radarr then renames and files the file by its own rules. That keeps naming in one place, the user's \*arr settings.

---

## 4. Architecture

One Go program (decision D1), one process, one container. Inside it, packages with one job each:

```mermaid
flowchart TB
    subgraph discern [discern process]
      WEB[web<br/>UI + REST API] --> JOBS
      DRV[drive<br/>watch trays] --> JOBS
      JOBS[jobs<br/>state machine + queue] --> MKV
      JOBS --> IDN
      JOBS --> SEL
      JOBS --> IMP
      IDN[identify<br/>label, lookups] --> DDB
      SEL[selector<br/>pure decision logic] --> DDB
      DDB[discdb<br/>local index]
      MKV[makemkv<br/>run + parse]
      IMP[importer<br/>radarr, sonarr, library]
      JOBS --> STORE[(store<br/>SQLite)]
      MET[metrics + logs] -.-> JOBS
    end
    MKV --> BIN[makemkvcon]
    IMP --> ARR[Radarr / Sonarr API]
    DDB --> GIT[TheDiscDB data]
```

| Package | Responsibility | Talks to the outside? |
|---|---|---|
| `drive` | Notices discs going in and out, reads the label, ejects. | Linux sysfs and ioctl |
| `makemkv` | Installs MakeMKV, runs `makemkvcon`, parses robot output into Go types, reports progress. | the `makemkvcon` process |
| `discdb` | Keeps a local copy of TheDiscDB's data and an index to look discs up by shape. | git/HTTPS, once a day |
| `identify` | Turns a scan into "which movie or show is this": label clean-up, editions, TheDiscDB, Radarr/Sonarr lookup. | Radarr/Sonarr lookup API |
| `selector` | Decides which titles to rip and how sure it is. **Pure functions: no I/O.** | no |
| `importer` | Radarr, Sonarr and "library" (no \*arr) targets behind one interface. | Radarr/Sonarr API, filesystem |
| `jobs` | The state machine that moves a disc through the steps, one worker per drive. | via the packages above |
| `store` | SQLite: jobs, their history, settings. | the database file |
| `web` | Server-rendered pages and a JSON API on the same data. | HTTP |
| `metrics` | Prometheus counters and histograms, structured logs. | `/metrics` |

**Why these boundaries.**

- **`selector` has no I/O.** Everything it needs (the scan, the TheDiscDB candidates, the library state) is passed in as plain data, and it returns a decision with reasons. That makes the most important logic the easiest to test and to benchmark: run it on about 3,000 discs in under 3 seconds, no drive needed.
- **`makemkv` is the only package that knows MakeMKV exists.** Everything else sees `Disc` and `Title` structs. If MakeMKV changes its output, one package changes. Tests replace it with a fake that replays recorded output (section 13).
- **`importer` is an interface.** Radarr, Sonarr and Library each implement `Plan(job) → ImportPlan` and `Apply(plan) → Result`. The job logic does not know which one it is talking to, so offering "with or without Radarr" is one setting, not two code paths. Adding another target later does not touch the job logic.
- **One worker per drive.** Each drive gets its own goroutine, so two drives rip at once. They share one MakeMKV install and one database.

**Repository layout** (Go convention: `cmd/` for programs, `internal/` for packages no one else may import):

```
cmd/discern/          the server
cmd/discern-bench/    the title-selection benchmark (section 8)
internal/drive/  internal/makemkv/  internal/discdb/  internal/identify/
internal/selector/  internal/importer/  internal/jobs/  internal/store/
internal/web/  internal/metrics/
testdata/             recorded makemkvcon output, small TheDiscDB samples
deploy/               Dockerfile, compose example, TrueNAS notes
docs/                 this file, ADRs, user guide
```

---

### How v0.1 is wired

```mermaid
flowchart LR
    W[drive.Watcher] -->|disc in| A[app.App]
    UI[web UI] --> A
    A --> E[jobs.Engine]
    E --> S[steps.Steps]
    S --> M[makemkv.Runner]
    S --> I[importer.Radarr]
    I --> R[radarr.Client]
    E --> D[(store)]
    A --> D
```

- **`cmd/discern`** reads the settings, installs MakeMKV if needed and writes its key (section 9.1), builds the parts and starts them. `discern healthcheck` is the image's health check. On SIGTERM it stops the web server first, so nobody starts new work, then gives running jobs 6 s to reach a safe point. The whole shutdown fits in 8 s, inside the 10 s Docker allows after SIGTERM. A rip stops and resumes at the next start; an import finishes.
- **`internal/app`** is the glue:
  - it starts a job's run when a disc goes in or the user approves or retries;
  - it resumes unfinished jobs at start;
  - it ejects the disc when a job is done;
  - it reports health: the database, makemkvcon and Radarr.
- **`internal/steps`** is the real `jobs.Steps`:
  - **Select** asks `internal/selector` (section 7) with TheDiscDB's index in use, if there is one. The engine saves its decision with the job, and takes TheDiscDB's movie when the disc's name found none (decision D47). It never rips on its own yet (decision D40).
  - **CheckDisc** first asks the drive watcher whether the tray has changed since the job's scan; the watcher counts every tray change that could swap a disc (to or from tray open, empty or unreadable; a spin-up flip isn't one, decision D83). If not, the disc can't have been swapped, and nothing is read. Otherwise (a tray change, a restart, or a system where drives can't be watched) it rescans and compares the result with the job's scan. A label alone can't tell discs apart, because generic labels are common.
  - **Rip** rips each chosen title into its own subfolder (the watchdog needs an empty one) and moves the file up into the job's folder.
  - **Verify** checks that there is one file per title, and that each is 70–110% of the size the scan gave it. A rip that stopped early fails here: the Kill Bill stall was under 1%. The bounds are wide until real rips have been measured. With languages chosen (decision D24) the file is smaller by the tracks left out, which the scan's size still counts, so the floor is 30% then. Verify also reads each file's tracks with `mkvmerge -J` (in the image; headers only): it must be a Matroska file with video, and with audio if the title has any on the disc. That is what stops a rip without sound from being imported. It also fails a rip that kept a language's audio but lost that language's lossless track (TrueHD, DTS-HD Master Audio, PCM or FLAC) when the scan's title has one: v0.1.3 kept only Star Trek III's AC-3 copy of its TrueHD 7.1, and Verify passed it. A language with no audio in the file was left out on purpose and isn't checked. Where mkvmerge is missing (a development PC) Discern says so at start and checks size only.
- **`internal/drive`** asks the kernel for the tray state (`CDROM_DRIVE_STATUS`) every 2 s.
  - Only a disc going in starts a job: the drive reads "disc ready" after it was seen with no disc (tray open, or closed and empty) or couldn't be read. A drive that goes from "disc ready" to "not ready" and back, as it does while its disc spins up, still holds the same disc, since no disc can change without the tray opening (decision D83); the log says "the tray didn't open, so it is the same disc". A disc already in the tray when Discern starts, even one still spinning up, is left alone, because it may be one that was finished before a restart. The UI's Scan disc button starts it.
  - A disc that goes in while the drive's job is further on (ripping, say) is remembered, and the dashboard marks the drive "new disc waiting". It gets its own job as soon as the current one ends (done, failed or cancelled), and it isn't ejected when the old job finishes. A scan that reads the drive after the watcher saw that disc go in has read that disc, so it is forgotten (decision D82): otherwise the same disc would be scanned again once the job ended. The watcher counts every tray change that could swap a disc (the tray generation); a read notes the count it began at, once the watcher has seen the drive ready, and a waiting disc that went in at or before that count is the one read. CheckDisc's rescan counts too when it finds the job's disc. A failed scan reads nothing, so its waiting disc still gets a job of its own.
  - A drive with no disc (its tray opens, or it reads as closed and empty, also at Discern's start) cancels the drive's job if it is waiting for approval, with "the disc was taken out" as its note and in its history, and forgets a disc waiting for the drive (decision D58). A disc that goes in while a job waits for approval replaces that job ("another disc went in"). A swap so fast that the watcher never saw the tray open or the drive empty (opened, swapped and shut within one 2 s poll) isn't noticed at all (decision D83): neither here nor by CheckDisc, whose tray count doesn't move. The next disc in, or the same one put back, starts a fresh job. A job in any other state is left to its step: a scan reports the disc it couldn't read (the tray isn't always locked while MakeMKV reads: it was opened during job 3's scan on the homelab), and a rip checks its disc before it starts.
  - Every change of a drive's state is logged (`drive state`, with `from`, `to` and the tray generation `tray_gen`), as is a drive's first read that gives a state (a failed read logs only its error). A tray opening and closing shows in the log even when no disc goes in, and a scan's read can be matched to a generation (decision D82).
  - On Windows and macOS there is no drive control: the Scan button is the only way to start a job.
- **Running it without hardware.** `cmd/fake-makemkvcon` and `cmd/fake-radarr` stand in for MakeMKV and Radarr. The README shows how to run the whole app with them, and `internal/app`'s end-to-end tests do the same.

## 5. A disc's journey, step by step

1. **Detect.** `drive` checks each tray every 2 s through the kernel (`/sys/block/srN` and the `CDROM_DRIVE_STATUS` ioctl). It deliberately does **not** ask MakeMKV to list drives: that makes MakeMKV query every drive and can disturb a rip in progress (ARM and Rexarr both document this).
2. **Scan.** `makemkvcon -r --cache=1 info dev:/dev/sr0 --minlength=0` gives every title. Discern keeps short titles too, because they help identify the disc by shape.
3. **Identify.** In order of strength:
   1. TheDiscDB `ContentHash`, if one can be computed from the disc (to be confirmed, see open questions).
   2. TheDiscDB **shape match**: a disc whose titles line up with ours by playlist file, segment map, duration (±2 s) and size.
   3. The disc label, cleaned (`SOLO_A_STAR_WARS_STORY` → "Solo a Star Wars Story"), and searched:
      - **Radarr target:** through Radarr's lookup. Radarr proxies TMDb, so users need no separate TMDb key.
      - **Library target:** TheDiscDB's own `tmdb.json` covers the discs it knows. For the rest, Discern searches TMDb directly, which needs the user's free TMDb API key. Without one, unknown discs always go to Needs you.
4. **Select.** `selector` returns the titles to rip, a confidence level and the reasons (section 7).
5. **Decide.** With auto-import on, a disc that passes the auto-import rules (section 7, decisions D60, D61) is ripped without asking. Otherwise, and always while auto-import is off or on trial, the job waits in **Needs you** with the evidence shown.
6. **Rip.** `makemkvcon -r --progress=-same mkv dev:/dev/sr0 <title> <staging>` for each chosen title, into a per-job staging folder. Progress goes to the UI and to metrics. The **rip watchdog** watches the process the whole time. If the rip stalls, the job switches to the backup-and-remux strategy (section 9.3).
7. **Verify.** Check each file's duration and size against the scan, and that it has video and the expected audio. A short or empty rip fails here, not after import.

**Finishing is an event, not a silence.** Discern starts `makemkvcon` itself, so it knows when the process exits and with what result. A rip counts as finished only when the process exits successfully **and** the verify step passes. "The file stopped growing" never counts: that rule once announced a stalled 640 MiB rip as finished. Until verified, files stay in staging, where nothing else looks.
8. **Import**, through the target chosen in settings:
   - **Radarr:** look up the movie and add it unmonitored if missing. Scan the staging folder through Manual Import and send the import. Wait for the command, then confirm the movie now has a file of the expected quality.
   - **Library:** build the path from a naming template and move the file there. The default (Plex) is `Movies/Title (Year) {tmdb-123}/Title (Year) {tmdb-123}.mkv`, with `{edition-…}` added for editions. There is a Jellyfin preset as well. Discern then confirms the file is in place with the right size. It refuses to overwrite an existing file, and can optionally ask Plex or Jellyfin to rescan.
9. **Finish.** Eject, notify (webhook or Apprise), clean the staging folder.

**Staging lives on the same filesystem as the library**, so the final move is a rename: instant, atomic (a file is either fully there or not at all), and no double disk space. Discern checks this at startup and warns if it is not true, when `DISCERN_LIBRARY_DIR` tells it where the library is: it compares the two folders' filesystem device ids.

---

### How the Radarr import is built (v0.1)

`internal/radarr` is a small client for the API calls Discern needs. `internal/importer` uses it. The flow keeps the lessons of the pipeline Discern grew out of.

**It refuses before sending anything:**
- a job with no movie;
- an empty staging folder;
- more than one file (v0.1 imports one title per movie);
- a movie Radarr already has a file for (there are no silent replacements);
- a video size it can't name a quality for;
- a folder outside the staging mapping.

**Then it imports:**
1. Ask Radarr to scan the job's staging folder, and use Radarr's own entry for the file. That way the path and languages are what Radarr itself read. This comes first, so a wrong path mapping fails before anything is added to the library.
2. If a Manual Import for this file is already running (a retry after a timeout), wait for that one instead of starting a second.
3. Otherwise, add the movie if it is missing. It is always added unmonitored, with no search, so Discern never makes Radarr download anything. That rule is in the client itself: a caller can't turn it on.
4. Set the movie and the quality on the entry. The quality object is Radarr's own, from its quality definitions, never built by hand. It goes in wrapped as Radarr's `QualityModel`, `{"quality": …, "revision": …}`, keeping the revision from Radarr's own scan entry. Sent bare, Radarr 6.4.4 files the movie as "Unknown": the first real import did exactly that (2026-11-13), and the fake Radarr, which had copied Discern's mistake, now follows Radarr's published API definition. The release group is cleared, since Radarr would otherwise read one from the staging folder's name. The grade is the higher of what the video's width and height say: a scope film stored as 1920x800 and an anamorphic 1440x1080 Blu-ray are both `Remux-1080p`. The entry also gets the file's audio languages (decision D27): read from the file itself with `mkvmerge -J`, the same read Verify made a moment before, and matched by name to Radarr's own list (`GET /api/v3/language`). Radarr can't tell them from a rip's name and files as "Unknown" otherwise. They are read before the movie is added, like the scan, so a failed read leaves nothing behind in Radarr. A language Radarr doesn't list is left out and logged. The names were checked against Radarr 6.4.4's own `Language.cs`: all but Malay are there, and Discern can name thirteen more languages than the Settings page offers, so a file's list is whole.
5. Send a Manual Import with `importMode: move`.
6. Wait for *that* command's ID, not Radarr's whole queue. A few failed status checks in a row (Radarr restarting) are tolerated, because the command keeps running in Radarr regardless.

**It verifies the import happened.** Radarr has to say the movie has a file of the expected quality, *and* the file has to have left staging.

**Path mapping.** Discern and Radarr usually mount the same storage at different places. `PathMap` translates the staging folder, and refuses anything outside it, so it doubles as the guard on what Radarr is asked to import.

**Safe to rerun.** An empty staging folder plus a movie whose file Radarr added *after the job started* means the import already happened, before a crash or a failed check. `Import` sends nothing then, but still checks the file: a Retry can't call an import filed as Unknown done. Any known quality passes, because the user may have set a different one in Radarr on purpose. Discern doesn't correct a wrong quality itself: the job's error says to set it under Manage Files in Radarr and retry. If the movie's file is older than the job, it's the user's earlier copy: the rip has gone missing, and that is an error, not a success.

**Identify.** `internal/identify` cleans the disc label:
- `SOLO_A_STAR_WARS_STORY` becomes "Solo A Star Wars Story";
- disc words (`UHD`, `D1`, `Disc 1`) are dropped;
- a trailing `THE` moves to the front;
- an edition is set apart, but only at the end of the label, after the title ("Watchmen- Ultimate Cut"). Edition words elsewhere are part of the title: `UNCUT_GEMS`, `THE_FINAL_CUT`;
- a year counts only in brackets ("Spider-Man 3 (2007)"). A bare number is part of the title: `BLADE_RUNNER_2049`, `1917`;
- a generic label (`DVD_VIDEO`, `BD_ROM`, `VIDEO_TS`, `LOGICAL_VOLUME_ID`) gives no search term at all.

MakeMKV's disc name is searched first, then the volume label if the name finds no movie. The name is the studio's full title from the disc's metadata; the volume label is often abbreviated. On the first homelab discs `STAR_TREK_I_TMP` and `STAR_TREK_II_TWOK` found nothing, while the names "Star Trek I: The Motion Picture" and "Star Trek II: The Wrath of Khan" found the films (v0.1.2; the label used to go first). A name and label that clean to the same term are searched once. Radarr's TMDb lookup does the search. A result counts only if its title shares a meaningful word with the term (`identify.TitleFits`): Radarr's top hit can be a fuzzy match, and the old homelab pipeline once imported a rip as the wrong film. A year in either label picks among results. Bonus discs' names ("Special Features", "Bonus Disc") and terms over 100 characters say nothing, so they aren't searched; disc names are untrusted. A failed search doesn't stop the other term from being tried. A raw label is never searched, since a generic one would match a random film. No match, or no usable label, is not an error: the user picks the movie in Needs you.

**API key.** It is sent in the `X-Api-Key` header, never in a URL, so it can't end up in a log line or an error message.

## 6. Jobs, state and recovery

```mermaid
stateDiagram-v2
    [*] --> Detected
    Detected --> Scanning
    Scanning --> Identifying
    Identifying --> Selecting
    Selecting --> NeedsYou: unsure
    Selecting --> Ripping: confident
    NeedsYou --> Ripping: user chose
    NeedsYou --> Cancelled
    Ripping --> Verifying
    Ripping --> Stalled: watchdog
    Ripping --> BackingUp: chosen, or stalled before
    Stalled --> BackingUp
    BackingUp --> NeedsYou: not enough space
    BackingUp --> Remuxing
    Remuxing --> Verifying
    Verifying --> Importing
    Verifying --> WaitingForSet: a part of a set
    WaitingForSet --> Joining: every part is in (the last to arrive)
    WaitingForSet --> Done: another part joined the set
    WaitingForSet --> Cancelled: the set is cancelled
    Joining --> Importing
    Joining --> Failed: tracks differ, or no room
    Importing --> Done
    Scanning --> Failed
    Ripping --> Failed
    BackingUp --> Failed
    Remuxing --> Failed
    Verifying --> Failed
    Importing --> Failed
    Failed --> Ripping: retry
    Done --> [*]
```

- **Every transition is written to SQLite before the next step starts.** The database is the source of truth, not memory.
- **On restart**, each unfinished job is resumed by its state:
  - `Ripping`: the partial file is deleted and the rip starts again. A half-written rip is never trusted.
  - `BackingUp`: the partial backup folder is deleted and the backup starts again.
  - `Remuxing`: the partial MKV is deleted and the remux runs again from the backup, which is complete at this point.
  - `WaitingForSet`: stays waiting, with the finished part kept in staging.
  - `Joining`: the partial joined file is deleted and the join runs again from the parts, which are kept until the joined file is verified.
  - `Importing`: ask Radarr first whether the movie already has the file. Import steps are **idempotent**: running one twice does no harm, because each checks before acting.
  - `NeedsYou`: stays waiting.
- **Clean shutdown.** On `SIGTERM` (what `docker stop` sends), stop taking new discs, let a running import finish, and stop a running rip cleanly. The job is then resumed at the next start. The whole shutdown fits in 8 s (2 s for the web server, 6 s for jobs), inside the 10 s Docker allows after SIGTERM before it kills the container. A job still running then is safe to cut off: its state is saved, an interrupted rip starts again, and an interrupted import is picked up by the next start (the importer recognises a finished import, and joins one still running in Radarr).
- **One job per drive at a time.** A second disc in the same drive is only seen after the first job leaves the drive. The database enforces this too: a partial unique index on `jobs(drive)` covers only active states, so no bug in Go code can start two jobs on one drive.

### How it is built (v0.1)

- **The state machine is a table.** `internal/jobs/state.go` lists, for each state, the states it may move to. The engine refuses any other move. v0.1 had the states up to `Done`, `Failed` and `Cancelled`; v0.2 adds `Stalled`, `BackingUp` and `Remuxing` for the fallback (decision D65). `WaitingForSet` and `Joining` come with multi-disc movies (decisions D74-D81).
- **Every step is safe to run again,** so recovery needs no special code. After a restart, the engine runs the step that the saved state names:
  - Scan, identify, select and verify only read.
  - Ripping always starts by emptying the job's staging folder.
  - Import must check before it acts.
- **The disc is checked before every rip.** The user may have swapped discs while the job waited for approval, or while Discern was stopped. `Steps.CheckDisc` compares the drive's disc with the job's scan. On a mismatch, the job fails, and a retry starts over with a fresh scan.
- **Cancel and Run exclude each other.** Cancel takes the job's run slot while it works, so a Run starting at the same moment gets `ErrRunning` instead of starting a rip on a job that is being cancelled.
- **Progress has one writer.** Only `SetProgress` writes it. `Move` saves the fields the engine owns and leaves progress alone, so saving an older copy of a job can't wipe out how far the rip got.
- **Saving is compare-and-swap.** `Store.Move` updates the row only `WHERE id = ? AND state = ?` (the state the engine last read), and records the history event in the same transaction. A stale copy of a job can never overwrite a newer state.
- **Interrupted is not failed.** If a step stops because Discern is shutting down or the user cancelled, the job stays in its state and resumes later. Only a step's own error moves it to `Failed`. Retry resumes at the step that failed: `Ripping`, `Verifying` or `Importing`. A failed scan, identify or select starts again from `Detected`.
- **An import that has started finishes.** `Importing` can't be cancelled, and the import step runs on a context that ignores cancellation (the importer has its own timeouts). This keeps Radarr and Discern agreeing about where the file is.
- **Dependency direction.** The engine defines the `Store` interface it needs, and `internal/store` implements it with SQLite. The engine never sees SQL, and its tests run against the real store in a temporary file.
- **SQLite details.** Pure-Go driver (`modernc.org/sqlite`), WAL journal and one connection: SQLite allows one writer at a time anyway, and a single connection rules out lock errors between Discern's own goroutines. Migrations are embedded SQL files, counted with `PRAGMA user_version`, each applied in its own transaction. Tables are `STRICT`, and times are Unix milliseconds in UTC.

### Movies split across discs

Some releases split one movie over two discs (for example the UHD *Kill Bill: The Whole Bloody Affair*, disc 1 and disc 2). Radarr holds **one file per movie**, so importing disc 1 alone would make disc 2 look like a replacement (decision D12). Pulled forward from v0.4 (decision D74), after the first real disc to need it.

- **You confirm what Discern suggests** (decision D75). The review page has "Part _ of _". Clues fill it in: "Disc 1", "D1" or "Part 1" in the volume label or disc name, and a main title well under the movie's runtime from Radarr's lookup (Kill Bill disc 1: `THE_WHOLE_BLOODY_AFFAIR_UHD_D1`, "Disc 1", 1:52:43 of about 4 h 7 min). You confirm, change or clear it, and can set it on any disc. A disc marked as a part never auto-imports.
- **A job per disc, in a set** (decision D76). Each disc keeps its own job: scan, rip, the fallback and verify run as for any disc. A set (migration 007, `disc_sets`) records the movie, the number of parts and each part's job. A verified part that isn't the last waits in `WaitingForSet` with its file in staging. That state doesn't hold the drive, so the next disc can go in. The last part's job joins the set and imports it, and the other parts' jobs then end as Done ("joined into job N").
- **Any order** (decision D77). Each part records its number, and the join appends them 1, 2, … once every number is in. A second disc for a part number already in is refused, naming the job that holds it, unless that disc failed: then approving the new disc as that part is the choice of which to keep, and only the failed job is cancelled ("replaced by job N"), not the set.
- **Found by movie** (decision D78). A disc approved as part 2 of 2 of TMDb 414419 joins the open set for that movie with that part count, or starts one. Two open sets for the movie, or a part count that differs, go to Needs you with the sets listed.
- **The tracks must line up** (decision D79). Before joining, the parts' tracks are compared one to one: the same number, order, codecs and languages. If they differ, or mkvmerge refuses to append (for example Dolby Vision headers that differ), nothing is joined: the join fails with the difference shown, and Retry joins again. (Chosen as "Needs you"; built as a failed join, because Needs you is answered by approving titles, which a join has none of.)
- **All or nothing** (decision D80). Cancelling any part, or the set, cancels every part and deletes their files from staging. A half movie never reaches Radarr.
- **Room first** (decision D81). The joined file is as big as the parts together and is written next to them. Before joining, staging must have that much plus 5 GB free; if not, the join fails saying how much is missing, and Retry joins again once there is room. The parts' files are deleted only after the joined file is imported.
- **The join.** `mkvmerge -o joined.mkv part1.mkv + part2.mkv`: chapters continue across the join, and the first part's default flags (decision D73) carry over. The joined file must have part 1's tracks and the parts' length together (within 2 seconds), then the job imports the one file.

**How it is built (v0.2).**

- **States** (`internal/jobs/state.go`). A verified part moves to `WaitingForSet`. Neither it nor `Joining`, nor a joining part's import, holds the drive: the join reads only staging, and migration 007 rebuilds the one-job-per-drive index without them. The part then checks whether every part of its set is in and waiting; the last to arrive moves to `Joining`. Two parts verified at once on two drives can both find the set complete: a unique index lets only one of them join (`jobs.ErrSetJoining`), and the other goes on waiting. After the import the joiner ends the other parts as Done ("joined into job N"). A disc that becomes a waiting part is ejected when eject is on, as a finished disc is (not again when it is run at the next start). No drive is ejected while another job holds it: the next disc may be in it and ripping when a joiner finishes. Waiting and joining parts are listed with the recent jobs on the dashboard, since they hold no drive.
- **The set** (migration 007). `disc_sets` holds the movie, the part count and whether the set is open, imported or cancelled; each job stores its set and part number. A unique index allows one live disc per part number (`jobs.ErrPartTaken`), so the database itself refuses a second disc 2. `Store.OpenSet` finds or starts the movie's open set in one transaction and refuses two open sets, or another count (`jobs.ErrSetUnsure`).
- **Approval** (`Engine.Approve`, its `part` argument). A part must be one title, part n of 2 to 9, and needs the movie. Approving again without a part keeps the part a job has, so a part back in Needs you (a backup short of room) stays in its set. An approval refused after it started a set closes that set again. A failed scan's Retry forgets the part, as it forgets the strategy: the disc is approved again.
- **The join** (`steps.Join`). Each part's staging folder must hold one MKV. mkvmerge identifies each (`-J`) for its tracks and length, staging's free space is checked, mkvmerge appends them into `<staging>/<joiner>/joined/`, and the joined file is identified again. The fake mkvmerge appends too (`a.mkv + b.mkv`) and gives an MKV 1 ms of length per byte, so the length check can be tested.
- **Recovery.** Parts waiting for or joining their set are run again at start (`Store.WaitingJobs`): a complete set is joined, and a part whose set another part imported ends Done. A join that crashed starts again from the parts, after checking the set still has exactly its parts, the others waiting. Start-up tidying keeps the posters and diagnostics bundles of waiting parts.
- **Cancel.** Cancelling a part cancels the set's joining part first: cancelled, it can't go on to import, and if it is importing already its cancel fails before any other part is touched.
- **The suggestion** (`selector.SuggestPart`, pure). The name clue is "Disc 1", "D1", "Part 1" or "Pt 1" as a word of its own in the disc's name or volume label, with an optional "of N" (2 when there is none). The length clue is one chosen title of 40 minutes or more under 60% of the film's runtime, which Radarr's lookup gives (TMDb's, in `jobs.Movie.Runtime`). With the runtime known, the main title must be short, so a two-disc edition whose disc 1 holds the whole film isn't suggested; without it, "Disc 1" or "D1" alone suggests a part, but "Part 1" doesn't, since whole films are called that (Deathly Hallows: Part 1). A part number the movie's own title carries doesn't count either. The movie is the one the review page will approve: picked on the page, or the job's. The length alone suggests "part ? of 2". The 40-minute floor leaves out extras discs. The reason quotes at most 80 characters of the disc's name.
- **Auto-import holds** (`selector.Unsure`): a disc the suggestion fires on never imports alone, however sure TheDiscDB is.
- **The review page** has "Part of a movie split across discs": ticked and filled in from the job's part, or from the suggestion with its reason, and dimmed until ticked (`toggle.js`). Unticked, the approval sends a zero part, which takes the disc out of any set. The numbers aren't required in the form (without the script, the group isn't disabled, and a required empty field would block every approval); the server checks them. A refused approval keeps what the user typed. The review page has its own Cancel, "Cancel the set" for a part.
- **The pages.** A waiting part says "Part 1 of 2: waiting for the other discs" on the dashboard's recent list and on its page, which lists the set's discs (those not ripped yet too) and offers "Cancel the set". A join shows a progress bar and refreshes every 2 seconds, like a remux. The joiner's note says "joined 2 discs into one file"; the other parts' say "joined into job N".

---

## 7. Title selection

This is the part that makes Discern worth using. The selector (`internal/selector`, decision D43) collects **evidence**, strongest first, and either agrees on a choice or holds for the user. It is one pure function, `selector.Decide`, so the app and the benchmark (section 8) run the same code.

**Evidence, strongest first:**

| Evidence | Why it is strong or weak | What it gives |
|---|---|---|
| TheDiscDB names one title `MainMovie` on a disc that matches ours by shape | Someone ripped this exact pressing and checked it. Matching by playlist file and segment map survives MakeMKV numbering titles differently, a real problem seen in practice. | **High** |
| After the decoy checks, only one title is feature-length (45 minutes or more) | On a normal disc this is the movie. On TheDiscDB's discs it is wrong on none of the 2,512 it would act on (section 8), with the check for a shorter, richer title (decision D52). | **Medium** |
| MakeMKV marks a title as the main feature (`SEG_MainFeature`) | It ran the disc's own menu logic. Usually right on fake-playlist discs, but it can fail or be missing, and TheDiscDB's records don't keep it, so the benchmark can't measure it. | It chooses the pre-ticked guess among several long titles, and **holds** when it marks another video, whether or not it marks the pick too. It never decides alone. |
| Longest title, then most chapters, then the largest | The fallback, wrong on 4.6% of discs. | A pre-ticked guess, always with a hold (**Low**) |

**Confidence and holds** (decision D44). **High** and **Medium** are as above. Any hold makes it **Low**: the selector still pre-ticks its best guess, but says why it wouldn't act alone. The holds today:

- TheDiscDB lists two or more `MainMovie` titles (decision D41): nothing is pre-ticked; the titles are listed first with TheDiscDB's names, and approving without one asks for a cut (decision D49).
- TheDiscDB's movie isn't the one the disc's name found (decision D47).
- A feature-length title isn't in TheDiscDB's record of the disc (could be another cut).
- After the decoy checks, two or more feature-length titles remain ("perhaps another cut, or a decoy"); three or more within 2% of each other's length are named as decoy playlists.
- No feature-length title, or none that passes the checks.
- MakeMKV marked another video as the main feature, instead of the pick or as well as it.
- Discs of two or more movies in TheDiscDB fit the scan, so the match fails closed (`discdb.Index.Lookup` names them): a double feature filed under each of its films. The page names the movies instead of saying TheDiscDB doesn't know the disc.
- A shorter title of 20 minutes or more carries over 1.25 times the pick's data per second (decision D52): the film may be under 45 minutes. *Frosty the Snowman* is a 25-minute TV special on a disc whose only title over 45 minutes is a 47-minute documentary at two thirds of its bitrate.
- TheDiscDB's record looks wrong (decision D53): its one main title is under 45 minutes, while a title it leaves unclassified is feature-length and more than twice as long. Its classes aren't trusted then, and the scan decides. TheDiscDB's 4K record of *The Woman King* names a 9:48 extra as the movie; it is the only record in the catalogue this flags, and without the check Discern pre-ticked the extra at High.

When TheDiscDB knows the disc but names no main title (decision D48; about 245 discs), its movie is still used, the titles it classifies as anything else (`Extra`, `Trailer`...) are ruled out, and the scan decides, at most Medium. They stay ruled out in the last fallback too, when no title is feature-length.

**Checks that remove decoys** (decision D45), measured on TheDiscDB's discs:

- **Duplicates.** The same length (±0.5 s) and size (±0.1%) is the same video through another playlist: counted once, keeping the one MakeMKV marked.
- **Too little data.** A feature-length title under 3 Mbit/s, or under half the bitrate of the disc's richest feature-length title, is an extra or a loop. A fixed floor alone catches 1 of the 129 discs where the longest title is wrong; the relative test is what works, because long making-ofs run at 5–17 Mbit/s against the film's 20–100. The leanest real main movie in TheDiscDB is 3.6 Mbit/s.
- **Lookalikes.** Three or more feature-length titles within 2% of each other's length mean a fake-playlist disc. DESIGN first said "the same clips in a different order", but fake playlists use different clip numbers, and that test found none.
- **No play-all check.** "A title whose segment map is the others joined together" was planned, but on 60 movie discs the film itself is such a title (an intro or a studio logo per language, then the film), and the check took wrong picks from 2 to 62. It comes back for TV (v0.3), where a play-all of episodes is the decoy.

**Where TheDiscDB's data comes from** (decision D38). A workflow in Discern's repository (`.github/workflows/discdb-index.yml`, with a shallow, blob-less, sparse clone of just the disc records) pulls TheDiscDB's data every day, keeps only the fields the selector needs (no images, no track lists), and publishes the result as a compressed index of a few MB with its SHA-256, crediting TheDiscDB under its MIT licence. It is the files of the pre-release `discdb-index`: `discdb-index.json.gz`, its `.sha256` (uploaded last) and TheDiscDB's licence. Discern (`discdb.Catalog`) loads its saved copy from `/config/discdb/` at start, then checks the published checksum at start and once a day, downloading the index only when it changed. It checks the checksum and the contents, and keeps the last good copy: offline, it uses what it has, a bad download is never used, an index of older data than the one in use is refused, and a failed refresh is tried again an hour later (logged as a warning once, then quietly while it keeps failing the same way). The index is dated by TheDiscDB's commit, not by when it was built, so unchanged data gives the same bytes and isn't downloaded again; runs of the workflow queue rather than overlap. The checksum proves the download is whole, not where it came from; the signature proves where (decisions D42, D59). The workflow signs the index's bytes with an Ed25519 key kept as the GitHub secret `DISCDB_SIGNING_KEY` (`discern-index -sign`, which also checks the signature against the key Discern trusts, so a wrong key publishes nothing) and uploads `discdb-index.json.gz.sig` before the checksum. Discern checks the signature against the public key in its binary (`discdb.PublicKey`, Go's `crypto/ed25519`) before it reads a download, saves it next to its copy, and checks the copy again at every start. An index without a valid signature isn't used at all; a copy saved by Discern before v0.2.2 has none, so it is downloaded again once. A new key needs a new release. `DISCERN_DISCDB_URL` points elsewhere (only to a copy of Discern's published files, since the index must carry Discern's signature), or `off` turns it off. Discern works without the index: it isn't a readiness check, and the dashboard's System list says whether it is there.

**Matching a disc** (decision D39) is by shape, from the scan alone: a known disc matches when nearly all its titles line up with the scan's by playlist file, segment map, length and size, and nearly all the scan's long titles line up with it. Nearly all the running time of the scan's titles of 20 minutes or more must line up too (decision D46): large 4K discs share hundreds of identical studio clips, and on counts alone a disc TheDiscDB didn't know matched another movie's (*1917* matched *Jaws*) with the films themselves unmatched. Playlist files and segment maps survive MakeMKV numbering titles differently. ContentHash may confirm a match later (open question 1).

**Two cuts** (decision D41). When the matched disc lists two `MainMovie` titles, the selector holds for the user with both named from TheDiscDB ("Theatrical Release", "Director's Cut"). It never picks a cut on its own; the cut picker builds on this.

**Output.** The decision is a `jobs.Selection`, saved with the job as JSON (migration 005), so the review page shows what made the choice even after the index changes:

```go
type Selection struct {
    Titles     []int              // pre-ticked; none when the user must choose
    Choices    []int              // cuts to choose between, none pre-ticked (D49)
    Confidence Confidence         // High, Medium, Low
    Reason     string             // one sentence: the first hold, or the decisive reason
    Reasons    []string           // the evidence, shown folded on the review page
    Holds      []string           // why it won't act alone; empty if it would
    Labels     map[int]TitleLabel // TheDiscDB's class and name for each title
    Movie      *Movie             // the movie TheDiscDB names, if it knows the disc
    Auto       bool               // rip without asking: auto-import is on and nothing is in doubt (D60, D61)
    Trial      bool               // auto-import is on trial and would have ripped it (D62)
    Agreed     *bool              // on trial: whether the user approved what Discern would have done
    Wait       string             // why auto-import, on or on trial, didn't act
}
```

The review page shows a badge (Known disc, Likely, Check), the holds, the reasons under "How Discern chose", TheDiscDB's name next to each title it knows, and "TheDiscDB says this disc is X. Use it" when its movie isn't the job's.

**Auto-import rules.** With auto-import on, the job continues on its own only when **all** of these are true (decisions D60, D61); `selector.Unsure` checks the first three, a pure function like `Decide`, and the select step (`steps.Select`) asks Radarr:

- High confidence with no holds: TheDiscDB knows the disc by its shape and names one main title, exactly one candidate remains after the decoy checks, and no second title of 45 minutes or more is unaccounted for.
- The movie found from the disc's own name (Identify, through Radarr's lookup) is the one TheDiscDB names. Two independent sources must agree; a disc whose name found nothing waits.
- An edition in the disc's name or label (Extended, Director's Cut, ...) is in TheDiscDB's name for the title, once the movie's own title is taken out of it: "Director's Cut" needs "Director" in it, and "Special Forces" doesn't name a Special Edition. Packaging editions (Collector's, Criterion) count too, so such a disc waits: fail closed.
- Radarr has no file for the movie yet. The import would refuse it anyway (no silent replacements), after an hour's rip; a Radarr that can't be asked is not a yes.

Medium (the scan alone) never acts alone: the benchmark scores only discs TheDiscDB has, so its 0 wrong is measured on the wrong discs to trust it. Without TheDiscDB's index (not downloaded yet, or refused), every disc waits, and says so. Settings that can't be read leave every disc waiting, as does a mode this version doesn't know (saved by a newer Discern): it fails closed for auto-import alone, and the other settings still apply. A disc ripped without asking says so in its note ("ripped without asking (auto-import): ...").

Anything that fails a rule goes to **Needs you** with the reason ("Not ripped on its own: Radarr already has Alien (1979)"), and the UI pre-fills its best guess. Auto-import is set on the Settings page (decision D63) and starts **off** in a fresh install. In `trial` every disc still waits; a disc that would have gone on its own says so on the review page, and when the user approves it Discern records whether they chose the same titles and movie (decision D62). The dashboard's System list shows the tally and links the jobs where the user chose differently (`Store.TrialTally`, read from the saved selections). Switching to `on` stays the user's call.

---

## 8. Measuring it: the benchmark

`cmd/discern-bench` runs the selector over TheDiscDB's movie discs and scores it. Each disc's record has the full title list as MakeMKV showed it, plus the answer (which title is `MainMovie`). That makes it a ready-made test set: 2,819 discs with one main movie, and 279 with two or more.

**The trap: testing on the answer key.** The selector *uses* TheDiscDB, so a naive benchmark would look up each disc and find its own answer: 100%, and meaningless. The benchmark therefore runs **leave-one-out**: for each disc, it hides that disc's whole release from the index, and every disc with the same `ContentHash` (a double feature is filed under each of its movies, so hiding one movie's release still left the same disc under the other), before asking the selector. That measures what happens with a disc TheDiscDB does not know, which is the case that matters. A second run with the index intact measures the "known disc" path.

**The data** (decision D50) is the published index (section 7), the same file the app uses. Each record becomes the scan MakeMKV would give. The records keep no chapters and no `SEG_MainFeature` mark, so the benchmark measures neither; the cross-check with the movie the disc's name finds isn't simulated either.

**Scores** (decision D50):

| Outcome | Meaning | Cost |
|---|---|---|
| Correct | picked the `MainMovie`, or the same video through another playlist (±0.5 s, ±0.1%) | none |
| Abstained | confidence Low: "needs you" | one question for the user |
| Wrong | picked another title, at High or Medium | a bad file in the library: the outcome to minimise |

Discs with one main movie are the gate. Discs with two or more are reported apart: asking is right there (D41), and picking one of the cuts alone is counted, not called wrong. Discs that name no main movie can't be scored, and neither can a disc whose answer looks wrong by the selector's own rule for a doubtful record (`selector.DoubtfulMain`, decision D53): it is listed as "not scored" instead. The rule decides, never a hand-kept list.

The target is about precision, not coverage: **under 0.5% wrong among the discs it acts on alone**, with as few abstentions as that allows.

**Results** (index of 2026-11-15, TheDiscDB commit `d27d3c9`):

| Discs with one main movie | Right | Asked | Wrong | Wrong when acting alone |
|---|---|---|---|---|
| Unseen by TheDiscDB (leave-one-out) | 2,512 (89.1%) | 306 (10.9%) | 0 | **0%** |
| Known to TheDiscDB | 2,804 (99.5%) | 14 (0.5%) | 0 | 0% |
| Baseline: longest title | 2,690 (95.5%) | 0 | 128 (4.5%) | 4.5% |

2,818 discs are scored; *The Woman King*'s 4K disc is not, because its answer looks wrong (D53). Of the 14 known discs asked, 6 are double features filed under both films, whose match ties. Before D52 and D53 there were two wrong picks: *Frosty the Snowman*, whose film is shorter than 45 minutes (now a hold, D52), and *The Woman King*, where the selector picked the film and TheDiscDB's answer was a 9:48 extra. That one was the answer's mistake, not the selector's; the dangerous part was the known-disc path, which pre-ticked the extra at High, and the benchmark couldn't see it, because it scored against the same wrong answer. Of the discs with two main titles, 219 are asked and 60 have one cut picked alone when unseen; 278 are asked when known.

**The CI gate** (decision D51). The `bench` job in `ci.yml` downloads the published index from Discern's own release (so a fork's CI uses it too) and checks its `.sha256`. It scores the commit before (on a push the previous commit, on a pull request its base), then this commit once, on that same file (`discern-bench -compare`, or `-gate` for the target alone). It fails if wrong picks went up, or if wrong is over 0.5% of the discs acted on. New data can't fail a commit that changed nothing, except by breaking the 0.5% promise, which is real news. Both tables go in the job summary. With no benchmark before (a tag, a new branch), only the 0.5% target is checked. That is a **regression gate**: the number in the README stays true. Building this part, the gate caught the planned play-all check taking wrong picks from 2 to 62 (section 7).

---

## 9. Running MakeMKV and keeping rips healthy

### 9.1 Install, key and process rules

- **Two parts, installed in two places** (decisions D6 and D14). MakeMKV for Linux comes as two tarballs:

  | Tarball | What it is | Licence | Where it goes |
  |---|---|---|---|
  | `makemkv-oss` | the libraries `makemkvcon` loads (`libmakemkv`, `libdriveio`) and two helpers, as source | LGPL or GPL, per file | compiled into the **image** at build time |
  | `makemkv-bin` | `makemkvcon` itself, prebuilt for amd64, arm64 and others, plus its data files and `blues.jar` | MakeMKV's EULA | downloaded at **first start**, into `/config/makemkv/<version>` |

- **The installer** (`internal/makemkv/install`) runs at every start, before the web server:
  - It does nothing unless `MAKEMKV_ACCEPT_EULA=yes`. Discern then stops with a message pointing to the EULA. Withdrawing the acceptance stops Discern using an existing install too.
  - If `/config/makemkv/<version>/installed.json` matches the pinned release and this CPU, it is done: a no-op.
  - Otherwise it downloads `makemkv-bin-<version>.tar.gz` (19 MB for 2.0.0) and compares its SHA-256 with the pin. The tarball is opened only after that check passes: verify before parse.
  - Once a newer release is out, MakeMKV moves the older one's files to `download/old/`. A 404 from the main folder sends the installer there, and the image build's `scripts/fetch-makemkv-oss.sh` too, with the same hash check. Found on 2026-12-10, when 2.1.0's release made the 2.0.0 image build fail.
  - It copies out five files by exact name (`bin/<arch>/makemkvcon`, the three data files, the EULA), laid out as MakeMKV's own `make install` does. `makemkvcon` finds its data in `../share/MakeMKV`, relative to itself.
  - It builds everything in a temporary folder and renames it into place, so an install is either complete or absent. The marker is written last. Leftovers of an interrupted install, and older versions, are removed.
  - Setting `DISCERN_MAKEMKVCON` turns the installer off and uses that program instead. This is for the fake `makemkvcon` in development.
- **Why the pinned hash is enough** (decision D15). MakeMKV signs a checksum file for each release (`makemkv-sha-<version>.txt`, clearsigned with GPG). The signature is checked when the pin is set, not at every install:
  - `scripts/update-makemkv-pin.sh` verifies the signature with `gpgv` against the pinned key, then writes the two hashes into `pin.env` and saves the signed file next to it.
  - It reads the hashes from `gpgv --output`, which contains only the signed text. Text added in front of the signed block still gets "Good signature" from gpgv, so a script that read the whole file could be fooled.
  - `TestPinMatchesSignedFile` repeats the check on every CI run: the signed file verifies with the pinned key, and `pin.env` holds exactly its hashes.
  - At install time, the hash pinned in the binary is stronger than the signature. It accepts only the exact file that was tested, not any file MakeMKV ever signed. This is how `go.sum` works: verify once when the pin is added, then compare hashes.
- **The pinned key.** MakeMKV doesn't publish its key's fingerprint, so trust comes from cross-checks, done on 2026-11-13:
  - `MakeMKV (signature) <support@makemkv.com>`, DSA 2048, created 2017-05-26, fingerprint `2ECF 2330 5F1F C0B3 2001 6733 94E3 083A 1804 2697`;
  - the same key from keyserver.ubuntu.com and keys.openpgp.org;
  - it signed both 2.0.0 (2026-09-21) and 1.18.4 (2026-06-15).
- **Version and updates** (decision D16). The pin is 2.0.0. A weekly workflow (`makemkv-update.yml`) runs the pin script and opens a pull request when a new release is out. A new Discern release then ships it, and the installer swaps versions at the next start. Old MakeMKV versions stop working after a while, so the pin can't be left alone for long.
- **When MakeMKV has expired** (decision D84). 2.0.0 stopped working without a key about 60 days after its release: makemkvcon exits with status 253 and MSG 5021 ("This application version is too old"). Such a failure has its own kind, `makemkv-expired`, which the failure page explains (add a registration key, or wait for the next version), and it isn't retried. A key that has itself expired is removed by MakeMKV at its first run, with MSG 5073 ("Your temporary key has expired and was removed. Please restart the application"), and that run fails with 5021 too; the next run, with no key, may work as an evaluation copy (seen on the NAS on 2026-12-05 and 2026-12-07). So a scan that gets 5073 runs once more at once, without taking one of the incomplete scan's attempts. Discern writes `MAKEMKV_KEY` again at every start, so an expired key there costs that one extra run after each restart: remove it, or replace it with a valid key.
- **Key.** `MAKEMKV_KEY` (or `MAKEMKV_KEY_FILE`) is written into MakeMKV's `settings.conf` as `app_Key` at every start. Other settings are kept, and an unchanged key writes nothing. The file is in `$HOME/.MakeMKV`, and the image sets `HOME=/config`. Keys with quotes, backslashes, spaces or control characters are refused, so a key can't break out of its quoted value. A settings page and a dashboard error for a missing or expired key come later.
- **Languages** (decisions D20, D24). Before each rip, Discern writes MakeMKV's track selection rule into `settings.conf` as `app_DefaultSelectionString`, built from the Settings page by `makemkv.SelectionRule`: video always; audio in the chosen languages, plus audio with no language or a title's only audio track; subtitles in the chosen languages (forced only, if set); commentary dropped unless kept; and 3D video dropped (`-sel:mvcvideo`), as MakeMKV's default does. Every audio track in a chosen language is kept (decision D28): a lossless track and its lossy copy, and a stereo track beside a surround one. v0.1.3 also had `-sel:(havemulti|havecore)`, copied from MakeMKV's `default.mmcp.xml`; MakeMKV ignores that file's selection, and its built-in default (`-sel:all,+sel:(favlang|nolang),-sel:mvcvideo,=100:all,-10:favlang`) has no such clause. With it, the first real rip with languages (Star Trek III, UHD) lost its TrueHD 7.1 track and kept only the AC-3 5.1 copy. With no languages saved, Discern removes its rule, so MakeMKV's default applies. A chosen title with no audio in those languages (a foreign film) keeps its own audio as well, for that rip only: its languages are added after the user's, and it is logged. The per-disc choice on the redesigned review page will replace that. The first audio language is the one the Settings page calls preferred; its track comes first. A per-rip `--profile` can't carry the rule: MakeMKV 2.0.0's `default.mmcp.xml` says the profile's selection tag is ignored since 1.12.4. Each language's weight is lowered by one step per rank, so weights stay positive however many are chosen. Checked on a real rip (v0.1.3, 2026-11-15): `makemkvcon` honours the rule from `settings.conf`; only English tracks were kept. Not yet checked: that lower weights come first, and what `nolang` and `single` match exactly (MakeMKV doesn't document them). Verify's track check is the safety net for both. **Two forms of the codes.** ISO 639-2 gives some languages two codes, and both turn up for one disc: a real UHD scan said `deu`, `fra`, `nld` (the /T form), while the Matroska file MakeMKV wrote says `ger`, `fre`, `dut` (/B). MakeMKV's rule accepts either, but Discern's own comparisons go through `lang.Canonical` (`internal/lang`), which gives the /B form. v0.1.3 compared them as text, so for French, German, Dutch and seventeen other languages every title looked foreign and nothing was trimmed. `und` (undetermined) counts as no language, as an empty code does: the rule's `nolang` keeps those tracks, and `und` never goes into the rule. The codes ISO 639-2 withdrew in 2008 (`scc`, `scr`, `mol`) are read as their replacements (`srp`, `hrv`, `rum`), for discs pressed before then. A code from the disc that isn't three letters is left out of the rule, not passed on: one odd code must not fail the rip.
- **Java** (decision D17). The image includes Debian's headless Java. `makemkv-bin` ships `blues.jar`, MakeMKV's runner for a disc's Java menu (BD-J), so Java does get used. Without it, the `SEG_MainFeature` evidence is missing on exactly the discs that need it. How much it adds to the image, and how often it matters, is still to measure (section 19).
- **Process rules.** One `makemkvcon` per drive. No drive listing while any rip runs. Each process gets a timeout, and output is read line by line as it streams, never buffered whole.
- **Errors by code.** Failures are recognised by MakeMKV's numeric `MSG` codes and turned into specific errors ("disc unreadable", "key expired", "drive not supported").
- **Incomplete scans fail closed.** MakeMKV can log read errors (`MSG 2003`) and skipped titles (`3016`, `5043`), then report "Operation successfully completed" and exit 0. On the first real run a UHD scan made while the drive was still spinning up had 1,204 read errors and 35 skipped titles, and its titles no longer matched a clean scan of the same disc. Two things now prevent that. Before every scan, Discern waits for the kernel to report the drive ready (`drive.WaitReady`: `CDROM_DRIVE_STATUS` polled each second for up to 2 minutes; a tray that is open or empty fails at once). And a skipped title, or a read error that says the drive was `NOT READY`, makes the scan an error (`makemkv.IncompleteScanError`). Other read errors alone don't: copy-protected DVDs (ARccOS, RipGuard) carry deliberately unreadable sectors that MakeMKV reads around on every scan, and a title it really can't read is reported as skipped. Scan and CheckDisc try an incomplete scan again after 30 s, up to 3 scans in all. If every attempt is incomplete, the job fails with the counts and MakeMKV's first message. A scratched disc with one unreadable extra therefore can't be ripped yet; an override is for later.

### 9.2 The rip watchdog

MakeMKV does not always fail loudly. A known case: MakeMKV 2.0.0 on a UHD disc whose video has a two-layer Dolby Vision stream (profile 7). The drive kept reading at about 17 MB/s, but the output file stopped at 640 MiB and never grew again. MakeMKV raised no error and estimated 40 hours left. Its debug log showed why: its 256 MiB read cache was full, waiting for main video and audio while only the Dolby Vision layer kept arriving.

Discern knows the process ID of every `makemkvcon` it starts. Every 10 s the watchdog compares two counters:

- **Bytes read** by the process, from `/proc/<pid>/io` (`rchar`: every byte its `read()` calls returned). During the real stall `rchar` and `read_bytes` both showed 17.2 MB/s. `rchar` also counts reads served from the page cache, which the fake makemkvcon relies on.
- Where there is no `/proc` (a Windows or macOS development machine), read counts are unknown. The watchdog then can't tell a stall from a hang, and only the hang rule applies, judged on output alone.
- **Bytes written**: the output file's size.

| Reading rises | Output grows | Verdict |
|---|---|---|
| yes | yes | healthy |
| yes | no, for 120 s | **stalled**: data comes in, nothing comes out |
| no | no, for 10 min | **hung**: nothing moves at all |

The thresholds are settings. Defaults are loose enough for a slow drive and the pause at the start of a rip.

On a verdict, the watchdog does three things:

1. **Saves the evidence:** MakeMKV's own debug log, the robot output so far and the counter samples, into the job's diagnostics bundle (`/config/diagnostics/job-<id>-<time>/`; the failure page offers it as a .zip, decision D37; written since v0.1.7, though v0.1 planned it). MakeMKV's key is removed from it first. Retry and Cancel keep the job's link to it; at each start, bundles no listed job refers to are removed. The debug log is a temporary file MakeMKV has already deleted but still holds open, so it is copied from `/proc/<pid>/fd/<n>` **before** the process is stopped. Once the process stops, it is gone. The bundle is what MakeMKV's forum asks for in a bug report.
2. **Stops the process**: `SIGTERM`, then `SIGKILL` after 10 s.
3. **Hands the job on:** stalled → the fallback strategy; hung → `Failed` with the reason.

### 9.3 Rip strategies and the fallback

A **rip strategy** is how a chosen title gets from disc to MKV. The job logic asks for a strategy and does not know how each one works, the same idea as the `importer` interface.

| Strategy | Steps | Cost |
|---|---|---|
| **Direct** (default) | `makemkvcon mkv` straight to an MKV | one pass, about the disc's size in space |
| **Backup + remux** | `makemkvcon backup --decrypt` copies the disc as it is; then `mkvmerge` builds the MKV from the chosen title's playlist (`BDMV/PLAYLIST/00001.mpls`), which keeps the chapters and both Dolby Vision layers | about twice the time and twice the space while it runs |

The second route skips MakeMKV's muxer entirely. Opening the backup in MakeMKV is not used: in the same case, MakeMKV crashed when opening its own backup.

- **When it is used:**
  - **Automatically:** when the watchdog reports a stall (decision D64), if staging has room for the whole disc (`backup` copies all of it, extras included) plus the title: the largest the disc could be (100 GB for a UHD, 50 GB for a Blu-ray), plus the title's size and a margin (decision D68). With less, the job goes to **Needs you** and says how much space is missing. Blu-ray and UHD only: a DVD has no playlist to build from.
  - **Up front:** when the strategy history says the direct route already stalled on this disc with this MakeMKV version (decision D66). Dolby Vision profile 7 alone is not a reason: the owner's Star Trek UHDs are profile 7 and ripped Direct.
  - **By hand:** "Rip with backup + remux" on the review and failure pages (decision D69).
- **Languages.** The remux keeps the same tracks a Direct rip would, through `mkvmerge`'s track options (decision D67).
- **Strategy history.** Each attempt is stored in SQLite: disc fingerprint (TheDiscDB `ContentHash` or a hash of the title shapes), MakeMKV version, strategy, result. A newer MakeMKV version resets the "known bad" mark, so Discern tries Direct again after an upgrade.
- **Clean-up.** The backup folder is deleted after the remuxed file is verified. It sits in staging, never in the library.

**How it is built (v0.2).**

- **The engine** (`internal/jobs`). A rip the watchdog calls stalled moves the job to `Stalled`, with the strategy set to Backup and the stall's diagnostics bundle kept. `Stalled` moves straight on to `BackingUp`, so the event shows in the job's history. A hung rip still fails: nothing is coming in, so a backup won't help. The `Ripping` step also diverts to `BackingUp` when the job's strategy is Backup (chosen by the user), or when nobody chose (a plain approval, auto-import) and the history says Direct stalled on this disc before; a Direct the user chose is never overridden. `BackingUp` asks `Steps.Fallback` first: mkvmerge must be installed and every chosen title must come from a Blu-ray playlist or clip. If the route can't run, the job fails as a failed rip with Direct chosen, so Retry tries Direct again. Short of space, the job waits in `NeedsYou`: the review page says how much is missing, and its main button becomes "Rip directly". A retry that rescans forgets the strategy. Then the disc is checked, the staging folder emptied, and `makemkvcon backup --decrypt disc:N` writes `<staging>/<job>/backup`. `Remuxing` deletes any partial MKV, keeps the complete backup, and runs mkvmerge. After a crash, `BackingUp` starts its backup again, and `Remuxing` only remuxes again.
- **The backup** (`makemkv.Runner.Backup`) shares the rip's watched run, so the watchdog, the diagnostics bundle and the live speeds work for it too. makemkvcon 2.0.0's `backup` takes only a `disc:N` source: given `dev:/dev/sr0`, as `info` and `mkv` are, it prints `Backup source must start with "disc:"` and exits with status 10 (seen on the NAS, 2026-11-17). So the scan keeps MakeMKV's drive list (its `DRV` lines, `makemkv.Disc.Drives`), and the backup takes the drive's number from it (decision D72). A disc check that rescans refreshes the list. The run is checked against the drive list MakeMKV prints as it starts: if that number is another drive now, or isn't listed, the backup is stopped and the disc must be scanned again. A scan saved before v0.2.4 has no list; the disc check's rescan after a restart gives it one.
- **MakeMKV's plain-text lines.** Some errors come as plain text, not `MSG` lines, even in robot mode. A failed run keeps them, and the last 10 lines of its stderr, as messages with no code (`makemkv.MsgPlainText`), so the failure page shows them. The job's note quotes MakeMKV's last message from stdout, shortened to 200 characters; stderr stands in only when stdout has nothing past the start-up line. A kept tail that lost its front drops its first line, which is cut off. Before v0.2.4 they were dropped, and the backup's failure page showed only MakeMKV's start-up line. A line counts as a robot record only when the text before its first colon is capital letters, since plain text can hold a colon too.
- **The remux** (`steps.Remux`). mkvmerge reads the chosen title's playlist (or clip) from the backup's `BDMV` folder, which MakeMKV writes at the top or one level down. If there is no `BDMV` folder, the remux stops with an error rather than guessing. mkvmerge v81+ merges a dual-layer Dolby Vision title's enhancement layer into the video track, as MakeMKV does; the image has v92. Tracks are chosen by the language rule on mkvmerge's own list (decision D70), and progress comes from mkvmerge's GUI mode. Every kept track gets a default flag (decision D73): the first video and the first audio track are default, any other video and audio and every subtitle track are not. So no subtitle turns on by itself, forced ones included, and the job's note says so whenever subtitles are kept. Exit status 1 (warnings) still counts as written. The source and output file names come from the disc, so they are checked before they become paths.
- **The history** (migration 006, `rip_attempts`). Every Direct and Backup attempt is recorded with its result, keyed by `makemkv.Disc.Fingerprint` (decision D71) and MakeMKV's pinned version (`Engine.MakeMKVVersion`). A rip starts with Backup when the latest Direct attempt on the same disc and version stalled. A backup that failed before it began (no drive number, or a drive number MakeMKV's list refused: `jobs.NotStarted`) says nothing about the disc, so it isn't recorded.
- **By hand** (decision D69). The review page has "Rip with backup + remux" beside "Rip and import", and a rip's failure page has it beside Retry. Both appear only for a disc whose titles come from Blu-ray playlists.
- **Without a drive.** `cmd/fake-mkvmerge` (as `mkvmerge` on the `PATH`) and the fake makemkvcon's `backup` scenario run the whole route on any machine. Tests use the test binaries as both fakes. A real stall is only told apart from a hang where `/proc` gives the read counter, so the stall-to-fallback test runs on Linux (CI) only.
- **First real run (v0.2.3, 2026-11-17, Kill Bill: The Whole Bloody Affair UHD disc 1).** The stall came back: output stood at 640 MiB for 2 min 10 s while 2.1 GiB more was read, and the watchdog moved the job on to the backup with its bundle saved and the attempt recorded. The backup then failed in 4 seconds on the `dev:` source (see above; fixed in v0.2.4). With v0.2.4 the same disc went in again (job 15): a plain approval went straight to `BackingUp` from the history, and the backup (`disc:0`) wrote `BDMV` at the top of its folder, beside a `MAKEMKV` folder (AACS and CMAP files), at about 16.6 MB/s: 84 minutes for about 86 GB. The remux took 6 minutes, Verify 3 seconds, and the import into Radarr 18 seconds: Done on the first try. The file (75.05 GB, 95% of the scanned size, 1:52:44, 16 chapters) keeps Dolby Vision: `mkvinfo` shows its configuration record (profile 7, level 6, base and enhancement layer and RPU) and the enhancement layer's HEVC configuration, so the full enhancement layer is in the one video track. Audio: DTS-HD MA 5.1 (its DTS core is inside it, where MakeMKV lists it as a track of its own) and AC-3 stereo; subtitles: the two English PGS tracks. It showed one flaw: mkvmerge set no default flags, so every track counted as default, subtitles too (fixed by D73).

---

## 10. Data and configuration

- **SQLite** in `/config/discern.db` (decision D3): jobs, per-job events, settings. Using the pure-Go driver keeps the binary free of C dependencies.
- **Config precedence:** defaults < `/config/discern.yaml` < environment variables. Environment variables win so a container can be configured entirely from compose.
  - **v0.1 reads environment variables only** (`internal/config`): every setting is a `DISCERN_*` variable, and secrets can come from a file through `NAME_FILE`. All problems are reported at once, so a fresh install can be fixed in one pass. The YAML file comes later, if a setting turns out to need it.
  - **The Settings page** (decisions D21, D24–D26, from v0.1.3) holds what can change while Discern runs: eject when done, and the languages to keep. It is stored in SQLite as one key-value table (`settings`: key, JSON value), read as one typed struct (`internal/settings`); a setting with no row has its default, and a value that doesn't parse is an error, not a default. `DISCERN_EJECT` is gone; if it is still set, its value becomes the page's starting value once (only while eject was never saved), and Discern logs that the variable is no longer used. If the saved settings can't be read, rips fail closed, but the page still opens with the defaults and the reason, and saving it replaces them.
- **Secrets** (API keys, MakeMKV key) come from env vars or, better, `*_FILE` variables pointing at Docker secrets. They are never logged or shown in the UI after saving.
- **MakeMKV's own settings** keep MakeMKV's names, as other MakeMKV images use them: `MAKEMKV_ACCEPT_EULA` (only `yes` accepts; any other value set is an error, not a guess) and `MAKEMKV_KEY` / `MAKEMKV_KEY_FILE`. `DISCERN_MAKEMKV_DIR` (default `/config/makemkv`) is where MakeMKV is installed.
- **Volumes:** `/config` (database, MakeMKV, TheDiscDB copy) and the media path (staging and library on the same filesystem).

---

## 11. Interfaces

- **Web UI:** server-rendered HTML (Go's `html/template`) with htmx for live parts such as progress bars and the queue (decision D4). There is no JavaScript build step, and the whole UI ships inside the Go binary with `embed`. Messages that describe the page are worded in the web layer: the engine returns `jobs.ErrNoMovie`, and the job page says where to type the TMDb id.
  - **Pages:** Dashboard (each drive with its job or its tray's state, and the recent jobs), the job page (review, ripping and result), Settings. Since the first redesign part (2026-11-15) a job is named by its movie or disc and shown with its poster; the URL keeps the internal id, which no page shows.
  - **Redesign (planned after the first homelab run, 2026-11-13).** The owner's requirements from that run:
    - **Mobile-first.** Approving a disc from a phone must work well: stacked cards, large touch targets, the decision on one screen.
    - **No job numbers.** A job is named by its movie (or the disc's name until the movie is known) and when it started. Whole cards are links; the URL keeps an internal id that the UI never shows.
    - **Clear drive and disc states:** tray open, empty, disc loading, reading, ripping, done.
    - **Elapsed time and time left** for scans and rips. MakeMKV's progress lines are there for both.
    - **Posters as the visual anchor of a job** (decision D23).
    - **A calmer title list:** the suggested title and its reason up front; extras and short clips folded away and grouped.
    - **Audio and subtitle languages** chosen per job, with a global default (decisions D20, D21).
    - **Eject when done** as a Settings page option (added 2026-11-14; decision D25 removes `DISCERN_EJECT`). The owner wants the tray left shut. On the homelab drive (USB, JMicron bridge) the eject call reported success but the tray didn't open; unexplained so far.
    - **Failures in plain words,** with MakeMKV's own messages folded underneath (decisions D35-D37). Each failure is saved with a short kind (disc changed, scan incomplete, rip stalled or hung, MakeMKV error, file too small, no audio, lossless track lost, Radarr refused, or the step's own name), and the page turns the kind into a sentence and what to do. The technical reason, up to 50 of MakeMKV's messages (the known errors first, then the last lines, in order; known error codes marked) and, after a stall or hang, the diagnostics bundle as a .zip download are folded under it. The dashboard's recent list shows the plain sentence.
    - **Pick the cut** when a disc holds more than one (added 2026-11-14). The Wrath of Khan UHD has the Director's Edition (title 14, `00801.mpls`, 1:56:31) and the theatrical cut (title 30, `00800.mpls`, 1:53:03): two long titles within a few minutes of each other that share most of their segments. Today Discern just suggests the longer one. Instead it should show the cuts side by side, named where it can tell (TheDiscDB's data, or the length matched to known runtimes), let the user choose, and record the choice as the edition in Radarr (`{edition-…}` naming). It brings forward part of the v0.4 editions work; a global "prefer the theatrical / extended cut" default could follow.
    - **Say what each title is** (added 2026-11-14), so the user can choose extras to import as well: main feature, other cut, deleted scenes, featurettes, trailers, a "play all" of other titles, menu clips and duplicates. Names come from TheDiscDB where the disc is known (decision D5; its data names titles per disc). Otherwise Discern labels what the scan shows (length, segment maps, duplicates, play-all), and says it is a guess. Where chosen extras go is a design question still to settle: Radarr manages only the movie file, so extras would go into the movie's folder with Plex/Jellyfin extras naming (`Featurettes/`, `-deleted`), which the Library target (D9) already has to know.
    - ~~Grey out the language choices~~ on the Settings page while "MakeMKV's default selection" is on: done in v0.1.4. A small script file of Discern's own, `static/toggle.js` (since v0.1.6 shared with the review page's language panel), disables the whole group, for the mouse, the keyboard and screen readers, and disabled controls aren't sent. It is a file, not inline, so the Content-Security-Policy is unchanged; there is still no build step (D4). If the script doesn't run, CSS dims the group and the server ignores it.
    - **A standard login page** instead of the browser's Basic-authentication popup (added 2026-11-14; section 15 planned it). Built with decisions D86-D89 (section 15): sessions in the database, 30 days extended with use, a Sign out button, the Secure flag only when asked, and an API key for scripts.
  - **Build order** (chosen 2026-11-15): the dashboard and the ripping page first (job cards named by movie, posters, drive states, elapsed time and time left, read and write speeds, the watchdog's state), then the review page (the calmer title list, per-job languages, the cut picker and title labels once their designs are settled), then the failure page, then the login page.
  - **Time left** (decision D29) is worked out from the progress so far: the time since makemkvcon started copying (not since the disc check before it, which can take minutes; a rip of several titles counts from the first), divided by the share done, times the share left. MakeMKV's progress is by bytes, so it moves steadily. Until a minute has passed and 2% is done, the page says "estimating". A scan shows only its elapsed time: its progress jumps from title to title.
  - **A scan shows it is working** (decision D85). `makemkvcon info` runs with `--progress=-same`, and the runner hands MakeMKV's progress (`Runner.OnScan`: the step it names, such as "Scanning contents", and the share of the whole scan done) to the app, which keeps the latest per drive in memory, like the speeds below; the run's end forgets it. While a job scans, its card and page show a progress bar and "MakeMKV: <step>"; before MakeMKV's first report, or if it prints none, only the time. Elapsed time is shown to the second ("4:37 in") for every running step, so the 2-second refresh visibly moves; time left stays in minutes. A running step's dot pulses (CSS only; off under `prefers-reduced-motion`), and only while a step runs, not while a job waits. A CheckDisc rescan isn't shown this way: the job is then in Ripping, which shows the rip's own progress. Each scan attempt starts afresh, so a retried scan doesn't show the last attempt's bar. A progress line that doesn't parse is skipped, since it says nothing about the disc; every other line still fails the scan closed. Progress lines are left out of the output kept for errors, so a long scan's progress can't push out the MakeMKV messages that explain a failure.
  - **Read and write speeds** (decision D30) come from the watchdog's samples, averaged over the last minute, and are kept in memory with the watchdog's verdict. A restart loses them, which costs nothing: the rip starts again after a restart anyway.
  - **Posters** (decisions D23, D31) are fetched in the background once a job's movie is known (after identification, when the user sets the movie, and at start for active and recent jobs), and stored in `/config/posters` as `<tmdb id>.w780.jpg` or `.png` (the width is in the name, so a poster saved at another width is removed at start and fetched again). Only `https://image.tmdb.org` URLs are fetched, at the 780-pixel width (D91); the answer must be a JPEG or PNG under 2 MB. A failed fetch leaves the job without a poster, never failing the job, and is tried again an hour later when a page shows that job (and at the next start). At each start, posters no listed job uses (search results nobody picked, jobs too old for the dashboard) are removed; a job's page fetches its own again if needed. The browser loads them from Discern (`/posters/<tmdb id>`), so the Content-Security-Policy stays `'self'`.
  - **The review page** (decisions D32-D34) puts the suggested title first, with its reason. The disc's other titles are grouped by length against it (D32): "possible other cuts" (75% of its length or more) are shown open, "extras" (2 minutes up to that) and "short clips" (under 2 minutes) are folded with their counts, and every title stays tickable. A wrong movie is found by name (D33): Discern asks Radarr's lookup and lists the matches with year and poster; tapping one shows it on the page, and it is saved only when the rip is approved. A TMDb id can still be typed, folded away. A search or pick sent from another website is ignored, since it makes Discern ask Radarr and save posters. This disc's languages (D34) are summarised from the Settings page; "Choose languages for this disc" offers the disc's languages (every title's, the chosen ones' first, since the choice applies to whichever titles are ticked), and the choice is saved with the job and used for its rip instead of Settings (and of the foreign-film fallback, which it replaces). A refused approval comes back as the user left it, and a disc's saved choice is shown again after a Retry.
  - **The look** (decision D90, chosen 2026-12-09 from mockups in `dev/mockups`, which git ignores): the film's poster fills the phone's screen and the right side of a wide one, the text sits on its darkened part, and the review page's decision is a bottom sheet (a card on a desktop). A drawn disc stands in until there is a poster. A job's page has the same poster, shorter, with its steps and speeds over the dark part (D93). The review page blurs the poster behind a light sheet that puts the decision first (D94). Settings and the login page follow with rows, toggles and the drawn disc (D95). Posters are saved 780 pixels wide (D91), and titles are set in a bundled serif (D92).
  - It stays server-rendered with htmx (D4), and nothing is inline (the Content-Security-Policy).
- **REST API:** `/api/v1/...` over the same data, with an API key, for scripts and for Homarr-style dashboard widgets.
- **Events out:** a webhook on job changes, and Apprise support, so Discord, ntfy and others work without Discern knowing each one.
- **Health:**
  - `/healthz` answers "the process is alive".
  - `/readyz` answers "MakeMKV is installed, the database is open and the targets answer".

---

## 12. Observability

**Metrics** (Prometheus format at `/metrics`):

| Metric | Type | Question it answers |
|---|---|---|
| `discern_jobs_total{result}` | counter | How many discs went through, and how many failed? |
| `discern_step_duration_seconds{step}` | histogram | Where does the time go: scan, rip, import? |
| `discern_rip_bytes_total` | counter | Throughput, drive health over time. |
| `discern_selection_total{confidence,auto}` | counter | How often does it act alone vs ask? |
| `discern_makemkv_errors_total{code}` | counter | Which MakeMKV failures are common? |
| `discern_rip_read_bytes_per_second{drive}`, `discern_rip_write_bytes_per_second{drive}` | gauge | Is the rip healthy right now? The gap between the two is the stall signal; alert on it. |
| `discern_rip_stalls_total{verdict}` | counter | How often does MakeMKV stall or hang? |
| `discern_rip_strategy_total{strategy,result}` | counter | How often is the fallback needed, and does it work? |
| `discern_drive_state{drive}` | gauge | Empty, loaded, busy. |

**Logs:** structured JSON through Go's `log/slog`, one field set per job (`job_id`, `drive`, `step`), so one disc's story can be filtered out of the log.

**Dashboard:** a Grafana dashboard JSON shipped in `deploy/`, built on the metrics above.

---

## 13. Testing strategy

| Layer | What | How |
|---|---|---|
| Parser | robot-mode lines into structs | table tests over recorded output in `testdata/` |
| Selector | decisions on real disc shapes | unit tests, plus the benchmark (section 8) |
| MakeMKV runner | process handling, timeouts, progress | a fake `makemkvcon` (`internal/makemkv/fake`) that replays a recorded scan and writes rips at a set pace, or stalls or freezes on cue. The test binary plays the fake itself: `TestMain` hands over to it when `FAKE_MAKEMKVCON` is set, so the tests need no separate build. `cmd/fake-makemkvcon` is the same fake as a standalone binary for manual runs |
| Importer | Radarr/Sonarr calls | `httptest` servers that answer like Radarr, from recorded responses |
| Jobs | state machine and crash recovery | run a job, kill it at each state, restart, check it resumes correctly |
| Watchdog | stall and hang detection, evidence capture | the fake `makemkvcon` replays a recorded stall: it keeps reading but stops writing at 640 MiB. The test checks the verdict, the bundle and the switch to Backup + remux |
| Disc sets | waiting, track check, join | two small recorded parts with matching tracks, and a pair that does not match |
| End-to-end | the whole flow without hardware | fake drive + fake makemkvcon + fake Radarr in one test |

Recordings come from real discs. When a disc behaves oddly in real use, its scan is saved as a new test case, so every bug becomes a test.

---

## 14. Packaging and delivery

- **Image:** the `Dockerfile` has three stages (decision D17):
  1. **build:** compiles Discern. It runs on the build machine's own CPU (`--platform=$BUILDPLATFORM`) and cross-compiles with `GOARCH`, so an arm64 image doesn't compile Go under emulation.
  2. **makemkv-oss:** downloads the pinned `makemkv-oss` tarball, checks its SHA-256 against `pin.env`, and builds it without the GUI (`./configure --prefix=/usr --disable-gui`). It keeps MakeMKV's `License.txt` and a note of the source URL and hash.
  3. **final:** Debian 13 slim. It holds Discern, the oss libraries, the libraries those link against, MKVToolNix and `default-jre-headless`. An `ldd` check fails the build if any library is missing.
  - **Base images are pinned by tag and digest,** so a rebuild uses the same bytes until the pin is changed on purpose.
  - **A health check** runs `discern healthcheck`, which asks the running server's `/healthz`. The image has no curl. The start period is 2 minutes, enough for the first start's download.
  - **Not included:** `makemkvcon` (installed at first start), a compiler, curl, and a shell login for the user.
- **Runs as a non-root user** (decision D18). The image's default is uid 10001. Compose sets `user:` to the owner of the media folders, so Radarr can move the rips, and adds the drive's group with `group_add`. Only `/dev/srN` and its `/dev/sgN` are passed in. No `--privileged`, no capabilities (`cap_drop: ALL`), `no-new-privileges`, and a read-only root filesystem with `/tmp` as tmpfs. There is no root entrypoint that changes user, as linuxserver's `PUID`/`PGID` images have: the container never runs anything as root.
- **Platforms:** `linux/amd64` and `linux/arm64`. Both exist in `makemkv-bin` 2.0.0 (`bin/amd64`, `bin/arm64`).
- **CI (GitHub Actions)**, on every pull request and push to main:
  - formatting, `go vet`, unit tests with the race detector (including the pin's signature check, which fails rather than skips in CI)
  - an image build for amd64, not pushed
  - the selector's benchmark gate (section 8, decision D51)
  - later: lint (`golangci-lint`)
  - Actions are pinned to commits, not tags: a tag can be moved to other code, a commit can't.
- **Release** (decision D19, `release.yml`): a version tag `vX.Y.Z` runs, in order:
  1. the CI checks;
  2. the image for both platforms, pushed to GHCR as `X.Y.Z`, `X.Y` and `latest`, with an SBOM (the image's parts list) and build provenance attached;
  3. a keyless cosign signature on the image digest: GitHub's OIDC token proves the signature came from this workflow, so there is no signing key to keep;
  4. a GitHub release with generated notes, the digest, the `cosign verify` command, and the `makemkv-oss` tarball the image was built from. That tarball is the source the LGPL asks to be offered with the compiled libraries.

  There is no build cache: releases are rare, and nothing from an earlier run ends up in a published image.
- **MakeMKV updates:** a weekly workflow (`makemkv-update.yml`) opens a pull request when a new MakeMKV is out (section 9.1).
- **Dependencies:** Renovate opens update pull requests, and CI decides whether each is safe.
- **Deployment examples:** `deploy/compose.yaml`, plus `deploy/README.md` on finding the values and running it as a TrueNAS SCALE custom app (device passthrough, dataset layout, the `sg` number that moves between reboots).
  - Staging and the library are inside one mount, at the same path Radarr uses, so Radarr's import is a rename and needs no path mapping.
  - Secrets come from Compose `secrets:` files through the `*_FILE` settings.
- **First-deployment check.** No automated test can put a disc in a real drive. The tests do run the Linux drive calls against `/dev/null` in CI, which catches a wrong call but not a wrong answer. So on a new install:
  1. The log shows `MakeMKV installed`, and the dashboard's health list is all green.
  2. Open and close the tray, then put a disc in. The log should show `disc inserted` and the dashboard a new job.
  3. When the job finishes, the tray should open.

---

## 15. Security

- **Login by default** on the web UI (one user, hashed password). The API uses keys.
  - **A login page** (decisions D86-D89; v0.1 to v0.2.9 used HTTP Basic authentication and the browser's popup). The username and password come from the environment (the password at least 12 characters) and are compared in constant time. Turning the login off needs an explicit `DISCERN_INSECURE_NO_AUTH=true`, and Discern logs a warning when it is off.
    - **Sessions live in the database** (D86). Signing in makes a random 256-bit token. The browser keeps it in a cookie; the `sessions` table keeps only its SHA-256, so a copy of the database signs no one in. Signing out deletes the row, so a copied cookie stops working at once. A new token is made at every sign-in.
    - **A login lasts 30 days, extended with use** (D87). The expiry moves forward at most once an hour, so the 2-second refresh doesn't write to the database each time.
    - **Changing the username or password signs everyone out.** At start Discern derives a slow, salted fingerprint of the two (PBKDF2-SHA256) and compares it with the one saved; if they differ, every session is deleted and the new fingerprint saved. Only the fingerprint is stored, never the password.
    - **The cookie** is `HttpOnly` (page scripts can't read it) and `SameSite=Lax` (another site's forms never carry it). It is marked `Secure` only when `DISCERN_SECURE_COOKIE=true` (D89): Discern serves plain HTTP on the LAN, where a Secure cookie would never come back. Discern doesn't guess HTTPS from `X-Forwarded-Proto`, which a client could fake. If the setting is on and the login page is opened over plain HTTP (no TLS, and no `X-Forwarded-Proto: https`, which is read only for this), the page says signing in can't work, and the log warns once.
    - **Signed out**, a page sends the browser to `/login`, which returns it to the page afterwards. Only a path on Discern itself is followed, never another site (no open redirect). An htmx refresh gets `HX-Redirect` instead, so a session that ends while the dashboard is open goes to the login page rather than leaving a stale page. `/login` and `/static/` (the stylesheet, htmx, toggle.js) are outside the login. Signed-in pages are sent with `Cache-Control: no-store`, so Back after signing out doesn't show them from the browser's cache (posters keep their day-long cache). After a wrong password the username isn't shown again: it may be the password, typed into the wrong box.
    - **Scripts use an API key** (D88): `DISCERN_API_KEY` or `DISCERN_API_KEY_FILE`, at least 24 characters, sent as `Authorization: Bearer <key>`. It opens only `/api/v1/` (and `/metrics` once there are metrics): read-only, so a scraper's config never holds the password. Without a key set, the API answers only a signed-in browser. A wrong key counts as a failed login.
  - **Forged requests are refused.** A browser sends its cookie with requests another website causes, so any request that changes something must come from Discern's own pages: its `Origin` header must be this host, or `Sec-Fetch-Site` must be `same-origin`. This covers signing in and out too, so another site can't sign a browser in to an account of its own.
  - **Headers:**
    - a strict Content-Security-Policy: everything from `'self'`, nothing inline, no framing;
    - `nosniff`;
    - `Referrer-Policy: same-origin`.

    Nothing in the pages is inline, so the policy blocks nothing Discern needs. Even the progress bar is a native `<progress>` element rather than a styled `div`.
  - **Request bodies are capped at 64 KiB.** `/healthz` and `/readyz` are the only pages outside the login. `/readyz` says only which checks passed; the error details, which can include internal addresses and paths, are on the logged-in dashboard.
  - **Failed logins are limited.** Each one is logged with the client's address, but not the username typed, since a password typed into the wrong box would land in the log. After 10 in a row from one address, that address is refused (HTTP 429) for 15 minutes, which turns thousands of guesses a second into 10 every quarter hour. Behind a reverse proxy every request comes from the proxy's address, so a lockout then blocks everyone using it for a while: the price of not trusting forwarded headers, which a client could fake.
- **Least privilege:** non-root, only the drive's devices, and writes only to `/config` and the media path. Every file move is checked to stay inside the configured roots (path traversal guard).
- **Secrets** stay out of logs, out of the UI after saving, and out of the repo.
- **Supply chain:**
  - MakeMKV downloads must match SHA-256 hashes pinned in Discern, and the pins come from MakeMKV's GPG-signed checksum file, checked with a pinned key (section 9.1).
  - Go modules are pinned by `go.sum`.
  - Base images are pinned by digest, and GitHub Actions by commit.
  - Images are signed with cosign and carry an SBOM and build provenance.

---

## 16. Legal and licensing

- Discern's own code is licensed under GPL-3.0 (decision D7).
- MakeMKV's proprietary part (`makemkv-bin`, with `makemkvcon`) is **never redistributed**. Each user downloads it through Discern, accepts its EULA with an explicit setting and supplies a key.
- MakeMKV's open-source part (`makemkv-oss`) is compiled into the image (decision D14). Its source files carry LGPL-2.1 or GPL headers. Its `License.txt` is MakeMKV's EULA, which also allows redistributing the software unmodified and repackaging its Linux part, as long as the program files and the licence stay unchanged. The image keeps that licence in `/usr/share/doc/makemkv-oss/`, and each GitHub release attaches the exact source tarball.
- TheDiscDB data is MIT-licensed. Discern credits it and downloads it at runtime.
- Discern does not decrypt anything itself and has no download, indexer or sharing features. The README describes it as a tool for backing up discs you own.

---

## 17. Decision log

| # | Decision | Status | Why | Alternatives considered |
|---|---|---|---|---|
| D1 | Write it in **Go** | Accepted | The language of infra tooling (Docker, Kubernetes, Prometheus). Easy to read and review. One static binary fits a small container. The app mostly waits on I/O, so Rust's speed buys nothing here. | Rust (steeper, no gain for this workload); Python (quickest, weaker infra signal) |
| D2 | Wrap **`makemkvcon`** in robot mode | Accepted | The proven route (ARM, Rexarr, BluForge, Engram). Decryption, UHD and BD-J are solved and maintained by MakeMKV. | libaacs/libbdplus: weak on UHD and BD+, legal risk if published |
| D3 | **SQLite** for state | Accepted | One file, no server, transactions, survives crashes. Plenty for one host's discs. | Postgres (another service to run); JSON files (no transactions) |
| D4 | **Server-rendered UI + htmx** | Accepted | No JS build or second language. The UI ships inside the binary. Enough for a queue, forms and live progress. | React SPA (more to build and maintain) |
| D5 | TheDiscDB from its **data repository**, refreshed daily | Accepted | Works offline, puts no load on their API, and the benchmark uses the same data the app does. | GraphQL API (always current, but a network call per disc and a dependency at rip time) |
| D6 | Install MakeMKV **at first start**, checksum-verified | Accepted | Keeps MakeMKV out of the published image. The verification closes the gap Engram leaves. | Bake it into the image, as ARM does (redistributes MakeMKV) |
| D7 | Licence: **GPL-3.0** | Accepted | Matches Sonarr, Radarr and Rexarr. Anyone may use and change it, but whoever distributes a changed version must publish their changes, so forks stay open. | MIT (simplest; allows closed forks) |
| D8 | **Movies first**, TV in v0.3 | Accepted | The fake-playlist problem and the benchmark are movie-centric. TV adds episode mapping, a separate hard problem. | Both at once (a slower first release) |
| D9 | **Two import targets**, chosen in settings: Radarr Manual Import, or Library (Discern renames and moves) | Accepted | Radarr users get Radarr's own naming and a correct Radarr database, and the import can be verified. Users without Radarr still get a finished library. Both sit behind one `importer` interface. | Move into Radarr's folders, then rescan (Radarr guesses the quality and the movie); Radarr only (shuts out users without it) |
| D10 | A **rip watchdog** that compares bytes read with bytes written, and saves MakeMKV's debug log before stopping a stalled rip | Accepted | MakeMKV can stall with no error, so the exit status alone is not enough. Process I/O counters and file size are cheap, exact and need no MakeMKV cooperation. The debug log is lost once the process stops. | Trust MakeMKV's progress output (it kept showing progress while stalled); a fixed time limit per rip (too slow to catch a stall, too blunt for slow drives) |
| D11 | **Two rip strategies**, Direct and Backup + remux, with an automatic fallback when there is space and a per-disc strategy history | Accepted | The backup route worked where MakeMKV's muxer stalled and where MakeMKV crashed opening its own backup. Choosing it automatically turns a night of manual work into one retry. | Ask the user every time (slow, and the fix is known); always use backup + remux (doubles the time and space for every disc) |
| D12 | **Join multi-disc movies** into one file before import | Accepted | Radarr keeps one file per movie, so the parts must become one file. mkvmerge's append keeps chapters continuous. | Import parts separately (Radarr would treat disc 2 as a replacement); leave it to the user |
| D13 | Name: **Discern** (Disc Identification, Selection, Capture, Extraction, Ripping and Naming), not an *arr name | Accepted | To discern is to tell the real thing from fakes: what the selector does with decoy playlists. A name without the *arr suffix avoids looking like part of the Servarr family, stands apart from the crowd of *arr rippers (Riparr, Ripparr, Discarr, Rexarr), and keeps the project apart from the *arr tools' association with downloading. Discoverability comes from the tagline and topics (radarr, sonarr, makemkv) instead. The README's title writes it in capitals, DISCERN, to show the acronym (the owner's choice, 2026-11-15); everywhere else it is Discern. The word is shared with other small projects, but `danvanton/discern` and its image are free (the account was called NotNad until it was renamed on 2026-11-13). | Trayarr (the working name); Disclathe and Traywright (unused coinages, easier to search for) |
| D14 | Compile **`makemkv-oss` into the image**; download only **`makemkv-bin`** at first start. Amends D6: the line is now MakeMKV's proprietary part, not all of MakeMKV | Accepted | Only the open-source part needs a compiler. Building it in the image keeps gcc and the `-dev` packages out of the final image (about 300 MB less), and makes the first start a 19 MB download instead of a compile. The proprietary, EULA-bound part still never ships with Discern. The oss part's licences allow redistribution. The MakeMKV version is tied to the image, so the image and the MakeMKV version it was tested with always go together. | Compile both at first start in the container, as D6 first said (a compiler in a running image, a slow first start); compile in a separate one-shot installer container (keeps D6 exactly and the image small, but two images to publish and a more complex compose) |
| D15 | The installer is **Go code in the binary**; it checks the download against a **pinned SHA-256**, and MakeMKV's **GPG signature is checked when the pin is set** (script and CI test), not at every install | Accepted | The Go installer is tested against a fake server and reports clear errors. A pinned hash is stronger at install time than the signature: it accepts only the exact file that was tested. The signature is what makes a new pin trustworthy, so that is where it is checked, and CI re-checks it on every run. No `gpgv` in the image. This is the `go.sum` model. | A shell script entrypoint (hard to test, errors only in logs); also running `gpgv` at every install (a second check on top of the hash, for gpgv in the image and more code) |
| D16 | **Pin MakeMKV 2.0.0**; a **weekly workflow** opens a pull request when a new release is out | Accepted | Old MakeMKV versions stop working after a while, so updates can't depend on someone remembering. The workflow checks the signature before it proposes anything. Renovate can't check a GPG signature, so the workflow is custom. | Update by hand with a checklist (easy to forget); also let users override the version at run time (impossible with D14: the oss libraries are fixed in the image) |
| D17 | Image: **Debian 13 slim**, with **headless Java** and **MKVToolNix** | Accepted | `makemkvcon` is built against glibc, and MakeMKV's libraries need libavcodec, OpenSSL, expat and zlib from apt. MakeMKV ships `blues.jar` to run BD-J menus, the source of `SEG_MainFeature` on the discs that need it most. MKVToolNix does verification and the remux fallback. | Alpine (musl can't run `makemkvcon`); distroless (no apt for the libraries); leaving Java out until measured, or a second image tag without it |
| D18 | **Non-root by default** (uid 10001), with the user and the drive's group set in compose (`user:`, `group_add:`) | Accepted | The container never runs anything as root. Files in staging belong to the user Radarr already reads as. It is plain Docker, with nothing custom to explain. | linuxserver-style `PUID`/`PGID`, with a root entrypoint that drops privileges (familiar, but the container starts as root) |
| D19 | Release: **multi-arch image on GHCR, with an SBOM, provenance and a keyless cosign signature**, on a version tag, after the CI checks | Accepted | These are a few lines each with the standard Docker actions, and they let anyone check what the image contains and that this repository's workflow built it. | Build and push only, and sign later at v1.0 |
| D20 | Pick audio and subtitle tracks with **MakeMKV's own selection rules**, written into its `settings.conf` (`app_DefaultSelectionString`, `app_PreferredLanguage`) before each rip | Accepted | One pass: `makemkvcon` keeps only the chosen tracks while it rips, with no extra time or space. MakeMKV's rule language already handles tracks without a language and forced subtitles. Discern already writes `settings.conf` (the key). The settings are shared by every `makemkvcon`, so several drives ripping at once (v0.4) will need a settings file per drive. | Rip every track, then keep the chosen ones with mkvmerge (exact control per track, but an extra pass over the whole file and twice the space while it runs) |
| D21 | Global settings, starting with the default languages, live on a **Settings page in the web UI, stored in SQLite** | Accepted | They can change any time without a restart, and DESIGN already planned a Settings page. Environment variables stay for what the container needs before it starts (paths, Radarr, secrets). | An environment variable such as `DISCERN_LANGUAGES` (edit the app and restart to change it) |
| D22 | **Redesign the web UI** around each page's moment (dashboard, review, ripping, failure), mobile-first, still server-rendered with htmx | Accepted | The first homelab run showed what the pages must answer: what is the drive doing, how long is left, which movie is it, and why did it fail. Keeping D4 means no build step and no second language. | Polish the current pages only (keeps their structure); a JavaScript single-page app (undoes D4 and adds a build step, for nothing on the wish list) |
| D23 | **Posters from Radarr's movie lookup**, downloaded once, cached in `/config` and served by Discern itself | Accepted | Radarr already returns TMDb's poster URL, so no new API key. The Content-Security-Policy stays `'self'`, and the browser never contacts TMDb. | The browser loading `image.tmdb.org` directly (opens the CSP, and tells TMDb what is viewed); TMDb's API with a key of our own (another secret and dependency) |
| D24 | **Languages as simple lists and toggles** on the Settings page: audio languages, subtitle languages, "forced subtitles only", "keep commentary tracks". Discern turns them into MakeMKV's selection rule. Until they are saved, MakeMKV's own default rule applies | Accepted | Easy to use and to test; MakeMKV's rule language stays hidden, and a typo can't drop tracks silently. Nothing changes for anyone until they choose. The rule goes into `settings.conf` before each rip (D20): MakeMKV 2.0.0's own `default.mmcp.xml` says a profile's selection rule "is ignored by MakeMKV 1.12.4 and later", so a per-rip `--profile` can't carry it. | A raw-rule field as well (full control, but a typo could drop tracks silently); English only as the starting default (changes the next rip without the user choosing) |
| D25 | **Eject is set on the Settings page only**; `DISCERN_EJECT` is removed. The page starts with eject on, as before | Accepted | The owner's choice: one place to set it, changeable without a restart. If `DISCERN_EJECT` is still set, its value is copied to the page once, so an upgrade doesn't turn eject back on for someone who had it off, and Discern logs that the variable is gone. | The environment variable wins when set, with the page showing the option locked; the page always wins, with the variable only as the starting value |
| D26 | Settings are stored as **one key-value table** (key, JSON value), read and written as one typed Go struct | Accepted | A new setting needs no migration, and the struct keeps the types in one place. | One typed row with a column per setting (the database checks the types, but every new setting needs a migration) |
| D27 | Tell Radarr a rip's **audio languages, read from the finished file** with `mkvmerge -J` and matched to Radarr's list by name | Accepted (2026-11-15; built in v0.1.4 before the owner chose, then put to the owner) | The file is the truth whichever selection made it: MakeMKV's default, chosen languages, or a foreign film's own audio. Verify already reads the file, so it costs no second read. Matching by name uses Radarr's own ids, so nothing is hard-coded. | Work the languages out from the scan and the Settings page (no file read, but it guesses what MakeMKV kept, and is wrong when the rule isn't honoured); leave Radarr's "Unknown" (nothing to build, and Radarr's language rules can't use the file) |
| D28 | With languages chosen, keep **every audio track in those languages**, as MakeMKV's built-in default does: a lossless track and its lossy copy, and stereo beside surround | Accepted (2026-11-15) | Choosing languages then never drops a track for being a duplicate of another. The one kind dropped within a kept language is commentary (and MakeMKV's other "special" tracks), unless "Keep commentary tracks" is ticked; MakeMKV's default keeps those too. A player that can't decode TrueHD or DTS-HD plays the lossy copy directly, with no transcode; the copy costs about 0.5 GB a film. It also fixes v0.1.3, whose `-sel:(havemulti|havecore)` clause dropped the lossless track on a real rip. | Lossless only (the smallest full-quality file, but a player that can't decode it forces a transcode); a Settings toggle for the lossy copy (one more control to build and explain; it can be added later on top of this default) |
| D29 | **Time left from the progress so far**: elapsed time divided by the share done, times the share left | Accepted (2026-11-15) | MakeMKV's progress is by bytes, so it moves steadily and the estimate settles quickly. It needs no new data and is easy to test and explain. It says "estimating" for the first minute and the first 2%. | From the current write speed and the bytes left (reacts to slowdowns but jumps around, and depends on the speed data); a blend of the two (smoother, but harder to explain and test) |
| D30 | **Read and write speeds and the watchdog's verdict are kept in memory**, updated at every watchdog sample | Accepted (2026-11-15) | No extra database writes during a rip. A restart loses them, but a restart starts the rip again anyway. | In the database next to progress (survives restarts and the API could read it, but a write every few seconds); show only the verdict, without speeds (least work, loses the numbers) |
| D31 | **Posters are fetched when the movie is known, at TMDb's 342-pixel width** (the width is now 780: D91), from `image.tmdb.org` only, as JPEG or PNG under 2 MB | Accepted (2026-11-15) | About 30 KB each instead of the 1-3 MB original, which matters on a phone. Fetching ahead means the page never waits. A poster is decoration: a failed fetch never fails a job. The fixed host and type checks keep a bad URL from Radarr from fetching anything else. | Fetched on the first page view (nothing fetched for jobs nobody looks at, but a placeholder first); the original size as Radarr gives it (no URL rewriting, but megabytes per poster) |
| D32 | **The review page groups the disc's other titles by length** against the suggested one: possible other cuts (75% of its length or more) open, extras (2 minutes up to that) and short clips (under 2 minutes) folded with counts | Accepted (2026-11-15) | A UHD disc lists 150-190 titles; the decision fits on a phone screen, and a second cut can't hide among the clips. Every title stays tickable. It sets up the cut picker without deciding its design. | One folded list of everything else, sorted by length (simplest, but a second cut hides among 160 clips); the same groups with the short-clip limit on the Settings page (more control, one more setting) |
| D33 | **A wrong movie is found by name** through Radarr's lookup, the matches listed with year and poster; a typed TMDb id stays as a fallback, folded away | Accepted (2026-11-15) | Typing an id means leaving the page for themoviedb.org, awkward on a phone. Radarr already searches TMDb, so there is no new key or service. The pick is shown on the page and saved only with the approval: browsing results changes nothing. | The TMDb id box only (no new code, awkward on a phone); search without the id box (no way out when the search can't find an obscure title) |
| D34 | **A disc's languages default to the Settings page**, shown as one line; "Choose languages for this disc" offers the disc's own languages, and the choice is saved with the job | Accepted (2026-11-15) | Most discs need no change, so the page stays short. Offering only the languages on the disc keeps the list to a handful; it covers every title, because the choice applies to every title ticked. Saved with the job, the choice survives a restart and a Retry, and Verify knows the rip was trimmed. It replaces the foreign-film fallback for that disc. | The choices always open (one tap fewer, a longer page on a phone); the full 42-language list like Settings (consistent, but most aren't on the disc) |
| D35 | **MakeMKV's messages from a failed step are kept on the job**: the run's last 50, as JSON with the failure, known error codes marked | Accepted (2026-11-16) | Saved in the same write that marks the job failed, so the page and the database agree, and they go when the job does. Fifty is enough to see what led up to the failure and short enough for a phone; texts come from the disc, so each is bounded. MakeMKV's flags field is 0 on every recorded message, so errors are marked by the codes Discern knows. | A table with one row per message (queryable across jobs, more code for the same page); a text file per job in /config (no migration, but files to clean up); errors only (shorter, but loses the context); everything, capped at 500 (long, mostly routine lines) |
| D36 | **The engine records a failure kind**, and the page turns it into plain words and a next step | Accepted (2026-11-16) | Errors say what they are (an optional `FailKind` method), so a reworded message never changes the page; any other error is named by its step. | The page matching the note's text (breaks silently when a message is reworded); the note as it is, with the messages folded under it (least work, technical wording) |
| D37 | **The watchdog's diagnostics bundle is saved** under `/config/diagnostics` and **offered as a .zip** from the failure page | Accepted (2026-11-16) | The design always said it was saved (section 9.2); the code never wrote it, so a stall's evidence was lost. One download is what a MakeMKV bug report needs. | Saving it and showing the path (fetched over SSH); leaving it for v0.2 with the Backup + remux fallback (the design stays wrong until then) |
| D38 | **TheDiscDB arrives as a compact daily index** built by Discern's own workflow and downloaded by Discern | Accepted (2026-11-16) | TheDiscDB's repository is about 1.6 GB, mostly images and history; the selector needs a few MB of it. Built daily, it is as fresh as the source; checksummed and validated, a bad copy is never used; kept on disk, Discern works offline. Refines D5. | The NAS downloading TheDiscDB's repository itself (1.6 GB each time, mostly images); the index built into each Discern release (only as fresh as the last release) |
| D39 | **Match a disc to TheDiscDB by shape**, from the scan: playlist files, segment maps, lengths and sizes (amended by D46: the long titles' running time too) | Accepted (2026-11-16) | It uses only what MakeMKV's scan already gives, and survives MakeMKV numbering titles differently. ContentHash would be exact, but needs the disc's file list, and the container can't mount a disc. | ContentHash first (a UDF reader in Go, much more work); both at once (the largest part) |
| D40 | **The selector and its benchmark come before auto-import**: the selector pre-selects and explains on the review page, and every disc still needs the user's approval | Accepted (2026-11-16) | The benchmark's number and some real discs should prove the selector before it acts alone. | Auto-import in the same part (one big part, unproven); only the index and title labels (no selector or benchmark yet) |
| D41 | **Two `MainMovie` titles: ask, both named** | Accepted (2026-11-16) | Which cut to keep is the user's taste, not a fact the selector can know; naming both from TheDiscDB makes the question quick, and the cut picker builds on it. | Pick the longer cut (goes ahead alone, sometimes the wrong cut); a Settings preference for theatrical or longest (one more setting, and cut names vary) |
| D42 | **Sign the TheDiscDB index before auto-import, not now** | Accepted (2026-11-16) | Until auto-import (D40), a bad index only changes what the review page pre-selects, and the user approves every disc; the SHA-256 already catches a damaged download. Signing proves origin, which matters once Discern acts alone; the method (a key of Discern's own, or cosign keyless) is decided with that part. | Sign now with Discern's own Ed25519 key (a key to keep as a GitHub secret, verified with Go's standard library); cosign keyless like the images (no key, but the sigstore-go library and its trust root in Discern) |
| D43 | **The selector is its own package, `internal/selector`**: one pure function from the scan, the TheDiscDB match and the identified movie to a decision, saved with the job as JSON (migration 005) and shown on the review page | Accepted (2026-11-16) | The app and the benchmark run exactly the same code. Saved, the page shows what made the choice even after the daily index refresh changes the match, and the database stays the source of truth. | Grow `steps.Suggest` (no new package, but the benchmark would pull in the runner and Radarr); work the decision out again on each page view (no migration, but the page can change under the user) |
| D44 | **Three confidence levels**: High (TheDiscDB names one main title), Medium (only one feature-length title after the decoy checks), Low (any hold). MakeMKV's mark alone is never more than a guess | Accepted (2026-11-16) | Simple to explain and to score: Low is "abstained" in the benchmark. Auto-import will want to tell TheDiscDB's evidence from the scan's. MakeMKV's mark can't be benchmarked (TheDiscDB's records don't keep it), so it can't be trusted alone yet. | Two levels, sure or guess (loses TheDiscDB versus scan); a weighted score (tunable, but opaque and easy to overfit) |
| D45 | **Decoy checks, measured**: feature-length is 45 min; duplicates ±0.5 s and ±0.1%; too little data is under 3 Mbit/s or under half the richest feature-length title's bitrate; three or more within 2% are lookalikes; **act only when one feature-length title remains**, else hold. No play-all check for movies | Accepted (2026-11-16); leaving out play-all, found while building, accepted the same day | One title left: 0.08% wrong, 10.7% asked on unseen discs. Picking the longest when it leads by over 10 min would ask 6.5% but be wrong 0.38%, too near the 0.5% target. The planned play-all check dropped the film itself on 60 discs (wrong 2 → 62). | Longest when it leads by over 10 min (fewer questions, 0.38% wrong); by over 3 min (0.64% wrong, over the target); a fixed 3 Mbit/s floor alone (catches 1 of 129 bad longest picks) |
| D46 | **A match also needs the running time**: the matched titles cover 90% of the running time of the scan's titles of 20 min or more. Amends D39 | Accepted (2026-11-16) | Big 4K discs share hundreds of identical studio clips: on title counts alone, 60 discs with their own release hidden matched another movie (1917 matched Jaws). With the running time, 24 are left, all double features filed under both films. With the index whole, discs that match their own record rise from 3,097 to 3,290 of 3,343: clip-only matches with other movies no longer cause fail-closed ties. | Require TheDiscDB's main title among the matched (helps only discs that have one); leave Match alone and rely on D47's cross-check |
| D47 | **TheDiscDB's movie fills in when the disc's name found none**; when both are known and differ, the name's stays, with a hold and a one-tap "Use it" | Accepted (2026-11-16) | A label-less disc TheDiscDB knows needs no typing. A pressing TheDiscDB doesn't know can still match another disc (D46 leaves double features), so it doesn't overrule the name alone. | TheDiscDB always wins (wrong for unknown pressings that match another disc); the match never touches the movie (wastes the evidence) |
| D48 | **A match with no main title**: use its movie and its classes (titles it calls `Extra`, `Trailer`... are ruled out), then the scan decides, at most Medium | Accepted (2026-11-16) | About 245 discs name no main movie; what they do say still narrows the choice. | Ignore the match for selection; always hold |
| D49 | **Two main titles on the review page**: both listed first with TheDiscDB's names, neither ticked; approving without one says "Choose a cut" | Accepted (2026-11-16) | The user's choice (D41), made in one tap. Radarr keeps one file per movie, so ticking both would need a second choice at import. A double feature's two films are shown the same way. | Both ticked |
| D50 | **The benchmark uses the published index**, hides each disc's release and every disc with the same ContentHash, counts the same video through another playlist as right, gates on discs with one main movie and reports discs with two apart | Accepted (2026-11-16) | It is the exact data the app uses, 3.3 MB. Cloning TheDiscDB adds nothing the benchmark needs: neither has chapters or MakeMKV's mark. Hiding by ContentHash keeps a double feature's other copy from giving the answer away. | A frozen copy in `testdata` (deterministic, but 3.3 MB per refresh and ageing data); cloning TheDiscDB in CI (378 MB, slow, the same data) |
| D51 | **The CI gate scores the commit and the one before it on the same downloaded index**: it fails if wrong picks go up, or if wrong is over 0.5% of the discs acted on | Accepted (2026-11-16) | Data drift can't fail a commit that changed nothing. The owner pushes to main, so the base is the previous commit on a push, and a pull request's base otherwise. The 0.5% ceiling keeps the README's promise. | A committed baseline file with a frozen index (needs the frozen copy); the 0.5% ceiling only (wouldn't notice 0.1% → 0.4%) |
| D52 | **Hold when a shorter title is much richer**: a title of 20 min or more, shorter than the pick, carrying over 1.25 times its data per second | Accepted (2026-11-16) | The film may be under 45 minutes, a TV special beside a long documentary (*Frosty the Snowman*). It fixes that wrong pick for 3 more questions (302 → 305) and 2 fewer right picks. | Lower feature length to 20 min (also fixes it, but asks on 21.2% of discs); 30 min (doesn't fix it); leave it as a known limit |
| D53 | **Hold when TheDiscDB's record looks wrong**: its one main title is under 45 min while a title it leaves unclassified is feature-length and over twice as long; the scan decides. The benchmark doesn't score a disc whose answer fails the same rule, and lists it | Accepted (2026-11-16) | TheDiscDB's 4K record of *The Woman King* names a 9:48 extra as the movie, and Discern pre-ticked it at High; the benchmark couldn't notice, scoring against the same answer. The rule flags only that record in the catalogue, and a short film beside a long title the record calls an extra isn't flagged. One rule for both keeps the benchmark from excluding discs by hand. | A hand-kept errata list (exact, but hand-picked exclusions invite cherry-picking and need upkeep); the hold only, still scoring the disc as wrong (a permanent wrong pick that isn't the selector's) |
| D54 | **A PC app from the same Go codebase**: the engine runs inside the app, and the existing server-rendered pages are shown in a native window with [Wails](https://wails.io), with a tray icon and system notifications. Platform differences stay in per-OS files (`drive_windows.go`, `procfs_windows.go`) | Accepted (2026-11-16) | The NAS image and the PC app share everything but the shell: one engine, one set of pages, one test suite. It keeps D1 (Go) and D4 (no JavaScript build). The per-OS seams already exist for the drive, the watchdog's counters and stopping a process. | The same binary in the background with a tray icon, opened in the browser (least work, less of an app); a separate native interface in Fyne or WinUI talking to the engine (most native, a second UI to keep in step, undoes D4) |
| D55 | **Windows first** for the PC app | Accepted (2026-11-16) | The owner's PC, and MakeMKV's main platform. Desktop Linux can follow nearly free, since the drive and watchdog code already run there. | Windows and macOS together (macOS drive code, notarisation at $99 a year, Apple Silicon testing); desktop Linux too from the start |
| D56 | **The PC app installs MakeMKV itself at first run**, as the server does (D6): after the user accepts MakeMKV's EULA, it downloads MakeMKV's Windows build, checks it against a pinned SHA-256 and installs it | Accepted (2026-11-16) | One setup for the user, and the same shape as the server: nothing of MakeMKV's is bundled, the user accepts its licence, and the download is checked against a pin. Unverified, to settle when this part is designed: how MakeMKV's Windows installer runs unattended and whether it needs administrator rights, how the Windows build is pinned and its signature checked (`scripts/update-makemkv-pin.sh`, D15/D16), and where MakeMKV keeps its settings on Windows (open question 12). | The user installs MakeMKV and Discern finds it (no installer to drive, no administrator rights, but a second setup step for the user) |
| D57 | **The PC app comes after the rest of v0.2** (auto-import, the Backup + remux fallback, the Library target) | Accepted (2026-11-16) | The Library target matters most for a PC user who may not run Radarr, and the selector is proven on real discs first. Its place against TV (v0.3) is decided when v0.2 is done. | Next, as v0.3 (TV moves to v0.4); in parallel with v0.2 (two fronts to review) |
| D58 | **Taking the disc out cancels a job waiting for approval**: the tray opening, the drive reading empty (also at start), or another disc going in (a swap between polls). The reason is the job's note; a disc waiting for the drive is forgotten; the next disc in starts afresh | Accepted (2026-11-16) | Seen on the first v0.2.0 deploy: the owner opened the tray to get a disc out of a job scanned by the old version, and the job kept saying "ready to rip". Taking the disc out is what people do to start over, and nothing has been ripped at that point. `Engine.Withdraw` moves the job from NeedsYou as a compare-and-swap and doesn't take the job's run slot, so an approval that lands first wins and its rip starts at once. | The job stays, marked "disc taken out", with Rip disabled until the disc is back (keeps the old scan, but not the fresh start the owner wanted); a "Scan again" button, with the tray doing nothing (explicit, but no help to someone reaching for the tray) |
| D59 | **The TheDiscDB index is signed with Discern's own Ed25519 key** (the method D42 left open). The workflow signs the index's bytes with a key kept as the GitHub secret `DISCDB_SIGNING_KEY` and publishes the signature as `discdb-index.json.gz.sig`, uploaded before the checksum. Discern checks it against the public key built into the binary (`discdb.PublicKey`) at every download, and again at every start (the signature is saved next to the copy). An index without a valid signature is not used at all | Accepted (2026-11-16) | The same shape as the MakeMKV pin: a small check, with Go's standard library, that the owner can read. Not using an unsigned index at all, rather than using it only to pre-select, keeps one rule: what the selector sees is what the workflow published. | cosign keyless, like the images (no key to keep, but the sigstore-go library and its trust root in Discern: far more code to review) |
| D60 | **Auto-import acts only on High confidence with no holds**, and only when the movie found from the disc's name (Identify, through Radarr) is the one TheDiscDB names, and any edition the disc's name or label gives (Extended, Director's Cut...) is in the name TheDiscDB gives the main title | Accepted (2026-11-16) | The benchmark scores only discs TheDiscDB has, which are tidier than the rest, so Medium's 0 wrong is measured on the wrong discs to trust it alone. Two independent sources agreeing (the disc's own name and TheDiscDB's match) is what section 7's rules ask for. | High and Medium (Medium was wrong on 0 of 2,512 in the benchmark) |
| D61 | **Auto-import asks Radarr before ripping**: a movie Radarr already has a file for waits for the user, and so does a job when Radarr can't be asked | Accepted (2026-11-16) | The import would refuse it anyway (no silent replacements), after an hour's rip. Failing to ask is not a yes. | Only the import's refusal, after the rip |
| D62 | **Trial mode records what Discern would have done**: the job waits for the user as before, marked "would have ripped this on its own"; when the user approves, Discern records whether they agreed (the same titles and movie), and the dashboard shows the tally and the jobs that differed. Switching to `on` stays the user's call | Accepted (2026-11-16) | Trust is built from a record, not a log line. A disagreement is the evidence that matters, so it links to the job. | A "would have imported" log line only |
| D63 | **Auto-import is set on the Settings page**: `off` (the default), `trial` or `on` | Accepted (2026-11-16) | It changes while Discern runs, like eject and languages (D21), and needs no redeploy. | A `DISCERN_AUTO_IMPORT` environment variable |
| D64 | **The Backup + remux fallback runs on its own after a stall** when staging has the space (D68); otherwise the job waits for the user and says how much space is missing. It is for Blu-ray and UHD discs: a DVD has no playlist for `mkvmerge` to build from, and fails as before | Accepted (2026-11-16) | The fix for a stall is known (D11), and an auto-imported disc shouldn't stop for a question the answer to which is always yes. | Always ask first, with a "Try backup + remux" button |
| D65 | **The fallback adds the states `Stalled`, `BackingUp` and `Remuxing`** to the state table (section 6) | Accepted (2026-11-16) | After a crash, a partial backup starts again, but a remux is redone from the complete backup, so an hour's backup isn't thrown away; the page shows which phase the job is in. | One `Ripping` state with a strategy field (a smaller table, but a restart can't tell a finished backup from a partial one without marker files) |
| D66 | **The strategy history starts with Backup + remux only when Direct already stalled on the same disc with the same MakeMKV version**. The disc is its TheDiscDB release, or else a hash of its title shapes. Dolby Vision profile 7 alone is not a reason | Accepted (2026-11-16) | The owner's Star Trek II and III UHDs are profile 7 with the full enhancement layer (`dvhe.07.06 BL+FEL+RPU`) and ripped Direct without a stall, so a "same kind" rule would double the time of nearly every UHD rip. A new MakeMKV version tries Direct again. | Also profile 7 discs in general; no history in v0.2 |
| D67 | **The remux keeps the same languages as a Direct rip**, through `mkvmerge`'s track options, chosen from the scan's streams by the same rule | Accepted (2026-11-16) | The file shouldn't depend on which route made it, and Verify's track check covers both. | Keep every track in a fallback rip |
| D68 | **The fallback's space check allows for the whole disc**: the largest the disc could be (100 GB for a UHD, 50 GB for a Blu-ray), plus the title and a margin. DESIGN said "twice the title's size", but `makemkvcon backup` copies the whole disc, extras included | Accepted (2026-11-16) | Fail closed: a check that undercounts wastes an hour's backup that runs out of space. Running out mid-backup is still an error, never a bad import. | Twice the title plus 10 GB (closer, but undercounts discs with heavy extras) |
| D69 | **A "Rip with backup + remux" choice on the review and failure pages** | Accepted (2026-11-16) | An escape hatch for odd discs, and the way to prove the route on a disc that doesn't stall. | The fallback after a stall only |
| D70 | **The remux applies the language rule to mkvmerge's own track list** (how D67 works): video always; audio and subtitles in the chosen languages, plus tracks with no language; a title with no audio in them keeps its own. Commentary in a kept language is kept, and "forced only" keeps the whole subtitle track, since mkvmerge can't tell either apart; the job's note says so. With no languages chosen, every track is kept | Accepted (2026-11-17) | MakeMKV's scan doesn't line up with the disc's tracks: it lists each PGS subtitle twice (the track and a "forced only" copy it builds) and marks commentary by name. mkvmerge sees only the disc's tracks and their languages. Matching the two would guess at MakeMKV's ordering, and a mismatch would have to stop a fallback that otherwise works. Verify's lossless-track check still applies. | Match MakeMKV's streams to mkvmerge's tracks one by one, pairing the doubled subtitles back up, to carry the commentary flags (closer to Direct, but fragile, and failing closed on any mismatch) |
| D71 | **The strategy history knows a disc by a hash of its title shapes** (each title's playlist, segment map, length and size: what the disc check compares), not by its TheDiscDB release (corrects D66) | Accepted (2026-11-17) | A TheDiscDB release isn't one disc: the owner's 2021 Star Trek set has a UHD and a Blu-ray disc under one release name. The hash identifies exactly this pressing, known to TheDiscDB or not. | The release plus the disc's format, with the hash for unknown discs (readable, but two identical pressings in different sets wouldn't share history) |
| D72 | **A backup names its drive by MakeMKV's number from the scan's drive list** (`disc:N`), checked against the drive list MakeMKV prints as the backup starts | Accepted (2026-11-17) | makemkvcon 2.0.0's `backup` refuses `dev:/dev/sr0` ("Backup source must start with \"disc:\"", exit 10), seen on the first real fallback. The scan already prints the list, so no extra MakeMKV run is needed; the start-up check stops a backup whose number now points at another drive (after a restart or a drive added), and a disc check that rescans refreshes the list. | Ask MakeMKV for its drive list just before each backup (a second short run, always fresh); always `disc:0` (wrong with two drives) |
| D73 | **A remuxed file marks video and its first audio track as default, and nothing else** | Accepted (2026-11-17) | The first real remux set no default flags, and Matroska counts a track without one as default: every audio and subtitle track was, so players may turn subtitles on by themselves. MakeMKV's rips mark the first audio track, and the chosen languages come first. MakeMKV marks its forced-only subtitle copy default, which a remux can't make, so no subtitle is. | Copy MakeMKV's marks from the scan (its track list differs from mkvmerge's: the DTS core split off, each PGS track doubled, as D70 found); clear only the subtitles' flags (every audio track stays default) |
| D74 | **Multi-disc movies move from v0.4 into v0.2**, before metrics and the Library target | Accepted (2026-11-18) | The first real fallback disc (Kill Bill: The Whole Bloody Affair, 2026-11-17) is one half of a two-disc movie; the owner chose to wait for Discern to join it rather than join it by hand. | Keep v0.4 and join by hand meanwhile; metrics or the Library target first |
| D75 | **Discern suggests that a disc is a part, and the user confirms** | Accepted (2026-11-18) | Clues ("Disc 1", "D1", "Part 1"; a main title well under the movie's runtime) are good enough to suggest but not to act on: a bonus disc can carry "D1" too. A wrong suggestion costs one click; a part never auto-imports. | Only when the user sets it (easy to forget on disc 1); automatic from clues (could hold a single-disc movie back waiting for an extras disc) |
| D76 | **A job per disc, tied together in a set** (`disc_sets`, migration 007); the last part joins and imports | Accepted (2026-11-18) | Every part keeps the steps, the fallback, the disc check and Retry that assume one job is one disc. The set is explicit data, not inferred. | One job for the whole set that scans again for disc 2 (most of the engine assumes a job is one disc) |
| D77 | **The parts may go in in any order** | Accepted (2026-11-18) | A lost or damaged disc 1 mustn't block the set; parts record their number and the join orders them. | Disc 1 first (simpler rules, but one disc blocks the rest) |
| D78 | **A part finds its set by movie and part count**; anything unsure asks | Accepted (2026-11-18) | The movie is already confirmed on the review page. Two open sets of one movie, or a count that differs, are rare and must not be guessed. | The user picks the set on every disc after the first |
| D79 | **Parts whose tracks don't line up aren't joined**: the join fails with the difference shown (chosen as Needs you; built as a failed join that Retry runs again) | Accepted (2026-11-18) | Fail closed. Joining only what matches would drop tracks silently. | Join the tracks the parts share |
| D80 | **Cancelling one part cancels the whole set** and deletes the parts' files | Accepted (2026-11-18) | A set is all or nothing, so a half movie never reaches Radarr. | Cancel only that part and let a new disc fill the gap |
| D81 | **The join checks for room first** (the parts' size plus 5 GB) and fails saying what is missing if short (chosen as Needs you; built as a failed join that Retry runs again); parts are deleted only after the joined file is imported | Accepted (2026-11-18) | As D68 does for a backup: fail before minutes of writing, not after. | Run mkvmerge and let a full disk fail it |
| D82 | **A read forgets a waiting disc that went in before it**: a scan, or a CheckDisc rescan that finds the job's disc, notes the tray generation its read began at (after the watcher has seen the drive ready); a waiting disc that went in at or before that generation is forgotten, and a later report of it isn't queued. A failed scan notes nothing | Accepted (2026-12-06) | Seen on the first real set: the drive reported "disc inserted" again during job 17's scan (cause found later with the tray-change log: the drive's own spin-up flip, decision D83), the flag outlived the 2 h backup, and job 18 then scanned the same disc 1. A read sees whatever disc is in the drive, so an insertion before it is covered. Generations, not "clear when a scan starts" (built first, changed after review): the watcher polls every 2 s and can report the disc after the scan's own drive check, and a scan that then fails must not swallow a new disc's job. A tray change during a read raises the generation past it, so that disc still gets a job. Costs no extra scan. | Scan the waiting disc and cancel it quietly if its fingerprint matches the job just ended (catches every case, but a full scan, up to 5 min on a UHD, and an extra job in the history each time) |
| D83 | **A disc goes in only after the drive was seen without one**: "disc ready" starts a job only if the drive read tray open, empty or unreadable since it last read "disc ready"; a flip through "not ready" is the same disc | Accepted (2026-12-07) | Seen with the tray-change log (v0.2.7) on the NAS: after the owner closed the tray, the drive read "disc ready", then "not ready" 12 s into the scan (MakeMKV: "LOGICAL UNIT IS IN PROCESS OF BECOMING READY"), and "disc ready" again 0.7 s after makemkvcon exited. Each such flip was a "disc inserted", and the likely cause of job 18 (D82). D82 can't catch a flip during a successful read, since it raises the tray generation past the read. No disc can change without the tray opening. A swap faster than one 2 s poll would go unseen; the tray generation counts the same changes (a spin-up flip doesn't move it either), so CheckDisc wouldn't rescan for it. Opening, swapping and shutting a tray takes longer than that. Counting flips too would cost a full rescan before every rip whose disc flipped during its scan. | Keep counting flips and have a read also cover any flip during it that wasn't a tray opening (more state for the same result); scan the waiting disc again and drop it if it matches (D82's alternative: a full scan each time) |
| D84 | **MakeMKV's expiry is its own failure; a removed key gets one more run**: MSG 5021 is the `makemkv-expired` failure kind with plain words and no retry; MSG 5073 (an expired key removed) runs the scan once more at once | Accepted (2026-12-07) | Seen on the NAS: the first scan after each start failed with 5073 then 5021 (jobs 16 and 20), because Discern writes the expired beta key in `MAKEMKV_KEY` back at every start, and the next scan worked as an evaluation copy. The generic "MakeMKV stopped with an error" told the user to retry, which can't help an expired version. | A dashboard health warning while MakeMKV has expired (later, with the health checks); stop writing a key MakeMKV removed (Discern can't tell an expired key from a valid one) |
| D85 | **A scan shows MakeMKV's own progress, the time to the second and a pulse**: the scan runs with `--progress=-same`; its step name and share done are kept in memory per drive and shown as a bar and "MakeMKV: <step>"; elapsed time as m:ss for every running step; a CSS pulse on a running step, off for reduced motion | Accepted (2026-12-07) | The owner's request (later list item 14b): a 2.5-5 min UHD scan showed only "N min in", refreshed every 2 s, and looked frozen. MakeMKV already prints progress for rips, and the parser knew the lines. In memory like D30: no database writes, and a restart starts the scan again anyway. Proven on the homelab drive on 2026-12-07 (v0.2.9, job 24): makemkvcon 2.0.0 prints progress during a scan, and the card showed the bar and MakeMKV's step. Without it the page would show the time and the pulse. | Read activity instead ("reading at 18 MB/s, last read 2 s ago", the watchdog's counters for the scan: proves the drive works but not how far, Linux only); the timer and pulse only (shows the page is alive, not that MakeMKV progresses) |
| D86 | **Sign-in through a login page, with sessions kept in the database**: a random token in a cookie, only its SHA-256 in a `sessions` table (migration 008); signing out deletes the row; a changed username or password ends every session | Accepted (2026-12-07) | The owner's request (later list item 14): the browser's Basic-auth popup can't sign out, and the password went with every request. In the database, signing out really ends a session, sessions survive restarts and updates, and ending them all is one delete; the database is already the source of truth. Ending sessions when the login changes is what a user expects of a password change. | A signed cookie (no database, but signing out only forgets the cookie in one browser: a copied cookie stays valid until it expires); sessions in memory (every restart or update signs everyone out) |
| D87 | **A login lasts 30 days, extended with use**, with no "stay signed in" box | Accepted (2026-12-07) | The owner's pick: one user on a home network, often on a phone; fewer sign-ins. Extended at most once an hour, so the dashboard's refresh doesn't write each time. | Ending with the browser, with a "Stay signed in" box for 30 days (the usual web default); always 12 hours without use |
| D88 | **Scripts use an API key**, not the password: `DISCERN_API_KEY` (or `_FILE`), as a Bearer token, for `/api/v1/` and later `/metrics` only | Accepted (2026-12-07) | Section 15 already planned keys for the API. A scraper (the homelab's VictoriaMetrics) then holds a read-only key, not the login. | Basic authentication kept for the API alone (nothing new to set, but every script holds the full login) |
| D89 | **The cookie is `Secure` only when asked** (`DISCERN_SECURE_COOKIE=true`) | Accepted (2026-12-07) | Discern serves plain HTTP on the LAN, where a Secure cookie is never sent back and no one could sign in. Someone behind an HTTPS reverse proxy turns it on. Forwarded headers aren't trusted to decide it, as a client could fake them. | Never Secure (a cookie behind an HTTPS proxy could then also travel over plain HTTP) |
| D90 | **The look: a full-bleed poster** ("B4" of the mockups, chosen 2026-12-09). On a phone the film's poster fills the screen and darkens towards the bottom, where the state, the title, the progress and the recent films sit; on a wide screen the poster takes the right side and fades into black, where the text sits. The review page's decision is a bottom sheet on a phone and a card on the right on a desktop. Without a poster (a scan before the film is known, or a film Discern can't name), a flat drawn disc takes its place, with the disc's label under it and, while scanning, an arc for the share read. A short dark fade sits behind the top bar on every poster. With two or more drives, the poster belongs to the drive that most needs the user (waiting for approval, then copying, then scanning); a multi-disc set being joined counts as copying and is shown like a drive, though the join no longer holds one (owner's choice, 2026-12-09); every other drive gets a compact card with its own small poster and progress, above the recent films. The whole UI becomes dark: the light theme goes, since a poster bleeding into the page needs a dark page | Accepted (2026-12-09) | The owner's pick from four lobby-poster mockups (lightbox, marquee, disc cases, full bleed), tried with eight newer posters and with none. The film is the reason the owner opens the page, and a phone is where the decision is made. The fade keeps the top bar readable on bright posters or posters with credits at the top. | B1 "lightbox" (the poster framed, its blurred copy tinting the page: steadier across posters, Claude's recommendation); B2 marquee (a letter board, bulbs as the progress bar); B3 disc cases (black for UHD, blue for Blu-ray, a sticker for progress); a solid top bar above the poster; for several drives, a split screen (cramped from three) or one page per drive to swipe (a script, and a second drive is easy to miss) |
| D91 | **Posters are saved 780 pixels wide**, replacing D31's 342; every size on the page is scaled from that one file | Accepted (2026-12-09) | A full-bleed poster spans a phone's screen (about 1,170 device pixels) or about 800 CSS pixels of a desktop: 342 looks soft at both. About 100-250 KB per film; D31's checks (image.tmdb.org only, JPEG or PNG, under 2 MB) stay. Posters cached at 342 are fetched again. | 500 pixels (about half the bytes, still soft on a desktop); keeping 342 |
| D92 | **Titles are set in one bundled serif, Newsreader** (Production Type, SIL Open Font License), downloaded from its official source, checked against a checksum, recorded in `THIRD_PARTY.md` and served from `/static/`; the rest of the page uses the system's sans-serif | Accepted (2026-12-09) | The serif gives the titles their cinema-poster feel, and bundling makes them the same on every phone and computer; the CSP stays `'self'`, since nothing loads from a font service. | Each device's own serif (nothing to bundle; Georgia, New York or Noto Serif, so titles differ by device); no serif |
| D93 | **The job page takes the dashboard's poster, shorter** (option A of `dev/mockups/job.html`). On a phone the poster covers the top two thirds; what the job is doing, its title, the progress and time, the steps as a row of four segments (the current one bright, a failed one red), the speeds and the watchdog in one row, the failure's explanation and the buttons sit over its dark part. The disc's titles and the history follow as quiet rows. On a wide screen the poster takes the right side, as on the dashboard. Without a poster, the drawn disc stands in. The review page keeps its own layout until it becomes the bottom sheet (D90) | Accepted (2026-12-09) | The owner's pick. Opening a job should feel like the dashboard's poster, not a different page; the details people check (speeds, the failure's evidence) stay one tap away. The finished file's facts (size, length, tracks) were left for later: Verify reads them, but nothing keeps them yet | A title band: a small poster beside the title over a blurred copy, then panels (more room for details, less poster; closer to the old page) |
| D94 | **The review page's sheet is light and puts the decision first** (D90's bottom sheet, built). The poster, blurred and darkened, fills the page; the film's small poster and title sit at the top (on a wide screen, on the left), and a near-white sheet holds the decision: at the bottom of a phone, a card on the right of a wide screen. The sheet re-sets the page's colour tokens, so its controls take light colours without rules of their own. Open in it: the selector's verdict and holds, the chosen titles and Rip and import. Under the button, rows that unfold, each with its current value on the right: possible other cuts (open when there are any), extras, short clips, part of a set, languages, how Discern chose, backup + remux, the movie with its search, and Cancel. The movie comes first instead while it is unknown, a search is shown, or another movie was picked here | Accepted (2026-12-09) | The owner's picks (light, as the approved mockup; decision first). On a phone Rip is one thumb's reach from the top of the sheet, and the rarely changed choices still show their value without being opened. A movie that is unknown or being changed must be settled before ripping, so it moves above the button | A dark sheet in the page's panel colour (matches the dark UI, less CSS, stands out less); everything open as before, inside the sheet (Rip at the end of a long scroll) |
| D95 | **Settings as rows; the login page with the drawn disc.** Settings is one narrow column under a serif title: small quiet section names, a divider under each choice (the review sheet's rows, in dark), the languages as toggles that turn white when chosen, and a full-width Save at the end. The login page shows the drawn disc (D90's no-poster art) above "Discern" in the serif, then the two fields and a full-width Sign in, with no panel border | Accepted (2026-12-09) | The owner's picks. The last two pages then share the poster pages' type and controls. The login page can't show posters: they sit behind the login (D86), as which films someone owns is private, so it uses the drawn disc, which shows nothing | Settings: today's bordered boxes, only polished (least change, still looks like another app). Login: the name alone |

---

## 18. Milestones

| Version | Scope | Done when |
|---|---|---|
| **v0.1** | One drive, movies, Radarr import, manual approve for every disc, web UI with queue and Needs you, **rip watchdog** with diagnostics bundle | A real disc goes from tray to Radarr with one click; a replayed stall is caught and stopped |
| **v0.2** | (In this order, decision D40: the TheDiscDB index and shape matching; the selector and the benchmark with its CI gate, pre-selecting on the review page; then auto-import.) Selector with evidence and holds, benchmark + CI gate, auto-import (`off` / `trial` / `on`), **multi-disc movies** (decisions D74-D81), metrics, **Library target for movies** (Plex and Jellyfin naming, TMDb key), **Backup + remux fallback** with strategy history | The benchmark number is in the README; trial mode has run on real discs; a movie lands in a library without Radarr; a stalled UHD rip finishes through the fallback; a two-disc movie imports as one file |
| **PC app** (after v0.2, decisions D54-D57) | Discern as a Windows app: the same engine and pages in a Wails window, the PC's own drive, MakeMKV installed at first run, the Library target as the main route, an installer and updates | A disc in the PC's drive lands in a library from the app alone, on a Windows PC without Docker |
| **v0.3** | TV through Sonarr with TheDiscDB episode mapping, and TV in the Library target | A TV disc imports with episodes checked |
| **v0.4** | Editions, upgrade-replace with recycle bin, several drives (multi-disc movies moved to v0.2, decision D74) | |
| **v1.0** | Signed multi-arch releases, user guide, Grafana dashboard, stable config | Someone else installs it from the README alone |

---

## 19. Open questions

1. ~~**ContentHash:** how does TheDiscDB compute it?~~ Answered 2026-11-16: an MD5 over the sizes of the disc's `BDMV/STREAM/*.m2ts` files (each an 8-byte little-endian integer), sorted by file name, as 32 upper-case hex (TheDiscDB's `optical-disc-manifest` specification v1, section 4.1; the retired ImportBuddy hashes sizes the same way). Discern could compute it, but only from the disc's file list, and the container may not mount a disc: it would need a UDF reader in Go. Matching by shape comes first (D39); ContentHash may follow.
2. **Segment maps across MakeMKV versions:** do they stay stable enough to match on? Test with the recorded scans of a few discs on two MakeMKV versions.
3. **Java in the image:** MakeMKV does use Java: `makemkv-bin` ships `blues.jar`, and `makemkvcon` looks for Java in `/usr/lib/jvm` and `/usr/bin/java` (decision D17). Still open: how much size it adds (read it from the first CI image build), and how often `SEG_MainFeature` depends on it. Scan one fake-playlist disc with and without Java on the first real run.
4. **Contributing back:** add an opt-in "send this disc to TheDiscDB" like Engram's, or only link to their instructions (as Rexarr does)?
5. **MakeMKV's debug log:** can `makemkvcon` be told to write it to a named file (a debug option), so the watchdog needn't find it among the open file descriptors? Check `makemkvcon`'s options on the pinned version.
6. **Spotting risky discs before ripping:** does the scan show a Dolby Vision enhancement layer (profile 7) as its own stream? If so, the strategy history can treat "same MakeMKV version + profile 7" as a reason to start with Backup + remux. Check with a recorded scan of a profile 7 disc.
7. ~~Name check~~ Done (decision D13): `danvanton/discern` (`NotNad/discern` before the account was renamed) and its image names are free; the word itself is shared with a few small unrelated projects.
8. **MakeMKV's helpers in the image:** `makemkvcon` is in `/config/makemkv/<version>/bin`, but the oss helpers `mmgplsrv` (DVD menus) and `mmccextr` (closed captions) are in `/usr/bin`. Does `makemkvcon` find them through `PATH`, or only next to itself? Check with a DVD scan on the first real run; if it fails, the installer can link them into its `bin`.
9. **libcurl:** `makemkvcon` loads libcurl when it is there, so the image includes it. What for (the key download for 4K discs, update checks)? Check its debug log on the first 4K scan.
10. **Read-only root filesystem:** the compose example runs with `read_only: true` and a tmpfs `/tmp`. Check that MakeMKV and Java write nowhere else (a scan and a rip on the first real run).
11. **Track selection on a real rip:** `makemkvcon` does apply `app_DefaultSelectionString` from `settings.conf` (seen 2026-11-15: only English tracks kept), and since v0.1.4 keeps a lossless track and its lossy copy (job 7, Star Trek III UHD: TrueHD 7.1 first and default, then AC-3 5.1 EX and two stereo tracks, all English; Radarr filed the file as English). Still open: do lower weights put a second chosen language after the first, and can the scan tell a commentary track apart (so Discern could know before the rip that only commentary is in a chosen language)? Check the first rip with languages chosen: compare the file's tracks (`mkvmerge -J`) with the choice.
12. **MakeMKV on Windows** (for the PC app, D54-D56): how does `makemkvcon` name a drive there (`dev:D:`, or only `disc:N`)? On Linux, `backup` takes only `disc:N` (D72). Does MakeMKV keep its settings, including `app_DefaultSelectionString` (D20) and the key, in a file or in the registry? Can its installer run unattended, and does it need administrator rights? Where does its debug log go (open question 5)? Check on the owner's PC with MakeMKV installed, read-only, before designing the part.
