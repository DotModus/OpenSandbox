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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/containerd/containerd/content"
	"github.com/containerd/containerd/content/local"
	"github.com/containerd/containerd/images"
	"github.com/containerd/containerd/platforms"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestCommitMediaTypesUsesOCIDiffForDockerManifest(t *testing.T) {
	mediaTypes := commitMediaTypes(images.MediaTypeDockerSchema2Manifest)
	if mediaTypes.Manifest != images.MediaTypeDockerSchema2Manifest {
		t.Fatalf("manifest media type = %q", mediaTypes.Manifest)
	}
	if mediaTypes.Config != images.MediaTypeDockerSchema2Config {
		t.Fatalf("config media type = %q", mediaTypes.Config)
	}
	if mediaTypes.Layer != images.MediaTypeDockerSchema2LayerGzip {
		t.Fatalf("manifest layer media type = %q", mediaTypes.Layer)
	}
	if mediaTypes.Diff != ocispec.MediaTypeImageLayerGzip {
		t.Fatalf("diff service media type = %q, want OCI gzip", mediaTypes.Diff)
	}
}

func TestCommitMediaTypesUsesOCIForOCIManifest(t *testing.T) {
	mediaTypes := commitMediaTypes(ocispec.MediaTypeImageManifest)
	if mediaTypes.Manifest != ocispec.MediaTypeImageManifest ||
		mediaTypes.Config != ocispec.MediaTypeImageConfig ||
		mediaTypes.Layer != ocispec.MediaTypeImageLayerGzip ||
		mediaTypes.Diff != ocispec.MediaTypeImageLayerGzip {
		t.Fatalf("unexpected OCI media types: %#v", mediaTypes)
	}
}

func TestEnsurePlatformContentFetchesMissingSelectedPlatformBlob(t *testing.T) {
	store, target, missingLayer := incompleteMultiPlatformImage(t)
	fetches := 0
	err := ensurePlatformContent(
		context.Background(),
		store,
		target,
		platforms.Only(ocispec.Platform{OS: "linux", Architecture: "amd64"}),
		func(ctx context.Context) error {
			fetches++
			return writeTestBlob(ctx, store, missingLayer, []byte("selected-platform-layer"))
		},
	)
	if err != nil {
		t.Fatalf("ensurePlatformContent failed: %v", err)
	}
	if fetches != 1 {
		t.Fatalf("fetches = %d, want 1", fetches)
	}
}

func TestEnsurePlatformContentSkipsFetchWhenSelectedPlatformIsComplete(t *testing.T) {
	store, target, missingLayer := incompleteMultiPlatformImage(t)
	if err := writeTestBlob(context.Background(), store, missingLayer, []byte("selected-platform-layer")); err != nil {
		t.Fatal(err)
	}
	fetches := 0
	err := ensurePlatformContent(
		context.Background(),
		store,
		target,
		platforms.Only(ocispec.Platform{OS: "linux", Architecture: "amd64"}),
		func(context.Context) error {
			fetches++
			return nil
		},
	)
	if err != nil {
		t.Fatalf("ensurePlatformContent failed: %v", err)
	}
	if fetches != 0 {
		t.Fatalf("fetches = %d, want 0", fetches)
	}
}

func TestEnsurePlatformContentReportsFetchFailure(t *testing.T) {
	store, target, _ := incompleteMultiPlatformImage(t)
	err := ensurePlatformContent(
		context.Background(),
		store,
		target,
		platforms.Only(ocispec.Platform{OS: "linux", Architecture: "amd64"}),
		func(context.Context) error { return errors.New("registry unavailable") },
	)
	if err == nil || !strings.Contains(err.Error(), "registry unavailable") {
		t.Fatalf("error = %v, want registry failure", err)
	}
}

func TestEnsurePlatformContentRejectsIncompleteFetch(t *testing.T) {
	store, target, _ := incompleteMultiPlatformImage(t)
	err := ensurePlatformContent(
		context.Background(),
		store,
		target,
		platforms.Only(ocispec.Platform{OS: "linux", Architecture: "amd64"}),
		func(context.Context) error { return nil },
	)
	if err == nil || !strings.Contains(err.Error(), "still has 1 missing blob") {
		t.Fatalf("error = %v, want incomplete fetch failure", err)
	}
}

func incompleteMultiPlatformImage(t *testing.T) (content.Store, ocispec.Descriptor, ocispec.Descriptor) {
	t.Helper()
	ctx := context.Background()
	store, err := local.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	configData := []byte(`{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`)
	config := descriptorFor(ocispec.MediaTypeImageConfig, configData)
	if err := writeTestBlob(ctx, store, config, configData); err != nil {
		t.Fatal(err)
	}
	layerData := []byte("selected-platform-layer")
	layer := descriptorFor(ocispec.MediaTypeImageLayerGzip, layerData)
	manifestData, err := json.Marshal(ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    config,
		Layers:    []ocispec.Descriptor{layer},
	})
	if err != nil {
		t.Fatal(err)
	}
	manifest := descriptorFor(ocispec.MediaTypeImageManifest, manifestData)
	manifest.Platform = &ocispec.Platform{OS: "linux", Architecture: "amd64"}
	if err := writeTestBlob(ctx, store, manifest, manifestData); err != nil {
		t.Fatal(err)
	}
	foreignManifest := descriptorFor(ocispec.MediaTypeImageManifest, []byte("absent-arm64-manifest"))
	foreignManifest.Platform = &ocispec.Platform{OS: "linux", Architecture: "arm64"}
	indexData, err := json.Marshal(ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageIndex,
		Manifests: []ocispec.Descriptor{manifest, foreignManifest},
	})
	if err != nil {
		t.Fatal(err)
	}
	index := descriptorFor(ocispec.MediaTypeImageIndex, indexData)
	if err := writeTestBlob(ctx, store, index, indexData); err != nil {
		t.Fatal(err)
	}
	return store, index, layer
}

func descriptorFor(mediaType string, data []byte) ocispec.Descriptor {
	return ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(data), Size: int64(len(data))}
}

func writeTestBlob(ctx context.Context, store content.Store, descriptor ocispec.Descriptor, data []byte) error {
	return content.WriteBlob(ctx, store, "test-"+descriptor.Digest.String(), bytes.NewReader(data), descriptor)
}

func TestUnchangedImageIsTheSourcePlatformManifest(t *testing.T) {
	ctx := context.Background()
	store, index, layer := incompleteMultiPlatformImage(t)
	if err := writeTestBlob(ctx, store, layer, []byte("selected-platform-layer")); err != nil {
		t.Fatal(err)
	}
	sourceManifest, sourceConfig := indexEntryFor(t, store, index, "amd64")
	before := storedBlobs(t, store)

	image, blobs, err := unchangedImage(
		ctx,
		store,
		index,
		platforms.Only(ocispec.Platform{OS: "linux", Architecture: "amd64"}),
		"registry.example.com/egress:snap",
	)
	if err != nil {
		t.Fatalf("unchangedImage failed: %v", err)
	}

	// The staged image is the source's own manifest for the node's platform,
	// so the digest the push reports is the source manifest's digest.
	if image.Reference != "registry.example.com/egress:snap" {
		t.Fatalf("reference = %q", image.Reference)
	}
	if image.Target.Digest != sourceManifest.Digest || image.Target.MediaType != sourceManifest.MediaType || image.Target.Size != sourceManifest.Size {
		t.Fatalf("target = %#v, want source manifest %#v", image.Target, sourceManifest)
	}
	if image.Target.Platform != nil {
		t.Fatalf("target must not carry the index entry's platform: %#v", image.Target.Platform)
	}
	if image.Config.Digest != sourceConfig {
		t.Fatalf("config = %s, want source config %s", image.Config.Digest, sourceConfig)
	}
	// Nothing is written: no diff of a writable layer, no new config or
	// manifest. Only the source image's own blobs are held for the push.
	if after := storedBlobs(t, store); !reflect.DeepEqual(after, before) {
		t.Fatalf("store changed from %v to %v", before, after)
	}
	wantBlobs := []digest.Digest{sourceManifest.Digest, sourceConfig, layer.Digest}
	var gotBlobs []digest.Digest
	for _, blob := range blobs {
		gotBlobs = append(gotBlobs, blob.Digest)
	}
	if !reflect.DeepEqual(gotBlobs, wantBlobs) {
		t.Fatalf("held blobs = %v, want %v", gotBlobs, wantBlobs)
	}
}

func TestUnchangedImageAcceptsASingleManifestSource(t *testing.T) {
	ctx := context.Background()
	store, index, layer := incompleteMultiPlatformImage(t)
	if err := writeTestBlob(ctx, store, layer, []byte("selected-platform-layer")); err != nil {
		t.Fatal(err)
	}
	sourceManifest, _ := indexEntryFor(t, store, index, "amd64")
	sourceManifest.Platform = nil

	image, _, err := unchangedImage(ctx, store, sourceManifest, platforms.Only(ocispec.Platform{OS: "linux", Architecture: "amd64"}), "registry.example.com/egress:snap")
	if err != nil {
		t.Fatalf("unchangedImage failed: %v", err)
	}
	if image.Target.Digest != sourceManifest.Digest {
		t.Fatalf("target = %s, want %s", image.Target.Digest, sourceManifest.Digest)
	}
}

func TestUnchangedImageRefusesIncompleteSourceContent(t *testing.T) {
	// A layer the node discarded and nobody recovered must fail the snapshot
	// here, not leave a manifest the registry rejects or a result that names
	// an image that was never pushed.
	store, index, layer := incompleteMultiPlatformImage(t)

	_, _, err := unchangedImage(
		context.Background(),
		store,
		index,
		platforms.Only(ocispec.Platform{OS: "linux", Architecture: "amd64"}),
		"registry.example.com/egress:snap",
	)
	if err == nil || !strings.Contains(err.Error(), layer.Digest.String()) {
		t.Fatalf("error = %v, want the missing layer %s named", err, layer.Digest)
	}
}

func TestUnchangedImageRefusesAPlatformTheSourceDoesNotCarry(t *testing.T) {
	store, index, layer := incompleteMultiPlatformImage(t)
	if err := writeTestBlob(context.Background(), store, layer, []byte("selected-platform-layer")); err != nil {
		t.Fatal(err)
	}

	_, _, err := unchangedImage(
		context.Background(),
		store,
		index,
		platforms.Only(ocispec.Platform{OS: "linux", Architecture: "s390x"}),
		"registry.example.com/egress:snap",
	)
	if err == nil {
		t.Fatal("an image without the node's platform must not be staged")
	}
}

// indexEntryFor returns the index entry for architecture and its config digest.
func indexEntryFor(t *testing.T, store content.Store, index ocispec.Descriptor, architecture string) (ocispec.Descriptor, digest.Digest) {
	t.Helper()
	ctx := context.Background()
	data, err := content.ReadBlob(ctx, store, index)
	if err != nil {
		t.Fatal(err)
	}
	var parsed ocispec.Index
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatal(err)
	}
	for _, entry := range parsed.Manifests {
		if entry.Platform == nil || entry.Platform.Architecture != architecture {
			continue
		}
		manifestData, err := content.ReadBlob(ctx, store, entry)
		if err != nil {
			t.Fatal(err)
		}
		var manifest ocispec.Manifest
		if err := json.Unmarshal(manifestData, &manifest); err != nil {
			t.Fatal(err)
		}
		return entry, manifest.Config.Digest
	}
	t.Fatalf("index has no %s entry", architecture)
	return ocispec.Descriptor{}, ""
}

// storedBlobs lists every blob digest in the store, in walk order.
func storedBlobs(t *testing.T, store content.Store) []digest.Digest {
	t.Helper()
	var digests []digest.Digest
	if err := store.Walk(context.Background(), func(info content.Info) error {
		digests = append(digests, info.Digest)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return digests
}
