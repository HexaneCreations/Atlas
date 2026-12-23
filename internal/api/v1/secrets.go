package v1

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hexane/atlas/internal/api/session"
	"github.com/hexane/atlas/internal/core/secretshare"
	"github.com/hexane/atlas/internal/core/user"
	"github.com/hexane/atlas/internal/platform/errs"
	"github.com/hexane/atlas/internal/platform/httpx"
)

// Secret request headers.
const (
	// SecretRequestHeader must be "1" on every state-changing secret request.
	// A cross-site form cannot set it, and a cross-site fetch that sets it
	// needs a CORS preflight Atlas never grants for it.
	SecretRequestHeader = "X-Atlas-Request"
	// SecretNameHeader carries the file or folder name, percent-encoded
	// UTF-8. The upload's parameters travel in headers, not the URL, so
	// none of them reaches an access log.
	SecretNameHeader = "X-Atlas-Secret-Name"
	// SecretRecipientHeader is the recipient's user id.
	SecretRecipientHeader = "X-Atlas-Secret-Recipient"
	// SecretKindHeader is "file" or "archive".
	SecretKindHeader = "X-Atlas-Secret-Kind"
	// SecretTTLHeader is the lifetime in hours: 1, 24, 72 or 168.
	SecretTTLHeader = "X-Atlas-Secret-TTL-Hours"
)

// SecretUploadPath is the one route with a body cap above the server's.
const SecretUploadPath = Prefix + "/secrets"

// SecretUploadOverhead is what the upload route accepts above the content
// limit: the zip framing of [secretshare.MaxEntries] entries with
// [secretshare.MaxPathBytes]-byte paths, rounded up.
const SecretUploadOverhead = 256 << 10

// SecretUploadLimit is the body cap for POST [SecretUploadPath].
func SecretUploadLimit(maxBytes int64) int64 { return maxBytes + SecretUploadOverhead }

// secretRoute checks, in order, that the request comes from Atlas's own
// pages and that the caller holds secrets.share (see [Handler.canShareSecrets]).
// No page access is needed.
func (h *Handler) secretRoute(next httpx.Handler) http.Handler {
	return httpx.Handler(func(w http.ResponseWriter, r *http.Request) error {
		const op = "v1.Handler.secretRoute"
		if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
			return errs.New(errs.CodePermissionDenied, "this request must come from Atlas itself").WithOp(op)
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get(SecretRequestHeader) != "1" {
			return errs.New(errs.CodePermissionDenied, "this request must come from Atlas itself").WithOp(op)
		}
		p, ok := session.PrincipalFrom(r.Context())
		if !ok {
			return errs.New(errs.CodeUnauthenticated, "authentication required").WithOp(op)
		}
		can, err := h.canShareSecrets(r.Context(), p)
		if err != nil {
			return err
		}
		if !can {
			return user.ErrPermissionDenied
		}
		return next(w, r)
	})
}

// canShareSecrets reports whether principal holds secrets.share through any
// active grant, fleet-wide or on one node: sharing is between people, so the
// scope does not matter. Only secrets use this rule; every other permission
// keeps its own scope check. Disabled users never get here: their sessions
// do not resolve.
func (h *Handler) canShareSecrets(ctx context.Context, principal user.Principal) (bool, error) {
	if h.deps.Authz == nil {
		// Same "not wired in on this instance" convention as requirePermission.
		return true, nil
	}
	fleetWide, nodeIDs, err := h.deps.Authz.AuthorizedNodes(ctx, principal, user.PermissionSecretsShare)
	if err != nil {
		return false, err
	}
	return fleetWide || len(nodeIDs) > 0, nil
}

func (h *Handler) secrets(op string) (*secretshare.Service, error) {
	if h.deps.Secrets == nil || !h.deps.Secrets.Enabled() {
		return nil, secretshare.ErrDisabled.WithOp(op)
	}
	return h.deps.Secrets, nil
}

func callerID(r *http.Request) string {
	p, _ := session.PrincipalFrom(r.Context())
	return p.UserID
}

func rateLimited(w http.ResponseWriter, wait time.Duration, op, msg string) error {
	w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(wait.Seconds())))))
	return errs.New(errs.CodeRateLimited, "%s", msg).WithOp(op)
}

// enterGate takes a slot for a memory-heavy request, or refuses.
func (h *Handler) enterGate(w http.ResponseWriter, op string) (func(), error) {
	release, ok := h.deps.SecretGate.TryEnter()
	if !ok {
		return nil, rateLimited(w, 2*time.Second, op, "Atlas is busy with other secrets; try again in a moment")
	}
	return release, nil
}

// SecretConfigResponse tells the Secrets page whether sharing is configured
// and its limits.
type SecretConfigResponse struct {
	Enabled         bool  `json:"enabled"`
	MaxBytes        int64 `json:"max_bytes"`
	MaxEntries      int   `json:"max_entries"`
	MaxDepth        int   `json:"max_depth"`
	MaxPathBytes    int   `json:"max_path_bytes"`
	TTLHours        []int `json:"ttl_hours"`
	DefaultTTLHours int   `json:"default_ttl_hours"`
}

// SecretConfig answers 200 even when sharing is not configured, so the page
// can say so instead of failing.
func (h *Handler) SecretConfig(w http.ResponseWriter, r *http.Request) error {
	resp := SecretConfigResponse{
		MaxEntries: secretshare.MaxEntries, MaxDepth: secretshare.MaxDepth, MaxPathBytes: secretshare.MaxPathBytes,
		DefaultTTLHours: int(secretshare.DefaultTTL / time.Hour),
	}
	for _, d := range secretshare.AllowedTTLs {
		resp.TTLHours = append(resp.TTLHours, int(d/time.Hour))
	}
	if h.deps.Secrets != nil {
		resp.Enabled = h.deps.Secrets.Enabled()
		resp.MaxBytes = h.deps.Secrets.MaxBytes()
	}
	httpx.JSON(w, r, http.StatusOK, resp)
	return nil
}

// SecretRecipientResponse is a user a secret can be sent to.
type SecretRecipientResponse struct {
	UserID   string `json:"user_id"`
	Username string `json:"username"`
}

// ListSecretRecipients lists who the caller can send a secret to.
func (h *Handler) ListSecretRecipients(w http.ResponseWriter, r *http.Request) error {
	const op = "v1.Handler.ListSecretRecipients"
	svc, err := h.secrets(op)
	if err != nil {
		return err
	}
	list, err := svc.Recipients(r.Context(), callerID(r))
	if err != nil {
		return err
	}
	out := make([]SecretRecipientResponse, 0, len(list))
	for _, rc := range list {
		out = append(out, SecretRecipientResponse{UserID: rc.UserID, Username: rc.Username})
	}
	httpx.JSON(w, r, http.StatusOK, map[string]any{"recipients": out})
	return nil
}

// SecretResponse is a pending secret's metadata. It never carries content.
type SecretResponse struct {
	ID                string    `json:"id"`
	SenderUserID      string    `json:"sender_user_id"`
	SenderUsername    string    `json:"sender_username"`
	RecipientUserID   string    `json:"recipient_user_id"`
	RecipientUsername string    `json:"recipient_username"`
	Kind              string    `json:"kind"`
	Name              string    `json:"name"`
	EntryCount        int       `json:"entry_count"`
	ContentBytes      int64     `json:"content_bytes"`
	RiskyType         bool      `json:"risky_type"`
	CreatedAt         time.Time `json:"created_at"`
	ExpiresAt         time.Time `json:"expires_at"`
}

func presentSecret(s secretshare.Share) SecretResponse {
	return SecretResponse{
		ID: s.ID, SenderUserID: s.SenderUserID, SenderUsername: s.SenderUsername,
		RecipientUserID: s.RecipientUserID, RecipientUsername: s.RecipientUsername,
		Kind: string(s.Kind), Name: s.Name, EntryCount: s.EntryCount, ContentBytes: s.ContentBytes,
		RiskyType: s.RiskyType, CreatedAt: s.CreatedAt, ExpiresAt: s.ExpiresAt,
	}
}

func presentSecrets(list []secretshare.Share) map[string]any {
	out := make([]SecretResponse, 0, len(list))
	for _, s := range list {
		out = append(out, presentSecret(s))
	}
	return map[string]any{"secrets": out}
}

// ListSecretInbox lists the pending secrets sent to the caller.
func (h *Handler) ListSecretInbox(w http.ResponseWriter, r *http.Request) error {
	svc, err := h.secrets("v1.Handler.ListSecretInbox")
	if err != nil {
		return err
	}
	list, err := svc.Inbox(r.Context(), callerID(r))
	if err != nil {
		return err
	}
	httpx.JSON(w, r, http.StatusOK, presentSecrets(list))
	return nil
}

// ListSecretsSent lists the pending secrets the caller sent.
func (h *Handler) ListSecretsSent(w http.ResponseWriter, r *http.Request) error {
	svc, err := h.secrets("v1.Handler.ListSecretsSent")
	if err != nil {
		return err
	}
	list, err := svc.Sent(r.Context(), callerID(r))
	if err != nil {
		return err
	}
	httpx.JSON(w, r, http.StatusOK, presentSecrets(list))
	return nil
}

// SecretHistoryResponse is one audit row: metadata only.
type SecretHistoryResponse struct {
	ShareID         string    `json:"share_id"`
	Action          string    `json:"action"`
	ActorUserID     string    `json:"actor_user_id"`
	SenderUserID    string    `json:"sender_user_id"`
	RecipientUserID string    `json:"recipient_user_id"`
	Kind            string    `json:"kind"`
	EntryCount      int       `json:"entry_count"`
	ContentBytes    int64     `json:"content_bytes"`
	ExpiresAt       time.Time `json:"expires_at"`
	At              time.Time `json:"at"`
}

// ListSecretHistory lists what happened to secrets the caller sent or
// received over the last 180 days, newest first.
func (h *Handler) ListSecretHistory(w http.ResponseWriter, r *http.Request) error {
	const op = "v1.Handler.ListSecretHistory"
	svc, err := h.secrets(op)
	if err != nil {
		return err
	}
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			return errs.New(errs.CodeInvalidArgument, "limit must be between 1 and 500").WithOp(op)
		}
		limit = n
	}
	list, err := svc.History(r.Context(), callerID(r), limit)
	if err != nil {
		return err
	}
	out := make([]SecretHistoryResponse, 0, len(list))
	for _, e := range list {
		out = append(out, SecretHistoryResponse{
			ShareID: e.ShareID, Action: e.Action, ActorUserID: e.ActorUserID, SenderUserID: e.SenderUserID,
			RecipientUserID: e.RecipientUserID, Kind: string(e.Kind), EntryCount: e.EntryCount,
			ContentBytes: e.ContentBytes, ExpiresAt: e.ExpiresAt, At: e.CreatedAt,
		})
	}
	httpx.JSON(w, r, http.StatusOK, map[string]any{"history": out})
	return nil
}

// SendSecret stores a secret. The body is the raw bytes (one file, or a
// stored zip); the recipient, kind, lifetime and name are headers
// ([SecretRecipientHeader], [SecretKindHeader], [SecretTTLHeader],
// [SecretNameHeader]). The recipient must be enabled and hold
// secrets.share fleet-wide, which the store checks.
func (h *Handler) SendSecret(w http.ResponseWriter, r *http.Request) error {
	const op = "v1.Handler.SendSecret"
	svc, err := h.secrets(op)
	if err != nil {
		return err
	}
	sender := callerID(r)
	if wait, ok := h.deps.SecretSendLimiter.Allow(sender); !ok {
		return rateLimited(w, wait, op, "too many secrets sent; try again later")
	}

	if len(r.URL.RawQuery) > 0 {
		return errs.New(errs.CodeInvalidArgument, "send the secret's details as headers, not in the URL").WithOp(op)
	}
	in := secretshare.SendInput{
		SenderUserID: sender, RecipientUserID: r.Header.Get(SecretRecipientHeader),
		Kind: secretshare.Kind(r.Header.Get(SecretKindHeader)),
	}
	if v := r.Header.Get(SecretTTLHeader); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 168 {
			return errs.New(errs.CodeInvalidArgument, "the lifetime must be 1, 24, 72 or 168 hours").WithOp(op)
		}
		in.TTL = time.Duration(n) * time.Hour
	}
	if raw := r.Header.Get(SecretNameHeader); raw != "" {
		name, err := url.PathUnescape(raw)
		if err != nil || len(name) > 1024 {
			return errs.New(errs.CodeInvalidArgument, "the file name is not valid").WithOp(op)
		}
		in.Name = name
	}
	if r.ContentLength > SecretUploadLimit(svc.MaxBytes()) {
		return secretshare.ErrTooLarge(svc.MaxBytes())
	}

	release, err := h.enterGate(w, op)
	if err != nil {
		return err
	}
	defer release()

	content, err := io.ReadAll(r.Body)
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return secretshare.ErrTooLarge(svc.MaxBytes())
		}
		return errs.Wrap(err, errs.CodeInvalidArgument, "the upload did not complete").WithOp(op)
	}
	in.Content = content

	s, err := svc.Send(r.Context(), in)
	if err != nil {
		return err
	}
	logAdminAction(r, "secret sent",
		slog.String("share_id", s.ID), slog.String("recipient_user_id", s.RecipientUserID),
		slog.String("kind", string(s.Kind)), slog.Int("entry_count", s.EntryCount), slog.Int64("content_bytes", s.ContentBytes),
		slog.Time("expires_at", s.ExpiresAt))
	httpx.JSON(w, r, http.StatusCreated, presentSecret(s))
	return nil
}

// RevealSecret returns a secret's bytes as a download and deletes it. Any
// secret the caller cannot open is the same 404.
func (h *Handler) RevealSecret(w http.ResponseWriter, r *http.Request) error {
	const op = "v1.Handler.RevealSecret"
	svc, err := h.secrets(op)
	if err != nil {
		return err
	}
	caller := callerID(r)
	if wait, ok := h.deps.SecretOpenLimiter.Allow(caller); !ok {
		return rateLimited(w, wait, op, "too many attempts; try again shortly")
	}
	release, err := h.enterGate(w, op)
	if err != nil {
		return err
	}
	defer release()

	got, err := svc.Reveal(r.Context(), r.PathValue("shareID"), caller)
	if err != nil {
		return err
	}
	logAdminAction(r, "secret revealed",
		slog.String("share_id", got.Share.ID), slog.String("sender_user_id", got.Share.SenderUserID),
		slog.String("kind", string(got.Share.Kind)), slog.Int64("content_bytes", got.Share.ContentBytes))

	hd := w.Header()
	hd.Set("Content-Type", "application/octet-stream")
	hd.Set("Content-Disposition", contentDisposition(got.Share.Name))
	hd.Set("Content-Length", strconv.Itoa(len(got.Content)))
	hd.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	hd.Set("X-Atlas-Secret-Kind", string(got.Share.Kind))
	hd.Set("X-Atlas-Secret-Risky", strconv.FormatBool(got.Share.RiskyType))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(got.Content)
	return nil
}

// RevokeSecret deletes a pending secret the caller sent.
func (h *Handler) RevokeSecret(w http.ResponseWriter, r *http.Request) error {
	const op = "v1.Handler.RevokeSecret"
	svc, err := h.secrets(op)
	if err != nil {
		return err
	}
	caller := callerID(r)
	if wait, ok := h.deps.SecretOpenLimiter.Allow(caller); !ok {
		return rateLimited(w, wait, op, "too many attempts; try again shortly")
	}
	shareID := r.PathValue("shareID")
	if err := svc.Revoke(r.Context(), shareID, caller); err != nil {
		return err
	}
	logAdminAction(r, "secret revoked", slog.String("share_id", shareID))
	httpx.NoContent(w)
	return nil
}

// contentDisposition always says attachment: an ASCII fallback name, and
// the real one as RFC 5987 UTF-8.
func contentDisposition(name string) string {
	var ascii strings.Builder
	for _, r := range name {
		switch {
		case r < 0x20 || r > 0x7e || r == '"' || r == '\\' || r == '%' || r == ';':
			ascii.WriteByte('_')
		default:
			ascii.WriteRune(r)
		}
	}
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, ascii.String(), rfc5987Escape(name))
}

// rfc5987Escape percent-encodes every byte that is not an RFC 5987
// attr-char.
func rfc5987Escape(s string) string {
	const attrChars = "!#$&+-.^_`|~"
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte(attrChars, c) >= 0 {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}
