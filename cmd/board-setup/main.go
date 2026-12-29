// Command board-setup sets up a controller on an ESP32 board (KinCony F8) over
// USB: who it is, and which network and NATS server to use.
//
//	board-setup kincony-f8-v1.2.3-factory.bin    flash a board and set it up
//	board-setup                                  only change its settings
//
// It asks for everything each time and replaces all the board's settings. The
// policy in the board's store is not touched.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/stone-age-io/access-control/internal/firmware"
	"github.com/stone-age-io/kit/version"
	"go.bug.st/serial"
	"tinygo.org/x/espflasher/pkg/espflasher"
)

func main() {
	port := flag.String("port", "", "the board's serial port, if there are several")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: board-setup [-port COM4] [kincony-f8-vX.Y.Z-factory.bin]")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *showVersion {
		fmt.Println("board-setup version " + version.Build())
		return
	}
	if flag.NArg() > 1 {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*port, flag.Arg(0)); err != nil {
		fmt.Fprintln(os.Stderr, "\nboard-setup:", err)
		os.Exit(1)
	}
}

func run(port, file string) error {
	// Everything that can be wrong before the board is touched.
	var image []byte
	if file != "" {
		var err error
		if image, err = os.ReadFile(file); err != nil {
			return err
		}
		v, err := firmware.FactoryVersion(image)
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		fmt.Println("Firmware", v)
	}
	in := &input{lines: bufio.NewReader(os.Stdin)}
	if port == "" {
		var err error
		if port, err = findPort(in); err != nil {
			return err
		}
	}
	s, err := askSettings(in)
	if err != nil {
		return err
	}
	settings, err := s.partition()
	if err != nil {
		return err
	}

	if err := write(port, image, settings); err != nil {
		return err
	}
	fmt.Println("\nWritten. The board restarts, and this waits until it is connected:")
	return watch(port, 2*time.Minute)
}

func findPort(in *input) (string, error) {
	ports, err := serial.GetPortsList()
	if err != nil {
		return "", err
	}
	switch len(ports) {
	case 0:
		return "", fmt.Errorf("no board found: is it on USB, with a cable that carries data?")
	case 1:
		fmt.Println("Board on", ports[0])
		return ports[0], nil
	}
	return in.ask("Which port is the board on? "+strings.Join(ports, ", "), 1, 128)
}

// write flashes the image, if there is one, and the settings.
func write(port string, image, settings []byte) error {
	opts := espflasher.DefaultOptions()
	opts.ResetMode = espflasher.ResetUSBJTAG // the F8's USB goes to the chip itself
	f, err := espflasher.New(port, opts)
	if err != nil {
		return fmt.Errorf("no answer from a board on %s: %w", port, err)
	}
	defer f.Close()
	if f.ChipType() != espflasher.ChipESP32S3 {
		return fmt.Errorf("the board on %s is an %s, not an ESP32-S3", port, f.ChipName())
	}

	data, offset := settings, uint32(settingsOffset)
	if image != nil {
		// The settings' place in the image is empty.
		data, offset = append([]byte(nil), image...), 0
		copy(data[settingsOffset:], settings)
	} else {
		head, err := f.ReadFlash(firmware.AppOffset, firmware.AppHead, nil)
		if err != nil {
			return err
		}
		if _, err := firmware.AppVersion(head); err != nil {
			return fmt.Errorf("this board does not have our firmware yet: give the factory file too")
		}
	}
	err = f.FlashImage(data, offset, func(done, total int) {
		fmt.Printf("\rWriting: %d%%", 100*done/total)
	})
	if err != nil {
		return fmt.Errorf("writing failed, run this again: %w", err)
	}
	if err := verify(f, data, offset); err != nil {
		return err
	}
	f.Reset()
	return nil
}

// What the board logs about its network and its server, and which address it tries.
var logLine = regexp.MustCompile(`[IWE] \(\d+\) (?:(?:net|nats): (.*)|espidf-nats: (Attempting to connect.*))`)

// watch shows that log until the board is connected.
func watch(port string, limit time.Duration) error {
	// Without DTR and RTS, which would restart the board.
	p, err := serial.Open(port, &serial.Mode{BaudRate: 115200, InitialStatusBits: &serial.ModemOutputBits{}})
	if err != nil {
		return err
	}
	stop := time.AfterFunc(limit, func() { p.Close() })
	defer p.Close()
	defer stop.Stop()

	last := ""
	lines := bufio.NewScanner(p)
	for lines.Scan() {
		m := logLine.FindStringSubmatch(lines.Text())
		if m == nil {
			continue
		}
		line := strings.TrimSpace(m[1] + m[2])
		if line != last {
			fmt.Println(" ", line)
		}
		last = line
		if strings.HasPrefix(line, "connected to ") {
			fmt.Println("\nDone.")
			return nil
		}
	}
	return fmt.Errorf("the board is not connected yet. It keeps trying, and its screen says why.\nTo change the settings, run this again without the firmware file")
}
