package board

import (
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stone-age-io/access-control/internal/core"
	"github.com/stone-age-io/access-control/internal/report"
)

var update = flag.Bool("update", false, "write scenario.txt's effects again")

// player is the Shell that writes down what it is asked.
type player struct {
	m       *core.Model
	b       *Board
	effects []string
	offline bool
}

func (p *player) add(format string, args ...any) {
	p.effects = append(p.effects, "= "+fmt.Sprintf(format, args...))
}

func (p *player) Arm(relay int, maglock bool) bool {
	kind := "strike"
	if maglock {
		kind = "maglock"
	}
	p.add("arm %d %s", relay, kind)
	return true
}

func (p *player) Disarm(relay int)         { p.add("disarm %d", relay) }
func (p *player) Pulse(relay, seconds int) { p.add("pulse %d %d", relay, seconds) }
func (p *player) Hold(relay int, held bool) {
	if held {
		p.add("hold %d on", relay)
	} else {
		p.add("hold %d off", relay)
	}
}
func (p *player) SendRS485(frame []byte)              { p.add("rs485 %x", frame) }
func (p *player) Publish(subject string, data []byte) { p.add("publish %s %s", subject, data) }
func (p *player) PutStatus(key string, value []byte)  { p.add("status %s %s", key, value) }
func (p *player) DeleteStatus(key string) bool        { p.add("status %s", key); return !p.offline }
func (p *player) Log(msg string)                      { p.add("log %s", msg) }

// play makes one call and returns its effects, sorted.
func (p *player) play(t *testing.T, line string) []string {
	call, rest, _ := strings.Cut(line, " ")
	a, b, _ := strings.Cut(rest, " ")
	p.effects = nil
	switch call {
	case "start":
		p.m = core.NewModelWith(uncounted{core.MapRecords{}})
		p.b = New(Config{Code: a, Location: b}, p.m, time.Time{}, p)
	case "now":
		since, err := strconv.Atoi(b)
		if err != nil {
			t.Fatal(line, err)
		}
		var unix time.Time
		if a != "-" {
			n, err := strconv.ParseInt(a, 10, 64)
			if err != nil {
				t.Fatal(line, err)
			}
			unix = time.Unix(n, 0).UTC()
		}
		p.b.Now(unix, time.Duration(since)*time.Second)
	case "inputs":
		var bits uint8
		for _, c := range strings.Trim(a, "-") {
			bits |= 1 << (c - '1')
		}
		p.b.SetInputs(bits)
	case "put":
		if ok, err := p.m.Apply(a, []byte(b)); !ok || err != nil {
			t.Fatal(line, err)
		}
		p.b.Changed()
	case "del":
		if known, err := p.m.Remove(a); !known || err != nil {
			t.Fatal(line, err)
		}
		p.b.Changed()
	case "synced":
		p.b.Synced()
	case "bus":
		data, err := hex.DecodeString(strings.Trim(a, "-"))
		if err != nil {
			t.Fatal(line, err)
		}
		p.b.Bus(data)
	case "msg":
		p.b.Message(a, []byte(b))
	case "heartbeat":
		p.b.Heartbeat("v1")
	case "health":
		p.add("health %s", p.b.Health(report.NATSStatus{Connected: true, URL: "nats://test"}, "v1",
			report.Board{FreeRAM: 1, LowestRAM: 2, FreePSRAM: 3, ResetReason: 4}))
	case "tick":
		p.b.Tick()
	case "offline", "online":
		p.offline = call == "offline"
	case "resend":
		p.b.Resend()
	default:
		t.Fatalf("unknown call %q", line)
	}
	slices.Sort(p.effects)
	return p.effects
}

func TestScenario(t *testing.T) {
	file, err := os.ReadFile("scenario.txt")
	if err != nil {
		t.Fatal(err)
	}
	p := &player{}
	var out []string
	for _, line := range strings.Split(strings.ReplaceAll(string(file), "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "= ") {
			continue
		}
		out = append(out, line)
		if call, ok := strings.CutPrefix(line, "> "); ok {
			out = append(out, p.play(t, call)...)
		}
	}
	got := strings.Join(out, "\n")
	if *update {
		if err := os.WriteFile("scenario.txt", []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want := strings.Split(strings.ReplaceAll(string(file), "\r\n", "\n"), "\n")
	for i, line := range out {
		if i >= len(want) || line != want[i] {
			t.Fatalf("scenario.txt:%d\n got %s\nwant %s", i+1, line, want[min(i, len(want)-1)])
		}
	}
	if len(out) != len(want) {
		t.Fatalf("scenario.txt has %d lines, the play gave %d", len(want), len(out))
	}
}

// uncounted is a store that cannot say how many records it holds, like the
// board's log.
type uncounted struct{ core.Records }

// A policy kept in flash opens doors after a restart, but not once it is too
// old, and a current one from NATS puts that right.
func TestKeptPolicy(t *testing.T) {
	at := time.Date(2027, 1, 5, 14, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name  string
		kept  time.Time
		want  string
		ready bool
	}{
		{"none", time.Time{}, ReasonNoPolicy, false},
		{"fresh", at.Add(-71 * time.Hour), "allow_posture_unlocked", true},
		{"too old", at.Add(-73 * time.Hour), ReasonNoPolicy, false},
	} {
		p := &player{m: core.NewModel()}
		if _, err := p.m.Apply("portal.front", []byte(
			`{"code":"front","type":"door","location":"hq","posture":"unlocked","controller_code":"BOX1","lock_relay":1}`)); err != nil {
			t.Fatal(err)
		}
		p.b = New(Config{Code: "BOX1", Location: "hq"}, p.m, c.kept, p)
		p.b.Now(at, 0)
		p.b.Tick()
		tap := func() string {
			p.effects = nil
			p.b.Tap("front", "CARD1", "nats")
			return strings.Join(p.effects, "\n")
		}
		held := slices.Contains(p.effects, "= hold 1 on")
		if got := tap(); !strings.Contains(got, `"reason":"`+c.want+`"`) || held != c.ready || p.b.Ready() != c.ready {
			t.Errorf("%s: held %v, tap gave %s, want %s", c.name, held, got, c.want)
		}
		p.b.Synced()
		p.b.Tick()
		if got := tap(); !strings.Contains(got, "allow_posture_unlocked") {
			t.Errorf("%s, then synced: tap gave %s", c.name, got)
		}
	}
}
