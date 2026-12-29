package commandapi_test

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

// What the firmware routes refuse, all of it before anything is sent to NATS.
func TestFirmwareRefusals(t *testing.T) {
	app := newApp(t)
	token := func(u *core.Record) string {
		tok, err := u.NewAuthToken()
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	topology := token(seedUser(t, app, "topology@cmd.dev", "topology"))
	command := token(seedUser(t, app, "command@cmd.dev", "command"))

	// The fixture's controller is not an ESP32 board.
	ctrl, err := app.FindFirstRecordByFilter("controllers", "model != 'kincony-f8'")
	if err != nil {
		t.Fatal(err)
	}

	var form bytes.Buffer
	w := multipart.NewWriter(&form)
	part, _ := w.CreateFormFile("file", "photo.bin")
	_, _ = part.Write([]byte("not firmware"))
	_ = w.Close()

	for _, c := range []struct {
		name, url, token string
		body             io.Reader
		contentType      string
		status           int
		content          string
	}{
		{"upload without topology", "/api/firmware", command, nil, "", http.StatusForbidden, "Insufficient permissions"},
		{"update without topology", "/api/controllers/" + ctrl.Id + "/update", command, nil, "", http.StatusForbidden, "Insufficient permissions"},
		{"upload without a login", "/api/firmware", "", nil, "", http.StatusUnauthorized, `"status":401`},
		{"upload of another file", "/api/firmware", topology, &form, w.FormDataContentType(), http.StatusBadRequest, "ot an update file"},
		{"upload of no file", "/api/firmware", topology, strings.NewReader("{}"), "application/json", http.StatusBadRequest, "o file"},
		{"update of a Linux controller", "/api/controllers/" + ctrl.Id + "/update", topology, nil, "", http.StatusBadRequest, "kincony-f8"},
		{"update of an unknown controller", "/api/controllers/nothing/update", topology, nil, "", http.StatusNotFound, "ontroller not found"},
	} {
		headers := map[string]string{"Authorization": c.token}
		if c.contentType != "" {
			headers["Content-Type"] = c.contentType
		}
		(&tests.ApiScenario{
			Name: c.name, Method: http.MethodPost, URL: c.url, Body: c.body, Headers: headers,
			ExpectedStatus: c.status, ExpectedContent: []string{c.content},
			TestAppFactory:        func(testing.TB) *tests.TestApp { return app },
			DisableTestAppCleanup: true,
			BeforeTestFunc:        func(_ testing.TB, _ *tests.TestApp, e *core.ServeEvent) { registerBridge(e) },
		}).Test(t)
	}
}
