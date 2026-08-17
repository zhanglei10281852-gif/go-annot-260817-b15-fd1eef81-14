package worker

import (
	"context"
	"log"
	"time"
)

// RunDisbursementLoop periodically processes due disbursement jobs until ctx
// is cancelled.
func RunDisbursementLoop(ctx context.Context, p *DisbursementProcessor, interval time.Duration) {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n, err := p.ProcessOnce(ctx)
			if err != nil {
				log.Printf("disbursement processor: %v", err)
			}
			if n > 0 {
				log.Printf("disbursement processor: processed %d job(s)", n)
			}
		}
	}
}

// RunReconcileLoop periodically reconciles state until ctx is cancelled.
func RunReconcileLoop(ctx context.Context, r *Reconciler, interval time.Duration) {
	if interval <= 0 {
		interval = 10 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n, err := r.ReconcileOnce(ctx)
			if err != nil {
				log.Printf("reconciler: %v", err)
			}
			if n > 0 {
				log.Printf("reconciler: %d finding(s)", n)
			}
		}
	}
}

// RunSnapshotLoop periodically persists state via save until ctx is cancelled.
func RunSnapshotLoop(ctx context.Context, save func() error, interval time.Duration) {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := save(); err != nil {
				log.Printf("snapshot: %v", err)
			}
		}
	}
}
