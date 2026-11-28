package store

import (
	"testing"

	"github.com/SecondStack-AI/SecondBox/pkg/contracts"
)

func TestResourceAccountQuotaRefusalPrioritizesImpossibleRequest(t *testing.T) {
	account := &contracts.ResourceAccount{
		Key: "human:test",
		Limits: contracts.ResourceAccountLimits{
			MaxActiveInstances: 1,
			MaxVCPUCount:       2,
			MaxMemoryBytes:     1024,
		},
	}
	resources := contracts.SandboxResources{VCPUCount: 1, MemoryBytes: 2048}
	refusal := resourceAccountQuotaRefusal(account, resources, 1, 1, 512)
	if refusal == nil || refusal.Refusal.Axis != "maxMemoryBytes" || refusal.CanFitAfterRelease() {
		t.Fatalf("impossible memory request with a full account: %v", refusal)
	}

	resources.MemoryBytes = 512
	refusal = resourceAccountQuotaRefusal(account, resources, 1, 1, 512)
	if refusal == nil || refusal.Refusal.Axis != "maxActiveInstances" || !refusal.CanFitAfterRelease() {
		t.Fatalf("request that fits after release: %v", refusal)
	}
	if refusal := resourceAccountQuotaRefusal(account, resources, 0, 0, 0); refusal != nil {
		t.Fatalf("request with free account capacity: %v", refusal)
	}
}
