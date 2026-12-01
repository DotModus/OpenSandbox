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

package cli

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/imagecommitter"
)

// skipContainersEnv overrides the default skip list with a comma-separated list
// of container names. An empty value commits every container.
const skipContainersEnv = "SNAPSHOT_SKIP_CONTAINERS"

// restoredContainerName is the container a snapshot is restored from. It is the
// same name the lifecycle server selects a restore image by, so it can never be
// skipped: the job would report success for a snapshot that captured none of
// the sandbox's state.
const restoredContainerName = "sandbox"

// defaultSkippedContainers are the containers whose writable layer a snapshot
// never captures. The egress sidecar and the execd bootstrap init container
// are stateless and are recreated from their own pinned images, so nothing
// from a live copy of them belongs in a snapshot.
var defaultSkippedContainers = []string{"egress", "execd-installer"}

// skipPlan is what the skip list means for one invocation.
type skipPlan struct {
	// unchanged names the requested containers whose writable layer is not
	// captured. Each is still published under its target, with its own image,
	// so the result reports a digest for every requested container.
	unchanged map[string]bool
}

// applySkipList works out which requested containers are snapshotted by their
// own image instead of by their writable layer, before any container is paused,
// and reports them.
//
// In the unpause path the skipped containers are dropped: they were never
// paused, and unpausing a running container fails.
func applySkipList(
	operation string,
	commit imagecommitter.CommitRequest,
	unpause imagecommitter.UnpauseRequest,
	output io.Writer,
) (imagecommitter.UnpauseRequest, skipPlan, error) {
	skipped, err := skippedContainerNames()
	if err != nil {
		return unpause, skipPlan{}, err
	}

	if operation == "unpause" {
		kept, dropped := partitionContainerNames(unpause.ContainerNames, skipped)
		for _, name := range dropped {
			fmt.Fprintf(output, "Skipping unpause for container %q: it is never paused for a snapshot\n", name)
		}
		unpause.ContainerNames = kept
		return unpause, skipPlan{}, nil
	}

	plan := skipPlan{unchanged: map[string]bool{}}
	captured := 0
	for _, spec := range commit.Containers {
		if !skipped[spec.Name] {
			captured++
			continue
		}
		plan.unchanged[spec.Name] = true
		fmt.Fprintf(output, "Container %q is published with its own image: its writable layer is not captured\n", spec.Name)
	}
	if captured == 0 {
		return unpause, skipPlan{}, fmt.Errorf(
			"every requested container is on the %s skip list; nothing would be captured",
			skipContainersEnv,
		)
	}
	return unpause, plan, nil
}

// skippedContainerNames returns the containers whose writable layer this
// committer must not capture, pause, or unpause, and fails closed on a skip
// list that would name the restored container. Refusing is deliberate: a
// rejected configuration is visible, whereas one that is silently corrected is
// one somebody still believes is in effect.
func skippedContainerNames() (map[string]bool, error) {
	names := defaultSkippedContainers
	if raw, ok := os.LookupEnv(skipContainersEnv); ok {
		names = strings.Split(raw, ",")
	}

	skipped := make(map[string]bool, len(names))
	for _, name := range names {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			continue
		}
		if trimmed == restoredContainerName {
			return nil, fmt.Errorf(
				"%s must not contain %q: a snapshot is restored from that container, so skipping it would report a snapshot that captured nothing",
				skipContainersEnv,
				restoredContainerName,
			)
		}
		skipped[trimmed] = true
	}
	return skipped, nil
}

// partitionContainerNames splits the bare container names the unpause
// operation takes into the ones to act on and the ones to skip, preserving the
// caller's order in both.
func partitionContainerNames(names []string, skipped map[string]bool) ([]string, []string) {
	var keep, drop []string
	for _, name := range names {
		if skipped[name] {
			drop = append(drop, name)
			continue
		}
		keep = append(keep, name)
	}
	return keep, drop
}
