# Third-party files

| File | What | Version | Source | Licence |
|---|---|---|---|---|
| `htmx.min.js` | [htmx](https://htmx.org) | 2.0.4 | `dist/htmx.min.js` from the npm package `htmx.org@2.0.4` | Zero-Clause BSD |
| `newsreader-72pt-medium.woff2` | [Newsreader](https://github.com/productiontype/Newsreader) by Production Type, display size (72 pt), Medium; the film titles (decision D92) | commit `cfcb4f7af0e52c25e8df2a2431814c8e5fe2e155` | `fonts/static/woff2/Newsreader72pt-Medium.woff2` in the repository | SIL Open Font License 1.1, in `newsreader-OFL.txt` (the repository's `OFL.txt`) |
| `tmdb-logo.svg` | TMDB's logo, "Alt short (blue)", on the Settings page's About section (decision D103) | as offered on 2026-12-11 | `https://www.themoviedb.org/assets/v4/logos/v2/blue_short-8e7b30f73a4020692ccca9c88bafe5dcb6f8a62a4c6bc55cd9ba82bb2cd95f6c.svg`, linked from `https://www.themoviedb.org/about/logos-attribution` | TMDB's trademark, used as its [API terms](https://www.themoviedb.org/api-terms-of-use) (paragraph 3) require; not covered by Discern's licence |

How `htmx.min.js` was obtained, so it can be checked or updated the same way:

1. Download the package tarball from `https://registry.npmjs.org/htmx.org/-/htmx.org-2.0.4.tgz`.
2. Check it against the registry's published integrity value, `sha512-HLxMCdfXDOJirs3vBZl/ZLoY+c7PfM4Ahr2Ad4YXh6d22T5ltbTXFFkpx9Tgb2vvmWFMbIc3LqN2ToNkZJvyYQ==` (from `https://registry.npmjs.org/htmx.org/2.0.4`, field `dist.integrity`).
3. Extract `package/dist/htmx.min.js`.

SHA-256 of the file as committed: `e209dda5c8235479f3166defc7750e1dbcd5a5c1808b7792fc2e6733768fb447`.

How the Newsreader files were obtained:

1. Download `https://raw.githubusercontent.com/productiontype/Newsreader/cfcb4f7af0e52c25e8df2a2431814c8e5fe2e155/fonts/static/woff2/Newsreader72pt-Medium.woff2` and `.../cfcb4f7af0e52c25e8df2a2431814c8e5fe2e155/OFL.txt`.
2. Check each against the repository's own git hash at that commit (`gh api repos/productiontype/Newsreader/git/trees/cfcb4f7af0e52c25e8df2a2431814c8e5fe2e155?recursive=1`, against `git hash-object <file>`): the font `ae9fa5b6b625f2d689e960707c93e8b1fcc711c6` (50,988 bytes), `OFL.txt` `d2d4f407109e9c74b8ab502fc79b912408ab8e41`. The repository publishes no other checksums.
3. Rename them `newsreader-72pt-medium.woff2` and `newsreader-OFL.txt`.

SHA-256 of the files as committed: the font `1837ca05efe92a13961f33c17ae4971fb372aa2dc80770d2cb29022208ea51ab`, the licence `fdfad38143ec470553cae82a1e45320bdd1b9ec70415d37bd0171051d8a4ded8`.

How `tmdb-logo.svg` was obtained:

1. Download the "Alt short" SVG from the link on `https://www.themoviedb.org/about/logos-attribution` (the URL above).
2. Check it against the SHA-256 in its own file name, which TMDB's site sets from the file's content: `8e7b30f73a4020692ccca9c88bafe5dcb6f8a62a4c6bc55cd9ba82bb2cd95f6c` (2,065 bytes). TMDB publishes no other checksum.
3. Look inside it: shapes, one gradient and a `<style>` that fills with it; no script, event handler or link to another file. Rename it `tmdb-logo.svg` and change nothing else: TMDB's terms forbid derivatives of its content.

SHA-256 of the file as committed: `8e7b30f73a4020692ccca9c88bafe5dcb6f8a62a4c6bc55cd9ba82bb2cd95f6c`.

The files are built into the binary with `embed`, so browsers load them from Discern itself, never from a CDN or a font service.
