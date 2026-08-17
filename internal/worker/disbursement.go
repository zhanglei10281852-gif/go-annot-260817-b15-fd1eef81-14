// Package worker hosts the long-running background tasks: the disbursement
// processor that retries fund transfers with back-off and the reconciler that
// files disbursed applications, flags overdue bookings and recovers stuck jobs.
package worker

import (
	"context"
	"fmt"
	"time"

	"evbattery/internal/subsidy"
)

// TransferFunc performs a fund transfer for an application. Production wires
// LedgerTransfer; tests inject controllable failures.
type TransferFunc func(ctx context.Context, appID string, amount int64) error

// LedgerTransfer is a reliable in-process transfer: it records nothing extra
// (the manager records the ledger entry on success) and only fails if the
// context is cancelled.
func LedgerTransfer(ctx context.Context, _ string, _ int64) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("transfer cancelled: %w", err)
	}
	return nil
}

// DisbursementProcessor drives disbursement jobs to completion.
type DisbursementProcessor struct {
	sub        *subsidy.Manager
	transfer   TransferFunc
	staleAfter time.Duration
}

// NewDisbursementProcessor creates a processor.
func NewDisbursementProcessor(sub *subsidy.Manager, transfer TransferFunc, staleAfter time.Duration) *DisbursementProcessor {
	if staleAfter <= 0 {
		staleAfter = 2 * time.Minute
	}
	return &DisbursementProcessor{sub: sub, transfer: transfer, staleAfter: staleAfter}
}

// ProcessOnce performs one pass over due jobs. Each due job gets a single
// attempt: it is marked processing, the transfer runs, then the result is
// recorded. A job already processing is skipped unless it is stale.
func (p *DisbursementProcessor) ProcessOnce(ctx context.Context) (int, error) {
	due := p.sub.DueJobs(p.staleAfter)
	processed := 0
	for _, appID := range due {
		job, err := p.sub.StartAttempt(appID, p.staleAfter)
		if err != nil {
			return processed, err
		}
		if job == nil {
			continue
		}
		processed++
		transferErr := p.transfer(context.Background(), appID, job.Amount)
		if ferr := p.sub.FinishAttempt(appID, transferErr); ferr != nil {
			return processed, ferr
		}
		if ctx.Err() != nil {
			return processed, ctx.Err()
		}
	}
	return processed, nil
}
