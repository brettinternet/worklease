package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/brettinternet/worklease/internal/authority"
	"github.com/brettinternet/worklease/internal/config"
	"github.com/brettinternet/worklease/internal/handle"
	"github.com/brettinternet/worklease/internal/output"
	"github.com/brettinternet/worklease/internal/reason"
	urfave "github.com/urfave/cli/v3"
	"golang.org/x/term"
)

const insecureHTTPWarning = "warning: insecure HTTP exposes Worklease credentials and claim data to the network"

func profileCommands(s *boundary) []*urfave.Command {
	leaf := func(name, usage, args, detail string, flags []urfave.Flag, action func(context.Context, *urfave.Command) error) *urfave.Command {
		usageText := "worklease profile " + name
		if args != "" {
			usageText += " " + args
		}
		description := usage + "."
		if detail != "" {
			description += " " + detail
		}
		return &urfave.Command{Name: name, Usage: usage, UsageText: usageText, Description: description + "\n\nExamples:\n  " + usageText, Flags: flags, Action: action}
	}
	add := leaf("add", "add a trusted remote authority profile", "NAME", "NAME is required; the reserved built-in name local cannot be added.", []urfave.Flag{&urfave.StringFlag{Name: "endpoint", Usage: "remote authority `URL`"}, &urfave.StringFlag{Name: "authority-id", Usage: "expected authority `ID`"}, &urfave.StringFlag{Name: "certificate-sha256", Usage: "expected DER leaf certificate SHA-256 `HEX`"}, &urfave.BoolFlag{Name: "allow-insecure-http", Usage: "allow cleartext HTTP to the remote authority"}}, profileAddAction(s))
	list := leaf("list", "list trusted remote authority profiles and built-in local", "", "The built-in local selection is shown separately from persisted remote profiles.", nil, profileListAction(s))
	list.Aliases = []string{"ls"}
	show := leaf("show", "show one trusted remote authority profile", "[NAME]", "Without NAME, normal profile selection precedence chooses the profile and the selecting rule is reported.", nil, profileShowAction(s))
	trust := leaf("trust", "stage, promote, or clear a secondary pinned TLS certificate", "NAME (--next-certificate-sha256 HEX | --promote-next | --clear-next)", "NAME is required; updates pinned TLS trust without re-enrolling or touching credentials.", []urfave.Flag{
		&urfave.StringFlag{Name: "next-certificate-sha256", Usage: "stage secondary DER leaf certificate SHA-256 `HEX`"},
		&urfave.BoolFlag{Name: "promote-next", Usage: "promote the staged secondary certificate pin to primary"},
		&urfave.BoolFlag{Name: "clear-next", Usage: "clear the staged secondary certificate pin"},
	}, profileTrustAction(s))
	remove := leaf("remove", "remove one trusted remote authority profile", "NAME", "NAME is required; the built-in local selection cannot be removed.", nil, profileRemoveAction(s))
	def := leaf("default", "show or select the default authority profile", "[NAME]", "Without NAME, reports the configured default (including local) or that no default is configured.", nil, profileDefaultAction(s))
	bind := leaf("bind", "bind this repository's worktrees to an authority profile", "NAME [--cwd DIR]", "NAME is required; local binds every worktree to the built-in authority. A targeted legacy worktree binding is removed. Alias: use.", []urfave.Flag{&urfave.StringFlag{Name: "cwd", Usage: "checkout `DIR` to bind"}}, profileBindAction(s, false))
	bind.Aliases = []string{"use"}
	unbind := leaf("unbind", "remove this repository's authority binding", "[--cwd DIR]", "This command takes no profile NAME. A targeted legacy worktree binding is removed. Alias: unuse.", []urfave.Flag{&urfave.StringFlag{Name: "cwd", Usage: "checkout `DIR` to unbind"}}, profileBindAction(s, true))
	unbind.Aliases = []string{"unuse"}
	profile := &urfave.Command{
		Name: "profile", Usage: "manage authority profiles", UsageText: "worklease profile <add|list|show|trust|remove|default|bind|unbind>",
		Description: "Manage owner-private remote authority profiles and checkout bindings. A Git checkout binding applies to every worktree in the repository. Selection precedence is --profile, WORKLEASE_PROFILE, repository binding, user default, then implicit local. Selecting local explicitly stops fallback without creating a remote profile; --local instead forces local and conflicts with any profile flag or environment selection. Binding or unbinding from a linked worktree changes the repository binding and removes that worktree's legacy override. Conflicting legacy worktree bindings fail closed and require manual reconciliation in the owner-private bindings file. A persisted remote profile named local must be renamed manually together with its default and binding references while retaining its credential path.\n\nExamples:\n  worklease profile list",
		Commands:    []*urfave.Command{add, list, show, trust, remove, def, bind, unbind},
		OnUsageError: func(_ context.Context, cmd *urfave.Command, err error, _ bool) error {
			return s.handle(cmd, reason.Invalid(err.Error()))
		},
		Action: func(_ context.Context, cmd *urfave.Command) error {
			if cmd.Args().Len() > 0 {
				return s.handle(cmd, reason.Invalid(fmt.Sprintf("unknown command %q; use 'worklease profile show %s' to inspect a profile", cmd.Args().First(), cmd.Args().First())))
			}
			if s.jsonRequested(cmd) {
				return s.handle(cmd, reason.Invalid("profile requires a subcommand"))
			}
			return urfave.ShowSubcommandHelp(cmd)
		},
	}
	enroll := &urfave.Command{Name: "enroll", Usage: "enroll this installation with a remote authority", UsageText: "worklease enroll [--profile NAME] [--invite-file FILE | --invite-fd N] [--label TEXT]", Description: "Redeem an invitation without exposing either bearer in argv or output. Without an invite option, an interactive terminal prompts without echo. HTTP artifacts additionally require --allow-insecure-http.\n\nExamples:\n  worklease enroll --invite-file invite.artifact", Flags: []urfave.Flag{&urfave.StringFlag{Name: "invite-file", Usage: "owner-private invite artifact or legacy secret `FILE`"}, &urfave.IntFlag{Name: "invite-fd", Usage: "inherited invite descriptor `N`", HideDefault: true}, &urfave.StringFlag{Name: "label", Usage: "installation label `TEXT`"}, &urfave.BoolFlag{Name: "allow-insecure-http", Usage: "explicitly allow an HTTP invite artifact"}}, Action: enrollAction(s)}
	return []*urfave.Command{profile, enroll}
}

func profileNameArg(cmd *urfave.Command) (string, error) {
	name := strings.TrimSpace(cmd.Args().First())
	if name == "" {
		return "", reason.Invalid("profile name is required")
	}
	return name, nil
}

func profileAddAction(s *boundary) func(context.Context, *urfave.Command) error {
	return func(ctx context.Context, cmd *urfave.Command) error {
		name, err := profileNameArg(cmd)
		if err != nil {
			return s.handle(cmd, err)
		}
		if name == config.LocalProfileName {
			return s.handle(cmd, reason.New(reason.ReasonConfigInvalid, "profile name \"local\" is reserved for the built-in local authority; choose a different remote profile name"))
		}
		paths := config.UserProfilePaths(os.Getenv)
		profiles, defaultName, err := config.LoadProfiles(paths)
		if err != nil {
			return s.handle(cmd, reason.New(reason.ReasonConfigInvalid, err.Error()))
		}
		if _, exists := profiles[name]; exists {
			return s.handle(cmd, reason.New(reason.ReasonConfigInvalid, "profile already exists"))
		}
		profile := config.Profile{Name: name, Endpoint: strings.TrimRight(strings.TrimSpace(cmd.String("endpoint")), "/"), AuthorityID: strings.TrimSpace(cmd.String("authority-id")), CertificateSHA256: strings.TrimSpace(cmd.String("certificate-sha256")), AllowInsecureHTTP: cmd.Bool("allow-insecure-http"), Credential: config.CredentialDescriptor{Path: filepath.Join(filepath.Dir(paths.Profiles), "credentials", name)}}
		if profile.AllowInsecureHTTP && !s.jsonRequested(cmd) {
			if _, err := fmt.Fprintln(s.errWriter, insecureHTTPWarning); err != nil {
				return err
			}
		}
		client, err := authority.NewHTTPClient(profile, authority.NewFilePendingStore(filepath.Join(filepath.Dir(paths.Profiles), "pending", name)), nil)
		if err != nil {
			return s.handle(cmd, err)
		}
		metadata, err := client.Metadata(ctx)
		if err != nil {
			return s.handle(cmd, err)
		}
		if profile.AuthorityID != "" && profile.AuthorityID != metadata.AuthorityID {
			return s.handle(cmd, reason.New(reason.ReasonAuthorityMismatch, "discovered authority does not match"))
		}
		profile.AuthorityID, profile.RestoreID = metadata.AuthorityID, metadata.RestoreID
		profiles[name] = profile
		if err := saveProfileMap(paths, profiles, defaultName); err != nil {
			return s.handle(cmd, reason.New(reason.ReasonStorageFailure, err.Error()))
		}
		return writeProfileResult(s, cmd, "profile-add", profile)
	}
}

func saveProfileMap(paths config.ProfilePaths, profiles map[string]config.Profile, defaultName string) error {
	names := make([]string, 0, len(profiles))
	for name := range profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	values := make([]config.Profile, 0, len(names))
	for _, name := range names {
		values = append(values, profiles[name])
	}
	return config.SaveProfiles(paths, values, defaultName)
}
func writeProfileResult(s *boundary, cmd *urfave.Command, operation string, value any) error {
	if s.jsonRequested(cmd) {
		return output.WriteSuccess(s.writer, operation, map[string]any{"profile": value})
	}
	_, err := fmt.Fprintf(s.writer, "%s completed\n", operation)
	return err
}
func profileListAction(s *boundary) func(context.Context, *urfave.Command) error {
	return func(_ context.Context, cmd *urfave.Command) error {
		profiles, def, err := config.LoadProfiles(config.UserProfilePaths(os.Getenv))
		if err != nil {
			return s.handle(cmd, err)
		}
		if s.jsonRequested(cmd) {
			return output.WriteSuccess(s.writer, "profile-list", map[string]any{
				"profiles": profiles,
				"default":  def,
				"local":    map[string]any{"name": config.LocalProfileName, "builtin": true},
			})
		}
		names := make([]string, 0, len(profiles)+1)
		names = append(names, config.LocalProfileName)
		for n := range profiles {
			names = append(names, n)
		}
		sort.Strings(names)
		_, err = fmt.Fprintln(s.writer, strings.Join(names, "\n"))
		return err
	}
}

func nullableProfileName(name string) any {
	if name == "" {
		return nil
	}
	return name
}

func localProfileView(source string) map[string]any {
	view := map[string]any{"name": config.LocalProfileName, "builtin": true}
	if source != "" {
		view["selectionSource"] = source
	}
	return view
}
func profileShowAction(s *boundary) func(context.Context, *urfave.Command) error {
	return func(_ context.Context, cmd *urfave.Command) error {
		name := strings.TrimSpace(cmd.Args().First())
		if name == "" {
			selected, err := profileSelection(cmd)
			if err != nil {
				return s.handle(cmd, err)
			}
			if selected.Profile == nil {
				if s.jsonRequested(cmd) {
					return output.WriteSuccess(s.writer, "profile-show", map[string]any{"profile": localProfileView(selected.Source), "builtin": true, "selectionSource": selected.Source})
				}
				_, err = fmt.Fprintf(s.writer, "%s (selected by %s)\n", config.LocalProfileName, selected.Source)
				return err
			}
			if s.jsonRequested(cmd) {
				return output.WriteSuccess(s.writer, "profile-show", map[string]any{"profile": selected.Profile, "selectionSource": selected.Source})
			}
			_, err = fmt.Fprintf(s.writer, "%s (selected by %s)\n", selected.Name, selected.Source)
			return err
		}
		if name == config.LocalProfileName {
			if s.jsonRequested(cmd) {
				return output.WriteSuccess(s.writer, "profile-show", map[string]any{"profile": localProfileView("named"), "builtin": true})
			}
			_, err := fmt.Fprintln(s.writer, "local (built-in local authority)")
			return err
		}
		profiles, _, err := config.LoadProfiles(config.UserProfilePaths(os.Getenv))
		if err != nil {
			return s.handle(cmd, err)
		}
		p, ok := profiles[name]
		if !ok {
			return s.handle(cmd, reason.New(reason.ReasonConfigMissing, "profile is not defined"))
		}
		return writeProfileResult(s, cmd, "profile-show", p)
	}
}

func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !(s[i] >= '0' && s[i] <= '9' || s[i] >= 'a' && s[i] <= 'f') {
			return false
		}
	}
	return true
}

func profileTrustAction(s *boundary) func(context.Context, *urfave.Command) error {
	return func(_ context.Context, cmd *urfave.Command) error {
		name, err := profileNameArg(cmd)
		if err != nil {
			return s.handle(cmd, err)
		}
		if name == config.LocalProfileName {
			return s.handle(cmd, reason.New(reason.ReasonConfigInvalid, "profile name \"local\" is reserved for the built-in local authority and has no TLS pin"))
		}
		stageSet := cmd.IsSet("next-certificate-sha256")
		promoteSet := cmd.Bool("promote-next")
		clearSet := cmd.Bool("clear-next")
		actions := 0
		if stageSet {
			actions++
		}
		if promoteSet {
			actions++
		}
		if clearSet {
			actions++
		}
		if actions != 1 {
			return s.handle(cmd, reason.Invalid("profile trust requires exactly one of --next-certificate-sha256, --promote-next, or --clear-next"))
		}
		paths := config.UserProfilePaths(os.Getenv)
		profiles, defaultName, err := config.LoadProfiles(paths)
		if err != nil {
			return s.handle(cmd, reason.New(reason.ReasonConfigInvalid, err.Error()))
		}
		profile, ok := profiles[name]
		if !ok {
			return s.handle(cmd, reason.New(reason.ReasonConfigMissing, "profile is not defined"))
		}
		if profile.AllowInsecureHTTP || !strings.HasPrefix(strings.ToLower(profile.Endpoint), "https://") || profile.CertificateSHA256 == "" {
			return s.handle(cmd, reason.New(reason.ReasonConfigInvalid, "profile trust rotation requires an HTTPS profile with a primary certificate pin"))
		}
		switch {
		case stageSet:
			next := strings.TrimSpace(cmd.String("next-certificate-sha256"))
			if !isLowerHex64(next) {
				return s.handle(cmd, reason.New(reason.ReasonConfigInvalid, "profile secondary certificate pin requires HTTPS and 64 lowercase hexadecimal characters"))
			}
			if next == profile.CertificateSHA256 {
				return s.handle(cmd, reason.Invalid("secondary certificate pin must differ from primary certificate pin"))
			}
			profile.NextCertificateSHA256 = next
		case promoteSet:
			if profile.NextCertificateSHA256 == "" {
				return s.handle(cmd, reason.New(reason.ReasonConfigInvalid, "no secondary certificate pin is staged to promote"))
			}
			profile.CertificateSHA256 = profile.NextCertificateSHA256
			profile.NextCertificateSHA256 = ""
		case clearSet:
			profile.NextCertificateSHA256 = ""
		}
		profiles[name] = profile
		if err := saveProfileMap(paths, profiles, defaultName); err != nil {
			return s.handle(cmd, reason.New(reason.ReasonStorageFailure, err.Error()))
		}
		return writeProfileResult(s, cmd, "profile-trust", profile)
	}
}
func profileRemoveAction(s *boundary) func(context.Context, *urfave.Command) error {
	return func(_ context.Context, cmd *urfave.Command) error {
		name, err := profileNameArg(cmd)
		if err != nil {
			return s.handle(cmd, err)
		}
		if name == config.LocalProfileName {
			return s.handle(cmd, reason.New(reason.ReasonConfigInvalid, "profile name \"local\" is reserved for the built-in local authority and cannot be removed"))
		}
		paths := config.UserProfilePaths(os.Getenv)
		profiles, def, err := config.LoadProfiles(paths)
		if err != nil {
			return s.handle(cmd, err)
		}
		if _, ok := profiles[name]; !ok {
			return s.handle(cmd, reason.New(reason.ReasonConfigMissing, "profile is not defined"))
		}
		delete(profiles, name)
		if def == name {
			def = ""
		}
		if err := saveProfileMap(paths, profiles, def); err != nil {
			return s.handle(cmd, err)
		}
		return writeProfileResult(s, cmd, "profile-remove", name)
	}
}
func profileDefaultAction(s *boundary) func(context.Context, *urfave.Command) error {
	return func(_ context.Context, cmd *urfave.Command) error {
		name := strings.TrimSpace(cmd.Args().First())
		paths := config.UserProfilePaths(os.Getenv)
		profiles, defaultName, err := config.LoadProfiles(paths)
		if err != nil {
			return s.handle(cmd, err)
		}
		if name == "" {
			if s.jsonRequested(cmd) {
				return output.WriteSuccess(s.writer, "profile-default", map[string]any{"default": nullableProfileName(defaultName)})
			}
			if defaultName == "" {
				_, err = fmt.Fprintln(s.writer, "no default profile")
			} else {
				_, err = fmt.Fprintln(s.writer, defaultName)
			}
			return err
		}
		if name != config.LocalProfileName {
			if _, ok := profiles[name]; !ok {
				return s.handle(cmd, reason.New(reason.ReasonConfigMissing, "profile is not defined"))
			}
		}
		if err := saveProfileMap(paths, profiles, name); err != nil {
			return s.handle(cmd, err)
		}
		return writeProfileResult(s, cmd, "profile-default", name)
	}
}
func profileBindAction(s *boundary, remove bool) func(context.Context, *urfave.Command) error {
	return func(_ context.Context, cmd *urfave.Command) error {
		paths := config.UserProfilePaths(os.Getenv)
		cwd := strings.TrimSpace(cmd.String("cwd"))
		if cwd == "" {
			cwd = mustGetwd()
		}
		checkoutRoot, repositoryRoot, err := handle.BindingRoots(cwd, nil)
		if err != nil {
			return s.handle(cmd, err)
		}
		bindings, err := config.LoadBindings(paths)
		if err != nil {
			return s.handle(cmd, err)
		}
		if checkoutRoot != repositoryRoot {
			delete(bindings, checkoutRoot)
		}
		op := "profile-bind"
		if remove {
			delete(bindings, repositoryRoot)
			op = "profile-unbind"
		} else {
			name, e := profileNameArg(cmd)
			if e != nil {
				return s.handle(cmd, e)
			}
			profiles, _, e := config.LoadProfiles(paths)
			if e != nil {
				return s.handle(cmd, e)
			}
			if name != config.LocalProfileName {
				if _, ok := profiles[name]; !ok {
					return s.handle(cmd, reason.New(reason.ReasonConfigMissing, "profile is not defined"))
				}
			}
			bindings[repositoryRoot] = name
		}
		if err := config.SaveBindings(paths, bindings); err != nil {
			return s.handle(cmd, err)
		}
		return writeProfileResult(s, cmd, op, repositoryRoot)
	}
}

var readHiddenInvite = func() (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", reason.New(reason.ReasonCredentialSourceConflict, "invite source is required when stdin is not a terminal")
	}
	if _, err := fmt.Fprint(os.Stderr, "Invite: "); err != nil {
		return "", reason.New(reason.ReasonCredentialUnsafe, "invite prompt is unavailable")
	}
	value, err := term.ReadPassword(fd)
	_, _ = fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", reason.New(reason.ReasonCredentialUnsafe, "invite prompt could not be read")
	}
	return strings.TrimSpace(string(value)), nil
}

func inviteInputFromCommand(cmd *urfave.Command) (string, *authority.InviteArtifact, error) {
	var raw []byte
	path := strings.TrimSpace(cmd.String("invite-file"))
	fdSet := cmd.IsSet("invite-fd")
	if (path != "") == fdSet {
		if path == "" && !fdSet {
			value, err := readHiddenInvite()
			if err != nil {
				return "", nil, err
			}
			raw = []byte(value)
		} else {
			return "", nil, reason.New(reason.ReasonCredentialSourceConflict, "exactly one invite source is required")
		}
	} else if path != "" {
		var err error
		raw, err = handle.ReadOwnerPrivate(path, authority.MaxInviteArtifactBytes+1)
		if err != nil {
			return "", nil, reason.New(reason.ReasonCredentialUnsafe, "invite source cannot be read safely")
		}
	} else {
		fd := cmd.Int("invite-fd")
		if fd < 0 {
			return "", nil, reason.New(reason.ReasonCredentialUnsafe, "invite descriptor is invalid")
		}
		var err error
		raw, err = handle.ReadBoundedFD(fd, authority.MaxInviteArtifactBytes+1)
		if err != nil {
			return "", nil, err
		}
	}
	if len(raw) > 0 && raw[len(raw)-1] == '\n' {
		raw = raw[:len(raw)-1]
	}
	if len(raw) > authority.MaxInviteArtifactBytes {
		return "", nil, reason.New(reason.ReasonCredentialUnsafe, "invite source is oversized")
	}
	value := string(raw)
	if artifact, err := authority.DecodeInviteArtifact(value); err == nil {
		return artifact.Invite, &artifact, nil
	}
	if err := validateTokenCLI(value); err != nil {
		return "", nil, err
	}
	return value, nil, nil
}

func enrollAction(s *boundary) func(context.Context, *urfave.Command) error {
	return func(ctx context.Context, cmd *urfave.Command) error {
		if cmd.Bool("local") {
			return s.handle(cmd, reason.New(reason.ReasonCredentialSourceConflict, "--local cannot be used with enrollment"))
		}
		if strings.TrimSpace(cmd.String("profile")) == config.LocalProfileName {
			return s.handle(cmd, reason.New(reason.ReasonConfigInvalid, "profile name \"local\" is reserved for the built-in local authority and cannot be enrolled"))
		}
		invite, artifact, err := inviteInputFromCommand(cmd)
		if err != nil {
			return s.handle(cmd, err)
		}
		paths := config.UserProfilePaths(os.Getenv)
		profiles, _, err := config.LoadProfiles(paths)
		if err != nil {
			return s.handle(cmd, err)
		}
		var selected config.ProfileSelection
		if artifact != nil {
			name := strings.TrimSpace(cmd.String("profile"))
			if name == "" {
				name = artifact.ProfileHint
			}
			if name == "" {
				name = "remote"
			}
			if strings.HasPrefix(strings.ToLower(artifact.Endpoint), "http://") && !cmd.Bool("allow-insecure-http") {
				return s.handle(cmd, reason.New(reason.ReasonConfigInvalid, "HTTP invite artifacts require --allow-insecure-http"))
			}
			if err := config.ValidateRemoteProfileName(name); err != nil {
				return s.handle(cmd, reason.New(reason.ReasonConfigInvalid, err.Error()))
			}
			profile, exists := profiles[name]
			if exists {
				if profile.Endpoint != artifact.Endpoint || profile.AuthorityID != artifact.AuthorityID || profile.CertificateSHA256 != artifact.CertificateSHA256 {
					return s.handle(cmd, reason.New(reason.ReasonAuthorityMismatch, "invite artifact conflicts with the established profile trust"))
				}
			} else {
				profile = config.Profile{Name: name, Endpoint: artifact.Endpoint, AuthorityID: artifact.AuthorityID, CertificateSHA256: artifact.CertificateSHA256, AllowInsecureHTTP: cmd.Bool("allow-insecure-http"), Credential: config.CredentialDescriptor{Path: filepath.Join(filepath.Dir(paths.Profiles), "credentials", name)}}
			}
			selected = config.ProfileSelection{Profile: &profile, Name: name, Source: "artifact"}
		} else {
			selected, err = profileSelection(cmd)
			if err != nil {
				return s.handle(cmd, err)
			}
			if selected.Profile == nil {
				return s.handle(cmd, reason.New(reason.ReasonConfigMissing, "remote profile is required"))
			}
		}
		cfg, err := configForCommand(cmd)
		if err != nil {
			return s.handle(cmd, err)
		}
		client, err := authority.NewHTTPClient(*selected.Profile, authority.NewFilePendingStore(filepath.Join(cfg.Home, "pending", selected.Name)), nil)
		if err != nil {
			return s.handle(cmd, err)
		}
		label := strings.TrimSpace(cmd.String("label"))
		if label == "" {
			label = selected.Name
		}
		profile, result, err := client.Enroll(ctx, invite, label, paths)
		if err != nil {
			return s.handle(cmd, err)
		}
		if s.jsonRequested(cmd) {
			return output.WriteSuccess(s.writer, "enroll", map[string]any{"profile": profile.Name, "installation": result})
		}
		if _, err = fmt.Fprintf(s.writer, "enrolled profile %s (role: %s)\n", profile.Name, result.Role); err != nil {
			return err
		}
		if strings.TrimSpace(cmd.String("invite-file")) != "" {
			_, err = fmt.Fprintln(s.writer, "invite consumed; remove the local invite file when it is no longer needed")
		}
		return err
	}
}
