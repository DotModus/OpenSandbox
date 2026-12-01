// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package imagecommitter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/containerd/containerd/content"
	"github.com/containerd/containerd/images"
	"github.com/containerd/containerd/leases"
	"github.com/containerd/containerd/platforms"
	"github.com/containerd/errdefs"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// UnchangedImagePublisher stages a container's own image, unchanged, under a
// snapshot target so that it can be pushed and reported like a committed one.
type UnchangedImagePublisher interface {
	PublishUnchanged(ctx context.Context, container ResolvedContainer, target string) (LocalImage, error)
}

// KeepContainersUnchanged makes the orchestrator snapshot the named containers
// by their own image instead of by their writable layer.
//
// Such a container is not paused, no preparation command runs in it, and its
// writable snapshot is never read. The publisher stages the image the
// container was started from under the target the caller assigned to it, and
// the orchestrator's pusher pushes it, so the result still reports a pushed
// manifest digest for every requested container. Every other container keeps
// the orchestrator's behavior unchanged.
func KeepContainersUnchanged(o *Orchestrator, names map[string]bool, publisher UnchangedImagePublisher) error {
	if len(names) == 0 {
		return nil
	}
	if publisher == nil {
		return errors.New("an unchanged-image publisher is required to keep containers unchanged")
	}
	if o.Runtime != nil {
		o.Runtime = unchangedRuntime{ContainerRuntime: o.Runtime, names: names}
	}
	if o.Executor != nil {
		o.Executor = unchangedExecutor{inner: o.Executor, names: names}
	}
	if o.Builder != nil {
		o.Builder = unchangedBuilder{inner: o.Builder, publisher: publisher, names: names, orchestrator: o}
	}
	return nil
}

// unchangedRuntime leaves the kept containers running: nothing is read from
// their writable layer, so there is nothing to hold still.
type unchangedRuntime struct {
	ContainerRuntime
	names map[string]bool
}

func (r unchangedRuntime) Pause(ctx context.Context, container ResolvedContainer) (PauseHandle, error) {
	if r.names[container.Name] {
		return PauseHandle{Container: container}, nil
	}
	return r.ContainerRuntime.Pause(ctx, container)
}

// unchangedExecutor runs no preparation command in the kept containers.
type unchangedExecutor struct {
	inner ContainerExecutor
	names map[string]bool
}

func (e unchangedExecutor) Exec(ctx context.Context, container ResolvedContainer, request ExecRequest) (ExecResult, error) {
	if e.names[container.Name] {
		return ExecResult{}, nil
	}
	return e.inner.Exec(ctx, container, request)
}

// unchangedBuilder stages the kept containers' own images and commits the
// rest through the wrapped builder.
type unchangedBuilder struct {
	inner        ImageBuilder
	publisher    UnchangedImagePublisher
	names        map[string]bool
	orchestrator *Orchestrator
}

func (b unchangedBuilder) Commit(ctx context.Context, container ResolvedContainer, target string) (LocalImage, error) {
	if !b.names[container.Name] {
		return b.inner.Commit(ctx, container, target)
	}
	b.orchestrator.logf("Publishing container %s with its own image, unchanged; its writable layer is not captured\n", container.Name)
	return b.publisher.PublishUnchanged(ctx, container, target)
}

// unchangedImageLeaseExpiry bounds how long the source image's blobs stay
// protected from garbage collection for the push that follows. It matches the
// lease the commit path takes and outlasts the commit Job's deadline.
const unchangedImageLeaseExpiry = time.Hour

// PublishUnchanged stages the image the container was started from, for the
// node's platform, under target. Nothing is read from the container's
// writable snapshot: the staged manifest is the source image's own, so the
// pushed digest is that manifest's digest.
//
// Blobs the node no longer holds (for example layers its runtime discarded
// after unpacking) are recovered exactly as the commit path recovers its base
// image. The image's blobs are held by a lease that expires on its own, so
// they survive until the orchestrator has pushed them.
func (b *ContainerdImageBuilder) PublishUnchanged(ctx context.Context, container ResolvedContainer, target string) (LocalImage, error) {
	leaseManager := b.client.LeasesService()
	lease, err := leaseManager.Create(ctx, leases.WithRandomID(), leases.WithExpiration(unchangedImageLeaseExpiry))
	if err != nil {
		return LocalImage{}, fmt.Errorf("create containerd lease: %w", err)
	}
	staged := false
	defer func() {
		if !staged {
			_ = leaseManager.Delete(context.WithoutCancel(ctx), lease)
		}
	}()
	leaseCtx := leases.WithLease(ctx, lease.ID)

	c, err := b.client.LoadContainer(leaseCtx, container.ID)
	if err != nil {
		return LocalImage{}, fmt.Errorf("load container %s: %w", container.ID, err)
	}
	sourceImage, err := c.Image(leaseCtx)
	if err != nil {
		return LocalImage{}, fmt.Errorf("load source image for container %s: %w", container.ID, err)
	}
	if err := b.ensureBaseImageContent(leaseCtx, sourceImage); err != nil {
		return LocalImage{}, fmt.Errorf("recover source image content for container %s: %w", container.ID, err)
	}
	image, blobs, err := unchangedImage(leaseCtx, b.client.ContentStore(), sourceImage.Target(), platforms.Default(), target)
	if err != nil {
		return LocalImage{}, fmt.Errorf("stage source image for container %s: %w", container.ID, err)
	}
	for _, blob := range blobs {
		if err := leaseManager.AddResource(leaseCtx, lease, leases.Resource{ID: blob.Digest.String(), Type: "content"}); err != nil {
			return LocalImage{}, fmt.Errorf("hold blob %s for container %s: %w", blob.Digest, container.ID, err)
		}
	}

	now := time.Now().UTC()
	imageRecord := images.Image{Name: target, Target: image.Target, CreatedAt: now, UpdatedAt: now}
	if _, err := b.client.ImageService().Update(leaseCtx, imageRecord); err != nil {
		if !errdefs.IsNotFound(err) {
			return LocalImage{}, fmt.Errorf("update target image %s: %w", target, err)
		}
		if _, err := b.client.ImageService().Create(leaseCtx, imageRecord); err != nil {
			return LocalImage{}, fmt.Errorf("create target image %s: %w", target, err)
		}
	}
	staged = true
	return image, nil
}

// unchangedImage selects the source image's manifest for platform and
// describes it as the image to push under target. It writes nothing: the
// manifest, its config and its layers are the source image's own, and every
// one of them must already be in the store. It returns those blobs so the
// caller can hold them until they are pushed.
func unchangedImage(
	ctx context.Context,
	store content.Store,
	source ocispec.Descriptor,
	platform platforms.MatchComparer,
	target string,
) (LocalImage, []ocispec.Descriptor, error) {
	manifestDesc, manifest, err := platformManifest(ctx, store, source, platform)
	if err != nil {
		return LocalImage{}, nil, err
	}
	// The commit path selects its base manifest with images.Manifest. Refuse
	// to stage anything else, so both paths always agree on which manifest the
	// container runs.
	selected, err := images.Manifest(ctx, store, source, platform)
	if err != nil {
		return LocalImage{}, nil, fmt.Errorf("read source manifest: %w", err)
	}
	if selected.Config.Digest != manifest.Config.Digest {
		return LocalImage{}, nil, fmt.Errorf(
			"source manifest %s does not match the platform manifest the runtime selects (config %s, want %s)",
			manifestDesc.Digest, manifest.Config.Digest, selected.Config.Digest,
		)
	}
	blobs := make([]ocispec.Descriptor, 0, len(manifest.Layers)+2)
	blobs = append(blobs, manifestDesc, manifest.Config)
	blobs = append(blobs, manifest.Layers...)
	for _, blob := range blobs {
		if _, err := store.Info(ctx, blob.Digest); err != nil {
			return LocalImage{}, nil, fmt.Errorf("source image blob %s is not available: %w", blob.Digest, err)
		}
	}
	return LocalImage{Reference: target, Target: manifestDesc, Config: manifest.Config}, blobs, nil
}

// platformManifest returns the descriptor and content of the manifest that
// images.Manifest selects for platform, so the staged image is the one the
// node runs. A descriptor read from an index is reduced to its media type,
// digest and size: the platform it carried there belongs to the index.
func platformManifest(
	ctx context.Context,
	store content.Provider,
	desc ocispec.Descriptor,
	platform platforms.MatchComparer,
) (ocispec.Descriptor, ocispec.Manifest, error) {
	data, err := content.ReadBlob(ctx, store, desc)
	if err != nil {
		return ocispec.Descriptor{}, ocispec.Manifest{}, fmt.Errorf("read %s: %w", desc.Digest, err)
	}
	switch desc.MediaType {
	case images.MediaTypeDockerSchema2Manifest, ocispec.MediaTypeImageManifest:
		var manifest ocispec.Manifest
		if err := json.Unmarshal(data, &manifest); err != nil {
			return ocispec.Descriptor{}, ocispec.Manifest{}, fmt.Errorf("decode manifest %s: %w", desc.Digest, err)
		}
		return ocispec.Descriptor{MediaType: desc.MediaType, Digest: desc.Digest, Size: desc.Size}, manifest, nil
	case images.MediaTypeDockerSchema2ManifestList, ocispec.MediaTypeImageIndex:
		var index ocispec.Index
		if err := json.Unmarshal(data, &index); err != nil {
			return ocispec.Descriptor{}, ocispec.Manifest{}, fmt.Errorf("decode index %s: %w", desc.Digest, err)
		}
		for _, candidate := range platformCandidates(index.Manifests, platform) {
			if candidate.Platform == nil && !manifestConfigMatches(ctx, store, candidate, platform) {
				continue
			}
			return platformManifest(ctx, store, candidate, platform)
		}
		return ocispec.Descriptor{}, ocispec.Manifest{}, fmt.Errorf("no match for platform in index %s: %w", desc.Digest, errdefs.ErrNotFound)
	default:
		return ocispec.Descriptor{}, ocispec.Manifest{}, fmt.Errorf("unexpected media type %v for %v: %w", desc.MediaType, desc.Digest, errdefs.ErrNotFound)
	}
}

// platformCandidates filters and orders an index's entries the way
// images.Manifest does: matching platforms first, by preference, then entries
// that name no platform.
func platformCandidates(manifests []ocispec.Descriptor, platform platforms.MatchComparer) []ocispec.Descriptor {
	var candidates []ocispec.Descriptor
	for _, manifest := range manifests {
		if manifest.Platform == nil || platform.Match(*manifest.Platform) {
			candidates = append(candidates, manifest)
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].Platform == nil {
			return false
		}
		if candidates[j].Platform == nil {
			return true
		}
		return platform.Less(*candidates[i].Platform, *candidates[j].Platform)
	})
	return candidates
}

// manifestConfigMatches reports whether an index entry that names no platform
// is an image manifest whose config matches platform.
func manifestConfigMatches(ctx context.Context, store content.Provider, desc ocispec.Descriptor, platform platforms.MatchComparer) bool {
	if desc.MediaType != images.MediaTypeDockerSchema2Manifest && desc.MediaType != ocispec.MediaTypeImageManifest {
		return true
	}
	data, err := content.ReadBlob(ctx, store, desc)
	if err != nil {
		return false
	}
	var manifest ocispec.Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return false
	}
	configData, err := content.ReadBlob(ctx, store, manifest.Config)
	if err != nil {
		return false
	}
	var config ocispec.Image
	if err := json.Unmarshal(configData, &config); err != nil {
		return false
	}
	return platform.Match(platforms.Normalize(ocispec.Platform{OS: config.OS, Architecture: config.Architecture}))
}
