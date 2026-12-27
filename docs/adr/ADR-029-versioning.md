# ADR-029: Versioning and release policy

- **Status**: Accepted
- **Date**: 2026-11-26

## Context

The version is used in more than the git tag: the container image tag, the
OpenAPI `info.version`, `SECURITY.md`'s supported line and the release notes.
The project is in early development, and an installation starts from an empty
database — there is no upgrade path from an earlier version to carry.

## Criteria

- P0: a version number is never reused.
- P0: a published release and its image are immutable.
- P1: the repository, the image and the docs agree on the version at all
  times.

## Options considered

| Option | Strengths | Weaknesses |
|---|---|---|
| Minor bump for a breaking change | No major bump | Lies about compatibility: wire shapes, types and surfaces can disappear |
| SemVer (this ADR) | Honest compatibility statement; one number everywhere | The maintainer must tag, publish and pin |
| An LTS branch for an old surface | Keeps old deployments | A second maintained branch no consumer needs |

## Decision

**SemVer, with the version owned by the maintainer's tag.**

- Numbering continues at `v3.0.0` and rises without suffixes; the beta state
  is carried only by GitHub's prerelease marking. Releases before the beta
  line (`v1.x`, `v2.x`) stay as archived history and receive no further
  updates.
- Major for a breaking wire, configuration, provider-type or client-surface
  change; minor for features; patch for fixes. A breaking change takes the
  next major number, and a number is never reused.
- Release notes describe what the version does. No migration page exists:
  installations start from an empty database.
- The maintainer owns `git tag`, `git push --tags`, the GitHub release and the
  image publish, and tags only after the checks and the live check passed. The
  implementation prepares the release notes and the checklist, never
  publishes.
- The release workflow starts on the tag, creates the release as a
  prerelease, and tags the image with the version. A container image tag that
  already exists is never overwritten: the workflow fails instead.
- Tag protection (`v*`) and immutable releases are repository settings: only
  authorized maintainers create, change or delete a tag.
- The image tag in `docker/compose.yaml`, the `docker run` example in
  `docs/deployment.md`, the OpenAPI `info.version` and `SECURITY.md`'s
  supported line move together with the release.

## Consequences

- The release notes live on the GitHub release page only — the repository
  keeps no changelog — and one tag, one image publish and one `SECURITY.md`
  edit land together.
- Consumers of the admin API are protected by the OpenAPI contract gate
  (ADR-027), so an accidental removal is caught before the tag.
- Release notes cite the matrix badge and CI artifacts instead of a
  hand-maintained live-CLI result table.
