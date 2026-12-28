package model

// AgentCatalog admits only public provider identities, labels and capabilities.
// Credentials, provider metadata and management connection details are excluded.
type AgentCatalog struct {
	HostID     string      `json:"hostId"`
	Generation uint64      `json:"generation"`
	Agents     []HostAgent `json:"agents"`
}
type HostAgent struct {
	Provider                   string             `json:"provider"`
	Name                       string             `json:"name"`
	Description                string             `json:"description,omitempty"`
	MultipleWorkingDirectories bool               `json:"multipleWorkingDirectories"`
	Models                     []SessionModelInfo `json:"models"`
}
