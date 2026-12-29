package pbmigrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Adds controllers.version: the build a controller runs, which accessd writes from
// its heartbeats, like last_seen. Control-plane only, never mirrored to KV.
func init() {
	migrations.Register(func(app core.App) error {
		controllers, err := app.FindCollectionByNameOrId("controllers")
		if err != nil {
			return err
		}
		controllers.Fields.Add(&core.TextField{Name: "version"})
		return app.Save(controllers)
	}, func(app core.App) error {
		controllers, err := app.FindCollectionByNameOrId("controllers")
		if err != nil {
			return nil // already gone
		}
		controllers.Fields.RemoveByName("version")
		return app.Save(controllers)
	})
}
