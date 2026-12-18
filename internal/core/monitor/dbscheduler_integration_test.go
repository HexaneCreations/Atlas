//go:build integration

package monitor

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// loopStore is a [Store] that hands every monitor back as due each round,
// carrying the counters the previous round recorded.
type loopStore struct {
	fakeStore
	monitors map[string]Due
}

func (s *loopStore) round(t *testing.T, sch *Scheduler) map[string]CheckRecord {
	t.Helper()
	s.mu.Lock()
	s.records = nil
	for _, d := range s.monitors {
		s.due = append(s.due, d)
	}
	s.mu.Unlock()
	sch.RunDue(context.Background())
	sch.Wait()
	out := map[string]CheckRecord{}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.records {
		out[r.MonitorID] = r
		d := s.monitors[r.MonitorID]
		d.Counters = r.Counters
		s.monitors[r.MonitorID] = d
	}
	return out
}

func TestDatabaseSchedulerAgainstRealServers(t *testing.T) {
	password := fakeSecret(t)
	pg := startContainer(t, postgresImage,
		map[string]string{"POSTGRES_USER": "monitor", "POSTGRES_PASSWORD": password, "POSTGRES_DB": "app"},
		[]string{"5432"}, `exec docker-entrypoint.sh postgres`)
	rd := startContainer(t, redisImage, map[string]string{"REDIS_PASS": password}, []string{"6379"},
		`exec redis-server --requirepass "$REDIS_PASS"`)
	pgPort, rdPort := pg.port("5432"), rd.port("6379")
	ca := newTestCA(t, "unused.test")
	prober := containerProber(t, ca, pgPort, rdPort)

	store := &loopStore{monitors: map[string]Due{}}
	add := func(id, raw string) {
		d := dueDatabase(t, id, raw)
		d.Monitor.AllowUnencrypted, d.Monitor.TimeoutSeconds = true, 2
		store.monitors[id] = d
	}
	add("pg", fmt.Sprintf("postgres://monitor:%s@pg.test:%d/app?sslmode=disable", password, pgPort))
	add("pg-no-db", fmt.Sprintf("postgres://monitor:%s@pg.test:%d/nope?sslmode=disable", password, pgPort))
	add("pg-bad-login", fmt.Sprintf("postgres://monitor:fake-wrong@pg.test:%d/app?sslmode=disable", pgPort))
	add("redis", fmt.Sprintf("redis://:%s@redis.test:%d", password, rdPort))
	add("redis-bad-login", fmt.Sprintf("redis://:fake-wrong@redis.test:%d", rdPort))
	sch := NewScheduler(SchedulerOptions{Store: store, Databases: prober, MaxConcurrent: DatabaseMaxConcurrent})

	waitUp(t, prober, fmt.Sprintf("postgres://monitor:%s@pg.test:%d/app?sslmode=disable", password, pgPort), DatabaseCheckOptions{AllowUnencrypted: true})
	waitUp(t, prober, fmt.Sprintf("redis://:%s@redis.test:%d", password, rdPort), DatabaseCheckOptions{AllowUnencrypted: true})

	first, second := store.round(t, sch), store.round(t, sch)
	for id, want := range map[string]Failure{"pg": FailureNone, "redis": FailureNone, "pg-no-db": FailureDatabaseNotFound,
		"pg-bad-login": FailureAuth, "redis-bad-login": FailureAuth} {
		r1, r2 := first[id], second[id]
		if want == FailureNone {
			if r2.Counters.Status != StatusUp || !r2.Result.Up || r2.Result.ResponseMS < 0 {
				t.Errorf("%s: %+v", id, r2)
			}
			continue
		}
		if r1.Counters.Status != StatusPending || r2.Counters.Status != StatusDown || r2.Event == nil ||
			r2.Event.Kind != EventDown || r2.Result.Failure != want {
			t.Errorf("%s: first %s, second %s %+v; want pending, then down with %s", id, r1.Counters.Status, r2.Counters.Status, r2.Result, want)
		}
	}

	// The server stops answering: down after two checks, up once it answers.
	docker(t, "pause", pg.name)
	store.round(t, sch)
	down := store.round(t, sch)["pg"]
	if down.Counters.Status != StatusDown || down.Result.Failure != FailureTimeout || down.Event == nil {
		t.Errorf("paused: %+v", down)
	}
	docker(t, "unpause", pg.name)
	deadline := time.Now().Add(30 * time.Second)
	for {
		up := store.round(t, sch)["pg"]
		if up.Counters.Status == StatusUp {
			if up.Event == nil || up.Event.Kind != EventUp {
				t.Errorf("recovery recorded no up event: %+v", up)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never recovered: %+v", up)
		}
		time.Sleep(time.Second)
	}
}
