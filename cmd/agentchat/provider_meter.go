package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

type claudeMeter struct {
	path      string
	salt      []byte
	mu        sync.Mutex
	binding   string
	receipts  map[string]meterReceipt
	authSeen  bool
	notBefore time.Time
}

type meterReceipt struct {
	Salt    string
	Account string
	Bucket  string
	At      time.Time
	Reset   time.Time
	UsedPct *float64
	Blocked bool
}

func openClaudeMeter(data string) *claudeMeter {
	m := &claudeMeter{path: filepath.Join(data, "claude-allowance.json"), receipts: make(map[string]meterReceipt)}
	var disk struct {
		meterReceipt
		Receipts []meterReceipt
	}
	if file, err := os.OpenFile(m.path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0); err == nil {
		if info, err := file.Stat(); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0077 == 0 && info.Size() <= 4096 {
			if blob, err := io.ReadAll(io.LimitReader(file, 4097)); err == nil {
				_ = json.Unmarshal(blob, &disk)
			}
		}
		_ = file.Close()
	}
	m.salt, _ = hex.DecodeString(disk.Salt)
	if len(m.salt) != 32 {
		m.salt = make([]byte, 32)
		if _, err := rand.Read(m.salt); err != nil {
			m.salt = nil
		}
	} else {
		for _, receipt := range append(disk.Receipts, disk.meterReceipt) {
			if receipt.isAccountWide() && receipt.At.After(m.receipts[receipt.Bucket].At) {
				m.receipts[receipt.Bucket] = receipt
			}
		}
	}
	return m
}

// Observe the signed-in account without exposing or persisting identity
// fields. An API-key or otherwise unidentified login cannot replay a meter.
func (m *claudeMeter) authenticate(ctx context.Context, executable string) (bool, error) {
	raw, runErr := exec.CommandContext(ctx, executable, "auth", "status", "--json").Output()
	var auth struct {
		LoggedIn                                       *bool
		AuthMethod, Email, OrgID, OrgUUID, AccountUUID string
	}
	if json.Unmarshal(raw, &auth) != nil || auth.LoggedIn == nil {
		m.setBinding("")
		return false, errors.New("Claude authentication status unavailable")
	}
	if runErr != nil && *auth.LoggedIn {
		m.setBinding("")
		return false, errors.New("Claude authentication status unavailable")
	}
	var binding string
	org := auth.OrgID
	if org == "" {
		org = auth.OrgUUID
	}
	account := auth.AccountUUID
	if account == "" && org != "" {
		account = strings.ToLower(strings.TrimSpace(auth.Email))
	}
	if *auth.LoggedIn && auth.AuthMethod == "claude.ai" && account != "" && len(m.salt) == 32 {
		mac := hmac.New(sha256.New, m.salt)
		_, _ = io.WriteString(mac, "claude.ai\x00"+org+"\x00"+account)
		binding = hex.EncodeToString(mac.Sum(nil))
	}
	m.setBinding(binding)
	return *auth.LoggedIn, nil
}

func (m *claudeMeter) setBinding(binding string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.authSeen && m.binding != binding {
		m.notBefore = time.Now()
	}
	m.binding, m.authSeen = binding, true
}

func (m *claudeMeter) acceptsLive(at time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !at.Before(m.notBefore)
}

func (m *claudeMeter) restore(now time.Time) []meterReceipt {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []meterReceipt
	for _, r := range m.receipts {
		if m.binding != "" && r.Account == m.binding && providerMeterRetained(r, now) && !r.At.Before(m.notBefore) {
			out = append(out, r)
		}
	}
	return out
}

func providerMeterRetained(r meterReceipt, now time.Time) bool {
	return !r.At.IsZero() && !r.At.After(now) && r.Reset.After(now)
}

func providerMeterFresh(r meterReceipt, now time.Time) bool {
	age := now.Sub(r.At)
	return age >= 0 && age <= providerWindowFreshness && r.Reset.After(now)
}

func (r meterReceipt) isAccountWide() bool {
	return r.Bucket == "five_hour" || r.Bucket == "seven_day" || (r.Bucket == "credits_required" && r.Blocked)
}

func (m *claudeMeter) remember(r meterReceipt) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if m.binding == "" || !r.isAccountWide() || !providerMeterFresh(r, now) ||
		!r.At.After(m.receipts[r.Bucket].At) || r.At.Before(m.notBefore) {
		return
	}
	r.Account = m.binding
	disk := struct {
		Salt     string
		Receipts []meterReceipt
	}{Salt: hex.EncodeToString(m.salt)}
	for bucket, previous := range m.receipts {
		if bucket != r.Bucket && previous.Account == m.binding && providerMeterRetained(previous, now) && !previous.At.Before(m.notBefore) {
			disk.Receipts = append(disk.Receipts, previous)
		}
	}
	disk.Receipts = append(disk.Receipts, r)
	blob, err := json.Marshal(disk)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(m.path), ".claude-allowance-")
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(blob)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil && os.Rename(tmp.Name(), m.path) == nil {
		m.receipts[r.Bucket] = r
	}
}
