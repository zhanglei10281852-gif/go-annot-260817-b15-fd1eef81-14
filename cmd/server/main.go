// Command evbattery runs the HTTP backend for the EV battery capacity and
// subsidy collaboration platform. It wires the store, domain managers and
// background workers, serves HTTP on port 57548 by default, and shuts down
// cleanly on SIGINT/SIGTERM.
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "time/tzdata"

	"evbattery/internal/api"
	"evbattery/internal/capacity"
	"evbattery/internal/store"
	"evbattery/internal/subsidy"
	"evbattery/internal/worker"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds | log.LUTC)

	addr := getenv("EVBATTERY_ADDR", ":57548")
	snapshotPath := os.Getenv("EVBATTERY_SNAPSHOT_PATH")
	disburseInterval := getenvDur("EVBATTERY_DISBURSE_INTERVAL", 2*time.Second)
	reconcileInterval := getenvDur("EVBATTERY_RECONCILE_INTERVAL", 10*time.Second)

	st := store.New()
	if snapshotPath != "" {
		if err := st.Load(snapshotPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("warning: load snapshot: %v", err)
		}
	}

	now := time.Now
	capMgr := capacity.New(st, now)
	subMgr := subsidy.New(st, now)
	disburse := worker.NewDisbursementProcessor(subMgr, worker.LedgerTransfer, 2*time.Minute)
	recon := worker.NewReconciler(st, subMgr, capMgr, now)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go worker.RunDisbursementLoop(ctx, disburse, disburseInterval)
	go worker.RunReconcileLoop(ctx, recon, reconcileInterval)
	if snapshotPath != "" {
		go worker.RunSnapshotLoop(ctx, func() error { return st.Save(snapshotPath) }, 15*time.Second)
	}

	srv := api.NewServer(capMgr, subMgr, disburse, recon)
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.Routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		log.Printf("evbattery platform listening on %s", addr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http server: %v", err)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
	log.Printf("shutdown signal received")

	cancel()
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutCancel()
	if err := httpSrv.Shutdown(shutCtx); err != nil {
		log.Printf("http shutdown: %v", err)
	}
	if snapshotPath != "" {
		if err := st.Save(snapshotPath); err != nil {
			log.Printf("save snapshot: %v", err)
		}
	}
	log.Printf("shutdown complete")
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func getenvDur(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}
