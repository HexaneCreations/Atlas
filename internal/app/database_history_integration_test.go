//go:build integration

package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hexane/atlas/internal/platform/config"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A database's heartbeats, uptime and events read back through the API from
// the real store: only for database monitors, and never with a credential.
func TestDatabaseHistoryEndpoints(t *testing.T) {
	dsn := os.Getenv(testDatabaseURLEnv)
	if dsn == "" {
		t.Skipf("%s is not set; run `make db-up` first", testDatabaseURLEnv)
	}
	const secret = "it-dbhist-sentinel-5e93"
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer site.Close()

	logs := &lockedLog{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	root := bootServerWith(t, func(c *config.Config) { c.Monitoring.AllowPrivateTargets = true }, logger)
	base := root + "/api/v1"
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	super := authenticatedTestClient(t, root, "superadmin")
	viewer := authenticatedTestClient(t, root, "viewer")
	suffix := time.Now().UnixNano()

	code, created := notificationCall(t, super, http.MethodPost, base+"/databases", fmt.Sprintf(
		`{"name":"it-dbhist-%d","connection_string":"postgres://app-%s:%s@orders.invalid:6543/db-%s?sslmode=require"}`,
		suffix, secret, secret, secret))
	if code != http.StatusCreated {
		t.Fatalf("create database: %d %v", code, created)
	}
	dbID, _ := created["id"].(string)
	t.Cleanup(func() { notificationCall(t, super, http.MethodDelete, base+"/databases/"+dbID, "") })

	code, site1 := notificationCall(t, super, http.MethodPost, base+"/monitors", fmt.Sprintf(
		`{"name":"it-dbhist-site-%d","url":"%s/","interval_seconds":20,"retry_interval_seconds":20,"timeout_seconds":5}`, suffix, site.URL))
	if code != http.StatusCreated {
		t.Fatalf("create website: %d %v", code, site1)
	}
	siteID, _ := site1["id"].(string)
	t.Cleanup(func() { notificationCall(t, super, http.MethodDelete, base+"/monitors/"+siteID, "") })

	// Hours back, so the scheduler's own checks (now) cannot collide.
	now := time.Now().UTC().Truncate(time.Second)
	beats := []struct {
		ago            time.Duration
		status, failed string
		ms             *int
	}{
		{5 * time.Hour, "up", "", ptr(12)},
		{4 * time.Hour, "pending", "auth", nil},
		{3 * time.Hour, "down", "auth", nil},
		{2 * time.Hour, "unknown", "connect", nil},
		{1 * time.Hour, "up", "", ptr(9)},
	}
	for _, b := range beats {
		if _, err := pool.Exec(ctx, `INSERT INTO monitor_heartbeats (monitor_id, time, status, response_ms, failure)
			VALUES ($1, $2, $3, $4, $5)`, dbID, now.Add(-b.ago), b.status, b.ms, b.failed); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range []struct {
		id, kind, failed string
		ago              time.Duration
		dur              *int
	}{
		{fmt.Sprintf("it-dbhist-down-%d", suffix), "down", "auth", 3 * time.Hour, nil},
		{fmt.Sprintf("it-dbhist-up-%d", suffix), "up", "", 1 * time.Hour, ptr(7200)},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO monitor_events (id, monitor_id, time, kind, failure, duration_seconds)
			VALUES ($1, $2, $3, $4, $5, $6)`, e.id, dbID, now.Add(-e.ago), e.kind, e.failed, e.dur); err != nil {
			t.Fatal(err)
		}
	}

	var bodies []string
	get := func(c *http.Client, path string, want int) string {
		t.Helper()
		resp, err := c.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("GET %s: %d %s, want %d", path, resp.StatusCode, raw, want)
		}
		bodies = append(bodies, string(raw))
		return string(raw)
	}

	var hb struct {
		Heartbeats []struct {
			Time      time.Time `json:"time"`
			Status    string    `json:"status"`
			Pending   bool      `json:"pending"`
			LatencyMS *int      `json:"latency_ms"`
			Error     *struct{ Class, Message string }
		} `json:"heartbeats"`
	}
	for _, c := range []*http.Client{super, viewer} {
		if err := json.Unmarshal([]byte(get(c, "/databases/"+dbID+"/heartbeats?limit=500", http.StatusOK)), &hb); err != nil {
			t.Fatal(err)
		}
	}
	got := map[time.Time]string{}
	for _, b := range hb.Heartbeats {
		desc := fmt.Sprintf("%s pending=%v", b.Status, b.Pending)
		if b.LatencyMS != nil {
			desc += fmt.Sprintf(" %dms", *b.LatencyMS)
		}
		if b.Error != nil {
			desc += " " + b.Error.Class
			if b.Error.Message == "" {
				t.Errorf("heartbeat %s: error without plain-language text", b.Time)
			}
		}
		got[b.Time.UTC()] = desc
	}
	for at, want := range map[time.Duration]string{
		5 * time.Hour: "up pending=false 12ms", 4 * time.Hour: "up pending=true auth",
		3 * time.Hour: "down pending=false auth", 2 * time.Hour: "unknown pending=false connect",
		1 * time.Hour: "up pending=false 9ms",
	} {
		if g := got[now.Add(-at)]; g != want {
			t.Errorf("heartbeat %s ago = %q, want %q", at, g, want)
		}
	}
	if !strings.Contains(get(super, "/databases/"+dbID+"/heartbeats?limit=2", http.StatusOK), `"heartbeats":[{`) {
		t.Error("limit=2 returned no heartbeats")
	}

	var hist struct {
		Day, Week, Month *float64
	}
	raw := get(viewer, "/databases/"+dbID+"/history", http.StatusOK)
	if err := json.Unmarshal([]byte(strings.NewReplacer(`"uptime_24h"`, `"Day"`, `"uptime_7d"`, `"Week"`, `"uptime_30d"`, `"Month"`).Replace(raw)), &hist); err != nil {
		t.Fatal(err)
	}
	if hist.Day == nil || hist.Week == nil || hist.Month == nil || *hist.Day <= 0 || *hist.Day >= 100 {
		t.Errorf("history = %s; want three percentages between 0 and 100", raw)
	}

	var ev struct {
		Events []struct {
			Kind            string `json:"kind"`
			DurationSeconds *int   `json:"duration_seconds"`
			Error           *struct{ Class string }
		} `json:"events"`
	}
	if err := json.Unmarshal([]byte(get(viewer, "/databases/"+dbID+"/events", http.StatusOK)), &ev); err != nil {
		t.Fatal(err)
	}
	if len(ev.Events) != 2 || ev.Events[0].Kind != "up" || ev.Events[0].DurationSeconds == nil || *ev.Events[0].DurationSeconds != 7200 ||
		ev.Events[1].Kind != "down" || ev.Events[1].Error == nil || ev.Events[1].Error.Class != "auth" {
		t.Errorf("events = %+v", ev.Events)
	}

	list := get(viewer, "/databases", http.StatusOK)
	if !strings.Contains(list, `"heartbeats":[{`) {
		t.Errorf("list carries no heartbeats: %s", list)
	}

	for _, suffix := range []string{"/heartbeats", "/history", "/events"} {
		get(super, "/monitors/"+dbID+suffix, http.StatusNotFound)
		get(super, "/databases/"+siteID+suffix, http.StatusNotFound)
		get(super, "/databases/no-such-database"+suffix, http.StatusNotFound)
		get(http.DefaultClient, "/databases/"+dbID+suffix, http.StatusUnauthorized)
	}

	for i, b := range bodies {
		if strings.Contains(b, secret) {
			t.Errorf("response %d holds the secret: %s", i, b)
		}
	}
	if strings.Contains(logs.String(), secret) {
		t.Error("logs hold the secret")
	}
}

func ptr[T any](v T) *T { return &v }
