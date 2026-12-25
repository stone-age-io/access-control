package badgeapi

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

// seedDesk returns an app with a location, a visitor holding a live pass, and tokens for
// an operator with `enroll` and one without.
func seedDesk(t *testing.T) (app *tests.TestApp, visitor, location *core.Record, enroll, viewer string) {
	t.Helper()
	app = newGuardedApp(t)

	locations, err := app.FindCollectionByNameOrId("locations")
	if err != nil {
		t.Fatalf("locations collection: %v", err)
	}
	location = core.NewRecord(locations)
	location.Set("code", "DESK-1")
	location.Set("timezone", "UTC")
	if err := app.Save(location); err != nil {
		t.Fatalf("save location: %v", err)
	}

	visitor = mkCardholder(t, app, "Guest", "guest@test.dev", map[string]any{
		"kind": KindVisitor, "badge_login": true,
	})
	mkCredential(t, app, visitor.Id, "V-DESKPASS1")

	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		t.Fatalf("users collection: %v", err)
	}
	token := func(email string, permissions ...string) string {
		op := core.NewRecord(users)
		op.SetEmail(email)
		op.SetPassword("operator-password")
		op.Set("permissions", permissions)
		if err := app.Save(op); err != nil {
			t.Fatalf("save operator: %v", err)
		}
		tok, err := op.NewAuthToken()
		if err != nil {
			t.Fatalf("operator token: %v", err)
		}
		return tok
	}
	return app, visitor, location, token("desk@test.dev", "enroll"), token("guard@test.dev", "command")
}

func checkInRecord(t *testing.T, app core.App, id, location string) {
	t.Helper()
	rec, err := app.FindRecordById("cardholders", id)
	if err != nil {
		t.Fatalf("reload visitor: %v", err)
	}
	rec.Set("checked_in_at", time.Now().UTC())
	rec.Set("checked_in_location", location)
	if err := app.Save(rec); err != nil {
		t.Fatalf("check in: %v", err)
	}
}

// Checking in is a plain PATCH from the console, so the collection rule is the whole gate.
func TestCheckInNeedsEnroll(t *testing.T) {
	for _, tc := range []struct {
		name   string
		enroll bool
		status int
	}{
		{"an enroll operator checks a visitor in", true, http.StatusOK},
		{"an operator without enroll cannot", false, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, visitor, location, enroll, viewer := seedDesk(t)
			token := viewer
			if tc.enroll {
				token = enroll
			}
			(&tests.ApiScenario{
				Name:   tc.name,
				Method: http.MethodPatch,
				URL:    "/api/collections/cardholders/records/" + visitor.Id,
				Body: strings.NewReader(
					`{"checked_in_at":"2026-12-24T09:00:00Z","checked_in_location":"` + location.Id + `"}`),
				Headers:               map[string]string{"Authorization": token},
				TestAppFactory:        func(testing.TB) *tests.TestApp { return app },
				DisableTestAppCleanup: true,
				ExpectedStatus:        tc.status,
				ExpectedContent:       []string{`{`},
				AfterTestFunc: func(t testing.TB, app *tests.TestApp, _ *http.Response) {
					rec, err := app.FindRecordById("cardholders", visitor.Id)
					if err != nil {
						t.Fatalf("reload visitor: %v", err)
					}
					here := !rec.GetDateTime("checked_in_at").IsZero() &&
						rec.GetString("checked_in_location") == location.Id
					if here != tc.enroll {
						t.Errorf("checked in = %v, want %v", here, tc.enroll)
					}
				},
			}).Test(t)
		})
	}
}

// A visitor with no email and no pass is what puts somebody who is walked in by hand on
// the list. It is an ordinary create, so it must work through the collection API.
func TestVisitorRecordedWithoutAPass(t *testing.T) {
	app, _, location, enroll, _ := seedDesk(t)
	body := `{"name":"Walked In","kind":"visitor","status":"active",` +
		`"password":"nobody-has-seen-this","passwordConfirm":"nobody-has-seen-this",` +
		`"checked_in_at":"2026-12-24T09:00:00Z","checked_in_location":"` + location.Id + `"}`

	// Twice: two people with no email must not collide on the unique email index.
	for range 2 {
		(&tests.ApiScenario{
			Name:                  "record a visitor with no email",
			Method:                http.MethodPost,
			URL:                   "/api/collections/cardholders/records",
			Body:                  strings.NewReader(body),
			Headers:               map[string]string{"Authorization": enroll},
			TestAppFactory:        func(testing.TB) *tests.TestApp { return app },
			DisableTestAppCleanup: true,
			ExpectedStatus:        http.StatusOK,
			ExpectedContent:       []string{`"checked_in_at":"2026-12-24 09:00:00`, `"badge_login":false`},
		}).Test(t)
	}
}

// Revoking ends a visit whole: the pass and the check-in end together, the person stays,
// and the audit row keeps the arrival the fields no longer hold.
func TestRevokeChecksTheVisitorOut(t *testing.T) {
	app, visitor, location, enroll, _ := seedDesk(t)
	checkInRecord(t, app, visitor.Id, location.Id)

	(&tests.ApiScenario{
		Name:                  "check out",
		Method:                http.MethodPost,
		URL:                   "/api/badge/visitors/" + visitor.Id + "/revoke",
		Headers:               map[string]string{"Authorization": enroll},
		TestAppFactory:        func(testing.TB) *tests.TestApp { return app },
		DisableTestAppCleanup: true,
		BeforeTestFunc: func(_ testing.TB, app *tests.TestApp, e *core.ServeEvent) {
			testHandler(app).registerVisitorRoutes(e)
		},
		ExpectedStatus:  http.StatusOK,
		ExpectedContent: []string{visitor.Id},
	}).Test(t)

	rec, err := app.FindRecordById("cardholders", visitor.Id)
	if err != nil {
		t.Fatalf("the visitor is gone after a check-out: %v", err)
	}
	if !rec.GetDateTime("checked_in_at").IsZero() || rec.GetString("checked_in_location") != "" {
		t.Error("still checked in after a check-out")
	}
	for _, status := range credStatuses(t, app, visitor.Id) {
		if status != "revoked" {
			t.Errorf("credential status = %q after a check-out, want revoked", status)
		}
	}

	row, err := app.FindFirstRecordByData("audit_logs", "record_id", visitor.Id)
	if err != nil {
		t.Fatalf("no audit row for the check-out: %v", err)
	}
	after := row.GetString("after")
	for _, want := range []string{`"checkedOutFrom":"DESK-1"`, `"checkedInAt":"`} {
		if !strings.Contains(after, want) {
			t.Errorf("audit row %s does not contain %s", after, want)
		}
	}
}

// Checking out somebody whose pass is good for another day is a plain PATCH that clears the
// two fields. It must leave the pass alone: that is the difference from the revoke route.
func TestCheckOutByPatchKeepsThePass(t *testing.T) {
	app, visitor, location, enroll, _ := seedDesk(t)
	checkInRecord(t, app, visitor.Id, location.Id)

	(&tests.ApiScenario{
		Name:                  "check out and keep the pass",
		Method:                http.MethodPatch,
		URL:                   "/api/collections/cardholders/records/" + visitor.Id,
		Body:                  strings.NewReader(`{"checked_in_at":"","checked_in_location":""}`),
		Headers:               map[string]string{"Authorization": enroll},
		TestAppFactory:        func(testing.TB) *tests.TestApp { return app },
		DisableTestAppCleanup: true,
		ExpectedStatus:        http.StatusOK,
		ExpectedContent:       []string{`"checked_in_at":""`, `"checked_in_location":""`},
	}).Test(t)

	if got := credStatuses(t, app, visitor.Id); len(got) != 1 || got[0] != "active" {
		t.Errorf("credential statuses = %v after a check-out that keeps the pass, want [active]", got)
	}
}

// Neither half of a visit may depend on the other: a pass is cancelled for somebody who
// never came, and somebody with no pass still has to be able to leave.
func TestEndVisitWithOnlyOneHalf(t *testing.T) {
	app, visitor, location, _, _ := seedDesk(t)
	if err := endVisit(app, visitor); err != nil {
		t.Fatalf("end a visit that never started: %v", err)
	}
	if got := credStatuses(t, app, visitor.Id); len(got) != 1 || got[0] != "revoked" {
		t.Errorf("credential statuses = %v, want [revoked]", got)
	}

	walkIn := mkCardholder(t, app, "Walked In", "", map[string]any{
		"kind": KindVisitor, "checked_in_at": time.Now().UTC(), "checked_in_location": location.Id,
	})
	if err := endVisit(app, walkIn); err != nil {
		t.Fatalf("check out a visitor with no pass: %v", err)
	}
	rec, err := app.FindRecordById("cardholders", walkIn.Id)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !rec.GetDateTime("checked_in_at").IsZero() {
		t.Error("a visitor with no pass is still checked in after a check-out")
	}
}

// Deleting a site must not delete the people checked in at it, or take them off the list.
func TestDeletingALocationKeepsVisitorsCheckedIn(t *testing.T) {
	app, visitor, location, _, _ := seedDesk(t)
	checkInRecord(t, app, visitor.Id, location.Id)
	if err := app.Delete(location); err != nil {
		t.Fatalf("delete location: %v", err)
	}
	rec, err := app.FindRecordById("cardholders", visitor.Id)
	if err != nil {
		t.Fatalf("the visitor went with the location: %v", err)
	}
	if rec.GetDateTime("checked_in_at").IsZero() {
		t.Error("deleting the location checked the visitor out")
	}
}
