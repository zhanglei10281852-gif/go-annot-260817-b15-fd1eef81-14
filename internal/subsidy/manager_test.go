package subsidy

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"evbattery/internal/domain"
	"evbattery/internal/store"
)

func zeroBackoff() Option {
	return WithBackoff(func(int) time.Duration { return 0 })
}

func newMgr() (*Manager, *store.Store) {
	st := store.New()
	m := New(st, time.Now, zeroBackoff(), WithMaxRetries(3))
	return m, st
}

func TestSubmit_ReservesQuota(t *testing.T) {
	m, _ := newMgr()
	pool, _ := m.CreatePool("Green Fund", 1_000_000)
	app, err := m.Submit("OEM-1", pool.ID, 200_000, "k1")
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if app.Status != domain.AppSubmitted {
		t.Fatalf("expected submitted, got %s", app.Status)
	}
	ps, _ := m.PoolStatus(pool.ID)
	if ps.ReservedAmount != 200_000 || ps.Available != 800_000 {
		t.Fatalf("expected reserved=200000 avail=800000, got reserved=%d avail=%d", ps.ReservedAmount, ps.Available)
	}
}

func TestSubmit_WaitlistedWhenInsufficient(t *testing.T) {
	m, _ := newMgr()
	pool, _ := m.CreatePool("Fund", 100_000)
	m.Submit("OEM-1", pool.ID, 80_000, "k1")
	a2, err := m.Submit("OEM-2", pool.ID, 40_000, "k2")
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if a2.Status != domain.AppWaitlisted {
		t.Fatalf("expected waitlisted, got %s", a2.Status)
	}
}

func TestSubmit_ConcurrentNoOverdraw(t *testing.T) {
	m, _ := newMgr()
	pool, _ := m.CreatePool("Fund", 1_000_000)
	const n = 100
	var wg sync.WaitGroup
	wg.Add(n)
	apps := make([]*domain.Application, n)
	for i := 0; i < n; i++ {
		i := i
		go func() {
			defer wg.Done()
			a, _ := m.Submit("OEM", pool.ID, 20_000, fmt.Sprintf("k-%d", i))
			apps[i] = a
		}()
	}
	wg.Wait()
	submitted := 0
	for _, a := range apps {
		if a != nil && a.Status == domain.AppSubmitted {
			submitted++
		}
	}
	if submitted != 50 {
		t.Fatalf("expected 50 submitted, got %d", submitted)
	}
	ps, _ := m.PoolStatus(pool.ID)
	if ps.ReservedAmount != 1_000_000 {
		t.Fatalf("expected reserved=1000000, got %d", ps.ReservedAmount)
	}
	if ps.WaitlistLen != 50 {
		t.Fatalf("expected waitlist=50, got %d", ps.WaitlistLen)
	}
}

func TestWorkflow_FullApprovePath(t *testing.T) {
	m, _ := newMgr()
	pool, _ := m.CreatePool("Fund", 1_000_000)
	app, _ := m.Submit("OEM-1", pool.ID, 100_000, "k1")
	if err := m.PrimaryApprove(app.ID); err != nil {
		t.Fatalf("primary approve: %v", err)
	}
	a, _ := m.GetApplication(app.ID)
	if a.Status != domain.AppPrimaryReviewed {
		t.Fatalf("expected primary_reviewed, got %s", a.Status)
	}
	if err := m.SecondaryApprove(app.ID); err != nil {
		t.Fatalf("secondary approve: %v", err)
	}
	a, _ = m.GetApplication(app.ID)
	if a.Status != domain.AppDisbursing {
		t.Fatalf("expected disbursing, got %s", a.Status)
	}
	// invalid transition: cannot primary-approve a disbursing application
	if err := m.PrimaryApprove(app.ID); err == nil {
		t.Fatalf("expected error on invalid transition")
	}
	// cannot submit to a non-existent pool
	if _, err := m.Submit("OEM", "nope", 1, "kx"); err == nil {
		t.Fatalf("expected error for missing pool")
	}
}

func TestWorkflow_RejectReleasesAndResubmit(t *testing.T) {
	m, _ := newMgr()
	pool, _ := m.CreatePool("Fund", 1_000_000)
	app, _ := m.Submit("OEM-1", pool.ID, 100_000, "k1")
	if err := m.PrimaryReject(app.ID, "missing certificate"); err != nil {
		t.Fatalf("primary reject: %v", err)
	}
	a, _ := m.GetApplication(app.ID)
	if a.Status != domain.AppRejected {
		t.Fatalf("expected rejected, got %s", a.Status)
	}
	if a.RejectionReason != "missing certificate" {
		t.Fatalf("wrong reason: %s", a.RejectionReason)
	}
	ps, _ := m.PoolStatus(pool.ID)
	if ps.ReservedAmount != 0 {
		t.Fatalf("expected reserved=0 after reject, got %d", ps.ReservedAmount)
	}
	if err := m.Resubmit(app.ID); err != nil {
		t.Fatalf("resubmit: %v", err)
	}
	a, _ = m.GetApplication(app.ID)
	if a.Status != domain.AppSubmitted {
		t.Fatalf("expected submitted after resubmit, got %s", a.Status)
	}
	ps, _ = m.PoolStatus(pool.ID)
	if ps.ReservedAmount != 100_000 {
		t.Fatalf("expected reserved=100000 after resubmit, got %d", ps.ReservedAmount)
	}
	// rejection without a reason must fail
	if err := m.PrimaryReject(app.ID, ""); err == nil {
		t.Fatalf("expected error rejecting without reason")
	}
}

func TestCancel_ReleasesQuotaAndPromotesWaitlist(t *testing.T) {
	m, _ := newMgr()
	pool, _ := m.CreatePool("Fund", 100_000)
	a1, _ := m.Submit("OEM-1", pool.ID, 80_000, "k1")
	a2, _ := m.Submit("OEM-2", pool.ID, 40_000, "k2")
	if err := m.Cancel(a1.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	a2After, _ := m.GetApplication(a2.ID)
	if a2After.Status != domain.AppSubmitted {
		t.Fatalf("a2 should be promoted, got %s", a2After.Status)
	}
}
