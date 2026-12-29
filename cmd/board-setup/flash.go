package main

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"tinygo.org/x/espflasher/pkg/espflasher"
)

// Where things are in the board's flash: firmware/esp32/partitions.csv.
const (
	settingsOffset = 0x11000
	settingsSize   = 0x8000
	appOffset      = 0x20000

	// The start of an app holds its version and its project's name.
	appHeadSize = 112
	project     = "access_controller"
)

// appVersion is the version in the head of our app, or an error if it is not ours.
func appVersion(app []byte) (string, error) {
	if len(app) < appHeadSize || app[0] != 0xE9 || text(app[80:112]) != project {
		return "", errors.New("not our firmware")
	}
	return text(app[48:80]), nil
}

func factoryVersion(image []byte) (string, error) {
	if len(image) > appOffset {
		if v, err := appVersion(image[appOffset:]); err == nil {
			return v, nil
		}
	}
	if _, err := appVersion(image); err == nil {
		return "", errors.New("this is the update file; a board on USB needs the factory file")
	}
	return "", errors.New("not a factory file of the board's firmware")
}

func text(b []byte) string {
	b, _, _ = bytes.Cut(b, []byte{0})
	return string(b)
}

func verify(f *espflasher.Flasher, data []byte, offset uint32) error {
	got, err := f.GetFlashMD5(offset, uint32(len(data)), nil)
	if err != nil {
		return err
	}
	want := md5.Sum(data)
	if !strings.EqualFold(got, hex.EncodeToString(want[:])) {
		return fmt.Errorf("the board does not hold what was written: run this again")
	}
	return nil
}
