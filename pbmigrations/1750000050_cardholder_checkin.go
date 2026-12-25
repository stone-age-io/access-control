package pbmigrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Adds cardholders.checked_in_at and cardholders.checked_in_location: whether a
// visitor is on site right now, since when, and at which location.
//
// A pass does not answer that. It says when somebody MAY come in, it is often
// issued days ahead, and it runs out while they are still in the building. So
// "who is here" is its own fact, set by the person at the desk who saw them.
//
//   - checked_in_at is set = on site. Blank = not. There is no status field next
//     to it, because two fields that say the same thing can disagree.
//   - They hold the CURRENT visit only. Past visits are in audit_logs: a check-in
//     is an ordinary enroll-gated PATCH, which internal/changelog records, and the
//     revoke route writes its own row on the way out.
//   - Nothing clears them automatically. A pass that expires says nothing about
//     where its holder is, and a list used in an evacuation must not drop someone
//     because a clock ran out.
//
// Control-plane only: policykv.User is {id, status, roles}, so neither field
// reaches the edge, and neither has any bearing on a door decision.
//
// No CascadeDelete on the location. Deleting a site must not delete the people in
// it; they stay checked in, with no location, until somebody checks them out.
func init() {
	migrations.Register(func(app core.App) error {
		cardholders, err := app.FindCollectionByNameOrId("cardholders")
		if err != nil {
			return err
		}
		locations, err := app.FindCollectionByNameOrId("locations")
		if err != nil {
			return err
		}
		cardholders.Fields.Add(&core.DateField{Name: "checked_in_at"})
		cardholders.Fields.Add(&core.RelationField{
			Name:         "checked_in_location",
			CollectionId: locations.Id,
			MaxSelect:    1,
		})
		return app.Save(cardholders)
	}, func(app core.App) error {
		cardholders, err := app.FindCollectionByNameOrId("cardholders")
		if err != nil {
			return nil // already gone
		}
		cardholders.Fields.RemoveByName("checked_in_at")
		cardholders.Fields.RemoveByName("checked_in_location")
		return app.Save(cardholders)
	})
}
