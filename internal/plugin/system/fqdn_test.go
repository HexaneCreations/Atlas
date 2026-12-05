package system

import (
	"context"
	"errors"
	"testing"
	"time"
)

type blockingResolver struct{ returned chan struct{} }

func (b blockingResolver) LookupCNAME(ctx context.Context, _ string) (string, error) {
	defer close(b.returned)
	<-ctx.Done()
	return "", ctx.Err()
}

type fixedResolver struct {
	cname string
	err   error
}

func (f fixedResolver) LookupCNAME(context.Context, string) (string, error) { return f.cname, f.err }

func TestLookupFQDNGivesUpOnABlockingResolver(t *testing.T) {
	t.Parallel()

	resolver := blockingResolver{returned: make(chan struct{})}
	start := time.Now()
	got := lookupFQDN(context.Background(), resolver, 50*time.Millisecond, "web-1")
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("lookupFQDN took %v against a blocking resolver", elapsed)
	}
	if got != "" {
		t.Errorf("lookupFQDN() = %q, want \"\" on timeout", got)
	}
	select {
	case <-resolver.returned:
	default:
		t.Error("the resolver call was still running after lookupFQDN returned")
	}
}

func TestLookupFQDN(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		resolver fixedResolver
		hostname string
		want     string
	}{
		{"canonical name", fixedResolver{cname: "web-1.example.com."}, "web-1", "web-1.example.com"},
		{"same as hostname", fixedResolver{cname: "web-1."}, "web-1", ""},
		{"lookup error", fixedResolver{err: errors.New("no such host")}, "web-1", ""},
		{"empty hostname", fixedResolver{cname: "x.example.com."}, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := lookupFQDN(context.Background(), tt.resolver, time.Second, tt.hostname); got != tt.want {
				t.Errorf("lookupFQDN() = %q, want %q", got, tt.want)
			}
		})
	}
}
