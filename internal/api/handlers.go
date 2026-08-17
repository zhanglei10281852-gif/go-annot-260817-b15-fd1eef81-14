package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"evbattery/internal/domain"
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, domain.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, domain.ErrInvalidTransition),
		errors.Is(err, domain.ErrInsufficient),
		errors.Is(err, domain.ErrAlreadyExists),
		errors.Is(err, domain.ErrConflict):
		status = http.StatusConflict
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func decodeReq[T any](w http.ResponseWriter, r *http.Request) (T, bool) {
	var v T
	if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return v, false
	}
	return v, true
}

type reasonReq struct {
	Reason string `json:"reason"`
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

type reportCapacityReq struct {
	SupplierID string `json:"supplier_id"`
	Quarter    string `json:"quarter"`
	TotalUnits int64  `json:"total_units"`
}

func (s *Server) reportCapacity(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeReq[reportCapacityReq](w, r)
	if !ok {
		return
	}
	pool, err := s.cap.ReportCapacity(req.SupplierID, domain.Quarter(req.Quarter), req.TotalUnits)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, pool)
}

func (s *Server) getCapacity(w http.ResponseWriter, r *http.Request) {
	supplierID := r.PathValue("supplierID")
	quarter := domain.Quarter(r.PathValue("quarter"))
	st, ok := s.cap.Status(supplierID, quarter)
	if !ok {
		writeError(w, fmt.Errorf("%w: capacity for %s/%s", domain.ErrNotFound, supplierID, quarter))
		return
	}
	writeJSON(w, http.StatusOK, st)
}

type bookReq struct {
	OEMID          string `json:"oem_id"`
	SupplierID     string `json:"supplier_id"`
	Quarter        string `json:"quarter"`
	Units          int64  `json:"units"`
	IdempotencyKey string `json:"idempotency_key"`
}

func (s *Server) bookCapacity(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeReq[bookReq](w, r)
	if !ok {
		return
	}
	b, err := s.cap.Book(req.OEMID, req.SupplierID, domain.Quarter(req.Quarter), req.Units, req.IdempotencyKey)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, b)
}

func (s *Server) getBooking(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	b, ok := s.cap.GetBooking(id)
	if !ok {
		writeError(w, fmt.Errorf("%w: booking %s", domain.ErrNotFound, id))
		return
	}
	writeJSON(w, http.StatusOK, b)
}

func (s *Server) cancelBooking(w http.ResponseWriter, r *http.Request) {
	if err := s.cap.Cancel(r.PathValue("id")); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cancelled"})
}

func (s *Server) fulfillBooking(w http.ResponseWriter, r *http.Request) {
	if err := s.cap.Fulfill(r.PathValue("id")); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "fulfilled"})
}

type createPoolReq struct {
	Name        string `json:"name"`
	TotalAmount int64  `json:"total_amount"`
}

func (s *Server) createPool(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeReq[createPoolReq](w, r)
	if !ok {
		return
	}
	pool, err := s.sub.CreatePool(req.Name, req.TotalAmount)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, pool)
}

func (s *Server) getPool(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ps, ok := s.sub.PoolStatus(id)
	if !ok {
		writeError(w, fmt.Errorf("%w: pool %s", domain.ErrNotFound, id))
		return
	}
	writeJSON(w, http.StatusOK, ps)
}

type submitAppReq struct {
	ApplicantID    string `json:"applicant_id"`
	PoolID         string `json:"pool_id"`
	Amount         int64  `json:"amount"`
	IdempotencyKey string `json:"idempotency_key"`
}

func (s *Server) submitApplication(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeReq[submitAppReq](w, r)
	if !ok {
		return
	}
	app, err := s.sub.Submit(req.ApplicantID, req.PoolID, req.Amount, req.IdempotencyKey)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, app)
}

func (s *Server) getApplication(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	app, ok := s.sub.GetApplication(id)
	if !ok {
		writeError(w, fmt.Errorf("%w: application %s", domain.ErrNotFound, id))
		return
	}
	writeJSON(w, http.StatusOK, app)
}

func (s *Server) primaryApprove(w http.ResponseWriter, r *http.Request) {
	if err := s.sub.PrimaryApprove(r.PathValue("id")); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "primary_reviewed"})
}

func (s *Server) primaryReject(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeReq[reasonReq](w, r)
	if !ok {
		return
	}
	if err := s.sub.PrimaryReject(r.PathValue("id"), req.Reason); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "rejected"})
}

func (s *Server) secondaryApprove(w http.ResponseWriter, r *http.Request) {
	if err := s.sub.SecondaryApprove(r.PathValue("id")); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "disbursing"})
}

func (s *Server) secondaryReject(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeReq[reasonReq](w, r)
	if !ok {
		return
	}
	if err := s.sub.SecondaryReject(r.PathValue("id"), req.Reason); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "rejected"})
}

func (s *Server) resubmit(w http.ResponseWriter, r *http.Request) {
	if err := s.sub.Resubmit(r.PathValue("id")); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "resubmitted"})
}

func (s *Server) redisburse(w http.ResponseWriter, r *http.Request) {
	if err := s.sub.Redisburse(r.PathValue("id")); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "disbursing"})
}

func (s *Server) cancelApplication(w http.ResponseWriter, r *http.Request) {
	if err := s.sub.Cancel(r.PathValue("id")); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cancelled"})
}

func (s *Server) adminDisburse(w http.ResponseWriter, r *http.Request) {
	n, err := s.disburse.ProcessOnce(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"processed": n})
}

func (s *Server) adminReconcile(w http.ResponseWriter, r *http.Request) {
	n, err := s.recon.ReconcileOnce(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"findings": n})
}

func (s *Server) listNotifications(w http.ResponseWriter, r *http.Request) {
	notes := s.sub.Notifications()
	if notes == nil {
		notes = []*domain.Notification{}
	}
	writeJSON(w, http.StatusOK, notes)
}

func (s *Server) listDisbursements(w http.ResponseWriter, r *http.Request) {
	recs := s.sub.Disbursements()
	if recs == nil {
		recs = []*domain.DisbursementRecord{}
	}
	writeJSON(w, http.StatusOK, recs)
}
