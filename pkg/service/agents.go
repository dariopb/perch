package service

import (
	"context"
	"strings"

	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func (s *Service) Agents(ctx context.Context, host string) (model.AgentCatalog, error) {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	s.mu.Lock()
	h, err := s.availableLocked(host)
	if err != nil {
		s.unlockAndEmit()
		return model.AgentCatalog{}, err
	}
	g, e := h.host.Generation, h.epoch
	s.unlockAndEmit()
	ctx, cancel := s.requestContext(ctx)
	defer cancel()
	root, err := s.opts.Backend.Root(ctx, host)
	if err != nil {
		return model.AgentCatalog{}, safe(err)
	}
	if err = s.filesCurrent(host, h, g, e); err != nil {
		return model.AgentCatalog{}, err
	}
	out := model.AgentCatalog{HostID: host, Generation: g, Agents: []model.HostAgent{}}
	seen := map[string]bool{}
	if root != nil {
		if len(root.Agents) > 128 {
			return out, model.Err("limit_exceeded", "Too many advertised agents")
		}
		catalog := modelCatalog(root)
		for _, agent := range root.Agents {
			if agent.Provider == "" || len(agent.Provider) > 256 || strings.ContainsAny(agent.Provider, "\r\n\x00") || seen[agent.Provider] {
				continue
			}
			seen[agent.Provider] = true
			out.Agents = append(out.Agents, model.HostAgent{Provider: agent.Provider, Name: agent.DisplayName, Description: agent.Description, Models: catalog[agent.Provider], MultipleWorkingDirectories: agent.Capabilities != nil && agent.Capabilities.MultipleWorkingDirectories != nil})
		}
	}
	return publicProjection(out), nil
}

// The browser supplies only an ID. Its provider is derived from authoritative
// session state and validated against that host's current provider catalogue.
func (s *Service) messageModel(ctx context.Context, host string, session model.Session, in *model.TurnModel) (*ahptypes.ModelSelection, error) {
	if in == nil {
		return nil, nil
	}
	if in.ID == "" || len(in.ID) > 256 || strings.ContainsAny(in.ID, "\x00\r\n") {
		return nil, commandInvalid("Invalid model ID")
	}
	root, err := s.opts.Backend.Root(ctx, host)
	if err != nil {
		return nil, safe(err)
	}
	if root == nil {
		return nil, model.Err("unsupported", "Host advertises no models")
	}
	provider := session.Provider
	if provider == "" && len(root.Agents) == 1 {
		provider = root.Agents[0].Provider
	}
	for _, agent := range root.Agents {
		if provider != "" && agent.Provider == provider {
			for _, m := range agent.Models {
				if m.Provider == provider && m.Id == in.ID {
					return &ahptypes.ModelSelection{Id: in.ID}, nil
				}
			}
		}
	}
	return nil, commandInvalid("Model is not advertised by the session agent")
}
