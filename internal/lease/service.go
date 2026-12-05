// Package lease implements the local, transactional claim authority. It has no
// knowledge of command-line paths, handles, transports, or provider APIs.
package lease

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/brettinternet/worklease/internal/store"
)

const (
	minTTL        = time.Second
	maxTTL        = time.Hour
	maxCheckpoint = 8 * 1024
)

type Clock interface {
	Now() time.Time
	Monotonic() time.Duration
}
type realClock struct{ started time.Time }

func (c realClock) Now() time.Time           { return time.Now() }
func (c realClock) Monotonic() time.Duration { return time.Since(c.started) }

// IDGenerator supplies identifiers and is deliberately separate from the
// authority so clients can persist their generated credentials before acquire.
type IDGenerator interface{ Generate() string }
type RandomIDs struct{}

func (RandomIDs) Generate() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%032x", atomic.AddUint64(&fallbackID, 1))
	}
	return hex.EncodeToString(b[:])
}

var fallbackID uint64

type Defaults struct{ TTL, PollInterval time.Duration }

type Service struct {
	st       *store.Store
	clock    Clock
	ids      IDGenerator
	defaults Defaults
	remote   *RemotePolicy
}

// AuthorityNow reads the same clock used by local claim status and expiry.
func (s *Service) AuthorityNow() time.Time { return s.clock.Now().UTC() }

func New(st *store.Store, clock Clock, ids IDGenerator, defaults Defaults) *Service {
	if clock == nil {
		clock = realClock{started: time.Now()}
	}
	if ids == nil {
		ids = RandomIDs{}
	}
	if defaults.TTL == 0 {
		defaults.TTL = 15 * time.Minute
	}
	if defaults.PollInterval == 0 {
		defaults.PollInterval = 250 * time.Millisecond
	}
	return &Service{st: st, clock: clock, ids: ids, defaults: defaults}
}

// DefaultTTL is the normalized lifecycle default used by client handles.
func (s *Service) DefaultTTL() time.Duration { return s.defaults.TTL }

// NormalizeCheckpoint applies the authority's strict checkpoint validation
// before a client persists a pending lifecycle request.
func NormalizeCheckpoint(data []byte) ([]byte, error) { return strictCheckpoint(data) }

type Credentials struct {
	AuthorityID, ClaimID, Token string
	Revision                    int64
	Actor                       *RemoteActor
	// HandlePath identifies the durable named-handle credential source used for recovery.
	HandlePath string
	// CredentialPath identifies the durable owner-private token source for handleless recovery.
	CredentialPath string
}
type AcquireRequest struct {
	AuthorityID, ClaimID, Token string
	Resources                   []string
	AgentID, SessionID, WorkKey string
	TTL                         time.Duration
	RequestNotAfter             time.Time
	LocalReplaceAllowed         bool
	CoordinationOnly            bool
	// HoldUntil is an authority-enforced expiry ceiling for handle-backed leases.
	HoldUntil time.Time
	// HandlePath identifies the durable named-handle slot for exact recovery.
	HandlePath string
	// CredentialPath identifies the durable owner-private new-claim token source for handleless recovery.
	CredentialPath string
	// MaxHold is remote new-admission input. Remote lifecycle derives the
	// resulting absolute deadline from authority time and persists it.
	MaxHold time.Duration
	// AutoRenewOwner is client-local handle state and is never sent to an authority.
	AutoRenewOwner string
	// Previous* binds remote contextual-handle replacement to the ready epoch
	// whose inactive status was confirmed before the fresh acquire was staged.
	PreviousClaimID   string
	PreviousToken     string
	PreviousRevision  int64
	PreviousExpiresAt time.Time
	Actor             *RemoteActor
	// LegacyRequestHash permits only an adapter-recorded pre-hold-binding request
	// to replay. New operations always persist the hold-bound request hash.
	LegacyRequestHash  string
	Wait, PollInterval time.Duration
}
type Grant struct {
	ClaimID             string     `json:"claimId"`
	Resources           []string   `json:"resources"`
	AgentID             string     `json:"agentId"`
	SessionID           string     `json:"sessionId"`
	WorkKey             string     `json:"workKey"`
	Revision            int64      `json:"revision"`
	AcquiredAt          time.Time  `json:"acquiredAt"`
	ExpiresAt           time.Time  `json:"expiresAt"`
	Guarantee           string     `json:"guarantee"`
	AuthorityID         string     `json:"authorityId"`
	LocalReplaceAllowed bool       `json:"localReplaceAllowed"`
	Active              bool       `json:"active"`
	Receipt             Receipt    `json:"receipt"`
	Recovery            []Recovery `json:"recovery,omitempty"`
	UnknownOperations   []string   `json:"unknownOperations,omitempty"`
	InstallationID      string     `json:"installationId,omitempty"`
	RestoreID           string     `json:"restoreId,omitempty"`
}
type Recovery struct {
	Resource          string `json:"resource"`
	ClaimID           string `json:"claimId"`
	CheckpointPresent bool   `json:"checkpointPresent"`
	Checkpoint        any    `json:"checkpoint,omitempty"`
}
type Selector struct {
	AuthorityID, ClaimID, Resource string
	Resources                      []string
	Actor                          *RemoteActor
}
type ClaimView struct {
	ClaimID             string    `json:"claimId"`
	Resources           []string  `json:"resources"`
	AgentID             string    `json:"agentId"`
	SessionID           string    `json:"sessionId"`
	WorkKey             string    `json:"workKey"`
	Guarantee           string    `json:"guarantee"`
	AuthorityID         string    `json:"authorityId"`
	Revision            int64     `json:"revision"`
	AcquiredAt          time.Time `json:"acquiredAt"`
	HeartbeatAt         time.Time `json:"heartbeatAt"`
	ExpiresAt           time.Time `json:"expiresAt"`
	LocalReplaceAllowed bool      `json:"localReplaceAllowed"`
	Active              bool      `json:"active"`
	CheckpointPresent   bool      `json:"checkpointPresent"`
	UnknownOperations   []string  `json:"unknownOperations,omitempty"`
	InstallationID      string    `json:"installationId,omitempty"`
	RestoreID           string    `json:"restoreId,omitempty"`
}

// CallerWorkKey returns the work key the caller supplied, or "" when the claim
// carries the default work key: its resources joined by ",".
func (v ClaimView) CallerWorkKey() string {
	if v.WorkKey == strings.Join(v.Resources, ",") {
		return ""
	}
	return v.WorkKey
}

type ResourceStatus struct {
	Resource string     `json:"resource"`
	State    string     `json:"state"`
	Claim    *ClaimView `json:"claim,omitempty"`
}
type Status struct {
	Claim     *ClaimView       `json:"claim,omitempty"`
	Claims    []ClaimView      `json:"claims"`
	Resources []ResourceStatus `json:"resources"`
}
type Renew struct {
	OperationID     string
	TTL             time.Duration
	RequestNotAfter time.Time
	// HoldUntil prevents a renewal from extending beyond the client's durable hold.
	HoldUntil         time.Time
	LegacyRequestHash string
}
type CheckpointRequest struct {
	OperationID       string
	TTL               time.Duration
	Data              json.RawMessage
	RequestNotAfter   time.Time
	HoldUntil         time.Time
	LegacyRequestHash string
}
type ReleaseRequest struct {
	OperationID, Reason string
	RequestNotAfter     time.Time
}
type TransferRequest struct {
	OperationID, SuccessorClaimID, SuccessorToken string
	ToAgent, ToSession, ToWorkKey                 string
	TTL                                           time.Duration
	RequestNotAfter                               time.Time
	// SuccessorCredentialPath is the durable token source used for exact remote replay.
	SuccessorCredentialPath string
	// SuccessorHandlePath is the client-local destination for the confirmed successor claim.
	SuccessorHandlePath string
}
type Receipt struct {
	OperationID string         `json:"operationId"`
	ClaimID     string         `json:"claimId"`
	Kind        string         `json:"kind"`
	RequestHash string         `json:"requestSha256"`
	Revision    int64          `json:"revision"`
	Idempotent  bool           `json:"idempotent"`
	Committed   bool           `json:"committed"`
	Result      map[string]any `json:"result,omitempty"`
}
type Verification struct {
	Claim             ClaimView `json:"claim"`
	UnknownOperations []string  `json:"unknownOperations,omitempty"`
}
type OperationIntent struct {
	OperationID, Kind, RequestHash string
	Request                        map[string]any
	RequestNotAfter                time.Time
	TTL                            time.Duration
}
type Started struct {
	OperationID string   `json:"operationId"`
	ClaimID     string   `json:"claimId"`
	Kind        string   `json:"kind"`
	Revision    int64    `json:"revision"`
	RequestHash string   `json:"requestSha256"`
	Completed   bool     `json:"completed"`
	Receipt     *Receipt `json:"receipt,omitempty"`
}
