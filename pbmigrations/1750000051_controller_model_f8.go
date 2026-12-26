package pbmigrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Adds the KinCony F8 (ESP32-S3) to controllers.model. The board runs the firmware
// in firmware/esp32, not the access-controller binary, but it is a controller like
// any other to the console: portals and aux points are bound to it.
func init() {
	migrations.Register(func(app core.App) error {
		return setControllerModels(app, "kincony-server-mini", "kincony-pi5r8", "kincony-f8")
	}, func(app core.App) error {
		return setControllerModels(app, "kincony-server-mini", "kincony-pi5r8")
	})
}

func setControllerModels(app core.App, models ...string) error {
	controllers, err := app.FindCollectionByNameOrId("controllers")
	if err != nil {
		return err
	}
	controllers.Fields.Add(&core.SelectField{Name: "model", Values: models, MaxSelect: 1})
	return app.Save(controllers)
}
