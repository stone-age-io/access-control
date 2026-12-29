package firmware

import (
	"strings"
	"testing"
)

func TestVersions(t *testing.T) {
	app := make([]byte, 4096)
	app[0] = 0xE9
	copy(app[48:], "v1.2.3")
	copy(app[80:], project)
	factory := append(make([]byte, AppOffset), app...)
	factory[0] = 0xE9 // the bootloader is an image too

	for _, c := range []struct {
		name string
		read func([]byte) (string, error)
		file []byte
		want string // the version, or part of the error
	}{
		{"factory", FactoryVersion, factory, "v1.2.3"},
		{"factory, given the update file", FactoryVersion, app, "this is the update file"},
		{"factory, given something else", FactoryVersion, []byte("x"), "not a factory file"},
		{"update", UpdateVersion, app, "v1.2.3"},
		{"update, given the factory file", UpdateVersion, factory, "this is the factory file"},
		{"update, given something else", UpdateVersion, []byte("x"), "not an update file"},
		{"update, given nothing", UpdateVersion, nil, "not an update file"},
		{"update, too big for its slot", UpdateVersion, append(app[:len(app):len(app)], make([]byte, MaxApp)...), "not an update file"},
	} {
		got, err := c.read(c.file)
		if err != nil {
			got = err.Error()
		}
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
