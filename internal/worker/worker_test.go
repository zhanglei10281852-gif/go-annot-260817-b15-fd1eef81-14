package worker

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"evbattery/internal/capacity"
	"evbattery/internal/domain"
	"evbattery/internal/store"
	"evbattery/internal/subsidy"
)

func newSubWithClock(now func() time.Time) (*subsidy.Manager, *store.Store) {
	st := store.New()
	m := subsidy.New(st, now,
		subsidy.WithBackoff(func(int) time.Duration { return 0 }),
		subsidy.WithMaxRetries(3),
	)
	return m, st
}

func approvedDisbursing(t *testing.T, m *subsidy.Manager) (*domain.SubsidyPool, *domain.Application) {
	t.Helper()
	pool, _ := m.CreatePool("Fund", 1_000_000)
	app, _ := m.Submit("OEM-1", pool.ID, 100_000, "k1")
	if err := m.PrimaryApprove(app.ID); err != nil {
		t.Fatalf("primary approve: %v", err)
	}
	if err := m.SecondaryApprove(app.ID); err != nil {
		t.Fatalf("secondary approve: %v", err)
	}
	return pool, app
}

func TestDisbursement_RetryThenSuccess(t *testing.T) {
	sub, _ := newSubWithClock(time.Now)
	_, app := approvedDisbursing(t, sub)

	var calls atomic.Int32
	transfer := func(ctx context.Context, appID string, amount int64) error {
		if calls.Add(1) < 3 {
			return errors.New("bank unavailable")
		}
		return nil
	}
	p := NewDisbursementProcessor(sub, transfer, time.Minute)

	for i := 0; i < 3; i++ {
		if _, err := p.ProcessOnce(context.Background()); err != nil {
			t.Fatalf("process %d: %v", i, err)
		}
	}
	a, _ := sub.GetApplication(app.ID)
	if a.Status != domain.AppDisbursed {
		t.Fatalf("expected disbursed after retries, got %s", a.Status)
	}
	if calls.Load() != 3 {
		t.Fatalf("expected 3 transfer calls, got %d", calls.Load())
	}
}

func TestDisbursement_MaxRetriesRefundsAndNeedsReview(t *testing.T) {
	sub, _ := newSubWithClock(time.Now)
	pool, app := approvedDisbursing(t, sub)

	transfer := func(context.Context, string, int64) error {
		return errors.New("bank down")
	}
	p := NewDisbursementProcessor(sub, transfer, time.Minute)

	for i := 0; i < 3; i++ {
		if _, err := p.ProcessOnce(context.Background()); err != nil {
			t.Fatalf("process %d: %v", i, err)
		}
	}
	a, _ := sub.GetApplication(app.ID)
	if a.Status != domain.AppNeedsReview {
		t.Fatalf("expected needs_review, got %s", a.Status)
	}
	ps, _ := sub.PoolStatus(pool.ID)
	if ps.ReservedAmount != 0 || ps.Available != 1_000_000 {
		t.Fatalf("expected refund to pool, got reserved=%d avail=%d", ps.ReservedAmount, ps.Available)
	}
	notes := sub.Notifications()
	if len(notes) == 0 || notes[0].Type != "disbursement_failed" {
		t.Fatalf("expected disbursement_failed notification, got %v", notes)
	}
	// the failed job must not be retried again
	if n, _ := p.ProcessOnce(context.Background()); n != 0 {
		t.Fatalf("expected 0 processed after failure, got %d", n)
	}
	// handler re-disburses with a healthy bank and it succeeds
	if err := sub.Redisburse(app.ID); err != nil {
		t.Fatalf("redisburse: %v", err)
	}
	p2 := NewDisbursementProcessor(sub, func(context.Context, string, int64) error { return nil }, time.Minute)
	if _, err := p2.ProcessOnce(context.Background()); err != nil {
		t.Fatalf("redisburse process: %v", err)
	}
	a, _ = sub.GetApplication(app.ID)
	if a.Status != domain.AppDisbursed {
		t.Fatalf("expected disbursed after redisburse, got %s", a.Status)
	}
}

func TestDisbursement_NoDoubleDisbursement(t *testing.T) {
	sub, _ := newSubWithClock(time.Now)
	_, app := approvedDisbursing(t, sub)

	var calls atomic.Int32
	transfer := func(context.Context, string, int64) error {
		calls.Add(1)
		return nil
	}
	p := NewDisbursementProcessor(sub, transfer, time.Minute)
	for i := 0; i < 5; i++ {
		p.ProcessOnce(context.Background())
	}
	if calls.Load() != 1 {
		t.Fatalf("expected exactly 1 transfer (no double disbursement), got %d", calls.Load())
	}
	a, _ := sub.GetApplication(app.ID)
	if a.Status != domain.AppDisbursed {
		t.Fatalf("expected disbursed, got %s", a.Status)
	}
	if len(sub.Disbursements()) != 1 {
		t.Fatalf("expected exactly 1 ledger entry, got %d", len(sub.Disbursements()))
	}
}

func TestDisbursement_StuckJobRecovered(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := t0
	clock := func() time.Time { return now }
	sub, _ := newSubWithClock(clock)
	_, app := approvedDisbursing(t, sub)

	p := NewDisbursementProcessor(sub, func(context.Context, string, int64) error { return nil }, time.Minute)

	// Start an attempt but never finish it (simulates a crash mid-transfer).
	if job, _ := sub.StartAttempt(app.ID, time.Minute); job == nil {
		t.Fatalf("expected job to start")
	}
	if n, _ := p.ProcessOnce(context.Background()); n != 0 {
		t.Fatalf("expected 0 processed while job in-flight, got %d", n)
	}

	// After the stale threshold elapses the job is recovered.
	now = t0.Add(2 * time.Minute)
	n, err := p.ProcessOnce(context.Background())
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected 1 processed after recovery, got %d", n)
	}
	a, _ := sub.GetApplication(app.ID)
	if a.Status != domain.AppDisbursed {
		t.Fatalf("expected disbursed after recovery, got %s", a.Status)
	}
}

func TestReconciler_FilesDisbursedAndOverdue(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := t0
	clock := func() time.Time { return now }
	st := store.New()
	capMgr := capacity.New(st, clock, capacity.WithLeadTime(48*time.Hour))
	subMgr := subsidy.New(st, clock,
		subsidy.WithBackoff(func(int) time.Duration { return 0 }),
		subsidy.WithMaxRetries(3),
	)
	recon := NewReconciler(st, subMgr, capMgr, clock)

	pool, _ := subMgr.CreatePool("Fund", 1_000_000)
	app, _ := subMgr.Submit("OEM-1", pool.ID, 100_000, "k1")
	subMgr.PrimaryApprove(app.ID)
	subMgr.SecondaryApprove(app.ID)
	p := NewDisbursementProcessor(subMgr, func(context.Context, string, int64) error { return nil }, time.Minute)
	if _, err := p.ProcessOnce(context.Background()); err != nil {
		t.Fatalf("disburse: %v", err)
	}
	a, _ := subMgr.GetApplication(app.ID)
	if a.Status != domain.AppDisbursed {
		t.Fatalf("expected disbursed, got %s", a.Status)
	}
	ps, _ := subMgr.PoolStatus(pool.ID)
	if ps.ReservedAmount != 100_000 {
		t.Fatalf("expected reserved=100000 before filing, got %d", ps.ReservedAmount)
	}

	capMgr.ReportCapacity("SUP-A", "2026Q1", 1000)
	b, _ := capMgr.Book("OEM-1", "SUP-A", "2026Q1", 100, "bk1")

	// Reconcile at t0: file the disbursed application, no overdue yet.
	n, err := recon.ReconcileOnce(context.Background())
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected 1 finding (filing), got %d", n)
	}
	a, _ = subMgr.GetApplication(app.ID)
	if a.Status != domain.AppFiled {
		t.Fatalf("expected filed, got %s", a.Status)
	}
	ps, _ = subMgr.PoolStatus(pool.ID)
	if ps.ReservedAmount != 0 || ps.DisbursedAmount != 100_000 {
		t.Fatalf("expected reserved=0 disbursed=100000, got reserved=%d disbursed=%d", ps.ReservedAmount, ps.DisbursedAmount)
	}

	// Advance past the booking deadline; the next reconcile flags it overdue.
	now = t0.Add(72 * time.Hour)
	n, err = recon.ReconcileOnce(context.Background())
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected 1 finding (overdue), got %d", n)
	}
	found := false
	for _, nt := range subMgr.Notifications() {
		if nt.Type == "overdue_booking" && nt.RefID == b.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected overdue notification for %s", b.ID)
	}
}
