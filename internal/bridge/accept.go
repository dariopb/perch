package bridge

import (
	"context"
	"io/fs"
	"path/filepath"
	"time"

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func changesetOperations() []ahptypes.ChangesetOperation {
	description := "Keep the displayed edits and remove them from Session Changes. Does not modify files or commit to Git."
	icon := "check"
	rejectDescription := "Discard the displayed edits and restore the session baseline (or last accepted version). Refuses newer disk edits."
	rejectIcon := "discard"
	return []ahptypes.ChangesetOperation{{
		Id: "accept", Label: "Accept changes", Description: &description, Icon: &icon,
		Scopes: []ahptypes.ChangesetOperationScope{ahptypes.ChangesetOperationScopeChangeset, ahptypes.ChangesetOperationScopeResource},
		Status: ahptypes.ChangesetOperationStatusIdle,
	}, {
		Id: "reject", Label: "Reject changes", Description: &rejectDescription, Icon: &rejectIcon,
		Scopes: []ahptypes.ChangesetOperationScope{ahptypes.ChangesetOperationScopeChangeset, ahptypes.ChangesetOperationScopeResource},
		Status: ahptypes.ChangesetOperationStatusIdle,
	}}
}

// InvokeChangesetOperation runs under the host mutex. Accept advances the
// baseline; reject (also callable as revert) restores saved before versions.
func (b *Bridge) InvokeChangesetOperation(p ahptypes.InvokeChangesetOperationParams) (ahptypes.InvokeChangesetOperationResult, error) {
	result := ahptypes.InvokeChangesetOperationResult{}
	var s *session
	for _, candidate := range b.sessions {
		if candidate.changeset == p.Channel && !candidate.disposed {
			s = candidate
			break
		}
	}
	state := b.host.ChangesetLocked(p.Channel)
	if s == nil || state == nil {
		return result, ahphost.Errorf(ahptypes.ErrorCodeNotFound, "Changeset not found")
	}
	if p.OperationId != "accept" && p.OperationId != "reject" && p.OperationId != "revert" {
		return result, ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "Unknown changeset operation")
	}
	if b.closing || s.starting || s.mapper != nil || s.draining || s.refreshing || len(s.deferred) != 0 || s.baseline == nil || s.current == nil || state.Status != ahptypes.ChangesetStatusReady {
		return result, ahphost.Errorf(ahptypes.ErrorCodeInvalidRequest, "Wait until the session and changeset are idle before changing the changeset")
	}
	if b.opts.Endpoint != "" && s.zot == nil {
		return result, ahphost.Errorf(ahptypes.ErrorCodeInvalidRequest, "Reconnect to the external host before changing the changeset")
	}
	if !b.opts.LegacyRPC && s.zot != nil {
		ctx, cancel := context.WithTimeout(b.ctx, 3*time.Second)
		remote, err := s.zot.GetState(ctx)
		cancel()
		if err != nil || remote.Busy {
			return result, ahphost.Errorf(ahptypes.ErrorCodeInvalidRequest, "Continuous host must be reachable and idle before changing the changeset")
		}
	}
	selected := map[string]bool{}
	if p.Target == nil {
		for _, file := range state.Files {
			selected[file.Id] = true
		}
	} else {
		target, ok := p.Target.Value.(*ahptypes.ChangesetOperationResourceTarget)
		if !ok {
			return result, ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "Operation supports whole changesets or files, not ranges")
		}
		for _, file := range state.Files {
			if file.Id == target.Resource {
				if target.Nonce != nil && (file.Nonce == nil || *target.Nonce != *file.Nonce) {
					return result, ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "The displayed change is stale; refresh before invoking the operation")
				}
				selected[file.Id] = true
				break
			}
		}
		if len(selected) == 0 {
			return result, ahphost.Errorf(ahptypes.ErrorCodeInvalidParams, "File is not in this changeset")
		}
	}

	if p.OperationId != "accept" {
		return result, b.rejectChangesLocked(s, state.Files, selected)
	}

	// Snapshots are immutable; clone the maps before advancing selected paths.
	baseline := &fileSnapshot{files: map[string][]byte{}, modes: map[string]fs.FileMode{}, omitted: map[string]bool{}}
	paths := map[string]bool{}
	for path, data := range s.baseline.files {
		baseline.files[path] = data
		baseline.modes[path] = s.baseline.modes[path]
		paths[path] = true
	}
	for path, omitted := range s.baseline.omitted {
		baseline.omitted[path] = omitted
	}
	for path := range s.current.files {
		paths[path] = true
	}
	for path := range paths {
		if !selected[ahphost.PathToFileURI(filepath.Join(s.cwd, path))] {
			continue
		}
		if data, exists := s.current.files[path]; exists {
			baseline.files[path] = data
			baseline.modes[path] = s.current.modes[path]
		} else {
			delete(baseline.files, path)
			delete(baseline.modes, path)
		}
	}
	remaining := []ahptypes.ChangesetFile{}
	for _, file := range state.Files {
		if !selected[file.Id] {
			remaining = append(remaining, file)
		}
	}
	s.baseline = baseline
	// Saved content stays retained for already-open diffs and reconnect replay.
	b.host.DispatchLocked(s.changeset, act(&ahptypes.ChangesetContentChangedAction{Files: remaining}))
	return result, nil
}
