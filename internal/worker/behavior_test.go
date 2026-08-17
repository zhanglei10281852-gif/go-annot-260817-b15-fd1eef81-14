package worker_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"evbattery/internal/domain"
	"evbattery/internal/store"
	"evbattery/internal/subsidy"
	"evbattery/internal/worker"
)

func TestCanceledDisbursementDoesNotCommitPayout(t *testing.T) {
	now := func() time.Time { return time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC) }
	subMgr := subsidy.New(store.New(), now,
		subsidy.WithBackoff(func(int) time.Duration { return 0 }),
		subsidy.WithMaxRetries(3),
	)
	pool, err := subMgr.CreatePool("Green Fund", 1_000_000)
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	app, err := subMgr.Submit("OEM-1", pool.ID, 100_000, "application-1")
	if err != nil {
		t.Fatalf("submit application: %v", err)
	}
	if err := subMgr.PrimaryApprove(app.ID); err != nil {
		t.Fatalf("primary approve: %v", err)
	}
	if err := subMgr.SecondaryApprove(app.ID); err != nil {
		t.Fatalf("secondary approve: %v", err)
	}

	processor := worker.NewDisbursementProcessor(subMgr, worker.LedgerTransfer, time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = processor.ProcessOnce(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ProcessOnce error = %v, want context.Canceled", err)
	}
	after, ok := subMgr.GetApplication(app.ID)
	if !ok {
		t.Fatalf("application %s disappeared", app.ID)
	}
	if after.Status != domain.AppDisbursing {
		t.Fatalf("application status after canceled processing = %s, want disbursing", after.Status)
	}
	if records := subMgr.Disbursements(); len(records) != 0 {
		t.Fatalf("canceled processing created %d disbursement record(s)", len(records))
	}
}
