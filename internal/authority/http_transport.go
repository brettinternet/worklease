package authority

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/brettinternet/worklease/internal/config"
	"github.com/brettinternet/worklease/internal/handle"
	"github.com/brettinternet/worklease/internal/reason"
)

// classifyRemoteTransportError converts only failures from the HTTP exchange
// into stable public errors. It deliberately drops the wrapped url/net error:
// those strings can contain endpoints, credentials, or implementation detail.
// Context cancellation remains distinct so callers retain interrupted semantics.
func classifyRemoteTransportError(ctx context.Context, err error) error {
	if errors.Is(err, context.Canceled) || (errors.Is(err, context.DeadlineExceeded) && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return err
	}
	kind := "connect"
	var dnsErr *net.DNSError
	var netErr net.Error
	var hostnameErr x509.HostnameError
	var authorityErr x509.UnknownAuthorityError
	var certificateErr x509.CertificateInvalidError
	var recordErr tls.RecordHeaderError
	classified := reason.As(err)
	certificateReason := classified != nil && classified.Reason == reason.ReasonAuthorityMismatch && strings.Contains(strings.ToLower(classified.Message), "certificate")
	switch {
	case errors.As(err, &dnsErr):
		kind = "dns"
	case errors.Is(err, syscall.ECONNREFUSED):
		kind = "refused"
	case errors.As(err, &hostnameErr), errors.As(err, &authorityErr), errors.As(err, &certificateErr), errors.As(err, &recordErr):
		kind = "tls"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		kind = "timeout"
	case certificateReason:
		kind = "tls"
	}
	message := "the remote endpoint could not be reached; run worklease doctor"
	switch kind {
	case "dns":
		message = "DNS lookup for the remote endpoint failed; run worklease doctor"
	case "refused":
		message = "the remote endpoint refused the connection; run worklease doctor"
	case "timeout":
		message = "the remote endpoint timed out; run worklease doctor"
	case "tls":
		message = "remote TLS or certificate pin verification failed; run worklease doctor"
	}
	return reason.New(reason.ReasonRemoteTransportFailure, message).With("transport", kind)
}

func (c *HTTPClient) do(ctx context.Context, method, path string, body []byte, s RequestSpec) (Response, error) {
	base, err := url.Parse(c.profile.Endpoint)
	if err != nil {
		return Response{}, reason.New(reason.ReasonConfigInvalid, "profile endpoint is invalid")
	}
	u := *base
	u.Path = strings.TrimRight(base.Path, "/") + path
	reqCtx := ctx
	var cancel context.CancelFunc
	if timeout := c.timeoutForRequest(path, body); timeout > 0 {
		if deadline, hasDeadline := ctx.Deadline(); !hasDeadline || time.Until(deadline) > timeout {
			reqCtx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
	}
	req, err := http.NewRequestWithContext(reqCtx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return Response{}, reason.New(reason.ReasonInvalidArgument, "remote request could not be created")
	}
	req.Header.Set("Worklease-Protocol-Version", protocolVersion)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	if s.Invite != "" {
		req.Header.Set("Authorization", "Invite "+s.Invite)
	} else if path != "/.well-known/worklease" && path != "/healthz" {
		credentialPath := c.profile.Credential.Path
		if s.CredentialPath != "" {
			credentialPath = s.CredentialPath
		}
		if credentialPath == "" {
			return Response{}, reason.New(reason.ReasonCredentialUnsafe, "credential descriptor is required")
		}
		cred, e := handle.ReadCredential(credentialPath)
		if e != nil {
			return Response{}, e
		}
		req.Header.Set("Authorization", "Bearer "+cred)
	}
	if s.NewCredential != "" {
		req.Header.Set("Worklease-New-Installation-Authorization", "Bearer "+s.NewCredential)
	}
	newClaim := s.NewClaimCredential
	if newClaim == "" && s.NewClaimCredentialPath != "" {
		newClaim, err = handle.ReadCredential(s.NewClaimCredentialPath)
		if err != nil {
			return Response{}, err
		}
	}
	if newClaim == "" && s.NewClaimHandlePath != "" {
		h, e := handle.Read(s.NewClaimHandlePath)
		if e != nil {
			return Response{}, e
		}
		newClaim = h.Token
	}
	if newClaim != "" {
		req.Header.Set("Worklease-New-Claim-Authorization", "Bearer "+newClaim)
	}
	claim := s.ClaimCredential
	// A contextual handle is the authoritative claim credential source. A
	// secondary pending request may also retain the installation credential
	// path used for HTTP authentication; it must never be mistaken for the
	// claim bearer during exact replay.
	if claim == "" && s.ClaimHandlePath != "" {
		h, e := handle.Read(s.ClaimHandlePath)
		if e != nil {
			return Response{}, e
		}
		claim = h.Token
	}
	if claim == "" && s.ClaimCredentialPath != "" {
		claim, err = handle.ReadCredential(s.ClaimCredentialPath)
		if err != nil {
			return Response{}, err
		}
	}
	if claim != "" {
		req.Header.Set("Worklease-Claim-Authorization", "Bearer "+claim)
	}
	sent := time.Now()
	res, err := c.http.Do(req)
	if err != nil {
		return Response{}, classifyRemoteTransportError(ctx, err)
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 && res.StatusCode < 400 {
		return Response{}, reason.New(reason.ReasonAuthenticationRequired, "remote redirects are not followed")
	}
	max := int64(4 << 20)
	if path == "/.well-known/worklease" {
		max = 4 << 10
	}
	if path == "/v1/enroll" {
		max = 16 << 10
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, max+1))
	received := time.Now()
	if err != nil {
		return Response{}, classifyRemoteTransportError(ctx, err)
	}
	if int64(len(b)) > max {
		return Response{}, reason.New(reason.ReasonResponseTooLarge, "remote response is too large")
	}
	ct, _, ctErr := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if ctErr != nil || !strings.EqualFold(ct, "application/json") {
		return Response{}, reason.Invalid("remote response media type is invalid")
	}
	var e envelope
	if err := decodeStrict(b, &e); err != nil {
		return Response{}, reason.Invalid("remote response envelope is invalid")
	}
	if e.OK && (res.StatusCode < 200 || res.StatusCode >= 300) || !e.OK && res.StatusCode >= 200 && res.StatusCode < 300 {
		return Response{}, reason.Invalid("remote response has an invalid status")
	}
	if e.OK && (e.Error != nil || len(e.Result) == 0 || bytes.Equal(bytes.TrimSpace(e.Result), []byte("null"))) || !e.OK && (e.Error == nil || len(e.Result) != 0) {
		return Response{}, reason.Invalid("remote response envelope is inconsistent")
	}
	if e.ProtocolVersion != protocolVersion || !validID(e.AuthorityID) || !validID(e.RestoreID) || e.AuthorityTime.IsZero() || e.AuthorityTime.Location() != time.UTC {
		return Response{}, reason.Invalid("remote response identity is invalid")
	}
	if err := c.clock.Sample(e.AuthorityTime, sent, received); err != nil {
		return Response{}, reason.New(reason.ReasonClockRegression, "authority time sample is invalid")
	}
	var peerCert *PeerCertificate
	if res.TLS != nil && len(res.TLS.PeerCertificates) > 0 {
		leaf := res.TLS.PeerCertificates[0]
		digest := sha256.Sum256(leaf.Raw)
		peerCert = &PeerCertificate{
			SHA256:    hex.EncodeToString(digest[:]),
			NotBefore: leaf.NotBefore.UTC(),
			NotAfter:  leaf.NotAfter.UTC(),
		}
	}
	if !e.OK {
		if e.Error == nil || e.Error.Reason == "" {
			return Response{}, reason.Invalid("remote error envelope is invalid")
		}
		remoteErr := reason.New(e.Error.Reason, "remote request failed")
		if e.Error.Reason == reason.ReasonAlreadyClaimed {
			remoteErr.Message = "resource is already claimed"
			if resource, ok := boundedRemoteText(e.Error.Details["resource"], 1024); ok {
				remoteErr.With("resource", resource)
			}
			if holder := boundedRemoteHolder(e.Error.Details["holder"]); len(holder) > 0 {
				remoteErr.With("holder", holder)
			}
		}
		if e.Error.Reason == reason.ReasonResourceNotEnrolled {
			if prefixes, ok := e.Error.Details["admittedPrefixes"].([]any); ok {
				values := make([]string, 0, len(prefixes))
				for _, prefix := range prefixes {
					value, valid := prefix.(string)
					if !valid || len(value) > 256 {
						values = nil
						break
					}
					values = append(values, value)
				}
				if values != nil {
					remoteErr.With("admittedPrefixes", values)
				}
			}
		}
		return Response{AuthorityID: e.AuthorityID, RestoreID: e.RestoreID, AuthorityTime: e.AuthorityTime, PeerCertificate: peerCert}, remoteErr
	}
	return Response{AuthorityID: e.AuthorityID, RestoreID: e.RestoreID, AuthorityTime: e.AuthorityTime, Result: e.Result, PeerCertificate: peerCert}, nil
}

// boundedRemoteHolder admits only the redacted holder projection emitted by
// the authority. Error details are untrusted wire data, so malformed fields
// are omitted rather than forwarded to CLI renderers.
func boundedRemoteHolder(value any) map[string]any {
	raw, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	projected := make(map[string]any, 6)
	if sessionID, ok := boundedRemoteText(raw["sessionId"], 128); ok {
		projected["sessionId"] = sessionID
	}
	if resources, ok := raw["resources"].([]any); ok && len(resources) > 0 && len(resources) <= 32 {
		values := make([]string, 0, len(resources))
		for _, resource := range resources {
			value, valid := boundedRemoteText(resource, 1024)
			if !valid {
				values = nil
				break
			}
			values = append(values, value)
		}
		if values != nil {
			projected["resources"] = values
		}
	}
	if claimID, ok := boundedRemoteText(raw["claimId"], 32); ok && validID(claimID) {
		projected["claimId"] = claimID
	}
	if agentID, ok := boundedRemoteText(raw["agentId"], 128); ok {
		projected["agentId"] = agentID
	}
	if workKey, ok := boundedRemoteText(raw["workKey"], 1024); ok {
		projected["workKey"] = workKey
	}
	if expiresAt, ok := boundedRemoteText(raw["expiresAt"], 128); ok {
		if _, err := time.Parse(time.RFC3339Nano, expiresAt); err == nil {
			projected["expiresAt"] = expiresAt
		}
	}
	return projected
}

func boundedRemoteText(value any, max int) (string, bool) {
	text, ok := value.(string)
	if !ok || !utf8.ValidString(text) || len(text) == 0 || len(text) > max {
		return "", false
	}
	for _, r := range text {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return "", false
		}
	}
	return text, true
}

func (c *HTTPClient) validate(r Response, metadata bool) error {
	if r.AuthorityID != c.profile.AuthorityID && c.profile.AuthorityID != "" {
		return reason.New(reason.ReasonAuthorityMismatch, "remote authority identity does not match profile")
	}
	if !metadata && c.profile.RestoreID != "" && r.RestoreID != c.profile.RestoreID {
		return reason.New(reason.ReasonAuthorityRestored, "remote authority incarnation does not match profile")
	}
	return nil
}
func decodeStrict(b []byte, v any) error {
	if !utf8.Valid(b) || duplicateJSON(b) != nil {
		return fmt.Errorf("invalid JSON")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	d.UseNumber()
	if err := d.Decode(v); err != nil {
		return err
	}
	var x any
	if err := d.Decode(&x); !errors.Is(err, io.EOF) {
		return fmt.Errorf("trailing JSON")
	}
	return nil
}
func duplicateJSON(b []byte) error {
	d := json.NewDecoder(bytes.NewReader(b))
	var walk func() error
	walk = func() error {
		t, e := d.Token()
		if e != nil {
			return e
		}
		if x, ok := t.(json.Delim); ok {
			if x == '{' {
				seen := map[string]bool{}
				for d.More() {
					k, e := d.Token()
					if e != nil {
						return e
					}
					ks, ok := k.(string)
					if !ok || seen[ks] {
						return fmt.Errorf("duplicate key")
					}
					seen[ks] = true
					if e = walk(); e != nil {
						return e
					}
				}
				_, e = d.Token()
				return e
			}
			if x == '[' {
				for d.More() {
					if e := walk(); e != nil {
						return e
					}
				}
				_, e = d.Token()
				return e
			}
		}
		return nil
	}
	if e := walk(); e != nil {
		return e
	}
	var extra any
	if e := d.Decode(&extra); !errors.Is(e, io.EOF) {
		return fmt.Errorf("trailing JSON")
	}
	return nil
}
func validateClientProfile(p config.Profile) error { return validateProfileForClient(p) }
func validateProfileForClient(p config.Profile) error { // config validation is intentionally repeated at the transport boundary
	if p.Name == config.LocalProfileName {
		return reason.New(reason.ReasonConfigInvalid, "profile name \"local\" is reserved for the built-in local authority")
	}
	if strings.TrimSpace(p.Endpoint) == "" {
		return reason.New(reason.ReasonConfigInvalid, "profile endpoint is required")
	}
	u, e := url.Parse(p.Endpoint)
	if e != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return reason.New(reason.ReasonConfigInvalid, "profile endpoint is invalid")
	}
	if u.Scheme != "https" {
		if !p.AllowInsecureHTTP || u.Scheme != "http" {
			return reason.New(reason.ReasonConfigInvalid, "HTTPS is required for profile endpoint unless insecure HTTP is explicitly allowed")
		}
	}
	if p.AuthorityID != "" && !validID(p.AuthorityID) {
		return reason.New(reason.ReasonConfigInvalid, "profile authority ID is invalid")
	}
	if p.RestoreID != "" && !validID(p.RestoreID) {
		return reason.New(reason.ReasonConfigInvalid, "profile restore ID is invalid")
	}
	if p.CertificateSHA256 != "" && (!hex64(p.CertificateSHA256) || u.Scheme != "https") {
		return reason.New(reason.ReasonConfigInvalid, "profile certificate pin requires HTTPS and 64 lowercase hexadecimal characters")
	}
	if p.NextCertificateSHA256 != "" {
		if p.CertificateSHA256 == "" {
			return reason.New(reason.ReasonConfigInvalid, "profile secondary certificate pin requires a primary certificate pin")
		}
		if !hex64(p.NextCertificateSHA256) || u.Scheme != "https" {
			return reason.New(reason.ReasonConfigInvalid, "profile secondary certificate pin requires HTTPS and 64 lowercase hexadecimal characters")
		}
	}
	return nil
}

// withCertificatePin makes the pinned leaf (and optional staged secondary
// leaf during rotation) the TLS trust root. Hostname/IP and validity checks
// remain explicit because pinned deployments commonly use a private or
// self-signed certificate.
func withCertificatePin(profile config.Profile, transport http.RoundTripper) (http.RoundTripper, error) {
	if profile.CertificateSHA256 == "" || !strings.HasPrefix(strings.ToLower(profile.Endpoint), "https://") {
		return transport, nil
	}
	base, ok := transport.(*http.Transport)
	if !ok {
		return nil, reason.New(reason.ReasonConfigInvalid, "pinned HTTPS requires the standard HTTP transport")
	}
	//lint:ignore SA1019 DialTLS is deprecated but must still be rejected because it bypasses TLSClientConfig.
	if base.DialTLS != nil || base.DialTLSContext != nil {
		return nil, reason.New(reason.ReasonConfigInvalid, "pinned HTTPS rejects custom TLS dialers")
	}
	clone := base.Clone()
	tlsConfig := clone.TLSClientConfig
	if tlsConfig == nil {
		tlsConfig = &tls.Config{}
	} else {
		tlsConfig = tlsConfig.Clone()
	}
	tlsConfig.InsecureSkipVerify = true // certificate pin is the configured trust root
	tlsConfig.VerifyConnection = certificatePinVerifier(profile.Endpoint, profile.CertificateSHA256, profile.NextCertificateSHA256)
	clone.TLSClientConfig = tlsConfig
	return clone, nil
}

func certificatePinVerifier(endpoint string, pins ...string) func(tls.ConnectionState) error {
	u, _ := url.Parse(endpoint)
	host := u.Hostname()
	return func(state tls.ConnectionState) error {
		if len(state.PeerCertificates) == 0 {
			return reason.New(reason.ReasonAuthorityMismatch, "remote certificate is missing")
		}
		leaf := state.PeerCertificates[0]
		now := time.Now()
		if now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
			return reason.New(reason.ReasonAuthorityMismatch, "remote certificate is not currently valid")
		}
		if err := leaf.VerifyHostname(host); err != nil {
			return reason.New(reason.ReasonAuthorityMismatch, "remote certificate does not match endpoint hostname")
		}
		digest := sha256.Sum256(leaf.Raw)
		matched := 0
		for _, expected := range pins {
			if expected == "" {
				continue
			}
			decoded, err := hex.DecodeString(expected)
			if err == nil && len(decoded) == sha256.Size {
				matched |= subtle.ConstantTimeCompare(digest[:], decoded)
			}
		}
		if matched != 1 {
			return reason.New(reason.ReasonAuthorityMismatch, "remote certificate does not match pinned certificate")
		}
		return nil
	}
}
