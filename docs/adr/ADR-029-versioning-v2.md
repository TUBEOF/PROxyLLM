# ADR-029: Versioning and release policy

- **Status**: Accepted
- **Date**: 2026-11-26

## Context

The version is used in more than the git tag: the container image pin, the
OpenAPI `info.version`, `SECURITY.md`'s supported line and the release notes.
A breaking change removes provider types or client surfaces, so an upgrading
user needs a page that names every removal and the replacement for each.

## Criteria

- P0: a version is never reused, and a breaking change is never a patch.
- P0: a user upgrading across a breaking change has a page that names every
  removal and the replacement.
- P1: the repository, the image and the docs agree on the version at all
  times.

## Options considered

| Option | Strengths | Weaknesses |
|---|---|---|
| Minor bump for a breaking change | No major bump | Lies about compatibility: types and surfaces disappear |
| SemVer major with a migration page (this ADR) | Honest SemVer; a clear upgrade path | The maintainer must publish, tag and pin |
| An LTS branch for the old surface | Keeps old deployments | A second maintained branch no consumer needs |

## Decision

**SemVer, with a migration page for every breaking change.**

- Major for a breaking wire, configuration, provider-type or client-surface
  change; minor for features; patch for fixes. A later breaking change is the
  next major, never a reused number.
- A breaking release carries `docs/release-migration.md` naming every removal
  and its replacement.
- The maintainer owns `git tag`, `git push --tags`, the GitHub release and the
  image publish. The implementation prepares drafts, never publishes.
- The pinned image in `docker/compose.yaml`, the `docker run` example in
  `docs/deployment.md`, the OpenAPI `info.version` and `SECURITY.md`'s
  supported line move together with the release.

## Consequences

- One migration page, one release-notes draft, one pin update and one
  `SECURITY.md` edit land together.
- Consumers of the admin API are protected by the OpenAPI contract gate
  (ADR-027), so an accidental removal is caught before the tag.
- Release notes cite the matrix badge and CI artifacts instead of a
  hand-maintained live-CLI result table.
