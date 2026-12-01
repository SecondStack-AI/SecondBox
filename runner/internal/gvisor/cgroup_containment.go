//go:build linux

package gvisor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/SecondStack-AI/SecondBox/runner/internal/firecracker"
	runnerprotocol "github.com/SecondStack-AI/SecondBox/runner/internal/runnerprotocol"
)

// The runner shares every ancestor memory limit with its sandbox branch: a
// host slice cap or a Kubernetes pod limit encloses both. Without a branch
// limit, ancestor-level OOM may choose the runner and restart every sandbox,
// so the branch keeps a runner memory reserve below the tightest ancestor
// limit and every sandbox OOM stays inside the branch.

const (
	// sandboxBranchCPUWeight keeps the runner's sibling cgroup (default
	// weight 100) responsive under CPU contention; idle CPU still goes to
	// sandboxes because weights apply only between competing siblings.
	sandboxBranchCPUWeight = "10"
	// instanceRunscCgroupName is the child of the runner-owned Instance
	// cgroup that runsc creates, configures from the OCI resources, and
	// removes on exit. The runner-owned parent outlives it, so its
	// hierarchical memory.events keeps the OOM evidence until teardown.
	instanceRunscCgroupName = "runsc"
)

var readInstanceCgroupEvidenceFile = os.ReadFile

// assertProfileBranchLimits applies the branch containment at registration
// readiness, which follows every runner restart (startup reconciliation
// recreates the branch), and before every Instance launch, so a changed host
// or pod limit applies from the next Sandbox start.
func assertProfileBranchLimits(profile uint32, runnerMemoryReserveBytes uint64) error {
	parent := sandboxCgroupParent()
	return assertSandboxBranchLimits("/sys/fs/cgroup", parent, filepath.Join(parent, sandboxCgroupDirectory(profile)), runnerMemoryReserveBytes)
}

func assertSandboxBranchLimits(cgroupRoot, parent, branch string, runnerMemoryReserveBytes uint64) error {
	ancestorLimit, limited, err := tightestAncestorMemoryMax(cgroupRoot, parent)
	if err != nil {
		return err
	}
	memoryMax := "max"
	if limited {
		if ancestorLimit <= runnerMemoryReserveBytes {
			return fmt.Errorf("SecondBox gVisor runner memory reserve of %d bytes does not fit under the ancestor memory limit of %d bytes", runnerMemoryReserveBytes, ancestorLimit)
		}
		memoryMax = strconv.FormatUint(ancestorLimit-runnerMemoryReserveBytes, 10)
	}
	branchPath := filepath.Join(cgroupRoot, branch)
	for _, setting := range []struct{ control, value string }{
		{"memory.max", memoryMax},
		{"memory.swap.max", "0"},
		{"cpu.weight", sandboxBranchCPUWeight},
	} {
		if err := os.WriteFile(filepath.Join(branchPath, setting.control), []byte(setting.value+"\n"), 0o644); err != nil {
			return fmt.Errorf("SecondBox gVisor sandbox branch %s: %w", setting.control, err)
		}
	}
	return nil
}

// tightestAncestorMemoryMax reads memory.max from the resolved sandbox
// parent up to the visible cgroup root. A level without the file (the real
// root) or with "max" imposes no limit.
func tightestAncestorMemoryMax(cgroupRoot, parent string) (uint64, bool, error) {
	var (
		tightest uint64
		limited  bool
	)
	for current := filepath.Clean("/" + parent); ; current = filepath.Dir(current) {
		content, err := os.ReadFile(filepath.Join(cgroupRoot, current, "memory.max"))
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			return 0, false, fmt.Errorf("SecondBox gVisor read ancestor memory limit: %w", err)
		default:
			value := strings.TrimSpace(string(content))
			if value != "max" {
				limit, err := strconv.ParseUint(value, 10, 64)
				if err != nil {
					return 0, false, fmt.Errorf("SecondBox gVisor parse ancestor memory limit of %s: %w", current, err)
				}
				if !limited || limit < tightest {
					tightest, limited = limit, true
				}
			}
		}
		if current == "/" {
			return tightest, limited, nil
		}
	}
}

// instanceRunscCgroupPath is the OCI cgroupsPath handed to runsc.
func instanceRunscCgroupPath(profile uint32, instanceID string) string {
	return filepath.Join(instanceCgroupPath(profile, instanceID), instanceRunscCgroupName)
}

// createInstanceCgroup creates the runner-owned Instance cgroup before
// launch; startup reconciliation and teardown remove it with its runsc child.
func createInstanceCgroup(profile uint32, instanceID string) error {
	if err := os.Mkdir(filepath.Join("/sys/fs/cgroup", instanceCgroupPath(profile, instanceID)), 0o755); err != nil {
		return fmt.Errorf("SecondBox gVisor create Instance cgroup: %w", err)
	}
	return nil
}

// readInstanceOOMKillCounter reads the hierarchical oom_kill counter of the
// runner-owned Instance cgroup, which also counts kills in the removed runsc
// child and kills forced by the sandbox branch limit.
func readInstanceOOMKillCounter(profile uint32, instanceID string) (uint64, error) {
	path := filepath.Join("/sys/fs/cgroup", instanceCgroupPath(profile, instanceID), "memory.events")
	data, err := readInstanceCgroupEvidenceFile(path)
	if err != nil {
		return 0, fmt.Errorf("SecondBox gVisor read Instance OOM evidence: %w", err)
	}
	return firecracker.ParseOOMKillCounter(data)
}

// classifySupervisorExit mirrors the Firecracker rule: an increase of the
// Instance oom_kill counter since accepted readiness is the only evidence of
// resource exhaustion. A missing, malformed, or regressed counter never
// means OOM.
func classifySupervisorExit(baseline, observed *uint64) runnerprotocol.InstanceObservedTerminationReason {
	if baseline != nil && observed != nil && *observed > *baseline {
		return runnerprotocol.InstanceObservedTerminationReason_INSTANCE_OBSERVED_TERMINATION_REASON_RESOURCE_EXHAUSTION
	}
	return runnerprotocol.InstanceObservedTerminationReason_INSTANCE_OBSERVED_TERMINATION_REASON_INTERNAL_FAILURE
}

func formatOOMKillCounter(counter *uint64) string {
	if counter == nil {
		return "unavailable"
	}
	return strconv.FormatUint(*counter, 10)
}
