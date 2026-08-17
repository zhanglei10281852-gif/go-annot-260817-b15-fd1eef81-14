package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"evbattery/internal/domain"
)

type snapshot struct {
	Seq  int64 `json:"seq"`
	Data Data  `json:"data"`
}

// Save writes the current state to path atomically (temp file + rename). The
// parent directory is created if missing.
func (s *Store) Save(path string) error {
	s.mu.RLock()
	seq := s.seq.Load()
	copy, err := deepCopy(s.data)
	s.mu.RUnlock()
	if err != nil {
		return fmt.Errorf("snapshot copy: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create snapshot dir: %w", err)
	}
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("create snapshot file: %w", err)
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(snapshot{Seq: seq, Data: copy}); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("encode snapshot: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("close snapshot: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("rename snapshot: %w", err)
	}
	return nil
}

// Load replaces the in-memory state from a JSON file written by Save. A missing
// file is returned as an os.ErrNotExist error so callers can distinguish it.
func (s *Store) Load(path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var snap snapshot
	if err := json.Unmarshal(b, &snap); err != nil {
		return fmt.Errorf("decode snapshot: %w", err)
	}
	normalize(&snap.Data)
	s.mu.Lock()
	s.data = snap.Data
	s.seq.Store(snap.Seq)
	s.mu.Unlock()
	return nil
}

// deepCopy returns an independent copy of d via JSON round-trip.
func deepCopy(d Data) (Data, error) {
	b, err := json.Marshal(d)
	if err != nil {
		return Data{}, err
	}
	var out Data
	if err := json.Unmarshal(b, &out); err != nil {
		return Data{}, err
	}
	normalize(&out)
	return out, nil
}

// normalize ensures no map is nil, preventing assignment-to-nil panics after a
// restore from JSON.
func normalize(d *Data) {
	if d.Capacities == nil {
		d.Capacities = map[string]*domain.CapacityPool{}
	}
	if d.CapacityIndex == nil {
		d.CapacityIndex = map[string]string{}
	}
	if d.Bookings == nil {
		d.Bookings = map[string]*domain.Booking{}
	}
	if d.CapWaitlist == nil {
		d.CapWaitlist = map[string][]string{}
	}
	if d.Pools == nil {
		d.Pools = map[string]*domain.SubsidyPool{}
	}
	if d.Applications == nil {
		d.Applications = map[string]*domain.Application{}
	}
	if d.AppWaitlist == nil {
		d.AppWaitlist = map[string][]string{}
	}
	if d.Jobs == nil {
		d.Jobs = map[string]*domain.DisbursementJob{}
	}
	if d.BookingKeys == nil {
		d.BookingKeys = map[string]string{}
	}
	if d.AppKeys == nil {
		d.AppKeys = map[string]string{}
	}
}
