// Package subsidy implements the subsidy application workflow and the shared
// subsidy-pool allocation. Applications flow through
// submit -> primary review -> secondary review -> disbursing -> disbursed ->
// filed. Rejection at any review stage releases the reserved quota and lets the
// applicant correct and resubmit. A disbursement job retries the fund transfer
// with back-off; after exhausting retries it refunds the quota, preserves the
// application for handler review and raises a notification. Pool quota is
// reserved at submission and promoted from a first-come-first-served waitlist
// whenever quota is released, mirroring the capacity domain.
package subsidy

import (
	"fmt"
	"time"

	"evbattery/internal/domain"
	"evbattery/internal/store"
)

// Manager coordinates subsidy pools, applications and disbursement jobs.
type Manager struct {
	st         *store.Store
	now        func() time.Time
	maxRetries int
	backoff    func(attempts int) time.Duration
}

// Option configures a Manager.
type Option func(*Manager)

// WithMaxRetries sets the maximum disbursement attempts before a job fails.
func WithMaxRetries(n int) Option {
	return func(m *Manager) {
		if n > 0 {
			m.maxRetries = n
		}
	}
}

// WithBackoff sets the delay before the nth retry of a disbursement.
func WithBackoff(fn func(attempts int) time.Duration) Option {
	return func(m *Manager) {
		if fn != nil {
			m.backoff = fn
		}
	}
}

func defaultBackoff(attempts int) time.Duration {
	d := time.Duration(1<<attempts) * time.Second
	if d > time.Minute {
		d = time.Minute
	}
	return d
}

// New creates a Manager backed by st.
func New(st *store.Store, now func() time.Time, opts ...Option) *Manager {
	if now == nil {
		now = time.Now
	}
	m := &Manager{st: st, now: now, maxRetries: 3, backoff: defaultBackoff}
	for _, o := range opts {
		o(m)
	}
	return m
}

// CreatePool registers a new subsidy fund.
func (m *Manager) CreatePool(name string, total int64) (*domain.SubsidyPool, error) {
	if name == "" {
		return nil, fmt.Errorf("name is required")
	}
	if total <= 0 {
		return nil, fmt.Errorf("total_amount must be positive")
	}
	var pool *domain.SubsidyPool
	m.st.Mutate(func(d *store.Data) {
		pool = &domain.SubsidyPool{
			ID:          m.st.NextID("POOL"),
			Name:        name,
			TotalAmount: total,
			CreatedAt:   m.now(),
		}
		d.Pools[pool.ID] = pool
	})
	return pool, nil
}

// Submit lodges an application against a pool, reserving quota when available or
// queuing on the waitlist otherwise. Reusing an idempotency key returns the
// original application unchanged.
func (m *Manager) Submit(applicantID, poolID string, amount int64, idemKey string) (*domain.Application, error) {
	if applicantID == "" {
		return nil, fmt.Errorf("applicant_id is required")
	}
	if amount <= 0 {
		return nil, fmt.Errorf("amount must be positive")
	}
	if idemKey == "" {
		return nil, fmt.Errorf("idempotency_key is required")
	}
	var app *domain.Application
	var err error
	m.st.Mutate(func(d *store.Data) {
		if existingID, ok := d.AppKeys[idemKey]; ok {
			app = d.Applications[existingID]
			return
		}
		pool, ok := d.Pools[poolID]
		if !ok {
			err = fmt.Errorf("%w: pool %s", domain.ErrNotFound, poolID)
			return
		}
		now := m.now()
		app = &domain.Application{
			ID:             m.st.NextID("APP"),
			ApplicantID:    applicantID,
			PoolID:         poolID,
			Amount:         amount,
			IdempotencyKey: idemKey,
			CreatedAt:      now,
			UpdatedAt:      now,
			History:        []domain.StatusChange{},
		}
		d.Applications[app.ID] = app
		d.AppKeys[idemKey] = app.ID
		if pool.Available() >= amount {
			pool.ReservedAmount += amount
			app.Status = domain.AppSubmitted
			app.History = append(app.History, domain.StatusChange{To: domain.AppSubmitted, At: now})
		} else {
			app.Status = domain.AppWaitlisted
			d.AppWaitlist[poolID] = append(d.AppWaitlist[poolID], app.ID)
			app.History = append(app.History, domain.StatusChange{To: domain.AppWaitlisted, At: now})
		}
	})
	return app, err
}

// PrimaryApprove advances an application from submitted to primary_reviewed.
func (m *Manager) PrimaryApprove(appID string) error {
	return m.advance(appID, []domain.ApplicationStatus{domain.AppSubmitted}, domain.AppPrimaryReviewed, "")
}

// SecondaryApprove advances an application from primary_reviewed to disbursing
// and creates (or resets) its disbursement job.
func (m *Manager) SecondaryApprove(appID string) error {
	var err error
	m.st.Mutate(func(d *store.Data) {
		app, ok := d.Applications[appID]
		if !ok {
			err = fmt.Errorf("%w: application %s", domain.ErrNotFound, appID)
			return
		}
		if app.Status != domain.AppPrimaryReviewed {
			err = fmt.Errorf("%w: secondary approve requires primary_reviewed, got %s", domain.ErrInvalidTransition, app.Status)
			return
		}
		now := m.now()
		app.History = append(app.History, domain.StatusChange{From: app.Status, To: domain.AppDisbursing, At: now})
		app.Status = domain.AppDisbursing
		app.UpdatedAt = now
		if job, exists := d.Jobs[appID]; exists {
			job.Status = domain.JobPending
			job.Attempts = 0
			job.MaxRetries = m.maxRetries
			job.NextAttemptAt = now
			job.LastError = ""
			job.UpdatedAt = now
		} else {
			d.Jobs[appID] = &domain.DisbursementJob{
				ID:            m.st.NextID("JOB"),
				ApplicationID: appID,
				Amount:        app.Amount,
				Status:        domain.JobPending,
				MaxRetries:    m.maxRetries,
				NextAttemptAt: now,
				CreatedAt:     now,
				UpdatedAt:     now,
			}
		}
	})
	return err
}

// PrimaryReject rejects an application at primary review, releasing its quota.
func (m *Manager) PrimaryReject(appID, reason string) error {
	return m.reject(appID, reason, []domain.ApplicationStatus{domain.AppSubmitted})
}

// SecondaryReject rejects an application at secondary review, releasing quota.
func (m *Manager) SecondaryReject(appID, reason string) error {
	return m.reject(appID, reason, []domain.ApplicationStatus{domain.AppPrimaryReviewed})
}

func (m *Manager) reject(appID, reason string, allowedFrom []domain.ApplicationStatus) error {
	if reason == "" {
		return fmt.Errorf("rejection reason is required")
	}
	var poolID string
	var needWaitlist bool
	var err error
	m.st.Mutate(func(d *store.Data) {
		app, ok := d.Applications[appID]
		if !ok {
			err = fmt.Errorf("%w: application %s", domain.ErrNotFound, appID)
			return
		}
		if !contains(allowedFrom, app.Status) {
			err = fmt.Errorf("%w: cannot reject from %s", domain.ErrInvalidTransition, app.Status)
			return
		}
		now := m.now()
		pool := d.Pools[app.PoolID]
		if pool != nil {
			pool.ReservedAmount -= app.Amount
			poolID = app.PoolID
			needWaitlist = true
		}
		app.History = append(app.History, domain.StatusChange{From: app.Status, To: domain.AppRejected, Reason: reason, At: now})
		app.Status = domain.AppRejected
		app.RejectionReason = reason
		app.UpdatedAt = now
	})
	if err != nil {
		return err
	}
	if needWaitlist {
		m.processWaitlist(poolID)
	}
	return nil
}

// Resubmit moves a rejected application back into the pipeline, re-reserving
// quota (or re-queuing if the pool is exhausted).
func (m *Manager) Resubmit(appID string) error {
	var err error
	m.st.Mutate(func(d *store.Data) {
		app, ok := d.Applications[appID]
		if !ok {
			err = fmt.Errorf("%w: application %s", domain.ErrNotFound, appID)
			return
		}
		if app.Status != domain.AppRejected {
			err = fmt.Errorf("%w: resubmit requires rejected, got %s", domain.ErrInvalidTransition, app.Status)
			return
		}
		pool := d.Pools[app.PoolID]
		if pool == nil {
			err = fmt.Errorf("%w: pool %s", domain.ErrNotFound, app.PoolID)
			return
		}
		now := m.now()
		app.RejectionReason = ""
		if pool.Available() >= app.Amount {
			pool.ReservedAmount += app.Amount
			app.History = append(app.History, domain.StatusChange{From: app.Status, To: domain.AppSubmitted, At: now})
			app.Status = domain.AppSubmitted
		} else {
			app.History = append(app.History, domain.StatusChange{From: app.Status, To: domain.AppWaitlisted, At: now})
			app.Status = domain.AppWaitlisted
			d.AppWaitlist[app.PoolID] = append(d.AppWaitlist[app.PoolID], app.ID)
		}
		app.UpdatedAt = now
	})
	return err
}

// Redisburse moves a needs_review application back to disbursing, re-reserving
// quota and resetting its job. It errors if the pool can no longer cover the
// amount; the handler may then cancel or wait.
func (m *Manager) Redisburse(appID string) error {
	var err error
	m.st.Mutate(func(d *store.Data) {
		app, ok := d.Applications[appID]
		if !ok {
			err = fmt.Errorf("%w: application %s", domain.ErrNotFound, appID)
			return
		}
		if app.Status != domain.AppNeedsReview {
			err = fmt.Errorf("%w: redisburse requires needs_review, got %s", domain.ErrInvalidTransition, app.Status)
			return
		}
		pool := d.Pools[app.PoolID]
		if pool == nil {
			err = fmt.Errorf("%w: pool %s", domain.ErrNotFound, app.PoolID)
			return
		}
		if pool.Available() < app.Amount {
			err = fmt.Errorf("%w: insufficient pool quota to re-disburse", domain.ErrInsufficient)
			return
		}
		now := m.now()
		pool.ReservedAmount += app.Amount
		app.History = append(app.History, domain.StatusChange{From: app.Status, To: domain.AppDisbursing, At: now})
		app.Status = domain.AppDisbursing
		app.UpdatedAt = now
		if job, exists := d.Jobs[appID]; exists {
			job.Status = domain.JobPending
			job.Attempts = 0
			job.NextAttemptAt = now
			job.LastError = ""
			job.UpdatedAt = now
		} else {
			d.Jobs[appID] = &domain.DisbursementJob{
				ID: m.st.NextID("JOB"), ApplicationID: appID, Amount: app.Amount,
				Status: domain.JobPending, MaxRetries: m.maxRetries, NextAttemptAt: now,
				CreatedAt: now, UpdatedAt: now,
			}
		}
	})
	return err
}

// Cancel releases any reserved quota for an application and tears down its job.
func (m *Manager) Cancel(appID string) error {
	var poolID string
	var needWaitlist bool
	var err error
	m.st.Mutate(func(d *store.Data) {
		app, ok := d.Applications[appID]
		if !ok {
			err = fmt.Errorf("%w: application %s", domain.ErrNotFound, appID)
			return
		}
		now := m.now()
		switch app.Status {
		case domain.AppSubmitted, domain.AppPrimaryReviewed, domain.AppSecondaryReviewed, domain.AppDisbursing:
			pool := d.Pools[app.PoolID]
			if pool != nil {
				pool.ReservedAmount -= app.Amount
				poolID = app.PoolID
				needWaitlist = true
			}
			app.History = append(app.History, domain.StatusChange{From: app.Status, To: domain.AppCancelled, At: now})
			app.Status = domain.AppCancelled
			app.UpdatedAt = now
			if job, exists := d.Jobs[appID]; exists && job.Status != domain.JobDone && job.Status != domain.JobFailed {
				job.Status = domain.JobFailed
				job.LastError = "application cancelled"
				job.UpdatedAt = now
			}
		case domain.AppWaitlisted:
			list := d.AppWaitlist[app.PoolID]
			for i, id := range list {
				if id == appID {
					d.AppWaitlist[app.PoolID] = append(list[:i], list[i+1:]...)
					break
				}
			}
			app.History = append(app.History, domain.StatusChange{From: app.Status, To: domain.AppCancelled, At: now})
			app.Status = domain.AppCancelled
			app.UpdatedAt = now
		case domain.AppRejected, domain.AppNeedsReview:
			app.History = append(app.History, domain.StatusChange{From: app.Status, To: domain.AppCancelled, At: now})
			app.Status = domain.AppCancelled
			app.UpdatedAt = now
		default:
			err = fmt.Errorf("%w: cannot cancel application in status %s", domain.ErrInvalidTransition, app.Status)
		}
	})
	if err != nil {
		return err
	}
	if needWaitlist {
		m.processWaitlist(poolID)
	}
	return nil
}

// MarkFiled moves a disbursed application to filed, consuming its reserved
// quota. Called by the reconciler after confirming fund arrival.
func (m *Manager) MarkFiled(appID string) error {
	var err error
	m.st.Mutate(func(d *store.Data) {
		app, ok := d.Applications[appID]
		if !ok {
			err = fmt.Errorf("%w: application %s", domain.ErrNotFound, appID)
			return
		}
		if app.Status != domain.AppDisbursed {
			err = fmt.Errorf("%w: file requires disbursed, got %s", domain.ErrInvalidTransition, app.Status)
			return
		}
		now := m.now()
		pool := d.Pools[app.PoolID]
		if pool != nil {
			pool.ReservedAmount -= app.Amount
			pool.DisbursedAmount += app.Amount
		}
		app.History = append(app.History, domain.StatusChange{From: app.Status, To: domain.AppFiled, At: now})
		app.Status = domain.AppFiled
		app.UpdatedAt = now
	})
	return err
}

func (m *Manager) advance(appID string, from []domain.ApplicationStatus, to domain.ApplicationStatus, reason string) error {
	var err error
	m.st.Mutate(func(d *store.Data) {
		app, ok := d.Applications[appID]
		if !ok {
			err = fmt.Errorf("%w: application %s", domain.ErrNotFound, appID)
			return
		}
		if !contains(from, app.Status) {
			err = fmt.Errorf("%w: %s -> %s", domain.ErrInvalidTransition, app.Status, to)
			return
		}
		now := m.now()
		app.History = append(app.History, domain.StatusChange{From: app.Status, To: to, Reason: reason, At: now})
		app.Status = to
		app.UpdatedAt = now
	})
	return err
}

// processWaitlist promotes waitlisted applications in FIFO order while quota
// permits, with strict head-of-line blocking.
func (m *Manager) processWaitlist(poolID string) {
	m.st.Mutate(func(d *store.Data) {
		pool, ok := d.Pools[poolID]
		if !ok {
			return
		}
		list := d.AppWaitlist[poolID]
		for len(list) > 0 && pool.Available() > 0 {
			headID := list[0]
			head := d.Applications[headID]
			if head == nil || head.Status != domain.AppWaitlisted {
				list = list[1:]
				continue
			}
			if pool.Available() >= head.Amount {
				pool.ReservedAmount += head.Amount
				now := m.now()
				head.Status = domain.AppSubmitted
				head.UpdatedAt = now
				head.History = append(head.History, domain.StatusChange{From: domain.AppWaitlisted, To: domain.AppSubmitted, At: now})
				list = list[1:]
			} else {
				break
			}
		}
		d.AppWaitlist[poolID] = list
	})
}

// DueJobs returns application IDs whose disbursement job is due (pending or
// retrying past NextAttemptAt) or stuck in processing past staleAfter.
func (m *Manager) DueJobs(staleAfter time.Duration) []string {
	now := m.now()
	var out []string
	m.st.View(func(d *store.Data) {
		for appID, j := range d.Jobs {
			switch j.Status {
			case domain.JobPending, domain.JobRetrying:
				if !now.Before(j.NextAttemptAt) {
					out = append(out, appID)
				}
			case domain.JobProcessing:
				if !j.StartedAt.IsZero() && now.Sub(j.StartedAt) > staleAfter {
					out = append(out, appID)
				}
			}
		}
	})
	return out
}

// StartAttempt marks a due or stale job as processing and returns a snapshot of
// it. It returns (nil, nil) if the job is not startable.
func (m *Manager) StartAttempt(appID string, staleAfter time.Duration) (*domain.DisbursementJob, error) {
	var job *domain.DisbursementJob
	m.st.Mutate(func(d *store.Data) {
		j, ok := d.Jobs[appID]
		if !ok {
			return
		}
		now := m.now()
		switch j.Status {
		case domain.JobDone, domain.JobFailed:
			return
		case domain.JobProcessing:
			if j.StartedAt.IsZero() || now.Sub(j.StartedAt) <= staleAfter {
				return
			}
		case domain.JobPending, domain.JobRetrying:
			if now.Before(j.NextAttemptAt) {
				return
			}
		}
		j.Status = domain.JobProcessing
		j.StartedAt = now
		j.UpdatedAt = now
		job = j
	})
	if job == nil {
		return nil, nil
	}
	cp := *job
	return &cp, nil
}

// FinishAttempt records the outcome of a transfer attempt. On success the job is
// done and the application becomes disbursed. On failure the job either retries
// with back-off or, once retries are exhausted, fails: the quota is refunded,
// the application moves to needs_review and a notification is raised. A stale
// attempt (job no longer processing) is a no-op.
func (m *Manager) FinishAttempt(appID string, transferErr error) error {
	var poolID string
	var needWaitlist bool
	var err error
	m.st.Mutate(func(d *store.Data) {
		app, ok := d.Applications[appID]
		if !ok {
			err = fmt.Errorf("%w: application %s", domain.ErrNotFound, appID)
			return
		}
		j, ok := d.Jobs[appID]
		if !ok {
			err = fmt.Errorf("%w: job for %s", domain.ErrNotFound, appID)
			return
		}
		if j.Status != domain.JobProcessing {
			return
		}
		now := m.now()
		j.UpdatedAt = now
		if transferErr == nil {
			j.Status = domain.JobDone
			if app.Status == domain.AppDisbursing {
				app.History = append(app.History, domain.StatusChange{From: app.Status, To: domain.AppDisbursed, At: now})
				app.Status = domain.AppDisbursed
				app.UpdatedAt = now
			}
			d.Disbursements = append(d.Disbursements, &domain.DisbursementRecord{
				ID: m.st.NextID("DISB"), AppID: appID, Amount: j.Amount, At: now,
			})
			return
		}
		j.Attempts++
		j.LastError = transferErr.Error()
		if j.Attempts >= j.MaxRetries {
			j.Status = domain.JobFailed
			if app.Status == domain.AppDisbursing {
				pool := d.Pools[app.PoolID]
				if pool != nil {
					pool.ReservedAmount -= app.Amount
					poolID = app.PoolID
					needWaitlist = true
				}
				app.History = append(app.History, domain.StatusChange{From: app.Status, To: domain.AppNeedsReview, Reason: transferErr.Error(), At: now})
				app.Status = domain.AppNeedsReview
				app.UpdatedAt = now
				d.Notifications = append(d.Notifications, &domain.Notification{
					ID:        m.st.NextID("NTF"),
					Type:      "disbursement_failed",
					Message:   fmt.Sprintf("disbursement for application %s failed after %d attempts: %s", appID, j.Attempts, transferErr),
					RefID:     appID,
					CreatedAt: now,
				})
			}
		} else {
			j.Status = domain.JobRetrying
			j.NextAttemptAt = now.Add(m.backoff(j.Attempts))
		}
	})
	if err != nil {
		return err
	}
	if needWaitlist {
		m.processWaitlist(poolID)
	}
	return nil
}

// DisbursedApplications returns IDs of applications awaiting filing.
func (m *Manager) DisbursedApplications() []string {
	var out []string
	m.st.View(func(d *store.Data) {
		for id, app := range d.Applications {
			if app.Status == domain.AppDisbursed {
				out = append(out, id)
			}
		}
	})
	return out
}

// GetApplication returns a copy of an application, including its history.
func (m *Manager) GetApplication(id string) (*domain.Application, bool) {
	var app *domain.Application
	var ok bool
	m.st.View(func(d *store.Data) {
		app, ok = d.Applications[id]
	})
	if app == nil {
		return nil, false
	}
	cp := *app
	cp.History = append([]domain.StatusChange(nil), app.History...)
	return &cp, ok
}

// PoolStatus is a read snapshot of a subsidy pool.
type PoolStatus struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	TotalAmount     int64  `json:"total_amount"`
	ReservedAmount  int64  `json:"reserved_amount"`
	DisbursedAmount int64  `json:"disbursed_amount"`
	Available       int64  `json:"available"`
	WaitlistLen     int    `json:"waitlist_len"`
}

// PoolStatus returns a snapshot of a pool.
func (m *Manager) PoolStatus(poolID string) (PoolStatus, bool) {
	var ps PoolStatus
	var ok bool
	m.st.View(func(d *store.Data) {
		pool, found := d.Pools[poolID]
		if !found {
			return
		}
		ok = true
		ps = PoolStatus{
			ID:              pool.ID,
			Name:            pool.Name,
			TotalAmount:     pool.TotalAmount,
			ReservedAmount:  pool.ReservedAmount,
			DisbursedAmount: pool.DisbursedAmount,
			Available:       pool.Available(),
			WaitlistLen:     len(d.AppWaitlist[poolID]),
		}
	})
	return ps, ok
}

// Notifications returns copies of all notifications.
func (m *Manager) Notifications() []*domain.Notification {
	var out []*domain.Notification
	m.st.View(func(d *store.Data) {
		for _, n := range d.Notifications {
			cp := *n
			out = append(out, &cp)
		}
	})
	return out
}

// Disbursements returns copies of all disbursement ledger entries.
func (m *Manager) Disbursements() []*domain.DisbursementRecord {
	var out []*domain.DisbursementRecord
	m.st.View(func(d *store.Data) {
		for _, r := range d.Disbursements {
			cp := *r
			out = append(out, &cp)
		}
	})
	return out
}

func contains(s []domain.ApplicationStatus, v domain.ApplicationStatus) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
