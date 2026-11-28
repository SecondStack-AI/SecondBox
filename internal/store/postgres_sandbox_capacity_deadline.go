package store

import (
	"context"
	"fmt"
	"time"

	"github.com/SecondStack-AI/SecondBox/internal/ports"
	"github.com/SecondStack-AI/SecondBox/pkg/contracts"
	"github.com/jackc/pgx/v5"
)

// Replay returns the stored operation before the first-acceptance deadline check.
func applySandboxCapacityNotAfter(ctx context.Context, tx pgx.Tx, operation *contracts.Operation, notAfter *time.Time) error {
	if notAfter == nil {
		return nil
	}
	var now time.Time
	if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		return fmt.Errorf("SecondBox capacity deadline clock read failed: %w", err)
	}
	return boundSandboxCapacityDeadline(operation, now, *notAfter)
}

func boundSandboxCapacityDeadline(operation *contracts.Operation, now, notAfter time.Time) error {
	maxWait := time.Duration(contracts.MaximumCapacityWaitMilliseconds) * time.Millisecond
	if operation.CapacityWaitDeadline == nil || !notAfter.After(now) || notAfter.After(now.Add(maxWait)) {
		return &ports.InvalidFieldError{Field: "capacityWaitNotAfter", Reason: "requires a wait budget and a timestamp within the next hour"}
	}
	budget := operation.CapacityWaitDeadline.Sub(operation.CreatedAt)
	deadline := now.Add(budget)
	if notAfter.Before(deadline) {
		deadline = notAfter
	}
	operation.CapacityWaitDeadline = &deadline
	return nil
}
