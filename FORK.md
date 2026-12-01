# Patch branch

Base: upstream tag `release-1.3.0` (commit `8408f65f`), the 1.3.0 umbrella release.

This branch replaces the patch branch on `release-1.1.1`. It is re-cut on the tag because the controller at the tag writes the commit Job this committer runs in, and upstream ships the two together. The previous branch is kept unchanged so that images built from it stay reproducible.

## Why the skip patch changed shape at 1.3.0

On 1.1.1 the patch dropped the skipped containers from the commit, so the termination message named only `sandbox`. That no longer works:

- Upstream `162e44cf` ("fail rootfs snapshots whose commit result lacks digests") makes the controller mark a `rootfs-v1` snapshot `Failed` with reason `CommitResultIncomplete` when any entry of `status.containers` has no digest after the commit Job succeeds (`internal/controller/sandboxsnapshot_lifecycle.go`, `updateSnapshotStatusFromSucceededCommitJob`).
- `status.containers` holds every regular container of the BatchSandbox template, sidecars included (`resolveSnapshotImages` in `internal/controller/sandboxsnapshot_image_uri_template.go`), and each one is passed to the committer as `<name>:<target>`.
- The lifecycle server restores only a snapshot in phase `Succeed`.

So a committer that leaves a requested container out of its result fails every snapshot. Upstream offers no way to leave a container out of a snapshot: no annotation, template field or controller flag narrows the list, and the commit Job carries no skip setting. Pause and resume restore every container by `image@digest`, which is why upstream requires them all.

## Patches carried here

1. **Do not capture the writable layer of a stateless sidecar; publish its own image instead.** The containers on the skip list (`egress`, and the `execd-installer` init container, which the controller does not pass at this tag) are still resolved, but they are never paused, no preparation command runs in them, and their writable snapshot is never read. The committer publishes the image the container was started from, for the node's platform and unchanged, under the target the controller assigned, pushes it like a committed image and reports that pushed manifest digest. Every requested container therefore has a digest, the snapshot succeeds, and a container restored from it starts from the image it was originally started from, with nothing taken from the live sidecar.

   The image is read from the node's containerd content store. Blobs the node no longer holds (a runtime that discards layers after unpacking) are recovered through the same path, credentials and transport the commit path already uses for its base image. The staged image's blobs are held by a containerd lease that expires on its own, so they survive until the push. Nothing new is written to the content store.

   `SNAPSHOT_SKIP_CONTAINERS` overrides the list; an empty value captures every container. The list may never contain `sandbox`, and a request in which every container is on the list is refused: either would report a snapshot that captured none of the sandbox's state. The `unpause` path is left exactly as requested and does not read the skip list: the cleanup job is built without the commit job's environment, so its list can differ from the commit's, and unpause is already a no-op for a running container.

   The wrapping lives in `pkg/imagecommitter/unchanged.go` and the list in `pkg/imagecommitter/cli/skip.go`, so upstream changes to the orchestrator and `cli.go` touch at most the few lines that wire them in.

2. **`GOPROXY` is an `ARG`** in `Dockerfile.image-committer`. The hard-coded value is unreachable outside China (the TLS handshake fails), so the image cannot be built elsewhere. The upstream value stays the default, so the upstream build is unchanged. It is still hard-coded at this tag.

Drop patch 1 when upstream can leave a container's writable layer out of a snapshot. Drop patch 2 when the proxy is configurable upstream.

## Contract with the controller at this tag

Between `release-1.1.1` and this tag the committer's sources changed only in comments, but the Go toolchain (the builder image is now `golang:1.26.11`) and several modules it links moved, so the binary differs and must be rebuilt on this tag. The commit Job keeps its arguments, environment (`CONTAINERD_SOCKET`, `SOURCE_POD_UID`, `SNAPSHOT_REGISTRY_INSECURE`, the QEMU-only variables), volumes (the containerd socket, `/run/containerd/fifo`, the `registry-creds` mount) and security context. The termination message is still `{"containers":[{"name","image","digest"}]}`, with `digest` the pushed manifest digest. What changed is that the controller now requires a digest for every container, and reads the commit Pod from the API server when its cache lags.

The patch adds no argument, environment variable, mount or image reference to the commit Job. A sidecar's published image is pushed with the same registry credentials as a committed one, to the target the controller chose.

The QEMU checkpoint path (`snapshot --request-base64`) does not apply the skip list, as before.

## Rules for this branch

- Do not merge or fast-forward upstream `main` into it. Re-cut it onto a newer pinned commit or tag instead, and say which.
- Do not add unrelated work; one branch, one concern.
- Never open a pull request or issue against `opensandbox-group`. `gh pr create` from a fork defaults to the parent.
- **Never reference anything downstream of this repository.** No product names, private repository names, internal tracker or document paths, registries, environments, deployments, or customer names: in code, comments, documentation, file names, branch names, commit messages, or pull request text. This is a public repository. The patches are public and that is fine; where they are consumed is not.
