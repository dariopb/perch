package acpagent

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

func (s *server) trace(event, session string, fields object) {
	if s.diagnostics == nil {
		return
	}

	fields["event"], fields["session"], fields["backend"] = event, session, s.provider
	fields["time"] = time.Now().UTC()
	raw, err := json.Marshal(fields)
	if err == nil {
		_, _ = s.diagnostics.Write(append(raw, '\n'))
	}
}

func (s *server) traceTools(event, session string, defs []ahptypes.ToolDefinition) {
	if s.diagnostics == nil {
		return
	}
	names := make([]string, 0, len(defs))
	for _, def := range defs {
		names = append(names, def.Name)
	}
	raw, _ := json.Marshal(defs)
	s.trace(event, session, object{"tools": names, "fingerprint": fmt.Sprintf("%x", sha256.Sum256(raw))})
}
