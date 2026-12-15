# Service-serving-cert layer (reuse the real service-ca-operator)

Retroactive backfill (2026-12-15): reconstructed from git history, design records, and the ledger; not written at implementation time.

## 2026-12-15 — re-pin onto the OKD/SCOS payload (`32c1cca`)

**Status:** Landed  **Commits:** `32c1cca` (with `5b6893a`, the check-pins
OKD-stream machinery, and `56aa656`, the §17 decision record)

### What
One coupled increment, both this layer and machine-config:
`payload.Version` 5.2.0 → `5.0.0-okd-scos.10`; the service-ca operator
moves onto the tracked payload's scos-content component
(`ed872ba1…`/`e830d67b…`, sources byte-identical at the new commit); the
FeatureGate table re-derived as the union the deployed operators query
(11 gates); the origin-CI branch and same-tag checks retire, the
binding entry becoming the deployed digest's authority. Live check-pins:
28 entries, 17 current, binding current, 0 missing/unpullable.

### Why
The origin-CI 5.2 tag was re-published and its digests GC'd roughly
daily (five same-class events in a week; the entries below). §17
branch (d) moves the pins onto released bytes of the same distro.

### How
Full rationale and the stream-decision record:
[released-payload-pins design record](../design/released-payload-pins.md);
change narrative in the
[released-payload-pins worklog](released-payload-pins.md). The
machine-config side of the same increment:
[machine-config-operator](machine-config-operator.md).

### Testing / verification
- Executable scans of the exact deployed binaries recorded (§17);
  fresh-cluster proof on the re-pinned payload.

## 2026-12-10 — emergency repin: upstream GC'd the 2026-12-08 digest (`9f5050e`)

**Status:** Landed  **Commits:** `9f5050e` (tag `v0.4.2`), `d1785cd`
(actions default `v0.4.2`)

### What
The 5.2 tag was re-published again and the pinned platform manifest
`75533f05` garbage-collected. Re-pinned per `docs/maintenance.md`:
commit `b7704309` (release-5.2 head, matches the new image's vcs-ref),
platform manifest `af43e397`, list `f51d584a`.

### Why
Fifth same-class event in a week. Detected as drift by the now-daily
pins-stale check about an hour before the digest died, then confirmed
live by the hygiene-merge gate — main was broken for cold-daemon
full-profile creates.

### How
The five intervening upstream commits are a vendored library-go PKI
rework plus adaptations; all thirteen render-set sources byte-identical,
gate set identical, version unchanged. Executable re-scan: same
toolchain and module set, same four findings, triage carried verbatim.

### Testing / verification
- 43/43 unit, check-pins zero drift, live gates pass (service-ca and
  both machine-config gates through the hygiene round's new
  cleanup/preflight paths).

## 2026-12-08 — emergency repin: upstream GC'd the 2026-12-04 digest (`84ce706`)

**Status:** Landed  **Commits:** `84ce706`

### What
quay.io re-published tag 5.2 and GC'd the pinned platform manifest
`9606cda…`: every cold-daemon full-profile create failed at the
service-ca layer (all CI runners; v0.3.0 broken). Re-pinned per
`docs/maintenance.md`: commit `2d72dc1b` (release-5.2 head, matches the
new image's vcs-ref), platform `75533f05…`, list `ba918862…`.

### Why
Origin CI tags are not commit-mapped and float: the tag moved twice in
two days, recorded in the pin comment as a standing hazard.

### How
The three intervening upstream commits are operand-only; all 13 source
manifests byte-identical (SourceDigests unchanged), feature-gate set and
PayloadVersion unchanged. Executable re-scanned (same four findings);
fixture re-recorded from the registry's exact bytes.

### Testing / verification
- Live proof `TestServiceCALayer` PASS 212.78 s; check-pins current.

### Follow-ups
- This repin unblocked the paused MCO round (route-paused when the pin
  died): [machine-config-operator](machine-config-operator.md).

## 2026-12-06 — the service-serving-cert round (`b705732`, run `00mx8w87dy_438edc7695f4`; tag `v0.3.0`)

**Status:** Landed  **Commits:** `b705732` (merge) + `4008c58` `aff37d8`
`8f29630` `3b3884c` `11eebb3` `6d01978` `6c7c7b5` `b1219fc` `812a681`.
Roadmap item `52f10cb` (2026-12-03).

### What
- Incr 1 (`4008c58`): the pinned origin service-ca-operator proven
  CVO-less in `internal/verify/serviceca`; the annotation contract live
  (annotated Service → named secret chaining to the published CA;
  annotated ConfigMap → bundle injected). Verdict: no fallback signer
  needed. Review round `aff37d8` closed the leaf-as-own-CA hole.
- Incr 2 (`3b3884c`): the `service-ca` layer through the
  platform-objects rendered-manifests pattern; the `servicecas` CRD
  joins the consumed table 19 → 20 (`8f29630`).
- Security round (`6d01978`): both pins repinned onto the TLS-fixed
  image — the deployed 4.22-era image carried go1.25.9, an affected
  release of GO-2026-6090 / CVE-2026-56862 (TLS server CPU exhaustion),
  and the reviewer reached both pods' 8443 listeners and the operator
  metrics Service unauthenticated through upstream any-source TCP/8443
  rules. Pins moved to release-5.2 head `65de774e` (go1.26.10), now
  bound by the image's own vcs-ref labels.
- Incr 3 (`812a681`): the stackrox example flipped to
  `env.openshift: true` (all four sites); end-to-end rerun on a fresh
  full-profile cluster rolled central out and finished with the sensor
  cluster HEALTHY in Central. The ServiceMonitor TLS scrape recorded as
  unsupported, nothing weakened to force a pass.
- Review rounds: Verify requires the completed rollout (`6c7c7b5`) and
  an available replica (`b1219fc`); stale test expectations fixed
  (`11eebb3`).

### Why
The StackRox charts' OpenShift mode mounts `*-ocp-tls`/`monitoring-tls`
secrets only the platform's service-ca creates from
`service.beta.openshift.io/serving-cert-secret-name` annotations —
proven live 2026-12-03, the missing signer was the sole mode-specific
blocker. Stance settled with the user 2026-12-03: reuse the real
operand, never a reimplementation. Rationale:
[design record §14](../design/service-serving-cert.md).

### How
Committed upstream sources (per-file SHA-256 pinned) rendered through
the platform-objects pattern; CVO-less preconditions (FeatureGate and
ClusterVersion/ClusterOperator status, namespaces, SCC UID injection)
discovered from source and confirmed live. The executable scan became a
standing repin step in `docs/maintenance.md`.

### Decisions & trade-offs
- Image↔manifests bound through the image's vcs-ref labels — origin CI
  tags are not commit-mapped, so era-only pairing was rejected (§14).
- Platform-manifest digest pinned inside the tag's list: the image is
  amd64-only, and containerd refuses a manifest-list digest without the
  node's platform (observed live on the arm64 kind node).
- Render set excludes `image-references`, the IBM-cloud Deployment
  variant, the 5.2 operator's own `02_crd.yaml` (openshift-api-crds
  owns it; copies verified byte-identical), and the `0000_90_*`
  monitoring manifests (§14).

### Testing / verification
- Round gates all green (implement → verify → review → security →
  triage; 57 files +5714/−150); incr 1 proven live on arm64 under qemu
  emulation (`TestServiceCACVOLessProof` 141.9 s).
- Merged-tree CI run 47647882605 dispatched; tagged `v0.3.0` on
  `b705732`.

### Follow-ups
- The same-tag GC hazard produced the emergency repins above and,
  later, the §17 released-payload-pins decision — see the
  [released-payload-pins worklog](released-payload-pins.md).
