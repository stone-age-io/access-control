// Command soak watches an ESP32 board for days, and makes its life hard.
//
// The board reaches NATS only through this program, a plain TCP relay, so cutting
// it off disturbs nobody else. rule-router sends the taps (rules.yaml), one at a
// known second of each minute, so the decision that must follow in ACC_EVENTS is
// known too. Meanwhile this program
//
//   - cuts the board off every hour or two, for 10 seconds to 2 hours: refused, or
//     silent, as when a router loses its mind;
//   - revokes a card and gives it back, every hour and during the longer outages;
//   - asks for its health every minute;
//   - on SIGHUP, cuts it off twice and installs its own firmware again. Not by
//     itself: that restarts the board, which would hide a slow leak.
//
// With SOAK_TLS_LISTEN it also offers the board TLS, as a NATS server does, on a
// port of its own. Only the board's side is encrypted then.
//
// It logs to stdout, and keeps the score in summary.txt. "soak seed" fills an
// empty accessd first.
//
// It uses accessd's own NATS login, and an operator's on accessd. See README.md.
package main

import (
	"bufio"
	"bytes"
	"context"
	crand "crypto/rand"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stone-age-io/access-control/internal/report"
)

const (
	board      = "F8-TEST"
	toggleCard = "SOAKTOGGLE"
	settle     = 15 * time.Second // from a change, or the first heartbeat, until answers must be right
)

var (
	upstream = os.Getenv("SOAK_UPSTREAM") // the NATS server, host:port
	accessd  = os.Getenv("SOAK_ACCESSD")  // http://host:port
)

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	if len(os.Args) > 1 && os.Args[1] == "seed" {
		seed()
		return
	}
	s := &soak{started: time.Now(), last: time.Now(), offline: time.Now(), seen: map[string][]string{}}
	s.nc = must(nats.Connect("nats://"+upstream, nats.UserCredentials(os.Getenv("SOAK_CREDS")), nats.Name("soak"),
		nats.MaxReconnects(-1), nats.RetryOnFailedConnect(true)))
	active := cardStatus() == "active"
	s.card = []change{{at: time.Now(), active: active}}
	go s.relay(os.Getenv("SOAK_LISTEN"), nil)
	if at := os.Getenv("SOAK_TLS_LISTEN"); at != "" {
		cert := must(tls.LoadX509KeyPair(os.Getenv("SOAK_TLS_CERT"), os.Getenv("SOAK_TLS_KEY")))
		go s.relay(at, &tls.Config{Certificates: []tls.Certificate{cert}})
	}
	must(s.nc.Subscribe("acc.hq.heartbeat.ctrl."+board, func(*nats.Msg) { s.heartbeat() }))
	s.watch()
	go s.trouble()
	log.Print("started")
	for range time.Tick(time.Minute) {
		s.health()
		s.judge(time.Now().Add(-3 * time.Minute).Truncate(time.Minute))
		s.write()
	}
}

// span is a time in which the board was not, or not certainly, connected.
type span struct{ from, to time.Time }

type change struct {
	at     time.Time
	active bool
}

type soak struct {
	nc      *nats.Conn
	started time.Time

	mu      sync.Mutex
	mode    string // of the relay: "" is up, "refused" or "silent"
	conns   []net.Conn
	last    time.Time // the last heartbeat
	offline time.Time // since when it has been off, zero when it is connected
	spans   []span    // when it was off before
	card    []change
	seen    map[string][]string // minute and portal to the reasons given
	boot    time.Time

	right, wrong, missing, twice, skipped int
	grants, lockdowns, outages, restarts  int
	drops, healthFailed, faults           int
	slowest, back                         time.Duration
	lowest                                uint32
	report                                string
	problems                              []string
}

// problem notes something that must not happen. The caller holds mu.
func (s *soak) problem(format string, a ...any) {
	p := time.Now().UTC().Format("01-02 15:04:05 ") + fmt.Sprintf(format, a...)
	log.Print("PROBLEM ", p)
	s.faults++
	if s.problems = append(s.problems, p); len(s.problems) > 200 {
		s.problems = s.problems[1:]
	}
}

// ---- The relay ----------------------------------------------------------------

func (s *soak) relay(at string, secure *tls.Config) {
	l := must(net.Listen("tcp", at))
	for {
		c := must(l.Accept())
		s.mu.Lock()
		mode := s.mode
		if mode != "refused" {
			s.conns = append(s.conns, c)
		}
		s.mu.Unlock()
		switch mode {
		case "refused":
			c.Close()
		case "":
			go s.join(c, secure)
		}
	}
}

func (s *soak) join(c net.Conn, secure *tls.Config) {
	up, err := net.DialTimeout("tcp", upstream, 10*time.Second)
	if err != nil {
		log.Print("relay: ", err)
		c.Close()
		return
	}
	s.mu.Lock()
	s.conns = append(s.conns, up)
	s.mu.Unlock()
	if secure != nil {
		if c, err = encrypt(c, up, secure); err != nil {
			log.Print("TLS: ", err)
			c.Close()
			up.Close()
			return
		}
	}
	pipe := func(to, from net.Conn, side string) {
		buf := make([]byte, 32<<10)
		for {
			n, err := from.Read(buf)
			s.mu.Lock()
			silent := s.mode == "silent"
			s.mu.Unlock()
			if silent {
				return // nothing more gets through, and nobody is told; set closes both
			}
			if err == nil {
				_, err = to.Write(buf[:n])
			}
			if err != nil {
				s.lost(side)
				to.Close()
				from.Close()
				return
			}
		}
	}
	go pipe(up, c, "the board")
	go pipe(c, up, "the server")
}

// encrypt starts TLS with the board the way a NATS server does: the server speaks
// first, in plain text, and asks for TLS there.
func encrypt(c, up net.Conn, secure *tls.Config) (net.Conn, error) {
	c.SetDeadline(time.Now().Add(10 * time.Second))
	up.SetReadDeadline(time.Now().Add(10 * time.Second))
	info, err := bufio.NewReader(up).ReadString('\n') // nothing follows it until we answer
	if err != nil {
		return c, err
	}
	if _, err := io.WriteString(c, strings.Replace(info, "{", `{"tls_required":true,`, 1)); err != nil {
		return c, err
	}
	t := tls.Server(c, secure)
	err = t.Handshake()
	c.SetDeadline(time.Time{})
	up.SetReadDeadline(time.Time{})
	return t, err
}

// lost notes that the connection went without our doing.
func (s *soak) lost(side string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.offline.IsZero() {
		s.offline = time.Now()
		s.drops++
		log.Printf("connection lost, by %s", side)
	}
}

func (s *soak) set(mode string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.offline.IsZero() {
		s.offline = time.Now()
	}
	was := s.mode
	s.mode = mode
	if mode == "refused" || was == "silent" {
		for _, c := range s.conns {
			c.Close()
		}
		s.conns = nil
	}
}

// ---- What the board says --------------------------------------------------------

func (s *soak) heartbeat() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mode != "" {
		return // one that was on its way
	}
	s.last = time.Now()
	if !s.offline.IsZero() {
		log.Printf("the board is back, off for %s", time.Since(s.offline).Round(time.Second))
		s.spans = append(s.spans, span{s.offline, time.Now()})
		s.offline = time.Time{}
	}
}

func (s *soak) watch() {
	js := must(jetstream.New(s.nc))
	c := must(js.OrderedConsumer(context.Background(), "ACC_EVENTS", jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{"acc.hq.evt.door.*.tap"},
		// Not DeliverNew: when it starts over before its first event, that skips some.
		DeliverPolicy: jetstream.DeliverByStartTimePolicy, OptStartTime: &s.started,
	}))
	must(c.Consume(func(m jetstream.Msg) {
		var e struct {
			Reason string
			TS     time.Time
		}
		portal := strings.Split(m.Subject(), ".")[4]
		meta, err := m.Metadata()
		s.mu.Lock()
		defer s.mu.Unlock()
		if json.Unmarshal(m.Data(), &e) != nil || err != nil {
			s.problem("an event that does not parse: %s", m.Data())
			return
		}
		if e.Reason == "allow_command_grant" {
			s.grants++
			return
		}
		key := e.TS.UTC().Format("0102 1504 ") + portal
		s.seen[key] = append(s.seen[key], e.Reason)
		if t, ok := taps[portal]; ok && s.steady(e.TS.Add(-settle), e.TS.Add(settle)) {
			late := meta.Timestamp.Sub(e.TS.Truncate(time.Minute).Add(time.Duration(t.second) * time.Second))
			s.slowest = max(s.slowest, late)
		}
	}, jetstream.ConsumeErrHandler(func(_ jetstream.ConsumeContext, err error) { log.Print("reading events: ", err) })))
}

func (s *soak) health() {
	r, err := s.nc.Request("acc.hq.cmd.ctrl."+board+".health", nil, 10*time.Second)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.offline.IsZero() && time.Since(s.last) > 90*time.Second {
		s.offline = s.last
		s.drops++
		log.Print("no heartbeat for 90 s")
	}
	if !s.offline.IsZero() && s.mode == "" && time.Since(s.last) > 15*time.Minute && time.Since(s.last) < 16*time.Minute {
		s.problem("the board has not come back in 15 minutes")
	}
	if err != nil {
		if s.steady(time.Now().Add(-time.Minute), time.Now()) {
			s.healthFailed++
			log.Print("no answer to health: ", err)
		}
		return
	}
	var h struct {
		Identity struct {
			StartedAt time.Time `json:"started_at"`
		}
		Build struct{ Revision string }
		Board report.Board
		NATS  struct {
			URL        string
			Reconnects int
		}
	}
	if err := json.Unmarshal(r.Data, &h); err != nil {
		s.problem("health does not parse: %v", err)
		return
	}
	b := h.Board
	if d := h.Identity.StartedAt.Sub(s.boot).Abs(); d > 30*time.Second {
		if !s.boot.IsZero() {
			s.restarts++
			if b.ResetReason != 3 {
				s.problem("the board restarted by itself, reason %d", b.ResetReason)
			}
		}
		log.Printf("the board started at %s, reason %d", h.Identity.StartedAt.Format(time.RFC3339), b.ResetReason)
		s.boot = h.Identity.StartedAt
		s.lowest = b.LowestRAM
	}
	s.lowest = min(s.lowest, b.LowestRAM)
	s.report = fmt.Sprintf("%s, up %s, free RAM %d KB (lowest %d), free PSRAM %d KB, %d reconnects to %s", h.Build.Revision,
		time.Since(s.boot).Round(time.Minute), b.FreeRAM>>10, b.LowestRAM>>10, b.FreePSRAM>>10, h.NATS.Reconnects, h.NATS.URL)
	log.Printf("health %d %d %d %d %d", int(time.Since(s.boot).Seconds()), b.FreeRAM, b.LowestRAM, b.FreePSRAM, h.NATS.Reconnects)
}

// ---- What must have happened -------------------------------------------------------

type tap struct {
	second     int
	odd, even  bool // in which minutes
	reason, or string
}

// taps are the ones that rules.yaml sends.
var taps = map[string]tap{
	"dock-1": {second: 5, even: true, reason: "allow_grant"},
	"dock-5": {second: 5, odd: true, reason: "allow_grant"},
	"dock-2": {second: 20, odd: true, even: true, reason: "deny_revoked"},
	"dock-3": {second: 35, odd: true, even: true, reason: "deny_unknown_credential"},
	"dock-4": {second: 45, odd: true, even: true}, // the card that changes
	"dock-6": {second: 52, even: true, reason: "allow_grant", or: "deny_lockdown"},
}

// steady is whether the board was connected, and had been for a while.
func (s *soak) steady(from, to time.Time) bool {
	if !s.offline.IsZero() && s.offline.Before(to) {
		return false
	}
	return !slices.ContainsFunc(s.spans, func(o span) bool { return o.from.Before(to) && o.to.Add(settle).After(from) })
}

// judge looks at one minute.
func (s *soak) judge(minute time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if minute.Before(s.started) {
		return
	}
	for portal, t := range taps {
		if odd := minute.Minute()%2 == 1; odd && !t.odd || !odd && !t.even {
			continue
		}
		key := minute.UTC().Format("0102 1504 ") + portal
		got := s.seen[key]
		delete(s.seen, key)
		at := minute.Add(time.Duration(t.second) * time.Second)
		if portal == "dock-4" {
			for _, c := range s.card {
				if at.Before(c.at) {
					break
				}
				if t.reason = "deny_revoked"; c.active {
					t.reason = "allow_grant"
				}
				if t.or = ""; at.Before(c.at.Add(settle)) {
					t.or = map[bool]string{true: "deny_revoked", false: "allow_grant"}[c.active] // just changed
				}
			}
		}
		switch {
		case !s.steady(at.Add(-5*time.Second), at.Add(10*time.Second)):
			s.skipped++
		case len(got) == 0:
			s.missing++
			s.problem("no decision at %s for the tap of %s", portal, at.UTC().Format("15:04:05"))
		case len(got) > 1:
			s.twice++
			s.problem("%d decisions at %s for the tap of %s", len(got), portal, at.UTC().Format("15:04:05"))
		case got[0] != t.reason && got[0] != t.or:
			s.wrong++
			s.problem("%s at %s for the tap of %s, want %s", got[0], portal, at.UTC().Format("15:04:05"), t.reason)
		default:
			s.right++
			if got[0] == "deny_lockdown" {
				s.lockdowns++
			}
		}
	}
	old := time.Now().Add(-6 * time.Hour)
	s.spans = slices.DeleteFunc(s.spans, func(o span) bool { return o.to.Before(old) })
	for len(s.card) > 1 && s.card[1].at.Before(old) {
		s.card = s.card[1:]
	}
}

func (s *soak) write() {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := "connected"
	if !s.offline.IsZero() {
		state = "OFF since " + s.offline.UTC().Format("01-02 15:04") + " " + s.mode
	}
	text := fmt.Sprintf(`%s, running since %s
board:      %s; %s
taps:       %d right, %d WRONG, %d MISSING, %d TWICE; %d while it was off, not counted; slowest %s
lockdown:   %d taps refused; commanded grants: %d
outages:    %d made, longest return %s; %d connections lost by themselves
restarts:   %d; health not answered: %d
problems:   %d
%s
`, time.Now().UTC().Format(time.RFC3339), s.started.UTC().Format(time.RFC3339), state, s.report,
		s.right, s.wrong, s.missing, s.twice, s.skipped, s.slowest.Round(time.Millisecond),
		s.lockdowns, s.grants, s.outages, s.back.Round(time.Second), s.drops, s.restarts, s.healthFailed,
		s.faults, strings.Join(s.problems, "\n"))
	if err := os.WriteFile("summary.txt", []byte(text), 0o644); err != nil {
		log.Print(err)
	}
}

// ---- Trouble ---------------------------------------------------------------------

func (s *soak) connected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.offline.IsZero()
}

func (s *soak) trouble() {
	toggle := time.Now().Add(20 * time.Minute)
	cut := time.Now().Add(30 * time.Minute)
	lengths := []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute, 30 * time.Minute, 10 * time.Second, time.Minute, 5 * time.Minute, 2 * time.Hour}
	modes := []string{"refused", "silent"}
	asked := make(chan os.Signal, 1)
	signal.Notify(asked, syscall.SIGHUP)
	for n := 0; ; time.Sleep(5 * time.Second) {
		switch now := time.Now(); {
		case len(asked) > 0: // some of everything, now
			<-asked
			for _, mode := range modes {
				s.cut(mode, time.Minute)
				time.Sleep(time.Minute)
			}
			s.toggle()
			s.update()
		case now.After(toggle):
			s.toggle()
			toggle = now.Add(time.Hour)
		case !s.connected():
		case now.After(cut):
			s.cut(modes[(n+n/len(lengths))%2], lengths[n%len(lengths)])
			n++
			cut = time.Now().Add(time.Hour + rand.N(time.Hour))
		}
	}
}

func (s *soak) cut(mode string, d time.Duration) {
	log.Printf("outage: %s for %s", mode, d)
	s.set(mode)
	time.Sleep(d / 2)
	if d >= 5*time.Minute {
		s.toggle() // a change it must hear of when it is back
	}
	time.Sleep(d / 2)
	s.set("")
	log.Print("outage over")
	start := time.Now()
	for !s.connected() && time.Since(start) < 15*time.Minute {
		time.Sleep(time.Second)
	}
	s.mu.Lock()
	s.outages++
	s.back = max(s.back, time.Since(start))
	s.mu.Unlock()
}

func (s *soak) update() {
	log.Print("installing the same firmware again")
	r, err := s.nc.Request("acc.hq.cmd.ctrl."+board+".update", []byte("f8"), 3*time.Minute)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil || !strings.HasPrefix(string(r.Data), "installed") {
		s.problem("the update: %v %s", err, dataOf(r))
		return
	}
	log.Printf("%s", r.Data)
	s.offline = time.Now()
}

func dataOf(m *nats.Msg) string {
	if m == nil {
		return ""
	}
	return string(m.Data)
}

func (s *soak) toggle() {
	s.mu.Lock()
	active := !s.card[len(s.card)-1].active
	s.mu.Unlock()
	status := map[bool]string{true: "active", false: "revoked"}[active]
	err := try(func() { setCard(status) })
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.problem("changing the card: %v", err)
		return
	}
	log.Print("the card is ", status)
	s.card = append(s.card, change{time.Now(), active})
}

// ---- accessd ----------------------------------------------------------------------

func call(method, path, token string, in, out any) {
	req := must(http.NewRequest(method, accessd+path, bytes.NewReader(must(json.Marshal(in)))))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", token)
	resp := must((&http.Client{Timeout: 20 * time.Second}).Do(req))
	defer resp.Body.Close()
	body := must(io.ReadAll(resp.Body))
	if resp.StatusCode >= 300 {
		panic(fmt.Errorf("%s %s: %s", method, path, body))
	}
	must(0, json.Unmarshal(body, out))
}

func login() string {
	var a struct{ Token string }
	call("POST", "/api/collections/users/auth-with-password", "",
		map[string]string{"identity": os.Getenv("SOAK_OPERATOR"), "password": os.Getenv("SOAK_PASSWORD")}, &a)
	return a.Token
}

type cred struct{ ID, Status string }

func card(token string) cred {
	var l struct{ Items []cred }
	call("GET", "/api/collections/credentials/records?filter=value%3D%22"+toggleCard+"%22", token, nil, &l)
	if len(l.Items) != 1 {
		panic(fmt.Errorf("no card %s: run soak seed first", toggleCard))
	}
	return l.Items[0]
}

func cardStatus() string { return card(login()).Status }

func setCard(status string) {
	t := login()
	call("PATCH", "/api/collections/credentials/records/"+card(t).ID, t, map[string]string{"status": status}, &cred{})
}

// seed makes the site that rules.yaml taps at, and 1,000 people.
func seed() {
	t := login()
	add := func(collection string, record map[string]any) string {
		var r cred
		call("POST", "/api/collections/"+collection+"/records", t, record, &r)
		return r.ID
	}
	type m = map[string]any
	var hq struct{ Items []cred }
	call("GET", "/api/collections/locations/records?filter=code%3D%22hq%22", t, nil, &hq)
	at := hq.Items[0].ID
	ctl := add("controllers", m{"code": board, "name": "KinCony F8 (soak)", "location": at, "model": "kincony-f8"})
	always := add("schedules", m{"code": "soak-always", "name": "Always",
		"windows": []m{{"days": []int{1, 2, 3, 4, 5, 6, 7}, "start": "00:00", "end": "24:00"}}})
	var docks []string
	for i := 1; i <= 6; i++ {
		docks = append(docks, add("portals", m{"code": fmt.Sprintf("dock-%d", i), "name": fmt.Sprintf("Dock %d", i), "type": "door",
			"location": at, "controller": ctl, "posture": "secure", "pulse_seconds": 2, "lock_relay": i, "lock_type": "strike", "reader_address": -1}))
	}
	add("aux_output", m{"code": "horn", "name": "Horn", "location": at, "controller": ctl, "relay_index": 8, "pulse_seconds": 1})
	group := add("access_groups", m{"code": "soak-all", "name": "Soak", "portals": docks, "schedule": always})
	role := add("roles", m{"code": "soak-all", "name": "Soak", "access_groups": []string{group}})
	person := func(name, value, status string) {
		pass := crand.Text() // the API wants one; nobody signs in with it
		u := add("cardholders", m{"name": name, "status": "active", "roles": []string{role}, "password": pass, "passwordConfirm": pass})
		add("credentials", m{"value": value, "type": "generic", "user": u, "status": status})
	}
	for i := range 1000 {
		person(fmt.Sprintf("Soak Person %d", i), fmt.Sprintf("SOAK%04d", i), "active")
	}
	person("Soak Revoked", "SOAKREVOKED", "revoked")
	person("Soak Toggle", toggleCard, "active")
	fmt.Println("seeded")
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// try runs f and returns what it panicked with.
func try(f func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	f()
	return nil
}
