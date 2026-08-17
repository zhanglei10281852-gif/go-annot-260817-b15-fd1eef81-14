// Package api exposes the platform over HTTP. It wires requests to the
// capacity and subsidy managers and to the background workers' on-demand
// entry points, returning JSON.
package api

import (
	"net/http"

	"evbattery/internal/capacity"
	"evbattery/internal/subsidy"
	"evbattery/internal/worker"
)

// Server holds the collaborators needed to serve requests.
type Server struct {
	cap      *capacity.Manager
	sub      *subsidy.Manager
	disburse *worker.DisbursementProcessor
	recon    *worker.Reconciler
}

// NewServer creates a Server.
func NewServer(cap *capacity.Manager, sub *subsidy.Manager, disburse *worker.DisbursementProcessor, recon *worker.Reconciler) *Server {
	return &Server{cap: cap, sub: sub, disburse: disburse, recon: recon}
}

// Routes returns the HTTP handler with all endpoints registered.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", s.healthz)

	mux.HandleFunc("POST /api/capacities", s.reportCapacity)
	mux.HandleFunc("GET /api/capacities/{supplierID}/{quarter}", s.getCapacity)

	mux.HandleFunc("POST /api/bookings", s.bookCapacity)
	mux.HandleFunc("GET /api/bookings/{id}", s.getBooking)
	mux.HandleFunc("POST /api/bookings/{id}/cancel", s.cancelBooking)
	mux.HandleFunc("POST /api/bookings/{id}/fulfill", s.fulfillBooking)

	mux.HandleFunc("POST /api/pools", s.createPool)
	mux.HandleFunc("GET /api/pools/{id}", s.getPool)

	mux.HandleFunc("POST /api/applications", s.submitApplication)
	mux.HandleFunc("GET /api/applications/{id}", s.getApplication)
	mux.HandleFunc("POST /api/applications/{id}/primary/approve", s.primaryApprove)
	mux.HandleFunc("POST /api/applications/{id}/primary/reject", s.primaryReject)
	mux.HandleFunc("POST /api/applications/{id}/secondary/approve", s.secondaryApprove)
	mux.HandleFunc("POST /api/applications/{id}/secondary/reject", s.secondaryReject)
	mux.HandleFunc("POST /api/applications/{id}/resubmit", s.resubmit)
	mux.HandleFunc("POST /api/applications/{id}/redisburse", s.redisburse)
	mux.HandleFunc("POST /api/applications/{id}/cancel", s.cancelApplication)

	mux.HandleFunc("POST /api/admin/disburse", s.adminDisburse)
	mux.HandleFunc("POST /api/admin/reconcile", s.adminReconcile)
	mux.HandleFunc("GET /api/notifications", s.listNotifications)
	mux.HandleFunc("GET /api/disbursements", s.listDisbursements)
	return mux
}
