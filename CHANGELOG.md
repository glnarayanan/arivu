# Changelog

All notable changes to this project will be documented in this file.

## Unreleased

- CSV, HTML, and Markdown exports keep a bookmark's URL and saved time when
  its title is missing. List queries skip a row that cannot be scanned instead
  of returning it with blank fields, and the export and link-target queries
  coalesce a missing title, description, or domain to an empty string.
- CI rejects unformatted Go files and anything `go vet` reports, including a
  repeated struct tag like the one that saved the wrong Atom link.
- A test keeps the Go container image on the `go.mod` version and keeps the
  Node pin identical in CI, the release workflow, the capture image, and orb
  setup.

- Updated Node.js to 24.22.3 in CI, the release workflow, the capture
  image, and orb setup. This security release fixes TLS and HTTP/2 issues
  in the Node runtime that the native capture archive and the capture image
  ship, including a remotely reachable TLS server crash (CVE-2026-126051,
  High) and HTTP/2 stream and buffer handling flaws (CVE-2026-123863,
  CVE-2026-123865, CVE-2026-123866, CVE-2026-123874, High).
- Updated `golang.org/x/crypto` to 0.59.0 (and `golang.org/x/sys` to
  0.50.0), which clears the module-level GO-2026-5932 finding for the
  unmaintained `openpgp` package. Arivu does not use that package.
- Monolith 2.11.6 for the capture runtime is now built with Rust 1.100.0.
- Orb setup now reads Go's version from `go.mod`, warms the Go build cache,
  and checks capture manifests, tool versions, and installed dependencies
  before reusing them. Repository rules now ignore orb portal metadata.
- Updated the Go toolchain to 1.27.4 (including the container and orb setup),
  which fixes an HTTP/1 server crash caused by a `MaxBytesReader` header race
  in `net/http` (GO-2026-6859) reported by the vulnerability scan.
- Updated the capture runtime's Playwright to 1.65.1 (Chromium 159) and
  JSDOM to 31.0.1. Neither release changes how the capture helper parses
  pages, starts Chromium's sandbox, or authenticates to the safe proxy.
- Updated `github.com/mattn/go-sqlite3` to 1.14.53.
- Updated `golang.org/x/net` to 0.63.0. The release only changes the HTTP/2
  transport, which Arivu does not import.
- Updated the `peter-evans/create-pull-request` action used by the OpenWiki
  workflow to 8.1.3.

## [1.8.5] - 2026-11-09

- Atom feeds now save each entry's main article link. Before, the feed
  reader ignored each link's `rel` value and took whichever link came first,
  so entries that list a comments, enclosure, or "via" link before the
  article could save the wrong page.
- Updated `golang.org/x/net` to 0.62.0, which fixes two HTML parsing issues
  (GO-2026-6860, GO-2026-6866) on the page fetching path.
- The `arivu` and `capture` container images now upgrade their Debian
  packages when built, so they include security fixes released after the
  base images were published (for example `apt`/`libapt-pkg7.0` 3.0.4,
  `zlib1g` 1:1.3.dfsg+really1.3.1-1+deb13u1, and `libnss3`
  2:3.110-1+deb13u5 in the capture image). Rebuild the images to pick up
  new fixes.
- The `capture` container image no longer ships npm, npx, corepack, or yarn.
  The helper only runs `node`, as in the native capture archive, and the
  npm bundled with the Node image was the only source of the flagged
  `brace-expansion`, `undici`, `glob`, `minimatch`, `ip-address`, and
  `postcss-selector-parser` packages in that image. The capture
  dependencies are still installed with npm in the build stage.

## [1.8.4] - 2026-10-24

- Embeddings now work with providers other than Gemini. Before, every
  embedding call failed with `provider_not_configured` unless text generation
  used Gemini, so semantic search ranking, related items, Graph similarity
  links, and similar-content duplicates silently stopped working with any
  other provider.
- Admin > Settings (and Settings > Provider settings) now has two labelled
  groups, **Text generation model** and **Embedding model**. The embedding
  provider can be "Same as text generation" (the default), any
  embedding-capable preset, or Off; it has its own model, API key (encrypted
  with `SECRET_KEY` and only shown masked), Base URL, and optional dimensions.
  `EMBEDDING_PROVIDER`, `EMBEDDING_API_KEY`, `EMBEDDING_MODEL`,
  `EMBEDDING_BASE_URL`, and `EMBEDDING_DIMENSIONS` are the environment
  fallbacks. When embeddings are not configured, the section says why and
  lists the affected features.
- Embedding-capable presets: Gemini (native API), OpenAI, OpenRouter, Mistral,
  Fireworks AI, Perplexity (base64 int8 vectors), Ollama/local, LM Studio, and
  Custom (any OpenAI-compatible `POST /embeddings`). xAI, Anthropic, DeepSeek,
  Groq, Cerebras, Z.ai, MiniMax, Together AI (no serverless embedding models),
  and the Hugging Face router (chat only) are shown as text-only, based on
  each provider's public API docs as of October 2026.
- Each stored vector records its space, `provider/model@dimensions`, and
  vectors from different spaces are never compared. Changing the embedding
  provider, model, or dimensions excludes older vectors at once and rebuilds
  them with a new `embedding.reembed` background job: batches of 16 at low
  priority on the existing worker, resumed after restarts, and scheduled at
  startup, hourly, after settings changes, or with **Re-embed now**. A wrong
  embedding model id or Base URL pauses the pass as a visible failed job
  instead of sweeping the library. Graph
  search falls back to keyword ranking, the Graph keeps entities and concepts,
  and related items explain a missing embedding model.
- A missing embedding model is reported as `embedding_not_configured` ("The
  embedding model is not configured...") on Admin > API Usage and in the log,
  instead of the text provider's `provider_not_configured`. API Usage also
  shows the embedding model with embedded, stale, and missing counts, and
  `GET /api/admin/embeddings` returns the same status.
- Fixed the LM Studio and Hugging Face presets being saved as Custom.
- **Upgrade note:** existing vectors are labelled
  `gemini/gemini-embedding-2@768` on first start. Gemini deployments keep them
  unchanged. On any other text provider that offers embeddings (for example
  OpenRouter), "Same as text generation" starts using that provider's default
  embedding model and key, and the first start embeds existing items in the
  background, which uses that provider's quota. Choose a different embedding
  model or Off in Admin > Settings before or after upgrading if that is not
  wanted.

## [1.8.3] - 2026-10-24

- Fixed blank capture attempt history in `GET /api/bookmarks/{id}`. A NULL
  `retry_of_id` (every attempt that is not a retry) broke the row scan, and the
  ignored error left every field except `id` empty, hiding each attempt's
  status, engine, and error code. Rows that still fail to scan are now logged
  and skipped instead of returned blank.
- Chromium's own sandbox is now on in the Compose capture container, without
  loosening the container: no capability is added, `no-new-privileges`, no
  network, the read-only root, and the non-root user all stay. A renderer
  compromised by a hostile page now also has to escape Chromium's sandbox
  before it can reach the helper or its sockets. Two profiles in
  `capture/security` make it possible, each Docker's default plus only what
  the sandbox needs: a seccomp profile (`clone` may create user, pid, and
  network namespaces, `unshare` only a user namespace, and `chroot` works
  inside them; `socket` is limited to AF_UNIX, AF_INET, and AF_INET6 like the
  native unit, so no netlink) and an AppArmor profile (`docker-default` plus
  `userns`). **Before deploying 1.8.3 on an AppArmor host such as Ubuntu,
  install the AppArmor profile** (`apparmor_parser -r -W`; see "Compose /
  PaaS" in `openwiki/operations/deployment.md`). Docker refuses to start the
  capture container while the profile is missing, and when that happens
  during an upgrade Compose also leaves the app stopped. Hosts without
  AppArmor need nothing. `ARIVU_CAPTURE_APPARMOR_PROFILE` names the profile
  (default `arivu-capture`).
- The helper launches Chromium with `chromiumSandbox: true` when
  `ARIVU_CAPTURE_CHROMIUM_SANDBOX` is on (the capture image's default) and
  fails closed: it never relaunches with `--no-sandbox`. If the sandbox cannot
  start, the helper exits with a one-line reason and Arivu keeps saving
  through direct HTTP. Before each capture loads the page, the helper also
  checks that the browser's renderer runs in its own user, pid, and network
  namespaces, chrooted, under an extra seccomp filter; otherwise that capture
  fails with `browser_sandbox_unavailable`. The startup log line and
  `node src/preflight.mjs` report `sandbox active`. Native installs are
  unchanged: the variable is unset there, so Chromium still runs with
  `--no-sandbox` inside the systemd unit's isolation.
- Capture helper preflight failures now print one line
  (`capture helper preflight failed: ...`) instead of a Node.js stack trace.

- Fixed complete capture on installer hosts silently falling back to direct
  HTTP. Every browser attempt failed with `browser_runtime_failed`, so no
  installer host has completed a browser capture since native capture
  shipped. The app creates each attempt under `/run/arivu-capture/attempts`,
  but that directory was never created, and `arivu.service` runs with
  `ProtectSystem=strict`, which leaves all of `/run` read-only to the app
  anyway. The attempts root is now `/run/arivu/capture-attempts`, created by
  the app's own unit (`RuntimeDirectory=arivu arivu/capture-attempts`, mode
  `0750`, group `arivu`) and set in both `arivu.env` and the capture unit.
- `arivu-installer upgrade` now rewrites the managed `arivu.service` and
  `arivu-capture.service` units, moves `ARIVU_BROWSER_CAPTURE_RUNTIME_DIR` in
  `arivu.env` off the old default (a custom value is kept), and runs
  `systemctl daemon-reload` before restarting. A failed activation puts the
  previous files back. Keep local overrides in `*.service.d` drop-ins; those
  are not touched. Run the upgrade through the one-line bootstrap, which
  fetches the new installer first; `sudo arivu-installer upgrade` from an
  older installer only swaps binaries, so run `sudo arivu-installer upgrade`
  once more afterwards (or `reconfigure`) to apply the unit changes.
- Added a two-service Docker Compose stack (`compose.yaml` at the repository
  root) for container hosts and self-hosted PaaS platforms such as Dokploy.
  `capture/Dockerfile` builds the capture helper with the same pinned Node,
  Playwright Chromium, and Monolith as the native release, and the stack runs
  it with no network, no capabilities, `no-new-privileges`, a read-only root,
  and a memory cap, reaching the web only through the app's per-attempt proxy
  socket. The single-service `deploy/compose.yaml` sample is replaced by it.
  The installer path is unchanged.
- Added `arivu backup`, `arivu restore`, and `arivu healthcheck`. `backup`
  writes the same verified snapshot format as `arivu-installer backup` and is
  safe while the server runs, so `arivu reprocess --apply` works in containers.
  `restore` moves an installer or container backup into place, verifies it
  first, rolls back on failure, and refuses while the server has the database
  open. The container image's health check uses `healthcheck`. The installer's
  backup and restore now share this code with no change in behavior.
- The app image accepts an `ARIVU_VERSION` build argument so container builds
  can report their release tag.
- Corrected the documented Monolith, Playwright, and JSDOM versions to the
  pinned 2.11.6, 1.64.1, and 30.1.3.
- Install and upgrade now stop before replacing anything when a local systemd
  drop-in for the capture service refers to a file inside
  `/usr/local/lib/arivu-capture` that the new capture runtime does not ship.
  That directory is replaced as a whole, so such a file used to disappear,
  the capture service failed to start, and the upgrade rolled back with only
  a systemd error.

## [1.8.2] - 2026-10-22

- Updated Node.js to 24.22.1 for CI, releases (and so the shipped capture
  runtime), and the orb setup. This security release rejects certificate
  chains that contain the compromised eMudhra intermediate keys, updates the
  bundled root certificates and OpenSSL, and fixes TLS, HTTP, DNS, crypto,
  and Brotli advisories. The OpenWiki workflow moves to Node.js 24 as well.

## [1.8.1] - 2026-10-21

- Updated the Go toolchain to 1.26.10 (including the container and orb setup),
  which fixes the `crypto/x509` intermediate certificate advisory
  (GO-2026-6809) reported by the vulnerability scan. That advisory is Go's
  denylist for the eight compromised eMudhra intermediate CA keys.
- Updated Node.js to 22.23.3 for CI, releases, and the orb setup. Releases
  copy this Node binary into the native capture runtime, which was still on
  22.23.1 and missed the 22.23.2 security release. Also updated the capture
  runtime's Playwright to 1.64.1 and JSDOM to 30.1.3.
- Moved to the current stable toolchains: Go 1.27.3 and Node.js 24.22.0 LTS
  (CI, releases, the shipped capture runtime, and the orb setup). The
  container image now builds and runs on Debian trixie instead of bookworm,
  whose regular security support ended in June 2026.
- The native capture runtime now ships Monolith 2.11.6, built with Rust
  1.99.1. The flags capture passes are unchanged, and Monolith still sends
  every fetch through the capture relay via the proxy environment.
- CI runs govulncheck v1.9.0; releases use attest-build-provenance v4 and
  download-artifact v8, which now fails on an artifact digest mismatch.

## [1.8.0] - 2026-10-18

- Fixed the public share page, which always showed "unavailable" because its
  script read an undefined result-count element.
- Restyled the embedded app in the Spaziobianco direction with a coral accent:
  warm paper surfaces, borderless muted cards with soft shadows, STIX Two Text
  headings, charcoal gradient buttons, hairline dividers, and a split sign-in
  screen with a static dithered art panel. Routes, navigation, and behavior are
  unchanged. Noto Serif is replaced by self-hosted STIX Two Text, and the app
  shell cache moves to v8.
- Updated the Go toolchain to 1.26.9 (including the container and orb setup),
  `golang.org/x/net`, `golang.org/x/crypto`, and `golang.org/x/sys`, which
  clears the standard library and network advisories reported by the release
  vulnerability scan. Also updated the capture runtime's JSDOM, Playwright,
  and a transitive source-map package, and the GitHub Actions checkout and
  Node setup steps.
- Changed the OpenWiki workflow's OpenRouter model from `z-ai/glm-5.2` to
  `deepseek/deepseek-v4.1-flash`.

## [1.7.0] - 2026-09-30

- Updated SQLite, Go crypto/network libraries, JSDOM, and Playwright. Patched
  the capture runtime's transitive undici WebSocket denial-of-service issue.
  Builds now use Go 1.26.8, including the container and orb toolchains.
- Pinned OpenWiki setup actions to commits and stopped leaving the repository
  write credential in its checkout while the documentation tool runs.
- Added optional conversations and three-question quizzes from original saved
  passages. Preview the sources and provider before sending; inspect exact
  cited quotes and save answers or passages as editable notes with source links.
  Sessions support up to eight sources and six chat turns, retain recent
  follow-up context, and stop generation when a source changes or disappears.
  Quiz answers stay hidden until submission. Full backups include sessions;
  restore retains distinct snapshots without overwriting continued chats.
  Quote checks do not prove AI claims; reading and search still work without AI.
- Focused navigation on Home, Library, Notes, and Search, with Review and Graph
  under More. Retired planning controls, tasks, recurring reminders, typed
  objects, calendar import, and the standalone Insights page. Useful legacy
  content now becomes editable notes at startup and enters search immediately.
  Full backups retain exact legacy records; repeat imports preserve note edits
  and deletions, including mixed-format version-3 backups. Old workflow APIs
  return authenticated `410 Gone`; queued reminder emails no longer send.
- Added an atomic preservation foundation for the planned workflow retirement.
  It retains exact legacy records and can convert useful content into notes
  without overwriting edits or recreating deleted notes.
  Full JSON backups now use version 3, include preservation records,
  remap owned note references on restore, and reject unsupported future versions.
- Restricted Graph relationship reads to selected endpoints without changing
  edge-family precedence, feedback filtering, or edge limits.
- Batched search-result feedback by exact item keys, preserving candidate
  selection, scores, and stable ranking ties.
- Batched Notes-list states, tasks, reminders, links, and endpoint titles while
  preserving response order, per-note limits, and owner isolation.
- Batched Library capture-status reads, search-index rebuild reads, export
  details, and Insights concept reads. Graph now fetches embeddings only for
  selected nodes and reuses vector norms. Routes, result limits, search swaps,
  and export fields remain unchanged. See the
  [benchmark and verification report](openwiki/testing/performance-optimization.md).
- Removed 58 low-value Go tests and added seven focused checks for the batched
  reads. Statement coverage is 45.73%, down from 47.13% before pruning.
- Simplified sign-in, password recovery, and invite acceptance to focused
  account forms by removing the promotional side panel.
- Removed the import-settings action from Insights when saved items require
  reprocessing; import settings cannot perform that recovery.

## [1.6.0] - 2026-08-29

- Restored WCAG AA interactive contrast: placeholders use `--base-600`,
  primary actions use `--accent-700` with white labels, hover states return
  to `--accent-50` / `--accent-800`, and disabled controls use solid sand
  instead of faded coral. The sign-in panel now explains private
  self-hosting and the capture-connect-discover loop. Library hides empty
  Collections chrome, keeps primary filters visible, and puts secondary
  filters behind More filters. Graph labels and hit areas are larger.
  Insights empty states now point to Capture, Library, or import settings.
- Restyled the embedded app onto Brightlight's white dashed-rail grammar:
  `--accent-500` pills, sand-100 muted controls, compact serif titles, ringed
  fields, and a split sign-in layout without licensed imagery. Routes,
  navigation, and operate behavior are unchanged.
- Upgraded to Go 1.25.13 to fix six reachable standard-library vulnerabilities,
  including denial-of-service flaws in URL, TLS, HTTP, XML, and ASN.1 handling.
  Also upgraded `golang.org/x/crypto` to 0.55.0, `golang.org/x/net` to 0.58.0,
  and the bundled SQLite driver to 1.14.50.
- Made bookmark, note, X-source capture, deletion, and administrative retry
  workflows atomic across their required SQLite rows and durable processing
  jobs. Search-index rebuilds now prepare replacements before atomically swapping
  both regular and FTS projections, preserving the previous searchable state on
  failure instead of exposing an empty or partial index.
- Added generation-scoped frontend routing so a slow superseded route cannot
  replace the current page or dispose its listeners. Centralized browser-extension
  bearer requests in the background worker, including safe URL joining, bounded
  extension-only paths, normalized errors, and expired-token cleanup.
- Upgraded the isolated capture runtime to Playwright 1.62.1 and JSDOM 30.0.1,
  removing the vulnerable transitive Undici 7 dependency; raised its documented
  Node.js minimum to 22.22.2. Also upgraded the bundled SQLite driver to 1.14.49
  and GitHub Actions' Go setup action to v7.

## [1.5.0] - 2026-07-15

- Fixed complete browser captures to fetch every image referenced by the
  Readability projection through the attempt-scoped safe proxy, before optional
  preservation artifacts consume the byte budget. Browser navigation now uses
  a normal Chromium identity so bot-sensitive publishers do not degrade into a
  stored `Forbidden` reader page.
- Added the same owner-scoped reader-image localization to ordinary direct HTTP
  captures, so installations without the optional browser helper still download,
  store, and rewrite article figures instead of silently removing them. Text-only
  captures now report `saved` rather than inaccurately claiming `preserved`.
- Corrected reading-time estimates to use 238 words per minute with upward
  rounding. When a model provider is unavailable or rejects its output,
  summaries now prefer the publisher's description and preserve decimal version
  numbers instead of truncating titles such as `Claude Code 2.0` to `2`. Rich
  model output is salvaged field-by-field after validation instead of losing all
  executive-summary paragraphs, key points, and highlights because one field
  failed; evidence-derived rich fields remain available during provider outages.
- Made Administration's API Usage view operationally useful by listing durable
  failed jobs and summaries with owners, bookmark links, attempts, timestamps,
  provider/model metadata, safe provider error codes, and recorded failure
  details. Admins can safely retry failed bookmark-processing jobs without
  deleting their failure history; duplicate active retries are rejected and
  every retry is audited. Failure tables now retain legible column widths and
  non-breaking actions, and admins can bulk retry selected failures or the most
  recent failed processing attempt per bookmark for a specific user.
- Preserved safe native MathML in archived reader content so matrices,
  fractions, superscripts, and display equations retain their mathematical
  layout instead of collapsing into a wall of text. Equally good successful
  recaptures now refresh older evidence, so Reprocess activates extractor fixes
  rather than retaining a stale reader solely because its quality score tied.
- Reduced Library noise by showing saved and user-authored items by default and
  moving generated concepts and entities into a clearly labeled secondary view;
  both remain searchable and available in Graph.
- Restored keyboard-first workflows from the legacy application: quick capture,
  search focus, quick actions, printing, saved-item navigation, and Escape
  handling. A discoverable `?` shortcut guide is also available from Quick
  actions, while single-key commands stay disabled during form entry and in
  dialogs. Persistent Capture, Search, and More actions show compact shortcut
  hints on larger screens so the commands can be learned without opening the
  guide.

## [1.4.0] - 2026-07-14

- Added the optional isolated browser-capture service using pinned Playwright /
  Chromium, Mozilla Readability, JSDOM, and Monolith dependencies. Rendered
  capture runs headlessly in the background through an attempt-scoped,
  authenticated, SSRF-safe egress proxy and cannot open a user-visible tab.
- Added evidence selection that can upgrade weak direct extraction from the
  rendered DOM without allowing a challenge page or failed browser run to
  replace the last good reader copy.
- Added owner-scoped, content-addressed reader media, local library thumbnails,
  responsive figures, screenshots, PDFs, source responses, and self-contained
  HTML preservation. Offline previews are lazy, sandboxed, server-inerted, and
  capped separately from downloadable artifacts.
- Added installer-managed native capture artifacts for AMD64 and ARM64 with
  streaming checksum verification, safe bounded extraction, dependency and
  preflight checks, hardened systemd activation, opt-out/reconfigure controls,
  bounded downloads, Ubuntu 22.04+/Debian 12+ native compatibility, and
  transactional upgrade rollback. Operators never need Docker or npm, while the
  Go binary and embedded frontend remain dependency-free.

## [1.3.0] - 2026-07-13

- Fixed Home so Pulse, Focus, Review, and Board keep their shared navigation;
  separated Focus status filters from Home routing; removed Pulse's cross-column
  whitespace; condensed Review with deduplicated memories and optional follow-up
  forms; and made Board fill wide desktops while retaining horizontally
  scrollable Kanban lanes on constrained screens.
- Added owner-scoped nested collections with ordered siblings, safe moves and
  cycle prevention, non-recursive deletion, and hierarchy-aware backup restore.
- Added an opt-in, dependency-free browser preservation helper boundary with
  strict JSON, timeout, staging confinement, format/MIME/size validation, and
  authenticated screenshot/PDF/HTML artifact presentation.
- Added capture-attempt and typed-artifact persistence, evidence-version binding
  for annotations, crash-safe bounded storage of original direct-fetch responses,
  owner-checked artifact APIs, and stable capture terminal states without changing
  the one-binary SSRF-safe direct-fetch baseline.
- Added Settings controls for per-user AI tagging and RSS/Atom subscription
  lifecycle/status, bookmark scroll-progress and capture-history presentation,
  retained-evidence inspection, collection management, and one-time-copy public
  bookmark links with owner list/revoke controls. Removed the duplicate profile
  import/export action and normalized legible hover states across clickable UI.
- Added snapshot public shares with digest-only tokens, expiry/revocation,
  dedicated non-leaking projections, bounded public RSS, explicitly selected
  screenshot/PDF artifacts, rate limiting, and noindex/no-store defaults.
  Membership now freezes selected evidence and all public fields, migrations
  safely backfill existing rows, public snapshots survive private bookmark
  deletion, and the reader uses self-hosted CSP-safe assets and product styling.
- Added CLI-audience agent parity for collections, feed subscriptions, and
  public-share lifecycle operations with bounded mutation quotas.
- Backups now cover adjacent assets with a verified size/hash manifest while
  retaining restore compatibility with legacy manifest-free backups.
- Artifact storage now supports multiple logical references per content object,
  enforces a configurable logical per-user quota, and safely migrates legacy
  `storage_key` uniqueness. Backup hashing streams data and excludes staging;
  restore validates live DB references and activates database/assets as a pair.
- Asset maintenance now reports missing referenced objects, retains shared live
  objects, and grace-cleans stale staging and unreferenced content safely.

## [1.2.1] - 2026-07-13

### Fixed

- Made database migration apply schema in additive-safe phases: create tables and
  unique indexes first, run column ensures, then create non-unique indexes. This
  lets existing installs gain quality metadata columns before indexes that
  reference them, so self-hosted upgrades no longer fail on start with
  `no such column: enrichment_version`.
- Install and upgrade paths now `chmod 0755` release binaries after write so a
  restrictive root umask cannot strip execute bits (`Permission denied` /
  systemd `203/EXEC`). Failed upgrades include best-effort `systemctl status`
  and recent `journalctl` output to speed diagnosis.

## [1.2.0] - 2026-07-12

### Added

- Added privacy-safe aggregate quality auditing and an explicit, dry-run-first
  reprocessing CLI with scope guards, verified backup matching, bounded durable
  batches, idempotent run tracking, and redacted run-status reporting.
- Added a 30-case synthetic quality corpus covering evidence, summary
  faithfulness, semantic precision, extraction failures, unusual text, and
  prompt injection without production bookmark contents.

### Changed

- Documented evidence provenance, bounded summary and semantic guarantees,
  insight-versus-recommendation semantics, and staged backup/repair/rollback.
- Kept incomplete and metadata-only captures as repairable bookmark records
  while excluding them from Graph unless the user intentionally connected them;
  focused Graph reads and relationship validation use the same eligibility rule.
- Hid unresolved X placeholders whose Library title and body are only the same
  `t.co` short link while retaining the bookmark record for later repair.
- Replaced generic `Post / X` projection labels with useful source context and
  made visual Graph nodes link directly to their saved knowledge destination;
  the accessible node list now uses the same direct links with a legible
  high-contrast hover state.
- Bounded provider work within a four-minute bookmark lease, made summary
  retries share one deadline, and replaced raw provider telemetry errors with
  safe classified codes and messages.
- Quarantined unversioned or unsupported legacy entities and concepts from
  Library, Graph, and Insights; source-aware reprocessing now reports missing X
  evidence as partial instead of completed, and X Sync repairs existing rotten
  duplicates from HTML-entity-decoded API evidence before requeueing analysis.
  Unvalidated legacy summaries no longer block a safe fallback swap when
  replacement model output fails validation, while unavailable historical X
  items keep their bookmark and receive only deterministic title decoding plus
  generated-state cleanup.

## [1.1.0] - 2026-07-11

### Added

- Promoted Notes to the primary desktop and mobile navigation and removed its
  duplicate profile-menu entry so the core writing workspace is always visible.
- Added the knowledge-centered Home, Library, Notes, Graph, Insights, and Search / Ask
  experience around the Capture -> Connect -> Discover -> Learn loop, while
  preserving legacy deep links as query-aware compatibility routes.
- Added cursor-based `/api/library/items`, bounded typed
  `/api/knowledge-graph/v2`, and evidence-backed `/api/insights` endpoints with
  strict user scoping, deterministic ordering, focused graph expansion,
  provenance, confidence, and durable relationship/insight feedback.
- Reworked the complete embedded interface with a Brightlight-derived,
  light-only warm editorial system: white and sand surfaces, coral accents,
  serif headings, sans-serif UI text, dashed rules, compact radii, pill
  controls, and restrained shadows. This changes look and feel only; routes,
  navigation, menus, options, content hierarchy, and functionality remain
  unchanged. OFL-licensed Geist and Noto Serif fonts are served first-party;
  the Astro/Tailwind reference and its licensed assets are not shipped.
- Added `knowledge_feedback` backup/restore support so useful, not-useful,
  snoozed, dismissed, and confirmed derivative feedback survives export while
  inferred relationships remain rebuildable.
- Added per-bookmark reprocessing from the reader while preserving manual data
  and the previous archive until refreshed content is ready.
- Added inline reader annotation capture with optional notes, selection-derived
  text-quote selectors, retryable errors, Escape/Cancel behavior, and a
  narrow-screen bottom composer while preserving the manual annotation form.
- Added opt-in browser-extension inline annotations for external page text,
  including dynamic optional-host registration, Arivu-origin exclusion,
  exact-URL bookmark get-or-create, and extension-audience capture tests.
- Added `arivu version`, `arivu --version`, `arivu-installer version`, and
  `arivu-installer --version`; tagged release builds inject the exact Git tag
  into both binaries so installed versions remain authoritative.
- Created the standalone low-dependency Go repository for Arivu.
- Included the embedded frontend, SQLite persistence, auth/session subsystem, safe fetcher, sanitizer, job queue, provider clients, browser extension, deployment assets, and legacy migration tooling.
- Added contribution guidelines, code of conduct, GitHub sponsorship metadata, and expanded security reporting policy.
- Documented that `glnarayanan/arivu` is the active repository and `glnarayanan/arivu-legacy` is retained as the archived historical implementation.
- Added fork guidance for the canonical Go module path and made outbound fetch user-agent branding configurable.
- Added persistent frontend design context for future UI work.
- Added an interface quality audit covering accessibility, performance, theming, responsive behavior, and design anti-patterns.
- Added public password recovery and invite acceptance entrypoints to the embedded frontend.
- Added a tiny embedded SVG favicon for the browser UI.
- Added second-brain persistence for notes, bookmark-note links, annotations, normalized tags, tag aliases, saved searches, review events, and import source metadata.
- Added web APIs for notes, bookmark annotations, tags, tag aliases, saved searches, review completion/snoozing, and per-user background job status.
- Added cited local answer mode for saved-item search, with citations back to matching bookmarks.
- Added Markdown/Obsidian-style bookmark export and a real Settings import/export panel.
- Added Settings tag management for canonical tags and aliases.
- Added Settings profile and API key panels backed by the existing profile, password-change, and admin key routes.
- Added model-provider settings for text generation with OpenAI-compatible, Anthropic, Gemini, local, and custom presets; non-admin users no longer see the API Keys settings tab, keyless local providers work without dummy secrets, and provider changes replace stale model and credential state atomically.
- Added Settings connection controls for X status, connect, sync, and disconnect using the existing X routes.
- Added an admin audit log API and Admin page panel for recent sensitive account, settings, and auth events.
- Added a standalone Notes screen for creating, editing, and deleting freeform notes.
- Added deterministic bookmark enrichment for summaries, bullets, highlight quotes, suggested tags, graph entities, and graph concepts when provider AI is not configured.
- Added real embedded UI routes for review, daily memory, duplicate detection/merge, knowledge graph exploration, bookmark annotations, linked notes, read state, related items, and processing status.
- Added an installable PWA manifest with a mobile/browser share target that pre-fills dashboard capture.
- Added a reader control for copying selected archived text into a new quote annotation.
- Added inline reader controls for editing and deleting saved annotations.
- Added standalone notes to the daily review queue, with note completion and snooze support.
- Added a durable Inbox processing loop for bookmarks and notes, including per-item stage, priority, next action, reader controls, review context, and JSON backup/restore support.
- Added explicit bookmark/note links with backlink reads, bookmark-page controls, per-user ownership validation, and JSON backup/restore support.
- Added reminders for bookmarks and notes with due-time reads, completion/deletion APIs, bookmark-page controls, ownership validation, and JSON backup/restore support.
- Added an assistant action approval ledger for bounded second-brain mutations, with proposal, approve, reject, failed-action tracking, and an embedded Assistant review page.
- Added durable action items for bookmarks and notes, with inline Inbox/bookmark controls, completion/deletion APIs, ownership validation, and JSON backup/restore support.
- Added a Focus page that gathers pending action items and reminders without adding backend dependencies.
- Added note-side action item and reminder controls so standalone notes can carry the same open loops as bookmarks from the Notes page.
- Added note-side explicit links and backlinks, including note-to-note link creation from the Notes page.
- Added a unified per-user search index for bookmarks and notes, a typed `/api/search/items` retrieval API, and a quota-protected `/api/search/rebuild` repair path.
- Added timezone-aware recurring reminders with custom day intervals, notification channels, edit and snooze APIs, due-state response metadata, and idempotent scheduled Resend email jobs.
- Added an Assistant planning endpoint and guided UI that generate inert, reviewable drafts from Inbox, Review, search, or a specific saved item before queueing any proposal.
- Added a `/notes/:id` note workspace, note-to-bookmark links, Inbox bulk triage, keyboard Inbox stage shortcuts, Review reason labels, and Focus views for pending, overdue, today, upcoming, and completed open loops.
- Added a slim `/api/link-targets` route for bookmark/note link pickers so
  detail pages can populate relationship selectors without fetching note bodies
  or bookmark archive text.
- Added a `/today` signed-in cockpit with per-day daily notes and existing
  Inbox, Focus, Review, recent-note, and memory-jogger signals.
- Added a dependency-free command palette on the global Actions button and
  `Cmd/Ctrl+K` for navigation, capture, notes, search, cited answers, and
  current-item task/reminder/link actions.
- Added URL-bearing OPML, RSS/Atom, and CSV/TSV import parsing for feed lists
  and Readwise/Kindle-style exports that include source URLs.
- Added user-scoped recall feedback for search, cited answers, and Review,
  including why-shown metadata, freshness scores, backup/restore support, and
  never-resurface handling.
- Added an app-shell service worker and offline dashboard capture queue that
  replays saved URLs when the signed-in browser comes back online.
- Added browser-native dictation controls for daily notes, dashboard quick
  notes, standalone notes, and bookmark-linked notes.
- Improved import trust signals with clearer supported-format copy and native
  progress bars over existing import job counters.
- Hardened article extraction for Substack-style newsletter markup, excluded
  discussion sections, retained page descriptions, and surfaced partial
  extraction instead of silently treating comment-only content as complete.
- Added Settings and API media import for EPUB/PDF/text/HTML/Markdown files,
  pasted transcripts, pasted OCR text, and optional Gemini-backed image OCR,
  saving each import as a searchable `media:*` note.
- Added browser-local read snapshots for saved pages, notes, Today, Review,
  Inbox/work queues, reminders, memory jogger, and typed search so recent
  second-brain views remain readable when offline.
- Added source-jump controls and text-quote selector metadata for reader
  annotations captured from archived page selections.
- Added typed knowledge objects, topic evolution, a fixed Today board, ICS
  meeting import, and CLI-audience agent routes for scoped search, reads, notes,
  tasks, reminders, and decision recording.
- Added JSON backup/restore coverage for knowledge objects with source-reference
  remapping.
- Added a first-party `arivu-installer` CLI for end-to-end Linux VPS installs,
  including shared-host preflight, proxy-mode planning, systemd/env rendering,
  backup/restore helpers, checksum verification, and operational commands.
- Added a checksum-verifying `deploy/install.sh` bootstrap script for the
  one-command installer flow.
- Added installer support for pinned release versions, TLS email rendering in
  Arivu-managed Caddy snippets, and reconfiguration defaults loaded from the
  existing generated env file.
- Added `arivu admin bootstrap --password-stdin` for installer-safe first-admin
  creation without passing passwords through shell arguments.
- Added a tag-based release workflow that publishes Linux app and installer
  artifacts, checksums, build info, module inventory, and provenance
  attestations.

### Changed
- Bookmark enrichment now preserves successful model-generated bullets,
  highlights, and suggested tags instead of overwriting them with local fallback
  text; bookmark pages render the associated long-form explanation, leading
  capture banner text is trimmed before analysis, and Gemini semantic search
  uses `gemini-embedding-2` after `text-embedding-004` retirement.
- Documented that local `go run` processes are fixed build snapshots: restart
  them after source or branch changes, while SQLite-backed runtime settings take
  effect without a restart; added the persistent local development health check.
- Installer upgrades now download and checksum-verify both the Arivu app and
  installer from the same release, replace them transactionally, and roll both back
  when service activation or health checks fail. The one-line bootstrap now
  detects an existing install and repairs older installers through an in-place
  upgrade instead of relaunching the setup wizard.
- Mutable embedded frontend assets now require cache revalidation. Service
  worker update checks bypass stale HTTP cache entries, online shell requests
  revalidate, and the offline shell cache advances to v3 so a successful binary
  upgrade cannot leave the previous interface active for hours.
- Import jobs now recover expired leases after worker crashes and count each
  bookmark's terminal import outcome once, so retryable failures no longer
  inflate progress totals. Job completion and failure updates are now fenced to
  the active lease so stale workers cannot overwrite a re-leased job.
- Full JSON backups now preserve X bookmark metadata, including tweet identity,
  author fields, tweet URL, and available metrics, and X restore replay dedupes
  by tweet identity as well as URL.
- Installer reconfigure keeps a disabled backup policy when the operator accepts
  defaults, actively disables an existing backup timer when backups are turned
  off, and restore checks local health before restarting backup timers or
  reporting success.
- Managed-Caddy installer output now prints manual firewall commands instead of
  claiming public HTTPS completion when UFW/firewalld still needs operator
  action, and app-only plans print Caddy, Nginx, and Apache snippets.
- Installer DNS mismatches are now warnings with Cloudflare/origin and
  reconfigure guidance instead of hard install blockers.
- Installer plan confirmation now reads from the terminal during `curl | sudo
  bash` installs instead of accepting piped EOF as the default cancellation.
- CI now runs the browser extension content-script test alongside the extension
  URL/origin test.
- Hardened the self-hosting installer with strict domain validation, Caddy vhost
  detection, HTTPS-only release downloads, checksum verification, service user
  bootstrap ownership, managed-Caddy activation, consistent SQLite backups,
  restore downtime safety, upgrade rollback, and reconfigure state preservation.
- Removed the duplicate OpenWiki legacy migration overview and kept the fuller
  migration guide as the canonical migration documentation.
- Reframed the README and generated GitHub Wiki home around Arivu's
  second-brain workflow instead of leading with implementation history.
- Removed stale Mongo-named migration CLI options; migration now requires a
  dependency-free legacy JSON export via `--json-export`.
- Migration apply reports now include source document counts, skipped legacy
  sessions, and JSON-formatted errors on failed apply runs.
- Admin API key settings now take effect at runtime through SQLite overrides,
  with encrypted provider secrets, plain operational settings, source-aware UI
  status, and per-setting override removal.
- Runtime app settings now cover public URL, signup policy, and secure-cookie
  behavior through the same SQLite override path used by provider settings.
- The Admin page now includes a Settings tab for public URL, signup policy,
  secure-cookie state, model-provider, Resend, and X configuration.
- The Admin page now exposes overview, API usage, users, system, activity,
  collections, and audit sections backed by SQLite-native admin endpoints.
- Admin password reset now uses the same Argon2id password storage as user
  password reset and change-password flows.
- The embedded frontend admin reset flow now uses the existing accessible dialog
  system instead of a native browser prompt.
- The browser extension token bootstrap now sends the web session CSRF token
  when requesting extension-audience tokens.
- The embedded frontend visual system is quieter on dense app surfaces, with
  reduced decorative background patterning and no side-accent blockquote border.
- Consolidated public project documentation under `openwiki/` and removed the
  duplicate `documentation/` tree.
- Consolidated v2 provider-secret sealing/opening in `internal/secrets` and
  removed unused internal helpers and inert frontend state.
- Polished the embedded frontend with stronger interaction states, route loading feedback, semantic toasts, accessible search and navigation affordances, safer mobile layout behavior, and refined design tokens.
- Resolved the frontend audit findings with explicit route access metadata, inline form errors, assertive error toasts, and a quieter OKLCH-based visual system.
- Optimized embedded frontend asset delivery with content ETags, cache revalidation headers, zero-copy byte readers, and offscreen grid rendering containment.
- Refined the embedded second-brain workflow UI so Dashboard is capture-first
  with collapsible filters and saved searches, bookmark detail is reader-first
  with collapsed workbench groups, Inbox/Focus/Review use clearer user-facing
  labels, and the mobile shell keeps brutalist navigation compact.
- Added a user-facing OpenWiki guide and a GitHub Wiki publishing runbook so
  public wiki pages can be generated from repository documentation without
  making the GitHub Wiki the canonical source.
- Added a curated GitHub Actions wiki sync that republishes selected Wiki pages
  from `README.md` and `openwiki/` after documentation changes land on `main`.
- Bookmark saves now accept quick notes, selected quotes, and manual tags, and return a `job_id` so the UI can show enrichment progress.
- Extension selected-text saves now persist as quote annotations, with a backend compatibility alias for the older `annotation` payload field.
- Extension popup saves now accept quick notes and comma-separated tags.
- Extension popup saves now persist page titles and offer direct post-save links to the Inbox or saved bookmark instead of closing immediately.
- Extension self-hosted setup now requests browser host permission for the saved API origin and registers the token content script dynamically, avoiding manual manifest edits for custom domains.
- CI now checks embedded frontend and extension JavaScript syntax and runs the extension URL/origin self-test.
- Removed the extension popup's remote Google Fonts import in favor of native system font stacks.
- Bookmark list and search now support normalized tag, domain, source, read-status, and created-date filters, and text search includes linked annotations and notes.
- Cited answer mode now uses the unified retrieval layer and synthesizes deterministic answer text from saved summaries, highlights, snippets, linked context, and notes while preserving citations back to the source items.
- Bookmark import now accepts safe URLs from JSON arrays, object-wrapped exports, browser/Netscape HTML, and newline URL lists while recording source hints for inserted bookmarks.
- Imported bookmarks now create summary placeholders before processing and use safer duplicate counting for import reports.
- Imported bookmark processing now updates the visible import job counters for fetched, AI-processed, and failed items.
- Import jobs now include source reports and bounded item provenance so migration status can show where imported items came from.
- Imported bookmarks now persist their detected source for source filtering.
- JSON export now includes second-brain backup data: bookmark details, summaries, tags and aliases, annotations, linked and standalone notes, saved searches, review events, import jobs, and import provenance.
- Full JSON backups can now be restored through bookmark import, remapping IDs under the authenticated user while preserving summaries, tags and aliases, annotations, linked and standalone notes, saved searches, review events, and import provenance.
- Added an Obsidian ZIP export that writes bookmark and standalone note Markdown files into vault-ready folders without adding production dependencies.
- Direct `/notes/:id` URLs now route to the full note workspace instead of the dashboard fallback.
- The embedded frontend now restores focus and announces route changes after
  SPA navigation, labels dense dashboard filters for assistive technology,
  clarifies destructive/assistant/import copy, and uses slimmer link-target
  reads on bookmark and note detail pages.
- Assistant proposal UI now uses pending/execution language instead of approval
  ledger wording, and Settings tag copy now describes primary tags and aliases
  in user-facing terms.
- Trimmed dead bookmark helper code while preserving the compatibility
  `/api/bookmarks/aged` route and runtime clock override.

### Security

- Hardened scheduled OpenWiki updates by disabling unauthenticated LangSmith
  tracing, selecting OpenRouter explicitly, pinning the generator and
  pull-request action, and preventing generated output from rewriting its own
  privileged workflow or policy documentation while still capturing ordinary
  `openwiki/` and `AGENTS.md` edits.
- Library pagination now HTML-escapes user-controlled filter parameters before
  inserting the next-page URL into the embedded frontend, preventing DOM XSS.
- Web CSRF checks now bind the submitted cookie/header token to the authenticated
  session's stored CSRF hash.
- Runtime X OAuth redirect URI settings are validated for both Admin overrides
  and env/config fallbacks before they can be used in OAuth URLs.
- Safe fetch SSRF filtering now rejects additional IPv4 and IPv6 special-use
  transition, benchmark, documentation, shared, reserved, and non-public ranges.
- Runtime X OAuth redirect URIs now reject relative, malformed, non-HTTP(S), and
  whitespace/control-containing values.
- Server-side URL fetching now rejects shared, documentation, benchmark,
  multicast, reserved, IPv4-mapped, and IPv6 special-use targets in addition to
  private, loopback, link-local, and unspecified addresses.
- Web, CLI, and extension tokens are audience-isolated.
- Login, forgot-password, and reset-password endpoints now use the existing SQLite `rate_limits` table to throttle repeated auth attempts.
- Sensitive admin/account mutations now write `audit_events` rows, and provider setting updates are restricted to known keys.
- CI now verifies module checksums, runs pinned `govulncheck`, and enables Dependabot for Go modules and GitHub Actions.
- CI now uploads a short-lived release evidence bundle with the Linux build, Go build info, module inventory, and SHA-256 checksums.
- Updated the Go baseline to 1.25 and upgraded `golang.org/x/net` to a release that fixes reachable HTML parser vulnerabilities in the sanitizer path.
- Server-side URL fetching pins connections to vetted IPs and blocks private/reserved targets.
- Archived HTML is sanitized by the backend before storage/display.
- GitHub Actions CI now declares least-privilege `contents: read` token permissions.
- Updated vulnerable Go modules to patched `golang.org/x/crypto` and `golang.org/x/net` releases.
- Derived new encrypted provider-secret keys with HKDF before AES-256-GCM sealing.
- Audit metadata is redacted before storage so token-, password-, secret-, and
  API-key-like values are not persisted in audit rows.
- Made web access and refresh cookie setters explicitly HttpOnly while keeping the CSRF double-submit cookie readable.
- Validated imported URLs with the same SSRF-aware safe-fetch policy used for normal saves.
- Full JSON backup restore writes every restored row with the authenticated user ID and remaps cross-references instead of trusting exported ownership.
- Escaped formula-like CSV export cells to reduce spreadsheet injection risk.
- Obsidian ZIP export sanitizes generated filenames and reuses existing Markdown escaping for file content.
- Obsidian ZIP export now emits bookmark/note graph links as vault-ready wikilinks and writes linked notes as note files.
- Covered new second-brain routes with CSRF, audience isolation, and cross-user isolation tests.
- Assistant actions are inert until explicit approval, revalidate item ownership during execution, and record failed stale proposals without running arbitrary tools.
- Authenticated mutation quotas now throttle high-risk write paths with hashed per-user, per-audience keys in SQLite.
- Search index rebuilds are explicit CSRF-protected mutations; read-only search routes do not mutate server state and typed search results remain user-scoped.
- Reminder update and snooze routes are CSRF-protected, quota-limited, and user-scoped; reminder email jobs re-check ownership, due timestamp, pending status, and `last_notified_at` before sending.
- Assistant suggestions are CSRF-protected, quota-limited, user-scoped, and ephemeral; queueing and approval continue to validate allowlisted proposal payloads before any mutation runs.
- Inbox bulk triage is CSRF-protected, quota-limited, user-scoped, and returns per-item failures for stale or cross-user targets.
- Bookmark cards now escape saved titles, domains, and descriptions before inserting them into the embedded frontend.

## [1.0.1] - 2026-07-10

### Changed

- Restored legacy parity for key Go-port surfaces: X OAuth now completes from
  the Settings redirect callback, Analytics returns the combined legacy summary
  envelope with immediate first paint and resilient page rendering, bookmark
  extraction uses readable article text instead of raw DOM text, Gemini
  summaries populate structured summary fields with a local fallback status
  when AI is unavailable, Admin settings expose Gemini model/base URL controls,
  and the embedded UI returns to the sharp signal-orange/electric-blue brutalist
  theme.
- Consolidated repeated empty states, runtime-setting rows, and shared visual
  dimensions; moved service-worker registration into the CSP-approved app
  module, added lifecycle regression coverage, refreshed the offline shell
  cache, and contained mobile navigation within narrow viewports.
- Reworked the embedded frontend palette into accessible semantic OKLCH roles,
  then reduced supporting borders, shadows, typography weight, and motion while
  preserving primary brutalist work surfaces.
- Clarified core navigation, workflow counts, Assistant safeguards,
  destructive actions, provider settings, and admin controls with specific,
  outcome-focused interface copy.
- Bookmark cards now describe missing source metadata neutrally instead of
  implying that every blank description is waiting for enrichment; reader and
  import views remain the source of truth for processing status.
