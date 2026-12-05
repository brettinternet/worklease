package authority

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/brettinternet/worklease/internal/config"
	"github.com/brettinternet/worklease/internal/handle"
	"github.com/brettinternet/worklease/internal/lease"
	"github.com/brettinternet/worklease/internal/reason"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type failingStore struct{}

func (failingStore) Save(PendingRequest) error              { return errors.New("disk full") }
func (failingStore) BindTrust(string, string, string) error { return errors.New("disk full") }
func (failingStore) Load(string) (PendingRequest, error) {
	return PendingRequest{}, errors.New("missing")
}
func (failingStore) Clear(string) error              { return nil }
func (failingStore) List() ([]PendingRequest, error) { return nil, nil }

type retainedFailingStore struct{ pending PendingRequest }

func (s retainedFailingStore) Save(PendingRequest) error {
	return reason.New(reason.ReasonStorageFailure, "pending request could not be written")
}
func (retainedFailingStore) BindTrust(string, string, string) error { return nil }
func (s retainedFailingStore) Load(string) (PendingRequest, error)  { return s.pending, nil }
func (retainedFailingStore) Clear(string) error                     { return nil }
func (s retainedFailingStore) List() ([]PendingRequest, error) {
	return []PendingRequest{s.pending}, nil
}

func profileForTest(t *testing.T) config.Profile {
	return config.Profile{Name: "remote", Endpoint: "https://authority.example", AuthorityID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", RestoreID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Credential: config.CredentialDescriptor{Path: t.TempDir() + "/credential"}}
}
func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json; charset=utf-8"}}, Body: io.NopCloser(strings.NewReader(body))}
}

// Transfer must not turn a read-only metadata timeout into an uncertain mutation.
func TestTransferMetadataTimeoutIsNotCommitted(t *testing.T) {
	t.Parallel()
	pending := NewFilePendingStore(filepath.Join(t.TempDir(), "pending"))
	client, err := NewHTTPClient(profileForTest(t), pending, roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path != "/.well-known/worklease" {
			t.Errorf("metadata timeout dispatched %s", request.URL.Path)
		}
		return nil, context.DeadlineExceeded
	}))
	if err != nil {
		t.Fatal(err)
	}
	remote, err := NewRemoteAuthority(client)
	if err != nil {
		t.Fatal(err)
	}
	_, err = remote.Transfer(context.Background(), lease.Credentials{}, lease.TransferRequest{OperationID: strings.Repeat("d", 32)})
	classified := reason.As(err)
	if classified == nil || classified.Reason != reason.ReasonRemoteTransportFailure || classified.Details["commitState"] != "not-committed" {
		t.Fatalf("metadata failure lost its definite state: %v", err)
	}
	if records, err := pending.List(); err != nil || len(records) != 0 {
		t.Fatalf("metadata failure staged requests: count=%d err=%v", len(records), err)
	}
	// An earlier staged attempt of the same operation may have committed.
	if err := pending.Save(pendingForTest(strings.Repeat("d", 32), "transfer", "/v1/claims/transfer", []byte(`{}`), profileForTest(t))); err != nil {
		t.Fatal(err)
	}
	_, err = remote.Transfer(context.Background(), lease.Credentials{}, lease.TransferRequest{OperationID: strings.Repeat("d", 32)})
	if classified := reason.As(err); classified == nil || classified.Details["commitState"] == "not-committed" {
		t.Fatalf("metadata failure hid a staged attempt: %v", err)
	}
}

func TestRemoteMutationWritesBeforeDispatchAndRetainsUncertainty(t *testing.T) {
	p := profileForTest(t)
	calls := 0
	c, err := NewHTTPClient(p, failingStore{}, roundTripFunc(func(*http.Request) (*http.Response, error) { calls++; return response(200, `{}`), nil }))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Clock().Sample(time.Now().UTC(), time.Now().Add(-time.Millisecond), time.Now()); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"requestNotAfter":"2099-01-01T00:00:00Z"}`)
	_, err = c.Call(context.Background(), RequestSpec{Path: "/v1/claims/release", Kind: "release", RequestID: "cccccccccccccccccccccccccccccccc", Body: body, Mutating: true})
	if err == nil || calls != 0 {
		t.Fatalf("write failure dispatched: err=%v calls=%d", err, calls)
	}
	if classified := reason.As(err); classified == nil || classified.Reason != reason.ReasonStorageFailure || classified.Details["commitState"] != "not-committed" {
		t.Fatalf("staging failure classification=%v", err)
	}

	store := NewFilePendingStore(t.TempDir())
	c, err = NewHTTPClient(p, store, roundTripFunc(func(*http.Request) (*http.Response, error) { calls++; return nil, errors.New("connection reset") }))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Clock().Sample(time.Now().UTC(), time.Now().Add(-time.Millisecond).UTC(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	_, err = c.Call(context.Background(), RequestSpec{Path: "/v1/claims/release", Kind: "release", RequestID: "dddddddddddddddddddddddddddddddd", Body: body, Mutating: true})
	if err == nil {
		t.Fatal("transport uncertainty was swallowed")
	}
	pending, err := store.Load("dddddddddddddddddddddddddddddddd")
	if err != nil || pending.State != "pending" {
		t.Fatalf("pending evidence lost: %#v %v", pending, err)
	}
}

func TestPreviouslyStagedRequestFailureRemainsUnknown(t *testing.T) {
	p := profileForTest(t)
	body := []byte(`{"requestNotAfter":"2099-01-01T00:00:00Z"}`)
	sum := sha256.Sum256(body)
	pending := PendingRequest{RequestID: strings.Repeat("c", 32), Request: body, RequestSHA256: hex.EncodeToString(sum[:])}
	calls := 0
	client, err := NewHTTPClient(p, retainedFailingStore{pending: pending}, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("must not dispatch")
	}))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := client.Clock().Sample(now, now, now); err != nil {
		t.Fatal(err)
	}
	_, err = client.Call(context.Background(), RequestSpec{Path: "/v1/claims/release", Kind: "release", RequestID: pending.RequestID, Body: body, Mutating: true})
	classified := reason.As(err)
	if classified == nil || classified.Reason != reason.ReasonStorageFailure || classified.Details["commitState"] != "unknown" || calls != 0 {
		t.Fatalf("retry staging failure=%v calls=%d", err, calls)
	}
}

func TestSecondaryPendingCollisionIsClassifiedWithoutDispatch(t *testing.T) {
	p := profileForTest(t)
	store := NewFilePendingStore(t.TempDir())
	requestID := strings.Repeat("c", 32)
	body := []byte(`{"requestNotAfter":"2099-01-01T00:00:00Z","private":"do-not-expose"}`)
	sum := sha256.Sum256(body)
	old := PendingRequest{RequestID: requestID, OperationID: requestID, Kind: "release", Route: "/v1/claims/release", AuthorityID: p.AuthorityID, Endpoint: p.Endpoint, ExpectedRestoreID: p.RestoreID, RequestNotAfter: time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC), Request: body, RequestSHA256: hex.EncodeToString(sum[:]), State: "pending"}
	if err := store.Save(old); err != nil {
		t.Fatal(err)
	}
	calls := 0
	client, err := NewHTTPClient(p, store, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("must not dispatch")
	}))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := client.Clock().Sample(now, now, now); err != nil {
		t.Fatal(err)
	}
	changed := []byte(`{"requestNotAfter":"2099-01-01T00:00:00Z","private":"changed"}`)
	_, err = client.Call(context.Background(), RequestSpec{Path: "/v1/claims/release", Kind: "release", RequestID: requestID, Body: changed, Mutating: true})
	classified := reason.As(err)
	if classified == nil || classified.Reason != reason.ReasonOperationRequestMismatch || classified.Details["commitState"] != "not-committed" || calls != 0 {
		t.Fatalf("collision classification=%v calls=%d", err, calls)
	}
	preserved, loadErr := store.Load(requestID)
	if loadErr != nil || !bytes.Equal(preserved.Request, old.Request) || preserved.RequestSHA256 != old.RequestSHA256 {
		t.Fatalf("older pending request changed: %#v err=%v", preserved, loadErr)
	}
	if strings.Contains(err.Error(), "do-not-expose") || strings.Contains(err.Error(), "changed") {
		t.Fatalf("private request leaked: %v", err)
	}
	_, err = (&RemoteAuthority{Client: client}).Execute(context.Background(), RequestSpec{Path: "/v1/claims/release", Kind: "release", RequestID: requestID, Body: changed, Mutating: true})
	preserved, loadErr = store.Load(requestID)
	if reason.As(err) == nil || loadErr != nil || !bytes.Equal(preserved.Request, old.Request) {
		t.Fatalf("authority wrapper changed older pending request: err=%v pending=%#v load=%v", err, preserved, loadErr)
	}
}

func TestPendingAcquireBlocksLifecycleBeforeDispatch(t *testing.T) {
	p := profileForTest(t)
	root := t.TempDir()
	if err := handle.EnsureOwnerPrivateDir(root); err != nil {
		t.Fatal(err)
	}
	handlePath := root + "/claim.json"
	pendingID := strings.Repeat("a", 32)
	h := handle.Handle{SchemaVersion: handle.RemoteSchemaVersion, AuthorityID: p.AuthorityID, ClaimID: pendingID, Token: strings.Repeat("b", 64), Resources: []string{"coordination:test"}, AgentID: "agent", SessionID: "session", State: "pending", PendingRequest: &handle.PendingRequest{OperationID: pendingID, Kind: "acquire", AuthorityID: p.AuthorityID, Endpoint: p.Endpoint, ClaimID: pendingID, RequestHash: strings.Repeat("c", 64), RequestNotAfter: time.Now().Add(time.Hour), ExpectedRestoreID: p.RestoreID, Request: []byte(`{"requestNotAfter":"2099-01-01T00:00:00Z"}`), Inputs: map[string]any{"request": "retained"}}}
	if err := handle.Write(handlePath, h); err != nil {
		t.Fatal(err)
	}
	calls := 0
	client, err := NewHTTPClient(p, NewFilePendingStore(root+"/pending"), roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("must not dispatch")
	}))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := client.Clock().Sample(now, now, now); err != nil {
		t.Fatal(err)
	}
	for i, test := range []struct{ kind, path string }{{"heartbeat", "/v1/claims/heartbeat"}, {"checkpoint", "/v1/claims/checkpoint"}, {"release", "/v1/claims/release"}, {"transfer", "/v1/claims/transfer"}} {
		requestID := strings.Repeat([]string{"d", "e", "f", "1"}[i], 32)
		_, callErr := client.Call(context.Background(), RequestSpec{Path: test.path, Kind: test.kind, RequestID: requestID, Body: []byte(`{"requestNotAfter":"2099-01-01T00:00:00Z"}`), Mutating: true, HandlePath: handlePath, ClaimID: pendingID})
		classified := reason.As(callErr)
		if classified == nil || classified.Reason != reason.ReasonRecoveryRequired || classified.Details["operationId"] != pendingID || classified.Details["pendingPath"] != handlePath || classified.Details["commitState"] != "not-committed" {
			t.Fatalf("%s refusal=%v", test.kind, callErr)
		}
	}
	if calls != 0 {
		t.Fatalf("blocked lifecycle requests dispatched %d times", calls)
	}
	preserved, err := handle.Read(handlePath)
	if err != nil || preserved.PendingRequest == nil || preserved.PendingRequest.OperationID != pendingID {
		t.Fatalf("pending acquire changed: %#v err=%v", preserved, err)
	}
}

func TestRemoteRejectsRedirectAndValidatesEnvelope(t *testing.T) {
	p := profileForTest(t)
	c, err := NewHTTPClient(p, NewFilePendingStore(t.TempDir()), roundTripFunc(func(*http.Request) (*http.Response, error) { return response(302, `<a>`), nil }))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Metadata(context.Background()); err == nil {
		t.Fatal("redirect followed/accepted")
	}
	c, err = NewHTTPClient(p, NewFilePendingStore(t.TempDir()), roundTripFunc(func(*http.Request) (*http.Response, error) {
		return response(200, `{"ok":true,"protocolVersion":"worklease-http/1","authorityId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","restoreId":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","authorityTime":"2026-01-01T00:00:00Z","result":{},"extra":1}`), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Metadata(context.Background()); err == nil {
		t.Fatal("unknown envelope field accepted")
	}
}

func TestMetadataDecodesOptionalPrefixesAndOldServers(t *testing.T) {
	p := profileForTest(t)
	for _, test := range []struct {
		name, result string
		wantPrefixes bool
		wantTTL      int64
		wantHold     int64
		wantErr      bool
	}{
		{name: "old server", result: `{}`, wantPrefixes: false},
		{name: "prefixes only", result: `{"authorityId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","restoreId":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","supportedProtocolVersions":["worklease-http/1"],"authorityTime":"2026-01-01T00:00:00Z","admittedPrefixes":["coordination:"]}`, wantPrefixes: true},
		{name: "prefixes and bounds", result: `{"authorityId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","restoreId":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","supportedProtocolVersions":["worklease-http/1"],"authorityTime":"2026-01-01T00:00:00Z","admittedPrefixes":["coordination:"],"maxTTLMicros":60000000,"maxHoldMicros":86400000000}`, wantPrefixes: true, wantTTL: 60000000, wantHold: 86400000000},
		{name: "non-positive maxHoldMicros", result: `{"authorityId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","restoreId":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","supportedProtocolVersions":["worklease-http/1"],"authorityTime":"2026-01-01T00:00:00Z","maxHoldMicros":0}`, wantErr: true},
		{name: "negative maxTTLMicros", result: `{"authorityId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","restoreId":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","supportedProtocolVersions":["worklease-http/1"],"authorityTime":"2026-01-01T00:00:00Z","maxTTLMicros":-1}`, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, err := NewHTTPClient(p, NewFilePendingStore(t.TempDir()), roundTripFunc(func(*http.Request) (*http.Response, error) {
				return response(200, `{"ok":true,"protocolVersion":"worklease-http/1","authorityId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","restoreId":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","authorityTime":"2026-01-01T00:00:00Z","result":`+test.result+`}`), nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			metadata, err := c.Metadata(context.Background())
			if test.wantErr {
				if reason.As(err) == nil || reason.As(err).Reason != reason.ReasonInvalidArgument {
					t.Fatalf("expected invalid-argument, got metadata=%#v err=%v", metadata.Metadata, err)
				}
				return
			}
			if err != nil || metadata.Metadata == nil || (metadata.Metadata.AdmittedPrefixes != nil) != test.wantPrefixes {
				t.Fatalf("metadata=%#v err=%v", metadata.Metadata, err)
			}
			if (test.wantTTL > 0) != (metadata.Metadata.MaxTTLMicros != nil) || (test.wantTTL > 0 && *metadata.Metadata.MaxTTLMicros != test.wantTTL) {
				t.Fatalf("maxTTLMicros=%v want=%d", metadata.Metadata.MaxTTLMicros, test.wantTTL)
			}
			if (test.wantHold > 0) != (metadata.Metadata.MaxHoldMicros != nil) || (test.wantHold > 0 && *metadata.Metadata.MaxHoldMicros != test.wantHold) {
				t.Fatalf("maxHoldMicros=%v want=%d", metadata.Metadata.MaxHoldMicros, test.wantHold)
			}
		})
	}
}

func TestRemoteErrorPreservesSafeDetails(t *testing.T) {
	p := profileForTest(t)
	credential := strings.Repeat("c", 64)
	if err := handle.StoreCredentialNoReplace(p.Credential.Path, credential); err != nil {
		t.Fatal(err)
	}
	store := NewFilePendingStore(t.TempDir())
	authorityTime := time.Now().UTC()
	c, err := NewHTTPClient(p, store, roundTripFunc(func(*http.Request) (*http.Response, error) {
		body := fmt.Sprintf(`{"ok":false,"protocolVersion":"worklease-http/1","authorityId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","restoreId":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","authorityTime":%q,"error":{"reason":"resource-not-enrolled","message":"redacted","details":{"admittedPrefixes":["coordination:"]}}}`, authorityTime.Format(time.RFC3339Nano))
		return response(403, body), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Call(context.Background(), RequestSpec{Path: "/v1/claims/list", Body: []byte(`{}`), Kind: "list"})
	classified := reason.As(err)
	if classified == nil || classified.Reason != reason.ReasonResourceNotEnrolled || classified.Details["admittedPrefixes"] == nil {
		t.Fatalf("error=%#v", err)
	}
	now := authorityTime
	if err := c.Clock().Sample(now, now, now); err != nil {
		t.Fatal(err)
	}
	requestID := strings.Repeat("d", 32)
	_, err = c.Call(context.Background(), RequestSpec{Path: "/v1/claims/release", Kind: "release", RequestID: requestID, Body: []byte(`{"requestNotAfter":"2099-01-01T00:00:00Z"}`), Mutating: true})
	classified = reason.As(err)
	if classified == nil || classified.Reason != reason.ReasonResourceNotEnrolled || classified.Details["commitState"] != "not-committed" {
		t.Fatalf("definitive mutation rejection=%#v", err)
	}
	if _, loadErr := store.Load(requestID); !errors.Is(loadErr, os.ErrNotExist) {
		t.Fatalf("definitively rejected request retained: %v", loadErr)
	}

	retryID := strings.Repeat("e", 32)
	retryBody := []byte(`{"requestNotAfter":"2099-01-01T00:00:00Z"}`)
	retryHash := sha256.Sum256(retryBody)
	previouslyDispatched := PendingRequest{RequestID: retryID, OperationID: retryID, Kind: "release", Route: "/v1/claims/release", AuthorityID: p.AuthorityID, Endpoint: p.Endpoint, ExpectedRestoreID: p.RestoreID, RequestNotAfter: time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC), Request: retryBody, RequestSHA256: hex.EncodeToString(retryHash[:]), State: "pending"}
	if err := store.Save(previouslyDispatched); err != nil {
		t.Fatal(err)
	}
	_, err = c.Call(context.Background(), RequestSpec{Path: "/v1/claims/release", Kind: "release", RequestID: retryID, Body: retryBody, Mutating: true})
	classified = reason.As(err)
	if classified == nil || classified.Reason != reason.ReasonResourceNotEnrolled || classified.Details["commitState"] != "unknown" {
		t.Fatalf("previously dispatched rejection=%#v", err)
	}
	preserved, loadErr := store.Load(retryID)
	if loadErr != nil || !bytes.Equal(preserved.Request, retryBody) || preserved.RequestSHA256 != previouslyDispatched.RequestSHA256 {
		t.Fatalf("previously dispatched request was cleared: %#v err=%v", preserved, loadErr)
	}
}

func TestRemoteAlreadyClaimedPreservesOnlyBoundedHolderProjection(t *testing.T) {
	p := profileForTest(t)
	if err := handle.StoreCredential(p.Credential.Path, strings.Repeat("9", 64)); err != nil {
		t.Fatal(err)
	}
	store := NewFilePendingStore(t.TempDir())
	authorityTime := time.Now().UTC()
	holderID := strings.Repeat("a", 32)
	body := fmt.Sprintf(`{"ok":false,"protocolVersion":"worklease-http/1","authorityId":%q,"restoreId":%q,"authorityTime":%q,"error":{"reason":"already-claimed","message":"private wire message","details":{"resource":"coordination:busy","holder":{"claimId":%q,"resources":["coordination:busy","coordination:other"],"sessionId":"holder-session","agentId":"holder-agent","workKey":"holder-work","expiresAt":"2026-09-12T00:00:00.000000Z","token":"%s","checkpoint":{"private":"evidence"},"unexpected":"drop"}}}}`, p.AuthorityID, p.RestoreID, authorityTime.Format(time.RFC3339Nano), holderID, strings.Repeat("b", 64))
	client, err := NewHTTPClient(p, store, roundTripFunc(func(*http.Request) (*http.Response, error) { return response(409, body), nil }))
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Clock().Sample(authorityTime, authorityTime, authorityTime); err != nil {
		t.Fatal(err)
	}
	_, err = client.Call(context.Background(), RequestSpec{Path: "/v1/claims/list", Kind: "list"})
	classified := reason.As(err)
	if classified == nil || classified.Reason != reason.ReasonAlreadyClaimed || classified.Details["resource"] != "coordination:busy" {
		t.Fatalf("remote contention=%#v", err)
	}
	holder, ok := classified.Details["holder"].(map[string]any)
	if classified.Message != "resource is already claimed" {
		t.Fatalf("contention message=%q", classified.Message)
	}
	if !ok || len(holder) != 6 || holder["sessionId"] != "holder-session" || fmt.Sprint(holder["resources"]) != "[coordination:busy coordination:other]" || holder["claimId"] != holderID || holder["agentId"] != "holder-agent" || holder["workKey"] != "holder-work" {
		t.Fatalf("holder=%#v", classified.Details["holder"])
	}
	if _, present := holder["token"]; present {
		t.Fatal("holder credential survived HTTP projection")
	}
}

func TestRemoteAlreadyClaimedDropsMalformedHolderFieldsButKeepsResource(t *testing.T) {
	p := profileForTest(t)
	if err := handle.StoreCredential(p.Credential.Path, strings.Repeat("9", 64)); err != nil {
		t.Fatal(err)
	}
	authorityTime := time.Now().UTC()
	holderID := strings.Repeat("a", 32)
	body := fmt.Sprintf(`{"ok":false,"protocolVersion":"worklease-http/1","authorityId":%q,"restoreId":%q,"authorityTime":%q,"error":{"reason":"already-claimed","message":"ignored","details":{"resource":"coordination:busy","holder":{"claimId":%q,"resources":["coordination:busy","bad\nresource"],"sessionId":"bad\nsession","agentId":"bad\nfield","workKey":"%s","expiresAt":"not-a-time","private":"drop"}}}}`, p.AuthorityID, p.RestoreID, authorityTime.Format(time.RFC3339Nano), holderID, strings.Repeat("x", 1025))
	client, err := NewHTTPClient(p, NewFilePendingStore(t.TempDir()), roundTripFunc(func(*http.Request) (*http.Response, error) { return response(409, body), nil }))
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Clock().Sample(authorityTime, authorityTime, authorityTime); err != nil {
		t.Fatal(err)
	}
	_, err = client.Call(context.Background(), RequestSpec{Path: "/v1/claims/list", Kind: "list"})
	classified := reason.As(err)
	if classified == nil || classified.Reason != reason.ReasonAlreadyClaimed || classified.Details["resource"] != "coordination:busy" {
		t.Fatalf("malformed contention=%#v", err)
	}
	holder, ok := classified.Details["holder"].(map[string]any)
	if !ok || len(holder) != 1 || holder["claimId"] != holderID {
		t.Fatalf("valid holder fields did not survive malformed optionals: %#v", classified.Details["holder"])
	}
}

func TestAuthorityTimeIsConservativeUnderAsymmetricLatency(t *testing.T) {
	current := time.Date(2026, 1, 1, 0, 0, 10, 0, time.UTC)
	c := NewAuthorityClock(func() time.Time { return current })
	sent := current.Add(-2 * time.Second)
	received := current
	authority := current.Add(-1500 * time.Millisecond)
	if err := c.Sample(authority, sent, received); err != nil {
		t.Fatal(err)
	}
	lower, err := c.LowerBound()
	if err != nil {
		t.Fatal(err)
	}
	if !lower.Equal(current.Add(-1500 * time.Millisecond)) {
		t.Fatalf("lower bound=%s", lower)
	}
	upper, err := c.UpperBound()
	if err != nil || !upper.Equal(current.Add(500*time.Millisecond)) {
		t.Fatalf("upper bound=%s err=%v", upper, err)
	}
	deadline, err := c.RequestNotAfter()
	if err != nil || !deadline.Equal(lower.Add(24*time.Hour)) {
		t.Fatalf("deadline=%s err=%v", deadline, err)
	}
	if c.ShouldRenew(current, 2*time.Second) {
		t.Fatal("renewed before half ttl")
	}
	if !c.CanStart(current, 2*time.Second) {
		t.Fatal("stopped work before three-quarter ttl")
	}
	if c.DispatchAllowedFromSample(time.Second) {
		t.Fatal("response latency extended the authority-time ttl")
	}
}

// A canceled caller must not wait indefinitely for another process's handle lock.
func TestHandleStagingHonorsCanceledContextWhileLockHeld(t *testing.T) {
	p := profileForTest(t)
	root := t.TempDir()
	if err := handle.EnsureOwnerPrivateDir(root); err != nil {
		t.Fatal(err)
	}
	handlePath := root + "/claim.json"
	held, err := handle.AcquireLock(context.Background(), handlePath+".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	client, err := NewHTTPClient(p, NewFilePendingStore(root+"/pending"), roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("must not dispatch")
	}))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := client.Clock().Sample(now, now, now); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = client.Call(ctx, RequestSpec{Path: "/v1/claims/heartbeat", Kind: "heartbeat", RequestID: strings.Repeat("d", 32), Body: []byte(`{"requestNotAfter":"2099-01-01T00:00:00Z"}`), Mutating: true, HandlePath: handlePath, ClaimID: strings.Repeat("a", 32)})
	if err == nil {
		t.Fatal("staging succeeded without the handle lock")
	}
}

type closeTrackingTransport struct {
	fn     func(*http.Request) (*http.Response, error)
	closed atomic.Int32
}

func (t *closeTrackingTransport) RoundTrip(r *http.Request) (*http.Response, error) { return t.fn(r) }
func (t *closeTrackingTransport) CloseIdleConnections()                             { t.closed.Add(1) }

func TestHTTPClientDefaultTimeoutWatchHeadroomAndCloseIdle(t *testing.T) {
	t.Parallel()
	p := profileForTest(t)
	if err := handle.StoreCredential(p.Credential.Path, strings.Repeat("9", 64)); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	okBody := fmt.Sprintf(`{"ok":true,"protocolVersion":"worklease-http/1","authorityId":%q,"restoreId":%q,"authorityTime":%q,"result":{}}`, p.AuthorityID, p.RestoreID, now.Format(time.RFC3339Nano))

	var seenRemaining time.Duration
	transport := &closeTrackingTransport{fn: func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		if !ok {
			return nil, errors.New("missing request deadline")
		}
		seenRemaining = time.Until(deadline)
		return response(200, okBody), nil
	}}
	client, err := NewHTTPClient(p, NewFilePendingStore(t.TempDir()), transport)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Clock().Sample(now, now, now); err != nil {
		t.Fatal(err)
	}

	// Ordinary RPC gets a bounded default deadline (~30s).
	if _, err := client.Call(context.Background(), RequestSpec{Path: "/v1/claims/list", Kind: "list"}); err != nil {
		t.Fatalf("list: %v", err)
	}
	if seenRemaining <= 20*time.Second || seenRemaining > defaultHTTPRequestTimeout+time.Second {
		t.Fatalf("ordinary RPC deadline remaining=%s, want ~%s", seenRemaining, defaultHTTPRequestTimeout)
	}

	// /v1/watch gets watch timeout + headroom when longer than the default timeout.
	watchBody, _ := json.Marshal(map[string]any{"timeoutMicros": (60 * time.Second).Microseconds()})
	if _, err := client.Call(context.Background(), RequestSpec{Path: "/v1/watch", Kind: "watch", Body: watchBody}); err != nil {
		t.Fatalf("watch: %v", err)
	}
	wantWatch := 60*time.Second + defaultWatchTimeoutHeadroom
	if seenRemaining < wantWatch-2*time.Second || seenRemaining > wantWatch+time.Second {
		t.Fatalf("watch deadline remaining=%s, want ~%s", seenRemaining, wantWatch)
	}

	// A timed-out mutating call reports unknown-outcome with commitState: unknown and retains pending state.
	blockingTransport := &closeTrackingTransport{fn: func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}}
	pendingStore := NewFilePendingStore(t.TempDir())
	timeoutClient, err := NewHTTPClient(p, pendingStore, blockingTransport)
	if err != nil {
		t.Fatal(err)
	}
	timeoutClient.requestTimeout = 20 * time.Millisecond
	if err := timeoutClient.Clock().Sample(now, now, now); err != nil {
		t.Fatal(err)
	}
	// Read timeout surfaces as remote-transport-failure with transport=timeout.
	_, err = timeoutClient.Call(context.Background(), RequestSpec{Path: "/v1/claims/list", Kind: "list"})
	classified := reason.As(err)
	if classified == nil || classified.Reason != reason.ReasonRemoteTransportFailure || classified.Details["transport"] != "timeout" {
		t.Fatalf("read timeout=%#v", err)
	}
	// Mutating timeout surfaces as unknown-outcome / commitState: unknown and keeps pending record.
	reqID := strings.Repeat("f", 32)
	_, err = timeoutClient.Call(context.Background(), RequestSpec{Path: "/v1/claims/release", Kind: "release", RequestID: reqID, Body: []byte(`{"requestNotAfter":"2099-01-01T00:00:00Z"}`), Mutating: true})
	classified = reason.As(err)
	if classified == nil || classified.Reason != reason.ReasonUnknownOutcome || classified.Details["commitState"] != "unknown" {
		t.Fatalf("mutating timeout=%#v", err)
	}
	if _, loadErr := pendingStore.Load(reqID); loadErr != nil {
		t.Fatalf("timed-out mutating request was not retained: %v", loadErr)
	}

	// Close() closes idle connections on the underlying transport.
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if transport.closed.Load() != 1 {
		t.Fatalf("CloseIdleConnections calls=%d, want 1", transport.closed.Load())
	}
}

func TestActivateGrantHandlePreservesPendingExpectedRestoreID(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := handle.EnsureOwnerPrivateDir(root); err != nil {
		t.Fatal(err)
	}
	handlePath := filepath.Join(root, "claim.json")
	authorityID := strings.Repeat("a", 32)
	claimID := strings.Repeat("b", 32)
	expectedRestoreID := strings.Repeat("c", 32)
	reqBody, err := json.Marshal(map[string]any{
		"authorityId": authorityID,
		"claimId":     claimID,
		"agentId":     "agent-1",
		"sessionId":   "session-1",
		"workKey":     "work-1",
		"resources":   []string{"coordination:restore-fallback"},
	})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(reqBody)
	initial := handle.Handle{
		SchemaVersion: handle.RemoteSchemaVersion,
		AuthorityID:   authorityID,
		RestoreID:     "", // intentionally empty to exercise PendingRequest.ExpectedRestoreID fallback
		ClaimID:       claimID,
		Token:         strings.Repeat("d", 64),
		Resources:     []string{"coordination:restore-fallback"},
		AgentID:       "agent-1",
		SessionID:     "session-1",
		State:         "pending",
		PendingRequest: &handle.PendingRequest{
			OperationID:       claimID,
			Kind:              "acquire",
			AuthorityID:       authorityID,
			ClaimID:           claimID,
			ExpectedRestoreID: expectedRestoreID,
			RequestHash:       hex.EncodeToString(sum[:]),
			RequestNotAfter:   time.Now().UTC().Add(time.Hour),
			Request:           reqBody,
			Inputs:            map[string]any{"expectedRestoreId": expectedRestoreID},
		},
	}
	if err := handle.Write(handlePath, initial); err != nil {
		t.Fatal(err)
	}
	grant := lease.Grant{
		AuthorityID: authorityID,
		RestoreID:   "", // intentionally empty on grant
		ClaimID:     claimID,
		Revision:    1,
		Resources:   []string{"coordination:restore-fallback"},
		ExpiresAt:   time.Now().UTC().Add(time.Minute),
		AgentID:     "agent-1",
		SessionID:   "session-1",
		WorkKey:     "work-1",
	}
	if err := activateGrantHandle(handlePath, grant); err != nil {
		t.Fatalf("activateGrantHandle: %v", err)
	}
	got, err := handle.Read(handlePath)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "ready" || got.PendingRequest != nil {
		t.Fatalf("activated handle state=%q pending=%#v", got.State, got.PendingRequest)
	}
	if got.RestoreID != expectedRestoreID {
		t.Fatalf("RestoreID=%q, want %q", got.RestoreID, expectedRestoreID)
	}
}
