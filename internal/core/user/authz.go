package user

import (
	"context"
	"strings"
	"time"

	"github.com/hexane/atlas/internal/platform/errs"
)

// Role names — the fixed set docs/adr/0011-deferred-rbac.md names. Not an
// open registry: adding a role is a schema and code change, not a value an
// operator can introduce by typing a new string.
const (
	RoleViewer   = "viewer"
	RoleOperator = "operator"
	RoleAdmin    = "admin"
	// RoleSuperadmin is a protected fourth tier: a strict superset of admin
	// in permissions (see migrations/0019_superadmin_role.sql) that ordinary
	// fleet-wide admins cannot act on. There is exactly one, assigned once by
	// a deliberate manual grant — never through the REST grant endpoint,
	// which rejects it outright (see [ErrSuperadminNotGrantable]). Being in
	// KnownRoles lets it be read, validated, and set through the CLI /
	// database; it does not make it grantable through the API.
	RoleSuperadmin = "superadmin"
)

// KnownRoles are every role a grant may name.
var KnownRoles = map[string]bool{
	RoleViewer:     true,
	RoleOperator:   true,
	RoleAdmin:      true,
	RoleSuperadmin: true,
}

// Permission is an action a role may be granted, checked per node. Expressed
// in Atlas's own resource vocabulary rather than a generic CRUD set — see
// migrations/0012_users.sql.
type Permission string

const (
	// PermissionNodeRead covers every node-scoped inventory read: containers,
	// processes, services, ports, mounts, cron jobs, the service graph, and
	// the per-node health/cost/capacity/signals summaries — everything that
	// resolves a scope through [Handler.scopeFrom].
	PermissionNodeRead Permission = "node.read"
	// PermissionNodeLogsRead covers container log content specifically.
	// Separate from PermissionNodeRead because docs/adr/0011-deferred-rbac.md
	// names it as uniquely sensitive: application logs routinely carry
	// credentials and customer data no other endpoint exposes.
	PermissionNodeLogsRead Permission = "node.logs.read"
	// PermissionFleetWrite covers privileged-configuration writes that are
	// not node-scoped: alert rules and SLO definitions.
	// Checked with an empty node id — see [Handler.requirePermission] — so
	// only a fleet-wide grant (user_node_roles.node_id IS NULL) can satisfy
	// it; a node-scoped grant never does, since HasPermission's node_id = $2
	// branch cannot match an empty string against a real node id.
	PermissionFleetWrite Permission = "fleet.write"
	// PermissionUserManage covers the admin Users page: creating accounts,
	// granting or revoking roles, disabling/enabling accounts, resetting
	// passwords, and forcing logout. Checked the same fleet-wide-only way as
	// PermissionFleetWrite — user management is not a per-node concept.
	PermissionUserManage Permission = "user.manage"
	// PermissionNotificationsManage covers every notification endpoint:
	// channels (which hold delivery secrets) and the delivery log. Held by
	// superadmin only (see migrations/0021_notifications_manage_permission.sql)
	// and checked fleet-wide-only, the same way as PermissionUserManage.
	PermissionNotificationsManage Permission = "notifications.manage"
	// PermissionFleetEnroll covers creating, listing and revoking one-time
	// install codes (the "Add server" flow). Held by admin and superadmin
	// (see migrations/0023_install_codes.sql), checked fleet-wide-only.
	PermissionFleetEnroll Permission = "fleet.enroll"
	// PermissionDatabasesManage covers creating, changing, deleting, testing
	// and importing database monitors, whose connection strings hold
	// passwords. Held by superadmin only (see
	// migrations/0028_database_monitoring.sql), checked fleet-wide-only.
	PermissionDatabasesManage Permission = "databases.manage"
	// PermissionSecretsShare covers the Secrets page: sending a secret to
	// another user and opening or revoking one's own. Every role holds it.
	PermissionSecretsShare Permission = "secrets.share"
)

// FleetWide is the sentinel passed to [GrantSpec.NodeID] to mean "every
// node", spelled out rather than left as an empty string so a caller cannot
// produce it by accident — see [GrantSpec.Validate].
const FleetWide = ""

// GrantSpec describes a role grant to create.
//
// There is deliberately no default between "this node" and "every node": a
// caller must choose NodeID or FleetWide explicitly. See [GrantSpec.Validate]
// and cmd/atlas-server's `user grant`, which requires --node-id XOR
// --fleet-wide on the command line for the same reason.
type GrantSpec struct {
	UserID string
	// NodeID is the node this grant is scoped to. Ignored when FleetWide is
	// true.
	NodeID string
	// FleetWide, when true, grants Role across every node rather than one.
	// A distinct field rather than inferring "fleet-wide" from an empty
	// NodeID: an empty string arriving from an un-set form field or a
	// forgotten flag must never silently become the broadest possible grant.
	FleetWide bool
	Role      string
	GrantedBy string
}

// Validate reports whether the spec is usable.
func (s GrantSpec) Validate() error {
	const op = "user.GrantSpec.Validate"
	switch {
	case strings.TrimSpace(s.UserID) == "":
		return errs.New(errs.CodeInvalidArgument, "a grant must name the user it applies to").WithOp(op)
	case !s.FleetWide && strings.TrimSpace(s.NodeID) == "":
		return errs.New(errs.CodeInvalidArgument,
			"a grant must name a node id, or explicitly request fleet-wide — there is no default between them").WithOp(op)
	case s.FleetWide && s.NodeID != "":
		return errs.New(errs.CodeInvalidArgument,
			"a grant cannot name a node id and request fleet-wide at the same time").WithOp(op)
	case !KnownRoles[s.Role]:
		return errs.New(errs.CodeInvalidArgument, "unknown role %q; want one of viewer, operator, admin, superadmin", s.Role).WithOp(op)
	}
	return nil
}

// NodeRole is a grant row as an operator sees it.
type NodeRole struct {
	ID     string
	UserID string
	// NodeID is nil for a fleet-wide grant.
	NodeID    *string
	Role      string
	GrantedAt time.Time
	GrantedBy string
	RevokedAt *time.Time
	RevokedBy string
}

// AuthzStore is the storage surface for node-role grants and the permission
// check itself. Implemented by internal/storage/user.Repository.
type AuthzStore interface {
	// HasPermission reports whether userID currently holds permission for
	// nodeID, through either a grant scoped to that node or a fleet-wide one.
	HasPermission(ctx context.Context, userID, nodeID string, permission Permission) (bool, error)
	// Grant records a role grant. Must be idempotent for an identical,
	// already-active grant.
	Grant(ctx context.Context, spec GrantSpec, now time.Time) error
	// RevokeGrant withdraws a previously granted role.
	RevokeGrant(ctx context.Context, grantID, revokedBy string, now time.Time) error
	// ListGrants returns every grant for a user, for operator tooling.
	ListGrants(ctx context.Context, userID string) ([]NodeRole, error)
	// GrantedNodeIDs reports which nodes userID holds permission for: true
	// and a nil slice when any active grant is fleet-wide (node_id IS NULL),
	// since that applies to every node and no enumeration is meaningful;
	// otherwise false and the specific node ids granted, which may be empty
	// for a user with no active grant for this permission at all.
	GrantedNodeIDs(ctx context.Context, userID string, permission Permission) (fleetWide bool, nodeIDs []string, err error)
}

// ErrPermissionDenied is returned by [Authorizer.Require] when the principal
// is known but not authorized for the resource.
//
// PermissionDenied rather than Unauthenticated, and the distinction is not
// cosmetic, mirroring [fleet.ErrPeerNotAuthorized]: by the time this error
// can be produced, the session has already proven who the caller is. What is
// missing is permission, and an operator reading a 403 here should go look
// for a missing grant, not a broken login.
var ErrPermissionDenied = errs.New(errs.CodePermissionDenied, "you do not have permission to perform this action")

// ErrLastAdminGrant is returned when revoking a role grant or disabling a
// user would leave no enabled user holding an active fleet-wide admin
// grant. The admin role is what makes PermissionUserManage reachable at
// all, so removing the last one would permanently lock every operator out
// of user management — there being no self-registration or superuser
// escape hatch to recover from that, unlike [ErrPermissionDenied] this
// refuses even an otherwise-valid, otherwise-authorized request.
var ErrLastAdminGrant = errs.New(errs.CodeFailedPrecondition,
	"this is the last user with fleet-wide admin access; grant it to someone else first")

// ErrSuperadminNotGrantable is returned by the grant-role endpoint for any
// request naming [RoleSuperadmin], from any caller — including the superadmin
// itself. There is exactly one superadmin, set once by a direct database
// change or the CLI's `user grant`; no API caller can create or move it.
//
// Distinct from [GrantSpec.Validate], which only checks a role name is
// *known*: "known" and "grantable through this endpoint" are different
// questions, and superadmin is the one role that is the first without being
// the second. CodeInvalidArgument (400), not CodePermissionDenied — the
// request is malformed for this endpoint regardless of who sends it, not a
// permission the caller is missing.
var ErrSuperadminNotGrantable = errs.New(errs.CodeInvalidArgument,
	"the superadmin role cannot be granted through this endpoint")

// ErrSuperadminExists is returned when a superadmin grant is requested while
// another user already holds the one active superadmin grant (enforced by
// migrations/0022_single_superadmin.sql). Replacing the holder is the CLI's
// `user transfer-superadmin`, never a second grant.
var ErrSuperadminExists = errs.New(errs.CodeFailedPrecondition,
	"a superadmin already exists; use `atlas-server user transfer-superadmin` to replace them")

// ErrSuperadminMustBeFleetWide is returned for a node-scoped superadmin
// grant: the protected tier is a fleet concept (only fleet-wide grants count
// as superadmin), so a node-scoped one could only ever be a mistake.
var ErrSuperadminMustBeFleetWide = errs.New(errs.CodeInvalidArgument,
	"the superadmin role can only be granted fleet-wide")

// ErrSuperadminNotRevocable is returned by the API's revoke-role path for a
// superadmin grant, from every caller including the superadmin. Losing the
// only superadmin through a misclick has no API-side recovery; the CLI's
// transfer-superadmin is the one way to replace it.
var ErrSuperadminNotRevocable = errs.New(errs.CodeInvalidArgument,
	"the superadmin role cannot be revoked through the API; use `atlas-server user transfer-superadmin`")

// ErrSuperadminNotDisableable is returned by the API's disable path for the
// superadmin's account, from every caller including the superadmin.
var ErrSuperadminNotDisableable = errs.New(errs.CodeInvalidArgument,
	"the superadmin account cannot be disabled through the API; use `atlas-server user transfer-superadmin` first")

// ErrProtectedSuperadmin is returned when a non-superadmin actor attempts a
// target-specific user-management action — grant or revoke a role, disable,
// enable, reset password, force logout, view audit, or change page access
// (bundle assignments and direct page grants) — against an account that
// holds the superadmin role.
//
// Unlike [ErrPermissionDenied] (a grant an admin could be given), this
// refuses the action for what the *target* is, not for what the actor
// lacks, the same way [ErrLastAdminGrant] refuses an otherwise-authorized
// request on a system-integrity ground. It never fires for a superadmin
// actor, and never fires when the target is not the superadmin — see
// internal/api/v1.Handler.guardSuperadminTarget.
var ErrProtectedSuperadmin = errs.New(errs.CodePermissionDenied,
	"superadmin accounts can only be changed by a superadmin")

// Authorizer is the authorization policy layer: it answers whether an
// authenticated principal may perform a permission-gated action against a
// node.
//
// Per docs/adr/0011-deferred-rbac.md sec 2, this is called from handlers, not
// installed as middleware — middleware establishes identity before a handler
// has resolved which node a request actually names, and the question this
// answers needs that node.
type Authorizer struct {
	store AuthzStore
}

// NewAuthorizer builds an Authorizer over store.
func NewAuthorizer(store AuthzStore) Authorizer { return Authorizer{store: store} }

// Require returns nil when principal holds permission for nodeID, and a
// typed, client-safe error otherwise — [ErrPermissionDenied] when the
// permission check simply fails, or the store's own error for anything else
// (a database failure surfaces as CodeUnavailable, not as a false denial).
func (a Authorizer) Require(ctx context.Context, principal Principal, permission Permission, nodeID string) error {
	ok, err := a.store.HasPermission(ctx, principal.UserID, nodeID, permission)
	if err != nil {
		return err
	}
	if !ok {
		return ErrPermissionDenied
	}
	return nil
}

// AuthorizedNodes reports which nodes principal may see for permission, for
// an endpoint that must filter a result set rather than gate one pass/fail
// check — see [Handler.ListNodes] in internal/api/v1. fleetWide true means
// every node; otherwise nodeIDs names exactly the ones principal holds a
// grant for, and may be empty for a principal with no grant at all — an
// empty result, not [ErrPermissionDenied], since a filtered list is the
// correct answer to "which nodes can this caller see", not a rejection.
func (a Authorizer) AuthorizedNodes(ctx context.Context, principal Principal, permission Permission) (fleetWide bool, nodeIDs map[string]bool, err error) {
	fw, ids, err := a.store.GrantedNodeIDs(ctx, principal.UserID, permission)
	if err != nil {
		return false, nil, err
	}
	if fw {
		return true, nil, nil
	}
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return false, set, nil
}

// ErrAdminOnlySuperadmin is returned when a non-superadmin actor grants or
// revokes the admin role (fleet-wide or node-scoped), through any API path,
// or disables, enables or resets the password of a user who holds it.
// Everything else an admin may do to an admin target stays allowed — see
// internal/api/v1.Handler.guardAdminTarget.
var ErrAdminOnlySuperadmin = errs.New(errs.CodePermissionDenied,
	"admin accounts can only be changed by a superadmin")
