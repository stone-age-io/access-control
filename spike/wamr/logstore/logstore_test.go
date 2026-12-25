package logstore

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// memFile is a log file in memory.
type memFile struct{ b []byte }

func (m *memFile) Size() (int64, error) { return int64(len(m.b)), nil }
func (m *memFile) Append(p []byte) error {
	m.b = append(m.b, p...)
	return nil
}
func (m *memFile) Truncate(n int64) error {
	m.b = m.b[:n]
	return nil
}
func (m *memFile) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(m.b)) {
		return 0, nil
	}
	return copy(p, m.b[off:]), nil
}

func open(t *testing.T, f *memFile) *Store {
	t.Helper()
	s, cut, err := Open(f, 1<<15, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cut != 0 {
		t.Fatalf("cut %d bytes from a clean log", cut)
	}
	return s
}

func want(t *testing.T, s *Store, key, value string) {
	t.Helper()
	v, ok, err := s.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case value == "" && ok:
		t.Errorf("%s = %q, want absent", key, v)
	case value != "" && !ok:
		t.Errorf("%s absent, want %q", key, value)
	case value != "" && string(v) != value:
		t.Errorf("%s = %q, want %q", key, v, value)
	}
}

func put(t *testing.T, s *Store, key, value string) bool {
	t.Helper()
	wrote, err := s.Put(key, []byte(value))
	if err != nil {
		t.Fatal(err)
	}
	return wrote
}

func TestPutGetDelete(t *testing.T) {
	f := &memFile{}
	s := open(t, f)
	put(t, s, "cred.a", "1")
	put(t, s, "cred.b", "2")
	if !put(t, s, "cred.a", "3") {
		t.Error("a changed value was not written")
	}
	size := len(f.b)
	if put(t, s, "cred.a", "3") {
		t.Error("an unchanged value was written again")
	}
	if len(f.b) != size {
		t.Error("an unchanged value grew the log")
	}
	if err := s.Delete("cred.b"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete("cred.nope"); err != nil {
		t.Fatal(err)
	}
	want(t, s, "cred.a", "3")
	want(t, s, "cred.b", "")
	want(t, s, "cred.nope", "")
	if s.Len() != 1 {
		t.Errorf("Len = %d, want 1", s.Len())
	}

	// Reopening reads the same answers back from the log.
	r := open(t, f)
	want(t, r, "cred.a", "3")
	want(t, r, "cred.b", "")
	if r.Len() != 1 || r.Size() != s.Size() || r.Dead() != s.Dead() {
		t.Errorf("reopened: Len %d Size %d Dead %d, want %d %d %d",
			r.Len(), r.Size(), r.Dead(), s.Len(), s.Size(), s.Dead())
	}

	// A deleted key comes back with a put.
	put(t, r, "cred.b", "4")
	want(t, r, "cred.b", "4")
	if r.Len() != 2 {
		t.Errorf("Len = %d, want 2", r.Len())
	}
}

// Enough keys to grow the index several times, each written twice.
func TestManyKeys(t *testing.T) {
	f := &memFile{}
	s := open(t, f)
	const n = 20000
	for pass := 0; pass < 2; pass++ {
		for i := 0; i < n; i++ {
			put(t, s, fmt.Sprintf("user.u%d", i), fmt.Sprintf(`{"id":"u%d","pass":%d}`, i, pass))
		}
	}
	if s.Len() != n {
		t.Errorf("Len = %d, want %d", s.Len(), n)
	}
	r := open(t, f)
	for i := 0; i < n; i += 997 {
		want(t, r, fmt.Sprintf("user.u%d", i), fmt.Sprintf(`{"id":"u%d","pass":1}`, i))
	}
	if r.Dead() == 0 || r.Dead() >= r.Size() {
		t.Errorf("Dead = %d of %d, want about half", r.Dead(), r.Size())
	}
}

// A power cut mid-append leaves part of a record. Open cuts it off, keeps
// everything before it, and appends after it cleanly.
func TestTornTail(t *testing.T) {
	f := &memFile{}
	s := open(t, f)
	put(t, s, "cred.a", "1")
	put(t, s, "cred.b", "2")
	whole := len(f.b)
	put(t, s, "cred.c", "3")
	for _, cut := range []int{1, 5, 9} {
		g := &memFile{b: append([]byte(nil), f.b[:whole+cut]...)}
		r, n, err := Open(g, 8, nil)
		if err != nil {
			t.Fatal(err)
		}
		if n != int64(cut) || len(g.b) != whole {
			t.Errorf("cut %d: Open cut %d, left %d bytes, want %d", cut, n, len(g.b), whole)
		}
		want(t, r, "cred.a", "1")
		want(t, r, "cred.b", "2")
		want(t, r, "cred.c", "")
		put(t, r, "cred.c", "3")
		want(t, open(t, g), "cred.c", "3")
	}

	// A flipped bit fails the checksum the same way.
	g := &memFile{b: append([]byte(nil), f.b...)}
	g.b[len(g.b)-1] ^= 1
	r, n, err := Open(g, 8, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Error("a corrupt record was not cut")
	}
	want(t, r, "cred.b", "2")
	want(t, r, "cred.c", "")
}

func TestTooBig(t *testing.T) {
	s := open(t, &memFile{})
	if _, err := s.Put("", []byte("x")); err != ErrTooBig {
		t.Errorf("empty key: %v", err)
	}
	if _, err := s.Put("k", make([]byte, MaxValue+1)); err != ErrTooBig {
		t.Errorf("big value: %v", err)
	}
}

func TestFull(t *testing.T) {
	f := &memFile{}
	s, _, err := Open(f, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	put(t, s, "a", "1")
	put(t, s, "b", "2")
	if _, err := s.Put("c", []byte("3")); err != ErrFull {
		t.Errorf("a third key in a store for two: %v, want ErrFull", err)
	}
	put(t, s, "a", "4") // a key it holds can still change
	want(t, s, "a", "4")
	if _, _, err := Open(f, 1, nil); err != ErrFull {
		t.Errorf("opening a two-key log for one: %v, want ErrFull", err)
	}
}

// Open shows every record to its caller, in order, so replaying them leaves
// the latest state of each key.
func TestOpenReplays(t *testing.T) {
	f := &memFile{}
	s := open(t, f)
	put(t, s, "portal.a", "1")
	put(t, s, "portal.b", "2")
	put(t, s, "portal.a", "3")
	if err := s.Delete("portal.b"); err != nil {
		t.Fatal(err)
	}
	var seen []string
	if _, _, err := Open(f, 8, func(k string, v []byte, del bool) {
		if del {
			seen = append(seen, k+" deleted")
		} else {
			seen = append(seen, k+"="+string(v))
		}
	}); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(seen); got != "[portal.a=1 portal.b=2 portal.a=3 portal.b deleted]" {
		t.Errorf("replayed %s", got)
	}
}

// replaceWith returns a replace func that makes next the log, as a rename does.
func replaceWith(log, next *memFile) func() error {
	return func() error {
		log.b, next.b = next.b, nil
		return nil
	}
}

// compactAll runs a whole compaction, a few records at a time. It returns
// whether there was one to do.
func compactAll(s *Store, next File, replace func() error, force bool) (bool, error) {
	started, err := s.StartCompact(next, force)
	if !started || err != nil {
		return false, err
	}
	for {
		if done, err := s.CompactStep(7, replace); done || err != nil {
			return done, err
		}
	}
}

func TestCompact(t *testing.T) {
	f, next := &memFile{}, &memFile{}
	s := open(t, f)
	for i := 0; i < 1000; i++ {
		put(t, s, fmt.Sprintf("cred.c%d", i), "first")
	}
	for i := 0; i < 1000; i += 2 {
		put(t, s, fmt.Sprintf("cred.c%d", i), "second")
	}
	for i := 1; i < 1000; i += 10 {
		if err := s.Delete(fmt.Sprintf("cred.c%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	before, live := s.Size(), s.Size()-s.Dead()
	did, err := compactAll(s, next, replaceWith(f, next), true)
	if err != nil || !did {
		t.Fatalf("Compact = %v, %v; want it done", did, err)
	}
	if s.Size() != live || s.Dead() != 0 || int64(len(f.b)) != live {
		t.Errorf("after: size %d, dead %d, file %d; want %d live bytes, none dead (was %d)",
			s.Size(), s.Dead(), len(f.b), live, before)
	}
	check := func(s *Store) {
		t.Helper()
		if s.Len() != 900 {
			t.Errorf("Len = %d, want 900", s.Len())
		}
		want(t, s, "cred.c0", "second")
		want(t, s, "cred.c1", "")
		want(t, s, "cred.c3", "first")
		want(t, s, "cred.c998", "second")
	}
	check(s)
	check(open(t, f))
	put(t, s, "cred.c1", "back") // the store still takes writes
	want(t, open(t, f), "cred.c1", "back")
}

func TestCompactOnlyWhenWorthIt(t *testing.T) {
	f, next := &memFile{}, &memFile{}
	s := open(t, f)
	put(t, s, "cred.a", "1")
	put(t, s, "cred.a", "2")
	if did, err := compactAll(s, next, replaceWith(f, next), false); did || err != nil {
		t.Errorf("Compact with a few dead bytes = %v, %v; want nothing done", did, err)
	}
	if did, err := compactAll(s, next, replaceWith(f, next), true); !did || err != nil {
		t.Errorf("forced Compact = %v, %v; want it done", did, err)
	}
	want(t, s, "cred.a", "2")
}

// When the replace fails, the old log stands and the store goes on from it.
func TestCompactReplaceFails(t *testing.T) {
	f, next := &memFile{}, &memFile{}
	s := open(t, f)
	put(t, s, "cred.a", "1")
	put(t, s, "cred.a", "2")
	put(t, s, "cred.b", "3")
	size := s.Size()
	did, err := compactAll(s, next, func() error { return fmt.Errorf("rename failed") }, true)
	if did || err == nil {
		t.Errorf("Compact = %v, %v; want the replace error", did, err)
	}
	if s.Size() != size || s.Len() != 2 {
		t.Errorf("size %d, len %d; want %d, 2", s.Size(), s.Len(), size)
	}
	want(t, s, "cred.a", "2")
	want(t, s, "cred.b", "3")
}

// A deleted key holds its index slot until a compaction frees it.
func TestCompactFreesSlots(t *testing.T) {
	f, next := &memFile{}, &memFile{}
	s, _, err := Open(f, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	put(t, s, "a", "1")
	put(t, s, "b", "2")
	if err := s.Delete("b"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put("c", []byte("3")); err != ErrFull {
		t.Fatalf("before compacting: %v, want ErrFull", err)
	}
	if _, err := compactAll(s, next, replaceWith(f, next), true); err != nil {
		t.Fatal(err)
	}
	put(t, s, "c", "3")
	want(t, s, "a", "1")
	want(t, s, "c", "3")
}

// Records of every size, the biggest included, read back whole wherever the
// boundary of a load window falls, in a read per window and not per record. A
// log cut anywhere keeps exactly the records before the cut.
func TestLoadWindows(t *testing.T) {
	f := &memFile{}
	s := open(t, f)
	value := func(i int) string {
		n := (i*i*37)%600 + 1
		if i%50 == 0 {
			n = MaxValue
		}
		return strings.Repeat(string(rune('a'+i%26)), n)
	}
	const n = 400
	var ends []int
	for i := 0; i < n; i++ {
		put(t, s, fmt.Sprintf("cred.%d", i), value(i))
		ends = append(ends, len(f.b))
	}

	c := &countingFile{memFile: memFile{b: f.b}}
	r, cut, err := Open(c, 1<<10, nil)
	if err != nil || cut != 0 {
		t.Fatalf("Open: cut %d, %v", cut, err)
	}
	if most := 2 * (len(f.b)/windowSize + 1); c.reads > most {
		t.Errorf("Open took %d reads of a %d byte log, want at most %d", c.reads, len(f.b), most)
	}
	for i := 0; i < n; i++ {
		want(t, r, fmt.Sprintf("cred.%d", i), value(i))
	}

	for size := 0; size < len(f.b); size += 311 {
		whole, kept := 0, 0
		for _, e := range ends {
			if e <= size {
				whole, kept = e, kept+1
			}
		}
		g := &memFile{b: append([]byte(nil), f.b[:size]...)}
		r, cut, err := Open(g, 1<<10, nil)
		if err != nil {
			t.Fatal(err)
		}
		if cut != int64(size-whole) || r.Len() != kept || len(g.b) != whole {
			t.Fatalf("log cut at %d: Open cut %d and kept %d records in %d bytes, want %d, %d, %d",
				size, cut, r.Len(), len(g.b), size-whole, kept, whole)
		}
	}
}

// countingFile counts the reads a log file gets.
type countingFile struct {
	memFile
	reads int
}

func (c *countingFile) ReadAt(p []byte, off int64) (int, error) {
	c.reads++
	return c.memFile.ReadAt(p, off)
}

// The store takes reads and writes between the steps of a compaction. After
// every step it holds what a plain map given the same writes holds, and so
// does the log on disk, read back as after a power cut.
func TestCompactWhileInUse(t *testing.T) {
	f, next := &memFile{}, &memFile{}
	s := open(t, f)
	held := map[string]string{}
	rnd := rand.New(rand.NewSource(1))
	change := func() {
		key := fmt.Sprintf("cred.%d", rnd.Intn(300))
		if rnd.Intn(3) == 0 {
			if err := s.Delete(key); err != nil {
				t.Fatal(err)
			}
			delete(held, key)
			return
		}
		held[key] = fmt.Sprint(rnd.Int())
		put(t, s, key, held[key])
	}
	same := func(s *Store) {
		t.Helper()
		if s.Len() != len(held) {
			t.Fatalf("Len = %d, want %d", s.Len(), len(held))
		}
		for i := 0; i < 300; i++ {
			key := fmt.Sprintf("cred.%d", i)
			want(t, s, key, held[key])
		}
	}
	reopened := func() *Store {
		t.Helper()
		r, _, err := Open(&memFile{b: append([]byte(nil), f.b...)}, 1<<10, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	for round := 0; round < 5; round++ {
		for i := 0; i < 1000; i++ {
			change()
		}
		before := s.Size()
		if started, err := s.StartCompact(next, true); !started || err != nil {
			t.Fatalf("StartCompact = %v, %v", started, err)
		}
		for done := false; !done; {
			var err error
			if done, err = s.CompactStep(20, replaceWith(f, next)); err != nil {
				t.Fatal(err)
			}
			same(s)
			same(reopened())
			change()
			change()
		}
		if s.Size() >= before {
			t.Errorf("compacting took the log from %d to %d bytes", before, s.Size())
		}
		r := reopened()
		same(r)
		if r.Size() != s.Size() || r.Dead() != s.Dead() {
			t.Errorf("reopened: size %d, dead %d; want %d, %d", r.Size(), r.Dead(), s.Size(), s.Dead())
		}
	}
}
