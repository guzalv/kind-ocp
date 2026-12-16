# Security policy

kind-ocp layers run third-party operator images with cluster-admin
permissions inside your container runtime, and a state tree holds
cluster-admin kubeconfigs for every cluster it provisions. Reports
matter.

## Reporting a vulnerability

Use GitHub's private vulnerability reporting on this repository:
Security tab, "Report a vulnerability". Reports reach the
maintainers only. There is no SLA yet; expect a reply within a few
days. Redact credentials from the report — a report needs no
secrets to be actionable.

Do not open a public issue for a security report.

## Scope

- In scope: kind-ocp's own code, the install pipe, and its GitHub
  Actions and Action. This includes credential exposure kind-ocp
  itself causes: state-tree permission handling, kubeconfig
  generation and storage.
- Out of scope, report upstream: the pinned operator images
  kind-ocp deploys. A dead digest is a kind-ocp availability bug
  (report it here); a vulnerable operator payload is the image's
  upstream issue.
- Out of scope: clusters and daemons you point kind-ocp at. Your
  machine's security boundary is yours.

## Handling

Reports are triaged by the maintainers. Fix forward on main with a
regression test; releases carry the fix in the next tag — tags
never move (`docs/maintenance.md`). Disclosure is coordinated with
the reporter before a public fix lands. Before a tagged release
exists with the fix, affected users get an advisory here with a
pin or workaround.
