# Third-party files

| File | What | Version | Source | Licence |
|---|---|---|---|---|
| `htmx.min.js` | [htmx](https://htmx.org) | 2.0.4 | `dist/htmx.min.js` from the npm package `htmx.org@2.0.4` | Zero-Clause BSD |
| `newsreader-72pt-medium.woff2` | [Newsreader](https://github.com/productiontype/Newsreader) by Production Type, display size (72 pt), Medium; the film titles (decision D92) | commit `cfcb4f7af0e52c25e8df2a2431814c8e5fe2e155` | `fonts/static/woff2/Newsreader72pt-Medium.woff2` in the repository | SIL Open Font License 1.1, in `newsreader-OFL.txt` (the repository's `OFL.txt`) |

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

The files are built into the binary with `embed`, so browsers load them from Discern itself, never from a CDN or a font service.
