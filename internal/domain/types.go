// Package domain defines the core entities, status enumerations and
// validation rules for the EV battery capacity and subsidy collaboration
// platform.
package domain

import (
	"errors"
	"fmt"
	"time"
)

// Quarter identifies a calendar quarter, e.g. "2026Q3".
type Quarter string

// Validate checks that a quarter is well formed.
func (q Quarter) Validate() error {
	s := string(q)
	if len(s) != 6 || s[4] != 'Q' {
		return fmt.Errorf("invalid quarter %q: expected form YYYYQn", q)
	}
	for _, r := range s[:4] {
		if r < '0' || r > '9' {
			return fmt.Errorf("invalid quarter %q: year must be numeric", q)
		}
	}
	switch s[5] {
	case '1', '2', '3', '4':
		return nil
	default:
		return fmt.Errorf("invalid quarter %q: quarter must be 1-4", q)
	}
}

// CapacityPool is a supplier's reported production capacity for one quarter.
// TotalUnits is split into ReservedUnits (booked, not yet delivered) and
// ConsumedUnits (delivered). Available capacity is what remains bookable.
type CapacityPool struct {
	ID            string    `json:"id"`
	SupplierID    string    `json:"supplier_id"`
	Quarter       Quarter   `json:"quarter"`
	TotalUnits    int64     `json:"total_units"`
	ReservedUnits int64     `json:"reserved_units"`
	ConsumedUnits int64     `json:"consumed_units"`
	CreatedAt     time.Time `json:"created_at"`
}

// Available returns the units still free to book.
func (c *CapacityPool) Available() int64 {
	return c.TotalUnits - c.ReservedUnits - c.ConsumedUnits
}

// BookingStatus is the lifecycle state of a capacity reservation.
type BookingStatus string

const (
	BookingWaitlisted BookingStatus = "waitlisted"
	BookingConfirmed  BookingStatus = "confirmed"
	BookingFulfilled  BookingStatus = "fulfilled"
	BookingCancelled  BookingStatus = "cancelled"
)

// Booking is an OEM reservation against a supplier's quarterly capacity.
type Booking struct {
	ID             string        `json:"id"`
	OEMID          string        `json:"oem_id"`
	SupplierID     string        `json:"supplier_id"`
	Quarter        Quarter       `json:"quarter"`
	Units          int64         `json:"units"`
	Status         BookingStatus `json:"status"`
	IdempotencyKey string        `json:"idempotency_key"`
	OwnerKey       string        `json:"owner_key"`
	CreatedAt      time.Time     `json:"created_at"`
	ConfirmedAt    time.Time     `json:"confirmed_at"`
	FulfilledAt    time.Time     `json:"fulfilled_at"`
	CancelledAt    time.Time     `json:"cancelled_at"`
	Deadline       time.Time     `json:"deadline"`
}

// SubsidyPool is a ring-fenced fund that multiple applicants draw from.
type SubsidyPool struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	TotalAmount     int64     `json:"total_amount"`
	ReservedAmount  int64     `json:"reserved_amount"`
	DisbursedAmount int64     `json:"disbursed_amount"`
	CreatedAt       time.Time `json:"created_at"`
}

// Available returns the amount still free to reserve.
func (p *SubsidyPool) Available() int64 {
	return p.TotalAmount - p.ReservedAmount - p.DisbursedAmount
}

// ApplicationStatus is the lifecycle state of a subsidy application. The flow
// is submit -> primary review -> secondary review -> disbursing -> disbursed ->
// filed. Rejection releases the reserved quota and lets the applicant correct
// and resubmit. A permanently failed disbursement moves the application to
// needs_review with the quota refunded.
type ApplicationStatus string

const (
	AppWaitlisted        ApplicationStatus = "waitlisted"
	AppSubmitted         ApplicationStatus = "submitted"
	AppPrimaryReviewed   ApplicationStatus = "primary_reviewed"
	AppSecondaryReviewed ApplicationStatus = "secondary_reviewed"
	AppDisbursing        ApplicationStatus = "disbursing"
	AppDisbursed         ApplicationStatus = "disbursed"
	AppFiled             ApplicationStatus = "filed"
	AppRejected          ApplicationStatus = "rejected"
	AppNeedsReview       ApplicationStatus = "needs_review"
	AppCancelled         ApplicationStatus = "cancelled"
)

// StatusChange records one transition in an application's history.
type StatusChange struct {
	From   ApplicationStatus `json:"from"`
	To     ApplicationStatus `json:"to"`
	Reason string            `json:"reason"`
	At     time.Time         `json:"at"`
}

// Application is a company's claim on a subsidy pool.
type Application struct {
	ID              string            `json:"id"`
	ApplicantID     string            `json:"applicant_id"`
	PoolID          string            `json:"pool_id"`
	Amount          int64             `json:"amount"`
	Status          ApplicationStatus `json:"status"`
	RejectionReason string            `json:"rejection_reason"`
	IdempotencyKey  string            `json:"idempotency_key"`
	History         []StatusChange    `json:"history"`
	CreatedAt       time.Time         `json:"created_at"`
	UpdatedAt       time.Time         `json:"updated_at"`
}

// JobStatus is the lifecycle state of a disbursement job.
type JobStatus string

const (
	JobPending    JobStatus = "pending"
	JobProcessing JobStatus = "processing"
	JobRetrying   JobStatus = "retrying"
	JobDone       JobStatus = "done"
	JobFailed     JobStatus = "failed"
)

// DisbursementJob tracks one attempt series to transfer funds for an
// application. It is the unit of retry and idempotency for payouts.
type DisbursementJob struct {
	ID            string    `json:"id"`
	ApplicationID string    `json:"application_id"`
	Amount        int64     `json:"amount"`
	Status        JobStatus `json:"status"`
	Attempts      int       `json:"attempts"`
	MaxRetries    int       `json:"max_retries"`
	NextAttemptAt time.Time `json:"next_attempt_at"`
	StartedAt     time.Time `json:"started_at"`
	LastError     string    `json:"last_error"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// Notification is an actionable alert produced by background processing,
// e.g. a failed disbursement or an overdue booking.
type Notification struct {
	ID        string    `json:"id"`
	Type      string    `json:"type"`
	Message   string    `json:"message"`
	RefID     string    `json:"ref_id"`
	CreatedAt time.Time `json:"created_at"`
	Read      bool      `json:"read"`
}

// DisbursementRecord is an immutable ledger entry of a successful payout.
type DisbursementRecord struct {
	ID     string    `json:"id"`
	AppID  string    `json:"app_id"`
	Amount int64     `json:"amount"`
	At     time.Time `json:"at"`
}

// Sentinel errors used across packages.
var (
	ErrNotFound          = errors.New("not found")
	ErrInvalidTransition = errors.New("invalid state transition")
	ErrInsufficient      = errors.New("insufficient quota")
	ErrAlreadyExists     = errors.New("already exists")
	ErrConflict          = errors.New("conflict")
)
