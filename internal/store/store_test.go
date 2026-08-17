package store

import (
	"path/filepath"
	"sync"
	"testing"

	"evbattery/internal/domain"
)

func TestStore_SnapshotRestore(t *testing.T) {
	s := New()
	s.Mutate(func(d *Data) {
		d.Pools["POOL-1"] = &domain.SubsidyPool{ID: "POOL-1", Name: "Green Fund", TotalAmount: 1000000}
		d.Applications["APP-1"] = &domain.Application{
			ID: "APP-1", PoolID: "POOL-1", Amount: 500,
			Status: domain.AppSubmitted, History: []domain.StatusChange{{To: domain.AppSubmitted}},
		}
		d.AppWaitlist["POOL-1"] = []string{"APP-2"}
	})
	_ = s.NextID("X")
	_ = s.NextID("X")

	path := filepath.Join(t.TempDir(), "state.json")
	if err := s.Save(path); err != nil {
		t.Fatalf("save: %v", err)
	}

	s2 := New()
	if err := s2.Load(path); err != nil {
		t.Fatalf("load: %v", err)
	}
	var gotPool *domain.SubsidyPool
	var gotApp *domain.Application
	var gotWait []string
	s2.View(func(d *Data) {
		gotPool = d.Pools["POOL-1"]
		gotApp = d.Applications["APP-1"]
		gotWait = d.AppWaitlist["POOL-1"]
	})
	if gotPool == nil || gotPool.Name != "Green Fund" {
		t.Fatalf("pool not restored: %+v", gotPool)
	}
	if gotApp == nil || gotApp.Status != domain.AppSubmitted || len(gotApp.History) != 1 {
		t.Fatalf("application not restored: %+v", gotApp)
	}
	if len(gotWait) != 1 || gotWait[0] != "APP-2" {
		t.Fatalf("waitlist not restored: %v", gotWait)
	}
	// The monotonic sequence must continue past restored values.
	id := s2.NextID("X")
	if id == "X-1" || id == "X-2" {
		t.Fatalf("seq not restored, got %s", id)
	}
}

func TestStore_ConcurrentMutateSerialized(t *testing.T) {
	s := New()
	const n = 200
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			s.Mutate(func(d *Data) {
				d.Notifications = append(d.Notifications, &domain.Notification{ID: "n"})
			})
		}()
	}
	wg.Wait()
	var count int
	s.View(func(d *Data) { count = len(d.Notifications) })
	if count != n {
		t.Fatalf("expected %d notifications, got %d", n, count)
	}
}
