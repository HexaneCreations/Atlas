package main

import (
	"strings"
	"testing"
	"time"
)

func TestPurgeDockerDaemonRequiresConfirmation(t *testing.T) {
	t.Parallel()

	if _, err := parsePurgeDockerDaemon(nil); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("err = %v, want a refusal naming --yes", err)
	}

	opts, err := parsePurgeDockerDaemon([]string{"--dry-run"})
	if err != nil || !opts.DryRun || opts.Topic != "docker.daemon.event" {
		t.Fatalf("dry run: opts = %+v, err = %v", opts, err)
	}

	opts, err = parsePurgeDockerDaemon([]string{"--yes", "--batch-size", "100", "--sleep", "1s"})
	if err != nil || opts.DryRun || opts.BatchSize != 100 || opts.Pause != time.Second {
		t.Fatalf("confirmed: opts = %+v, err = %v", opts, err)
	}
}

func TestPurgeDockerDaemonRejectsBadFlags(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"--yes", "--batch-size", "0"},
		{"--yes", "--batch-size", "50001"},
		{"--yes", "--sleep", "-1s"},
		{"--yes", "extra"},
	} {
		if _, err := parsePurgeDockerDaemon(args); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
}
