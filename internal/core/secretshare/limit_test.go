package secretshare_test

import (
	"testing"
	"time"

	"github.com/hexane/atlas/internal/core/secretshare"
	"golang.org/x/time/rate"
)

func TestUserLimiterIsPerUser(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	l := secretshare.NewUserLimiter(rate.Limit(1), 2, func() time.Time { return now })
	for i := range 2 {
		if _, ok := l.Allow("a"); !ok {
			t.Fatalf("call %d refused within the burst", i)
		}
	}
	wait, ok := l.Allow("a")
	if ok || wait <= 0 || wait > time.Second {
		t.Fatalf("third call: wait=%s ok=%v", wait, ok)
	}
	if _, ok := l.Allow("b"); !ok {
		t.Fatal("another user was limited")
	}
	now = now.Add(time.Second)
	if _, ok := l.Allow("a"); !ok {
		t.Fatal("refused after the wait")
	}
}

func TestGateRefusesWhenFull(t *testing.T) {
	t.Parallel()
	g := secretshare.NewGate(2)
	r1, ok1 := g.TryEnter()
	_, ok2 := g.TryEnter()
	if _, ok := g.TryEnter(); !ok1 || !ok2 || ok {
		t.Fatal("gate did not hold exactly 2")
	}
	r1()
	r1()
	if _, ok := g.TryEnter(); !ok {
		t.Fatal("released slot not reusable")
	}
	if _, ok := g.TryEnter(); ok {
		t.Fatal("double release freed two slots")
	}
}
