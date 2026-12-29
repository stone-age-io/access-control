// Package firmware reads the files that carry the ESP32 board's firmware
// (firmware/esp32): what cmd/board-setup flashes, and what accessd offers a board
// as an update.
package firmware

import (
	"bytes"
	"errors"
)

const (
	// Model is the controller model that runs this firmware.
	Model = "kincony-f8"

	// Bucket is the object store bucket that a board gets an update from.
	Bucket = "ACC_FIRMWARE"

	// AppOffset is where the app is in the board's flash, and so in a factory file.
	AppOffset = 0x20000

	// MaxApp is the size of an app's slot (firmware/esp32/partitions.csv).
	MaxApp = 3 << 20

	// AppHead is how much of an app AppVersion needs.
	AppHead = 112

	project = "access_controller"
)

// AppVersion is the version in the head of our app, or an error if it is not ours.
func AppVersion(app []byte) (string, error) {
	if len(app) < AppHead || app[0] != 0xE9 || text(app[80:112]) != project || text(app[48:80]) == "" {
		return "", errors.New("not our firmware")
	}
	return text(app[48:80]), nil
}

// FactoryVersion is the version in a factory file, which goes on a board over USB.
func FactoryVersion(file []byte) (string, error) {
	if len(file) > AppOffset {
		if v, err := AppVersion(file[AppOffset:]); err == nil {
			return v, nil
		}
	}
	if _, err := AppVersion(file); err == nil {
		return "", errors.New("this is the update file; a board on USB needs the factory file")
	}
	return "", errors.New("not a factory file of the board's firmware")
}

// UpdateVersion is the version in an update file, which goes to a board over NATS.
// Whether it is signed is for the board to check.
func UpdateVersion(file []byte) (string, error) {
	v, err := AppVersion(file)
	if err == nil && len(file) <= MaxApp {
		return v, nil
	}
	if _, err := FactoryVersion(file); err == nil {
		return "", errors.New("this is the factory file; an update needs the update file")
	}
	return "", errors.New("not an update file of the board's firmware")
}

func text(b []byte) string {
	b, _, _ = bytes.Cut(b, []byte{0})
	return string(b)
}
