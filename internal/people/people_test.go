package people_test

import (
	"regexp"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"
	"github.com/stone-age-io/access-control/internal/people"
	_ "github.com/stone-age-io/access-control/pbmigrations"
)

type kit struct {
	t   *testing.T
	app core.App
}

func setup(t *testing.T) kit {
	t.Helper()
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatalf("NewTestApp: %v", err)
	}
	t.Cleanup(app.Cleanup)
	people.Register(app)
	return kit{t, app}
}

func (k kit) record(collection string, fields map[string]any) *core.Record {
	k.t.Helper()
	col, err := k.app.FindCollectionByNameOrId(collection)
	if err != nil {
		k.t.Fatal(err)
	}
	rec := core.NewRecord(col)
	for name, v := range fields {
		rec.Set(name, v)
	}
	return rec
}

func (k kit) person(code string) *core.Record {
	return k.record("cardholders", map[string]any{"code": code, "name": "P", "status": "active", "password": "0123456789abcdef"})
}

func (k kit) save(rec *core.Record) *core.Record {
	k.t.Helper()
	if err := k.app.Save(rec); err != nil {
		k.t.Fatalf("save: %v", err)
	}
	return rec
}

// refuse checks that the API's answer has a message for the field: it is what the
// console shows.
func (k kit) refuse(rec *core.Record, field, why string) {
	k.t.Helper()
	err := k.app.Save(rec)
	if err == nil {
		k.t.Errorf("saved %s", why)
	} else if router.NewBadRequestError("", err).Data[field] == nil {
		k.t.Errorf("%s: the answer has no message for %s: %v", why, field, err)
	}
}

func TestCodes(t *testing.T) {
	k := setup(t)

	shape := regexp.MustCompile(`^[A-Z0-9]{3}-[A-Z0-9]{3}$`)
	if got := k.save(k.person(" ")).GetString("code"); !shape.MatchString(got) {
		t.Errorf("a blank code became %q, want XXX-XXX", got)
	}
	if got := k.save(k.person(" EMP-1 ")).GetString("code"); got != "EMP-1" {
		t.Errorf("a typed code became %q, want it trimmed and otherwise as typed", got)
	}
	k.refuse(k.person("emp-1"), "code", "a code that differs only in case")
	k.refuse(k.person("EMP 2"), "code", "a code that cannot be a KV key")

	rec, err := k.app.FindFirstRecordByData("cardholders", "code", "EMP-1")
	if err != nil {
		t.Fatal(err)
	}
	rec.Set("name", "New Name")
	k.save(rec)
	rec.Set("code", "EMP-3")
	k.refuse(rec, "code", "a changed code")
}

func TestCardIsNotTheCode(t *testing.T) {
	k := setup(t)
	holder, other := k.save(k.person("EMP-1")), k.save(k.person("EMP-2"))
	card := func(value string, who *core.Record) *core.Record {
		return k.record("credentials", map[string]any{"value": value, "type": "wiegand", "status": "active", "user": who.Id})
	}
	k.refuse(card("emp-1", holder), "value", "a card that is its holder's code")
	k.save(card("EMP-1", other)) // somebody else's code opens nothing of theirs
	rec := k.save(card("CARD-9", holder))
	rec.Set("value", "EMP-1")
	k.refuse(rec, "value", "a card changed to its holder's code")
}
