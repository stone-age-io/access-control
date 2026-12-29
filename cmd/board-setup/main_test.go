package main

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tinygo.org/x/espflasher/pkg/nvs"
)

// answers runs the questions, and returns what the board would find.
func answers(t *testing.T, lines ...string) map[string]string {
	t.Helper()
	s, err := askSettings(&input{lines: bufio.NewReader(strings.NewReader(strings.Join(lines, "\n") + "\n"))})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.partition()
	if err != nil {
		t.Fatal(err)
	}
	if len(b) != settingsSize {
		t.Fatalf("partition of %d bytes", len(b))
	}
	entries, err := nvs.ParseNVS(b)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range entries {
		if e.Namespace != "acc" {
			t.Errorf("namespace %q", e.Namespace)
		}
		got[e.Key] = e.Value.(string)
	}
	return got
}

func check(t *testing.T, got, want map[string]string) {
	t.Helper()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d settings, want %d: %v", len(got), len(want), got)
	}
}

func TestPlatformOverWiFi(t *testing.T) {
	// An empty code, a short WiFi password and a bare host are asked for again.
	got := answers(t, "", "F8-1", "hq", "", "net", "short", " long enough ", "nats.example.com",
		"tls://nats.example.com:4222", "https://platform.example.com", "f8@example.com", "secret", "")
	check(t, got, map[string]string{
		"code": "F8-1", "location": "hq", "ssid": "net", "wifi_pass": " long enough ",
		"nats": "tls://nats.example.com:4222", "platform": "https://platform.example.com",
		"identity": "f8@example.com", "password": "secret",
	})
}

func TestCredsFileOverCable(t *testing.T) {
	// As long as a file may be: it must fit on one page of the partition.
	creds, ca := strings.Repeat("c", 3999), strings.Repeat("a", 3999)
	dir := t.TempDir()
	credsFile, caFile := filepath.Join(dir, "f8.creds"), filepath.Join(dir, "ca.pem")
	for name, text := range map[string]string{credsFile: creds, caFile: ca} {
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := answers(t, "F8-1", "hq", "door", "", "tls://n:4222", "", filepath.Join(dir, "missing"), `"`+credsFile+`"`, caFile)
	check(t, got, map[string]string{
		"code": "F8-1", "location": "hq", "app": "door", "nats": "tls://n:4222", "creds": creds, "ca": ca,
	})
}

func TestFactoryVersion(t *testing.T) {
	app := make([]byte, 4096)
	app[0] = 0xE9
	copy(app[48:], "v1.2.3")
	copy(app[80:], project)
	if v, err := factoryVersion(append(make([]byte, appOffset), app...)); v != "v1.2.3" || err != nil {
		t.Errorf("factory file: %q, %v", v, err)
	}
	if _, err := factoryVersion(app); err == nil || !strings.Contains(err.Error(), "update file") {
		t.Errorf("update file: %v", err)
	}
	if _, err := factoryVersion([]byte("something else")); err == nil {
		t.Error("something else was accepted")
	}
}
