/*
Copyright 2026 Nutanix

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package metrics

import (
	"sync"
	"sync/atomic"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// LedgerTTL is how long the ledger remembers a recorded sample.
//
// The ledger only has to cover the window in which the informer cache can
// still serve an object from before this process's own patch. That window is
// normally well under a second. After a restart the cache is synced from the
// API server, so the persisted guards (FailureReason, Ready, task annotations)
// are enough on their own and an empty ledger is correct.
const LedgerTTL = 30 * time.Minute

// Ledger remembers samples this process has already recorded, so a reconcile
// that reads a stale NutanixMachine from the informer cache does not record
// the same terminal failure, provision duration, Prism task, or create step
// a second time.
type Ledger struct {
	mu      sync.Mutex
	now     func() time.Time
	ttl     time.Duration
	entries map[string]ledgerEntry
	sweptAt time.Time
}

type ledgerEntry struct {
	value   string
	expires time.Time
}

// NewLedger builds a ledger. now is injectable for tests.
func NewLedger(now func() time.Time, ttl time.Duration) *Ledger {
	if now == nil {
		now = time.Now
	}
	if ttl <= 0 {
		ttl = LedgerTTL
	}
	return &Ledger{now: now, ttl: ttl, entries: map[string]ledgerEntry{}}
}

var currentLedger atomic.Pointer[Ledger]

func init() {
	currentLedger.Store(NewLedger(time.Now, LedgerTTL))
}

// DefaultLedger is the process-wide ledger used by controllers.
func DefaultLedger() *Ledger {
	return currentLedger.Load()
}

// First reports whether key has not been recorded within the TTL, and marks it.
// A nil ledger always returns true, so callers never drop a sample.
func (l *Ledger) First(key string) bool {
	_, first := l.Remember(key, "")
	return first
}

// Seen reports whether key was recorded within the TTL. It does not mark it.
func (l *Ledger) Seen(key string) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	entry, ok := l.entries[key]
	return ok && now.Before(entry.expires)
}

// Mark records key without checking it.
func (l *Ledger) Mark(key string) {
	_, _ = l.Remember(key, "")
}

// Remember stores value under key unless a live entry exists. It returns the
// stored value and whether this call stored it.
func (l *Ledger) Remember(key, value string) (string, bool) {
	if l == nil {
		return value, true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.sweepLocked(now)
	if entry, ok := l.entries[key]; ok && now.Before(entry.expires) {
		return entry.value, false
	}
	l.entries[key] = ledgerEntry{value: value, expires: now.Add(l.ttl)}
	return value, true
}

// sweepLocked drops expired entries at most once per TTL/2, so memory stays
// bounded by the machines and tasks seen in the last TTL.
func (l *Ledger) sweepLocked(now time.Time) {
	if now.Sub(l.sweptAt) < l.ttl/2 {
		return
	}
	l.sweptAt = now
	for key, entry := range l.entries {
		if !now.Before(entry.expires) {
			delete(l.entries, key)
		}
	}
}

// Len returns the number of stored entries, live or not yet swept.
func (l *Ledger) Len() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.entries)
}

// ObjectKey identifies one object for the ledger. The UID keeps a recreated
// object with the same name separate. The name keeps objects apart in fake
// clients that do not set a UID.
func ObjectKey(obj metav1.Object) string {
	if obj == nil {
		return ""
	}
	return obj.GetNamespace() + "/" + obj.GetName() + "/" + string(obj.GetUID())
}
