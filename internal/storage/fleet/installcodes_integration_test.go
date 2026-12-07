//go:build integration

package fleet_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	corefleet "github.com/hexane/atlas/internal/core/fleet"
)

func TestInstallCodesCarryTheCreatorsCurrentUsername(t *testing.T) {
	repo, db := newRepositoryAndPool(t)
	ctx := context.Background()
	now := time.Now().UTC()

	if _, err := db.Exec(ctx, `INSERT INTO users (id, username, password_hash) VALUES ('u-1', 'alice', 'x')`); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	created, err := repo.CreateInstallCode(ctx, sha("one"), corefleet.InstallCodeSpec{Environment: "production", CreatedBy: "u-1"}, now)
	if err != nil {
		t.Fatalf("CreateInstallCode: %v", err)
	}
	if created.CreatedBy != "u-1" || created.CreatedByUsername != "alice" {
		t.Fatalf("created = %q/%q, want u-1/alice", created.CreatedBy, created.CreatedByUsername)
	}

	if _, err := db.Exec(ctx, `UPDATE users SET username = 'alice2' WHERE id = 'u-1'`); err != nil {
		t.Fatalf("rename: %v", err)
	}
	listed := listOnly(t, repo)
	if listed.CreatedByUsername != "alice2" {
		t.Fatalf("after rename, username = %q, want alice2", listed.CreatedByUsername)
	}

	revoked, err := repo.RevokeInstallCode(ctx, created.ID, "u-1", now)
	if err != nil {
		t.Fatalf("RevokeInstallCode: %v", err)
	}
	if revoked.CreatedByUsername != "alice2" {
		t.Fatalf("revoke result username = %q, want alice2", revoked.CreatedByUsername)
	}

	if _, err := db.Exec(ctx, `DELETE FROM users WHERE id = 'u-1'`); err != nil {
		t.Fatalf("delete user: %v", err)
	}
	gone := listOnly(t, repo)
	if gone.CreatedBy != "u-1" || gone.CreatedByUsername != "" {
		t.Fatalf("after delete = %q/%q, want u-1 and no username", gone.CreatedBy, gone.CreatedByUsername)
	}
}

func listOnly(t *testing.T, repo interface {
	ListInstallCodes(context.Context) ([]corefleet.InstallCode, error)
}) corefleet.InstallCode {
	t.Helper()
	codes, err := repo.ListInstallCodes(context.Background())
	if err != nil {
		t.Fatalf("ListInstallCodes: %v", err)
	}
	if len(codes) != 1 {
		t.Fatalf("listed %d codes, want 1", len(codes))
	}
	return codes[0]
}

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
