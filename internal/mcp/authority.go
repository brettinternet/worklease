package mcp

import (
	"context"
	"os"
	"path/filepath"

	"github.com/brettinternet/worklease/internal/authority"
	"github.com/brettinternet/worklease/internal/config"
	"github.com/brettinternet/worklease/internal/handle"
	"github.com/brettinternet/worklease/internal/lease"
	"github.com/brettinternet/worklease/internal/reason"
	"github.com/brettinternet/worklease/internal/store"
)

type serviceBundle struct {
	authority   authority.Authority
	svc         *lease.Service
	st          *store.Store
	id          string
	remote      bool
	profile     *config.Profile
	profileName string
	client      *authority.HTTPClient
}

func (b serviceBundle) Close() {
	if b.st != nil {
		_ = b.st.Close()
	}
}

func (s *Server) ensureRemoteCredential() error {
	if s.profile != nil {
		if _, err := os.Stat(s.profile.Credential.Path); os.IsNotExist(err) {
			return reason.New(reason.ReasonAuthenticationRequired, "remote installation is not enrolled")
		}
	}
	return nil
}

func (s *Server) open(ctx context.Context, write bool) (serviceBundle, error) {
	if s.remote != nil {
		if err := s.ensureRemoteCredential(); err != nil {
			return serviceBundle{}, err
		}
		name := s.options.ProfileName
		if name == "" {
			name = s.profile.Name
		}
		return serviceBundle{authority: s.remote, id: s.profile.AuthorityID, remote: true, profile: s.profile, profileName: name, client: s.remoteClient}, nil
	}
	st, e := store.Open(ctx, s.options.Home, store.Options{ReadOnly: !write})
	if e != nil {
		return serviceBundle{}, e
	}
	svc := lease.New(st, nil, nil, lease.Defaults{TTL: s.options.TTL, PollInterval: s.options.PollInterval})
	local, e := authority.NewLocalAuthority(svc, st, s.options.PollInterval)
	if e != nil {
		_ = st.Close()
		return serviceBundle{}, e
	}
	return serviceBundle{authority: local, svc: svc, st: st, id: st.AuthorityID(), profileName: config.LocalProfileName}, nil
}

func (s *Server) openNamedAuthority(ctx context.Context, name string, expected *config.Profile, write bool) (serviceBundle, error) {
	if name == "" || name == config.LocalProfileName {
		st, err := store.Open(ctx, s.options.Home, store.Options{ReadOnly: !write})
		if err != nil {
			return serviceBundle{}, err
		}
		svc := lease.New(st, nil, nil, lease.Defaults{TTL: s.options.TTL, PollInterval: s.options.PollInterval})
		local, err := authority.NewLocalAuthority(svc, st, s.options.PollInterval)
		if err != nil {
			_ = st.Close()
			return serviceBundle{}, err
		}
		return serviceBundle{authority: local, svc: svc, st: st, id: st.AuthorityID(), profileName: config.LocalProfileName}, nil
	}
	profiles, _, err := config.LoadProfiles(config.UserProfilePaths(os.Getenv))
	if err != nil {
		return serviceBundle{}, err
	}
	profile, ok := profiles[name]
	if !ok || expected != nil && profile != *expected {
		return serviceBundle{}, reason.New(reason.ReasonAuthorityMismatch, "authority profile changed or is no longer trusted")
	}
	if expected != nil {
		profile = *expected
	}
	remote, client, err := s.remoteForProfile(name, profile)
	if err != nil {
		return serviceBundle{}, err
	}
	return serviceBundle{authority: remote, id: profile.AuthorityID, remote: true, profile: &profile, profileName: name, client: client}, nil
}

func (s *Server) remoteForProfile(name string, profile config.Profile) (authority.Authority, *authority.HTTPClient, error) {
	if profile.Name == "" {
		profile.Name = name
	}
	s.mu.Lock()
	if s.remotePool != nil {
		if entry, ok := s.remotePool[name]; ok && entry.profile == profile {
			s.mu.Unlock()
			return entry.authority, entry.client, nil
		}
	}
	s.mu.Unlock()

	pending := authority.NewFilePendingStore(filepath.Join(s.options.Home, "pending", name))
	client, err := authority.NewHTTPClient(profile, pending, nil)
	if err != nil {
		return nil, nil, err
	}
	remote, err := authority.NewRemoteAuthority(client)
	if err != nil {
		client.CloseIdleConnections()
		return nil, nil, err
	}

	var replaced *authority.HTTPClient
	s.mu.Lock()
	if s.remotePool == nil {
		s.remotePool = map[string]*pooledRemote{}
	}
	if entry, ok := s.remotePool[name]; ok {
		if entry.profile == profile {
			s.mu.Unlock()
			client.CloseIdleConnections()
			return entry.authority, entry.client, nil
		}
		replaced = entry.client
	}
	s.remotePool[name] = &pooledRemote{profile: profile, client: client, authority: remote}
	s.mu.Unlock()
	if replaced != nil {
		replaced.CloseIdleConnections()
	}
	return remote, client, nil
}

func (s *Server) closeRemoteClients() {
	s.mu.Lock()
	seen := make(map[*authority.HTTPClient]struct{}, len(s.remotePool)+1)
	clients := make([]*authority.HTTPClient, 0, len(s.remotePool)+1)
	if s.remoteClient != nil {
		seen[s.remoteClient] = struct{}{}
		clients = append(clients, s.remoteClient)
	}
	for _, entry := range s.remotePool {
		if entry != nil && entry.client != nil {
			if _, ok := seen[entry.client]; !ok {
				seen[entry.client] = struct{}{}
				clients = append(clients, entry.client)
			}
		}
	}
	s.remotePool = map[string]*pooledRemote{}
	s.mu.Unlock()
	for _, client := range clients {
		client.CloseIdleConnections()
	}
}

func (s *Server) openAuthorityForHandle(ctx context.Context, ref string, h handle.Handle, write bool) (serviceBundle, error) {
	if h.SchemaVersion != handle.RemoteSchemaVersion {
		bundle, err := s.openNamedAuthority(ctx, config.LocalProfileName, nil, write)
		if err == nil && bundle.id != h.AuthorityID {
			bundle.Close()
			return serviceBundle{}, reason.New(reason.ReasonAuthorityMismatch, "lease authority does not match")
		}
		return bundle, err
	}
	s.mu.Lock()
	runtime := s.leases[ref]
	bound, hasBinding := s.bindings[ref]
	var boundName string
	var boundProfile *config.Profile
	if hasBinding {
		boundName = bound.profileName
		if bound.profile != nil {
			profile := *bound.profile
			boundProfile = &profile
		}
	}
	if runtime != nil {
		boundName = runtime.profileName
		if runtime.profile != nil {
			profile := *runtime.profile
			boundProfile = &profile
		}
	}
	s.mu.Unlock()
	if hasBinding || runtime != nil {
		if boundProfile != nil {
			if boundProfile.AuthorityID != h.AuthorityID || boundProfile.RestoreID != h.RestoreID {
				return serviceBundle{}, reason.New(reason.ReasonAuthorityMismatch, "lease authority profile changed")
			}
		}
		bundle, err := s.openNamedAuthority(ctx, boundName, boundProfile, write)
		if err == nil && bundle.id != h.AuthorityID {
			bundle.Close()
			return serviceBundle{}, reason.New(reason.ReasonAuthorityMismatch, "lease authority does not match")
		}
		return bundle, err
	}
	if name := h.AuthorityProfileName; name != "" {
		startupName := s.options.ProfileName
		if startupName == "" && s.profile != nil {
			startupName = s.profile.Name
		}
		if s.remote != nil && s.profile != nil && name == startupName {
			if s.profile.AuthorityID != h.AuthorityID || h.RestoreID != "" && s.profile.RestoreID != h.RestoreID {
				return serviceBundle{}, reason.New(reason.ReasonAuthorityMismatch, "lease authority profile changed")
			}
			profile := *s.profile
			return serviceBundle{authority: s.remote, id: s.profile.AuthorityID, remote: true, profile: &profile, profileName: name, client: s.remoteClient}, nil
		}
		bundle, err := s.openNamedAuthority(ctx, name, nil, write)
		if err != nil {
			return serviceBundle{}, err
		}
		if !bundle.remote || bundle.profile == nil || bundle.id != h.AuthorityID || h.RestoreID != "" && bundle.profile.RestoreID != h.RestoreID {
			bundle.Close()
			return serviceBundle{}, reason.New(reason.ReasonAuthorityMismatch, "lease authority profile changed")
		}
		return bundle, nil
	}
	var candidates []config.Profile
	if s.profile != nil && s.profile.AuthorityID == h.AuthorityID && (h.RestoreID == "" || s.profile.RestoreID == h.RestoreID) {
		candidates = append(candidates, *s.profile)
	}
	profiles, _, err := config.LoadProfiles(config.UserProfilePaths(os.Getenv))
	if err != nil {
		return serviceBundle{}, err
	}
	for _, profile := range profiles {
		if profile.AuthorityID == h.AuthorityID && (h.RestoreID == "" || profile.RestoreID == h.RestoreID) {
			duplicate := false
			for _, existing := range candidates {
				if existing == profile {
					duplicate = true
				}
			}
			if !duplicate {
				candidates = append(candidates, profile)
			}
		}
	}
	if len(candidates) != 1 {
		return serviceBundle{}, reason.New(reason.ReasonAuthorityMismatch, "lease authority profile cannot be uniquely resolved")
	}
	name := candidates[0].Name
	if name == "" {
		for key, profile := range profiles {
			if profile == candidates[0] {
				name = key
				break
			}
		}
	}
	bundle, err := s.openNamedAuthority(ctx, name, &candidates[0], write)
	if err == nil && bundle.id != h.AuthorityID {
		bundle.Close()
		return serviceBundle{}, reason.New(reason.ReasonAuthorityMismatch, "lease authority does not match")
	}
	return bundle, err
}
