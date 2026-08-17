package worker

import (
	"context"
	"fmt"
	"time"

	"evbattery/internal/capacity"
	"evbattery/internal/domain"
	"evbattery/internal/store"
	"evbattery/internal/subsidy"
)

// Reconciler performs periodic consistency checks: it files disbursed
// applications (confirming funds arrived and recording them), flags overdue
// confirmed bookings, and surfaces the findings as notifications.
type Reconciler struct {
	st  *store.Store
	sub *subsidy.Manager
	cap *capacity.Manager
	now func() time.Time
}

// NewReconciler creates a Reconciler.
func NewReconciler(st *store.Store, sub *subsidy.Manager, cap *capacity.Manager, now func() time.Time) *Reconciler {
	if now == nil {
		now = time.Now
	}
	return &Reconciler{st: st, sub: sub, cap: cap, now: now}
}

// ReconcileOnce runs a single reconciliation pass and returns the number of
// findings acted upon.
func (r *Reconciler) ReconcileOnce(ctx context.Context) (int, error) {
	findings := 0

	for _, appID := range r.sub.DisbursedApplications() {
		if err := r.sub.MarkFiled(appID); err != nil {
			return findings, err
		}
		findings++
		if ctx.Err() != nil {
			return findings, ctx.Err()
		}
	}

	for _, b := range r.cap.OverdueBookings() {
		r.addNotification(b.ID, "overdue_booking",
			fmt.Sprintf("booking %s from OEM %s for %d units is overdue for fulfilment", b.ID, b.OEMID, b.Units))
		findings++
	}
	return findings, nil
}

// addNotification records a notification, deduplicating by ref+type.
func (r *Reconciler) addNotification(refID, typ, msg string) {
	r.st.Mutate(func(d *store.Data) {
		for _, n := range d.Notifications {
			if n.RefID == refID && n.Type == typ {
				return
			}
		}
		d.Notifications = append(d.Notifications, &domain.Notification{
			ID:        r.st.NextID("NTF"),
			Type:      typ,
			Message:   msg,
			RefID:     refID,
			CreatedAt: r.now(),
		})
	})
}
