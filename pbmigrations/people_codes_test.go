package pbmigrations_test

import (
	"regexp"
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// An upgrade keeps an employee number as the code where it can be one, and gives
// everybody else a generated code.
func TestPeopleGetCodesOnUpgrade(t *testing.T) {
	app := newApp(t)
	runner := core.NewMigrationsRunner(app, core.AppMigrations)
	if _, err := runner.Down(1); err != nil {
		t.Fatalf("down: %v", err)
	}

	insert := func(collection string, fields map[string]any) string {
		t.Helper()
		col, err := app.FindCollectionByNameOrId(collection)
		if err != nil {
			t.Fatal(err)
		}
		rec := core.NewRecord(col)
		for name, v := range fields {
			rec.Set(name, v)
		}
		if err := app.Save(rec); err != nil {
			t.Fatalf("save %s: %v", collection, err)
		}
		return rec.Id
	}
	person := func(name, number, created string) string {
		id := insert("cardholders", map[string]any{"name": name, "external_id": number, "status": "active", "password": "0123456789abcdef"})
		if _, err := app.DB().Update("cardholders", dbx.Params{"created": created}, dbx.HashExp{"id": id}).Execute(); err != nil {
			t.Fatal(err)
		}
		return id
	}
	kept := person("Kept", "EMP-1", "2026-01-01 00:00:00.000Z")
	spaced := person("Spaced", "EMP 2", "2026-01-02 00:00:00.000Z")
	none := person("None", "", "2026-01-03 00:00:00.000Z")
	older := person("Older", "EMP-3", "2026-01-04 00:00:00.000Z")
	newer := person("Newer", "EMP-3", "2026-01-05 00:00:00.000Z")
	carded := person("Carded", "EMP-4", "2026-01-06 00:00:00.000Z")
	insert("credentials", map[string]any{"value": "emp-4", "type": "wiegand", "status": "active", "user": carded})
	tap := insert("events", map[string]any{"kind": "tap", "user": kept, "user_name": "Kept"})
	unlock := insert("events", map[string]any{"kind": "tap", "user": "badge:" + kept})
	command := insert("events", map[string]any{"kind": "tap", "user": "guard@test.dev"})
	operator := insert("users", map[string]any{"email": "guard@test.dev", "password": "0123456789abcdef"})

	if _, err := runner.Up(); err != nil {
		t.Fatalf("up: %v", err)
	}

	generated := regexp.MustCompile(`^[A-Z0-9]{3}-[A-Z0-9]{3}$`)
	for _, tc := range []struct{ id, code, externalID string }{
		{kept, "EMP-1", "EMP-1"},
		{spaced, "", "EMP 2"},
		{none, "", ""},
		{older, "", "EMP-3"},
		{newer, "", ""},
		{carded, "", "EMP-4"},
	} {
		rec, err := app.FindRecordById("cardholders", tc.id)
		if err != nil {
			t.Fatal(err)
		}
		name, code := rec.GetString("name"), rec.GetString("code")
		if tc.code != "" && code != tc.code {
			t.Errorf("%s: code = %q, want %q", name, code, tc.code)
		}
		if tc.code == "" && !generated.MatchString(code) {
			t.Errorf("%s: code = %q, want a generated one", name, code)
		}
		if got := rec.GetString("external_id"); got != tc.externalID {
			t.Errorf("%s: external_id = %q, want %q", name, got, tc.externalID)
		}
	}
	for id, want := range map[string][3]string{tap: {"EMP-1"}, unlock: {"EMP-1"}, command: {"", operator, "guard@test.dev"}} {
		rec, err := app.FindRecordById("events", id)
		if err != nil {
			t.Fatal(err)
		}
		got := [3]string{rec.GetString("user_code"), rec.GetString("actor"), rec.GetString("actor_name")}
		if got != want {
			t.Errorf("event user_code, actor, actor_name = %q, want %q", got, want)
		}
	}
}
