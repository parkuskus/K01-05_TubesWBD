package api

import (
	"crypto/sha256"
	"strings"
	"sync"
	"time"
)

const (
	loginWindow       = time.Minute
	loginAccountLimit = 10
	loginGlobalLimit  = 120
	loginConcurrency  = 4
)

type loginBudget struct {
	used  int
	until time.Time
}

// loginGuard bounds authentication work per process, independent of proxy IP
// headers. Keys are hashes of normalized usernames, never credentials or cookies.
// A one-minute budget expires automatically; no account is disabled in storage.
// Multi-instance deployments still need a shared limit at their trusted edge.
type loginGuard struct {
	mu       sync.Mutex
	accounts map[[32]byte]loginBudget
	global   loginBudget
	active   int
	now      func() time.Time
}

func newLoginGuard() *loginGuard {
	return &loginGuard{accounts: make(map[[32]byte]loginBudget), now: time.Now}
}

func (g *loginGuard) begin(username string) (func(bool), time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	if !now.Before(g.global.until) {
		g.global = loginBudget{until: now.Add(loginWindow)}
	}
	for key, budget := range g.accounts {
		if !now.Before(budget.until) {
			delete(g.accounts, key)
		}
	}
	key := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(username))))
	budget := g.accounts[key]
	if budget.used >= loginAccountLimit {
		return nil, budget.until.Sub(now)
	}
	if g.global.used >= loginGlobalLimit {
		return nil, g.global.until.Sub(now)
	}
	if g.active >= loginConcurrency {
		return nil, time.Second
	}
	if budget.used == 0 {
		budget.until = now.Add(loginWindow)
	}
	budget.used++
	g.accounts[key] = budget
	g.global.used++
	g.active++
	var once sync.Once
	return func(success bool) {
		once.Do(func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.active--
			if success && g.accounts[key].until.Equal(budget.until) {
				delete(g.accounts, key)
			}
		})
	}, 0
}
