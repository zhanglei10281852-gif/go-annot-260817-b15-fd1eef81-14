// Package capacity implements the shared capacity-booking domain. Suppliers
// report quarterly capacity, OEMs reserve units under strict first-come-first-
// served semantics, and waitlisted reservations are promoted automatically when
// capacity is released. Every mutation that touches shared quota happens inside
// a single store.Mutate call so concurrent reservations never over-allocate.
package capacity

import (
	"fmt"
	"time"

	"evbattery/internal/domain"
	"evbattery/internal/store"
)

// Manager coordinates capacity reporting and booking.
type Manager struct {
	st       *store.Store
	now      func() time.Time
	leadTime time.Duration
}

// Option configures a Manager.
type Option func(*Manager)

// WithLeadTime sets how far in the future a confirmed booking's fulfilment
// deadline sits; overdue confirmed bookings are flagged by the reconciler.
func WithLeadTime(d time.Duration) Option {
	return func(m *Manager) { m.leadTime = d }
}

// New creates a Manager backed by st.
func New(st *store.Store, now func() time.Time, opts ...Option) *Manager {
	if now == nil {
		now = time.Now
	}
	m := &Manager{st: st, now: now, leadTime: 90 * 24 * time.Hour}
	for _, o := range opts {
		o(m)
	}
	return m
}

func ownerKey(supplierID string, q domain.Quarter) string {
	return supplierID + "|" + string(q)
}

// ReportCapacity creates or upserts a supplier's capacity for a quarter. Reducing
// total below already-committed units is rejected.
func (m *Manager) ReportCapacity(supplierID string, q domain.Quarter, totalUnits int64) (*domain.CapacityPool, error) {
	if supplierID == "" {
		return nil, fmt.Errorf("supplier_id is required")
	}
	if err := q.Validate(); err != nil {
		return nil, err
	}
	if totalUnits <= 0 {
		return nil, fmt.Errorf("total_units must be positive")
	}
	key := ownerKey(supplierID, q)
	var pool *domain.CapacityPool
	var needWaitlist bool
	m.st.Mutate(func(d *store.Data) {
		if id, ok := d.CapacityIndex[key]; ok {
			existing := d.Capacities[id]
			committed := existing.ReservedUnits + existing.ConsumedUnits
			if totalUnits < committed {
				pool = existing
				return
			}
			existing.TotalUnits = totalUnits
			pool = existing
			needWaitlist = true
			return
		}
		pool = &domain.CapacityPool{
			ID:         m.st.NextID("CAP"),
			SupplierID: supplierID,
			Quarter:    q,
			TotalUnits: totalUnits,
			CreatedAt:  m.now(),
		}
		d.Capacities[pool.ID] = pool
		d.CapacityIndex[key] = pool.ID
	})
	if pool != nil && needWaitlist {
		m.processWaitlist(supplierID, q)
	}
	if pool != nil && pool.TotalUnits != totalUnits {
		return pool, fmt.Errorf("cannot reduce capacity below committed units")
	}
	return pool, nil
}

// Book reserves units for an OEM. If enough capacity is available the booking is
// confirmed immediately; otherwise it is appended to the waitlist. Reusing an
// idempotency key returns the original booking unchanged.
func (m *Manager) Book(oemID, supplierID string, q domain.Quarter, units int64, idemKey string) (*domain.Booking, error) {
	if oemID == "" {
		return nil, fmt.Errorf("oem_id is required")
	}
	if err := q.Validate(); err != nil {
		return nil, err
	}
	if units <= 0 {
		return nil, fmt.Errorf("units must be positive")
	}
	if idemKey == "" {
		return nil, fmt.Errorf("idempotency_key is required")
	}
	key := ownerKey(supplierID, q)
	var booking *domain.Booking
	var err error
	m.st.Mutate(func(d *store.Data) {
		if existingID, ok := d.BookingKeys[idemKey]; ok {
			booking = d.Bookings[existingID]
			return
		}
		capID, ok := d.CapacityIndex[key]
		if !ok {
			err = fmt.Errorf("%w: no capacity reported for supplier %s in %s", domain.ErrNotFound, supplierID, q)
			return
		}
		pool := d.Capacities[capID]
		now := m.now()
		booking = &domain.Booking{
			ID:             m.st.NextID("BKG"),
			OEMID:          oemID,
			SupplierID:     supplierID,
			Quarter:        q,
			Units:          units,
			IdempotencyKey: idemKey,
			OwnerKey:       key,
			CreatedAt:      now,
			Deadline:       now.Add(m.leadTime),
		}
		d.Bookings[booking.ID] = booking
		d.BookingKeys[idemKey] = booking.ID
		if pool.Available() >= units {
			pool.ReservedUnits += units
			booking.Status = domain.BookingConfirmed
			booking.ConfirmedAt = now
		} else {
			booking.Status = domain.BookingWaitlisted
			d.CapWaitlist[key] = append(d.CapWaitlist[key], booking.ID)
		}
	})
	return booking, err
}

// Cancel releases a confirmed booking's units or removes a waitlisted one, then
// promotes waitlisted bookings that now fit.
func (m *Manager) Cancel(bookingID string) error {
	var supplierID string
	var q domain.Quarter
	var needWaitlist bool
	var err error
	m.st.Mutate(func(d *store.Data) {
		b, ok := d.Bookings[bookingID]
		if !ok {
			err = fmt.Errorf("%w: booking %s", domain.ErrNotFound, bookingID)
			return
		}
		switch b.Status {
		case domain.BookingConfirmed:
			pool := d.Capacities[d.CapacityIndex[b.OwnerKey]]
			if pool != nil {
				pool.ReservedUnits -= b.Units
			}
			b.Status = domain.BookingCancelled
			b.CancelledAt = m.now()
			supplierID = b.SupplierID
			q = b.Quarter
			needWaitlist = true
		case domain.BookingWaitlisted:
			removeFromList(d.CapWaitlist[b.OwnerKey], bookingID, func(nl []string) {
				d.CapWaitlist[b.OwnerKey] = nl
			})
			b.Status = domain.BookingCancelled
			b.CancelledAt = m.now()
		default:
			err = fmt.Errorf("%w: cannot cancel booking in status %s", domain.ErrInvalidTransition, b.Status)
		}
	})
	if err != nil {
		return err
	}
	if needWaitlist {
		m.processWaitlist(supplierID, q)
	}
	return nil
}

// Fulfill moves a confirmed booking's units from reserved to consumed. Capacity
// is not released back to the pool because it has been delivered.
func (m *Manager) Fulfill(bookingID string) error {
	var err error
	m.st.Mutate(func(d *store.Data) {
		b, ok := d.Bookings[bookingID]
		if !ok {
			err = fmt.Errorf("%w: booking %s", domain.ErrNotFound, bookingID)
			return
		}
		if b.Status != domain.BookingConfirmed {
			err = fmt.Errorf("%w: fulfil requires confirmed booking, got %s", domain.ErrInvalidTransition, b.Status)
			return
		}
		pool := d.Capacities[d.CapacityIndex[b.OwnerKey]]
		if pool != nil {
			pool.ReservedUnits -= b.Units
			pool.ConsumedUnits += b.Units
		}
		b.Status = domain.BookingFulfilled
		b.FulfilledAt = m.now()
	})
	return err
}

// processWaitlist promotes waitlisted bookings in FIFO order while capacity
// permits. Strict head-of-line blocking preserves first-come-first-served.
func (m *Manager) processWaitlist(supplierID string, q domain.Quarter) {
	key := ownerKey(supplierID, q)
	m.st.Mutate(func(d *store.Data) {
		capID, ok := d.CapacityIndex[key]
		if !ok {
			return
		}
		pool := d.Capacities[capID]
		list := d.CapWaitlist[key]
		for len(list) > 0 && pool.Available() > 0 {
			headID := list[0]
			head := d.Bookings[headID]
			if head == nil || head.Status != domain.BookingWaitlisted {
				list = list[1:]
				continue
			}
			if pool.Available() >= head.Units {
				pool.ReservedUnits += head.Units
				head.Status = domain.BookingConfirmed
				head.ConfirmedAt = m.now()
				list = list[1:]
			} else {
				break
			}
		}
		d.CapWaitlist[key] = list
	})
}

// GetBooking returns a copy of a booking.
func (m *Manager) GetBooking(id string) (*domain.Booking, bool) {
	var b *domain.Booking
	var ok bool
	m.st.View(func(d *store.Data) {
		b, ok = d.Bookings[id]
	})
	if b == nil {
		return nil, false
	}
	cp := *b
	return &cp, ok
}

// CapacityStatus is a read snapshot of a pool.
type CapacityStatus struct {
	ID            string         `json:"id"`
	SupplierID    string         `json:"supplier_id"`
	Quarter       domain.Quarter `json:"quarter"`
	TotalUnits    int64          `json:"total_units"`
	ReservedUnits int64          `json:"reserved_units"`
	ConsumedUnits int64          `json:"consumed_units"`
	Available     int64          `json:"available"`
	WaitlistLen   int            `json:"waitlist_len"`
}

// Status returns a snapshot of a capacity pool.
func (m *Manager) Status(supplierID string, q domain.Quarter) (CapacityStatus, bool) {
	key := ownerKey(supplierID, q)
	var st CapacityStatus
	var ok bool
	m.st.View(func(d *store.Data) {
		capID, found := d.CapacityIndex[key]
		if !found {
			return
		}
		pool := d.Capacities[capID]
		ok = true
		st = CapacityStatus{
			ID:            pool.ID,
			SupplierID:    pool.SupplierID,
			Quarter:       pool.Quarter,
			TotalUnits:    pool.TotalUnits,
			ReservedUnits: pool.ReservedUnits,
			ConsumedUnits: pool.ConsumedUnits,
			Available:     pool.Available(),
			WaitlistLen:   len(d.CapWaitlist[key]),
		}
	})
	return st, ok
}

// OverdueBookings returns confirmed bookings past their fulfilment deadline.
func (m *Manager) OverdueBookings() []*domain.Booking {
	now := m.now()
	var out []*domain.Booking
	m.st.View(func(d *store.Data) {
		for _, b := range d.Bookings {
			if b.Status == domain.BookingConfirmed && !b.Deadline.IsZero() && b.Deadline.Before(now) {
				cp := *b
				out = append(out, &cp)
			}
		}
	})
	return out
}

func removeFromList(list []string, id string, set func([]string)) {
	for i, v := range list {
		if v == id {
			set(append(list[:i], list[i+1:]...))
			return
		}
	}
}
