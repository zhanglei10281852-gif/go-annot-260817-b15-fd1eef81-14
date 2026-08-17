// Package store provides the concurrency-safe, in-memory persistence layer for
// the platform. All state lives behind a single read/write mutex and can be
// snapshotted to or restored from JSON for durability across restarts. Domain
// packages perform atomic multi-step mutations via Mutate, which serialises
// access so that shared-resource deductions (capacity and subsidy quota) stay
// correct under concurrent access.
package store

import (
	"fmt"
	"sync"
	"sync/atomic"

	"evbattery/internal/domain"
)

// Data is the full in-memory state. All maps are non-nil after New/Load.
type Data struct {
	Capacities    map[string]*domain.CapacityPool    `json:"capacities"`
	CapacityIndex map[string]string                  `json:"capacity_index"` // ownerKey -> capacityID
	Bookings      map[string]*domain.Booking         `json:"bookings"`
	CapWaitlist   map[string][]string                `json:"cap_waitlist"` // ownerKey -> []bookingID
	Pools         map[string]*domain.SubsidyPool     `json:"pools"`
	Applications  map[string]*domain.Application     `json:"applications"`
	AppWaitlist   map[string][]string                `json:"app_waitlist"` // poolID -> []appID
	Jobs          map[string]*domain.DisbursementJob `json:"jobs"`         // appID -> job
	Notifications []*domain.Notification             `json:"notifications"`
	Disbursements []*domain.DisbursementRecord       `json:"disbursements"`
	BookingKeys   map[string]string                  `json:"booking_keys"` // idemKey -> bookingID
	AppKeys       map[string]string                  `json:"app_keys"`     // idemKey -> appID
}

// NewData returns an initialised, empty Data value.
func NewData() Data {
	return Data{
		Capacities:    map[string]*domain.CapacityPool{},
		CapacityIndex: map[string]string{},
		Bookings:      map[string]*domain.Booking{},
		CapWaitlist:   map[string][]string{},
		Pools:         map[string]*domain.SubsidyPool{},
		Applications:  map[string]*domain.Application{},
		AppWaitlist:   map[string][]string{},
		Jobs:          map[string]*domain.DisbursementJob{},
		BookingKeys:   map[string]string{},
		AppKeys:       map[string]string{},
	}
}

// Store is the thread-safe holder of Data plus a monotonic ID sequence.
type Store struct {
	mu   sync.RWMutex
	data Data
	seq  atomic.Int64
}

// New creates an empty Store.
func New() *Store {
	return &Store{data: NewData()}
}

// Mutate runs fn against the mutable data while holding the write lock. All
// callers that touch shared quota must perform their check-and-deduct inside a
// single Mutate call to stay atomic.
func (s *Store) Mutate(fn func(d *Data)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.data)
}

// View runs fn against the data while holding the read lock. Fn must not mutate.
func (s *Store) View(fn func(d *Data)) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	fn(&s.data)
}

// NextID returns a unique, monotonic identifier with the given prefix. It is
// lock-free and safe to call from inside Mutate.
func (s *Store) NextID(prefix string) string {
	n := s.seq.Add(1)
	return fmt.Sprintf("%s-%d", prefix, n)
}
