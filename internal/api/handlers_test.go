package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"evbattery/internal/capacity"
	"evbattery/internal/domain"
	"evbattery/internal/store"
	"evbattery/internal/subsidy"
	"evbattery/internal/worker"
)

func newTestServer(t *testing.T) (*Server, *subsidy.Manager, *capacity.Manager) {
	t.Helper()
	st := store.New()
	now := time.Now
	capMgr := capacity.New(st, now)
	subMgr := subsidy.New(st, now,
		subsidy.WithBackoff(func(int) time.Duration { return 0 }),
		subsidy.WithMaxRetries(3),
	)
	disb := worker.NewDisbursementProcessor(subMgr, func(context.Context, string, int64) error { return nil }, time.Minute)
	recon := worker.NewReconciler(st, subMgr, capMgr, now)
	return NewServer(capMgr, subMgr, disb, recon), subMgr, capMgr
}

// do issues a request. A nil body posts nothing; an io.Reader or []byte is sent
// verbatim; anything else is JSON-encoded.
func do(t *testing.T, h http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	switch b := body.(type) {
	case nil:
		r = httptest.NewRequest(method, path, nil)
	case []byte:
		r = httptest.NewRequest(method, path, bytes.NewReader(b))
	case io.Reader:
		r = httptest.NewRequest(method, path, b)
	default:
		buf, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		r = httptest.NewRequest(method, path, bytes.NewReader(buf))
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestAPI_BookAndQuery(t *testing.T) {
	srv, _, capMgr := newTestServer(t)
	h := srv.Routes()
	capMgr.ReportCapacity("SUP-A", "2026Q3", 1000)

	w := do(t, h, "POST", "/api/bookings", map[string]any{
		"oem_id": "OEM-1", "supplier_id": "SUP-A", "quarter": "2026Q3",
		"units": 300, "idempotency_key": "k1",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	var b domain.Booking
	json.Unmarshal(w.Body.Bytes(), &b)
	if b.Status != domain.BookingConfirmed {
		t.Fatalf("expected confirmed, got %s", b.Status)
	}

	w = do(t, h, "GET", "/api/capacities/SUP-A/2026Q3", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var st capacity.CapacityStatus
	json.Unmarshal(w.Body.Bytes(), &st)
	if st.Available != 700 {
		t.Fatalf("expected available=700, got %d", st.Available)
	}

	w = do(t, h, "GET", "/api/bookings/"+b.ID, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	// cancel releases capacity
	w = do(t, h, "POST", "/api/bookings/"+b.ID+"/cancel", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 cancel, got %d: %s", w.Code, w.Body)
	}
	w = do(t, h, "GET", "/api/capacities/SUP-A/2026Q3", nil)
	json.Unmarshal(w.Body.Bytes(), &st)
	if st.Available != 1000 {
		t.Fatalf("expected available=1000 after cancel, got %d", st.Available)
	}

	// not found -> 404
	w = do(t, h, "GET", "/api/bookings/nope", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
	// invalid JSON body -> 400
	w = do(t, h, "POST", "/api/bookings", []byte("not json"))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on bad body, got %d", w.Code)
	}
}

func TestAPI_ApplicationWorkflow(t *testing.T) {
	srv, subMgr, _ := newTestServer(t)
	h := srv.Routes()

	w := do(t, h, "POST", "/api/pools", map[string]any{"name": "Green Fund", "total_amount": 1000000})
	if w.Code != http.StatusCreated {
		t.Fatalf("create pool: %d %s", w.Code, w.Body)
	}
	var pool domain.SubsidyPool
	json.Unmarshal(w.Body.Bytes(), &pool)

	w = do(t, h, "POST", "/api/applications", map[string]any{
		"applicant_id": "OEM-1", "pool_id": pool.ID, "amount": 100000, "idempotency_key": "k1",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("submit: %d %s", w.Code, w.Body)
	}
	var app domain.Application
	json.Unmarshal(w.Body.Bytes(), &app)

	for _, step := range []string{"primary/approve", "secondary/approve"} {
		w = do(t, h, "POST", "/api/applications/"+app.ID+"/"+step, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", step, w.Code, w.Body)
		}
	}

	w = do(t, h, "POST", "/api/admin/disburse", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("disburse: %d %s", w.Code, w.Body)
	}
	w = do(t, h, "POST", "/api/admin/reconcile", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("reconcile: %d %s", w.Code, w.Body)
	}
	a, _ := subMgr.GetApplication(app.ID)
	if a.Status != domain.AppFiled {
		t.Fatalf("expected filed, got %s", a.Status)
	}

	// invalid transition returns 409
	w = do(t, h, "POST", "/api/applications/"+app.ID+"/primary/approve", nil)
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 on invalid transition, got %d", w.Code)
	}
}

func TestAPI_ConcurrentBookingsNoOverbook(t *testing.T) {
	srv, _, capMgr := newTestServer(t)
	h := srv.Routes()
	capMgr.ReportCapacity("SUP-A", "2026Q3", 1000)

	const n = 50
	var wg sync.WaitGroup
	wg.Add(n)
	codes := make([]int, n)
	for i := 0; i < n; i++ {
		i := i
		go func() {
			defer wg.Done()
			w := do(t, h, "POST", "/api/bookings", map[string]any{
				"oem_id": "OEM", "supplier_id": "SUP-A", "quarter": "2026Q3",
				"units": 25, "idempotency_key": fmt.Sprintf("k-%d", i),
			})
			codes[i] = w.Code
		}()
	}
	wg.Wait()

	for i, c := range codes {
		if c != http.StatusCreated {
			t.Fatalf("booking %d returned %d", i, c)
		}
	}
	w := do(t, h, "GET", "/api/capacities/SUP-A/2026Q3", nil)
	var st capacity.CapacityStatus
	json.Unmarshal(w.Body.Bytes(), &st)
	if st.ReservedUnits != 1000 {
		t.Fatalf("expected reserved=1000, got %d", st.ReservedUnits)
	}
	if st.Available != 0 {
		t.Fatalf("expected available=0, got %d", st.Available)
	}
	if st.WaitlistLen != 10 {
		t.Fatalf("expected waitlist=10, got %d", st.WaitlistLen)
	}
}
