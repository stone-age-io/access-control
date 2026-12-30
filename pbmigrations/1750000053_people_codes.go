package pbmigrations

import (
	"fmt"
	"log/slog"
	"strings"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"github.com/stone-age-io/access-control/internal/people"
	"github.com/stone-age-io/kit/codes"
)

// ADR 0013 in platform-docs: people have codes.
//
//   - cardholders.code names the person in every message and policy key. It never
//     changes (internal/people). An existing person's code is their external_id,
//     when it can be a code, nobody else has it, and it is not the value of one of
//     their cards. Otherwise it is generated.
//   - cardholders.external_id is unique when set. Of two people with one number,
//     the older record keeps it and the log names the other.
//   - events.user becomes user_code. A row that held a cardholder's record id
//     gets their code. A row that held an operator's email moves to actor.
//   - events gains actor, the operator who sent a command, by record id, and
//     actor_name, their name at the time.
func init() {
	migrations.Register(func(app core.App) error {
		cardholders, err := app.FindCollectionByNameOrId("cardholders")
		if err != nil {
			return err
		}
		cardholders.Fields.Add(&core.TextField{Name: "code"})
		if err := app.Save(cardholders); err != nil {
			return err
		}
		if err := giveCodes(app); err != nil {
			return err
		}
		if err := dropRepeatedExternalIDs(app); err != nil {
			return err
		}
		cardholders.AddIndex("idx_cardholders_code", true, "code", "")
		cardholders.RemoveIndex("idx_cardholders_external_id")
		cardholders.AddIndex("idx_cardholders_external_id", true, "external_id", "external_id != ''")
		if err := app.Save(cardholders); err != nil {
			return err
		}

		events, err := app.FindCollectionByNameOrId("events")
		if err != nil {
			return err
		}
		events.Fields.GetByName("user").SetName("user_code")
		events.Fields.Add(&core.TextField{Name: "actor"}, &core.TextField{Name: "actor_name"})
		if err := app.Save(events); err != nil {
			return err
		}
		_, err = app.DB().NewQuery(`UPDATE events
			SET user_code = (SELECT code FROM cardholders WHERE id = replace(events.user_code, 'badge:', ''))
			WHERE replace(user_code, 'badge:', '') IN (SELECT id FROM cardholders)`).Execute()
		if err != nil {
			return err
		}
		_, err = app.DB().NewQuery(`UPDATE events
			SET actor = coalesce((SELECT id FROM users WHERE email = events.user_code), ''), actor_name = user_code, user_code = ''
			WHERE user_code LIKE '%@%'`).Execute()
		return err
	}, func(app core.App) error {
		if events, err := app.FindCollectionByNameOrId("events"); err == nil {
			if _, err := app.DB().NewQuery(`UPDATE events SET user_code = actor_name WHERE user_code = ''`).Execute(); err != nil {
				return err
			}
			if f := events.Fields.GetByName("user_code"); f != nil {
				f.SetName("user")
			}
			events.Fields.RemoveByName("actor")
			events.Fields.RemoveByName("actor_name")
			if err := app.Save(events); err != nil {
				return err
			}
		}
		cardholders, err := app.FindCollectionByNameOrId("cardholders")
		if err != nil {
			return nil // already gone
		}
		cardholders.RemoveIndex("idx_cardholders_code")
		cardholders.RemoveIndex("idx_cardholders_external_id")
		cardholders.AddIndex("idx_cardholders_external_id", false, "external_id", "")
		cardholders.Fields.RemoveByName("code")
		return app.Save(cardholders)
	})
}

type person struct {
	ID         string `db:"id"`
	Name       string `db:"name"`
	ExternalID string `db:"external_id"`
}

// giveCodes gives every existing person a code. The numbers that can be codes go
// first, so that a generated code cannot take one.
func giveCodes(app core.App) error {
	var all []person
	if err := app.DB().NewQuery("SELECT id, name, external_id FROM cardholders ORDER BY created, id").All(&all); err != nil {
		return err
	}
	var cards []struct {
		User  string `db:"user"`
		Value string `db:"value"`
	}
	if err := app.DB().NewQuery("SELECT user, value FROM credentials").All(&cards); err != nil {
		return err
	}
	owners := map[string]int{} // by external_id, in lower case
	for _, p := range all {
		owners[strings.ToLower(p.ExternalID)]++
	}
	isCard := map[string]bool{} // by record id and external_id
	for _, c := range cards {
		isCard[c.User+" "+strings.ToLower(c.Value)] = true
	}
	set := func(p person, code string) error {
		_, err := app.DB().Update("cardholders", dbx.Params{"code": code}, dbx.HashExp{"id": p.ID}).Execute()
		return err
	}
	var rest []person
	for _, p := range all {
		number := strings.ToLower(p.ExternalID)
		if !codes.Valid(p.ExternalID) || owners[number] > 1 || isCard[p.ID+" "+number] {
			rest = append(rest, p)
			continue
		}
		if err := set(p, p.ExternalID); err != nil {
			return err
		}
	}
	for _, p := range rest {
		code, err := people.NewCode(app)
		if err != nil {
			return err
		}
		if err := set(p, code); err != nil {
			return fmt.Errorf("give %s a code: %w", p.ID, err)
		}
	}
	return nil
}

// dropRepeatedExternalIDs clears an external_id that an older record also has,
// and says in the log whose it was.
func dropRepeatedExternalIDs(app core.App) error {
	var all []person
	if err := app.DB().NewQuery("SELECT id, name, external_id FROM cardholders WHERE external_id != '' ORDER BY created, id").All(&all); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, p := range all {
		if !seen[p.ExternalID] {
			seen[p.ExternalID] = true
			continue
		}
		if _, err := app.DB().Update("cardholders", dbx.Params{"external_id": ""}, dbx.HashExp{"id": p.ID}).Execute(); err != nil {
			return err
		}
		slog.Warn("two people had the same employee number, and it is now unique: the older record keeps it, and this one has none",
			"external_id", p.ExternalID, "cardholder", p.ID, "name", p.Name)
	}
	return nil
}
