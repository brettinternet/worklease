package authority

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/brettinternet/worklease/internal/config"
	"github.com/brettinternet/worklease/internal/handle"
	"github.com/brettinternet/worklease/internal/lease"
	"github.com/brettinternet/worklease/internal/reason"
)

const (
	protocolVersion             = "worklease-http/1"
	defaultHTTPRequestTimeout   = 30 * time.Second
	defaultWatchTimeoutHeadroom = 15 * time.Second
)

type RequestSpec struct {
	Path                   string
	Body                   []byte
	Kind                   string
	RequestID              string
	Mutating               bool
	Terminal               bool
	Invite                 string
	NewCredential          string
	NewClaimCredential     string
	ClaimCredential        string
	ParentRequestID        string
	EffectEvidence         json.RawMessage
	HandlePath             string
	ClaimID                string
	CredentialPath         string
	ClaimHandlePath        string
	ClaimCredentialPath    string
	NewClaimHandlePath     string
	NewClaimCredentialPath string
	TargetOperationID      string
	TargetHandlePath       string
	AutoRenewOwner         string
	PreviousClaimID        string
	PreviousToken          string
	PreviousRevision       int64
	PreviousExpiresAt      time.Time
}
type PeerCertificate struct {
	SHA256    string
	NotBefore time.Time
	NotAfter  time.Time
}

type Response struct {
	AuthorityID     string
	RestoreID       string
	AuthorityTime   time.Time
	Result          json.RawMessage
	Metadata        *MetadataResult
	PeerCertificate *PeerCertificate
}

type MetadataResult struct {
	AuthorityID               string    `json:"authorityId"`
	RestoreID                 string    `json:"restoreId"`
	SupportedProtocolVersions []string  `json:"supportedProtocolVersions"`
	AuthorityTime             time.Time `json:"authorityTime"`
	AdmittedPrefixes          *[]string `json:"admittedPrefixes,omitempty"`
	MaxTTLMicros              *int64    `json:"maxTTLMicros,omitempty"`
	MaxHoldMicros             *int64    `json:"maxHoldMicros,omitempty"`
}

type InstallationSelfResult struct {
	Role string `json:"role"`
}
type envelope struct {
	OK              bool            `json:"ok"`
	ProtocolVersion string          `json:"protocolVersion"`
	AuthorityID     string          `json:"authorityId"`
	RestoreID       string          `json:"restoreId"`
	AuthorityTime   time.Time       `json:"authorityTime"`
	Result          json.RawMessage `json:"result"`
	Error           *wireError      `json:"error"`
}
type wireError struct {
	Reason  string         `json:"reason"`
	Message string         `json:"message"`
	Details map[string]any `json:"details"`
}

type HTTPClient struct {
	profile        config.Profile
	http           *http.Client
	pending        PendingStore
	clock          *AuthorityClock
	requestTimeout time.Duration
	watchHeadroom  time.Duration
}

func NewHTTPClient(profile config.Profile, pending PendingStore, transport http.RoundTripper) (*HTTPClient, error) {
	if err := validateClientProfile(profile); err != nil {
		return nil, err
	}
	if pending == nil {
		return nil, reason.New(reason.ReasonStorageFailure, "explicit pending recovery store is required")
	}
	if files, ok := pending.(*FilePendingStore); ok {
		if err := files.validateDir(); err != nil {
			return nil, reason.New(reason.ReasonStorageFailure, err.Error())
		}
	}
	if transport == nil {
		transport = http.DefaultTransport
	}
	transport, err := withCertificatePin(profile, transport)
	if err != nil {
		return nil, err
	}
	return &HTTPClient{profile: profile, http: &http.Client{Transport: transport, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}, pending: pending, clock: NewAuthorityClock(nil)}, nil
}
func (c *HTTPClient) Profile() config.Profile { return c.profile }
func (c *HTTPClient) Clock() *AuthorityClock  { return c.clock }
func (c *HTTPClient) CloseIdleConnections() {
	if c == nil || c.http == nil {
		return
	}
	c.http.CloseIdleConnections()
}
func (c *HTTPClient) Close() error {
	c.CloseIdleConnections()
	return nil
}
func (c *HTTPClient) timeoutForRequest(path string, body []byte) time.Duration {
	timeout := c.requestTimeout
	if timeout <= 0 {
		timeout = defaultHTTPRequestTimeout
	}
	if path == "/v1/watch" && len(body) > 0 {
		var watchReq struct {
			TimeoutMicros int64 `json:"timeoutMicros"`
		}
		if json.Unmarshal(body, &watchReq) == nil && watchReq.TimeoutMicros > 0 {
			headroom := c.watchHeadroom
			if headroom <= 0 {
				headroom = defaultWatchTimeoutHeadroom
			}
			if watchTimeout := time.Duration(watchReq.TimeoutMicros)*time.Microsecond + headroom; watchTimeout > timeout {
				timeout = watchTimeout
			}
		}
	}
	return timeout
}
func (c *HTTPClient) Metadata(ctx context.Context) (Response, error) {
	resp, err := c.do(ctx, "GET", "/.well-known/worklease", nil, RequestSpec{})
	if err != nil {
		return Response{}, err
	}
	if err := c.validate(resp, true); err != nil {
		return Response{}, err
	}
	var metadata MetadataResult
	if err := decodeStrict(resp.Result, &metadata); err != nil || metadata.AuthorityID != "" && metadata.AuthorityID != resp.AuthorityID || metadata.RestoreID != "" && metadata.RestoreID != resp.RestoreID || metadata.MaxTTLMicros != nil && *metadata.MaxTTLMicros <= 0 || metadata.MaxHoldMicros != nil && *metadata.MaxHoldMicros <= 0 {
		return Response{}, reason.Invalid("remote metadata result is invalid")
	}
	metadata.AuthorityID, metadata.RestoreID, metadata.AuthorityTime = resp.AuthorityID, resp.RestoreID, resp.AuthorityTime
	if len(metadata.SupportedProtocolVersions) == 0 {
		metadata.SupportedProtocolVersions = []string{protocolVersion}
	}
	resp.Metadata = &metadata
	return resp, nil
}

func (c *HTTPClient) InstallationSelf(ctx context.Context) (InstallationSelfResult, error) {
	body, _ := json.Marshal(map[string]any{"protocolVersion": protocolVersion, "authorityId": c.profile.AuthorityID, "expectedRestoreId": c.profile.RestoreID})
	resp, err := c.Call(ctx, RequestSpec{Path: "/v1/installations/self", Body: body, Kind: "installation-self"})
	if err != nil {
		return InstallationSelfResult{}, err
	}
	var result InstallationSelfResult
	if err := decodeStrict(resp.Result, &result); err != nil || (result.Role != "read" && result.Role != "write" && result.Role != "admin") {
		return InstallationSelfResult{}, reason.Invalid("remote installation self result is invalid")
	}
	return result, nil
}

func (c *HTTPClient) Call(ctx context.Context, s RequestSpec) (Response, error) {
	mutation, known := remotePath(s.Path)
	if !known || mutation != s.Mutating || strings.Contains(s.Path, "?") || strings.Contains(s.Path, "#") {
		return Response{}, reason.Invalid("remote request path or mutation class is invalid")
	}
	public := s.Path == "/.well-known/worklease" || s.Path == "/healthz"
	previouslyStaged := false
	if !public && (c.profile.AuthorityID == "" || c.profile.RestoreID == "") {
		return Response{}, reason.New(reason.ReasonAuthorityMismatch, "remote profile identity is not pinned")
	}
	if s.Mutating {
		if c.clock.ResampleNeeded() {
			return Response{}, reason.New(reason.ReasonClockRegression, "authority time must be sampled before mutation")
		}
		if c.profile.AuthorityID == "" || c.profile.RestoreID == "" {
			return Response{}, reason.New(reason.ReasonAuthorityMismatch, "remote profile identity is not pinned")
		}
		deadline, deadlineErr := requestDeadline(s.Body)
		if deadlineErr != nil {
			return Response{}, deadlineErr
		}
		lower, lowerErr := c.clock.LowerBound()
		if lowerErr != nil || !deadline.After(lower) {
			return Response{}, reason.New(reason.ReasonReplayExpired, "remote request deadline has expired")
		}
		if s.ClaimCredential != "" && s.ClaimHandlePath == "" && s.ClaimCredentialPath == "" {
			return Response{}, reason.New(reason.ReasonCredentialUnsafe, "durable claim credential source is required")
		}
		if s.NewClaimCredential != "" && s.NewClaimHandlePath == "" && s.NewClaimCredentialPath == "" {
			return Response{}, reason.New(reason.ReasonCredentialUnsafe, "durable new-claim credential source is required")
		}
		if !validID(s.RequestID) {
			return Response{}, reason.Invalid("request ID must be 32 lowercase hex characters")
		}
		if len(s.Body) == 0 {
			return Response{}, reason.Invalid("mutation body is required")
		}
		sum := sha256.Sum256(s.Body)
		credentialRef := s.CredentialPath
		if credentialRef == "" {
			credentialRef = c.profile.Credential.Path
		}
		p := PendingRequest{RequestID: s.RequestID, OperationID: s.RequestID, Kind: s.Kind, Route: s.Path, TargetOperationID: s.TargetOperationID, CredentialRef: credentialRef, ClaimHandleRef: s.ClaimHandlePath, ClaimCredentialRef: s.ClaimCredentialPath, NewClaimHandleRef: s.NewClaimHandlePath, NewClaimCredentialRef: s.NewClaimCredentialPath, TargetHandleRef: s.TargetHandlePath, AuthorityID: c.profile.AuthorityID, Endpoint: c.profile.Endpoint, CertificateSHA256: c.profile.CertificateSHA256, ExpectedRestoreID: c.profile.RestoreID, RequestNotAfter: deadline, Request: s.Body, RequestSHA256: hex.EncodeToString(sum[:]), ParentRequestID: s.ParentRequestID, EffectEvidence: s.EffectEvidence, State: "pending"}
		previouslyStaged = c.requestPreviouslyStaged(p, s.HandlePath)
		if s.HandlePath != "" {
			replacement := handleReplacement{ClaimID: s.PreviousClaimID, Token: s.PreviousToken, Revision: s.PreviousRevision, ExpiresAt: s.PreviousExpiresAt}
			if err := persistHandleRequest(ctx, s.HandlePath, s.ClaimID, p, s.NewClaimCredential, replacement, c.profile.Name); err != nil {
				if !errors.Is(err, errHandlePending) || s.Kind == "operations/begin" {
					return Response{}, c.stagingFailure(err, previouslyStaged, "handle request could not be durably recorded")
				}
				if pending, readErr := handle.Read(s.HandlePath); readErr == nil && pending.PendingRequest != nil && pending.PendingRequest.Kind == "acquire" && s.Kind != "acquire" {
					return Response{}, pendingRecoveryFailure(s.HandlePath, pending.PendingRequest)
				}
				if err := c.pending.Save(p); err != nil {
					return Response{}, c.stagingFailure(err, previouslyStaged, "secondary remote request could not be durably recorded")
				}
			}
			if s.Kind == "acquire" && s.AutoRenewOwner != "" {
				if err := setHandleAutoRenewOwner(s.HandlePath, s.AutoRenewOwner); err != nil {
					return Response{}, c.stagingFailure(err, previouslyStaged, "automatic renewal state could not be durably recorded")
				}
			}
		} else if err := c.pending.Save(p); err != nil {
			return Response{}, c.stagingFailure(err, previouslyStaged, "remote request could not be durably recorded")
		}
	}
	method := "POST"
	if s.Body == nil {
		method = "GET"
	}
	resp, err := c.do(ctx, method, s.Path, s.Body, s)
	// Validate identity even when the application envelope reports an error;
	// an error from another authority must never reconcile this request. The
	// request already reached a server, so a mismatched response identity is
	// never evidence that this mutation did not commit.
	if resp.AuthorityID != "" {
		if identityErr := c.validate(resp, false); identityErr != nil {
			if s.Mutating {
				if classified := reason.As(identityErr); classified != nil {
					classified.With("commitState", "unknown")
				}
			}
			return Response{}, identityErr
		}
	}
	if err != nil {
		if s.Mutating && (resp.AuthorityID == "" || !reason.DefinitiveNoCommit(err)) {
			return Response{}, reason.New(reason.ReasonUnknownOutcome, "remote request outcome is uncertain").With("commitState", "unknown")
		}
		if s.Mutating {
			classified := reason.As(err)
			if previouslyStaged {
				if classified != nil {
					classified.With("commitState", "unknown")
				}
				return resp, err
			}
			if clearErr := c.finalize(s.RequestID, s.HandlePath); clearErr != nil {
				if classified != nil {
					classified.With("commitState", "not-committed").With("recoveryHint", "retry the same lifecycle command with the original inputs to clear the retained definitively rejected request")
				}
				return resp, err
			}
			if classified != nil {
				classified.With("commitState", "not-committed")
			}
		}
		return resp, err
	}
	return resp, nil
}

// finalize clears a request only after its typed result has been validated by
// the typed consumer and, where applicable, profile activation has succeeded.
func (c *HTTPClient) finalize(id string, handlePath string) error {
	if handlePath != "" {
		if err := clearHandleRequest(handlePath, id); err == nil {
			return nil
		} else if !errors.Is(err, errHandlePending) {
			return err
		}
	}
	return c.pending.Clear(id)
}

// Enroll performs metadata trust establishment, then writes the credential and
// exact request before sending it. The profile is returned only after success.
func (c *HTTPClient) Enroll(ctx context.Context, invite, label string, profilePath config.ProfilePaths) (config.Profile, lease.EnrollResult, error) {
	pending, err := c.pending.List()
	if err != nil {
		return config.Profile{}, lease.EnrollResult{}, err
	}
	var enrollment *PendingRequest
	for i := range pending {
		if pending[i].Kind != "enroll" {
			continue
		}
		if enrollment != nil {
			return config.Profile{}, lease.EnrollResult{}, reason.New(reason.ReasonCredentialSourceConflict, "multiple pending enrollments require explicit recovery")
		}
		copy := pending[i]
		enrollment = &copy
	}
	if enrollment != nil {
		if enrollment.CredentialRef != c.profile.Credential.Path {
			return config.Profile{}, lease.EnrollResult{}, reason.New(reason.ReasonCredentialUnsafe, "pending enrollment credential path conflicts with profile")
		}
		return c.ReplayEnrollment(ctx, enrollment.RequestID, invite, profilePath)
	}
	if c.profile.AuthorityID == "" {
		return config.Profile{}, lease.EnrollResult{}, reason.New(reason.ReasonAuthorityMismatch, "enrollment requires a pinned expected authority")
	}
	metadata, err := c.Metadata(ctx)
	if err != nil {
		return config.Profile{}, lease.EnrollResult{}, err
	}
	if c.profile.RestoreID != "" && metadata.RestoreID != c.profile.RestoreID {
		return config.Profile{}, lease.EnrollResult{}, reason.New(reason.ReasonAuthorityRestored, "remote authority incarnation does not match profile")
	}
	// Discovery establishes the immutable identities used by the durable
	// enrollment request and every subsequent profile request.
	c.profile.AuthorityID, c.profile.RestoreID = metadata.AuthorityID, metadata.RestoreID
	id, err := newID()
	if err != nil {
		return config.Profile{}, lease.EnrollResult{}, err
	}
	cred, err := newCredential()
	if err != nil {
		return config.Profile{}, lease.EnrollResult{}, err
	}
	if err := handle.StoreCredentialNoReplace(c.profile.Credential.Path, cred); err != nil {
		return config.Profile{}, lease.EnrollResult{}, err
	}
	deadline := metadata.AuthorityTime.Add(24 * time.Hour)
	body, _ := json.Marshal(map[string]any{"protocolVersion": protocolVersion, "authorityId": metadata.AuthorityID, "expectedRestoreId": metadata.RestoreID, "requestId": id, "requestNotAfter": deadline, "installationId": id, "label": label})
	spec := RequestSpec{Path: "/v1/enroll", Body: body, Kind: "enroll", RequestID: id, Mutating: true, Terminal: true, Invite: invite, NewCredential: cred}
	response, err := c.Call(ctx, spec)
	if err != nil {
		if _, pendingErr := c.pending.Load(id); errors.Is(pendingErr, os.ErrNotExist) {
			if removeErr := handle.RemoveOwnerPrivate(c.profile.Credential.Path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				return config.Profile{}, lease.EnrollResult{}, reason.New(reason.ReasonStorageFailure, "failed enrollment credential cleanup")
			}
		}
		return config.Profile{}, lease.EnrollResult{}, err
	}
	return c.activateEnrollment(id, response, profilePath)
}

func (c *HTTPClient) activateEnrollment(id string, response Response, profilePath config.ProfilePaths) (config.Profile, lease.EnrollResult, error) {
	var enrolled lease.EnrollResult
	if err := decodeResult(response.Result, &enrolled); err != nil {
		return config.Profile{}, lease.EnrollResult{}, err
	}
	if !validID(enrolled.InstallationID) || (enrolled.Role != "read" && enrolled.Role != "write" && enrolled.Role != "admin") || enrolled.EnrolledAt.IsZero() {
		return config.Profile{}, lease.EnrollResult{}, reason.Invalid("remote enrollment result is invalid")
	}
	out := config.Profile{Name: c.profile.Name, Endpoint: c.profile.Endpoint, AuthorityID: c.profile.AuthorityID, RestoreID: c.profile.RestoreID, CertificateSHA256: c.profile.CertificateSHA256, NextCertificateSHA256: c.profile.NextCertificateSHA256, AllowInsecureHTTP: c.profile.AllowInsecureHTTP, Credential: c.profile.Credential}
	if profilePath.Profiles == "" {
		return config.Profile{}, lease.EnrollResult{}, reason.New(reason.ReasonStorageFailure, "profile activation path is required")
	}
	profiles, defaultName, err := config.LoadProfiles(profilePath)
	if err != nil {
		return config.Profile{}, lease.EnrollResult{}, err
	}
	if existing, ok := profiles[out.Name]; ok {
		if existing.Endpoint != out.Endpoint || existing.AuthorityID != out.AuthorityID || existing.CertificateSHA256 != out.CertificateSHA256 {
			return config.Profile{}, lease.EnrollResult{}, reason.New(reason.ReasonAuthorityMismatch, "profile trust does not match invite artifact")
		}
		if existing.Credential.Path != out.Credential.Path {
			return config.Profile{}, lease.EnrollResult{}, reason.New(reason.ReasonCredentialUnsafe, "profile credential path collision")
		}
	}
	profiles[out.Name] = out
	if defaultName == "" {
		defaultName = out.Name
	}
	list := make([]config.Profile, 0, len(profiles))
	for _, profile := range profiles {
		list = append(list, profile)
	}
	if err := config.SaveProfiles(profilePath, list, defaultName); err != nil {
		return config.Profile{}, lease.EnrollResult{}, err
	}
	if err := c.finalize(id, ""); err != nil {
		return config.Profile{}, lease.EnrollResult{}, err
	}
	return out, enrolled, nil
}
func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
func newCredential() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
