package capacity

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"evbattery/internal/domain"
	"evbattery/internal/store"
)

func newStore() *store.Store { return store.New() }

func TestBook_ConfirmedWhenAvailable(t *testing.T) {
	st := newStore()
	m := New(st, time.Now, WithLeadTime(48*time.Hour))
	if _, err := m.ReportCapacity("SUP-A", "2026Q3", 1000); err != nil {
		t.Fatalf("report: %v", err)
	}
	b, err := m.Book("OEM-1", "SUP-A", "2026Q3", 300, "k1")
	if err != nil {
		t.Fatalf("book: %v", err)
	}
	if b.Status != domain.BookingConfirmed {
		t.Fatalf("expected confirmed, got %s", b.Status)
	}
	st.View(func(d *store.Data) {
		pool := d.Capacities[d.CapacityIndex["SUP-A|2026Q3"]]
		if pool.ReservedUnits != 300 || pool.Available() != 700 {
			t.Fatalf("expected reserved=300 avail=700, got reserved=%d avail=%d", pool.ReservedUnits, pool.Available())
		}
	})
}

func TestBook_WaitlistedWhenInsufficient(t *testing.T) {
	st := newStore()
	m := New(st, time.Now)
	m.ReportCapacity("SUP-A", "2026Q3", 100)
	b1, _ := m.Book("OEM-1", "SUP-A", "2026Q3", 80, "k1")
	if b1.Status != domain.BookingConfirmed {
		t.Fatalf("b1 should be confirmed, got %s", b1.Status)
	}
	b2, err := m.Book("OEM-2", "SUP-A", "2026Q3", 40, "k2")
	if err != nil {
		t.Fatalf("book: %v", err)
	}
	if b2.Status != domain.BookingWaitlisted {
		t.Fatalf("b2 should be waitlisted, got %s", b2.Status)
	}
}

func TestCancel_ReleasesCapacityAndPromotesWaitlist(t *testing.T) {
	st := newStore()
	m := New(st, time.Now)
	m.ReportCapacity("SUP-A", "2026Q3", 100)
	b1, _ := m.Book("OEM-1", "SUP-A", "2026Q3", 80, "k1")
	b2, _ := m.Book("OEM-2", "SUP-A", "2026Q3", 40, "k2")
	b3, _ := m.Book("OEM-3", "SUP-A", "2026Q3", 10, "k3")
	if err := m.Cancel(b1.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	b2After, _ := m.GetBooking(b2.ID)
	b3After, _ := m.GetBooking(b3.ID)
	if b2After.Status != domain.BookingConfirmed {
		t.Fatalf("b2 should be promoted, got %s", b2After.Status)
	}
	if b3After.Status != domain.BookingConfirmed {
		t.Fatalf("b3 should be promoted, got %s", b3After.Status)
	}
}

func TestBook_HeadOfLineBlocking(t *testing.T) {
	st := newStore()
	m := New(st, time.Now)
	m.ReportCapacity("SUP-A", "2026Q3", 100)
	b1, _ := m.Book("OEM-1", "SUP-A", "2026Q3", 100, "k1")
	big, _ := m.Book("OEM-2", "SUP-A", "2026Q3", 150, "k2")
	small, _ := m.Book("OEM-3", "SUP-A", "2026Q3", 10, "k3")
	m.Cancel(b1.ID)
	bigAfter, _ := m.GetBooking(big.ID)
	smallAfter, _ := m.GetBooking(small.ID)
	if bigAfter.Status != domain.BookingWaitlisted {
		t.Fatalf("big should remain waitlisted (needs 150, 100 free)")
	}
	if smallAfter.Status != domain.BookingWaitlisted {
		t.Fatalf("small should remain waitlisted behind big (head-of-line), got %s", smallAfter.Status)
	}
}

func TestBook_ConcurrentNoOverbook(t *testing.T) {
	st := newStore()
	m := New(st, time.Now)
	m.ReportCapacity("SUP-A", "2026Q3", 1000)
	const n = 100
	var wg sync.WaitGroup
	wg.Add(n)
	results := make([]*domain.Booking, n)
	for i := 0; i < n; i++ {
		i := i
		go func() {
			defer wg.Done()
			b, _ := m.Book("OEM", "SUP-A", "2026Q3", 20, fmt.Sprintf("k-%d", i))
			results[i] = b
		}()
	}
	wg.Wait()
	confirmed := 0
	for _, b := range results {
		if b != nil && b.Status == domain.BookingConfirmed {
			confirmed++
		}
	}
	if confirmed != 50 {
		t.Fatalf("expected 50 confirmed, got %d", confirmed)
	}
	st.View(func(d *store.Data) {
		pool := d.Capacities[d.CapacityIndex["SUP-A|2026Q3"]]
		if pool.ReservedUnits != 1000 {
			t.Fatalf("expected reserved=1000, got %d", pool.ReservedUnits)
		}
		if pool.Available() != 0 {
			t.Fatalf("expected available=0, got %d", pool.Available())
		}
	})
}

func TestBook_IdempotentKey(t *testing.T) {
	st := newStore()
	m := New(st, time.Now)
	m.ReportCapacity("SUP-A", "2026Q3", 1000)
	b1, _ := m.Book("OEM-1", "SUP-A", "2026Q3", 100, "dup-key")
	b2, _ := m.Book("OEM-1", "SUP-A", "2026Q3", 100, "dup-key")
	if b1.ID != b2.ID {
		t.Fatalf("idempotent booking should return same ID: %s vs %s", b1.ID, b2.ID)
	}
	st.View(func(d *store.Data) {
		if len(d.Bookings) != 1 {
			t.Fatalf("expected 1 booking, got %d", len(d.Bookings))
		}
		if d.Capacities[d.CapacityIndex["SUP-A|2026Q3"]].ReservedUnits != 100 {
			t.Fatalf("reserved should be 100, got %d", d.Capacities[d.CapacityIndex["SUP-A|2026Q3"]].ReservedUnits)
		}
	})
}

func TestFulfill_ConsumesCapacity(t *testing.T) {
	st := newStore()
	m := New(st, time.Now)
	m.ReportCapacity("SUP-A", "2026Q3", 1000)
	b, _ := m.Book("OEM-1", "SUP-A", "2026Q3", 300, "k1")
	if err := m.Fulfill(b.ID); err != nil {
		t.Fatalf("fulfill: %v", err)
	}
	st.View(func(d *store.Data) {
		pool := d.Capacities[d.CapacityIndex["SUP-A|2026Q3"]]
		if pool.ReservedUnits != 0 {
			t.Fatalf("reserved should be 0 after fulfill, got %d", pool.ReservedUnits)
		}
		if pool.ConsumedUnits != 300 {
			t.Fatalf("consumed should be 300, got %d", pool.ConsumedUnits)
		}
		if pool.Available() != 700 {
			t.Fatalf("available should be 700, got %d", pool.Available())
		}
	})
	bf, _ := m.GetBooking(b.ID)
	if bf.Status != domain.BookingFulfilled {
		t.Fatalf("expected fulfilled, got %s", bf.Status)
	}
	if err := m.Fulfill(b.ID); err == nil {
		t.Fatalf("expected error re-fulfilling")
	}
	// cancelling a fulfilled booking must fail (no capacity to release back)
	if err := m.Cancel(b.ID); err == nil {
		t.Fatalf("expected error cancelling fulfilled booking")
	}
}
