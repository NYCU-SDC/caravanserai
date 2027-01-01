// Package store defines the persistence interface for Caravanserai resources.
//
// Design principles:
//
//   - A single Store interface covers all resource kinds.  Controllers and
//     handlers declare their own narrow sub-interfaces (e.g. NodeStore,
//     SchedulerProjectStore) that the concrete Store automatically satisfies
//     via Go's implicit interface implementation.
//
//   - Methods are context-aware so the SQLite implementation can respect
//     cancellation and deadlines from the Controller Manager.
//
//   - The interface uses api/v1 types directly so there is no translation
//     layer between the store and the rest of the codebase.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
)

// ErrNotFound is returned when a requested resource does not exist.
var ErrNotFound = errors.New("resource not found")

// ErrAlreadyExists is returned when a Create call targets a name that is
// already in use.
var ErrAlreadyExists = errors.New("resource already exists")

// ErrHostnameConflict means another Project owns a requested ingress hostname.
// It is distinct from a duplicate resource name, which apply can update.
var ErrHostnameConflict = errors.New("hostname already in use")

// ErrWrongNode is returned when a Node-bound token is presented for a different
// Node than the one it was issued for.
var ErrWrongNode = errors.New("the token was issued for another Node")

// ErrConflictState is returned when an operation is not allowed because the
// resource is in a state that conflicts with the request (e.g. updating a
// Project spec while it is Running).
var ErrConflictState = errors.New("operation conflicts with current resource state")

// ErrVersionConflict is returned when a compare-and-swap update finds that the
// resource's version moved since the caller read it.  The resource still
// exists and the request was not invalid — the caller simply lost a race.
//
// It is deliberately distinct from ErrConflictState: retry logic uses errors.Is
// to separate "read again and retry" from "this operation is not allowed", and
// folding them together would leave that decision with nothing to test.
var ErrVersionConflict = errors.New("resource version conflict")

// ErrStaleAssignment is returned when an Agent-authenticated write presents an
// assignment fence — UID, nodeRef, and generation — that no longer matches the
// Project's current ownership.  It is the ABA guard: a report from an Agent
// that has since lost ownership (the Project moved to another Node, or came
// back to the same Node under a newer generation) is rejected without changing
// status, conditions, resourceVersion, or publishing an event.
//
// It is deliberately distinct from both ErrVersionConflict and ErrConflictState.
// ErrVersionConflict means "you lost a race, read again and retry"; retrying a
// stale assignment would only re-confirm the mismatch.  The caller (the Agent)
// must instead stop and wait for a fresh ownership snapshot.  Handlers map it to
// HTTP 409 without exposing the underlying identity mismatch.
var ErrStaleAssignment = errors.New("stale assignment fence")

// FinalizationBlockedError is returned when a Project's record may not be
// deleted yet: the predicate the delete was guarded by did not hold on the row
// the store locked. It matches ErrConflictState, since the operation is not
// allowed in the current state; Reason says what it waits for.
type FinalizationBlockedError struct {
	Name   string
	Reason string
}

func (e *FinalizationBlockedError) Error() string {
	return fmt.Sprintf("project %q cannot be finalized: %s", e.Name, e.Reason)
}

// Is makes errors.Is(err, ErrConflictState) true.
func (e *FinalizationBlockedError) Is(target error) bool { return target == ErrConflictState }

// AssignmentRef is the ownership fence an Agent presents on every write: the
// Project UID it was told to run, the Node it believes it is, and the
// assignment generation that authorised it.  The store validates all three
// atomically inside the guarded mutation — never as a separate preflight
// SELECT — so a reassignment cannot slip between a check and the write it
// guards.
type AssignmentRef struct {
	// UID is the immutable Project identity from ObjectMeta (CARA-82).
	UID string
	// NodeRef is the Node the Agent believes currently owns the Project.
	NodeRef string
	// Generation is the assignment generation the Agent was granted. A value
	// of zero is only ever current for a NeverAssigned Project, which no Agent
	// reports on, so a zero fence from an Agent is always stale.
	Generation int64
}

// SpecAppliedReport is what an Agent reports about one spec revision.
type SpecAppliedReport struct {
	// Revision is the metadata.specRevision the report is about.
	Revision int64
	// Applied is true when every service runs Revision. False means the
	// update failed before anything was stopped; Reason and Message say why.
	Applied bool
	Reason  string
	Message string
	// At is when the Agent observed it.
	At time.Time
}

// Store is the top-level persistence interface.  A single concrete type
// (e.g. sqlite.Store) implements all methods; tests may implement a subset
// via a narrow sub-interface or a hand-rolled stub.
type Store interface {
	NodeStore
	ProjectStore
	SecretStore
	ProjectGroupStore
	PreAuthKeyStore
	APITokenStore
}

// ============================================================
// APIToken
// ============================================================

// APITokenStore persists the bearer tokens that identify API callers
// (ADR-0031). It sees only token hashes, never tokens.
type APITokenStore interface {
	// CreateAPIToken records a token by its hash.
	CreateAPIToken(ctx context.Context, req v1.APITokenRequest, tokenHash, createdBy string) (v1.APIToken, error)

	// LookupAPIToken returns the token with this hash. It returns ErrNotFound
	// for an unknown hash and for a revoked token alike.
	LookupAPIToken(ctx context.Context, tokenHash string) (v1.APIToken, error)

	// ListAPITokens returns every token, revoked ones included, oldest first.
	ListAPITokens(ctx context.Context) ([]v1.APIToken, error)

	// RevokeAPIToken stops the token with this ID from authenticating.
	// Revoking a revoked token is a no-op; an unknown ID returns ErrNotFound.
	RevokeAPIToken(ctx context.Context, id int64) error

	// CreateNodeJoinToken records a one-time token, by its hash, that enrols
	// an Agent as nodeName until expiresAt (CARA-138).
	CreateNodeJoinToken(ctx context.Context, nodeName, tokenHash, createdBy string, expiresAt time.Time) (v1.NodeJoinToken, error)

	// CheckNodeJoinToken returns the error RedeemNodeJoinToken would refuse
	// this join token with at now, or nil, without using it.
	CheckNodeJoinToken(ctx context.Context, joinHash, nodeName string, now time.Time) error

	// RedeemNodeJoinToken trades the join token with joinHash for a Node token
	// stored by nodeTokenHash, in one transaction, so a join token is redeemed
	// at most once. It returns ErrNotFound when the join token is unknown,
	// used, revoked or expired at now, and ErrWrongNode, without using the
	// token, when it was issued for a Node other than nodeName.
	RedeemNodeJoinToken(ctx context.Context, joinHash, nodeName, nodeTokenHash string, now time.Time) (v1.APIToken, error)

	// RevokeNodeTokens revokes every Node token of nodeName and every join
	// token for it that is still unused, and reports how many of each it
	// revoked. Revoking a Node with none is not an error.
	RevokeNodeTokens(ctx context.Context, nodeName string) (nodeTokens, joinTokens int, err error)
}

// ============================================================
// Agent signing key
// ============================================================

// AgentSigningKeyStore keeps the Ed25519 private key cara-server signs its
// requests to Agents with (CARA-139). There is one, shared by every server
// on the database.
type AgentSigningKeyStore interface {
	// AgentSigningKey returns the stored key. When there is none it stores
	// the one generate returns, unless another server stored one first, and
	// returns whichever was stored.
	AgentSigningKey(ctx context.Context, generate func() ([]byte, error)) ([]byte, error)
}

// ============================================================
// PreAuthKey
// ============================================================

// PreAuthKey state values. A key is issued as active and moves to used on the
// first successful heartbeat that consumes it. Expired/Revoked are reserved for
// later lifecycle work (CARA-49 revoke, GC sweeps) and are not written here.
const (
	PreAuthKeyStateActive  = "active"
	PreAuthKeyStateUsed    = "used"
	PreAuthKeyStateExpired = "expired"
	PreAuthKeyStateRevoked = "revoked"
)

// PreAuthKey is the server-side mapping between a Headscale pre-auth key and
// the Cara Node it was issued for (design CARA-50 §3–§4). It never holds the
// full pre-auth key: KeyHash is the hex SHA-256 of the key and KeyPrefix keeps
// only the first few characters for operator-facing audit.
type PreAuthKey struct {
	// KeyHash is the hex SHA-256 of the full pre-auth key. It is the durable
	// lookup key an agent's heartbeat references.
	KeyHash string
	// KeyPrefix is the first few characters of the raw key, retained only for
	// audit/log correlation. It is not sufficient to reconstruct the key.
	KeyPrefix string
	// CaraNodeName is the Cara Node this key authorises to join the overlay.
	CaraNodeName string
	// Expiration is when the key stops being valid. Zero means no expiry.
	Expiration time.Time
	// State is one of the PreAuthKeyState* constants.
	State string
	// UsedByIP is the overlay IP that consumed the key, set when State is used.
	UsedByIP string
	// UsedAt is when the key was consumed, set when State is used.
	UsedAt time.Time
	// IssuedBy records who requested the key, when available.
	IssuedBy string
}

// PreAuthKeyStore persists pre-auth key -> Cara Node mappings. The full
// pre-auth key is secret material and is never passed to or stored by this
// interface; callers hash it first.
type PreAuthKeyStore interface {
	// CreatePreAuthKey persists a new mapping. Returns ErrAlreadyExists if a
	// row with the same KeyHash already exists.
	CreatePreAuthKey(ctx context.Context, key *PreAuthKey) error

	// GetPreAuthKeyByHash returns the mapping for the given key hash.
	// Returns ErrNotFound if no such mapping exists.
	GetPreAuthKeyByHash(ctx context.Context, keyHash string) (*PreAuthKey, error)

	// MarkPreAuthKeyUsed transitions a key to the used state and records the
	// overlay IP and timestamp that consumed it. Returns ErrNotFound if the
	// key hash is unknown.
	MarkPreAuthKeyUsed(ctx context.Context, keyHash, usedByIP string, usedAt time.Time) error
}

// ============================================================
// Node
// ============================================================

// NodeStore covers all Node persistence operations.
type NodeStore interface {
	// CreateNode persists a new Node.  Returns ErrAlreadyExists if a Node
	// with the same name already exists.
	CreateNode(ctx context.Context, node *v1.Node) error

	// GetNode returns the Node with the given name.
	// Returns ErrNotFound if it does not exist.
	GetNode(ctx context.Context, name string) (*v1.Node, error)

	// ListNodes returns all Nodes in the store.
	ListNodes(ctx context.Context) ([]*v1.Node, error)

	// UpdateNode replaces the full Node record (spec + status).
	// Returns ErrNotFound if it does not exist.
	UpdateNode(ctx context.Context, node *v1.Node) error

	// DeleteNode removes a Node by name.
	// Returns ErrNotFound if it does not exist.
	DeleteNode(ctx context.Context, name string) error

	// UpdateNodeSpec writes only the user-mutable fields of a Node (spec,
	// labels, annotations). Status is preserved. Returns ErrNotFound if it
	// does not exist.
	UpdateNodeSpec(ctx context.Context, node *v1.Node) error

	// UpdateNodeStatus writes only the status sub-object of the named Node.
	// This is the preferred path for the Agent heartbeat and the
	// NodeHealthController to avoid overwriting Spec changes made concurrently
	// by the API server.
	UpdateNodeStatus(ctx context.Context, name string, status v1.NodeStatus) error
}

// ============================================================
// Project
// ============================================================

// ProjectStore covers all Project persistence operations.
// TakeoverAudit is what the API layer knows about an operator takeover request.
type TakeoverAudit struct {
	RequestID string
	Caller    string
	Note      string
}

type ProjectStore interface {
	// CreateProject persists a new Project.  Returns ErrAlreadyExists if a
	// Project with the same name already exists. Hostnames are claimed in the
	// same transaction; ErrHostnameConflict rolls back the entire creation.
	CreateProject(ctx context.Context, project *v1.Project) error

	// GetProject returns the Project with the given name.
	// Returns ErrNotFound if it does not exist.
	GetProject(ctx context.Context, name string) (*v1.Project, error)

	// ListProjects returns all Projects in the store.
	ListProjects(ctx context.Context) ([]*v1.Project, error)

	// ListProjectsByPhase returns all Projects whose status.phase equals phase.
	ListProjectsByPhase(ctx context.Context, phase v1.ProjectPhase) ([]*v1.Project, error)

	// ListProjectsByPhases returns all Projects whose status.phase is one of
	// the given phases. It is equivalent to calling ListProjectsByPhase for
	// each phase and merging the results, but may be more efficient.
	ListProjectsByPhases(ctx context.Context, phases []v1.ProjectPhase) ([]*v1.Project, error)

	// UpdateProject replaces the full Project record (spec + status) and its
	// hostname claims atomically.
	// Returns ErrNotFound if it does not exist.
	UpdateProject(ctx context.Context, project *v1.Project) error

	// DeleteProject removes a Project by name with no other check. Only the
	// explicit force-delete path uses it; normal deletion uses the guarded
	// request below and final cleanup uses FinalizeProject.
	DeleteProject(ctx context.Context, name string) error

	// RequestProjectDeletion checks UID and condition after locking the row,
	// then applies the shared normal-deletion policy. The condition must be
	// read-only. A false condition or an already terminating Project is a
	// no-op. The bool reports immediate deletion.
	RequestProjectDeletion(ctx context.Context, name, uid string, writer v1.PhaseWriter, at time.Time, condition func(*v1.Project) bool) (bool, error)

	// FinalizeProject deletes the Project record of lifetime uid, but only if
	// blocker returns "" for the record as it is at the moment of deletion.
	//
	// The check and the delete cannot be separated: the row is locked before
	// blocker reads it and stays locked until the delete commits, so no write
	// can land in between. Returns ErrNotFound if there is no such Project,
	// ErrStaleAssignment if the name now belongs to another lifetime, and a
	// *FinalizationBlockedError (matching ErrConflictState) if blocker refuses.
	FinalizeProject(ctx context.Context, name, uid string, blocker func(*v1.Project) string) error

	// UpdateProjectStatus writes only the status sub-object of the named
	// Project.  Used by the Controller Manager to avoid overwriting Spec
	// changes made concurrently by the API server.
	//
	// Deprecated: this replaces the whole status with no version check, so a
	// caller that read the Project earlier will silently discard anything
	// written in between.  Production read-modify-write paths must use
	// UpdateProjectStatusWithRetry.  Kept for tests that establish fixture
	// state, where no concurrent writer exists.
	UpdateProjectStatus(ctx context.Context, name string, status v1.ProjectStatus) error

	// The Phase condition is specified in api/v1/condition.go as "updated on
	// every lifecycle phase transition". SetProjectScheduled does not honour
	// that — it moves Phase to Scheduled without touching conditions — so a
	// Scheduled Project can still carry the Reason from its previous phase.
	// That is a known gap in the implementation, not a second interpretation;
	// see ADR-0016. Until it is closed, do not read the Phase condition as a
	// description of the current phase.

	// UpdateProjectStatusWithRetry reads the named Project, applies mutate to a
	// copy of its status, and writes the result back guarded by the version it
	// read.  If another writer committed in between, it re-reads, re-applies
	// mutate to the new state, and tries again.
	//
	// At most 3 attempts in total: the first plus at most 2 retries.  A
	// conflict on the third returns ErrVersionConflict, leaving the caller's
	// own outer rhythm — the next reconcile, poll, or client retry — to pick
	// the work up again.  Only ErrVersionConflict is retried; everything else
	// returns immediately with its cause intact.
	//
	// mutate must be pure with respect to anything outside the status it is
	// handed.  It may be called more than once for a single logical update, so
	// any side effect inside it happens more than once too.  Values that must
	// stay fixed across attempts — timestamps above all — belong outside the
	// closure, captured by it.
	//
	// A mutate that leaves the status unchanged writes nothing, advances no
	// version, publishes no event, and returns nil.
	UpdateProjectStatusWithRetry(ctx context.Context, name string, mutate func(*v1.ProjectStatus) error) error

	// UpdateProjectStatusForUID is UpdateProjectStatusWithRetry pinned to one
	// Project lifetime: the read must find uid under name, and the swap
	// matches uid as well as the version read. Use it when the caller decided
	// what to write from an earlier read of a specific lifetime, so a
	// delete-and-recreate in between cannot redirect the write to a same-name
	// successor. Returns ErrStaleAssignment when name now holds another
	// lifetime, and ErrNotFound when it holds none.
	UpdateProjectStatusForUID(ctx context.Context, name, uid string, mutate func(*v1.ProjectStatus) error) error

	// PatchProjectCondition replaces exactly one named condition inside a
	// Project's status.conditions, leaving phase and every other status field
	// untouched.  Used by the agent to publish Maintenance while controllers
	// concurrently write other status fields; a read-modify-write of the whole
	// status object would discard those.  A patch that changes nothing is a
	// no-op and publishes no event.  Returns ErrNotFound if the Project does
	// not exist.
	PatchProjectCondition(ctx context.Context, name string, condition v1.Condition) error

	// ClearProjectCondition removes the named condition from a Project's
	// status, with the same isolation guarantees as PatchProjectCondition.
	// Removing an absent condition is a no-op.
	ClearProjectCondition(ctx context.Context, name string, conditionType v1.ConditionType) error

	// ReportProjectStatusFenced is the Agent's status-report path. It behaves
	// like UpdateProjectStatusWithRetry — a compare-and-swap read-modify-write
	// with the same no-op and retry semantics — but the guarding UPDATE also
	// carries the assignment fence (UID, nodeRef, generation) in its WHERE
	// clause. A mutation whose fence no longer matches the row commits nothing
	// and returns ErrStaleAssignment; it never retries, because a stale fence
	// cannot become current by re-reading. The predicate guards the write
	// itself, so a reassignment landing between the read and the swap is caught
	// atomically rather than through a preflight check.
	ReportProjectStatusFenced(ctx context.Context, name string, ref AssignmentRef, mutate func(*v1.ProjectStatus) error) error

	// PatchProjectConditionFenced is the fenced form of PatchProjectCondition:
	// the assignment predicate is added directly to the single UPDATE that
	// merges the condition, so validation and mutation are one atomic statement.
	// Returns ErrStaleAssignment when the fence does not match, ErrNotFound when
	// the Project is gone, and nil for an unchanged no-op.
	PatchProjectConditionFenced(ctx context.Context, name string, ref AssignmentRef, condition v1.Condition) error

	// ClearProjectConditionFenced is the fenced form of ClearProjectCondition,
	// with the same atomic predicate and error semantics as
	// PatchProjectConditionFenced.
	ClearProjectConditionFenced(ctx context.Context, name string, ref AssignmentRef, conditionType v1.ConditionType) error

	// TakeoverProject applies an operator's override for the assignment in ref
	// and appends audit in one transaction, so neither can commit alone. It
	// accepts a Scheduled or Running Project marked TakeoverRequired, and a
	// Pending Project whose latest assignment left a blocking obligation.
	//
	// A RequestID already recorded for this assignment returns the original
	// record with replayed true and changes nothing. Returns ErrStaleAssignment
	// when ref is not the Project's latest assignment, ErrConflictState when the
	// Project is in no state to take over or the RequestID belongs to another
	// decision, and ErrNotFound when it is gone.
	TakeoverProject(ctx context.Context, name string, ref AssignmentRef, audit TakeoverAudit) (record v1.TakeoverAuditRecord, replayed bool, err error)

	// ListTakeoverAudit returns the recorded takeovers of the named Project,
	// oldest first, whether or not the Project still exists.
	ListTakeoverAudit(ctx context.Context, name string) ([]v1.TakeoverAuditRecord, error)

	// RecordWorkloadStopped stores the currently assigned Agent's evidence that
	// every Project container is stopped. The fence and the phase (Scheduled,
	// Running, Failed or Terminating) are checked on the same snapshot the
	// compare-and-swap is versioned against. The evidence identity is taken
	// from ref, never from the caller separately. The first evidence for an
	// assignment wins: re-recording it is a no-op that keeps the original
	// ObservedAt and bumps no version. Returns ErrStaleAssignment for a fence
	// that is not current, ErrConflictState for a disallowed phase, and
	// ErrNotFound when the Project is gone.
	RecordWorkloadStopped(ctx context.Context, name string, ref AssignmentRef, observedAt time.Time) error

	// RecordManagedDataQuarantined records that owner's Node moved its local
	// Managed data out of the active path (ADR-0024 C2). owner must be a cleanup
	// obligation in the Project's list. The first evidence wins. Returns
	// ErrStaleAssignment when there is no such obligation and ErrNotFound when
	// the Project is gone.
	RecordManagedDataQuarantined(ctx context.Context, name string, owner AssignmentRef, observedAt time.Time) error

	// RecordCommittedBackup makes backupID the generation a new placement
	// restores from (ADR-0024 C1). The fence and the phase (Scheduled, Running
	// or Failed) are checked on the same snapshot the compare-and-swap is
	// versioned against, so a released assignment cannot commit. Committing the
	// current generation again is a no-op. Returns ErrStaleAssignment for a
	// fence that is not current, ErrConflictState for a disallowed phase, and
	// ErrNotFound when the Project is gone.
	RecordCommittedBackup(ctx context.Context, name string, ref AssignmentRef, backupID string, committedAt time.Time) error

	// RecordResourcesRemoved resolves one cleanup obligation: owner must be
	// the assignment of an obligation in the Project's list, for the same
	// Project UID. Ownership is checked on the snapshot the UID- and
	// version-pinned swap is based on, so an obligation list or Project that
	// changes in between turns the swap into a retry that re-checks. The first
	// evidence for an obligation wins. Returns ErrStaleAssignment when owner
	// matches no obligation, and ErrNotFound when the Project is gone. It grants
	// no status-write or workload-start authority.
	RecordResourcesRemoved(ctx context.Context, name string, owner AssignmentRef, observedAt time.Time) error

	// RecordStanza records that the assigned Agent is about to create the
	// pgBackRest stanza for volume, named from the Project UID. The fence is
	// checked atomically with the write and the Project must be Scheduled or
	// Running. Recording a stanza already listed is a no-op. Returns
	// ErrStaleAssignment for a fence that is not current.
	RecordStanza(ctx context.Context, name string, ref AssignmentRef, volume string, observedAt time.Time) error

	// RecordBackupCompletion accepts a backup the assigned Agent completed.
	// A completion whose backupID is already recorded for the lifetime is
	// accepted again unchanged, even after a reassignment, so an Agent whose
	// response was lost can retry. Otherwise ref must be the current
	// assignment of a Running Project; the completion is appended (keeping at
	// most v1.MaxBackupCompletions) and BackupActive becomes True. Returns
	// ErrStaleAssignment for a fence that is not current, and ErrConflictState
	// when the Project is not Running.
	RecordBackupCompletion(ctx context.Context, name string, ref AssignmentRef, completion v1.BackupCompletion) error

	// UpdateProjectSpec writes the user-mutable fields of a Project (spec,
	// labels, annotations). When the spec's content changed it increments
	// metadata.specRevision and sets SpecApplied False in the same write; the
	// rest of the status is preserved, except that the retry budget starts
	// over. The update is allowed while the Project is Pending, Scheduled,
	// Running or Failed. Returns ErrConflictState for another phase, for a
	// change of backup items, and, while the Project is assigned to a Node,
	// for a change v1.CheckAssignedSpecChange refuses; ErrNotFound if it does
	// not exist. On success project.SpecRevision and ResourceVersion hold the
	// stored values.
	UpdateProjectSpec(ctx context.Context, project *v1.Project) error

	// RestartProject sets spec.restartedAt to at, which changes the spec
	// hash of every service, so the Agent recreates them all (`caractl rollout
	// restart`, ADR-0026). It goes through the same transaction and phase
	// check as UpdateProjectSpec and returns the stored Project.
	RestartProject(ctx context.Context, name string, at time.Time) (*v1.Project, error)

	// RecordSpecApplied is the assigned Agent's report on a spec revision,
	// through the same fence as ReportProjectStatusFenced. An applied report
	// raises status.observedSpecRevision (it never goes back); a report about
	// the latest revision also sets SpecApplied, True when applied and False
	// with the report's reason otherwise. Returns ErrConflictState for a
	// revision newer than metadata.specRevision or a Project that is not
	// Scheduled, Running or Failed, and ErrStaleAssignment for a fence that is
	// not current.
	RecordSpecApplied(ctx context.Context, name string, ref AssignmentRef, report SpecAppliedReport) error

	// ListProjectsByNodeRef returns all Projects assigned to the given node
	// whose phase is one of the supplied phases.  Used by
	// ProjectReschedulerController to find work that needs to be moved, or
	// deletions that are blocked, when a node goes NotReady.
	ListProjectsByNodeRef(ctx context.Context, nodeRef string, phases []v1.ProjectPhase) ([]*v1.Project, error)

	// ListProjectsOwingCleanup returns every Project whose cleanup obligation
	// list has an entry for nodeName, resolved or not, in any phase. Use
	// Project.CleanupTasksFor to pick the entries that are tasks for that
	// Node.
	ListProjectsOwingCleanup(ctx context.Context, nodeName string) ([]*v1.Project, error)
}

// ============================================================
// Secret
// ============================================================

// SecretStore covers all Secret persistence operations.
//
// The interface is deliberately backend-agnostic: 1.0 stores Secrets in the
// same PostgreSQL resources table as everything else, but the backend is
// expected to move to Infisical before launch. Keeping this surface clean
// means that migration only swaps the implementation, not this interface or
// any caller.
type SecretStore interface {
	// CreateSecret persists a new Secret.  Returns ErrAlreadyExists if a
	// Secret with the same name already exists.
	CreateSecret(ctx context.Context, secret *v1.Secret) error

	// GetSecret returns the Secret with the given name, including its plaintext
	// values (the agent needs them to resolve secretKeyRef). Returns
	// ErrNotFound if it does not exist.
	GetSecret(ctx context.Context, name string) (*v1.Secret, error)

	// ListSecrets returns all Secrets in the store.
	ListSecrets(ctx context.Context) ([]*v1.Secret, error)

	// UpdateSecret replaces the full Secret record.  Used by the create-or-update
	// PUT path for credential rotation.  Returns ErrNotFound if it does not exist.
	UpdateSecret(ctx context.Context, secret *v1.Secret) error

	// DeleteSecret removes a Secret by name.
	// Returns ErrNotFound if it does not exist.
	DeleteSecret(ctx context.Context, name string) error
}

// ProjectGroupStore persists shared policy in the default namespace.
type ProjectGroupStore interface {
	CreateProjectGroup(context.Context, *v1.ProjectGroup) error
	GetProjectGroup(context.Context, string) (*v1.ProjectGroup, error)
	ListProjectGroups(context.Context) ([]*v1.ProjectGroup, error)
	UpdateProjectGroup(context.Context, *v1.ProjectGroup) error
	// DeleteProjectGroup returns ErrConflictState with the reference count while
	// any Project row still references the Group, including Terminating Projects.
	DeleteProjectGroup(context.Context, string) error
}
