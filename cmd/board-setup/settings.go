package main

import (
	"bufio"
	"fmt"
	"os"
	"strings"

	"golang.org/x/term"
	"tinygo.org/x/espflasher/pkg/nvs"
)

type setting struct{ key, value string }

// settings are what the firmware reads from its nvs partition, under "acc".
type settings []setting

// partition is the whole nvs partition, so what was there before is gone.
func (s settings) partition() ([]byte, error) {
	var entries []nvs.Entry
	for _, v := range s {
		if v.value != "" {
			entries = append(entries, nvs.Entry{Namespace: "acc", Key: v.key, Type: "string", Value: v.value})
		}
	}
	return nvs.GenerateNVS(entries, settingsSize)
}

// askSettings asks for them. The lengths are what the firmware has room for.
func askSettings(in *input) (settings, error) {
	var s settings
	var failed error
	add := func(key string, ask func(string, int, int) (string, error), what string, shortest, longest int) string {
		if failed != nil {
			return ""
		}
		var v string
		if v, failed = ask(what, shortest, longest); failed == nil {
			s = append(s, setting{key, v})
		}
		return v
	}

	add("code", in.ask, "Controller code, as in the console", 1, 32)
	add("location", in.ask, "Location code", 1, 32)
	add("app", in.ask, "Subject app token (empty: acc)", 0, 16)
	if add("ssid", in.ask, "WiFi network, 2.4 GHz (empty: use the cable)", 0, 32) != "" {
		add("wifi_pass", in.secret, "WiFi password (not shown)", 8, 63)
	}
	server := add("nats", in.server, "NATS server, as tls://host:port (nats:// is NOT encrypted)", 1, 128)
	platform := add("platform", in.ask, "Stone-Age platform to get the NATS login from, https://... (empty: a .creds file)", 0, 128)
	if platform != "" {
		add("identity", in.ask, "The Thing's email", 1, 128)
		add("password", in.secret, "The Thing's password (not shown)", 1, 128)
	} else {
		add("creds", in.file, "NATS .creds file (empty: none)", 0, 3999)
	}
	if platform != "" || strings.HasPrefix(server, "tls://") {
		add("ca", in.file, "CA certificate, a .pem file (empty: the servers have public ones)", 0, 3999)
	}
	return s, failed
}

// input asks questions on the terminal, again until the answer fits.
type input struct{ lines *bufio.Reader }

func (in *input) ask(what string, shortest, longest int) (string, error) {
	return in.until(what, shortest, longest, in.line)
}

// secret does not show what is typed.
func (in *input) secret(what string, shortest, longest int) (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return in.ask(what, shortest, longest)
	}
	return in.until(what, shortest, longest, func() (string, error) {
		b, err := term.ReadPassword(fd)
		fmt.Println()
		return string(b), err
	})
}

func (in *input) server(what string, shortest, longest int) (string, error) {
	for {
		v, err := in.ask(what, shortest, longest)
		if err != nil || strings.HasPrefix(v, "tls://") || strings.HasPrefix(v, "nats://") {
			return v, err
		}
		fmt.Println("  start it with tls:// or nats://")
	}
}

// file asks for a file's name, and returns what is in it.
func (in *input) file(what string, _, longest int) (string, error) {
	for {
		name, err := in.ask(what, 0, 1024)
		if err != nil || name == "" {
			return "", err
		}
		b, err := os.ReadFile(strings.Trim(name, `"`))
		switch {
		case err != nil:
			fmt.Println(" ", err)
		case len(b) == 0 || len(b) > longest:
			fmt.Printf("  the file must have 1 to %d bytes\n", longest)
		default:
			return string(b), nil
		}
	}
}

func (in *input) line() (string, error) {
	v, err := in.lines.ReadString('\n')
	return strings.TrimRight(v, "\r\n"), err
}

func (in *input) until(what string, shortest, longest int, read func() (string, error)) (string, error) {
	for {
		fmt.Print(what + ": ")
		v, err := read()
		if err != nil {
			return "", err
		}
		if shortest <= len(v) && len(v) <= longest {
			return v, nil
		}
		fmt.Printf("  %d to %d characters, please\n", shortest, longest)
	}
}
