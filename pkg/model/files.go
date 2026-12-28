package model

import "github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

// Paths are relative to an advertised session working directory, never URIs.
type FileSelection struct {
	Root  int      `json:"root"`
	Path  string   `json:"path"`
	Paths []string `json:"paths,omitempty"`
}
type ChangeSelection struct {
	Changeset int    `json:"changeset"`
	File      string `json:"file,omitempty"`
	Side      string `json:"side,omitempty"`
	Revision  string `json:"revision"`
	Operation string `json:"operation,omitempty"`
	Confirmed bool   `json:"confirmed,omitempty"`
}
type ChangesView struct {
	Revision string                  `json:"revision"`
	State    ahptypes.ChangesetState `json:"state"`
}
