package service

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
)

type concurrencySettings struct {
	Capacity        int  `json:"capacity"`
	DefaultCapacity int  `json:"default_capacity"`
	Configured      bool `json:"configured"`
}

func (s *Service) concurrency() (concurrencySettings, error) {
	out := concurrencySettings{Capacity: s.opts.Concurrency, DefaultCapacity: s.opts.Concurrency}
	var value int
	err := s.db.QueryRow(`SELECT capacity FROM concurrency_settings WHERE id=1`).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.Capacity = value
	out.Configured = true
	return out, nil
}
func (s *Service) getConcurrencySettings(w http.ResponseWriter, r *http.Request) {
	v, err := s.concurrency()
	if err != nil {
		http.Error(w, "settings unavailable", 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
func (s *Service) setConcurrencySettings(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil || len(r.PostForm["capacity"]) != 1 {
		http.Error(w, "invalid capacity", 400)
		return
	}
	n, err := strconv.Atoi(r.PostForm.Get("capacity"))
	if err != nil || n < 0 || n > 32 {
		http.Error(w, "capacity must be 0–32", 400)
		return
	}
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if n == 0 {
		_, err = s.db.Exec(`DELETE FROM concurrency_settings WHERE id=1`)
	} else {
		_, err = s.db.Exec(`INSERT INTO concurrency_settings(id,capacity) VALUES(1,?) ON CONFLICT(id) DO UPDATE SET capacity=excluded.capacity`, n)
	}
	if err != nil {
		http.Error(w, "cannot save settings", 500)
		return
	}
	s.signal()
	s.getConcurrencySettings(w, r)
}
