# 9. Pins-staleness CI job — design record (§9)

Moved verbatim from docs/PLAN.md §9 in the 2026-12-15 docs split; the § number is preserved for cross-references.

The §7 roadmap item as built. The tool is `tools/check-pins`
(`make check-pins`): one advisory weekly report that classifies every
pinned external input current, drifted, or excluded-with-reason —
unknown on upstream trouble, never drift — and exits 0 on any
complete report, non-zero only on structural failure. The workflow
stages at `tools/check-pins/workflow.yaml` because `.github/` is
protected for the automated sessions that develop this repository;
the authorized-session move (a pure `git mv` to
`.github/workflows/pins-stale.yaml`, then one dispatched
verification run) is recorded in `tools/check-pins/MOVE.md`, removed
once it lands. Until the move the workflow runs nothing — zero
production risk while staged.

The workflow's contract, held by a no-network test
(workflow_test.go) against the repository's real ci.yaml, read at
test time the way actionpins_test.go reads the real consumer
actions: one job on ubuntu-latest; weekly schedule (`23 4 * * 3`,
Wednesdays 04:23 UTC — a literal minute that never shares ci.yaml's
nightly 04:17 slot) plus workflow_dispatch with no inputs and no
push or pull_request trigger; `permissions: contents: read` at the
workflow level and no job-level grant; checkout and setup-go at
ci.yaml's exact SHA pins, byte-equal including the version comments,
with persist-credentials false and go-version-file go.mod — no other
action, and deliberately no golangci-lint-action (this job is not a
lint gate); one run step, `make check-pins`; a 20-minute timeout,
above the tool's own 15-minute run budget so a worst-case run
completes with unknown results instead of being killed mid-report;
no secret referenced anywhere; and nothing that names the file's own
location, so the authorized move is a pure `git mv` with no content
edit — the test resolves the workflow at either known path and fails
when both or neither exists, so the move session edits no test. A
mutation table in the same test breaks every asserted invariant of
a small fixed fixture — the real document's shape, checked against
fixture ci.yaml facts — and requires the check to refuse each break
naming the invariant it broke: a changed SHA or version comment, a
dropped, sub-floor, or non-integer timeout (the field decodes as a
raw scalar whose type is asserted, because yaml.v3 coerces `20.5`
into an int field as 20, no error), a wildcarded, colliding, or
zero-padded minute (disjointness compares parsed minute numbers, so
`017` cannot sneak past `17`), an added trigger, input, permission
grant, action, secret, or staged path. The breaks anchor to the
fixture's constant text, never to the live files' current spellings,
so valid maintenance edits of the real workflow — a timeout
increase, a coordinated action-pin bump alongside ci.yaml — leave
the table green; the contract test above stays the one comparison
against the real files.

Per-source choices, as built (one report entry each):

- **openshift/api** — the Cincinnati update graph's stable-<minor>
  channel (trackedStableChannel, currently stable-5.0) names the
  newest stable payload; the payload's image-references resolve its
  openshift/api component commit for exact provenance — never
  `release-X.Y` branch heads, which are not stable releases, and
  never candidate or fast channels. On a commit difference the 33
  consumed CRD manifests' content is compared, and only a manifest
  whose bytes differ is drift — bare commit movement is noise.
- **kind node image and library** — the compatible
  kubernetes-sigs/kind release's own notes, never Docker Hub's
  newest tag; the kind library (go.mod) is tracked in the same entry
  because the two pins bump together. Two drift kinds: the pinned
  node-image tag resolving to a different digest, and a newer kind
  release.
- **OLM release and its configmap registry image** — the pinned
  release's two manifest assets re-fetched and hashed against the
  reviewed digest table (release assets are mutable; a body that
  does not decode as the release's manifests is an unknown, never a
  digest change), plus the newest OLM release from the GitHub
  listing. The configmap registry image is tracked with its release:
  the version signal is the release's go.mod at the tag — never
  quay.io tag listings, which answer "what is the newest tag", not
  the question being asked — and the digest signal is the same-tag
  rule on the pinned tag's manifest. A version mismatch between the
  release's go.mod and the pinned image's tag is its own drift kind,
  distinct from a newer release.
- **StackRox charts (example)** — charts.stackrox.io/index.yaml, the
  same document the bump procedure names: the index's digest for the
  pinned version against the recorded SHA-256 (same-version digest
  change) and the newest chart version; the tarballs are never
  fetched. Both charts must stay on one appVersion.
- **CO-proof Quay image pins** — same-tag digest change only,
  through the quay.io registry API (the anonymous token handshake
  where redhat-user-workloads requires it; the tool holds no
  credentials): the four pins ride `:master` development feeds,
  which have no "newer release" concept — movement is the digest
  change. One unreadable pin makes the whole entry unknown: an
  incomplete comparison never classifies.
- **CO-proof crane** — the newest stable go-containerregistry
  release from the GitHub releases listing, the same bounded paged
  walk as kind, with the listing base derived from the pinned
  module's own repository so a pin moved elsewhere refuses
  structurally instead of silently comparing against the wrong
  upstream. The pin is a module version with no same-tag concept:
  the signal is newer release only.

Decisions beyond the sources:

- The opm server image is EXCLUDED, not checked. Live probe
  2026-11-28: the ghcr.io complianceascode/compliance-operator-catalog
  repository's tags/list answers `latest` plus per-commit
  `sha-<40-hex>` tags only. No stable upstream tag exists, so no
  same-tag comparison is possible (a CI development feed, the bundle
  image's family), and a comparison against `latest` or a `sha-*`
  tag would move on every upstream push — noise, not signal. The
  recorded reason is enforced in inventory.go ("CO proof catalog
  server image"), and the digest is re-derived when the CO-proof
  pins bump (make pin-compliance-catalog).
- The release-metadata transport is the GitHub releases API (JSON),
  not the Atom feed, for every release-listing source (kind, OLM,
  crane): the API exposes the release body as data, and the bounded
  client already implements GitHub's rate-limit conventions (403/429
  with Retry-After or the X-RateLimit pair). Unauthenticated use —
  dozens of requests weekly — stays well under the rate limits.
- The future issue-write policy, verbatim from the roadmap: "issue
  writes only once the signal proves useful, one fixed serialized
  issue, edited only on material change, never closed on partial
  results". Not built: the job is check-only, and the report's log
  output is already inert against both runner workflow-command
  parsers (the renderer escapes every control character and doubles
  every `#`).
