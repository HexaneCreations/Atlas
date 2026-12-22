package secretshare_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hexane/atlas/internal/core/secretshare"
	"github.com/hexane/atlas/internal/platform/errs"
)

type recordingStore struct {
	secretshare.Store
	created []secretshare.NewShare
}

func (s *recordingStore) Create(_ context.Context, n secretshare.NewShare) (secretshare.Share, error) {
	s.created = append(s.created, n)
	return secretshare.Share{ID: n.ID, Name: n.Name, Kind: n.Kind}, nil
}

func TestSendChecksTheInput(t *testing.T) {
	t.Parallel()
	store := &recordingStore{}
	svc := secretshare.NewService(store, 1024)
	ctx := context.Background()
	base := secretshare.SendInput{SenderUserID: "a", RecipientUserID: "b", Kind: secretshare.KindFile, Name: ".env", Content: []byte("K=v")}

	if _, err := svc.Send(ctx, base); err != nil {
		t.Fatalf("Send: %v", err)
	}
	got := store.created[0]
	if got.Name != ".env" || got.EntryCount != 1 || got.ContentBytes != 3 || got.ExpiresAt.Sub(got.CreatedAt) != 24*time.Hour {
		t.Errorf("stored %+v", got)
	}

	bad := map[string]func(*secretshare.SendInput){
		"to self":   func(in *secretshare.SendInput) { in.RecipientUserID = "a" },
		"bad ttl":   func(in *secretshare.SendInput) { in.TTL = 2 * time.Hour },
		"too long":  func(in *secretshare.SendInput) { in.TTL = 8 * 24 * time.Hour },
		"bad kind":  func(in *secretshare.SendInput) { in.Kind = "text" },
		"not a zip": func(in *secretshare.SendInput) { in.Kind = secretshare.KindArchive },
	}
	for name, mutate := range bad {
		in := base
		mutate(&in)
		if _, err := svc.Send(ctx, in); !errs.HasCode(err, errs.CodeInvalidArgument) {
			t.Errorf("%s: err = %v, want invalid_argument", name, err)
		}
	}

	big := base
	big.Content = []byte(strings.Repeat("x", 1025))
	if _, err := svc.Send(ctx, big); !errs.HasCode(err, errs.CodePayloadTooLarge) {
		t.Errorf("oversize: err = %v", err)
	}
	if len(store.created) != 1 {
		t.Errorf("a refused secret reached the store")
	}
}

func TestSendArchiveNamesItZip(t *testing.T) {
	t.Parallel()
	store := &recordingStore{}
	svc := secretshare.NewService(store, 1024)
	_, err := svc.Send(context.Background(), secretshare.SendInput{
		SenderUserID: "a", RecipientUserID: "b", Kind: secretshare.KindArchive, Name: "deploy-keys", TTL: time.Hour,
		Content: storedZip(t, entry{name: "deploy-keys/.env", body: "K=v"}, entry{name: "deploy-keys/run.sh", body: "x"}),
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	got := store.created[0]
	if got.Name != "deploy-keys.zip" || got.EntryCount != 2 || got.ContentBytes != 4 || !got.RiskyType {
		t.Errorf("stored %+v", got)
	}
}

func TestDisabledServiceAnswersUnavailable(t *testing.T) {
	t.Parallel()
	svc := secretshare.NewService(nil, 1024)
	ctx := context.Background()
	if _, err := svc.Send(ctx, secretshare.SendInput{}); !errs.HasCode(err, errs.CodeUnavailable) {
		t.Errorf("Send: %v", err)
	}
	if _, err := svc.Reveal(ctx, strings.Repeat("a", 32), "u"); !errs.HasCode(err, errs.CodeUnavailable) {
		t.Errorf("Reveal: %v", err)
	}
}

func TestMalformedIDIsNotAvailable(t *testing.T) {
	t.Parallel()
	svc := secretshare.NewService(&recordingStore{}, 1024)
	if _, err := svc.Reveal(context.Background(), "../x", "u"); !errs.Is(err, secretshare.ErrNotAvailable) {
		t.Errorf("Reveal: %v", err)
	}
}
