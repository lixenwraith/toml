package toml

import (
	"bytes"
	"cmp"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const settingsDoc = `# mine
play.hud = true # root dotted

[paths]
log = "l" # beside the file

[play]
# kept
mouse = false # keys
volume = 0.3

# about later
[later] # a newer build's
key = 1
[later.sub]
deep = [
  1, # one
  2,
]

[audio]
buffer_ms = 20
`

// TestDocumentEditsOnlyWhatItNames: a set value keeps the rest of its line, a
// missing key goes after its table's last key in that key's spelling, a missing
// table is appended, a delete takes a key's lines or a table's header with every
// key under it and the comments that are theirs, and every other byte stays.
func TestDocumentEditsOnlyWhatItNames(t *testing.T) {
	d, err := ParseDocument([]byte(settingsDoc))
	if err != nil {
		t.Fatal(err)
	}
	for _, edit := range []func() error{
		func() error { return d.Set(Key{"paths", "log"}, "logs") },
		func() error { return d.Set(Key{"play", "sfx"}, false) },
		func() error { return d.Set(Key{"presentation", "cell"}, 14.0) },
		func() error { return d.Set(Key{"audio", "buffer ms"}, 30) },
		func() error { return del(d, Key{"play", "volume"}) },
		func() error { return del(d, Key{"later"}) },
	} {
		if err := edit(); err != nil {
			t.Fatal(err)
		}
	}
	want := `# mine
play.hud = true # root dotted

[paths]
log = "logs" # beside the file

[play]
# kept
mouse = false # keys
sfx = false

[audio]
buffer_ms = 20
"buffer ms" = 30

[presentation]
cell = 14.0
`
	if got := string(d.Bytes()); got != want {
		t.Fatalf("edited:\n%s\nwant:\n%s", got, want)
	}
	var s struct {
		Play struct {
			HUD   bool `toml:"hud"`
			Mouse bool `toml:"mouse"`
			Sfx   bool `toml:"sfx"`
		} `toml:"play"`
	}
	s.Play.Sfx = true
	if err := d.Decode(&s); err != nil || !s.Play.HUD || s.Play.Mouse || s.Play.Sfx {
		t.Errorf("decoded %+v, %v", s, err)
	}
}

func del(d *Document, k Key) error {
	ok, err := d.Delete(k)
	if err == nil && !ok {
		err = fmt.Errorf("%s: nothing deleted", k)
	}
	return err
}

// TestSetSpellsAKeyAsItsTableDoes: with no header, a key joins the dotted keys that
// made its table, spelled as they are.
func TestSetSpellsAKeyAsItsTableDoes(t *testing.T) {
	d, err := ParseDocument([]byte("play.hud = true\n\n[audio]\nbuffer_ms = 20\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Set(Key{"play", "mouse"}, false); err != nil {
		t.Fatal(err)
	}
	if got, want := string(d.Bytes()), "play.hud = true\nplay.mouse = false\n\n[audio]\nbuffer_ms = 20\n"; got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// TestCommentsGoWithTheNearerSide: a comment group belongs to what fewer blank
// lines part it from, below on a tie; the file's start and end count as sides, so
// its opening and closing comments stay. A key takes its own comments; a run of
// statements going whole takes its comments and one blank run beside it.
func TestCommentsGoWithTheNearerSide(t *testing.T) {
	for _, c := range []struct {
		name, doc string
		key       Key
		want      string
	}{
		{"right above", "a = 1\n# about b\nb = 2\nc = 3\n", Key{"b"}, "a = 1\nc = 3\n"},
		{"right below, run stays", "a = 1\nb = 2\n# after\n\n[t]\nk = 1\n", Key{"b"}, "a = 1\n# after\n\n[t]\nk = 1\n"},
		{"right below, run goes", "[a]\nx = 1\n# end of a\n\n[b]\ny = 2\n", Key{"a"}, "[b]\ny = 2\n"},
		{"tie goes below", "[a]\nx = 1\n\n# about b\n\n[b]\ny = 2\n\n[c]\nz = 3\n", Key{"b"}, "[a]\nx = 1\n\n[c]\nz = 3\n"},
		{"nearer above", "[a]\nx = 1\n\n# about a\n\n\n[b]\ny = 2\n", Key{"b"}, "[a]\nx = 1\n\n# about a\n"},
		{"widest gap splits", "[a]\nx = 1\n# a1\n\n# a2\n\n\n# b1\n\n# b2\n[b]\ny = 2\n", Key{"b"}, "[a]\nx = 1\n# a1\n\n# a2\n"},
		{"file's opening", "# file\n\n[a]\nx = 1\n", Key{"a"}, "# file\n"},
		{"file's closing", "[a]\nx = 1\n\n[b]\ny = 2\n\n# end\n", Key{"b"}, "[a]\nx = 1\n\n# end\n"},
		{"touching the end", "[a]\nx = 1\n\n[b]\ny = 2\n# y's\n", Key{"b"}, "[a]\nx = 1\n"},
		{"one blank run left", "a = 1\n\n[b]\nx = 1\n\n\n[c]\ny = 1\n", Key{"b"}, "a = 1\n\n[c]\ny = 1\n"},
	} {
		d, err := ParseDocument([]byte(c.doc))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if err := del(d, c.key); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := string(d.Bytes()); got != c.want {
			t.Errorf("%s:\n%s\nwant:\n%s", c.name, got, c.want)
		}
	}
}

// TestCommentsAreThoseDeleteTakesAboveEachHeader: element i is what Delete takes
// from above table i's header, its blank runs cut to one. The file's comments, a
// staying run's and those inside a table are not there, and a key that is not an
// array of tables written with headers gives nil.
func TestCommentsAreThoseDeleteTakesAboveEachHeader(t *testing.T) {
	for _, c := range []struct {
		name, doc string
		want      []string
		left      string
	}{
		{"touching", "a = 1\n\n# one\n# two\n[[t]]\nx = 1\n", []string{"# one\n# two\n"}, "a = 1\n"},
		{"a tie goes below", "a = 1\n\n# banner\n\n[[t]]\nx = 1\n", []string{"# banner\n\n"}, "a = 1\n"},
		{"nearer above", "a = 1\n# a's\n\n[[t]]\nx = 1\n", []string{""}, "a = 1\n# a's\n"},
		{"blank runs cut to one", "a = 1\n# a's\n\n\n\n# far\n\n\n# near\n\n\n[[t]]\nx = 1\n", []string{"# far\n\n# near\n\n"}, "a = 1\n# a's\n"},
		{"the file's opening", "# file\n\n[[t]]\nx = 1\n", []string{""}, "# file\n"},
		{"by index", "[[t]]\nx = 1\n\n# second\n[[t]]\nx = 2\n\n[[t]]\nx = 3\n", []string{"", "# second\n", ""}, ""},
		{"inside a table", "[[t]] # a line's end\n# a key's\nx = 1\n\n# a sub-table's\n[[t.l]]\ny = 1\n# under the last key\n\n[[t]]\nx = 2\n", []string{"", ""}, ""},
		{"a run that stays", "a = 1\n\n# the run's\n\n# the header's\n[[t]]\nx = 1\n[u]\ny = 1\n", []string{"# the header's\n"}, "a = 1\n\n# the run's\n\n[u]\ny = 1\n"},
		{"an inline array", "# about t\nt = [{ x = 1 }]\n", nil, ""},
		{"a table", "# about t\n[t]\nx = 1\n", nil, ""},
	} {
		d, err := ParseDocument([]byte(c.doc))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got := d.Comments(Key{"t"})
		if tables, _ := d.Tree()["t"].([]map[string]any); len(got) != len(c.want) || len(got) != len(tables) {
			t.Fatalf("%s: %d elements for %d tables, want %d", c.name, len(got), len(tables), len(c.want))
		}
		for i := range got {
			if string(got[i]) != c.want[i] {
				t.Errorf("%s: table %d has %q, want %q", c.name, i, got[i], c.want[i])
			}
		}
		if d.Comments(Key{"absent"}) != nil {
			t.Errorf("%s: an absent key has comments", c.name)
		}
		if err := del(d, Key{"t"}); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := string(d.Bytes()); got != c.left {
			t.Errorf("%s: delete leaves:\n%s\nwant:\n%s", c.name, got, c.left)
		}
	}
}

// TestCommentsWrittenBackAreTheSameTables: what Delete leaves, then each table
// under one blank line as its comments and its header, gives the same comments
// to the same tables and rebuilds to the same bytes, whatever blank lines parted
// them in the source. A comment left closing the document, apart from what is
// above it, becomes the first table's, so that layout is not tried.
func TestCommentsWrittenBackAreTheSameTables(t *testing.T) {
	rebuilt := func(data []byte) (out []byte, own [][]byte, closes bool) {
		d, err := ParseDocument(data)
		if err != nil {
			t.Fatalf("%v:\n%s", err, data)
		}
		own = d.Comments(Key{"t"})
		tables := d.Tree()["t"].([]map[string]any)
		if err := del(d, Key{"t"}); err != nil {
			t.Fatal(err)
		}
		if out = bytes.TrimRight(slices.Clone(d.Bytes()), "\n"); len(out) > 0 {
			out = append(out, '\n')
		}
		for i, table := range tables {
			body, err := Marshal(map[string]any{"t": []map[string]any{table}})
			if err != nil {
				t.Fatal(err)
			}
			if len(out) > 0 {
				out = append(out, '\n')
			}
			out = append(append(out, own[i]...), body...)
		}
		return out, own, d.foot >= 0
	}
	blank := func(n int) string { return strings.Repeat("\n", n) }
	groups := []string{""}
	for under := 0; under <= 3; under++ {
		groups = append(groups, "# one\n# more\n"+blank(under))
		for between := 1; between <= 3; between++ {
			groups = append(groups, "# far\n"+blank(between)+"# near\n"+blank(under))
		}
	}
	tried := 0
	for _, above := range []string{"", "# file\n", "a = 1\n", "a = 1\n# a's\n"} {
		for _, below := range []string{"", "\n[z]\nq = 1\n"} {
			for gap := 0; gap <= 3; gap++ {
				for _, c := range groups {
					doc := above + blank(gap) + c + "[[t]]\n# in\nx = 1 # end\n\n# sub\n[[t.l]]\ny = 1\n# under y\n" +
						blank(gap) + strings.ToUpper(c) + "[[t]]\nx = 2\n" + below
					first, own, closes := rebuilt([]byte(doc))
					if closes {
						continue
					}
					tried++
					second, again, _ := rebuilt(first)
					if !reflect.DeepEqual(own, again) {
						t.Fatalf("comments %q came back as %q:\n%s\nrebuilt:\n%s", own, again, doc, first)
					}
					if !bytes.Equal(first, second) {
						t.Fatalf("a second rebuild changed:\n%s\nto:\n%s", first, second)
					}
				}
			}
		}
	}
	if tried == 0 {
		t.Fatal("no layout tried")
	}
}

// TestSetLeavesCommentsTheirOwners: a root key added above the first table keeps
// a blank line from that table's comments, and a new table, or a first key in a
// document of comments alone, goes above the file's closing comments.
func TestSetLeavesCommentsTheirOwners(t *testing.T) {
	for _, c := range []struct {
		doc  string
		key  Key
		want string
	}{
		{"# file\n\n# about a\n[a]\nx = 1\n", Key{"top"}, "# file\n\ntop = 1\n\n# about a\n[a]\nx = 1\n"},
		{"[a]\nx = 1\n\n# end\n", Key{"b", "y"}, "[a]\nx = 1\n\n[b]\ny = 1\n\n# end\n"},
		{"# file\n\n# end\n", Key{"top"}, "# file\n\ntop = 1\n\n# end\n"},
	} {
		d, err := ParseDocument([]byte(c.doc))
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Set(c.key, 1); err != nil {
			t.Fatal(err)
		}
		if got := string(d.Bytes()); got != c.want {
			t.Errorf("set %s:\n%s\nwant:\n%s", c.key, got, c.want)
		}
	}
}

// TestDocumentRefusesAnEditItCannotPlace: under an array of tables, inside a value
// that is no table, or over a table or an array of tables with a value that is
// none, a set fails and the document stays as it was.
func TestDocumentRefusesAnEditItCannotPlace(t *testing.T) {
	doc := "x = 1\nm = { a = [1] }\n[t]\nk = 1\n[[arr]]\nn = 1\n"
	d, err := ParseDocument([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func() error{
		"array of tables": func() error { return d.Set(Key{"arr", "n"}, 2) },
		"no tables":       func() error { return d.Set(Key{"arr"}, []int{1}) },
		"no table":        func() error { return d.Set(Key{"t"}, 2) },
		"under a value":   func() error { return d.Set(Key{"x", "y"}, 2) },
		"under an array":  func() error { return d.Set(Key{"m", "a", "b"}, 2) },
	} {
		if err := edit(); err == nil {
			t.Errorf("%s: the edit was taken", name)
		}
	}
	if string(d.Bytes()) != doc {
		t.Fatalf("a refused edit changed the document:\n%s", d.Bytes())
	}
}

// TestFillAddsWhatSrcSetsWithItsComments: a key d lacks comes with its own
// comments after the one src sets before it, else after its table's header; a
// table d lacks comes with its header's comments above d's closing ones; every
// line of d stays, its values over src's. An empty d filled reads as src but for
// src's own opening comments.
func TestFillAddsWhatSrcSetsWithItsComments(t *testing.T) {
	d, err := ParseDocument([]byte("# mine\n\n[play]\n# my note\nmouse = false # mine\nhud = true\n\n[audio]\nbuffer_ms = 20\n\n# end\n"))
	if err != nil {
		t.Fatal(err)
	}
	src, err := ParseDocument([]byte(`# template

# what play holds
[play]
# first
sfx = true
# about mouse
mouse = true
# between
volume = 0.5
hud = false

[audio]
buffer_ms = 50

# a new table
[session]
# keep places
resume = true
`))
	if err != nil {
		t.Fatal(err)
	}
	empty, _ := ParseDocument(nil)
	if _, err := empty.Fill(src); err != nil || string(empty.Bytes()) != string(src.Bytes()[len("# template\n\n"):]) {
		t.Errorf("an empty document filled reads, %v:\n%s", err, empty.Bytes())
	}
	added, err := d.Fill(src)
	if err != nil {
		t.Fatal(err)
	}
	want := `# mine

[play]
# first
sfx = true
# my note
mouse = false # mine
# between
volume = 0.5
hud = true

[audio]
buffer_ms = 20

# a new table
[session]
# keep places
resume = true

# end
`
	if got := string(d.Bytes()); got != want {
		t.Errorf("filled:\n%s\nwant:\n%s", got, want)
	}
	if got := fmt.Sprint(added); got != "[play.sfx play.volume session.resume]" {
		t.Errorf("added %s", got)
	}
}

// TestFillPutsATableWhereSrcHeadsIt: a table d lacks goes after the table src
// heads before it, past the comments that run keeps, else above the next table d
// has a header for and its comments, a blank line apart either way; one under
// root keys of d's that a header would take goes at the end.
func TestFillPutsATableWhereSrcHeadsIt(t *testing.T) {
	d, err := ParseDocument([]byte("title = \"mine\"\n\n# my a\n[a]\nx = 10\n[c]\nz = 30\n# about z\n\n# end\n"))
	if err != nil {
		t.Fatal(err)
	}
	src, err := ParseDocument([]byte("# template\ntitle = \"\"\n\n# z first\n[z]\nq = 0\n\n[a]\nx = 1\n\n# b, new\n[b]\ny = 2\n[b.sub]\nv = 0\n\n[c]\nz = 3\n\n# d, new\n[d]\nw = 4\n"))
	if err != nil {
		t.Fatal(err)
	}
	added, err := d.Fill(src)
	if err != nil {
		t.Fatal(err)
	}
	want := "title = \"mine\"\n\n# z first\n[z]\nq = 0\n\n# my a\n[a]\nx = 10\n\n# b, new\n[b]\ny = 2\n\n[b.sub]\nv = 0\n\n" +
		"[c]\nz = 30\n# about z\n\n# d, new\n[d]\nw = 4\n\n# end\n"
	if got := string(d.Bytes()); got != want || fmt.Sprint(added) != "[z.q b.y b.sub.v d.w]" {
		t.Errorf("added %v, filled:\n%s\nwant:\n%s", added, got, want)
	}
	d, _ = ParseDocument([]byte("a.x = 1\nk = 2\n"))
	src, _ = ParseDocument([]byte("[a]\nx = 0\n\n[b]\ny = 1\n"))
	if _, err := d.Fill(src); err != nil || string(d.Bytes()) != "a.x = 1\nk = 2\n\n[b]\ny = 1\n" {
		t.Errorf("root keys taken by a header, %v:\n%s", err, d.Bytes())
	}
}

// TestFillLeavesWhatDHolds: a key d sets, one inside d's array of tables, or one
// under d's value stays d's, src's arrays of tables are left out, and a key d's
// table spells dotted is spelled so.
func TestFillLeavesWhatDHolds(t *testing.T) {
	doc := "play.hud = true\nm = { a = 1 }\nx = 1\n[[arr]]\nn = 1\n"
	d, err := ParseDocument([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	src, err := ParseDocument([]byte("[play]\nhud = false\nmouse = true\n[m]\na = 2\n[x]\ny = 2\n[arr]\nk = 1\n[[list]]\nv = 1\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Fill(src); err != nil {
		t.Fatal(err)
	}
	if got, want := string(d.Bytes()), "play.hud = true\nplay.mouse = true\n"+doc[len("play.hud = true\n"):]; got != want {
		t.Errorf("filled:\n%s\nwant:\n%s", got, want)
	}
}

// TestFillAddsInsideATableWrittenInline: a key src sets under a table d writes
// inline joins that table, at any depth, in src's order among the keys named;
// d's own keys and the line's comment stay, and a table d has in an array is left.
func TestFillAddsInsideATableWrittenInline(t *testing.T) {
	d, err := ParseDocument([]byte("play = { mouse = false, deep = { a = 1 } } # mine\n\n[[arr]]\nm = { a = 1 }\n"))
	if err != nil {
		t.Fatal(err)
	}
	src, err := ParseDocument([]byte("top = 1\n\n[play]\n# the hud\nhud = true\nmouse = true\n\n[play.deep]\nb = [1, 2]\n\n[play.more]\nc = \"x\"\n\n[arr.m]\nb = 2\n"))
	if err != nil {
		t.Fatal(err)
	}
	added, err := d.Fill(src)
	if err != nil {
		t.Fatal(err)
	}
	want := "play = { mouse = false, deep = { a = 1, b = [1, 2] }, hud = true, more = { c = \"x\" } } # mine\ntop = 1\n\n[[arr]]\nm = { a = 1 }\n"
	if got := string(d.Bytes()); got != want {
		t.Errorf("filled:\n%s\nwant:\n%s", got, want)
	}
	if got := fmt.Sprint(added); got != "[top play.hud play.deep.b play.more.c]" {
		t.Errorf("added %s", got)
	}
}

// TestSetKeepsWhatReadsTheSame: a value set to what the document reads there
// changes no byte, whatever its spelling or layout, at a key, inside a value and
// over tables and arrays of tables under headers, the tree handed out changed or not.
func TestSetKeepsWhatReadsTheSame(t *testing.T) {
	doc := "n = 0x10 # hex\nf = 1e3\nl = [\n  1, # one\n  2\n]\nm = {b = 1,a = [ 1,2 ]}\n\n# t\n[t]\nk = 1\n[t.sub]\nx = \"\\u0041\"\n\n[[r]]\nv = 1\n\n# second\n[[r]]\nv = 2\n"
	d, err := ParseDocument([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]any{"n": 16, "f": 1000.0, "l": []int{1, 2}, "m": map[string]any{"a": []int{1, 2}, "b": 1}} {
		if err := d.Set(Key{k}, v); err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range []string{"t", "r", "m"} {
		if err := d.Set(Key{k}, d.Tree()[k]); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Set(Key{"m", "a"}, []int{1, 2}); err != nil {
		t.Fatal(err)
	}
	if got := string(d.Bytes()); got != doc {
		t.Fatalf("changed:\n%s", got)
	}
	d.Tree()["r"].([]map[string]any)[1]["v"] = int64(3)
	if err := d.Set(Key{"r"}, d.Tree()["r"]); err != nil || !strings.HasSuffix(string(d.Bytes()), "# second\n[[r]]\nv = 3\n") {
		t.Fatalf("a tree changed in place was not written, %v:\n%s", err, d.Bytes())
	}
}

// TestDeleteTakesManyKeysInOneEdit: the keys given go together, statements, headers
// and keys inside inline values alike, and the document is parsed for the edit, not
// for each key: every key of a large table goes sooner than a tenth of them one by one.
func TestDeleteTakesManyKeysInOneEdit(t *testing.T) {
	d, err := ParseDocument([]byte("a = 1\n# b's\nb = 2\nm = { x = 1, y = 2, z = { w = 3 } }\nl = [{ odd = 1, id = 1 }, { id = 2 }]\n\n[t]\nk = 1\n\n[u]\nv = 2\n"))
	if err != nil {
		t.Fatal(err)
	}
	ok, err := d.Delete(Key{"b"}, Key{"m", "x"}, Key{"m", "z", "w"}, Key{"l", "odd"}, Key{"t"}, Key{"none"})
	if want := "a = 1\nm = { y = 2, z = {} }\nl = [{ id = 1 }, { id = 2 }]\n\n[u]\nv = 2\n"; !ok || err != nil || string(d.Bytes()) != want {
		t.Fatalf("deleted %t, %v:\n%s\nwant:\n%s", ok, err, d.Bytes(), want)
	}
	if ok, err := d.Delete(Key{"none"}, Key{"m", "none"}); ok || err != nil {
		t.Fatalf("keys the document lacks: deleted %t, %v", ok, err)
	}
	const n = 1000
	var doc strings.Builder
	keys := make([]Key, n)
	for i := range keys {
		keys[i] = Key{fmt.Sprintf("k%d", i)}
		fmt.Fprintf(&doc, "k%d = %d\n", i, i)
	}
	took := func(edit func(d *Document)) time.Duration {
		d, _ := ParseDocument([]byte(doc.String()))
		start := time.Now()
		edit(d)
		if len(d.Tree()) > n-n/10 {
			t.Fatalf("%d keys left", len(d.Tree()))
		}
		return time.Since(start)
	}
	together := took(func(d *Document) { d.Delete(keys...) })
	apart := took(func(d *Document) {
		for _, k := range keys[:n/10] {
			d.Delete(k)
		}
	})
	if together > apart {
		t.Errorf("%d keys together took %v, %d of them one by one %v", n, together, n/10, apart)
	}
}

// TestAByteOrderMarkIsReadPast: a mark that opens the input is no part of it, for a
// parse and a format alike, and a Document leaves it out; one further in, a
// second at the start too, each refuses in Parse's words and has no line.
func TestAByteOrderMarkIsReadPast(t *testing.T) {
	marked := append(slices.Clone(bom), "a = 1 # one\n"...)
	if tree, err := NewParser(marked).Parse(); err != nil || tree["a"] != int64(1) {
		t.Fatalf("parsed %v, %v", tree, err)
	}
	if out, err := Format(marked); err != nil || string(out) != "a = 1 # one\n" {
		t.Errorf("formatted %q, %v", out, err)
	}
	d, err := ParseDocument(marked)
	if err != nil || string(d.Bytes()) != "a = 1 # one\n" {
		t.Fatalf("a document of it holds %q, %v", d.Bytes(), err)
	}
	if err := d.Set(Key{"b"}, 2); err != nil || string(d.Bytes()) != "a = 1 # one\nb = 2\n" {
		t.Errorf("edited: %q, %v", d.Bytes(), err)
	}
	for _, data := range [][]byte{append([]byte("a = 1\n"), bom...), append(slices.Clone(bom), marked...)} {
		_, err := NewParser(data).Parse()
		_, derr := ParseDocument(data)
		_, ferr := Format(data)
		if err == nil || fmt.Sprint(derr) != err.Error() || fmt.Sprint(ferr) != err.Error() || Line(data, "a") != 0 {
			t.Errorf("a mark inside %q: Parse says %v, ParseDocument %v, Format %v, and a is on line %d", data, err, derr, ferr, Line(data, "a"))
		}
	}
}

// TestAnEditWritesLFLineEnds: a document with CRLF ends, all or some, has LF ends
// alone once an edit changed it, and its own while none did.
func TestAnEditWritesLFLineEnds(t *testing.T) {
	for _, doc := range []string{"# c\r\na = 1\r\n\r\n[t]\r\nk = [\r\n  1,\r\n]\r\n", "a = 1\r\n\n[t]\nk = [\r\n  1,\n]\r\n"} {
		d, err := ParseDocument([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Set(Key{"a"}, 1); err != nil || string(d.Bytes()) != doc {
			t.Fatalf("a value set to what it reads: %q, %v", d.Bytes(), err)
		}
		if _, err := d.Delete(Key{"none"}); err != nil || string(d.Bytes()) != doc {
			t.Fatalf("a key it lacks deleted: %q, %v", d.Bytes(), err)
		}
		if err := d.Set(Key{"t", "k"}, []int{1, 2}); err != nil {
			t.Fatal(err)
		}
		if want := strings.ReplaceAll(strings.ReplaceAll(doc, "\r\n", "\n"), "  1,\n", "  1,\n  2,\n"); string(d.Bytes()) != want {
			t.Errorf("edited:\n%q\nwant:\n%q", d.Bytes(), want)
		}
	}
}

// TestSetEditsInsideAValue: an inline table keeps its keys' order and spelling
// around the one set, added last or deleted, a dotted key joining the dotted; an
// array keeps each element that reads the same with the lines that are its own.
func TestSetEditsInsideAValue(t *testing.T) {
	for _, c := range []struct {
		name, doc string
		edit      func(d *Document) error
		want      string
	}{
		{"a key of an inline table", "s = { macro = \"P\", x = 20, y = 0x0F, next = \"T\" } # c\n",
			func(d *Document) error { return d.Set(Key{"s", "x"}, 25) },
			"s = { macro = \"P\", x = 25, y = 0x0F, next = \"T\" } # c\n"},
		{"a key it lacks", "s = { b = 1, a = { c = 1 } }\n",
			func(d *Document) error { return cmp.Or(d.Set(Key{"s", "z"}, true), d.Set(Key{"s", "a", "d", "e"}, 2)) },
			"s = { b = 1, a = { c = 1, d = { e = 2 } }, z = true }\n"},
		{"a dotted key", "s = { p.q = 1, p.r = 2, t = 3 }\n",
			func(d *Document) error {
				return cmp.Or(d.Set(Key{"s", "p"}, map[string]int{"q": 1, "r": 5, "u": 6}), del(d, Key{"s", "p", "q"}))
			},
			"s = { p.r = 5, t = 3, p.u = 6 }\n"},
		{"a key of a table of many lines", "s = {\n  # first\n  a = 1, # one\n  b = 2\n}\n",
			func(d *Document) error { return cmp.Or(d.Set(Key{"s", "c"}, 3), del(d, Key{"s", "a"})) },
			"s = {\n  b = 2,\n  c = 3\n}\n"},
		{"the whole table", "s = { b = 1, a = [1, 2] }\n",
			func(d *Document) error { return d.Set(Key{"s"}, map[string]any{"a": []int{1, 2, 3}, "c": "x"}) },
			"s = { a = [1, 2, 3], c = \"x\" }\n"},
		{"an element changed, one added and one gone", "l = [\n  { a = 1 }, # one\n\n  # about two\n  { a = 2 },\n  { a = 3, b = [ 1 ] },\n]\n",
			func(d *Document) error {
				return d.Set(Key{"l"}, []map[string]any{{"a": 1}, {"a": 3, "b": []int{1, 2}}, {"a": 4}})
			},
			"l = [\n  { a = 1 }, # one\n  { a = 3, b = [ 1, 2 ] },\n  { a = 4 },\n]\n"},
		{"elements sharing lines", "l = [\"a\", \"b\", \"c\",\n     \"d\", \"e\"]\n",
			func(d *Document) error { return d.Set(Key{"l"}, []string{"z", "a", "c", "e", "f"}) },
			"l = [\"z\", \"a\", \"c\",\n     \"e\", \"f\"]\n"},
		{"an empty value filled", "a = []\nb = {}\nc = [\n  # none\n]\n",
			func(d *Document) error {
				return cmp.Or(d.Set(Key{"a"}, []int{1, 2}), d.Set(Key{"b", "k"}, 1), d.Set(Key{"c"}, []int{1}))
			},
			"a = [1, 2]\nb = { k = 1 }\nc = [\n  1\n  # none\n]\n"},
		{"every key of a table of many lines", "s = {\n  a = 1,\n}\nl = [\n  1,\n]\n",
			func(d *Document) error {
				return cmp.Or(d.Set(Key{"s"}, map[string]int{"b": 2}), d.Set(Key{"l"}, []int{1, 2}))
			},
			"s = {\n  b = 2,\n}\nl = [\n  1,\n  2,\n]\n"},
		{"a value emptied", "a = [1, 2]\nb = { k = 1 }\n",
			func(d *Document) error { return cmp.Or(d.Set(Key{"a"}, []int{}), del(d, Key{"b", "k"})) },
			"a = []\nb = {}\n"},
		{"a value of another kind", "a = [1, 2]\nb = { k = 1 }\n",
			func(d *Document) error { return cmp.Or(d.Set(Key{"a"}, map[string]int{"x": 1}), d.Set(Key{"b"}, 2)) },
			"a = { x = 1 }\nb = 2\n"},
	} {
		d, err := ParseDocument([]byte(c.doc))
		if err != nil {
			t.Fatal(err)
		}
		if err := c.edit(d); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		if got := string(d.Bytes()); got != c.want {
			t.Errorf("%s:\n%s\nwant:\n%s", c.name, got, c.want)
		}
	}
}

// TestDeleteReachesThroughArrays: a key inside an inline table goes from every
// table of an array it is reached through and of an array of tables, and a key
// nothing holds deletes nothing.
func TestDeleteReachesThroughArrays(t *testing.T) {
	doc := "items = [{ id = 1, odd = 1 }, { id = 2 }, [{ odd = 3, id = 3 }]]\n[[r]]\nm = { a = 1, b = 2 }\n[[r]]\nm.a = 3\n[[r]]\nm = { b = 4 }\n"
	d, err := ParseDocument([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if err := cmp.Or(del(d, Key{"items", "odd"}), del(d, Key{"r", "m", "a"})); err != nil {
		t.Fatal(err)
	}
	want := "items = [{ id = 1 }, { id = 2 }, [{ id = 3 }]]\n[[r]]\nm = { b = 2 }\n[[r]]\n[[r]]\nm = { b = 4 }\n"
	if got := string(d.Bytes()); got != want {
		t.Fatalf("deleted:\n%s\nwant:\n%s", got, want)
	}
	if ok, err := d.Delete(Key{"items", "none"}); ok || err != nil || string(d.Bytes()) != want {
		t.Fatalf("a key nothing holds: %v, %v", ok, err)
	}
}

// TestSetReconcilesTablesUnderHeaders: a table under headers has each key set
// where it stands, one it lacks added and one gone deleted with its comments; an
// array of tables keeps each table that reads the same, sets the keys of one
// changed inside it, and writes one new below the table before it.
func TestSetReconcilesTablesUnderHeaders(t *testing.T) {
	doc := `# file

[t]
# about a
a = 1 # a
b = 2

[t.sub]
x = 1

# first
[[p]]
name = "a"
[[p.t]]
v = 1 # one

[other]
k = 1

# second
[[p]]
name = "b"
[p.meta]
m = 1

# end
`
	d, err := ParseDocument([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	p := []map[string]any{
		{"name": "a", "t": []map[string]any{{"v": 1}, {"v": 2}}, "meta": map[string]any{"m": 7}},
		{"name": "c"},
		{"name": "b", "meta": map[string]any{"m": 1, "n": 2}},
	}
	if err := cmp.Or(d.Set(Key{"t"}, map[string]any{"a": 1, "c": 3, "sub": map[string]any{"x": 2}}), d.Set(Key{"p"}, p)); err != nil {
		t.Fatal(err)
	}
	want := `# file

[t]
# about a
a = 1 # a
c = 3

[t.sub]
x = 2

# first
[[p]]
name = "a"
meta = { m = 7 }
[[p.t]]
v = 1 # one

[[p.t]]
v = 2

[[p]]
name = "c"

[other]
k = 1

# second
[[p]]
name = "b"
[p.meta]
m = 1
n = 2

# end
`
	if got := string(d.Bytes()); got != want {
		t.Fatalf("set:\n%s\nwant:\n%s", got, want)
	}
	if err := d.Set(Key{"p"}, p[2:]); err != nil || !strings.Contains(string(d.Bytes()), "x = 2\n\n[other]\nk = 1\n\n# second\n[[p]]\n") {
		t.Fatalf("tables gone, %v:\n%s", err, d.Bytes())
	}
}

// TestUnmappedNamesWhatDecodeIgnores: keys no field takes, by tag or field name,
// unexported and "-" fields included, are named once each, under arrays of tables
// without their index; a map or interface destination takes every key under it.
// A parsed tree is read as its document is, and UnknownKeys quotes each.
func TestUnmappedNamesWhatDecodeIgnores(t *testing.T) {
	doc := `top = 1
skip = 2
hidden = 3
Named = 4
[sub]
ok = 1
bad = 2
[sub.deeper]
x = 1
[free]
anything = 1
[anyv]
v = { w = 1 }
[[items]]
id = 1
odd = 1
[[items]]
id = 2
odd = 2
[byname.one]
ok = 1
nope = 1
`
	type item struct {
		ID int `toml:"id"`
	}
	type sub struct {
		OK int `toml:"ok,omitempty"`
	}
	var v struct {
		Top    int `toml:"top"`
		Skip   int `toml:"-"`
		hidden int
		Named  int            `toml:",omitempty"`
		Sub    *sub           `toml:"sub"`
		Free   map[string]any `toml:"free"`
		Anyv   any            `toml:"anyv"`
		Items  []item         `toml:"items"`
		ByName map[string]sub `toml:"byname"`
	}
	d, err := ParseDocument([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, k := range d.Unmapped(&v) {
		got = append(got, k.String())
	}
	want := []string{"byname.one.nope", "hidden", "items.odd", "skip", "sub.bad", "sub.deeper"}
	if !slices.Equal(got, want) {
		t.Fatalf("unmapped %q, want %q", got, want)
	}
	if tree := Unmapped(d.Tree(), &v); !slices.EqualFunc(tree, d.Unmapped(&v), slices.Equal) {
		t.Fatalf("the tree's unmapped %q differ from the document's", tree)
	}
	if err := UnknownKeys(d.Unmapped(&v)[:2]).Error(); err != `unknown keys "byname.one.nope", "hidden"` {
		t.Fatalf("error %s", err)
	}
}

// TestKeyStringQuotesWhatABareKeyCannotHold
func TestKeyStringQuotesWhatABareKeyCannotHold(t *testing.T) {
	if got := (Key{"a", "b.c", "d e", "7"}).String(); got != `a."b.c"."d e"."7"` {
		t.Fatalf("got %s", got)
	}
}

// TestLineIsWhereAPathIsWritten: a key is at its own text, as a statement, under a
// header or inside an inline table; a table at its header, else at the first
// statement that makes it; an element where it starts, a table of an array of
// tables at its header. A path the tree does not hold has no line, whatever a
// comment or a string spells, and a Document's is its bytes'.
func TestLineIsWhereAPathIsWritten(t *testing.T) {
	doc := `# file
top = 1
a.b.c = 2

[t] # header
k = [
  { x = 1,
    y = 2 },
  1,
]
m = { p.q = 1, p.r = 2, s = { u = 3 } }

[t.sub.deep]
z = 1

[[strip]]
name = "a"
[[strip.left]]
every = 1
[[strip.left]]
every = 2

[other]
strip.x = 1

[[strip]]
[strip.meta]
v = 1
[t.sub]
late = true
w = {
  p.q = 1,
  p.r = 2,
}

# none = 1 [none]
["x y"."a\u0062"] # [none]
"k\tk" = "[none]" # "none" = 1
n = [ "none = 1",
  [ 1, 2 ],
  [ 3,
    { z = [ 4,
      5 ] } ],
]
[[strip]]
[[strip.left]]
every = 3
`
	data := append(slices.Clone(bom), strings.ReplaceAll(doc, "\n", "\r\n")...)
	d, err := ParseDocument(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path []any
		want int
	}{
		{[]any{"top"}, 2},
		{[]any{"a"}, 3},
		{[]any{"a", "b", "c"}, 3},
		{[]any{"t"}, 5},
		{[]any{"t", "k"}, 6},
		{[]any{"t", "k", 0}, 7},
		{[]any{"t", "k", 0, "x"}, 7},
		{[]any{"t", "k", 0, "y"}, 8},
		{[]any{"t", "k", 1}, 9},
		{[]any{"t", "m"}, 11},
		{[]any{"t", "m", "p"}, 11},
		{[]any{"t", "m", "s", "u"}, 11},
		{[]any{"t", "sub"}, 29},
		{[]any{"t", "sub", "deep"}, 13},
		{[]any{"t", "sub", "late"}, 30},
		{[]any{"t", "sub", "w", "p"}, 32},
		{[]any{"t", "sub", "w", "p", "r"}, 33},
		{[]any{"strip"}, 16},
		{[]any{"strip", 0}, 16},
		{[]any{"strip", 0, "left"}, 18},
		{[]any{"strip", 0, "left", 1, "every"}, 21},
		{[]any{"strip", 1}, 26},
		{[]any{"strip", 1, "meta"}, 27},
		{[]any{"strip", 1, "meta", "v"}, 28},
		{[]any{"other", "strip", "x"}, 24},
		{[]any{"x y"}, 37},
		{[]any{"x y", "ab"}, 37},
		{[]any{"x y", "ab", "k\tk"}, 38},
		{[]any{"x y", "ab", "n", 0}, 39},
		{[]any{"x y", "ab", "n", 1, 1}, 40},
		{[]any{"x y", "ab", "n", 2}, 41},
		{[]any{"x y", "ab", "n", 2, 1, "z"}, 42},
		{[]any{"x y", "ab", "n", 2, 1, "z", 1}, 43},
		{[]any{"strip", 2, "left", 0, "every"}, 47},
		{[]any{"strip", 2, "left", 1}, 0},
		{[]any{"x y", `a\u0062`}, 0},
		{[]any{"x y", "ab", "n", 2, 1, "z", 2}, 0},
		{[]any{"late"}, 0},
		{nil, 0},
		{[]any{"none"}, 0},
		{[]any{"top", 0}, 0},
		{[]any{"t", "k", 2}, 0},
		{[]any{"t", "k", -1}, 0},
		{[]any{"t", "k", "x"}, 0},
		{[]any{"t", "m", "p", 0}, 0},
		{[]any{"t", 1.5}, 0},
		{[]any{"strip", "name"}, 0},
		{[]any{"strip", 3}, 0},
		{[]any{"strip", 0, 0}, 0},
		{[]any{"strip", 1, "left"}, 0},
	} {
		if got := Line(data, c.path...); got != c.want || d.Line(c.path...) != got {
			t.Errorf("%v is on line %d, the document's %d, want %d", c.path, got, d.Line(c.path...), c.want)
		}
	}
}

// TestLineOfATextParseRefuses: a token or a statement's form Parse refuses,
// anywhere in the text, leaves no path a line, and what parses at a bound has
// one. What Parse refuses of the tables keys make is read as written: a key at
// its own text, the first of one set twice.
func TestLineOfATextParseRefuses(t *testing.T) {
	nested := func(n int) string { return "v = " + strings.Repeat("[", n) + strings.Repeat("]", n) }
	dotted := func(n int) string { return strings.Repeat("k.", n-1) + "k = 1" }
	for _, c := range []struct {
		doc    string
		parses bool
	}{
		{"b = ", false},
		{"b = c", false},
		{"b = 2 c = 3", false},
		{"[t", false},
		{"[[t] ]", false},
		{"[ [t]]", false},
		{"[t]]", false},
		{"1 = 2", false},
		{`"-1" = 2`, false},
		{`"\u0031" = 2`, false},
		{`"1x" = 2`, true},
		{"b = 9223372036854775808", false},
		{"b = -9223372036854775808", true},
		{"b = 1e999", false},
		{"b = \"\xff\"", false},
		{"b = 2 # \x1b", false},
		{"b = 2\r ", false},
		{"b = [1 2]", false},
		{"b = [1,\n]", true},
		{"b = { c = 1 d = 2 }", false},
		{"b = { c\n= 1 }", false},
		{"b = {\nc = 1,\n}", true},
		{nested(maxValueDepth + 1), false},
		{nested(maxValueDepth), true},
		{dotted(maxValueDepth + 1), false},
		{dotted(maxValueDepth), true},
	} {
		data := []byte("a = 1\n" + c.doc + "\nz = 1")
		first, last := 0, 0
		if c.parses {
			first, last = 1, bytes.Count(data, []byte("\n"))+1
		}
		_, err := NewParser(data).Parse()
		if a, z := Line(data, "a"), Line(data, "z"); (err == nil) != c.parses || a != first || z != last {
			t.Errorf("%s: a and z are on lines %d and %d, and it parses: %v", brief(c.doc), a, z, err)
		}
	}
	for _, c := range []struct {
		doc  string
		path []any
		want int
	}{
		{"b = 2\nb = 3", []any{"b"}, 1},
		{"b = { c = 1,\n c = 2 }", []any{"b", "c"}, 1},
		{"[t]\nk = 1\n[t]\nk = 2", []any{"t", "k"}, 2},
		{"k = 1\n[k]\nx = 2", []any{"k"}, 1},
		{"m = { a = 1 }\n[m.b]\nx = 2", []any{"m", "a"}, 1},
		{"m = { a = 1 }\n[m.b]\nx = 2", []any{"m", "b"}, 0},
	} {
		_, err := NewParser([]byte(c.doc)).Parse()
		if got := Line([]byte(c.doc), c.path...); err == nil || got != c.want {
			t.Errorf("%q: %v is on line %d, want %d, and it parses: %v", c.doc, c.path, got, c.want, err)
		}
	}
}

// TestRenameKeepsWhatAKeyHolds: a key renamed in its table changes its own text
// alone, and a table every header and dotted key under it, where they stand; what
// cannot stay goes as Delete takes it and comes where Set adds one, each key in
// turn, as written, with every comment Delete took, above the statement where an
// inline table is at one end; a key under an array so in each table that sets it.
func TestRenameKeepsWhatAKeyHolds(t *testing.T) {
	for _, c := range []struct {
		name, doc string
		from, to  Key
		want      string
	}{
		{"in its table", "[a]\n# about old\nold = 0x10 # one\nk = 2\n",
			Key{"a", "old"}, Key{"a", "new"},
			"[a]\n# about old\nnew = 0x10 # one\nk = 2\n"},
		{"a dotted key's other parts", "\"a\" . old = 1\n",
			Key{"a", "old"}, Key{"a", "new key"},
			"\"a\" . \"new key\" = 1\n"},
		{"into a table with a header", "[old]\n# about name\nname = [\n  1, # one\n] # end\n\n[new.other]\nk = 2\n\n# closing\n",
			Key{"old", "name"}, Key{"new", "other", "title"},
			"[old]\n\n[new.other]\nk = 2\n# about name\ntitle = [\n  1, # one\n] # end\n\n# closing\n"},
		{"its run with it", "[a]\nx = 1\n\n# about old\n\n# old's\nold = 2 # t\n# end of old\n\n[b]\ny = 1\n[c]\n",
			Key{"a", "old"}, Key{"b", "new"},
			"[a]\nx = 1\n\n[b]\ny = 1\n\n# about old\n\n# old's\nnew = 2 # t\n# end of old\n\n[c]\n"},
		{"out of a run that stays", "[a]\nx = 1\n\n# about the run\n\nold = 2\nkeep = 3\n",
			Key{"a", "old"}, Key{"b", "new"},
			"[a]\nx = 1\n\n# about the run\n\nkeep = 3\n\n[b]\nnew = 2\n"},
		{"its run, which ends the file", "[b]\ny = 1\n\n[c]\nz = 1\n\nold = 2\n# end of old",
			Key{"c", "old"}, Key{"b", "new"},
			"[b]\ny = 1\nnew = 2\n# end of old\n\n[c]\nz = 1\n"},
		{"into a table the document lacks", "[old]\nname = 1\nrest = 2\n\n# closing\n",
			Key{"old", "name"}, Key{"new", "name"},
			"[old]\nrest = 2\n\n[new]\nname = 1\n\n# closing\n"},
		{"into a table under its own", "[a]\nold = 1\nk = 2\n",
			Key{"a", "old"}, Key{"a", "sub", "new"},
			"[a]\nk = 2\n\n[a.sub]\nnew = 1\n"},
		{"a dotted key into another table", "old.name = 1 # one\nnew.k = 2\n",
			Key{"old", "name"}, Key{"new", "name"},
			"new.k = 2\nnew.name = 1 # one\n"},
		{"a table", "# t\n[old] # h\nx = 1\n\n[old.\"s u b\"]\ny = 2\n\n[[ old . r ]]\nz = 3\n\n[p]\nold.k = 4\n",
			Key{"old"}, Key{"new", "t"},
			"# t\n[new.t] # h\nx = 1\n\n[new.t.\"s u b\"]\ny = 2\n\n[[ new.t . r ]]\nz = 3\n\n[p]\nold.k = 4\n"},
		{"a table of dotted keys", "old.a = 1\nold.b.c = 2\n\n[p]\nold.b = 3\n",
			Key{"old", "b"}, Key{"old", "d"},
			"old.a = 1\nold.d.c = 2\n\n[p]\nold.b = 3\n"},
		{"a dotted key its header cannot keep", "[p]\nold.x = 1 # x\nk = 3\n\n[p.old.sub]\nz = 1\n",
			Key{"p", "old"}, Key{"q", "new"},
			"[p]\nk = 3\n\n[q.new.sub]\nz = 1\n\n[q.new]\nx = 1 # x\n"},
		{"a run of a table's dotted keys", "[p]\nk = 3\n\n# about olds\n\nold.x = 1\n# y's\nold.y = 2\n# end of olds\n\n[q]\nm = 1\n",
			Key{"p", "old"}, Key{"q", "new"},
			"[p]\nk = 3\n\n[q]\nm = 1\n\n[q.new]\n\n# about olds\n\nx = 1\n# y's\ny = 2\n# end of olds\n"},
		{"an array of tables", "# first\n[[old]]\nx = 1\n[[old]]\nx = 2\n[old.s]\ny = 1\n",
			Key{"old"}, Key{"new"},
			"# first\n[[new]]\nx = 1\n[[new]]\nx = 2\n[new.s]\ny = 1\n"},
		{"in an inline table", "m = { old = 0x10, t = { p.q = 1, p.r = 2 } } # m\n",
			Key{"m", "t", "p"}, Key{"m", "t", "s"},
			"m = { old = 0x10, t = { s.q = 1, s.r = 2 } } # m\n"},
		{"under another key of its inline table", "m = {\n  # about old\n  old = 1, # one\n  k.a = 2,\n}\n",
			Key{"m", "old"}, Key{"m", "k", "b"},
			"m = {\n  # about old\n  k.b = 1, # one\n  k.a = 2,\n}\n"},
		{"out of an inline table", "m = {\n  # about old\n  old = 0x10, # one\n  k = 2, # two\n} # m\n\n[n]\na = 1\n",
			Key{"m", "old"}, Key{"n", "new"},
			"m = {\n  k = 2, # two\n} # m\n\n[n]\na = 1\n# about old\n# one\nnew = 0x10\n"},
		{"out of an inline table, off a line that stays", "m = {\n  # c\n  old = [\n    1, # c\n  ], k = 2,\n}\n",
			Key{"m", "old"}, Key{"new"},
			"m = {\n  # c\n  k = 2,\n}\nnew = [\n    1, # c\n  ]\n"},
		{"out of an inline table, a comment before its comma", "m={b=1#\n,a=[{d=1}]}",
			Key{"m", "b"}, Key{"moved", "to", "b"},
			"m={a=[{d=1}]}\n\n[moved.to]\n#\nb = 1\n"},
		{"into an inline table", "# about old\nold = [\n  1, # one\n] # end\n\n# about n\nn = { a = { b = 1 } }\n",
			Key{"old"}, Key{"n", "a", "c", "d"},
			"# about n\n# about old\n# end\nn = { a = { b = 1, c.d = [\n  1, # one\n] } }\n"},
		{"a table of dotted keys into an inline table", "n = { a = 1 } # n\n# about x\nold.x = 0x1 # x\nold.y = 2\n",
			Key{"old"}, Key{"n", "sub"},
			"# about x\n# x\nn = { a = 1, sub.x = 0x1, sub.y = 2 } # n\n"},
		{"deeper in its inline table", "m = { a.b = 1, a.c = 0x2, e = {} } # m\n",
			Key{"m", "a"}, Key{"m", "e", "into"},
			"m = { e = { into.b = 1, into.c = 0x2 } } # m\n"},
		{"each key in turn, where Set adds one", "[A]\nB.e = 1\nB.b.c = 2\n[A.B]\nb.x = 1\n\n[q]\n",
			Key{"A", "B"}, Key{"q", "new"},
			"[A]\n[q.new]\nb.x = 1\nb.c = 2\ne = 1\n\n[q]\n"},
		{"its run, above the file's closing comments", "[p]\nk = 3\n\nold.x = 1\nold.y = 2\n# end of olds\n\n# closing\n",
			Key{"p", "old"}, Key{"q", "new"},
			"[p]\nk = 3\n\n[q.new]\nx = 1\ny = 2\n# end of olds\n\n# closing\n"},
		{"each key after the one before it", "[A]\nB.b.c = 2\nB.b.d = 3\nB.e = 1\nB.f = 4\n[A.B]\nb.x = 1\n",
			Key{"A", "B"}, Key{"q", "new"},
			"[A]\n[q.new]\nb.x = 1\nb.c = 2\nb.d = 3\ne = 1\nf = 4\n"},
		{"out of an inline table, the tables it leaves empty", "m = { a.b.c = 1, x = 2 }\n",
			Key{"m", "a", "b", "c"}, Key{"k"},
			"m = { x = 2, a = { b = {} } }\nk = 1\n"},
		{"the keys of an inline table, a table each", "m = { a.x = 1, a.s.y = 2, a.z = 3, a.s.w = 4 }\n\n# end\n",
			Key{"m", "a"}, Key{"n"},
			"m = {}\n\n[n]\nx = 1\nz = 3\n\n[n.s]\ny = 2\nw = 4\n\n# end\n"},
		{"a table under headers into an inline table", "n = { a = 1 } # n\n\n# about old\n[old] # h\n# about x\nx = 0x1 # x\n\n[old.sub]\ny = [\n  1, # one\n]\n[old.none]\n[old.none] # again\n# end\n\n[z]\nk = 1\n",
			Key{"old"}, Key{"n", "t"},
			"# about old\n# h\n# about x\n# x\n# again\n# end\nn = { a = 1, t.x = 0x1, t.sub.y = [\n  1, # one\n], t.none = {} } # n\n\n[z]\nk = 1\n"},
		{"the tables a table of an array lacks", "[[h]]\n# m\nm = { a.x = 1, a.s.y = 2 }\n[[h]]\nm.a.x = 3 # x\n",
			Key{"h", "m", "a"}, Key{"h", "n"},
			"[[h]]\n# m\nm = {}\n\n[h.n]\nx = 1\n\n[h.n.s]\ny = 2\n\n[[h]]\nn.x = 3 # x\n"},
		{"an array of tables into an inline table", "n = {}\n# first\n[[r]]\nx = 1\n[r.s]\ny = 2\n[[r.l]]\n[q]\n# second\n[[r]] # two\nz = 3\n",
			Key{"r"}, Key{"n", "r"},
			"# first\n# second\n# two\nn = { r = [{ x = 1, s.y = 2, l = [{}] }, { z = 3 }] }\n[q]\n"},
		{"an empty table into an inline table over lines", "n = {\n  a = 1,\n}\n[old]\n",
			Key{"old"}, Key{"n", "t"},
			"n = {\n  a = 1,\n  t = {},\n}\n"},
		{"in every table of an array", "[[hosts]]\n# first\naddr = \"a\" # a\nport = 1\n\n[[hosts]]\nport = 2\n\n[[ hosts ]]\naddr = \"c\"\n",
			Key{"hosts", "addr"}, Key{"hosts", "name"},
			"[[hosts]]\n# first\nname = \"a\" # a\nport = 1\n\n[[hosts]]\nport = 2\n\n[[ hosts ]]\nname = \"c\"\n"},
		{"a table in every table of an array", "[[hosts]]\n[hosts.net]\nx = 1\n[[hosts.net.r]]\n[[hosts]]\nnet.x = 2\n[[hosts]]\nnet = { x = 3 }\n",
			Key{"hosts", "net"}, Key{"hosts", "lan"},
			"[[hosts]]\n[hosts.lan]\nx = 1\n[[hosts.lan.r]]\n[[hosts]]\nlan.x = 2\n[[hosts]]\nlan = { x = 3 }\n"},
		{"to another table of each table of an array", "[[hosts]]\naddr = \"a\" # a\n[hosts.net]\nx = 1\n\n# second\n[[hosts]]\n# b's\naddr = \"b\"\n\n[[hosts]]\nport = 3\n[other]\nk = 1\n",
			Key{"hosts", "addr"}, Key{"hosts", "net", "addr"},
			"[[hosts]]\n[hosts.net]\nx = 1\naddr = \"a\" # a\n\n# second\n[[hosts]]\n\n[hosts.net]\n# b's\naddr = \"b\"\n\n[[hosts]]\nport = 3\n[other]\nk = 1\n"},
		{"into an inline table of each table of an array", "[[hosts]]\naddr = \"a\" # a\nnet = { x = 1 }\n[[hosts]]\nnet = {}\n# b\naddr = \"b\"\n",
			Key{"hosts", "addr"}, Key{"hosts", "net", "addr"},
			"[[hosts]]\n# a\nnet = { x = 1, addr = \"a\" }\n[[hosts]]\n# b\nnet = { addr = \"b\" }\n"},
		{"under an array in an array", "[[a]]\n[[a.b]]\nk = 1\n[[a.b]]\nk = 2\n[[a]]\n[[a.b]]\nj = 3\n[[a.b]]\nk = 4\n",
			Key{"a", "b", "k"}, Key{"a", "b", "n"},
			"[[a]]\n[[a.b]]\nn = 1\n[[a.b]]\nn = 2\n[[a]]\n[[a.b]]\nj = 3\n[[a.b]]\nn = 4\n"},
		{"in every table of an array written inline", "hosts = [{ addr = \"a\", port = 1 }, { port = 2 }, [{ addr = \"c\" }], 3] # h\n",
			Key{"hosts", "addr"}, Key{"hosts", "name"},
			"hosts = [{ name = \"a\", port = 1 }, { port = 2 }, [{ name = \"c\" }], 3] # h\n"},
		{"to another table of each table of an array written inline", "hosts = [\n  # first\n  { addr = \"a\", net = { x = 1 } }, # one\n  { net.x = 2,\n    # b's\n    addr = \"b\", # b\n  },\n  { addr = \"c\" },\n]\n",
			Key{"hosts", "addr"}, Key{"hosts", "net", "addr"},
			"hosts = [\n  # first\n  { net = { x = 1, addr = \"a\" } }, # one\n  { net.x = 2,\n    # b's\n    net.addr = \"b\", # b\n  },\n  { net.addr = \"c\" },\n]\n"},
		{"out of a table of each table of an array written inline", "m = { l = [{ a.b = 1 }, { a.b = 2, a.c = 3 }, { a = { b = 4 } }] }\n",
			Key{"m", "l", "a", "b"}, Key{"m", "l", "b"},
			"m = { l = [{ b = 1 }, { b = 2, a.c = 3 }, { a = {}, b = 4 }] }\n"},
	} {
		d, err := ParseDocument([]byte(c.doc))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if ok, err := d.Rename(c.from, c.to); !ok || err != nil {
			t.Fatalf("%s: renamed %t, %v", c.name, ok, err)
		}
		if got := string(d.Bytes()); got != c.want {
			t.Errorf("%s:\n%s\nwant:\n%s", c.name, got, c.want)
		}
	}
}

// TestRenameRefusesWhatItCannotName: a name the document holds or cannot hold, in a
// table of an array too, a key under an array the other is not under, a key under
// the other and a key toml cannot write are refused, the faulty keys whatever the
// document sets; a key no table sets renames nothing. The document stays as it was.
func TestRenameRefusesWhatItCannotName(t *testing.T) {
	doc := "x = 1\nm = { a = [{ c = 1 }] }\n[t]\nk = 1\n[t.sub]\n[[arr]]\nn = 1\n[[arr]]\nm = 2\nl = [{ p = 1 }]\n"
	d, err := ParseDocument([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		from, to Key
		want     string
	}{
		{Key{"x"}, nil, "two keys are needed"},
		{nil, Key{"x"}, "two keys are needed"},
		{Key{"none"}, Key{"a", "7"}, `key a."7": numeric keys are forbidden: "7"`},
		{Key{"none"}, Key{"a\xff"}, "key \"a\uFFFD\": invalid UTF-8 key"},
		{Key{"t"}, Key{"t", "k", "deeper"}, "key t.k.deeper is under key t"},
		{Key{"t", "k"}, Key{"t"}, "key t.k is under key t"},
		{Key{"x"}, Key{"x"}, "key x is under key x"},
		{Key{"x"}, Key{"t", "k"}, "key t.k is already set"},
		{Key{"x"}, Key{"t", "sub"}, "key t.sub is already set"},
		{Key{"t"}, Key{"x", "y"}, "key x.y is inside the value of x"},
		{Key{"x"}, Key{"m", "a", "b"}, "key m.a.b is inside the value of m.a"},
		{Key{"t"}, Key{"arr", "new"}, "key arr.new is under the array of tables arr"},
		{Key{"arr", "n"}, Key{"n"}, "key arr.n is under the array of tables arr"},
		{Key{"m", "a", "c"}, Key{"c"}, "key m.a.c is under the array m.a"},
		{Key{"arr", "n"}, Key{"arr", "m"}, "key arr.m is already set"},
		{Key{"arr", "n"}, Key{"arr", "l", "p"}, "key arr.l.p is already set"},
		{Key{"arr", "l", "p"}, Key{"arr", "m", "p"}, "key arr.m.p is inside the value of arr.m"},
		{Key{"none"}, Key{"new"}, ""},
		{Key{"arr", "none"}, Key{"new"}, ""},
		{Key{"m", "a", "b"}, Key{"new"}, ""},
	} {
		ok, err := d.Rename(c.from, c.to)
		if got := fmt.Sprint(err); ok || got != cmp.Or(c.want, "<nil>") {
			t.Errorf("%s to %s: renamed %t, %s, want %s", c.from, c.to, ok, got, cmp.Or(c.want, "<nil>"))
		}
	}
	// a tree its caller changed hides a value from the checks: the move it stops is undone
	delete(d.Tree(), "x")
	delete(d.Tree()["m"].(map[string]any), "a")
	for _, to := range []Key{{"x", "y"}, {"m", "a", "b"}} {
		if ok, err := d.Rename(Key{"t", "k"}, to); ok || err == nil {
			t.Errorf("a key moved to %s, inside a value that is no table: %t, %v", to, ok, err)
		}
	}
	if string(d.Bytes()) != doc {
		t.Fatalf("a refused rename changed the document:\n%s", d.Bytes())
	}
}

// FuzzDocument: ParseDocument takes what Parse takes, in its words, and keeps the
// bytes. A key deleted is gone, a set that is taken reads as set, inside a value
// too, and a value set to what it reads changes no byte; lines stay but where an
// inline table held the key. A fill keeps each value, a path has a line where the
// tree holds it, and a rename reads as its rule says, loses no comment, comes back.
func FuzzDocument(f *testing.F) {
	for _, s := range []string{
		settingsDoc,
		"a = 1\n[t]\nk = [1,\n2] # c\n[[r]]\nx = 1\n[[r]]\nx = 2\n",
		"t.a.b = { c = 1 }\n# end",
		"\"q.k\" = 1\r\n[\"x y\".z]\r\nv = \"#\"\r\n",
		"# file\n\n# a\n[a]\nx = 1 # x\n# end a\n\n\n# b\n\n[b]\ny = [\n# in\n1,\n]\n\n# foot\n",
		"A={}",
		"m = { a.b = 1, a.c = [ { d = 1 }, 2 ], e = { } } # m\nl = [\n  1, # one\n  { k = [] }\n  , 3 ]\n",
		"[[r]]\nm = { a = 1 }\n[r.s]\nx = 1\n[[r.t]]\ny = 1\n[o]\n[[r]]\nm.a = 2\n# end\n",
		"# a\na.b = 1 # b\n\n[p]\n# c\na.c = [\n  2, # two\n]\nq = { a.d = 3, \"e f\" = { g = 0x4 } }\n[p.a.h]\ni = 5\n\n# end\n",
		"\ufeff\ufeffa = 1\n",
		"m={b=1#\n,a=[{d=1}]}",
		"n = { a = 1 } # n\n\n# old\n[old] # h\nx = 0x1 # x\n[old.sub]\ny = 2\n[[old.r]]\nz = 3\n[old.none]\n# end\n",
		"[[h]]\n# a\naddr = \"a\" # a\n[h.net]\nx = 1\n\n[[h]]\nnet = { x = 2 }\naddr = \"b\"\nl = [{ addr = 1, p.q = 2 }, [{ p = { q = 3 } }]]\n",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		d, err := ParseDocument(data)
		if _, perr := NewParser(data).Parse(); fmt.Sprint(err) != fmt.Sprint(perr) {
			t.Fatalf("ParseDocument says %v where Parse says %v", err, perr)
		}
		if err != nil {
			return
		}
		if data = bytes.TrimPrefix(data, bom); string(d.Bytes()) != string(data) {
			t.Fatal("a parsed document changed its bytes")
		}
		tree, _ := NewParser(data).Parse() // the edits below must not read one a test changed
		for _, s := range d.stmts {
			c, _ := ParseDocument(data)
			ok, err := c.Delete(s.path())
			if err != nil {
				continue
			}
			if !ok {
				t.Fatalf("delete of %s, which the document sets, removed nothing", s.path())
			}
			if has(c.Tree(), s.path()) {
				t.Fatalf("%s still set after its delete:\n%s", s.path(), c.Bytes())
			}
			if len(c.Bytes()) >= len(data) {
				t.Fatalf("delete of %s did not shorten the document", s.path())
			}
			inline := slices.ContainsFunc(d.stmts, func(o statement) bool {
				return !o.header && len(o.path()) < len(s.path()) && s.path().under(o.path())
			})
			if !inline && !keptLines(c.Bytes(), data) {
				t.Fatalf("delete of %s left lines the document did not have:\n%s", s.path(), c.Bytes())
			}
		}
		for _, s := range d.stmts {
			for _, k := range []Key{s.path(), append(s.path()[:len(s.path())-1:len(s.path())-1], "added")} {
				c, _ := ParseDocument(data)
				added := value(c.Tree(), k) == nil
				err := c.Set(k, int64(7))
				if err == nil && value(c.Tree(), k) != int64(7) {
					t.Fatalf("set %s took but reads %v:\n%s", k, value(c.Tree(), k), c.Bytes())
				}
				if err == nil && added && !keptLines(data, c.Bytes()) {
					t.Fatalf("set of new %s lost a line:\n%s", k, c.Bytes())
				}
			}
		}
		// the first few keys and values: each edit below parses the document again
		for _, name := range slices.Sorted(maps.Keys(tree))[:min(len(tree), 16)] {
			v := tree[name]
			c, _ := ParseDocument(data)
			if err := c.Set(Key{name}, v); err == nil && string(c.Bytes()) != string(data) {
				t.Fatalf("set of %s to what it reads changed the document:\n%s", name, c.Bytes())
			}
			if a, ok := v.([]map[string]any); ok && len(a) > 1 {
				if err := c.Set(Key{name}, a[1:]); err != nil || !same(c.Tree()[name], a[1:]) {
					t.Fatalf("set of %s less its first table, %v, reads %v:\n%s", name, err, c.Tree()[name], c.Bytes())
				}
				for other, w := range tree {
					if other != name && !same(c.Tree()[other], w) {
						t.Fatalf("set of %s less its first table moved %s:\n%s", name, other, c.Bytes())
					}
				}
			}
		}
		for i, s := range d.stmts[:min(len(d.stmts), 16)] {
			k := s.path()
			if s.header || !d.inline(s) || slices.ContainsFunc(d.stmts[:i], func(o statement) bool { return o.header && o.array && k.under(o.key) }) {
				continue
			}
			held, _ := lookup(tree, k)
			// edit sets k, or deletes it for a nil value, and holds the result to want
			edit := func(what string, k Key, v, want any) {
				c, _ := ParseDocument(data)
				var err error
				if v == nil {
					err = del(c, k)
				} else {
					err = c.Set(k, v)
				}
				root, ok := with(tree, s.path(), want)
				if err != nil || !ok || !same(c.Tree(), root) {
					t.Fatalf("%s %s, %v, reads otherwise:\n%s", what, k, err, c.Bytes())
				}
				if again, _ := ParseDocument(c.Bytes()); string(again.Bytes()) != string(c.Bytes()) {
					t.Fatalf("%s %s left a document that does not parse to itself", what, k)
				}
			}
			switch v := held.(type) {
			case []any:
				edit("append to", k, append(slices.Clone(v), int64(7)), append(slices.Clone(v), int64(7)))
				edit("prepend to", k, append([]any{int64(7)}, v...), append([]any{int64(7)}, v...))
				if len(v) > 0 {
					edit("drop the first of", k, v[1:], v[1:])
					edit("drop the last of", k, v[:len(v)-1], v[:len(v)-1])
					edit("change the last of", k, append(slices.Clone(v[:len(v)-1]), int64(7)), append(slices.Clone(v[:len(v)-1]), int64(7)))
				}
			case map[string]any:
				more, _ := with(v, Key{"added", "deep"}, int64(7))
				edit("set inside", append(slices.Clip(k), "added", "deep"), int64(7), more)
				for _, name := range slices.Sorted(maps.Keys(v))[:min(len(v), 4)] {
					less, _ := without(v, Key{name})
					edit("delete inside", append(slices.Clip(k), name), nil, less)
					other, _ := with(v, Key{name}, int64(7))
					edit("set inside", append(slices.Clip(k), name), int64(7), other)
				}
			}
		}
		for _, pair := range [][2]string{{string(data), string(data)}, {string(data), settingsDoc}, {settingsDoc, string(data)}, {"", string(data)}} {
			c, _ := ParseDocument([]byte(pair[0]))
			s, _ := ParseDocument([]byte(pair[1]))
			stmts, was := c.stmts, c.Tree()
			added, err := c.Fill(s)
			if err != nil {
				t.Fatalf("fill of %q from %q: %v", pair[0], pair[1], err)
			}
			// an inline table that gained a key is written again, on its line
			gained := func(k Key) bool {
				return slices.ContainsFunc(added, func(a Key) bool { return len(a) > len(k) && a.under(k) })
			}
			if !slices.ContainsFunc(stmts, func(st statement) bool { return !st.header && gained(st.path()) }) && !keptLines([]byte(pair[0]), c.Bytes()) {
				t.Fatalf("fill of %q lost a line:\n%s", pair[0], c.Bytes())
			}
			for _, st := range stmts {
				if k := st.path(); !st.header && !gained(k) && !reflect.DeepEqual(value(c.Tree(), k), value(was, k)) {
					t.Fatalf("fill of %q moved %s:\n%s", pair[0], k, c.Bytes())
				}
			}
			if pair[0] == pair[1] && len(added) > 0 {
				t.Fatalf("fill from itself added %v", added)
			}
			for _, k := range added {
				if !reflect.DeepEqual(value(c.Tree(), k), value(s.Tree(), k)) {
					t.Fatalf("filled %s reads %v, not %v:\n%s", k, value(c.Tree(), k), value(s.Tree(), k), c.Bytes())
				}
			}
		}
		lf := strings.NewReplacer("\r\n", "\n") // an edit leaves no CRLF
		text := strings.Split(string(data), "\n")
		paths := treePaths(tree, nil, nil)
		for _, p := range paths[:min(len(paths), 64)] {
			v, _ := reached(tree, p)
			if n := Line(data, p...); n < 1 || n > len(text) || !lineWrites(text[n-1], p[len(p)-1], v) {
				t.Fatalf("%v, which the document sets, is on line %d", p, n)
			}
			for _, step := range []any{"added", 0, -1, 1 << 20, 1.5} {
				q := append(slices.Clip(p), step)
				if _, held := reached(tree, q); held != (Line(data, q...) > 0) {
					t.Fatalf("%v is on line %d, and the tree holding it is %t", q, Line(data, q...), held)
				}
			}
		}
		// a few keys, each to a few names: every rename parses the document again
		keys := reachedKeys(tree, nil, nil)
		few := func(n int) []Key {
			var out []Key
			for i := 0; i < len(keys); i += max(len(keys)/n, 1) {
				out = append(out, keys[i])
			}
			return out
		}
		for _, from := range few(6) {
			last := from[len(from)-1:]
			names := []Key{slices.Concat(from[:len(from)-1], Key{"renamed"}), slices.Concat(Key{"moved", "to"}, last), append(slices.Clip(from), "under")}
			for _, other := range few(4) {
				names = append(names, other, slices.Concat(other[:len(other)-1], Key{"beside"}), append(slices.Clip(other), "into"))
			}
			for _, to := range names {
				c, _ := ParseDocument(data)
				want, free := renamedTree(tree, from, to) // the tree as a rename leaves it, where it has a way to
				if reaches(tree, to) || to.under(from) || from.under(to) {
					free = false
				}
				inline := func(d *Document, k Key) bool { // a value written inline holds k
					return slices.ContainsFunc(d.stmts, func(o statement) bool { return !o.header && len(o.path()) < len(k) && k.under(o.path()) })
				}
				ok, err := c.Rename(from, to)
				if err != nil || !ok {
					if string(c.Bytes()) != string(data) {
						t.Fatalf("rename of %s to %s, %v, changed the document:\n%s", from, to, err, c.Bytes())
					}
					if err == nil || free {
						t.Fatalf("rename of %s to %s, which the document can hold: %t, %v", from, to, ok, err)
					}
					continue
				}
				if !free || !same(pruned(c.Tree()), pruned(want)) {
					t.Fatalf("rename of %s to %s reads otherwise:\n%s", from, to, c.Bytes())
				}
				if len(from) == len(to) && slices.Equal(from[:len(from)-1], to[:len(to)-1]) {
					path := make([]any, len(from))
					for i, k := range from {
						path[i] = k
					}
					now := strings.Split(lf.Replace(string(c.Bytes())), "\n")
					n, at := 0, false // the lines written again, the one Line gives among them
					for i, l := range strings.Split(lf.Replace(string(data)), "\n") {
						if len(now) != len(text) || now[i] != l && !(lineWrites(l, from[len(from)-1], nil) && lineWrites(now[i], to[len(to)-1], nil)) {
							t.Fatalf("rename of %s to %s, in its table, wrote more than the key:\n%s", from, to, c.Bytes())
						}
						if now[i] != l {
							n, at = n+1, at || i == Line(data, path...)-1
						}
					}
					v, plain := lookup(tree, from) // no array on its way: one key, on the line Line gives
					_, table := v.(map[string]any)
					if _, tables := v.([]map[string]any); plain && (!at || n > 1 && !table && !tables) {
						t.Fatalf("rename of %s to %s, in its table, wrote %d lines, that of %s among them is %t:\n%s", from, to, n, from, at, c.Bytes())
					}
				}
				if !slices.Equal(comments(c.Bytes()), comments(data)) {
					t.Fatalf("rename of %s to %s lost a comment:\n%s", from, to, c.Bytes())
				}
				was, now := owned(d), owned(c)
				for _, st := range d.stmts {
					k := st.path()
					if k.under(from) {
						k = slices.Concat(to, k[len(from):])
					}
					// a key gone into an inline table has its comments above the table's statement,
					// and one that a table of an array wrote inline has left it for a statement
					if inline(c, k) || inline(d, st.path()) || !st.header && len(k) < len(to) && to.under(k) {
						continue
					}
					held, kept := now[k.String()], true // in order: a table of an array may gain a header another has
					for _, own := range was[st.path().String()] {
						i := slices.Index(held, own)
						if kept = kept && i >= 0; kept {
							held = held[i+1:]
						}
					}
					if !kept {
						t.Fatalf("rename of %s to %s: the comments of %s are %q, were %q:\n%s", from, to, k, now[k.String()], was[st.path().String()], c.Bytes())
					}
				}
				if ok, err := c.Rename(to, from); !ok || err != nil || !same(pruned(c.Tree()), pruned(tree)) || !slices.Equal(comments(c.Bytes()), comments(data)) {
					t.Fatalf("rename of %s to %s and back, %t, %v, reads otherwise:\n%s", from, to, ok, err, c.Bytes())
				}
			}
		}
		// a tree its caller changed misleads a rename, which then parses or changes no byte
		for _, name := range slices.Sorted(maps.Keys(tree))[:min(len(tree), 3)] {
			for _, from := range few(2) {
				c, _ := ParseDocument(data)
				switch v := c.Tree()[name].(type) {
				case []map[string]any:
					c.Tree()[name] = v[1:]
				case map[string]any:
					c.Tree()[name] = int64(7)
				default:
					delete(c.Tree(), name)
				}
				for _, to := range []Key{{name, "into"}, slices.Concat(from[:len(from)-1], Key{"renamed"})} {
					before := string(c.Bytes())
					ok, _ := c.Rename(from, to)
					if again, err := ParseDocument(c.Bytes()); err != nil || !ok && string(c.Bytes()) != before || string(again.Bytes()) != string(c.Bytes()) {
						t.Fatalf("rename of %s to %s, %s changed in the tree, %t, left what does not parse or changed it: %v\n%s", from, to, name, ok, err, c.Bytes())
					}
				}
			}
		}
	})
}

// treePaths adds the path of every value under v, a step a key or an index, each
// table's keys in order
func treePaths(v any, at []any, out [][]any) [][]any {
	if len(at) > 0 {
		out = append(out, at)
	}
	switch x := v.(type) {
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(x)) {
			out = treePaths(x[k], append(slices.Clip(at), k), out)
		}
	case []map[string]any:
		for i, e := range x {
			out = treePaths(e, append(slices.Clip(at), i), out)
		}
	case []any:
		for i, e := range x {
			out = treePaths(e, append(slices.Clip(at), i), out)
		}
	}
	return out
}

// reached is what path holds under v: a string the key of a table, an int the
// index of an array
func reached(v any, path []any) (any, bool) {
	for _, step := range path {
		k, key := step.(string)
		i, index := step.(int)
		a, array := elements(v)
		m, table := v.(map[string]any)
		switch {
		case key && table && m[k] != nil:
			v = m[k]
		case index && array && i >= 0 && i < len(a):
			v = a[i]
		default:
			return nil, false
		}
	}
	return v, true
}

// lineWrites reports a line holds a key as a token that reads as it, or for an
// index what the element v starts with
func lineWrites(line string, step, v any) bool {
	lx := NewLexer([]byte(line))
	for tok := lx.NextToken(); tok.Type != TokenEOF && tok.Type != TokenError; tok = lx.NextToken() {
		starts := tok.Type == TokenInteger
		switch x := v.(type) {
		case map[string]any:
			starts = tok.Type == TokenLBrace || tok.Type == TokenLBracket
		case []any:
			starts = tok.Type == TokenLBracket
		case string:
			starts = tok.Type == TokenString && tok.Literal == x
		case bool:
			starts = tok.Type == TokenBool
		case float64:
			starts = tok.Type == TokenFloat
		}
		if k, key := step.(string); key && tok.Literal == k && (tok.Type == TokenIdent || tok.Type == TokenString) || !key && starts {
			return true
		}
	}
	return false
}

// reachedKeys adds every key reached through tables and the tables of arrays, with
// no index, each once, a table's before those under it
func reachedKeys(v any, at Key, out []Key) []Key {
	if list, ok := elements(v); ok {
		for _, e := range list {
			out = reachedKeys(e, at, out)
		}
	}
	m, _ := v.(map[string]any)
	for _, k := range slices.Sorted(maps.Keys(m)) {
		key := append(slices.Clip(at), k)
		if !slices.ContainsFunc(out, func(o Key) bool { return slices.Equal(o, key) }) {
			out = append(out, key)
		}
		out = reachedKeys(m[k], key, out)
	}
	return out
}

// renamedTree is v with from named to by Rename's rule on values: in each table of
// an array on from's way, to under that array too; false where the rule refuses,
// for a name a table sets or cannot hold, or one out of an array a table sets from in
func renamedTree(v any, from, to Key) (any, bool) {
	if list, ok := elements(v); ok {
		out := make([]any, len(list))
		for i, e := range list {
			if out[i], ok = renamedTree(e, from, to); !ok {
				return nil, false
			}
		}
		return out, true
	}
	t, ok := v.(map[string]any)
	if _, set := lookup(v, to); set || !ok {
		return v, !set
	}
	var cur any = t
	for k := range from {
		if _, array := elements(cur); array {
			if len(to) <= k || !slices.Equal(to[:k], from[:k]) {
				return v, !reaches(cur, from[k:])
			}
			list, ok := renamedTree(cur, from[k:], to[k:])
			if !ok {
				return nil, false
			}
			return with(t, from[:k], list)
		}
		m, _ := cur.(map[string]any)
		if cur = m[from[k]]; cur == nil {
			return v, true
		}
	}
	less, _ := without(t, from)
	return with(less, to, cur)
}

// pruned is v less each table under it that holds nothing: what a key that left
// its table may leave of it
func pruned(v any) any {
	if list, ok := elements(v); ok {
		out := make([]any, len(list))
		for i, e := range list {
			out[i] = pruned(e)
		}
		return out
	}
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	out := make(map[string]any, len(m))
	for k, e := range m {
		if sub, table := pruned(e).(map[string]any); !table || len(sub) > 0 {
			out[k] = pruned(e)
		}
	}
	return out
}

// owned is, by its path, each statement's own comments: the lines above it and
// the comment that ends it
func owned(d *Document) map[string][]string {
	out := map[string][]string{}
	for _, s := range d.stmts {
		lx, note := Lexer{input: d.data[:s.end], pos: s.start, line: 1}, ""
		if !s.header {
			lx.pos = s.value[1]
		}
		for tok := lx.NextToken(); tok.Type != TokenEOF; tok = lx.NextToken() {
			if tok.Type == TokenComment {
				note = tok.Literal
			}
		}
		k := s.path().String()
		out[k] = append(out[k], strings.ReplaceAll(string(d.data[s.lead:s.start]), "\r\n", "\n")+"#"+note)
	}
	return out
}

func has(tree map[string]any, k Key) bool { return value(tree, k) != nil }

// keptLines reports every line of part is a line of whole, in whole's order; a
// last line may gain its newline
func keptLines(part, whole []byte) bool {
	lf := strings.NewReplacer("\r\n", "\n") // an edit leaves no CRLF
	lines := strings.Split(lf.Replace(string(whole)), "\n")
	for _, l := range strings.Split(lf.Replace(string(part)), "\n") {
		for len(lines) > 0 && lines[0] != l {
			lines = lines[1:]
		}
		if len(lines) == 0 {
			return l == ""
		}
		lines = lines[1:]
	}
	return true
}

// value is what k holds in tree, in the last table of an array of tables
func value(tree map[string]any, k Key) any {
	var cur any = tree
	for _, s := range k {
		m, ok := cur.(map[string]any)
		if !ok {
			if a, ok := cur.([]map[string]any); ok && len(a) > 0 {
				m = a[len(a)-1]
			} else {
				return nil
			}
		}
		if cur, ok = m[s]; !ok {
			return nil
		}
	}
	return cur
}
