# Release checklist

The operator runs these steps for every release. Steps 1–4 finish before the
tag exists; the tag starts the release workflow, and steps 6 and 7 watch and
verify it. Two of the steps are enforced by the workflow: it stops when the
compose default names another version, and when the image label already
exists in GHCR.

## 1. Checks

The commit to be tagged is on `main` with CI green, and the gates from
[development](development.md) pass on it:

```bash
make fmt && make vet && make lint && make test
bash scripts/check-docs.sh
```

Streaming-adjacent work also needs `make test-race`; `webui/src` changes need
`make webui-lint webui-typecheck webui-test`.

## 2. Live check of the release candidate

Build the candidate from the commit to be tagged (`make build` or
`make docker`) and run it against a real database:

1. `curl http://<host>:8080/healthz` answers `ok`.
2. First visit bootstraps the admin; the wizard opens.
3. Wizard: add a provider, run the model test, create a key, reach
   **Connect a CLI**, finish.
4. Create an `anthropic-oauth` account: the risk notice appears, Cancel
   leaves the form closed, acknowledging opens it, the paste field is visible.
5. `/connect` renders all four tabs with the console's origin.
6. Install one CLI with `scripts/install.sh --yes`, send one message, and see
   the request in **Logs** with a `route_trace`.
7. Live provider smoke — one real account per supported type, each with a
   real request and its row in **Logs**:
   - `anthropic` (API key): send one `/v1/messages` turn.
   - `anthropic-oauth`: acknowledge the risk, finish the OAuth flow, send one
     turn.
   - `custom-openai` (a self-hosted OpenAI-compatible endpoint): send one
     `/v1/chat/completions` turn.
   - `firecrawl`: run one emulated `web_search` and one `web_fetch` from a
     plain CLI and check the tool result.
   For each, confirm the request row's provider, status and token usage.
8. `/v1/model_catalog` answers a top-level `models` array; Codex's `/model`
   picker shows a proxy model.

## 3. Release notes and version references

- The release notes carry the new version in their title and describe what
  the release does. The repository keeps no changelog and no release-notes
  file: the notes live only on the GitHub release page of `vX.Y.Z`.
- `SECURITY.md`'s supported line names the new version.
- `docs/api/openapi.json` `info.version` and the `docker run` example in
  [deployment](deployment.md) carry the new version.

## 4. Compose default

`docker/compose.yaml`'s default image names the version that will be tagged:

```
image: ${IMAGE:-ghcr.io/tubeof/proxyllm:${PROXYLLM_TAG:-vX.Y.Z}}
```

Commit the version references from step 3 and this default together as
`docs(release): point the pinned image default at vX.Y.Z`, and merge that
commit to `main`. The tag goes on that commit: the workflow compares the
default with the tag and stops when they differ.

## 5. Set the version tag

```bash
git tag vX.Y.Z
git push origin vX.Y.Z
```

Annotated or not — the workflow triggers on `v*`. A version number is never
reused: if anything about this version is already published, the next number
is the release.

## 6. Watch the workflow

The Release workflow runs the perf-budget gate, both release guards, the SPA
build and GoReleaser. A run that stops at a guard has published nothing:

- The compose guard stops when step 4 was skipped or names another version.
- The image guard stops when the version's label already exists in GHCR.

Fix the cause and re-run the workflow; never move the tag. A publish that
fails partway is repaired by deleting the partial image versions and
re-running.

## 7. Verify the release and the image

- The GitHub release is marked **Pre-release** and carries the archives
  (`proxyllm_<version>_<os>_<arch>.tar.gz`, zip on Windows) and
  `checksums.txt`.
- `docker pull ghcr.io/tubeof/proxyllm:vX.Y.Z` succeeds.
- `docker compose -f docker/compose.yaml config` names
  `ghcr.io/tubeof/proxyllm:vX.Y.Z` as the default image.

## Operator steps

Repository and registry actions outside the workflows.

### Removing old versions

Run after the new version is verified, so the previous release stays
pullable.

1. Delete the GHCR package versions that carry the retired version's labels
   (package page → the version → delete it).
2. Delete the retired GitHub release.
3. Delete the retired tag: `git tag -d vX.Y.Z` and
   `git push origin :refs/tags/vX.Y.Z`.

A deleted version's tag is never reused — [versioning](adr/ADR-029-versioning.md)
moves forward — and with immutable releases enabled the tag stays locked
until its release is deleted.

### Protecting tags and releases

One-time repository settings; re-check them after a repository transfer:

1. **Settings → Rulesets → New tag ruleset** targeting `v*`, with **Restrict
   creations**, **Restrict updates** and **Restrict deletions** active and
   bypass limited to repository admins.
2. **Settings → Releases → Enable release immutability**. It applies to
   future releases only: the assets and tag of a published release cannot
   change afterwards ([GitHub's
   description](https://docs.github.com/en/code-security/how-tos/secure-your-supply-chain/establish-provenance-and-integrity/prevent-release-changes)).
