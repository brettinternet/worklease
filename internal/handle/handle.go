// Package handle implements private, owner-only client lease handles.
package handle

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/brettinternet/worklease/internal/reason"
)

const (
	SchemaVersion       = 1
	RemoteSchemaVersion = 2
	MaxBytes            = 64 * 1024
	RemoteMaxBytes      = 1 * 1024 * 1024
	MaxCredentialBytes  = 4096
)

type PendingRequest struct {
	OperationID       string          `json:"operationId,omitempty"`
	Kind              string          `json:"kind"`
	AuthorityID       string          `json:"authorityId"`
	Endpoint          string          `json:"endpoint,omitempty"`
	CertificateSHA256 string          `json:"certificateSha256,omitempty"`
	ClaimID           string          `json:"claimId,omitempty"`
	RequestHash       string          `json:"requestSha256,omitempty"`
	RequestNotAfter   time.Time       `json:"requestNotAfter,omitempty"`
	ExpectedRestoreID string          `json:"expectedRestoreId,omitempty"`
	Request           []byte          `json:"request,omitempty"`
	ParentRequestID   string          `json:"parentRequestId,omitempty"`
	EffectEvidence    json.RawMessage `json:"effectEvidence,omitempty"`
	Inputs            map[string]any  `json:"inputs,omitempty"`
	SuccessorToken    string          `json:"successorToken,omitempty"`
}
type RecoveryRequest struct {
	OperationID       string          `json:"operationId"`
	TargetClaimID     string          `json:"targetClaimId,omitempty"`
	TargetOperationID string          `json:"targetOperationId,omitempty"`
	RequestHash       string          `json:"requestSha256,omitempty"`
	RequestNotAfter   time.Time       `json:"requestNotAfter,omitempty"`
	Outcome           string          `json:"outcome,omitempty"`
	Evidence          json.RawMessage `json:"evidence,omitempty"`
}
type Handle struct {
	SchemaVersion        int              `json:"schemaVersion"`
	AuthorityID          string           `json:"authorityId"`
	RestoreID            string           `json:"restoreId,omitempty"`
	AuthorityProfileName string           `json:"authorityProfileName,omitempty"`
	ClaimID              string           `json:"claimId"`
	Token                string           `json:"token"`
	Revision             int64            `json:"revision,omitempty"`
	Resources            []string         `json:"resources"`
	ExpiresAt            time.Time        `json:"expiresAt,omitempty"`
	AgentID              string           `json:"agentId"`
	SessionID            string           `json:"sessionId"`
	LocalReplaceAllowed  bool             `json:"localReplaceAllowed"`
	State                string           `json:"state"`
	PendingRequest       *PendingRequest  `json:"pendingRequest,omitempty"`
	RecoveryRequest      *RecoveryRequest `json:"recoveryRequest,omitempty"`
	HoldUntil            time.Time        `json:"holdUntil,omitempty"`
	AutoRenewOwner       string           `json:"autoRenewOwner,omitempty"`
}

func newHandleError(r, msg string) error { return reason.New(r, msg) }

// SymlinkAdvice names a symlinked component of path and, when it resolves, the
// equivalent resolved path, so operators fix the path instead of permissions.
func SymlinkAdvice(component, path string) string {
	message := fmt.Sprintf("path component %q is a symlink", component)
	if resolved, err := filepath.EvalSymlinks(component); err == nil {
		suffix, _ := filepath.Rel(component, path)
		message += fmt.Sprintf("; use resolved path %q", filepath.Join(resolved, suffix))
	}
	return message
}

// unsafeComponent explains a failed no-follow open of component within path.
func unsafeComponent(component, path, fallback string) error {
	if info, err := os.Lstat(component); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return newHandleError(reason.ReasonHandleUnsafe, SymlinkAdvice(component, path))
	}
	return newHandleError(reason.ReasonHandleUnsafe, fallback)
}
func validateToken(v string) error {
	if len(v) != 64 {
		return newHandleError(reason.ReasonCredentialMalformed, "credential is malformed")
	}
	b, err := hex.DecodeString(v)
	if err != nil || hex.EncodeToString(b) != v {
		return newHandleError(reason.ReasonCredentialMalformed, "credential is malformed")
	}
	return nil
}
func validID(v string) bool {
	if len(v) != 32 {
		return false
	}
	b, e := hex.DecodeString(v)
	return e == nil && hex.EncodeToString(b) == v
}
func validResource(v string) bool {
	return utf8.ValidString(v) && len(v) > 0 && len([]byte(v)) <= 1024 && !strings.ContainsAny(v, "\x00\r\n") && strings.TrimSpace(v) == v
}
func validateHandle(h Handle) error {
	if (h.SchemaVersion != SchemaVersion && h.SchemaVersion != RemoteSchemaVersion) || (h.State != "pending" && h.State != "ready") || !validID(h.AuthorityID) || (h.RestoreID != "" && (h.SchemaVersion != RemoteSchemaVersion || !validID(h.RestoreID))) || !validID(h.ClaimID) {
		return newHandleError(reason.ReasonHandleMalformed, "handle is malformed")
	}
	if err := validateToken(h.Token); err != nil {
		return newHandleError(reason.ReasonHandleMalformed, "handle is malformed")
	}
	if len(h.Resources) < 1 || len(h.Resources) > 32 {
		return newHandleError(reason.ReasonHandleMalformed, "handle is malformed")
	}
	seen := map[string]bool{}
	for _, r := range h.Resources {
		if !validResource(r) || seen[r] {
			return newHandleError(reason.ReasonHandleMalformed, "handle is malformed")
		}
		seen[r] = true
	}
	if h.AgentID == "" || h.SessionID == "" || !validPublicText(h.AgentID) || !validPublicText(h.SessionID) || (h.AutoRenewOwner != "" && !validID(h.AutoRenewOwner)) {
		return newHandleError(reason.ReasonHandleMalformed, "handle is malformed")
	}
	if name := h.AuthorityProfileName; name != "" && (h.SchemaVersion != RemoteSchemaVersion || !validPublicText(name) || name == "." || name == ".." || strings.ContainsAny(name, "/\\")) {
		return newHandleError(reason.ReasonHandleMalformed, "handle is malformed")
	}
	if h.State == "ready" && (h.Revision < 1 || h.ExpiresAt.IsZero() || h.PendingRequest != nil) {
		return newHandleError(reason.ReasonHandleMalformed, "handle is malformed")
	}
	if h.State == "pending" && h.PendingRequest == nil {
		return newHandleError(reason.ReasonHandleMalformed, "handle is malformed")
	}
	if p := h.PendingRequest; p != nil {
		if !validID(p.OperationID) || !validID(p.AuthorityID) || p.AuthorityID != h.AuthorityID || !validID(p.ClaimID) || p.ClaimID != h.ClaimID || (p.ExpectedRestoreID != "" && !validID(p.ExpectedRestoreID)) || p.RequestHash == "" || !validHash(p.RequestHash) || p.RequestNotAfter.IsZero() || p.Inputs == nil || len(p.Request) > MaxBytes {
			return newHandleError(reason.ReasonHandleMalformed, "handle is malformed")
		}
		switch p.Kind {
		case "acquire", "heartbeat", "checkpoint", "release", "transfer", "exec", "replace-file":
		default:
			return newHandleError(reason.ReasonHandleMalformed, "handle is malformed")
		}
		if p.Kind == "transfer" && validateToken(p.SuccessorToken) != nil {
			return newHandleError(reason.ReasonHandleMalformed, "handle is malformed")
		}
	}
	if r := h.RecoveryRequest; r != nil {
		targetPresent := r.TargetClaimID != "" || r.TargetOperationID != ""
		targetsValid := (r.TargetClaimID == "" || validID(r.TargetClaimID)) && (r.TargetOperationID == "" || validID(r.TargetOperationID))
		outcomeValid := r.Outcome == "" || r.Outcome == "observed-success" || r.Outcome == "observed-failure"
		if !validID(r.OperationID) || !targetPresent || !targetsValid || !outcomeValid || r.RequestHash == "" || !validHash(r.RequestHash) || r.RequestNotAfter.IsZero() {
			return newHandleError(reason.ReasonHandleMalformed, "handle is malformed")
		}
	}
	return nil
}
func validHash(v string) bool {
	if len(v) != 64 {
		return false
	}
	b, err := hex.DecodeString(v)
	return err == nil && hex.EncodeToString(b) == v
}
func validPublicText(v string) bool {
	return utf8.ValidString(v) && len([]byte(v)) <= 128 && !strings.ContainsAny(v, "\x00\r\n") && strings.TrimSpace(v) == v
}

func decode(data []byte) (Handle, error) {
	if err := rejectDuplicateJSONKeys(data); err != nil {
		return Handle{}, newHandleError(reason.ReasonHandleMalformed, "handle is malformed")
	}
	var h Handle
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(&h); err != nil {
		return Handle{}, newHandleError(reason.ReasonHandleMalformed, "handle is malformed")
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return Handle{}, newHandleError(reason.ReasonHandleMalformed, "handle is malformed")
	}
	if err := validateHandle(h); err != nil {
		return Handle{}, err
	}
	limit := MaxBytes
	if h.SchemaVersion == RemoteSchemaVersion {
		limit = RemoteMaxBytes
	}
	if len(data) > limit {
		return Handle{}, newHandleError(reason.ReasonHandleMalformed, "handle is oversized")
	}
	return h, nil
}

func Read(path string) (Handle, error) {
	parent, name, absolute, err := openParent(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Handle{}, newHandleError(reason.ReasonHandleMalformed, "handle is missing")
		}
		return Handle{}, err
	}
	defer parent.Close()
	st, err := validateParentFD(parent)
	if err != nil {
		return Handle{}, err
	}
	if err := verifyParentPath(absolute, identity(&st)); err != nil {
		return Handle{}, err
	}
	h, err := readAt(parent, name)
	if err != nil {
		return Handle{}, err
	}
	if err := verifyParentPath(absolute, identity(&st)); err != nil {
		return Handle{}, err
	}
	return h, nil
}
func rejectDuplicateJSONKeys(data []byte) error {
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.UseNumber()
	var visit func() error
	visit = func() error {
		token, err := dec.Token()
		if err != nil {
			return err
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := map[string]struct{}{}
			for dec.More() {
				keyToken, err := dec.Token()
				if err != nil {
					return err
				}
				key, ok := keyToken.(string)
				if !ok {
					return errors.New("object key is not a string")
				}
				if _, duplicate := seen[key]; duplicate {
					return errors.New("duplicate object key")
				}
				seen[key] = struct{}{}
				if err := visit(); err != nil {
					return err
				}
			}
			_, err = dec.Token()
			return err
		case '[':
			for dec.More() {
				if err := visit(); err != nil {
					return err
				}
			}
			_, err = dec.Token()
			return err
		default:
			return errors.New("invalid JSON delimiter")
		}
	}
	if err := visit(); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("trailing JSON")
	}
	return nil
}

func encoded(h Handle) ([]byte, error) {
	if err := validateHandle(h); err != nil {
		return nil, err
	}
	b, err := json.Marshal(h)
	if err != nil {
		return nil, newHandleError(reason.ReasonHandleMalformed, "handle is malformed")
	}
	b = append(b, '\n')
	limit := MaxBytes
	if h.SchemaVersion == RemoteSchemaVersion {
		limit = RemoteMaxBytes
	}
	if len(b) > limit {
		return nil, newHandleError(reason.ReasonHandleMalformed, "handle is oversized")
	}
	return b, nil
}

func Write(path string, h Handle) error {
	parent, name, absolute, err := openParent(path)
	if err != nil {
		return err
	}
	defer parent.Close()
	st, err := validateParentFD(parent)
	if err != nil {
		return err
	}
	if err := verifyParentPath(absolute, identity(&st)); err != nil {
		return err
	}
	if err := writeAt(parent, name, h); err != nil {
		return err
	}
	if err := verifyParentPath(absolute, identity(&st)); err != nil {
		return err
	}
	return nil
}

func Remove(path string) error {
	parent, name, absolute, err := openParent(path)
	if err != nil {
		return err
	}
	defer parent.Close()
	st, err := validateParentFD(parent)
	if err != nil {
		return err
	}
	if err := verifyParentPath(absolute, identity(&st)); err != nil {
		return err
	}
	if err := removeAt(parent, name); err != nil {
		return err
	}
	return verifyParentPath(absolute, identity(&st))
}

func ClearPending(path string, h *Handle) error {
	if h == nil {
		return nil
	}
	if h.Revision > 0 && !h.ExpiresAt.IsZero() {
		h.State, h.PendingRequest = "ready", nil
		return Write(path, *h)
	}
	return Remove(path)
}
