package registry

import (
	_ "embed"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
)

// Fork-only: models this fork routes before the upstream catalogs list them.
//
//go:embed models/fork_models.json
var forkModelsJSON []byte

// addForkModels appends fork models missing from a published catalog. An entry
// the catalog already has wins, so each fork model retires itself once the
// upstream catalog adds it.
func addForkModels(catalog *staticModelsJSON) {
	var fork staticModelsJSON
	if errUnmarshal := json.Unmarshal(forkModelsJSON, &fork); errUnmarshal != nil {
		log.Warnf("registry: failed to parse fork models.json: %v", errUnmarshal)
		return
	}
	for _, model := range fork.Claude {
		if model != nil && findStaticModel(catalog.Claude, model.ID) == nil {
			catalog.Claude = append(catalog.Claude, model)
		}
	}
}
