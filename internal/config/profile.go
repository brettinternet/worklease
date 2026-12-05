package config

// Trusted profiles and project bindings are deliberately separate from the
// repository configuration file. A repository can contain neither a profile
// selection nor an endpoint override.

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/brettinternet/worklease/internal/handle"
	"github.com/brettinternet/worklease/internal/reason"
	"gopkg.in/yaml.v3"
)

type CredentialDescriptor struct {
	Path string `yaml:"path" json:"path"`
}

type Profile struct {
	Name                  string               `yaml:"name" json:"name"`
	Endpoint              string               `yaml:"endpoint" json:"endpoint"`
	AuthorityID           string               `yaml:"authorityId" json:"authorityId"`
	RestoreID             string               `yaml:"restoreId" json:"restoreId"`
	CertificateSHA256     string               `yaml:"certificateSha256,omitempty" json:"certificateSha256,omitempty"`
	NextCertificateSHA256 string               `yaml:"nextCertificateSha256,omitempty" json:"nextCertificateSha256,omitempty"`
	AllowInsecureHTTP     bool                 `yaml:"allowInsecureHTTP,omitempty" json:"allowInsecureHTTP,omitempty"`
	Credential            CredentialDescriptor `yaml:"credential" json:"credential"`
}

const LocalProfileName = "local"

type ProfileSelection struct {
	Profile *Profile
	Source  string // flag, env, binding, default, local, or forced-local
	Name    string
}

type ProfilePaths struct{ Profiles, Bindings string }

func UserProfilePaths(env func(string) string) ProfilePaths {
	if env == nil {
		env = os.Getenv
	}
	root := strings.TrimSpace(env("XDG_CONFIG_HOME"))
	if root == "" {
		if h, err := os.UserHomeDir(); err == nil {
			root = filepath.Join(h, ".config")
		}
	}
	return ProfilePaths{Profiles: filepath.Join(root, "worklease", "profiles.yaml"), Bindings: filepath.Join(root, "worklease", "bindings.yaml")}
}

// LoadProfiles reads only owner-private user data. Missing files are treated as
// empty stores so an unbound invocation remains local and network-free.
func LoadProfiles(paths ProfilePaths) (map[string]Profile, string, error) {
	profiles := map[string]Profile{}
	data, err := handle.ReadOwnerPrivate(paths.Profiles, 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return profiles, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("profiles file cannot be read safely")
	}
	var doc struct {
		Profiles []Profile `yaml:"profiles"`
		Default  string    `yaml:"default"`
	}
	if err := strictYAML(data, &doc, map[string]bool{"profiles": true, "default": true}); err != nil {
		return nil, "", err
	}
	for _, p := range doc.Profiles {
		if p.Name == LocalProfileName {
			return nil, "", reason.New(reason.ReasonConfigInvalid, fmt.Sprintf("profile %q is reserved for the built-in local authority; rename the remote profile and update its default and checkout bindings manually (retain credential path %q)", LocalProfileName, p.Credential.Path))
		}
		if err := validateProfile(p); err != nil {
			return nil, "", err
		}
		if _, exists := profiles[p.Name]; exists {
			return nil, "", fmt.Errorf("duplicate profile %q", p.Name)
		}
		profiles[p.Name] = p
	}
	return profiles, doc.Default, nil
}

func LoadBindings(paths ProfilePaths) (map[string]string, error) {
	data, err := handle.ReadOwnerPrivate(paths.Bindings, 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("bindings file cannot be read safely")
	}
	var doc struct {
		Bindings map[string]string `yaml:"bindings"`
	}
	if err := strictYAML(data, &doc, map[string]bool{"bindings": true}); err != nil {
		return nil, err
	}
	if doc.Bindings == nil {
		doc.Bindings = map[string]string{}
	}
	return doc.Bindings, nil
}

func LoadBinding(paths ProfilePaths, checkoutRoot string) (string, error) {
	bindings, err := LoadBindings(paths)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(bindings[checkoutRoot]), nil
}

func bindingForRoots(paths ProfilePaths, bindings map[string]string, checkoutRoot, repositoryRoot string) (string, error) {
	repositoryBinding := strings.TrimSpace(bindings[repositoryRoot])
	if checkoutRoot != repositoryRoot {
		legacyBinding := strings.TrimSpace(bindings[checkoutRoot])
		if legacyBinding != "" && legacyBinding != repositoryBinding {
			repositorySelection := repositoryBinding
			if repositorySelection == "" {
				repositorySelection = "<no binding>"
			}
			return "", reason.New(reason.ReasonProfileBindingConflict,
				fmt.Sprintf("linked worktree %q has a legacy binding to profile %q, while repository checkout %q has %s; manually reconcile these entries in owner-private bindings file %q", checkoutRoot, legacyBinding, repositoryRoot, repositorySelection, paths.Bindings))
		}
	}
	return repositoryBinding, nil
}

// SelectProfile implements the fixed precedence for one checkout root.
func SelectProfile(flags map[string]string, env func(string) string, checkoutRoot string, paths ProfilePaths) (ProfileSelection, error) {
	return SelectProfileForRoots(flags, env, checkoutRoot, checkoutRoot, paths)
}

// SelectProfileForRoots resolves profile precedence with per-worktree context
// and repository-wide binding roots kept distinct.
func SelectProfileForRoots(flags map[string]string, env func(string) string, checkoutRoot, repositoryRoot string, paths ProfilePaths) (ProfileSelection, error) {
	if env == nil {
		env = os.Getenv
	}
	profiles, defaultName, err := LoadProfiles(paths)
	if err != nil {
		return ProfileSelection{}, err
	}
	bindings, err := LoadBindings(paths)
	if err != nil {
		return ProfileSelection{}, err
	}
	name, source := strings.TrimSpace(flags["profile"]), "flag"
	if name == "" {
		name, source = strings.TrimSpace(env("WORKLEASE_PROFILE")), "env"
	}
	if name == "" {
		name, err = bindingForRoots(paths, bindings, checkoutRoot, repositoryRoot)
		source = "binding"
		if err != nil {
			return ProfileSelection{}, err
		}
	}
	if name == "" {
		name, source = strings.TrimSpace(defaultName), "default"
	}
	if name == "" {
		return ProfileSelection{Source: "local", Name: LocalProfileName}, nil
	}
	if name == LocalProfileName {
		return ProfileSelection{Source: source, Name: LocalProfileName}, nil
	}
	p, ok := profiles[name]
	if !ok {
		return ProfileSelection{}, fmt.Errorf("profile %q is not trusted", name)
	}
	return ProfileSelection{Profile: &p, Source: source, Name: name}, nil
}

func SaveProfiles(paths ProfilePaths, profiles []Profile, defaultName string) error {
	for _, p := range profiles {
		if err := validateProfile(p); err != nil {
			return err
		}
	}
	if defaultName != "" && defaultName != LocalProfileName {
		found := false
		for _, p := range profiles {
			found = found || p.Name == defaultName
		}
		if !found {
			return fmt.Errorf("default profile is not defined")
		}
	}
	data, err := yaml.Marshal(struct {
		Profiles []Profile `yaml:"profiles"`
		Default  string    `yaml:"default,omitempty"`
	}{profiles, defaultName})
	if err != nil {
		return err
	}
	return writePrivate(paths.Profiles, data)
}
func SaveBindings(paths ProfilePaths, bindings map[string]string) error {
	for root, name := range bindings {
		if !filepath.IsAbs(root) || strings.TrimSpace(name) == "" {
			return fmt.Errorf("invalid project binding")
		}
		if err := ValidateProfileName(strings.TrimSpace(name)); err != nil {
			return fmt.Errorf("invalid project binding: %w", err)
		}
	}
	data, err := yaml.Marshal(struct {
		Bindings map[string]string `yaml:"bindings"`
	}{bindings})
	if err != nil {
		return err
	}
	return writePrivate(paths.Bindings, data)
}

func ValidateProfileName(name string) error {
	if name == "" || name == "." || name == ".." || strings.TrimSpace(name) != name || len(name) > 128 || strings.ContainsAny(name, "/\\\x00\r\n") {
		return fmt.Errorf("profile name is invalid")
	}
	return nil
}

// ValidateRemoteProfileName validates names that identify persisted remote
// profiles. local is a built-in selection and must never be persisted as one.
func ValidateRemoteProfileName(name string) error {
	if err := ValidateProfileName(name); err != nil {
		return err
	}
	if name == LocalProfileName {
		return fmt.Errorf("profile name %q is reserved for the built-in local authority; choose a different remote profile name", LocalProfileName)
	}
	return nil
}

func validateProfile(p Profile) error {
	if err := ValidateRemoteProfileName(p.Name); err != nil {
		return err
	}
	u, err := url.Parse(p.Endpoint)
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" && u.Path != "/" {
		return fmt.Errorf("profile endpoint is invalid")
	}
	if u.Scheme != "https" {
		if !p.AllowInsecureHTTP || u.Scheme != "http" {
			return fmt.Errorf("HTTPS is required for profile endpoint unless insecure HTTP is explicitly allowed")
		}
	}
	if p.AuthorityID != "" && !lowerHexOfLength(p.AuthorityID, 32) {
		return fmt.Errorf("profile authority ID is invalid")
	}
	if p.RestoreID != "" && !lowerHexOfLength(p.RestoreID, 32) {
		return fmt.Errorf("profile restore ID is invalid")
	}
	if p.CertificateSHA256 != "" && (!lowerHexOfLength(p.CertificateSHA256, 64) || u.Scheme != "https") {
		return fmt.Errorf("profile certificate pin requires HTTPS and 64 lowercase hexadecimal characters")
	}
	if p.NextCertificateSHA256 != "" {
		if p.CertificateSHA256 == "" {
			return fmt.Errorf("profile secondary certificate pin requires a primary certificate pin")
		}
		if !lowerHexOfLength(p.NextCertificateSHA256, 64) || u.Scheme != "https" {
			return fmt.Errorf("profile secondary certificate pin requires HTTPS and 64 lowercase hexadecimal characters")
		}
	}
	if p.Credential.Path == "" || !filepath.IsAbs(p.Credential.Path) {
		return fmt.Errorf("credential path must be absolute")
	}
	return nil
}
func lowerHexOfLength(s string, length int) bool {
	if len(s) != length {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !(s[i] >= '0' && s[i] <= '9' || s[i] >= 'a' && s[i] <= 'f') {
			return false
		}
	}
	return true
}
func writePrivate(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := handle.EnsureOwnerPrivateDir(dir); err != nil {
		return err
	}
	return handle.WriteOwnerPrivate(path, data, 1<<20)
}
func strictYAML(data []byte, out any, known map[string]bool) error {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return fmt.Errorf("YAML is invalid")
	}
	if len(root.Content) == 0 || root.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("YAML must be an object")
	}
	n := root.Content[0]
	seen := map[string]bool{}
	for i := 0; i < len(n.Content); i += 2 {
		k := n.Content[i].Value
		if !known[k] || seen[k] {
			return fmt.Errorf("unknown or duplicate YAML field %q", k)
		}
		seen[k] = true
	}
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	decoder.KnownFields(true)
	if err := decoder.Decode(out); err != nil {
		return fmt.Errorf("YAML structure is invalid")
	}
	return nil
}
