package store

import (
	"testing"
	"time"

	"github.com/SecondStack-AI/SecondBox/pkg/contracts"
)

func TestSandboxCapacityNotAfterPreservesOriginalBound(t *testing.T) {
	requestedAt := time.Date(2026, 11, 28, 13, 0, 0, 0, time.UTC)
	notAfter := requestedAt.Add(5 * time.Minute)
	relativeDeadline := notAfter
	operation := contracts.Operation{CreatedAt: requestedAt, CapacityWaitDeadline: &relativeDeadline}
	if err := boundSandboxCapacityDeadline(&operation, requestedAt.Add(4*time.Minute), notAfter); err != nil {
		t.Fatal(err)
	}
	if !operation.CapacityWaitDeadline.Equal(notAfter) {
		t.Fatalf("delayed submission got deadline %s, want %s", operation.CapacityWaitDeadline, notAfter)
	}
	if err := boundSandboxCapacityDeadline(&operation, notAfter, notAfter); err == nil {
		t.Fatal("first submission at its absolute deadline was accepted")
	}
}
