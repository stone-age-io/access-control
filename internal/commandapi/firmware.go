package commandapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stone-age-io/access-control/internal/authz"
	"github.com/stone-age-io/access-control/internal/firmware"
)

// Firmware for the ESP32 board. accessd keeps one file per board model, in an
// object store bucket under the model's name, and each upload replaces it. An
// operator then tells one board at a time to install it. The board checks the
// signature, not accessd.

const (
	storeTimeout = 5 * time.Second
	// A board needs about 20 s to fetch and check an update.
	updateTimeout = 2 * time.Minute
)

// noAccess is why the bucket most often does not answer.
const noAccess = "the firmware bucket does not answer: accessd's NATS role may lack the permissions for it (contract/nats_roles/accessd.yaml)"

type firmwareInfo struct {
	Model    string    `json:"model"`
	Version  string    `json:"version"`
	Uploaded time.Time `json:"uploaded"`
}

// getFirmware lists what boards can update to: one entry, or none.
func (b *bridge) getFirmware(e *core.RequestEvent) error {
	list := []firmwareInfo{}
	ctx, cancel := context.WithTimeout(e.Request.Context(), storeTimeout)
	defer cancel()
	store, err := b.nc.JS.ObjectStore(ctx, firmware.Bucket)
	if err == nil {
		var info *jetstream.ObjectInfo
		if info, err = store.GetInfo(ctx, firmware.Model); err == nil {
			list = append(list, firmwareInfo{firmware.Model, info.Metadata["version"], info.ModTime})
		}
	}
	// No bucket and no file are the same: nothing was uploaded yet.
	if err != nil && !errors.Is(err, jetstream.ErrBucketNotFound) && !errors.Is(err, jetstream.ErrObjectNotFound) {
		b.log.Error("firmware bucket", "error", err)
		return e.Error(http.StatusBadGateway, noAccess, nil)
	}
	return e.JSON(http.StatusOK, map[string]any{"firmware": list})
}

// putFirmware takes an update file, in the form field "file".
func (b *bridge) putFirmware(e *core.RequestEvent) error {
	if err := authz.RequireCapability(e, authz.CapTopology); err != nil {
		return err
	}
	f, _, err := e.Request.FormFile("file")
	if err != nil {
		return e.BadRequestError("no file", err)
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return e.BadRequestError("the file did not arrive", err)
	}
	version, err := firmware.UpdateVersion(data)
	if err != nil {
		return e.BadRequestError(err.Error(), nil)
	}

	ctx, cancel := context.WithTimeout(e.Request.Context(), time.Minute)
	defer cancel()
	// Made here and not at startup, so that an install without such a board needs
	// neither the bucket nor the permissions for it.
	store, err := b.nc.EnsureObjectStore(ctx, firmware.Bucket)
	if err != nil {
		b.log.Error("firmware bucket", "error", err)
		return e.Error(http.StatusBadGateway, noAccess, nil)
	}
	_, err = store.Put(ctx, jetstream.ObjectMeta{
		Name:     firmware.Model,
		Metadata: map[string]string{"version": version},
	}, bytes.NewReader(data))
	if err != nil {
		b.log.Error("firmware not stored", "version", version, "error", err)
		return e.Error(http.StatusBadGateway, "the firmware could not be stored in NATS", nil)
	}
	b.writeAudit(e, "firmware", firmware.Model, map[string]any{"version": version})
	b.log.Info("firmware uploaded", "model", firmware.Model, "version", version, "actor", actor(e))
	return e.JSON(http.StatusOK, map[string]any{"version": version})
}

// updateController tells a board to install the uploaded firmware, and waits for
// its answer. The board then restarts. That the update worked shows in the version
// of its next heartbeat.
func (b *bridge) updateController(e *core.RequestEvent) error {
	if err := authz.RequireCapability(e, authz.CapTopology); err != nil {
		return err
	}
	id := e.Request.PathValue("id")
	rec, err := b.app.FindRecordById("controllers", id)
	if err != nil {
		return e.NotFoundError("controller not found", err)
	}
	if rec.GetString("model") != firmware.Model {
		return e.BadRequestError("only a "+firmware.Model+" takes its firmware from here", nil)
	}
	loc, err := b.app.FindRecordById("locations", rec.GetString("location"))
	if err != nil {
		return e.BadRequestError("the controller has no location", err)
	}

	code := rec.GetString("code")
	b.writeAudit(e, "controllers", id, map[string]any{"firmware_update": "requested"})
	// Not the request's context: the board installs it whether or not the
	// operator's page is still open, and the log should say how it went.
	reply, err := b.nc.NC.Request(b.subj.Update(loc.GetString("code"), code), []byte(firmware.Model), updateTimeout)
	if err != nil {
		b.log.Error("firmware update", "controller", code, "error", err)
		if errors.Is(err, nats.ErrNoResponders) {
			return e.Error(http.StatusBadGateway, "the board is not connected", nil)
		}
		return e.Error(http.StatusBadGateway, "the board did not answer; see whether its version changes", nil)
	}
	answer := string(reply.Data)
	b.log.Info("firmware update", "controller", code, "answer", answer, "actor", actor(e))
	if !strings.HasPrefix(answer, "installed ") {
		return e.Error(http.StatusBadGateway, "the board says: "+answer, nil)
	}
	return e.JSON(http.StatusOK, map[string]any{"ok": true})
}

func (b *bridge) registerFirmware(se *core.ServeEvent) {
	se.Router.GET("/api/firmware", b.getFirmware).Bind(authz.RequireOperatorAuth())
	se.Router.POST("/api/firmware", b.putFirmware).Bind(authz.RequireOperatorAuth(), apis.BodyLimit(4<<20))
	se.Router.POST("/api/controllers/{id}/update", b.updateController).Bind(authz.RequireOperatorAuth())
}
