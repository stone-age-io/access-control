// Package people holds the rules that every write to a cardholder keeps (ADR
// 0013 in platform-docs): they have a code that never changes, and that code is
// never the value of their card.
package people

import (
	"fmt"
	"strings"

	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/stone-age-io/kit/codes"
)

const (
	codeInvalid = "A code can hold letters, digits, - and _, must start with a letter or digit, and can be up to 63 characters."
	codeFrozen  = "A person's code can't change, because past events use it. Put an employee number in External ID."
	cardIsCode  = "The card value can't be the person's own code. The code is in every event, so anybody who can read events could copy the card."
)

// Register binds the rules to every write: the console, the staff import, the
// visitor desk, the demo seed and the PocketBase superuser UI all save these
// records.
func Register(app core.App) {
	app.OnRecordCreate("cardholders").BindFunc(func(e *core.RecordEvent) error {
		// The first migrations create a cardholder before the column exists.
		if e.Record.Collection().Fields.GetByName("code") == nil {
			return e.Next()
		}
		if err := setCode(e.App, e.Record); err != nil {
			return err
		}
		return e.Next()
	})
	app.OnRecordUpdate("cardholders").BindFunc(func(e *core.RecordEvent) error {
		// The original is blank only on a record that was created in memory and
		// not read back.
		old := e.Record.Original().GetString("code")
		if old != "" && old != e.Record.GetString("code") {
			return fieldError("code", codeFrozen)
		}
		return e.Next()
	})
	checkCard := func(e *core.RecordEvent) error {
		// A credential with no holder is PocketBase's own error to give. The first
		// migrations again have no code, which matches no card.
		holder, err := e.App.FindRecordById("cardholders", e.Record.GetString("user"))
		if err == nil && IsCode(e.Record.GetString("value"), holder.GetString("code")) {
			return fieldError("value", cardIsCode)
		}
		return e.Next()
	}
	app.OnRecordCreate("credentials").BindFunc(checkCard)
	app.OnRecordUpdate("credentials").BindFunc(checkCard)
}

// IsCode reports whether a card value repeats a person's code, in any case.
func IsCode(card, code string) bool {
	return code != "" && strings.EqualFold(card, code)
}

// setCode gives a new person their code: the one that was typed, or a generated
// XXX-XXX when it is blank. A typed code follows the same character rules as a
// Thing's, because it is also a KV key.
//
// The unique index on code is case-sensitive, so the check that ignores case is
// here. The index still catches two identical codes saved at the same moment.
func setCode(app core.App, rec *core.Record) error {
	code := strings.TrimSpace(rec.GetString("code"))
	if code == "" {
		generated, err := NewCode(app)
		if err != nil {
			return err
		}
		rec.Set("code", generated)
		return nil
	}
	if !codes.Valid(code) {
		return fieldError("code", codeInvalid)
	}
	used, err := taken(app, code)
	if err != nil {
		return fmt.Errorf("look for a cardholder with code %q: %w", code, err)
	}
	if used {
		return fieldError("code", fmt.Sprintf("Another person already has the code %s. Upper and lower case count as the same.", code))
	}
	rec.Set("code", code)
	return nil
}

// NewCode generates a code that no cardholder has.
func NewCode(app core.App) (string, error) {
	code, err := codes.New("", func(code string) (bool, error) { return taken(app, code) })
	if err != nil {
		return "", fmt.Errorf("generate a cardholder code: %w", err)
	}
	return code, nil
}

func taken(app core.App, code string) (bool, error) {
	n, err := app.CountRecords("cardholders", dbx.NewExp("lower(code) = lower({:c})", dbx.Params{"c": code}))
	return n > 0, err
}

// fieldError is the shape PocketBase's own validators return, so the console
// shows the message on that field.
func fieldError(field, message string) error {
	return validation.Errors{field: validation.NewError("validation_"+field, message)}
}
