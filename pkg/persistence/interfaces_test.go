package persistence_test

import (
	"github.com/dariopb/perch/pkg/persistence"
	"github.com/dariopb/perch/pkg/service"
)

// Keep the production package free of service imports and import cycles while
// checking its structural integration against the actual application contracts.
var (
	_ service.Registry        = (*persistence.RegistryAdapter)(nil)
	_ service.AtomicHostStore = (*persistence.RegistryAdapter)(nil)
	_ service.SecretStore     = (*persistence.SecretAdapter)(nil)
)
