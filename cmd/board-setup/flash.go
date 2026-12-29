package main

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"strings"

	"tinygo.org/x/espflasher/pkg/espflasher"
)

// Where things are in the board's flash: firmware/esp32/partitions.csv.
const (
	settingsOffset = 0x11000
	settingsSize   = 0x8000
)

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
