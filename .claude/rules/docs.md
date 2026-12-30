---
summary: "Run make docs-check; pages compile as MDX"
paths:
  - "docs/**"
  - "fern/**"
---
# Docs site (`docs/`, `fern/`)

Fern builds the pages in `docs/` into https://docs.nvidia.com/nodewright. The site shows released versions only, so a change on `main` appears with the next chart release.

- **Run `make docs-check` from the repository root** before you push; Fern Docs CI runs it too. It needs Node.js and no Fern token. `make docs-preview` serves the same build on localhost.
- **Pages are compiled as MDX.** Outside code, a bare `<` or `{` can break the page, and `<img>` must be self-closing.
- **Add a new page to `docs/index.yml`**, or it is not on the site.
- **Don't edit the version entries** in `fern/docs.yml` and `fern/versions/`: `.github/workflows/publish-fern-docs.yml` writes them at release.
- **The Fern CLI version is `version` in `fern/fern.config.json`**, for CI and `make fern`. Renovate updates it.
