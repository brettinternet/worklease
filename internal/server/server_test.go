package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/worklease/internal/lease"
	"github.com/brettinternet/worklease/internal/reason"
	"github.com/brettinternet/worklease/internal/store"
)

func TestStrictJSONRejectsDuplicateAndTrailingValues(t *testing.T) {
	for _, input := range []string{`{"a":1,"a":2}`, `{"a":1} {"b":2}`} {
		if err := strictJSON([]byte(input)); err == nil {
			t.Fatalf("strictJSON(%q) accepted invalid input", input)
		}
	}
	if err := strictJSON([]byte(`{"a":1}`)); err != nil {
		t.Fatalf("valid JSON rejected: %v", err)
	}
}

func testConfig() Config {
	return Config{Home: "/authority", Listen: "127.0.0.1:8443", Prefixes: []string{"coordination:"}, MaxTTL: "1m", MaxHold: "1h", HealthRate: 10, MetadataRate: 10, EnrollmentRate: 10}
}

func TestValidateConfigRequiresTLSUnlessInsecureHTTPIsAllowed(t *testing.T) {
	cfg := testConfig()
	if err := validateConfig(cfg, false); err == nil {
		t.Fatal("production configuration without TLS was accepted")
	}
	if err := validateConfig(cfg, true); err != nil {
		t.Fatalf("explicit insecure HTTP configuration rejected: %v", err)
	}
	cfg.Listen = "0.0.0.0:8443"
	if err := validateConfig(cfg, true); err == nil || !strings.Contains(err.Error(), "advertisedEndpoint") {
		t.Fatalf("wildcard listener without endpoint error = %v", err)
	}
	cfg.AdvertisedEndpoint = "https://[::]:8443"
	if err := validateConfig(cfg, true); err == nil || !strings.Contains(err.Error(), "wildcard") {
		t.Fatalf("wildcard advertised endpoint error = %v", err)
	}
	cfg.AllowInsecureHTTP = true
	cfg.AdvertisedEndpoint = "http://worklease.example:8443"
	if err := validateConfig(cfg, true); err != nil {
		t.Fatalf("LAN insecure HTTP configuration rejected: %v", err)
	}
	cfg.HealthRate = 0
	if err := validateConfig(cfg, true); err == nil {
		t.Fatal("configuration without explicit public endpoint rate limits was accepted")
	}
}

func TestValidateConfigRejectsInvalidAdvertisedEndpointPort(t *testing.T) {
	cfg := testConfig()
	cfg.AllowInsecureHTTP = true
	cfg.AdvertisedEndpoint = "http://worklease.example:65536"
	if err := validateConfig(cfg, true); err == nil || !strings.Contains(err.Error(), "port") {
		t.Fatalf("invalid advertised endpoint port error = %v", err)
	}
}

func TestLoadConfigAllowsExplicitInsecureHTTP(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "server.yaml")
	contents := "home: /authority\nlisten: 127.0.0.1:8443\nallowInsecureHTTP: true\nadmittedPrefixes:\n  - \"coordination:\"\nmaxTTL: 1m\nmaxHold: 1h\nhealthRate: 10\nmetadataRate: 10\nenrollmentRate: 10\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AllowInsecureHTTP {
		t.Fatal("stored insecure HTTP choice was not loaded")
	}
}

func TestProtocolConfigDurationMicrosAndLimiter(t *testing.T) {
	d, err := parseDuration("", 1500000, "maxTTL")
	if err != nil || d != 1500*time.Millisecond {
		t.Fatalf("duration micros = %v, %v", d, err)
	}
	l := &limiter{limits: RateConfig{Health: 1}}
	if ok, _ := l.allow("health", "127.0.0.1"); !ok {
		t.Fatal("first request was rate limited")
	}
	if ok, retry := l.allow("health", "127.0.0.1"); ok || retry < 1 {
		t.Fatal("second request was not rate limited")
	}
	if strings.Contains(routeTemplate("/v1/claims/acquire"), "coordination:") {
		t.Fatal("route template exposed request data")
	}
}

func TestEnrollmentAcquireAndHeartbeatUseDistinctBearers(t *testing.T) {
	srv, invite := newHostedTestServer(t)
	metadata := request(t, srv, http.MethodGet, "/.well-known/worklease", nil, nil)
	if metadata.Code != http.StatusOK {
		t.Fatalf("metadata status = %d: %s", metadata.Code, metadata.Body.String())
	}
	var discovered envelope
	if err := json.Unmarshal(metadata.Body.Bytes(), &discovered); err != nil {
		t.Fatal(err)
	}
	metadataResult, ok := discovered.Result.(map[string]any)
	if !ok {
		t.Fatalf("metadata result = %#v", discovered.Result)
	}
	prefixes, ok := metadataResult["admittedPrefixes"].([]any)
	if !ok || len(prefixes) != 1 || prefixes[0] != "coordination:" {
		t.Fatalf("metadata prefixes = %#v", metadataResult["admittedPrefixes"])
	}
	installationCredential := strings.Repeat("b", 64)
	installationID := strings.Repeat("1", 32)
	deadline := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)
	enroll := map[string]any{"protocolVersion": ProtocolVersion, "authorityId": discovered.AuthorityID, "expectedRestoreId": discovered.RestoreID, "requestId": strings.Repeat("2", 32), "requestNotAfter": deadline, "installationId": installationID, "label": "test"}
	enrolled := request(t, srv, http.MethodPost, "/v1/enroll", enroll, map[string]string{"Authorization": "Invite " + invite, "Worklease-New-Installation-Authorization": "Bearer " + installationCredential})
	if enrolled.Code != http.StatusOK {
		t.Fatalf("enroll status = %d: %s", enrolled.Code, enrolled.Body.String())
	}
	selfBody := map[string]any{"protocolVersion": ProtocolVersion, "authorityId": discovered.AuthorityID, "expectedRestoreId": discovered.RestoreID}
	self := request(t, srv, http.MethodPost, "/v1/installations/self", selfBody, map[string]string{"Authorization": "Bearer " + installationCredential})
	if self.Code != http.StatusOK || !strings.Contains(self.Body.String(), `"role":"admin"`) || strings.Contains(self.Body.String(), installationID) {
		t.Fatalf("installation self = %d: %s", self.Code, self.Body.String())
	}
	adminActor := lease.RemoteActor{AuthorityID: discovered.AuthorityID, ExpectedRestoreID: discovered.RestoreID, Credential: installationCredential}
	for index, role := range []string{"read", "write"} {
		inviteSecret := strings.Repeat(string(rune('d'+index)), 64)
		inviteID := strings.Repeat(string(rune('6'+index)), 32)
		if _, err := srv.service.IssueInvite(context.Background(), adminActor, lease.IssueInviteRequest{OperationID: inviteID, RequestNotAfter: time.Now().UTC().Add(time.Hour), InviteID: inviteID, Role: role, Label: role, InviteSha256: lease.HashSecret(inviteSecret)}); err != nil {
			t.Fatalf("issue %s invite: %v", role, err)
		}
		roleCredential := strings.Repeat(string(rune('e'+index)), 64)
		roleID := strings.Repeat(string(rune('8'+index)), 32)
		roleEnroll := map[string]any{"protocolVersion": ProtocolVersion, "authorityId": discovered.AuthorityID, "expectedRestoreId": discovered.RestoreID, "requestId": roleID, "requestNotAfter": deadline, "installationId": roleID, "label": role}
		roleEnrolled := request(t, srv, http.MethodPost, "/v1/enroll", roleEnroll, map[string]string{"Authorization": "Invite " + inviteSecret, "Worklease-New-Installation-Authorization": "Bearer " + roleCredential})
		if roleEnrolled.Code != http.StatusOK {
			t.Fatalf("enroll %s = %d: %s", role, roleEnrolled.Code, roleEnrolled.Body.String())
		}
		roleSelf := request(t, srv, http.MethodPost, "/v1/installations/self", selfBody, map[string]string{"Authorization": "Bearer " + roleCredential})
		if roleSelf.Code != http.StatusOK || !strings.Contains(roleSelf.Body.String(), `"role":"`+role+`"`) || strings.Contains(roleSelf.Body.String(), roleID) {
			t.Fatalf("%s self = %d: %s", role, roleSelf.Code, roleSelf.Body.String())
		}
	}
	claimToken := strings.Repeat("c", 64)
	claimID := strings.Repeat("3", 32)
	common := map[string]any{"protocolVersion": ProtocolVersion, "authorityId": discovered.AuthorityID, "expectedRestoreId": discovered.RestoreID}
	acquire := cloneMap(common)
	acquire["claimId"], acquire["resources"] = claimID, []string{"coordination:test"}
	acquire["agentId"], acquire["sessionId"], acquire["workKey"] = "agent", "session", "work"
	acquire["ttlMicros"], acquire["maxHoldMicros"], acquire["requestNotAfter"] = int64(time.Minute/time.Microsecond), int64(time.Hour/time.Microsecond), deadline
	acquired := request(t, srv, http.MethodPost, "/v1/claims/acquire", acquire, map[string]string{"Authorization": "Bearer " + installationCredential, "Worklease-New-Claim-Authorization": "Bearer " + claimToken})
	if acquired.Code != http.StatusOK {
		t.Fatalf("acquire status = %d: %s", acquired.Code, acquired.Body.String())
	}
	unadmitted := cloneMap(acquire)
	unadmitted["claimId"], unadmitted["resources"] = strings.Repeat("9", 32), []string{"github:outside"}
	rejectedPrefix := request(t, srv, http.MethodPost, "/v1/claims/acquire", unadmitted, map[string]string{"Authorization": "Bearer " + installationCredential, "Worklease-New-Claim-Authorization": "Bearer " + strings.Repeat("d", 64)})
	if rejectedPrefix.Code != http.StatusForbidden || !strings.Contains(rejectedPrefix.Body.String(), `"admittedPrefixes":["coordination:"]`) || strings.Contains(rejectedPrefix.Body.String(), installationCredential) {
		t.Fatalf("unadmitted resource response = %d: %s", rejectedPrefix.Code, rejectedPrefix.Body.String())
	}
	if strings.Contains(acquired.Body.String(), "localReplaceAllowed") || strings.Contains(acquired.Body.String(), "installationId") {
		t.Fatalf("remote grant exposed local-only fields: %s", acquired.Body.String())
	}
	var grant struct {
		Result struct {
			Revision int64 `json:"revision"`
		} `json:"result"`
	}
	if err := json.Unmarshal(acquired.Body.Bytes(), &grant); err != nil {
		t.Fatal(err)
	}
	heartbeat := cloneMap(common)
	heartbeat["claimId"], heartbeat["revision"] = claimID, grant.Result.Revision
	heartbeat["operationId"], heartbeat["ttlMicros"], heartbeat["requestNotAfter"] = strings.Repeat("4", 32), int64(time.Minute/time.Microsecond), deadline
	renewed := request(t, srv, http.MethodPost, "/v1/claims/heartbeat", heartbeat, map[string]string{"Authorization": "Bearer " + installationCredential, "Worklease-Claim-Authorization": "Bearer " + claimToken})
	if renewed.Code != http.StatusOK {
		t.Fatalf("heartbeat status = %d: %s", renewed.Code, renewed.Body.String())
	}

	watchBody := cloneMap(common)
	watchBody["resources"], watchBody["until"], watchBody["timeoutMicros"] = []string{"coordination:test"}, "change", int64(30*time.Second/time.Microsecond)
	encodedWatch, _ := json.Marshal(watchBody)
	watchContext, cancelWatch := context.WithCancel(context.Background())
	watchRequest := httptest.NewRequest(http.MethodPost, "/v1/watch", bytes.NewReader(encodedWatch)).WithContext(watchContext)
	watchRequest.Header.Set("Worklease-Protocol-Version", ProtocolVersion)
	watchRequest.Header.Set("Accept", "application/json")
	watchRequest.Header.Set("Content-Type", "application/json; charset=utf-8")
	watchRequest.Header.Set("Authorization", "Bearer "+installationCredential)
	watchResponse := httptest.NewRecorder()
	watchDone := make(chan struct{})
	go func() {
		srv.Handler().ServeHTTP(watchResponse, watchRequest)
		close(watchDone)
	}()
	time.Sleep(20 * time.Millisecond)
	cancelWatch()
	select {
	case <-watchDone:
	case <-time.After(time.Second):
		t.Fatal("cancelled watch did not stop")
	}
	if watchResponse.Code != http.StatusRequestTimeout || !strings.Contains(watchResponse.Body.String(), reason.ReasonCancelled) {
		t.Fatalf("cancelled watch response = %d: %s", watchResponse.Code, watchResponse.Body.String())
	}

	bad := cloneMap(heartbeat)
	bad["unknown"] = true
	rejected := request(t, srv, http.MethodPost, "/v1/claims/heartbeat", bad, map[string]string{"Authorization": "Bearer " + installationCredential, "Worklease-Claim-Authorization": "Bearer " + claimToken})
	if rejected.Code != http.StatusBadRequest || !strings.Contains(rejected.Body.String(), reason.ReasonInvalidArgument) {
		t.Fatalf("unknown field response = %d: %s", rejected.Code, rejected.Body.String())
	}

	gcRequest := cloneMap(common)
	gcRequest["operationId"], gcRequest["requestNotAfter"], gcRequest["retentionDays"], gcRequest["apply"] = strings.Repeat("5", 32), deadline, 30.0, true
	for attempt := 0; attempt < 2; attempt++ {
		collected := request(t, srv, http.MethodPost, "/v1/admin/gc", gcRequest, map[string]string{"Authorization": "Bearer " + installationCredential})
		if collected.Code != http.StatusOK {
			t.Fatalf("GC attempt %d status = %d: %s", attempt+1, collected.Code, collected.Body.String())
		}
	}
	gcRequest["retentionDays"] = 31.0
	mismatch := request(t, srv, http.MethodPost, "/v1/admin/gc", gcRequest, map[string]string{"Authorization": "Bearer " + installationCredential})
	if mismatch.Code != http.StatusConflict || !strings.Contains(mismatch.Body.String(), reason.ReasonOperationRequestMismatch) {
		t.Fatalf("changed GC replay response = %d: %s", mismatch.Code, mismatch.Body.String())
	}
}

func TestOperationRenewAndCompleteWireFieldsAreUnambiguous(t *testing.T) {
	base := `"protocolVersion":"worklease-http/1","authorityId":"a","expectedRestoreId":"b","claimId":"c","revision":2,"operationId":"d","requestNotAfter":"2026-09-14T00:00:00Z"`
	var renew opRenewWire
	if err := decode([]byte(`{`+base+`,"renewalId":"e","ttlMicros":1000000}`), &renew); err != nil {
		t.Fatal(err)
	}
	if renew.OperationID != "d" || renew.RenewalID != "e" {
		t.Fatalf("renew fields decoded ambiguously: %+v", renew)
	}
	var complete completeWire
	if err := decode([]byte(`{`+base+`,"receipt":{"exitCode":0}}`), &complete); err != nil {
		t.Fatal(err)
	}
	if complete.OperationID != "d" || complete.Receipt["exitCode"] == nil {
		t.Fatalf("completion fields decoded ambiguously: %+v", complete)
	}
}

func TestServeReportsBoundAddressTransportAndAdvertisedEndpoint(t *testing.T) {
	srv, _ := newHostedTestServer(t)
	srv.http.Addr = "127.0.0.1:0"
	srv.cfg.AdvertisedEndpoint = "http://worklease.example:8443"
	var logs bytes.Buffer
	srv.logger = log.New(&logs, "", 0)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, true) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "transport=http advertisedEndpoint=http://worklease.example:8443") || strings.Contains(logs.String(), "address=127.0.0.1:0 ") {
		t.Fatalf("startup diagnostics = %q", logs.String())
	}
}

func TestServeTLSFailureDoesNotReportReadiness(t *testing.T) {
	srv, _ := newHostedTestServer(t)
	srv.http.Addr = "127.0.0.1:0"
	root := t.TempDir()
	srv.cfg.TLSCert = filepath.Join(root, "server.crt")
	srv.cfg.TLSKey = filepath.Join(root, "server.key")
	for _, path := range []string{srv.cfg.TLSCert, srv.cfg.TLSKey} {
		if err := os.WriteFile(path, []byte("not TLS material\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var logs bytes.Buffer
	srv.logger = log.New(&logs, "", 0)
	if err := srv.Serve(context.Background(), false); err == nil {
		t.Fatal("invalid TLS material unexpectedly served")
	}
	if strings.Contains(logs.String(), "listening address=") {
		t.Fatalf("TLS failure implied readiness: %s", logs.String())
	}
}

func TestServeCancellationReleasesHostedLock(t *testing.T) {
	srv, _ := newHostedTestServer(t)
	srv.http.Addr = "127.0.0.1:0"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, true) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("server did not shut down within its bound")
	}
	lock, err := store.AcquireHostedLock(context.Background(), srv.cfg.Home)
	if err != nil {
		t.Fatalf("server did not release hosted lock: %v", err)
	}
	_ = lock.Close()
}

func TestHostedLockIsHeldForServerLifetime(t *testing.T) {
	srv, _ := newHostedTestServer(t)
	if lock, err := store.AcquireHostedLock(context.Background(), srv.cfg.Home); err == nil {
		_ = lock.Close()
		t.Fatal("second hosted writer acquired the server lock")
	} else if classified := reason.As(err); classified == nil || classified.Reason != reason.ReasonHostedLockHeld {
		t.Fatalf("second lock error = %v", err)
	}
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	lock, err := store.AcquireHostedLock(context.Background(), srv.cfg.Home)
	if err != nil {
		t.Fatalf("lock was not released after server close: %v", err)
	}
	_ = lock.Close()
}

func newHostedTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	home := t.TempDir()
	if err := store.MarkHosted(home); err != nil {
		t.Fatal(err)
	}
	lock, err := store.AcquireHostedLock(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), home, store.Options{HostedWriter: true, HostedLock: lock})
	if err != nil {
		t.Fatal(err)
	}
	invite := strings.Repeat("a", 64)
	if _, err := lease.New(st, nil, nil, lease.Defaults{}).HostedInitialize(context.Background(), invite); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteHostedReady(lock); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig()
	cfg.Home = home
	srv, err := New(context.Background(), cfg, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv, invite
}

func request(t *testing.T, srv *Server, method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var encoded []byte
	if body != nil {
		var err error
		encoded, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(encoded))
	req.Header.Set("Worklease-Protocol-Version", ProtocolVersion)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	response := httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, req)
	return response
}

func cloneMap(source map[string]any) map[string]any {
	result := make(map[string]any, len(source))
	for key, value := range source {
		result[key] = value
	}
	return result
}

func TestHostedWatchEventDrivenWakeups(t *testing.T) {
	t.Parallel()
	srv, invite := newHostedTestServer(t)
	metadata := request(t, srv, http.MethodGet, "/.well-known/worklease", nil, nil)
	if metadata.Code != http.StatusOK {
		t.Fatalf("metadata status = %d: %s", metadata.Code, metadata.Body.String())
	}
	var discovered envelope
	if err := json.Unmarshal(metadata.Body.Bytes(), &discovered); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)
	adminCred := strings.Repeat("b", 64)
	adminID := strings.Repeat("1", 32)
	enrollAdmin := map[string]any{
		"protocolVersion":   ProtocolVersion,
		"authorityId":       discovered.AuthorityID,
		"expectedRestoreId": discovered.RestoreID,
		"requestId":         strings.Repeat("2", 32),
		"requestNotAfter":   deadline,
		"installationId":    adminID,
		"label":             "admin",
	}
	if res := request(t, srv, http.MethodPost, "/v1/enroll", enrollAdmin, map[string]string{
		"Authorization": "Invite " + invite,
		"Worklease-New-Installation-Authorization": "Bearer " + adminCred,
	}); res.Code != http.StatusOK {
		t.Fatalf("enroll admin = %d: %s", res.Code, res.Body.String())
	}

	adminActor := lease.RemoteActor{AuthorityID: discovered.AuthorityID, ExpectedRestoreID: discovered.RestoreID, Credential: adminCred}
	readInviteSecret := strings.Repeat("d", 64)
	readInviteID := strings.Repeat("6", 32)
	if _, err := srv.service.IssueInvite(context.Background(), adminActor, lease.IssueInviteRequest{
		OperationID:     readInviteID,
		RequestNotAfter: time.Now().UTC().Add(time.Hour),
		InviteID:        readInviteID,
		Role:            "read",
		Label:           "watcher",
		InviteSha256:    lease.HashSecret(readInviteSecret),
	}); err != nil {
		t.Fatalf("issue read invite: %v", err)
	}
	readCred := strings.Repeat("e", 64)
	readID := strings.Repeat("7", 32)
	enrollRead := map[string]any{
		"protocolVersion":   ProtocolVersion,
		"authorityId":       discovered.AuthorityID,
		"expectedRestoreId": discovered.RestoreID,
		"requestId":         readID,
		"requestNotAfter":   deadline,
		"installationId":    readID,
		"label":             "watcher",
	}
	if res := request(t, srv, http.MethodPost, "/v1/enroll", enrollRead, map[string]string{
		"Authorization": "Invite " + readInviteSecret,
		"Worklease-New-Installation-Authorization": "Bearer " + readCred,
	}); res.Code != http.StatusOK {
		t.Fatalf("enroll read = %d: %s", res.Code, res.Body.String())
	}

	common := map[string]any{
		"protocolVersion":   ProtocolVersion,
		"authorityId":       discovered.AuthorityID,
		"expectedRestoreId": discovered.RestoreID,
	}
	startWatch := func(cred string, until string, timeout time.Duration) (chan *httptest.ResponseRecorder, context.CancelFunc) {
		body := cloneMap(common)
		body["resources"] = []string{"coordination:watch"}
		body["until"] = until
		body["timeoutMicros"] = int64(timeout / time.Microsecond)
		encoded, _ := json.Marshal(body)
		ctx, cancel := context.WithCancel(context.Background())
		req := httptest.NewRequest(http.MethodPost, "/v1/watch", bytes.NewReader(encoded)).WithContext(ctx)
		req.Header.Set("Worklease-Protocol-Version", ProtocolVersion)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		req.Header.Set("Authorization", "Bearer "+cred)
		rec := httptest.NewRecorder()
		ch := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			srv.Handler().ServeHTTP(rec, req)
			ch <- rec
		}()
		return ch, cancel
	}

	// Acquire a claim with a long TTL so only event-driven commits wake the watchers.
	claimID := strings.Repeat("3", 32)
	claimToken := strings.Repeat("c", 64)
	acquire := cloneMap(common)
	acquire["claimId"], acquire["resources"] = claimID, []string{"coordination:watch"}
	acquire["agentId"], acquire["sessionId"], acquire["workKey"] = "agent", "session", "work"
	acquire["ttlMicros"], acquire["maxHoldMicros"], acquire["requestNotAfter"] = int64(time.Minute/time.Microsecond), int64(time.Hour/time.Microsecond), deadline
	acquired := request(t, srv, http.MethodPost, "/v1/claims/acquire", acquire, map[string]string{
		"Authorization":                     "Bearer " + adminCred,
		"Worklease-New-Claim-Authorization": "Bearer " + claimToken,
	})
	if acquired.Code != http.StatusOK {
		t.Fatalf("acquire = %d: %s", acquired.Code, acquired.Body.String())
	}

	// 1. Transfer wakes --until change immediately.
	watchCh, cancelWatch := startWatch(readCred, "change", 30*time.Second)
	defer cancelWatch()
	time.Sleep(25 * time.Millisecond)

	successorID := strings.Repeat("4", 32)
	successorToken := strings.Repeat("f", 64)
	transfer := cloneMap(common)
	transfer["claimId"], transfer["revision"] = claimID, 1
	transfer["operationId"], transfer["requestNotAfter"] = strings.Repeat("a", 32), deadline
	transfer["successorClaimId"], transfer["toAgent"], transfer["toSession"], transfer["toWorkKey"] = successorID, "agent2", "session2", "work2"
	transfer["ttlMicros"] = int64(time.Minute / time.Microsecond)
	transferred := request(t, srv, http.MethodPost, "/v1/claims/transfer", transfer, map[string]string{
		"Authorization":                     "Bearer " + adminCred,
		"Worklease-Claim-Authorization":     "Bearer " + claimToken,
		"Worklease-New-Claim-Authorization": "Bearer " + successorToken,
	})
	if transferred.Code != http.StatusOK {
		t.Fatalf("transfer = %d: %s", transferred.Code, transferred.Body.String())
	}
	select {
	case rec := <-watchCh:
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"changed":true`) {
			t.Fatalf("watch after transfer = %d: %s", rec.Code, rec.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watch did not wake on transfer commit")
	}

	// 2. Release wakes --until free immediately.
	watchCh, cancelWatch2 := startWatch(readCred, "free", 30*time.Second)
	defer cancelWatch2()
	time.Sleep(25 * time.Millisecond)

	release := cloneMap(common)
	release["claimId"], release["revision"] = successorID, 1
	release["operationId"], release["requestNotAfter"], release["reason"] = strings.Repeat("b", 32), deadline, "done"
	released := request(t, srv, http.MethodPost, "/v1/claims/release", release, map[string]string{
		"Authorization":                 "Bearer " + adminCred,
		"Worklease-Claim-Authorization": "Bearer " + successorToken,
	})
	if released.Code != http.StatusOK {
		t.Fatalf("release = %d: %s", released.Code, released.Body.String())
	}
	select {
	case rec := <-watchCh:
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"free":true`) {
			t.Fatalf("watch after release = %d: %s", rec.Code, rec.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watch did not wake on release commit")
	}

	// 3. Lazy expiry wakes --until free via earliest expires_at timer without mutating SQLite.
	expiryClaimID := strings.Repeat("5", 32)
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := srv.store.WriteAt(context.Background(), now, func(tx *store.Tx) error {
		if _, err := tx.ExecContext(context.Background(), `INSERT INTO claims(claim_id,token_hash,revision,agent_id,session_id,work_key,guarantee,local_replace_allowed,acquired_at,ttl_us,heartbeat_at,expires_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
			expiryClaimID, "hash", 1, "a", "s", "w", "local-coordination", 0, now.UnixMicro(), 150_000, now.UnixMicro(), now.Add(150*time.Millisecond).UnixMicro()); err != nil {
			return err
		}
		_, err := tx.ExecContext(context.Background(), `INSERT INTO claim_resources(resource,claim_id,position) VALUES(?,?,?)`, "coordination:watch", expiryClaimID, 0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	watchCh, cancelWatch3 := startWatch(readCred, "free", 5*time.Second)
	defer cancelWatch3()
	select {
	case rec := <-watchCh:
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"free":true`) {
			t.Fatalf("watch after lazy expiry = %d: %s", rec.Code, rec.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hosted watch did not wake on lazy expiry")
	}
	var remainingClaims int
	if err := srv.store.Read(context.Background(), func(tx *store.Tx) error {
		return tx.QueryRowContext(context.Background(), `SELECT count(*) FROM claims WHERE claim_id=?`, expiryClaimID).Scan(&remainingClaims)
	}); err != nil {
		t.Fatal(err)
	}
	if remainingClaims != 1 {
		t.Fatalf("hosted watch mutated claim on lazy expiry: remaining=%d", remainingClaims)
	}

	// 4. Installation revocation wakes an active watcher immediately via RemoteTransactionCheck.
	watchCh, cancelWatch4 := startWatch(readCred, "change", 30*time.Second)
	defer cancelWatch4()
	time.Sleep(25 * time.Millisecond)

	revoke := cloneMap(common)
	revoke["operationId"], revoke["requestNotAfter"], revoke["installationId"] = strings.Repeat("c", 32), deadline, readID
	revoked := request(t, srv, http.MethodPost, "/v1/admin/installations/revoke", revoke, map[string]string{
		"Authorization": "Bearer " + adminCred,
	})
	if revoked.Code != http.StatusOK {
		t.Fatalf("revoke installation = %d: %s", revoked.Code, revoked.Body.String())
	}
	select {
	case rec := <-watchCh:
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), reason.ReasonInstallationRevoked) {
			t.Fatalf("watch after installation revocation = %d: %s", rec.Code, rec.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("hosted watch did not wake on installation revocation")
	}
}
