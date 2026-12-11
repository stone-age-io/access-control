// Command fixture writes the spike's test data: a site's policy as KV records,
// then taps to check, each with the reason native Go gives.
//
// A WASM build passes when it gives the same reason for every check. The
// expected reasons come from running the same core natively, so the file is a
// small conformance test: native and WASM must agree.
//
// The file is plain text, one record per line, fields split by tabs:
//
//	put    <key>  <json value>
//	check  <credential>  <portal>  <unix seconds>  <expected reason>
//
// encoding/json never writes a raw tab, so a tab can always split a line.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/stone-age-io/access-control/internal/core"
	"github.com/stone-age-io/access-control/internal/policykv"
)

func main() {
	n := flag.Int("n", 20000, "cardholders, one credential each")
	out := flag.String("out", "fixture.txt", "file to write")
	flag.Parse()

	f, err := os.Create(*out)
	if err != nil {
		log.Fatal(err)
	}
	w := bufio.NewWriter(f)
	model := core.NewModel()

	put := func(key string, v any) {
		b, err := json.Marshal(v)
		if err != nil {
			log.Fatal(err)
		}
		if ok, err := model.Apply(key, b); !ok {
			log.Fatalf("native core refused %s: %v", key, err)
		}
		fmt.Fprintf(w, "put\t%s\t%s\n", key, b)
	}

	put("location.hq", policykv.Location{Code: "hq", Name: "HQ", Timezone: "UTC"})
	put("sched.weekday", policykv.Schedule{Code: "weekday", ObserveHolidays: true,
		Windows: []policykv.Window{{Days: []int{1, 2, 3, 4, 5}, Start: "08:00", End: "18:00"}}})
	put("sched.always", policykv.Schedule{Code: "always",
		Windows: []policykv.Window{{Days: []int{1, 2, 3, 4, 5, 6, 7}, Start: "00:00", End: "24:00"}}})
	for _, p := range []policykv.Portal{
		{Code: "front", Type: "door", Location: "hq", Posture: "secure", PulseSeconds: 5},
		{Code: "lab", Type: "door", Location: "hq", Posture: "secure", PulseSeconds: 5},
		{Code: "vault", Type: "door", Location: "hq", Posture: "lockdown", PulseSeconds: 5},
	} {
		put("portal."+p.Code, p)
	}
	put("group.staff", policykv.AccessGroup{Code: "staff", Portals: []string{"front"}, Schedule: "weekday"})
	put("group.admin", policykv.AccessGroup{Code: "admin", Portals: []string{"front", "lab", "vault"}, Schedule: "always"})
	put("role.staff", policykv.Role{Code: "staff", Groups: []string{"staff"}})
	put("role.admin", policykv.Role{Code: "admin", Groups: []string{"admin"}})

	for i := 0; i < *n; i++ {
		id := fmt.Sprintf("u%05d", i)
		role, status := "staff", "active"
		if i%10 == 0 {
			role = "admin"
		}
		if i%100 == 7 {
			status = "suspended"
		}
		put("user."+id, policykv.User{ID: id, Status: status, Roles: []string{role}})

		c := policykv.Credential{Value: fmt.Sprintf("c%05d", i), User: id, Status: "active"}
		switch {
		case i%50 == 3:
			c.Status = "revoked"
		case i%97 == 5:
			c.ValidUntil = "2026-01-01T00:00:00Z"
		case i%89 == 4:
			c.ValidFrom = "2027-01-01T00:00:00Z"
		}
		put("cred."+c.Value, c)
	}

	weekday := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)   // Wednesday
	saturday := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC) // Saturday
	creds := []string{"nope"}
	for i := 0; i < *n; i++ {
		// Two in every hundred cardholders, plus the ones the switch above made special.
		if i%100 < 2 || i%100 == 7 || i%50 == 3 || i%97 == 5 || i%89 == 4 {
			creds = append(creds, fmt.Sprintf("c%05d", i))
		}
	}
	checks := 0
	for _, c := range creds {
		for _, portal := range []string{"front", "lab", "vault", "ghost"} {
			for _, at := range []time.Time{weekday, saturday} {
				p, _ := model.Portal(portal)
				d := model.Decide(p.Posture, c, portal, at.UTC())
				fmt.Fprintf(w, "check\t%s\t%s\t%d\t%s\n", c, portal, at.Unix(), d.Reason)
				checks++
			}
		}
	}

	if err := w.Flush(); err != nil {
		log.Fatal(err)
	}
	if err := f.Close(); err != nil {
		log.Fatal(err)
	}
	log.Printf("wrote %s: %d cardholders, %d checks", *out, *n, checks)
}
