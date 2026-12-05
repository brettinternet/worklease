package authority

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/brettinternet/worklease/internal/config"
	"github.com/brettinternet/worklease/internal/handle"
	"github.com/brettinternet/worklease/internal/output"
	"github.com/brettinternet/worklease/internal/reason"
)

type enrollmentTimeoutError struct{}

func (enrollmentTimeoutError) Error() string {
	return "timeout https://user:secret@example.invalid/?invite=redacted"
}
func (enrollmentTimeoutError) Timeout() bool   { return true }
func (enrollmentTimeoutError) Temporary() bool { return true }

func TestEnrollmentMetadataTransportFailuresAreStableAndRedacted(t *testing.T) {
	cases := []struct {
		name string
		err  error
		kind string
	}{
		{name: "dns", err: &url.Error{Op: "Get", URL: "https://user:secret@example.invalid/?invite=secret", Err: &net.DNSError{Err: "no such host", Name: "example.invalid"}}, kind: "dns"},
		{name: "refused", err: &url.Error{Op: "Get", URL: "https://user:secret@example.invalid/?invite=secret", Err: syscall.ECONNREFUSED}, kind: "refused"},
		{name: "timeout", err: &url.Error{Op: "Get", URL: "https://user:secret@example.invalid/?invite=secret", Err: enrollmentTimeoutError{}}, kind: "timeout"},
		{name: "client-timeout", err: &url.Error{Op: "Get", URL: "https://user:secret@example.invalid/?invite=secret", Err: context.DeadlineExceeded}, kind: "timeout"},
		{name: "tls-pin", err: &url.Error{Op: "Get", URL: "https://user:secret@example.invalid/?invite=secret", Err: reason.New(reason.ReasonAuthorityMismatch, "remote certificate does not match pinned certificate")}, kind: "tls"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			profile := config.Profile{Name: "new", Endpoint: "https://authority.example", AuthorityID: strings.Repeat("a", 32), Credential: config.CredentialDescriptor{Path: filepath.Join(root, "credential")}}
			pending := NewFilePendingStore(filepath.Join(root, "pending"))
			client, err := NewHTTPClient(profile, pending, roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, test.err }))
			if err != nil {
				t.Fatal(err)
			}
			profilesPath := config.ProfilePaths{Profiles: filepath.Join(root, "profiles.yaml")}
			_, _, err = client.Enroll(context.Background(), strings.Repeat("b", 64), "agent", profilesPath)
			classified := reason.As(err)
			if classified == nil || classified.Reason != reason.ReasonRemoteTransportFailure || classified.Details["transport"] != test.kind {
				t.Fatalf("metadata transport classification=%#v", err)
			}
			for _, secret := range []string{"user:secret", "invite=secret", "example.invalid"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("raw transport data leaked: %q in %q", secret, err.Error())
				}
			}
			if _, statErr := os.Stat(profile.Credential.Path); !os.IsNotExist(statErr) {
				t.Fatalf("failed enrollment created credential: %v", statErr)
			}
			if _, statErr := os.Stat(profilesPath.Profiles); !os.IsNotExist(statErr) {
				t.Fatalf("failed enrollment created profile: %v", statErr)
			}
			records, listErr := pending.List()
			if listErr != nil || len(records) != 0 {
				t.Fatalf("failed metadata enrollment retained pending request: %d %v", len(records), listErr)
			}

			var text bytes.Buffer
			if writeErr := output.WriteTextError(&text, err); writeErr != nil {
				t.Fatal(writeErr)
			}
			if strings.Contains(text.String(), "https://") || strings.Contains(text.String(), "example.invalid") || strings.Contains(text.String(), "secret") || !strings.Contains(text.String(), "run worklease doctor") {
				t.Fatalf("unsafe or non-actionable text envelope: %s", text.String())
			}
			var jsonOut bytes.Buffer
			if writeErr := output.WriteError(&jsonOut, "enroll", err); writeErr != nil {
				t.Fatal(writeErr)
			}
			var envelope struct {
				Error *output.Failure `json:"error"`
			}
			if decodeErr := json.Unmarshal(jsonOut.Bytes(), &envelope); decodeErr != nil || envelope.Error == nil || envelope.Error.Reason != reason.ReasonRemoteTransportFailure || envelope.Error.ExitCode != reason.ExitAuthority || envelope.Error.Details["commitState"] != "not-committed" || envelope.Error.Details["transport"] != test.kind {
				t.Fatalf("JSON envelope=%s decode=%v", jsonOut.String(), decodeErr)
			}
		})
	}
}

func TestClientAllowsExplicitInsecureLANEndpoint(t *testing.T) {
	dir := t.TempDir()
	profile := config.Profile{Name: "lan", Endpoint: "http://192.168.1.20:8080", AllowInsecureHTTP: true, Credential: config.CredentialDescriptor{Path: filepath.Join(dir, "cred")}}
	if _, err := NewHTTPClient(profile, NewFilePendingStore(filepath.Join(dir, "pending")), nil); err != nil {
		t.Fatalf("explicit insecure LAN endpoint rejected: %v", err)
	}
	profile.AllowInsecureHTTP = false
	if _, err := NewHTTPClient(profile, NewFilePendingStore(filepath.Join(dir, "pending-secure")), nil); err == nil {
		t.Fatal("insecure LAN endpoint accepted without explicit opt-in")
	}
}

func TestPinnedTLSAppliesBeforeEnrollmentAndLaterBearerRequests(t *testing.T) {
	const authorityID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const restoreID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	var calls int
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/.well-known/worklease" && r.Header.Get("Authorization") != "Bearer "+strings.Repeat("d", 64) {
			t.Errorf("later request bearer=%q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"ok":true,"protocolVersion":"worklease-http/1","authorityId":"%s","restoreId":"%s","authorityTime":%q,"result":{}}`, authorityID, restoreID, time.Now().UTC().Format(time.RFC3339Nano))
	}))
	defer server.Close()

	root := t.TempDir()
	credentialPath := filepath.Join(root, "credential")
	if err := handle.StoreCredential(credentialPath, strings.Repeat("d", 64)); err != nil {
		t.Fatal(err)
	}
	pin := sha256.Sum256(server.Certificate().Raw)
	profile := config.Profile{Name: "pinned", Endpoint: server.URL, AuthorityID: authorityID, RestoreID: restoreID, CertificateSHA256: hex.EncodeToString(pin[:]), Credential: config.CredentialDescriptor{Path: credentialPath}}
	client, err := NewHTTPClient(profile, NewFilePendingStore(filepath.Join(root, "pending")), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Metadata(context.Background()); err != nil {
		t.Fatalf("pinned metadata: %v", err)
	}
	if _, err := client.Call(context.Background(), RequestSpec{Path: "/v1/claims/list"}); err != nil {
		t.Fatalf("pinned later request: %v", err)
	}
	before := calls
	profile.CertificateSHA256 = strings.Repeat("0", 64)
	wrong, err := NewHTTPClient(profile, NewFilePendingStore(filepath.Join(root, "wrong-pending")), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wrong.Call(context.Background(), RequestSpec{Path: "/v1/claims/list"}); err == nil {
		t.Fatal("wrong certificate pin was accepted")
	}
	if calls != before {
		t.Fatal("bearer request reached handler before wrong pin rejection")
	}
}

func generateRotationTestCert(t *testing.T, host string, notBefore, notAfter time.Time) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 64))
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: host},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	if ip := net.ParseIP(host); ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	} else {
		tmpl.DNSNames = []string{host}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(der)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, hex.EncodeToString(sum[:])
}

func TestPinnedTLSRotationAcceptsPrimaryAndSecondaryRejectsThirdAndPreservesPendingRecovery(t *testing.T) {
	t.Parallel()
	const authorityID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const restoreID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const claimID = "cccccccccccccccccccccccccccccccc"
	const opID = "11111111111111111111111111111111"

	now := time.Now().UTC()
	certA, pinA := generateRotationTestCert(t, "127.0.0.1", now.Add(-time.Hour), now.Add(90*24*time.Hour))
	certB, pinB := generateRotationTestCert(t, "127.0.0.1", now.Add(-time.Hour), now.Add(90*24*time.Hour))
	certC, pinC := generateRotationTestCert(t, "127.0.0.1", now.Add(-time.Hour), now.Add(90*24*time.Hour))
	expiredCert, expiredPin := generateRotationTestCert(t, "127.0.0.1", now.Add(-2*time.Hour), now.Add(-time.Hour))
	wrongSANCert, wrongSANPin := generateRotationTestCert(t, "wrong.example.invalid", now.Add(-time.Hour), now.Add(90*24*time.Hour))

	var mu sync.Mutex
	activeCert := &certA
	dropHeartbeat := false
	heartbeatHits := 0

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		shouldDrop := dropHeartbeat && r.URL.Path == "/v1/claims/heartbeat"
		if r.URL.Path == "/v1/claims/heartbeat" {
			heartbeatHits++
		}
		mu.Unlock()
		if shouldDrop {
			hj, ok := w.(http.Hijacker)
			if ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		nowStr := time.Now().UTC().Format(time.RFC3339Nano)
		if r.URL.Path == "/v1/claims/heartbeat" {
			_, _ = fmt.Fprintf(w, `{"ok":true,"protocolVersion":"worklease-http/1","authorityId":"%s","restoreId":"%s","authorityTime":%q,"result":{"operationId":"%s","claimId":"%s","kind":"heartbeat","requestSha256":"%s","revision":2,"committed":true}}`, authorityID, restoreID, nowStr, opID, claimID, strings.Repeat("f", 64))
			return
		}
		_, _ = fmt.Fprintf(w, `{"ok":true,"protocolVersion":"worklease-http/1","authorityId":"%s","restoreId":"%s","authorityTime":%q,"result":{}}`, authorityID, restoreID, nowStr)
	}))
	server.Listener = tls.NewListener(server.Listener, &tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			mu.Lock()
			defer mu.Unlock()
			return activeCert, nil
		},
	})
	server.Start()
	server.URL = "https://" + server.Listener.Addr().String()
	defer server.Close()

	setCert := func(c *tls.Certificate) {
		mu.Lock()
		activeCert = c
		mu.Unlock()
	}

	root := t.TempDir()
	credPath := filepath.Join(root, "credential")
	if err := handle.StoreCredential(credPath, strings.Repeat("d", 64)); err != nil {
		t.Fatal(err)
	}
	newClient := func(primary, secondary string) *HTTPClient {
		t.Helper()
		profile := config.Profile{
			Name:                  "pinned",
			Endpoint:              server.URL,
			AuthorityID:           authorityID,
			RestoreID:             restoreID,
			CertificateSHA256:     primary,
			NextCertificateSHA256: secondary,
			Credential:            config.CredentialDescriptor{Path: credPath},
		}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.DisableKeepAlives = true
		c, err := NewHTTPClient(profile, NewFilePendingStore(filepath.Join(root, "pending")), tr)
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		return c
	}

	client := newClient(pinA, pinB)

	// 1. Primary pin accepted.
	resp, err := client.Metadata(context.Background())
	if err != nil {
		t.Fatalf("metadata against primary cert: %v", err)
	}
	if resp.PeerCertificate == nil || resp.PeerCertificate.SHA256 != pinA {
		t.Fatalf("peer cert = %+v, want SHA256 %s", resp.PeerCertificate, pinA)
	}

	// 2. Server rotates to secondary cert; client trusts it seamlessly.
	setCert(&certB)
	resp, err = client.Metadata(context.Background())
	if err != nil {
		t.Fatalf("metadata against secondary cert: %v", err)
	}
	if resp.PeerCertificate == nil || resp.PeerCertificate.SHA256 != pinB {
		t.Fatalf("peer cert = %+v, want SHA256 %s", resp.PeerCertificate, pinB)
	}

	// 3. Unpinned third cert is rejected.
	setCert(&certC)
	if _, err := client.Metadata(context.Background()); err == nil {
		t.Fatal("unpinned third certificate was accepted")
	} else if classified := reason.As(err); classified == nil || classified.Reason != reason.ReasonRemoteTransportFailure || classified.Details["transport"] != "tls" {
		t.Fatalf("unpinned third cert error = %v", err)
	}

	// 4. Validity-window and hostname SAN checks are still enforced even when pinned.
	setCert(&expiredCert)
	if _, err := newClient(pinA, expiredPin).Metadata(context.Background()); err == nil {
		t.Fatal("expired pinned certificate was accepted")
	}
	setCert(&wrongSANCert)
	if _, err := newClient(pinA, wrongSANPin).Metadata(context.Background()); err == nil {
		t.Fatal("wrong-SAN pinned certificate was accepted")
	}

	// 5. Pending-request recovery succeeds across certificate rotation.
	setCert(&certA)
	mu.Lock()
	dropHeartbeat = true
	mu.Unlock()

	handlePath := filepath.Join(root, "claim.handle")
	h := handle.Handle{
		SchemaVersion: handle.RemoteSchemaVersion,
		AuthorityID:   authorityID,
		RestoreID:     restoreID,
		ClaimID:       claimID,
		Token:         strings.Repeat("e", 64),
		Revision:      1,
		Resources:     []string{"coordination:rotate"},
		ExpiresAt:     now.Add(time.Hour),
		AgentID:       "agent",
		SessionID:     "session",
		State:         "ready",
	}
	if err := handle.Write(handlePath, h); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"protocolVersion":"worklease-http/1","authorityId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","expectedRestoreId":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","claimId":"cccccccccccccccccccccccccccccccc","revision":1,"operationId":"11111111111111111111111111111111","ttlMicros":60000000,"requestNotAfter":"2099-01-01T00:00:00Z"}`)
	if _, err := client.Call(context.Background(), RequestSpec{
		Path:            "/v1/claims/heartbeat",
		Body:            body,
		Kind:            "heartbeat",
		RequestID:       opID,
		Mutating:        true,
		HandlePath:      handlePath,
		ClaimID:         claimID,
		ClaimHandlePath: handlePath,
	}); err == nil {
		t.Fatal("expected dropped heartbeat to fail with unknown-outcome")
	}

	// Rotate server from certA to certB and stop dropping requests.
	setCert(&certB)
	mu.Lock()
	dropHeartbeat = false
	mu.Unlock()

	// Downgrading to unpinned or switching to unrelated pinC must refuse pending replay.
	unpinned := newClient("", "")
	if _, err := unpinned.ReplayHandle(context.Background(), handlePath); err == nil {
		t.Fatal("pending replay allowed after downgrade to unpinned profile")
	} else if classified := reason.As(err); classified == nil || classified.Reason != reason.ReasonAuthorityMismatch {
		t.Fatalf("downgrade replay error = %v", err)
	}
	unrelated := newClient(pinC, "")
	if _, err := unrelated.ReplayHandle(context.Background(), handlePath); err == nil {
		t.Fatal("pending replay allowed with unrelated pin")
	} else if classified := reason.As(err); classified == nil || classified.Reason != reason.ReasonAuthorityMismatch {
		t.Fatalf("unrelated pin replay error = %v", err)
	}

	// Replay with primary+secondary client succeeds against rotated server certB.
	replayed, err := client.ReplayHandle(context.Background(), handlePath)
	if err != nil {
		t.Fatalf("ReplayHandle across cert rotation failed: %v", err)
	}
	if replayed.PeerCertificate == nil || replayed.PeerCertificate.SHA256 != pinB {
		t.Fatalf("replayed peer cert = %+v, want %s", replayed.PeerCertificate, pinB)
	}
}

func TestEnrollmentRequiresPinnedAuthority(t *testing.T) {
	var calls int
	p := config.Profile{Name: "x", Endpoint: "https://authority.example", Credential: config.CredentialDescriptor{Path: filepath.Join(t.TempDir(), "cred")}}
	c, err := NewHTTPClient(p, NewFilePendingStore(filepath.Join(t.TempDir(), "pending")), roundTripFunc(func(*http.Request) (*http.Response, error) { calls++; return nil, nil }))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = c.Enroll(context.Background(), "1111111111111111111111111111111111111111111111111111111111111111", "x", config.ProfilePaths{Profiles: filepath.Join(t.TempDir(), "profiles")}); err == nil || calls != 0 {
		t.Fatalf("unpinned enrollment dispatched: %v calls=%d", err, calls)
	}
}

func TestEnrollmentDurabilityAndActivation(t *testing.T) {
	dir := t.TempDir()
	p := config.Profile{Name: "new", Endpoint: "https://authority.example", AuthorityID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Credential: config.CredentialDescriptor{Path: filepath.Join(dir, "cred")}}
	paths := config.ProfilePaths{Profiles: filepath.Join(dir, "profiles.yaml")}
	store := NewFilePendingStore(filepath.Join(dir, "pending"))
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/.well-known/worklease" {
			return response(200, `{"ok":true,"protocolVersion":"worklease-http/1","authorityId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","restoreId":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","authorityTime":"2026-01-01T00:00:00Z","result":{"supportedProtocolVersions":["worklease-http/1"]}}`), nil
		}
		if r.URL.Path == "/v1/enroll" {
			if r.Header.Get("Authorization") != "Invite 1111111111111111111111111111111111111111111111111111111111111111" {
				t.Errorf("invite header missing")
			}
			if r.Header.Get("Worklease-New-Installation-Authorization") == "" {
				t.Errorf("installation header missing")
			}
			return response(200, `{"ok":true,"protocolVersion":"worklease-http/1","authorityId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","restoreId":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","authorityTime":"2026-01-01T00:00:01Z","result":{"installationId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","role":"write","label":"agent","enrolledAt":"2026-01-01T00:00:01Z"}}`), nil
		}
		return response(404, `{"ok":false,"protocolVersion":"worklease-http/1","authorityId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","restoreId":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","authorityTime":"2026-01-01T00:00:00Z","error":{"reason":"invalid-argument","message":"no"}}`), nil
	})
	c, err := NewHTTPClient(p, store, transport)
	if err != nil {
		t.Fatal(err)
	}
	out, enrolled, err := c.Enroll(context.Background(), "1111111111111111111111111111111111111111111111111111111111111111", "agent", paths)
	if err != nil {
		t.Fatal(err)
	}
	if out.AuthorityID == "" || enrolled.Role != "write" {
		t.Fatalf("enrollment result: %#v %#v", out, enrolled)
	}
	if _, err := handle.ReadCredential(out.Credential.Path); err != nil {
		t.Fatal(err)
	}
	profiles, _, err := config.LoadProfiles(paths)
	if err != nil {
		t.Fatal(err)
	}
	if profiles["new"].RestoreID != "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" {
		t.Fatal("profile activated without trusted restore identity")
	}
	if records, err := store.List(); err != nil || len(records) != 0 {
		t.Fatalf("terminal enrollment pending retained: %d %v", len(records), err)
	}
}
