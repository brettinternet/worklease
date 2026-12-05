package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/brettinternet/worklease/internal/reason"
)

func TestProfileSelectionPrecedenceAndLocalFallback(t *testing.T) {
	dir := t.TempDir()
	paths := ProfilePaths{Profiles: filepath.Join(dir, "profiles.yaml"), Bindings: filepath.Join(dir, "bindings.yaml")}
	profiles := []Profile{{Name: "flag", Endpoint: "https://flag.example", AuthorityID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", RestoreID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Credential: CredentialDescriptor{Path: filepath.Join(dir, "flag.cred")}}, {Name: "env", Endpoint: "https://env.example", AuthorityID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", RestoreID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Credential: CredentialDescriptor{Path: filepath.Join(dir, "env.cred")}}, {Name: "bind", Endpoint: "https://bind.example", AuthorityID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", RestoreID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Credential: CredentialDescriptor{Path: filepath.Join(dir, "bind.cred")}}, {Name: "default", Endpoint: "https://default.example", AuthorityID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", RestoreID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Credential: CredentialDescriptor{Path: filepath.Join(dir, "default.cred")}}}
	if err := SaveProfiles(paths, profiles, "default"); err != nil {
		t.Fatal(err)
	}
	if err := SaveBindings(paths, map[string]string{rootedPath("/checkout"): "bind"}); err != nil {
		t.Fatal(err)
	}
	env := func(k string) string {
		if k == "WORKLEASE_PROFILE" {
			return "env"
		}
		return ""
	}
	got, err := SelectProfile(map[string]string{"profile": "flag"}, env, rootedPath("/checkout"), paths)
	if err != nil || got.Name != "flag" || got.Source != "flag" {
		t.Fatalf("flag precedence: %#v %v", got, err)
	}
	got, err = SelectProfile(nil, env, rootedPath("/checkout"), paths)
	if err != nil || got.Name != "env" {
		t.Fatalf("env precedence: %#v %v", got, err)
	}
	got, err = SelectProfile(nil, func(string) string { return "" }, rootedPath("/checkout"), paths)
	if err != nil || got.Name != "bind" {
		t.Fatalf("binding precedence: %#v %v", got, err)
	}
	got, err = SelectProfile(nil, func(string) string { return "" }, rootedPath("/other"), paths)
	if err != nil || got.Name != "default" {
		t.Fatalf("default precedence: %#v %v", got, err)
	}
	if err := os.Remove(paths.Profiles); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(paths.Bindings); err != nil {
		t.Fatal(err)
	}
	got, err = SelectProfile(nil, func(string) string { return "" }, rootedPath("/other"), paths)
	if err != nil || got.Profile != nil || got.Source != "local" {
		t.Fatalf("local fallback: %#v %v", got, err)
	}
}

func TestRepositoryBindingSelectionRejectsConflictingLegacyWorktreeBindings(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	paths := ProfilePaths{Profiles: filepath.Join(dir, "profiles.yaml"), Bindings: filepath.Join(dir, "bindings.yaml")}
	profile := func(name string) Profile {
		return Profile{Name: name, Endpoint: "https://" + name + ".example", AuthorityID: strings.Repeat("a", 32), Credential: CredentialDescriptor{Path: filepath.Join(dir, name+".credential")}}
	}
	if err := SaveProfiles(paths, []Profile{profile("main"), profile("legacy")}, ""); err != nil {
		t.Fatal(err)
	}
	mainRoot, linkedRoot := rootedPath("/checkout"), rootedPath("/checkout/.worktrees/agent")
	if err := SaveBindings(paths, map[string]string{mainRoot: "main", linkedRoot: "legacy"}); err != nil {
		t.Fatal(err)
	}
	_, err := SelectProfileForRoots(nil, func(string) string { return "" }, linkedRoot, mainRoot, paths)
	classified := reason.As(err)
	if classified == nil || classified.Reason != reason.ReasonProfileBindingConflict || !strings.Contains(err.Error(), strconv.Quote(paths.Bindings)) || !strings.Contains(err.Error(), strconv.Quote(mainRoot)) || !strings.Contains(err.Error(), strconv.Quote(linkedRoot)) {
		t.Fatalf("conflicting binding err=%v", err)
	}
	selected, err := SelectProfileForRoots(map[string]string{"profile": "legacy"}, func(string) string { return "" }, linkedRoot, mainRoot, paths)
	if err != nil || selected.Name != "legacy" || selected.Source != "flag" {
		t.Fatalf("explicit profile did not retain precedence: selection=%+v err=%v", selected, err)
	}
	if err := SaveBindings(paths, map[string]string{mainRoot: "main", linkedRoot: "main"}); err != nil {
		t.Fatal(err)
	}
	selected, err = SelectProfileForRoots(nil, func(string) string { return "" }, linkedRoot, mainRoot, paths)
	if err != nil || selected.Name != "main" || selected.Source != "binding" {
		t.Fatalf("matching legacy binding: selection=%+v err=%v", selected, err)
	}
	if err := SaveBindings(paths, map[string]string{linkedRoot: "legacy"}); err != nil {
		t.Fatal(err)
	}
	_, err = SelectProfileForRoots(nil, func(string) string { return "" }, linkedRoot, mainRoot, paths)
	classified = reason.As(err)
	if classified == nil || classified.Reason != reason.ReasonProfileBindingConflict {
		t.Fatalf("legacy binding without repository binding err=%v", err)
	}
}

func TestLocalSelectionIsReservedAndStopsEveryPrecedenceLayer(t *testing.T) {
	dir := t.TempDir()
	paths := ProfilePaths{Profiles: filepath.Join(dir, "profiles.yaml"), Bindings: filepath.Join(dir, "bindings.yaml")}
	remote := func(name string) Profile {
		return Profile{Name: name, Endpoint: "https://" + name + ".example", AuthorityID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Credential: CredentialDescriptor{Path: filepath.Join(dir, name)}}
	}
	if err := SaveProfiles(paths, []Profile{remote("lower"), remote("default")}, "local"); err != nil {
		t.Fatal(err)
	}
	if err := SaveBindings(paths, map[string]string{rootedPath("/checkout"): "local"}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, source string
		flags        map[string]string
		env          string
		root         string
	}{
		{"flag", "flag", map[string]string{"profile": "local"}, "lower", rootedPath("/checkout")},
		{"env", "env", nil, "local", rootedPath("/checkout")},
		{"binding", "binding", nil, "", rootedPath("/checkout")},
		{"default", "default", nil, "", rootedPath("/other")},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			got, err := SelectProfile(test.flags, func(key string) string {
				if key == "WORKLEASE_PROFILE" {
					return test.env
				}
				return ""
			}, test.root, paths)
			if err != nil || got.Profile != nil || got.Name != LocalProfileName || got.Source != test.source {
				t.Fatalf("selection=%#v err=%v", got, err)
			}
		})
	}
	got, err := SelectProfile(nil, func(string) string { return "" }, rootedPath("/missing"), ProfilePaths{Profiles: filepath.Join(dir, "missing"), Bindings: filepath.Join(dir, "missing-bindings")})
	if err != nil || got.Profile != nil || got.Name != LocalProfileName || got.Source != "local" {
		t.Fatalf("implicit selection=%#v err=%v", got, err)
	}
	if err := SaveProfiles(paths, []Profile{remote("lower")}, LocalProfileName); err != nil {
		t.Fatal(err)
	}
	_, defaultName, err := LoadProfiles(paths)
	if err != nil || defaultName != LocalProfileName {
		t.Fatalf("explicit default=%q err=%v", defaultName, err)
	}
}

func TestPersistedLocalProfileFailsClosedWithMigrationGuidance(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "profiles.yaml")
	data := []byte("profiles:\n  - name: local\n    endpoint: https://old.example\n    credential:\n      path: " + filepath.Join(dir, "credential") + "\ndefault: local\n")
	if err := writePrivate(path, data); err != nil {
		t.Fatal(err)
	}
	_, _, err := LoadProfiles(ProfilePaths{Profiles: path})
	if err == nil || !strings.Contains(err.Error(), "rename") || !strings.Contains(err.Error(), "credential path") {
		t.Fatalf("collision error=%v", err)
	}
}

func TestProfileAllowsExplicitInsecureHTTPEndpointAndRejectsUnknownFields(t *testing.T) {
	dir := t.TempDir()
	p := Profile{Name: "lan", Endpoint: "http://192.168.1.20:8080", AllowInsecureHTTP: true, Credential: CredentialDescriptor{Path: filepath.Join(dir, "c")}}
	if err := SaveProfiles(ProfilePaths{Profiles: filepath.Join(dir, "p")}, []Profile{p}, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad"), []byte("profiles:\n - name: x\n   endpoint: https://x\n   credential:\n     path: /tmp/c\n     secret: nope\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadProfiles(ProfilePaths{Profiles: filepath.Join(dir, "bad")}); err == nil {
		t.Fatal("unknown nested profile field accepted")
	}
	if err := os.WriteFile(filepath.Join(dir, "legacy"), []byte("profiles:\n - name: x\n   endpoint: http://192.168.1.20:8080\n   devHttp: true\n   credential:\n     path: /tmp/c\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadProfiles(ProfilePaths{Profiles: filepath.Join(dir, "legacy")}); err == nil {
		t.Fatal("removed devHttp profile field accepted")
	}
	p.AllowInsecureHTTP = false
	if err := validateProfile(p); err == nil {
		t.Fatal("insecure endpoint accepted")
	}
}

func TestLowerHexOfLength(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		value  string
		length int
		want   bool
	}{
		{name: "digits and lowercase", value: "a1b2", length: 4, want: true},
		{name: "wrong length", value: "a1b", length: 4},
		{name: "uppercase", value: "A1b2", length: 4},
		{name: "non-hex", value: "g1b2", length: 4},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := lowerHexOfLength(test.value, test.length); got != test.want {
				t.Fatalf("lowerHexOfLength(%q, %d) = %v, want %v", test.value, test.length, got, test.want)
			}
		})
	}
}

func TestProfileSecondaryCertificatePinValidation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	paths := ProfilePaths{Profiles: filepath.Join(dir, "profiles.yaml")}
	cred := CredentialDescriptor{Path: filepath.Join(dir, "cred")}
	primary := strings.Repeat("a", 64)
	secondary := strings.Repeat("b", 64)

	valid := Profile{
		Name:                  "team",
		Endpoint:              "https://authority.example:8443",
		AuthorityID:           strings.Repeat("1", 32),
		RestoreID:             strings.Repeat("2", 32),
		CertificateSHA256:     primary,
		NextCertificateSHA256: secondary,
		Credential:            cred,
	}
	if err := SaveProfiles(paths, []Profile{valid}, "team"); err != nil {
		t.Fatalf("SaveProfiles valid secondary pin: %v", err)
	}
	loaded, _, err := LoadProfiles(paths)
	if err != nil {
		t.Fatalf("LoadProfiles: %v", err)
	}
	if loaded["team"].NextCertificateSHA256 != secondary {
		t.Fatalf("loaded nextCertificateSha256 = %q, want %q", loaded["team"].NextCertificateSHA256, secondary)
	}

	cases := []struct {
		name    string
		mutate  func(*Profile)
		wantErr string
	}{
		{
			name:    "requires primary pin",
			mutate:  func(p *Profile) { p.CertificateSHA256 = "" },
			wantErr: "requires a primary certificate pin",
		},
		{
			name:    "rejects uppercase hex",
			mutate:  func(p *Profile) { p.NextCertificateSHA256 = strings.Repeat("B", 64) },
			wantErr: "64 lowercase hexadecimal",
		},
		{
			name:    "rejects short hex",
			mutate:  func(p *Profile) { p.NextCertificateSHA256 = "abcd" },
			wantErr: "64 lowercase hexadecimal",
		},
		{
			name: "rejects http",
			mutate: func(p *Profile) {
				p.Endpoint = "http://authority.example:8080"
				p.AllowInsecureHTTP = true
			},
			wantErr: "requires HTTPS",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := valid
			tc.mutate(&p)
			err := validateProfile(p)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("validateProfile err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

// rootedPath makes a slash path absolute on the current platform.
func rootedPath(path string) string {
	rooted, err := filepath.Abs(filepath.FromSlash(path))
	if err != nil {
		panic(err)
	}
	return rooted
}
