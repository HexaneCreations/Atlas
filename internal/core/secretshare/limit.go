package secretshare

import (
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Per-user request rates and the bound on concurrent uploads and reveals.
const (
	// SendRate allows 20 secrets an hour per user, at most 5 at once.
	SendRate  = rate.Limit(20.0 / 3600)
	SendBurst = 5
	// OpenRate allows a reveal or revoke every 2 s per user, at most 10 at once.
	OpenRate  = rate.Limit(0.5)
	OpenBurst = 10
	// MaxConcurrent bounds uploads and reveals in flight across all users:
	// each holds up to two copies of a secret in memory.
	MaxConcurrent = 4
)

const limiterIdle = time.Hour

// UserLimiter is a token bucket per user.
type UserLimiter struct {
	limit rate.Limit
	burst int
	now   func() time.Time

	mu     sync.Mutex
	users  map[string]*userBucket
	lastGC time.Time
}

type userBucket struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// NewUserLimiter builds a limiter reading the time from now.
func NewUserLimiter(limit rate.Limit, burst int, now func() time.Time) *UserLimiter {
	return &UserLimiter{limit: limit, burst: burst, now: now, users: map[string]*userBucket{}}
}

// Allow reports whether userID may act now, and if not, how long until it may.
func (l *UserLimiter) Allow(userID string) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if now.Sub(l.lastGC) > limiterIdle {
		for id, b := range l.users {
			if now.Sub(b.lastSeen) > limiterIdle {
				delete(l.users, id)
			}
		}
		l.lastGC = now
	}
	b, ok := l.users[userID]
	if !ok {
		b = &userBucket{limiter: rate.NewLimiter(l.limit, l.burst)}
		l.users[userID] = b
	}
	b.lastSeen = now
	r := b.limiter.ReserveN(now, 1)
	if d := r.DelayFrom(now); d > 0 {
		r.CancelAt(now)
		return d, false
	}
	return 0, true
}

// Gate bounds concurrent work without waiting: a full gate refuses.
type Gate struct{ slots chan struct{} }

// NewGate builds a gate with n slots.
func NewGate(n int) *Gate { return &Gate{slots: make(chan struct{}, n)} }

// TryEnter takes a slot if one is free; release must be called once.
func (g *Gate) TryEnter() (release func(), ok bool) {
	select {
	case g.slots <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-g.slots }) }, true
	default:
		return nil, false
	}
}
