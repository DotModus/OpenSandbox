// Copyright 2025 The OpenSandbox Authors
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
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

type fakeRuntime struct {
	states       map[string]TaskState
	resolveError map[string]error
	operations   *[]string
}

func (f *fakeRuntime) Resolve(_ context.Context, selector ContainerSelector) (ResolvedContainer, error) {
	if err := f.resolveError[selector.ContainerName]; err != nil {
		return ResolvedContainer{}, err
	}
	state, ok := f.states[selector.ContainerName]
	if !ok {
		return ResolvedContainer{}, errors.New("not found")
	}
	*f.operations = append(*f.operations, "resolve:"+selector.ContainerName)
	return ResolvedContainer{ID: selector.ContainerName + "-id", Name: selector.ContainerName, State: state}, nil
}

func (f *fakeRuntime) Status(_ context.Context, container ResolvedContainer) (TaskState, error) {
	return f.states[container.Name], nil
}

func (f *fakeRuntime) Pause(_ context.Context, container ResolvedContainer) (PauseHandle, error) {
	*f.operations = append(*f.operations, "pause:"+container.Name)
	if f.states[container.Name] == TaskStateRunning {
		f.states[container.Name] = TaskStatePaused
		return PauseHandle{Container: container, PausedByUs: true}, nil
	}
	return PauseHandle{Container: container}, nil
}

func (f *fakeRuntime) Resume(_ context.Context, container ResolvedContainer) error {
	*f.operations = append(*f.operations, "resume:"+container.Name)
	f.states[container.Name] = TaskStateRunning
	return nil
}

type fakeBuilder struct {
	operations *[]string
	fail       string
	panicFor   string
}

func (f fakeBuilder) Commit(_ context.Context, container ResolvedContainer, target string) (LocalImage, error) {
	*f.operations = append(*f.operations, "commit:"+container.Name)
	if container.Name == f.panicFor {
		panic("commit panic")
	}
	if container.Name == f.fail {
		return LocalImage{}, errors.New("commit failed")
	}
	return LocalImage{
		Reference: target,
		Target:    ocispec.Descriptor{Digest: digest.FromString("manifest:" + target)},
		Config:    ocispec.Descriptor{Digest: digest.FromString("config:" + target)},
	}, nil
}

type fakePusher struct {
	operations *[]string
	runtime    *fakeRuntime
}

func (f fakePusher) Push(_ context.Context, image LocalImage) (ocispec.Descriptor, error) {
	for name, state := range f.runtime.states {
		if state == TaskStatePaused {
			return ocispec.Descriptor{}, fmt.Errorf("container %s was still paused during push", name)
		}
	}
	*f.operations = append(*f.operations, "push:"+image.Reference)
	return image.Target, nil
}

func TestCommitResolvesBeforePauseAndResumesBeforePush(t *testing.T) {
	var operations []string
	runtime := &fakeRuntime{
		states:       map[string]TaskState{"main": TaskStateRunning, "stopped": TaskStateStopped},
		resolveError: map[string]error{},
		operations:   &operations,
	}
	orchestrator := &Orchestrator{
		Runtime: runtime,
		Builder: fakeBuilder{operations: &operations},
		Pusher:  fakePusher{operations: &operations, runtime: runtime},
	}
	result, err := orchestrator.Commit(context.Background(), CommitRequest{
		PodName: "pod", Namespace: "default",
		Containers: []ContainerSpec{
			{Name: "main", Target: "registry.example.com/main:snap"},
			{Name: "stopped", Target: "registry.example.com/stopped:snap"},
		},
	})
	if err != nil {
		t.Fatalf("Commit failed: %v", err)
	}
	wantOperations := []string{
		"resolve:main", "resolve:stopped",
		"pause:main",
		"commit:main", "commit:stopped",
		"resume:main",
		"push:registry.example.com/main:snap", "push:registry.example.com/stopped:snap",
	}
	if !reflect.DeepEqual(operations, wantOperations) {
		t.Fatalf("operations = %v, want %v", operations, wantOperations)
	}
	if len(result.Containers) != 2 || result.Containers[0].Name != "main" || result.Containers[1].Name != "stopped" {
		t.Fatalf("unexpected result: %#v", result)
	}
	wantDigest := digest.FromString("manifest:registry.example.com/main:snap").String()
	if result.Containers[0].Digest != wantDigest {
		t.Fatalf("reported digest = %q, want manifest digest %q", result.Containers[0].Digest, wantDigest)
	}
	configDigest := digest.FromString("config:registry.example.com/main:snap").String()
	if result.Containers[0].Digest == configDigest {
		t.Fatalf("reported digest unexpectedly used config digest %q", configDigest)
	}
}

func TestCommitResumesOwnedContainersAfterBuildFailure(t *testing.T) {
	var operations []string
	runtime := &fakeRuntime{
		states:       map[string]TaskState{"main": TaskStateRunning},
		resolveError: map[string]error{},
		operations:   &operations,
	}
	orchestrator := &Orchestrator{
		Runtime: runtime,
		Builder: fakeBuilder{operations: &operations, fail: "main"},
		Pusher:  fakePusher{operations: &operations, runtime: runtime},
	}
	_, err := orchestrator.Commit(context.Background(), CommitRequest{
		PodName: "pod", Namespace: "default",
		Containers: []ContainerSpec{{Name: "main", Target: "registry.example.com/main:snap"}},
	})
	if err == nil {
		t.Fatal("expected build failure")
	}
	if runtime.states["main"] != TaskStateRunning {
		t.Fatalf("container was not resumed: %s", runtime.states["main"])
	}
}

func TestCommitResumesOwnedContainersAfterProviderPanic(t *testing.T) {
	var operations []string
	runtime := &fakeRuntime{
		states:       map[string]TaskState{"main": TaskStateRunning},
		resolveError: map[string]error{},
		operations:   &operations,
	}
	orchestrator := &Orchestrator{
		Runtime: runtime,
		Builder: fakeBuilder{operations: &operations, panicFor: "main"},
		Pusher:  fakePusher{operations: &operations, runtime: runtime},
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected provider panic")
			}
		}()
		_, _ = orchestrator.Commit(context.Background(), CommitRequest{
			PodName: "pod", Namespace: "default",
			Containers: []ContainerSpec{{Name: "main", Target: "registry.example.com/main:snap"}},
		})
	}()
	if runtime.states["main"] != TaskStateRunning {
		t.Fatalf("container was not resumed after panic: %s", runtime.states["main"])
	}
}

func TestUnpauseIsIdempotentAndContinuesAfterErrors(t *testing.T) {
	var operations []string
	runtime := &fakeRuntime{
		states: map[string]TaskState{
			"paused":  TaskStatePaused,
			"running": TaskStateRunning,
			"stopped": TaskStateStopped,
		},
		resolveError: map[string]error{"missing": errors.New("not found")},
		operations:   &operations,
	}
	orchestrator := &Orchestrator{Runtime: runtime}
	err := orchestrator.Unpause(context.Background(), UnpauseRequest{
		PodName: "pod", Namespace: "default",
		ContainerNames: []string{"missing", "paused", "running", "stopped"},
	})
	if err == nil {
		t.Fatal("expected aggregated missing-container error")
	}
	if runtime.states["paused"] != TaskStateRunning {
		t.Fatal("paused container was not resumed")
	}
	if !reflect.DeepEqual(operations, []string{"resolve:paused", "resume:paused", "resolve:running", "resolve:stopped"}) {
		t.Fatalf("unexpected operations: %v", operations)
	}
}

type fakeExecutor struct {
	operations *[]string
}

func (f fakeExecutor) Exec(_ context.Context, container ResolvedContainer, _ ExecRequest) (ExecResult, error) {
	*f.operations = append(*f.operations, "exec:"+container.Name)
	return ExecResult{}, nil
}

// fakeUnchangedPublisher stands in for publishing a container's own image: the
// staged manifest is the source image's, so its digest does not depend on the
// target it is published under.
type fakeUnchangedPublisher struct {
	operations *[]string
	fail       string
}

func (f fakeUnchangedPublisher) PublishUnchanged(_ context.Context, container ResolvedContainer, target string) (LocalImage, error) {
	*f.operations = append(*f.operations, "publish-unchanged:"+container.Name)
	if container.Name == f.fail {
		return LocalImage{}, errors.New("source image unavailable")
	}
	return LocalImage{
		Reference: target,
		Target:    ocispec.Descriptor{Digest: digest.FromString("source-manifest:" + container.Name)},
		Config:    ocispec.Descriptor{Digest: digest.FromString("source-config:" + container.Name)},
	}, nil
}

func unchangedTestOrchestrator(t *testing.T, operations *[]string, runtime *fakeRuntime, publisher fakeUnchangedPublisher, unchanged ...string) *Orchestrator {
	t.Helper()
	orchestrator := &Orchestrator{
		Runtime:            runtime,
		Executor:           fakeExecutor{operations: operations},
		Builder:            fakeBuilder{operations: operations},
		Pusher:             fakePusher{operations: operations, runtime: runtime},
		PreparationCommand: []string{"sync"},
	}
	names := map[string]bool{}
	for _, name := range unchanged {
		names[name] = true
	}
	if err := KeepContainersUnchanged(orchestrator, names, publisher); err != nil {
		t.Fatalf("KeepContainersUnchanged failed: %v", err)
	}
	return orchestrator
}

func TestKeepContainersUnchangedReportsADigestForTheKeptContainer(t *testing.T) {
	var operations []string
	runtime := &fakeRuntime{
		states:       map[string]TaskState{"sandbox": TaskStateRunning, "egress": TaskStateRunning},
		resolveError: map[string]error{},
		operations:   &operations,
	}
	orchestrator := unchangedTestOrchestrator(t, &operations, runtime, fakeUnchangedPublisher{operations: &operations}, "egress")

	result, err := orchestrator.Commit(context.Background(), CommitRequest{
		PodName: "pod", Namespace: "default",
		Containers: []ContainerSpec{
			{Name: "sandbox", Target: "registry.example.com/sandbox:snap"},
			{Name: "egress", Target: "registry.example.com/egress:snap"},
		},
	})
	if err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	// Every requested container is reported with a pushed digest, in request
	// order: the controller fails a snapshot that lacks any of them.
	want := []ContainerResult{
		{
			Name:   "sandbox",
			Image:  "registry.example.com/sandbox:snap",
			Digest: digest.FromString("manifest:registry.example.com/sandbox:snap").String(),
		},
		{
			Name:   "egress",
			Image:  "registry.example.com/egress:snap",
			Digest: digest.FromString("source-manifest:egress").String(),
		},
	}
	if !reflect.DeepEqual(result.Containers, want) {
		t.Fatalf("result = %#v, want %#v", result.Containers, want)
	}
}

func TestKeepContainersUnchangedNeverTouchesTheKeptContainersWritableLayer(t *testing.T) {
	var operations []string
	runtime := &fakeRuntime{
		states:       map[string]TaskState{"sandbox": TaskStateRunning, "egress": TaskStateRunning},
		resolveError: map[string]error{},
		operations:   &operations,
	}
	orchestrator := unchangedTestOrchestrator(t, &operations, runtime, fakeUnchangedPublisher{operations: &operations}, "egress")

	if _, err := orchestrator.Commit(context.Background(), CommitRequest{
		PodName: "pod", Namespace: "default",
		Containers: []ContainerSpec{
			{Name: "sandbox", Target: "registry.example.com/sandbox:snap"},
			{Name: "egress", Target: "registry.example.com/egress:snap"},
		},
	}); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	// egress is resolved, then only published with its own image: never
	// prepared, paused or committed, so nothing is read from its writable
	// layer. sandbox follows the upstream order untouched.
	wantOperations := []string{
		"resolve:sandbox", "resolve:egress",
		"exec:sandbox",
		"pause:sandbox",
		"commit:sandbox", "publish-unchanged:egress",
		"resume:sandbox",
		"push:registry.example.com/sandbox:snap", "push:registry.example.com/egress:snap",
	}
	if !reflect.DeepEqual(operations, wantOperations) {
		t.Fatalf("operations = %v, want %v", operations, wantOperations)
	}
	if runtime.states["egress"] != TaskStateRunning {
		t.Fatalf("kept container state = %s, want it left running", runtime.states["egress"])
	}
}

func TestKeepContainersUnchangedLeavesOtherRequestsAsUpstream(t *testing.T) {
	// A request that names no kept container must run exactly the upstream
	// sequence, including when every container is captured.
	var operations []string
	runtime := &fakeRuntime{
		states:       map[string]TaskState{"main": TaskStateRunning, "stopped": TaskStateStopped},
		resolveError: map[string]error{},
		operations:   &operations,
	}
	orchestrator := unchangedTestOrchestrator(t, &operations, runtime, fakeUnchangedPublisher{operations: &operations}, "egress")

	result, err := orchestrator.Commit(context.Background(), CommitRequest{
		PodName: "pod", Namespace: "default",
		Containers: []ContainerSpec{
			{Name: "main", Target: "registry.example.com/main:snap"},
			{Name: "stopped", Target: "registry.example.com/stopped:snap"},
		},
	})
	if err != nil {
		t.Fatalf("Commit failed: %v", err)
	}
	wantOperations := []string{
		"resolve:main", "resolve:stopped",
		"exec:main",
		"pause:main",
		"commit:main", "commit:stopped",
		"resume:main",
		"push:registry.example.com/main:snap", "push:registry.example.com/stopped:snap",
	}
	if !reflect.DeepEqual(operations, wantOperations) {
		t.Fatalf("operations = %v, want %v", operations, wantOperations)
	}
	if result.Containers[0].Digest != digest.FromString("manifest:registry.example.com/main:snap").String() {
		t.Fatalf("captured container digest = %q", result.Containers[0].Digest)
	}
}

func TestKeepContainersUnchangedFailsTheSnapshotWhenTheSourceImageCannotBePublished(t *testing.T) {
	var operations []string
	runtime := &fakeRuntime{
		states:       map[string]TaskState{"sandbox": TaskStateRunning, "egress": TaskStateRunning},
		resolveError: map[string]error{},
		operations:   &operations,
	}
	orchestrator := unchangedTestOrchestrator(t, &operations, runtime, fakeUnchangedPublisher{operations: &operations, fail: "egress"}, "egress")

	_, err := orchestrator.Commit(context.Background(), CommitRequest{
		PodName: "pod", Namespace: "default",
		Containers: []ContainerSpec{
			{Name: "sandbox", Target: "registry.example.com/sandbox:snap"},
			{Name: "egress", Target: "registry.example.com/egress:snap"},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "source image unavailable") {
		t.Fatalf("error = %v, want the publish failure", err)
	}
	if runtime.states["sandbox"] != TaskStateRunning {
		t.Fatalf("captured container was not resumed: %s", runtime.states["sandbox"])
	}
	for _, operation := range operations {
		if strings.HasPrefix(operation, "push:") {
			t.Fatalf("nothing may be pushed for a failed snapshot, got %v", operations)
		}
	}
}

func TestKeepContainersUnchangedRequiresAPublisher(t *testing.T) {
	orchestrator := &Orchestrator{}
	if err := KeepContainersUnchanged(orchestrator, map[string]bool{"egress": true}, nil); err == nil {
		t.Fatal("keeping a container unchanged without a publisher must be refused")
	}
	if err := KeepContainersUnchanged(orchestrator, nil, nil); err != nil {
		t.Fatalf("an empty set needs no publisher: %v", err)
	}
	if orchestrator.Runtime != nil || orchestrator.Builder != nil || orchestrator.Executor != nil {
		t.Fatal("an empty set must leave the orchestrator as it was")
	}
}
