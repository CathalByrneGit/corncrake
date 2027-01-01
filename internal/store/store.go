// Package store keeps returns and revoked tokens.
//
// Every return belongs to one employer under one tenant. All three parts of Key
// are needed to reach it, so a submission ID used by one employer means nothing
// to another.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/CathalByrneGit/corncrake-sdk/tenant"
)

var (
	// ErrNotFound means the return does not exist for that tenant and employer.
	ErrNotFound = errors.New("not found")
	// ErrConflict means the submission ID already holds a different return.
	ErrConflict = errors.New("submission ID already used for a different return")
)

// Key identifies one return.
type Key struct{ Tenant, Holding, ID string }

// Summary is a return without its contents.
type Summary struct {
	SubmissionID string    `json:"submissionId"`
	TenantID     string    `json:"tenantId"`
	RunReference string    `json:"runReference"`
	Period       string    `json:"period"`
	ReturnType   string    `json:"returnType"`
	Amends       string    `json:"amends,omitempty"`
	Status       string    `json:"status"`
	ReceivedAt   time.Time `json:"receivedAt"`
	ItemCount    int       `json:"itemCount"`
	// Current is true when no later return amends this one.
	Current bool `json:"current"`
}

// Record is a stored return.
type Record struct {
	Summary
	HoldingNumber   string          `json:"holdingNumber"`
	SoftwareUsed    string          `json:"softwareUsed"`
	SoftwareVersion string          `json:"softwareVersion"`
	Warnings        []tenant.Issue  `json:"warnings,omitempty"`
	Body            json.RawMessage `json:"body"`
	Hash            string          `json:"-"` // of Body, to recognise a repeat
}

func (r *Record) key() Key { return Key{r.TenantID, r.HoldingNumber, r.SubmissionID} }

// same reports whether b is a repeat of the return already stored as r.
func (r *Record) same(b *Record) bool {
	return r.Hash == b.Hash && r.Period == b.Period && r.RunReference == b.RunReference
}

// Filter narrows List. Tenant and Holding are required; the rest are optional.
type Filter struct{ Tenant, Holding, Period, Run string }

// Store is what a database backend provides.
type Store interface {
	// Create saves a return. If the key already holds the same return it gives
	// back the stored one and created is false. If it holds a different one the
	// error is ErrConflict and nothing changes.
	Create(ctx context.Context, r *Record) (stored *Record, created bool, err error)
	Get(ctx context.Context, k Key) (*Record, error)
	// List gives the matching returns, newest first.
	List(ctx context.Context, f Filter) ([]Summary, error)

	Revoke(ctx context.Context, tokenID string, expires time.Time) error
	IsRevoked(ctx context.Context, tokenID string) (bool, error)
	Close() error
}

// Memory is a Store for development and tests. It forgets everything on exit.
type Memory struct {
	mu      sync.RWMutex
	returns map[Key]*Record
	revoked map[string]time.Time
}

func NewMemory() *Memory {
	return &Memory{returns: map[Key]*Record{}, revoked: map[string]time.Time{}}
}

func (m *Memory) Create(_ context.Context, r *Record) (*Record, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if old, ok := m.returns[r.key()]; ok {
		if !old.same(r) {
			return nil, false, ErrConflict
		}
		c := *old
		return &c, false, nil
	}
	c := *r
	m.returns[r.key()] = &c
	return r, true, nil
}

func (m *Memory) Get(_ context.Context, k Key) (*Record, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, ok := m.returns[k]
	if !ok {
		return nil, ErrNotFound
	}
	c := *r
	return &c, nil
}

func (m *Memory) List(_ context.Context, f Filter) ([]Summary, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []Summary{}
	for k, r := range m.returns {
		if k.Tenant == f.Tenant && k.Holding == f.Holding && (f.Period == "" || r.Period == f.Period) && (f.Run == "" || r.RunReference == f.Run) {
			out = append(out, r.Summary)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ReceivedAt.After(out[j].ReceivedAt) })
	return out, nil
}

func (m *Memory) Revoke(_ context.Context, id string, expires time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, e := range m.revoked {
		if time.Now().After(e) {
			delete(m.revoked, k)
		}
	}
	m.revoked[id] = expires
	return nil
}

func (m *Memory) IsRevoked(_ context.Context, id string) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.revoked[id]
	return ok, nil
}

func (m *Memory) Close() error { return nil }

// MarkCurrent sets Current on each summary. The list must hold every return for
// the tenant, employer and periods it covers.
func MarkCurrent(list []Summary) {
	amended := map[string]bool{}
	for _, s := range list {
		if s.Amends != "" {
			amended[s.Period+"/"+s.Amends] = true
		}
	}
	for i := range list {
		list[i].Current = !amended[list[i].Period+"/"+list[i].SubmissionID]
	}
}
