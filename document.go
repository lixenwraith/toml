package toml

import (
	"bytes"
	"cmp"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Key is a dotted key path, one segment per part: [a."b.c"] is Key{"a", "b.c"}
type Key []string

// String spells the key as a document writes it, quoting segments that need it
func (k Key) String() string {
	if len(k) == 1 && isBareKey(k[0]) {
		return k[0]
	}
	if !slices.ContainsFunc(k, func(s string) bool { return !isBareKey(s) }) {
		return strings.Join(k, ".") // one allocation, where the encoder takes three
	}
	var e encoder
	for i, s := range k {
		if i > 0 {
			e.buf.WriteByte('.')
		}
		if isBareKey(s) { // a key keyText refuses is never bare
			e.buf.WriteString(s)
		} else {
			e.string(s)
		}
	}
	return e.buf.String()
}

// under reports k is p or a key inside it
func (k Key) under(p Key) bool { return len(k) >= len(p) && slices.Equal(k[:len(p)], p) }

// Document is a parsed document that keeps its bytes. An edit rewrites only what it
// changes, a statement or the part of a value that reads otherwise, with the
// comments that belong to it, so blank lines, order, every other comment and the
// spelling of every other value stay as written, and the result is parsed again
// before it stands.
type Document struct {
	data  []byte
	tree  map[string]any
	stmts []statement
	units []unit
	pre   int // where the comments heading the file end, 0 when none
	foot  int // where those closing it start, -1 when none
}

// statement is a table header or a key and its value, as the lines it spans: from
// the start of its line through its newline, a comment after it on that line
// included. lead is where the comment lines right above it, which are its own,
// start. A key is its path relative to scope, the header it sits under.
type statement struct {
	start, end, lead int
	scope, key       Key
	header           bool
	array            bool   // an [[array]] header
	value            [2]int // a key's value bytes
}

// unit is a run of statements no blank line parts, from the first comment line
// that belongs to the run through the last, whole lines: stmts[first:last]
type unit struct {
	start, end  int
	first, last int
}

func (s statement) path() Key {
	if s.header {
		return s.key
	}
	return append(slices.Clip(s.scope), s.key...)
}

// pathIn is path written after buf, which a caller that only reads the key lends
// from its stack
func (s statement) pathIn(buf Key) Key {
	if s.header {
		return s.key
	}
	return append(append(buf, s.scope...), s.key...)
}

// ParseDocument parses data as Parse does and keeps it for editing, less a byte
// order mark that opens it; an edit writes a new slice, never into data
func ParseDocument(data []byte) (*Document, error) {
	text := bytes.TrimPrefix(data, bom)
	if bytes.HasPrefix(text, bom) { // the parser reads past one mark, and meets a second as Parse does
		text = data
	}
	return readDocument(text)
}

// readDocument parses data into a Document, its statements kept as the parser
// passes them, then laid out
func readDocument(data []byte) (*Document, error) {
	d := &Document{data: data, foot: -1}
	p := NewParser(data)
	p.doc = d
	tree, err := p.Parse()
	if err != nil {
		return nil, err
	}
	d.tree = tree
	if cap(d.stmts) > 2*len(d.stmts)+64 { // room kept for lines that were comments
		d.stmts = slices.Clone(d.stmts)
	}
	d.layout()
	return d, nil
}

// group is comment lines no blank line parts, with the blank lines between
// it and what is above it
type group struct{ start, end, gap int }

// layout turns each statement the parser kept, the span of its tokens, into its
// whole lines under its header, gathers the units, and gives each comment group
// to the side fewer blank lines part it from, below on a tie: it splits the
// groups between two statements at the widest run of blank lines around them,
// the first of equals. The file's start counts as none and its end as half of one.
func (d *Document) layout() {
	var (
		groups []group
		scope  Key
	)
	d.units = make([]unit, 0, len(d.stmts)/4+1) // a guess: a table of four keys a unit
	at := 0                                     // where the lines under the statement before start
	for i := 0; i <= len(d.stmts); i++ {
		to, last := len(d.data), i == len(d.stmts)
		if !last {
			s := &d.stmts[i]
			s.start = bytes.LastIndexByte(d.data[:s.start], '\n') + 1
			if nl := bytes.IndexByte(d.data[s.end:], '\n'); nl >= 0 {
				s.end += nl + 1
			} else {
				s.end = len(d.data)
			}
			if s.lead, to = s.start, s.start; s.header {
				scope = s.key
			} else {
				s.scope = scope
			}
		}
		var gap int // the blank lines right above the statement
		groups, gap = d.comments(groups[:0], at, to)
		n := len(groups)
		split, widest := 0, -1
		for k := 0; k <= n; k++ {
			w := 1 // the file's end
			switch {
			case k == 0 && i == 0:
				w = 0
			case k < n:
				w = 2 * groups[k].gap
			case !last:
				w = 2 * gap
			}
			if w > widest {
				split, widest = k, w
			}
		}
		switch {
		case split == 0:
		case i == 0:
			d.pre = groups[split-1].end
		default:
			d.units[len(d.units)-1].end = groups[split-1].end
		}
		if last {
			if split < n {
				d.foot = groups[split].start
			}
			break
		}
		s := &d.stmts[i]
		if i == 0 || widest > 0 { // a blank line since the statement before
			d.units = append(d.units, unit{start: s.start, first: i})
		}
		u := &d.units[len(d.units)-1]
		u.end, u.last, at = s.end, i+1, s.end
		if split < n {
			if u.start = min(u.start, groups[split].start); gap == 0 {
				s.lead = groups[n-1].start
			}
		}
	}
}

// comments adds the comment groups of data[from:to], whole lines each blank or a
// comment, to groups, and counts the blank lines under the last
func (d *Document) comments(groups []group, from, to int) ([]group, int) {
	blank := 0
	for from < to {
		end := to
		if nl := bytes.IndexByte(d.data[from:to], '\n'); nl >= 0 {
			end = from + nl + 1
		}
		line := d.data[from:end]
		if from == 0 {
			line = bytes.TrimPrefix(line, bom)
		}
		line = bytes.TrimLeft(line, " \t")
		switch n := len(groups); {
		case len(line) == 0: // blanks that end the file are no line
		case line[0] != '#':
			blank++
		case n > 0 && blank == 0:
			groups[n-1].end = end
		default:
			groups, blank = append(groups, group{from, end, blank}), 0
		}
		from = end
	}
	return groups, blank
}

// Bytes is the document as it now reads; the caller must not change it
func (d *Document) Bytes() []byte { return d.data }

// Tree is the document's values as Parse returns them, which Decode reads
func (d *Document) Tree() map[string]any { return d.tree }

// Decode stores the document's values in v as Decode does
func (d *Document) Decode(v any) error { return Decode(d.tree, v) }

// Unmapped names the keys of the document that no field of v's type takes, as
// the function Unmapped does
func (d *Document) Unmapped(v any) []Key { return Unmapped(d.tree, v) }

// UnknownKeys is the error of a caller that refuses the keys Unmapped names
type UnknownKeys []Key

func (u UnknownKeys) Error() string {
	q := make([]string, len(u))
	for i, k := range u {
		q[i] = strconv.Quote(k.String())
	}
	if len(q) == 1 {
		return "unknown key " + q[0]
	}
	return "unknown keys " + strings.Join(q, ", ")
}

// Unmapped names the keys of data, a value Parse produced, that no field of v's
// type takes, as Decode, which ignores them, would match them; each once and
// sorted. A key under a map or interface destination is taken, and one under an
// array of tables is named without its index.
func Unmapped(data any, v any) []Key {
	seen := make(map[string]Key)
	unmapped(data, reflect.TypeOf(v), make(Key, 0, 16), seen, 0)
	out := make([]Key, 0, len(seen))
	for _, k := range seen {
		out = append(out, k)
	}
	slices.SortFunc(out, func(a, b Key) int { return slices.Compare(a, b) })
	return out
}

// unmapped walks data beside t. at is the path so far, one array the whole
// walk appends to, so a key is copied only when it is named.
func unmapped(data any, t reflect.Type, at Key, seen map[string]Key, depth int) {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil || depth > maxValueDepth {
		return
	}
	switch t.Kind() {
	case reflect.Struct:
		m, ok := data.(map[string]any)
		if !ok {
			return
		}
		fields := fieldsOf(t)
		for k, v := range m {
			key := append(at, k)
			i := len(fields) - 1
			for i >= 0 && fields[i].key != k {
				i--
			}
			if i >= 0 {
				unmapped(v, fields[i].typ, key, seen, depth+1)
			} else {
				seen[key.String()] = slices.Clone(key)
			}
		}
	case reflect.Map:
		if m, ok := data.(map[string]any); ok {
			for k, v := range m {
				unmapped(v, t.Elem(), append(at, k), seen, depth+1)
			}
		}
	case reflect.Slice, reflect.Array:
		switch s := data.(type) {
		case []any:
			for _, v := range s {
				unmapped(v, t.Elem(), at, seen, depth+1)
			}
		case []map[string]any:
			for _, v := range s {
				unmapped(v, t.Elem(), at, seen, depth+1)
			}
		}
	}
}

// Delete removes each of keys and every key under it, each statement setting one and
// each header naming one, in every table of an array of tables, with the comments that
// are theirs; a run of statements going whole takes its comments and one blank run
// beside it. A key inside an inline table goes from it, and from every table of an
// array it is reached through. It reports whether anything was removed.
func (d *Document) Delete(keys ...Key) (bool, error) {
	was := *d
	var named tables
	for _, k := range keys {
		named.at(spelled(k)).headed = true
	}
	gone := make([]bool, len(d.stmts))
	some := false
	for i, s := range d.stmts {
		gone[i] = named.headedOver(s.scope, s.key)
		some = some || gone[i]
	}
	if some {
		if err := d.drop(gone); err != nil {
			return false, err
		}
	}
	inside, err := d.dropInside(keys)
	if err != nil {
		*d = was
		return false, err
	}
	return some || inside, nil
}

// spelled is key as Delete tells keys apart, by their spelling: a byte that is
// no UTF-8 reads as U+FFFD, as Key.String writes it
func spelled(key Key) Key {
	if !slices.ContainsFunc(key, func(s string) bool { return !utf8.ValidString(s) }) {
		return key
	}
	out := make(Key, len(key))
	for i, s := range key {
		out[i] = string([]rune(s))
	}
	return out
}

// dropInside removes each of keys from each value written inline that holds it, and
// reports whether one did
func (d *Document) dropInside(keys []Key) (bool, error) {
	under := make(map[string][]Key) // by a path's spelling, the keys that lie inside it
	for _, k := range keys {
		for n := 1; n < len(k); n++ {
			under[k[:n].String()] = append(under[k[:n].String()], k)
		}
	}
	if len(under) == 0 {
		return false, nil
	}
	var out []byte
	at := 0
	for _, s := range d.stmts {
		if s.header || !d.inline(s) {
			continue
		}
		p := s.path()
		if len(under[p.String()]) == 0 {
			continue
		}
		old, err := d.valueOf(s)
		if err != nil {
			return false, err
		}
		next, some := old, false
		for _, k := range under[p.String()] {
			less, ok := without(next, k[len(p):])
			next, some = less, some || ok
		}
		if !some {
			continue
		}
		sh := d.shapeOf(s.value[0])
		text, err := d.rewrite(&sh, old, next)
		if err != nil {
			return false, err
		}
		out, at = append(append(out, d.data[at:sh.from]...), text...), sh.to
	}
	if at == 0 {
		return false, nil
	}
	return true, d.replace(append(out, d.data[at:]...))
}

// drop cuts the statements gone marks, each with the comments that are its own, a
// run going whole with its comments and one blank run beside it
func (d *Document) drop(gone []bool) error {
	var out []byte
	at := 0
	d.cuts(gone, func(from, to int) { out, at = append(out, d.data[at:from]...), to })
	return d.replace(append(out, d.data[at:]...))
}

// cuts gives cut, in order, the bytes drop takes for the statements gone marks
func (d *Document) cuts(gone []bool, cut func(from, to int)) {
	whole := func(u unit) bool { return !slices.Contains(gone[u.first:u.last], false) }
	for k := 0; k < len(d.units); k++ {
		u := d.units[k]
		if !whole(u) {
			for i := u.first; i < u.last; i++ {
				if gone[i] {
					cut(d.stmts[i].lead, d.stmts[i].end)
				}
			}
			continue
		}
		j := k
		for j+1 < len(d.units) && whole(d.units[j+1]) {
			j++
		}
		switch {
		case j+1 < len(d.units):
			cut(u.start, d.units[j+1].start)
		case d.foot >= 0:
			cut(u.start, d.foot)
		case k > 0:
			cut(d.units[k-1].end, len(d.data))
		default:
			cut(d.pre, len(d.data))
		}
		k = j
	}
}

// Comments gives, for each [[key]] header in the document's order, the lines above
// it that Delete(key) takes as that table's own: its comments as written, each run
// of blank lines among or under them cut to one, nil where it has none. Written
// under a blank line and above the table's header they are that table's again. A
// key that is not an array of tables written with headers gives nil.
func (d *Document) Comments(key Key) [][]byte {
	var out [][]byte
	k := 0
	for i, s := range d.stmts {
		if !s.header || !s.array || !slices.Equal(s.key, key) {
			continue
		}
		for d.units[k].last <= i {
			k++
		}
		// a run this header opens goes whole when its headers do: a key is under its header
		from := s.lead
		if u := d.units[k]; u.first == i && !slices.ContainsFunc(d.stmts[i:u.last], func(s statement) bool { return s.header && !s.key.under(key) }) {
			from = u.start
		}
		var own []byte
		for b, blank := d.data[from:s.start], false; len(b) > 0; {
			n := bytes.IndexByte(b, '\n') + 1
			if empty := len(bytes.TrimSpace(b[:n])) == 0; !empty || !blank {
				own = append(own, b[:n]...)
				blank = empty
			}
			b = b[n:]
		}
		out = append(out, own)
	}
	return out
}

// Line is the line on which the document writes what path names, as the
// function Line reads it from the document's bytes
func (d *Document) Line(path ...any) int { return Line(d.data, path...) }

// inline reports a key's value is an inline table or an array
func (d *Document) inline(s statement) bool {
	c := d.data[s.value[0]]
	return c == '{' || c == '['
}

// Set gives key the value v, written as Marshal writes one where it is new. What
// the document holds there and reads the same stays as written, down to a key of an
// inline table, an element of an array and a statement of a table or an array of
// tables under headers. A key it lacks goes where its table's keys are, or inside
// the inline table it is reached through; one under an array of tables fails.
func (d *Document) Set(key Key, v any) error {
	if len(key) == 0 || v == nil {
		return fmt.Errorf("a key and a value are needed")
	}
	text, err := spell(v)
	if err == nil {
		v, err = parsed(text)
	}
	if err != nil {
		return fmt.Errorf("key %s: %w", key, err)
	}
	was := *d
	if pl, _ := d.find(nil, key); pl.table || pl.tables {
		// tables under headers are read from the tree, which a caller may have changed
		err = d.replace(d.data)
	}
	if err == nil {
		err = d.set(nil, key, v)
	}
	if err != nil {
		*d = was
	}
	return err
}

// set gives key within w the value v, as Parse reads one
func (d *Document) set(w where, key Key, v any) error {
	pl, err := d.find(w, key)
	switch {
	case err != nil:
		return err
	case pl.stmt >= 0:
		return d.setValue(pl.stmt, key, v)
	case pl.tables:
		return d.setTables(w, key, v)
	case pl.table:
		return d.setTable(w, key, v)
	}
	text, err := spell(v)
	if err != nil {
		return fmt.Errorf("key %s: %w", key, err)
	}
	line := slices.Concat([]byte(key[len(pl.scope):].String()+" = "), text, []byte("\n"))
	return d.splice([]*insertion{{spot: pl.spot, lines: line}})
}

// setValue gives key, which the statement at i sets or holds inside its value, the
// value v: only the part that reads otherwise is written again
func (d *Document) setValue(i int, key Key, v any) error {
	s := d.stmts[i]
	p := s.path()
	old, err := d.valueOf(s)
	if err != nil {
		return err
	}
	if len(key) > len(p) {
		var ok bool
		if v, ok = with(old, key[len(p):], v); !ok {
			return fmt.Errorf("key %s is inside the value of %s", key, p)
		}
	}
	sh := d.shapeOf(s.value[0])
	text, err := d.rewrite(&sh, old, v)
	switch {
	case err != nil:
		return fmt.Errorf("key %s: %w", key, err)
	case bytes.Equal(text, d.data[sh.from:sh.to]):
		return nil
	}
	return d.replace(slices.Concat(d.data[:sh.from], text, d.data[sh.to:]))
}

// setTable gives the table key, written under headers or dotted keys, the keys of
// v: each is set in turn, and one v lacks is deleted
func (d *Document) setTable(w where, key Key, v any) error {
	now, ok := v.(map[string]any)
	old, _ := d.read(w, key)
	was, held := old.(map[string]any)
	if !ok || !held {
		return fmt.Errorf("key %s is a table", key)
	}
	for _, k := range slices.Sorted(maps.Keys(was)) {
		if _, keep := now[k]; keep {
			continue
		}
		_, lo, hi := d.span(w)
		gone, under := make([]bool, len(d.stmts)), append(slices.Clip(key), k)
		for i := lo; i < hi; i++ {
			var buf [8]string
			gone[i] = d.stmts[i].pathIn(buf[:0]).under(under)
		}
		if err := d.drop(gone); err != nil {
			return err
		}
	}
	names, err := order(now)
	if err != nil {
		return err
	}
	for _, k := range names {
		if err := d.set(w, append(slices.Clip(key), k), now[k]); err != nil {
			return err
		}
	}
	if _, held := d.read(w, key); held {
		return nil
	}
	return d.set(w, key, v) // its dotted keys all gone, it is written again, empty
}

// setTables gives the array of tables key, written with headers, the tables of v:
// one that reads the same keeps every byte, one changed has its keys set, one gone
// goes with the comments that are its own, and one new is written as Marshal
// writes a table, below the table before it
func (d *Document) setTables(w where, key Key, v any) error {
	old, _ := d.read(w, key)
	was, _ := elements(old)
	now, ok := elements(v)
	_, headed := old.([]map[string]any)
	if !headed || !ok || len(now) == 0 || slices.ContainsFunc(now, func(e any) bool { _, table := e.(map[string]any); return !table }) {
		return fmt.Errorf("key %s is an array of tables", key)
	}
	steps := align(was, now)
	at := func(n int) where { return append(slices.Clip(w), nth{key, n}) }
	for _, st := range slices.Backward(steps) { // last first, so an index names one table throughout
		if st.j >= 0 {
			continue
		}
		_, lo, hi := d.span(at(st.i))
		gone := make([]bool, len(d.stmts))
		for i := lo; i < hi; i++ {
			var buf [8]string
			gone[i] = d.stmts[i].pathIn(buf[:0]).under(key)
		}
		if err := d.drop(gone); err != nil {
			return err
		}
	}
	n := 0 // the tables kept so far, which is the next one's place among them
	for _, st := range steps {
		if st.i < 0 || st.j < 0 {
			continue
		}
		if !same(was[st.i], now[st.j]) {
			if err := d.setTable(at(n), key, now[st.j]); err != nil {
				return err
			}
		}
		n++
	}
	var ins []*insertion
	n = 0
	for k := 0; k < len(steps); k++ {
		if steps[k].i >= 0 {
			if steps[k].j >= 0 {
				n++
			}
			continue
		}
		var e encoder // the new tables up to the next one kept
		for ; k < len(steps) && (steps[k].i < 0 || steps[k].j < 0); k++ {
			if steps[k].i >= 0 {
				continue
			}
			e.header(key.String(), "[[", "]]")
			if err := e.table(reflect.ValueOf(now[steps[k].j]), key.String(), 0); err != nil {
				return fmt.Errorf("key %s: %w", key, err)
			}
		}
		k--
		ins = append(ins, &insertion{spot: d.beside(at(max(n-1, 0)), n == 0), lines: e.buf.Bytes()})
	}
	if len(ins) == 0 {
		return nil
	}
	return d.splice(ins)
}

// beside is the spot a new table goes in by the table of an array of tables w
// names: above it and the comments that are its own, or below its last statement
func (d *Document) beside(w where, above bool) spot {
	own, lo, hi := d.span(w)
	if above {
		return d.above(own)
	}
	last := own
	for i := lo; i < hi; i++ {
		var buf [8]string
		if d.stmts[i].pathIn(buf[:0]).under(w[len(w)-1].of) {
			last = i
		}
	}
	if sp, ok := d.after(last); ok {
		return sp
	}
	return d.apart(d.stmts[last].end)
}

// nth names a table of an array of tables written under headers, and where the
// tables an edit is narrowed to, outermost first
type (
	nth struct {
		of Key
		n  int
	}
	where []nth
)

// span is the statements w leaves an edit: all of them, or those from the header
// of the table it names, own, to the next header of that array
func (d *Document) span(w where) (own, lo, hi int) {
	own, lo, hi = -1, 0, len(d.stmts)
	for _, t := range w {
		n, end := 0, hi
		own = hi
		for i := lo; i < hi; i++ {
			if s := d.stmts[i]; !s.header || !s.array || !slices.Equal(s.key, t.of) {
				continue
			}
			if n == t.n {
				own = i
			} else if n > t.n {
				end = i
				break
			}
			n++
		}
		lo, hi = own, end
	}
	return own, lo, hi
}

// read is what key holds, each array of tables w names read at its table
func (d *Document) read(w where, key Key) (any, bool) {
	var cur any = d.tree
	for i, k := range key {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[k]; !ok {
			return nil, false
		}
		if len(w) > 0 && slices.Equal(w[0].of, key[:i+1]) {
			a, ok := cur.([]map[string]any)
			if !ok || w[0].n >= len(a) {
				return nil, false
			}
			cur, w = a[w[0].n], w[1:]
		}
	}
	return cur, true
}

// valueOf is what the value the statement sets reads as
func (d *Document) valueOf(s statement) (any, error) {
	return parsed(d.data[s.value[0]:s.value[1]])
}

// parsed is what Parse reads a value's text as
func parsed(text []byte) (any, error) {
	tree, err := NewParser(slices.Concat([]byte("v = "), text)).Parse()
	if err != nil {
		return nil, err
	}
	return tree["v"], nil
}

// spell is v as Marshal writes a value
func spell(v any) ([]byte, error) {
	var e encoder
	if err := e.value(reflect.ValueOf(v), 0); err != nil {
		return nil, err
	}
	return e.buf.Bytes(), nil
}

// order is a table's keys in the order Marshal writes them
func order(m map[string]any) ([]string, error) {
	fields, err := entries(reflect.ValueOf(m))
	if err != nil {
		return nil, err
	}
	names := make([]string, len(fields))
	for i, f := range fields {
		names[i] = f.name
	}
	return names, nil
}

// lookup is what key holds under the table v
func lookup(v any, key Key) (any, bool) {
	for _, k := range key {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		if v, ok = m[k]; !ok {
			return nil, false
		}
	}
	return v, true
}

// with is the table t holding v at key, copied down the path; false where the
// path meets a value that is not a table
func with(t any, key Key, v any) (any, bool) {
	m, ok := t.(map[string]any)
	if !ok {
		return nil, false
	}
	m = maps.Clone(m)
	if len(key) > 1 {
		sub, held := m[key[0]]
		if !held {
			sub = map[string]any{}
		}
		if v, ok = with(sub, key[1:], v); !ok {
			return nil, false
		}
	}
	m[key[0]] = v
	return m, true
}

// without is v less key, copied down the path: a table's key, or that key of every
// table of an array; false when v holds no such key
func without(v any, key Key) (any, bool) {
	switch x := v.(type) {
	case map[string]any:
		sub, ok := x[key[0]]
		if !ok {
			return v, false
		}
		m := maps.Clone(x)
		if len(key) == 1 {
			delete(m, key[0])
			return m, true
		}
		if sub, ok = without(sub, key[1:]); !ok {
			return v, false
		}
		m[key[0]] = sub
		return m, true
	case []any:
		out, some := slices.Clone(x), false
		for i, e := range x {
			if next, ok := without(e, key); ok {
				out[i], some = next, true
			}
		}
		return out, some
	}
	return v, false
}

// same reports two values Parse gives read alike: a float by its bits, an array of
// tables as the array of its tables
func same(a, b any) bool {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			if w, ok := y[k]; !ok || !same(v, w) {
				return false
			}
		}
		return true
	case float64:
		y, ok := b.(float64)
		return ok && math.Float64bits(x) == math.Float64bits(y)
	}
	x, array := elements(a)
	y, other := elements(b)
	if array || other {
		return array && other && slices.EqualFunc(x, y, same)
	}
	return a == b
}

// elements is an array's values, an array of tables' its tables
func elements(v any) ([]any, bool) {
	switch x := v.(type) {
	case []any:
		return x, true
	case []map[string]any:
		out := make([]any, len(x))
		for i, m := range x {
			out[i] = m
		}
		return out, true
	}
	return nil, false
}

// shape is a value as it is written: its bytes, and the parts of an array or an
// inline table. head ends what follows the opening bracket on its line, and the
// bytes from the last part's end to the closing bracket are the lines above that.
type shape struct {
	from, to, head int
	open           byte // [ or {, 0 for a scalar
	parts          []part
}

// part is an element of an array or a key of an inline table with the bytes that
// go where it goes: from lead, the lines above it or the blanks before it on its
// line, through end, the rest of its line where another line follows
type part struct {
	lead, from, to, end int
	comma               int // the comma after it, -1 for none
	key                 Key // an inline table's
	value               shape
}

// after is where what follows the part on its line starts: past its comma, or
// its value
func (p *part) after() int { return max(p.comma+1, p.to) }

// shapeOf reads the shape of the value written at from
func (d *Document) shapeOf(from int) shape {
	c := cursor{lx: Lexer{input: d.data, pos: from, line: 1, mode: lean}}
	c.next()
	return c.shape()
}

// shape reads the value at the cursor, leaving it past the value
func (c *cursor) shape() shape {
	s := shape{from: c.t.Pos, to: c.t.End, head: c.t.End}
	closer := TokenRBracket
	switch c.t.Type {
	case TokenLBracket:
		s.open = '['
	case TokenLBrace:
		s.open, closer = '{', TokenRBrace
	default:
		c.next()
		return s
	}
	if c.next(); c.t.Type == TokenComment {
		c.next()
	}
	if c.t.Type == TokenNewline {
		s.head = c.t.End
		c.next()
	}
	for at := s.head; ; {
		for c.t.Type == TokenNewline || c.t.Type == TokenComment {
			c.next()
		}
		if c.t.Type == closer {
			break
		}
		p := part{lead: at, from: c.t.Pos, comma: -1}
		if s.open == '{' {
			for p.key = append(p.key, c.t.Literal); ; p.key = append(p.key, c.t.Literal) {
				if c.next(); c.t.Type != TokenDot {
					break
				}
				c.next()
			}
			c.next() // past =
		}
		p.value = c.shape()
		p.to, p.end = p.value.to, p.value.to
		line := -1 // where the line the value ends on ends
		for ; c.t.Type == TokenNewline || c.t.Type == TokenComment; c.next() {
			if c.t.Type == TokenNewline && line < 0 {
				line = c.t.End
			}
		}
		switch {
		case c.t.Type == TokenComma:
			p.comma, p.end = c.t.Pos, c.t.End
			if c.next(); c.t.Type == TokenComment {
				c.next()
			}
			if c.t.Type == TokenNewline {
				p.end = c.t.End
				c.next()
			}
		case line >= 0:
			p.end = line
		}
		s.parts, at = append(s.parts, p), p.end
	}
	s.to = c.t.End
	c.next()
	return s
}

// rewrite is the value s written again to read v where it read old: what reads the
// same keeps its bytes, an inline table its other keys and an array its other
// elements, and the rest is written as Marshal writes a value
func (d *Document) rewrite(s *shape, old, v any) ([]byte, error) {
	if same(old, v) {
		return d.data[s.from:s.to], nil
	}
	switch now := v.(type) {
	case map[string]any:
		if was, ok := old.(map[string]any); ok && s.open == '{' {
			return d.retable(s, was, now)
		}
	case []any:
		if was, ok := old.([]any); ok && s.open == '[' && len(was) == len(s.parts) {
			return d.rearray(s, was, now)
		}
	}
	return spell(v)
}

// slot is a part of a container as it is written again: the part at i kept with
// its value now reading text, or gone; i is -1 for one added, text all of it
type slot struct {
	i    int
	gone bool
	text []byte
}

// retable is the inline table s written again to read as now: a key it sets keeps
// its place and what reads the same in it, one now lacks goes with the lines that
// are its own, and one only now has is added last
func (d *Document) retable(s *shape, was, now map[string]any) ([]byte, error) {
	var kept tables
	slots := make([]slot, len(s.parts))
	for i := range s.parts {
		p := &s.parts[i]
		v, ok := lookup(now, p.key)
		if slots[i] = (slot{i: i, gone: !ok}); !ok {
			continue
		}
		old, _ := lookup(was, p.key)
		text, err := d.rewrite(&p.value, old, v)
		if err != nil {
			return nil, err
		}
		slots[i].text, kept.at(p.key).headed = text, true
	}
	err := missing(&kept, nil, now, func(key Key, v any) error {
		text, err := spell(v)
		slots = append(slots, slot{i: -1, text: slices.Concat([]byte(key.String()+" = "), text)})
		return err
	})
	return d.emit(s, slots), err
}

// missing gives add each key of the table v that no part kept sets, in the order
// Marshal writes a table's keys; a table whose keys the parts set dotted is walked
func missing(kept *tables, at Key, v map[string]any, add func(Key, any) error) error {
	names, err := order(v)
	if err != nil {
		return err
	}
	for _, k := range names {
		key := append(slices.Clip(at), k)
		sub, table := v[k].(map[string]any)
		switch c := kept.sub[k]; {
		case c != nil && c.headed:
		case c != nil && table:
			err = missing(c, key, sub, add)
		default:
			err = add(key, v[k])
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// rearray is the array s written again to read as now: an element that reads the
// same keeps its bytes and the lines that are its own, one changed is written
// again in its place, and one gone takes its lines with it
func (d *Document) rearray(s *shape, was, now []any) ([]byte, error) {
	steps := align(was, now)
	slots := make([]slot, 0, len(steps))
	for _, st := range steps {
		sl := slot{i: st.i, gone: st.j < 0}
		var err error
		switch {
		case sl.gone:
		case st.i < 0:
			sl.text, err = spell(now[st.j])
		default:
			sl.text, err = d.rewrite(&s.parts[st.i].value, was[st.i], now[st.j])
		}
		if err != nil {
			return nil, err
		}
		slots = append(slots, sl)
	}
	return d.emit(s, slots), nil
}

// step pairs an element of an array as it was, at i, with one as it is to be, at
// j: -1 for one only the other has
type step struct{ i, j int }

// maxAlign bounds the elements align compares each with each
const maxAlign = 1 << 12

// align pairs the elements of was and now in order: those that read alike, then
// between them the tables that are kin, each by the longest run of them where
// the arrays are small, and what is left by its place
func align(was, now []any) []step {
	steps := make([]step, 0, max(len(was), len(now)))
	var pair func(i, a, j, b int, alike []func(x, y any) bool)
	pair = func(i, a, j, b int, alike []func(x, y any) bool) {
		if len(alike) == 0 {
			for ; i < a && j < b; i, j = i+1, j+1 {
				steps = append(steps, step{i, j})
			}
			for ; i < a; i++ {
				steps = append(steps, step{i, -1})
			}
			for ; j < b; j++ {
				steps = append(steps, step{-1, j})
			}
			return
		}
		is := alike[0]
		for ; i < a && j < b && is(was[i], now[j]); i, j = i+1, j+1 {
			steps = append(steps, step{i, j})
		}
		end := 0 // the pairs alike that close the run
		for a-end > i && b-end > j && is(was[a-end-1], now[b-end-1]) {
			end++
		}
		if x, y := was[i:a-end], now[j:b-end]; len(x) > 0 && len(y) > 0 && len(x)*len(y) <= maxAlign {
			w := len(y) + 1
			run := make([]int, (len(x)+1)*w) // the most pairs alike from each pair on
			for p := len(x) - 1; p >= 0; p-- {
				for q := len(y) - 1; q >= 0; q-- {
					if run[p*w+q] = max(run[(p+1)*w+q], run[p*w+q+1]); is(x[p], y[q]) {
						run[p*w+q] = run[(p+1)*w+q+1] + 1
					}
				}
			}
			for p, q, i0, j0 := 0, 0, i, j; p < len(x) && q < len(y); {
				switch {
				case is(x[p], y[q]):
					pair(i, i0+p, j, j0+q, alike[1:])
					steps = append(steps, step{i0 + p, j0 + q})
					i, j, p, q = i0+p+1, j0+q+1, p+1, q+1
				case run[(p+1)*w+q] >= run[p*w+q+1]:
					p++
				default:
					q++
				}
			}
		}
		pair(i, a-end, j, b-end, alike[1:])
		for ; end > 0; end-- {
			steps = append(steps, step{a - end, b - end})
		}
	}
	pair(0, len(was), 0, len(now), []func(x, y any) bool{same, kin})
	return steps
}

// kin reports two tables one of which was likely edited into the other: half the
// keys of the larger, or more, read the same in both
func kin(a, b any) bool {
	x, ok := a.(map[string]any)
	y, other := b.(map[string]any)
	if !ok || !other {
		return false
	}
	n := 0
	for k, v := range x {
		if w, ok := y[k]; ok && same(v, w) {
			n++
		}
	}
	return n > 0 && 2*n >= max(len(x), len(y))
}

// emit writes the container s with slots for its parts. A part keeps its lines;
// what shared a line with one gone takes its place there; one added stands as the
// part before it does, on a line of its own or beside it.
func (d *Document) emit(s *shape, slots []slot) []byte {
	n := len(s.parts)
	lead, post, own := make([][]byte, n), make([][]byte, n), make([]bool, n)
	lined := s.head > s.from+1 // the last part read ended its line, or the bracket did
	for i := range s.parts {
		p := &s.parts[i]
		lead[i], post[i] = d.data[p.lead:p.from], d.data[p.after():p.end]
		own[i], lined = lined && len(post[i]) > 0, len(post[i]) > 0
	}
	for _, sl := range slots {
		if i := sl.i; !sl.gone || i < 0 {
			continue
		} else if len(post[i]) == 0 && i+1 < n {
			lead[i+1] = lead[i]
		}
	}
	for k := len(slots) - 1; k >= 0; k-- {
		if i := slots[k].i; slots[k].gone && i > 0 && len(post[i]) > 0 && len(post[i-1]) == 0 {
			post[i-1] = post[i]
		}
	}
	tail := d.data[s.head : s.to-1]
	if n > 0 {
		tail = d.data[s.parts[n-1].end : s.to-1]
	}
	// lines says a part added goes on a line of its own, after indent
	var indent []byte
	lines := false
	model := func(lead []byte) { indent, lines = lead[bytes.LastIndexByte(lead, '\n')+1:], true }
	blank := len(bytes.TrimSpace(tail)) == 0
	if n == 0 && s.head > s.from+1 {
		if model(tail[:len(tail)-len(bytes.TrimLeft(tail, " \t"))]); blank {
			indent = slices.Concat(tail, []byte("\t"))
		}
	}
	type cell struct{ lead, body, post []byte }
	cells := make([]cell, 0, len(slots))
	for k, sl := range slots {
		if i := sl.i; i >= 0 {
			if lines = own[i]; lines {
				model(d.data[s.parts[i].lead:s.parts[i].from])
			}
			if p := &s.parts[i]; !sl.gone {
				body := slices.Concat(d.data[p.from:p.value.from], sl.text, d.data[p.to:max(p.comma, p.to)])
				cells = append(cells, cell{lead[i], body, post[i]})
			}
			continue
		}
		next := -1 // the part kept after one added first
		if len(cells) == 0 {
			for _, later := range slots[k:] {
				if later.i >= 0 && !later.gone {
					next = later.i
					break
				}
			}
		}
		if next >= 0 && own[next] {
			model(d.data[s.parts[next].lead:s.parts[next].from])
		}
		c := cell{body: sl.text}
		switch {
		case lines:
			c.lead, c.post = indent, []byte("\n")
		case len(cells) > 0: // it takes the rest of the line of the cell before it
			last := &cells[len(cells)-1]
			c.lead, c.post, last.post = []byte(" "), last.post, nil
		case next >= 0: // it takes the place of the part after it, which follows it
			c.lead, lead[next] = lead[next], []byte(" ")
		case s.open == '{':
			c.lead = []byte(" ")
		}
		cells = append(cells, c)
	}
	if n == 0 && !lines || len(cells) == 0 && blank && s.head == s.from+1 {
		if tail = nil; s.open == '{' && len(cells) > 0 {
			tail = []byte(" ")
		}
	}
	trailing := n > 0 && s.parts[n-1].comma >= 0
	out := slices.Clone(d.data[s.from:s.head])
	for k, c := range cells {
		out = append(append(out, c.lead...), c.body...)
		if k < len(cells)-1 || trailing {
			out = append(out, ',')
		}
		out = append(out, c.post...)
	}
	return append(append(out, tail...), d.data[s.to-1])
}

// spot is where lines the document lacks go: before the byte at, under head, a new
// table's header, and above foot; a key there is spelled from scope. A spot for a
// new table comes after any other at its byte.
type spot struct {
	at         int
	scope      Key
	head, foot string
	table      bool
}

// insertion is the lines an edit writes at a spot, each ending in a newline
type insertion struct {
	spot
	lines []byte
}

// place is where key stands for an edit: the statement that sets it or holds it
// inside its value, tables written under headers, or the spot one the document
// lacks goes in
type place struct {
	spot
	stmt          int  // -1 for none
	table, tables bool // key names a table, or an array of tables, under headers
}

// find is key's place among the statements of w
func (d *Document) find(w where, key Key) (place, error) {
	own, lo, hi := d.span(w)
	parent := key[:len(key)-1]
	pl := place{spot: spot{at: -1}, stmt: -1}
	last := -1 // the last statement of the table w names
	for i := lo; i < hi; i++ {
		s := d.stmts[i]
		var buf [8]string
		p := s.pathIn(buf[:0]) // read here alone: what outlives the statement is its own key
		if len(w) > 0 && p.under(w[len(w)-1].of) {
			last = i
		}
		switch {
		case s.header && s.array && i != own && key.under(p):
			if len(p) < len(key) {
				return pl, fmt.Errorf("key %s is under the array of tables %s", key, s.key)
			}
			pl.tables = true
		case !s.header && key.under(p):
			pl.stmt = i
			return pl, nil
		case p.under(key):
			pl.table = true
		case s.header && slices.Equal(p, parent):
			pl.at, pl.scope = s.end, s.key
		case !s.header && len(p) > len(parent) && p.under(parent) && parent.under(s.scope):
			if !slices.Equal(pl.scope, parent) || slices.Equal(s.scope, parent) {
				pl.at, pl.scope = s.end, s.scope
			}
		}
	}
	if pl.at < 0 {
		pl.spot = d.lacking(parent, last)
	}
	return pl, nil
}

// lacking is the spot for a key of the table parent, which no statement writes a key
// of: under a header of its own, below last, the last statement of the table of an
// array it is in, or where a new table goes; a root key above the first table
func (d *Document) lacking(parent Key, last int) spot {
	var sp spot
	switch {
	case last >= 0:
		var ok bool
		if sp, ok = d.after(last); !ok {
			sp = d.apart(d.stmts[last].end)
		}
	case len(parent) == 0 && len(d.units) > 0: // a blank line keeps the table's comments its own
		return spot{at: d.units[0].start, foot: "\n"}
	case len(parent) == 0:
		sp = d.newTable()
		sp.table = false
		return sp
	default:
		sp = d.newTable()
	}
	sp.scope, sp.head = parent, sp.head+"["+parent.String()+"]\n"
	return sp
}

// newTable is the spot a table the document lacks goes in: above the file's
// closing comments, else at its end, a blank line apart from what is beside it
func (d *Document) newTable() spot {
	if d.foot >= 0 {
		return spot{at: d.foot, foot: "\n", table: true}
	}
	return spot{at: len(d.data), head: "\n", table: true}
}

// apart is the spot a new table goes in at at, a line start: a blank line apart
// from the lines above and below unless one already is
func (d *Document) apart(at int) spot {
	sp := spot{at: at, table: true}
	if above := d.data[:max(at-1, 0)]; at > 0 && len(bytes.TrimSpace(d.data[bytes.LastIndexByte(above, '\n')+1:at])) > 0 {
		sp.head = "\n"
	}
	if line, _, _ := bytes.Cut(d.data[at:], []byte("\n")); len(bytes.TrimSpace(line)) > 0 {
		sp.foot = "\n"
	}
	return sp
}

// paths numbers key paths, a path by the number of the path it is under and
// its last part, the root 0: Fill holds what it knows of a key by that number,
// so no key is spelled to be found
type paths struct {
	ids   map[edge]int
	known []known
	read  bool // d's statements are numbered
}

type edge struct {
	under int
	part  string
}

// known is what Fill knows of a key. The statements of d are 1 more than their
// index, 0 for none: the last that sets the key, the first that heads it and the
// last under it. placed is where Fill puts the key, last the key src set last in it.
type known struct {
	key, header, under int
	placed             *insertion
	last               int
}

// step is the number of the key part under the key numbered under
func (ix *paths) step(under int, part string) int {
	e := edge{under, part}
	n := ix.ids[e]
	if n == 0 {
		n = len(ix.known)
		ix.ids[e], ix.known = n, append(ix.known, known{})
	}
	return n
}

func (ix *paths) of(key Key) int {
	n := 0
	for _, k := range key {
		n = ix.step(n, k)
	}
	return n
}

// statements numbers the keys d's statements set, head and stand under, once
func (ix *paths) statements(d *Document) {
	if ix.read {
		return
	}
	ix.read = true
	for i, s := range d.stmts {
		var buf [8]string
		p := s.pathIn(buf[:0])
		n := 0
		for j, k := range p {
			if n = ix.step(n, k); s.header || j < len(p)-1 {
				ix.known[n].under = i + 1
			}
		}
		switch k := &ix.known[n]; {
		case !s.header:
			k.key = i + 1
		case !s.array && k.header == 0:
			k.header = i + 1
		}
	}
}

// head is a table src heads, by its number, as Fill places one d lacks: the last
// statement d sets under it and the first header d has for a table src heads after
// it, -1 for none
type head struct {
	id, last, next int
}

// heads is the tables src heads in its order, arrays of tables and what is under
// one left out, read against the statements of d
func (ix *paths) heads(src *Document) []head {
	var (
		out   []head
		under tables
	)
	for _, s := range src.stmts {
		if s.header && s.array {
			under.at(s.key).headed = true
		}
		if !s.header || under.headedOver(s.key) {
			continue
		}
		id := ix.of(s.key)
		out = append(out, head{id: id, last: ix.known[id].under - 1})
	}
	next := -1
	for j := len(out) - 1; j >= 0; j-- {
		out[j].next = next
		if h := ix.known[out[j].id].header; h > 0 {
			next = h - 1
		}
	}
	return out
}

// after is the spot past the statement at i and the comments its run keeps, when
// a header or the end follows, as a table placed there needs
func (d *Document) after(i int) (spot, bool) {
	if i < 0 || i+1 < len(d.stmts) && !d.stmts[i+1].header {
		return spot{}, false
	}
	if u := d.units[d.unitOf(i)]; u.last == i+1 {
		return d.apart(u.end), true
	}
	return d.apart(d.stmts[i].end), true
}

// above is the spot above the header at i and the comments that are its own
func (d *Document) above(i int) spot {
	if u := d.units[d.unitOf(i)]; u.first == i {
		return d.apart(u.start)
	}
	return d.apart(d.stmts[i].lead)
}

// unitOf is the index of the unit holding the statement at i
func (d *Document) unitOf(i int) int {
	k, _ := slices.BinarySearchFunc(d.units, i, func(u unit, i int) int {
		switch {
		case u.last <= i:
			return -1
		case u.first > i:
			return 1
		}
		return 0
	})
	return k
}

// splice writes each insertion at its spot, those at one byte in order, none
// opening the file with a blank line, and makes the result the document once it
// parses
func (d *Document) splice(ins []*insertion) error {
	order := func(in *insertion) int {
		if in.table {
			return 2*in.at + 1
		}
		return 2 * in.at
	}
	slices.SortStableFunc(ins, func(a, b *insertion) int { return cmp.Compare(order(a), order(b)) })
	from, n := 0, len(d.data)
	for _, in := range ins {
		n += len(in.head) + len(in.lines) + len(in.foot) + 1
	}
	out := make([]byte, 0, n)
	for _, in := range ins {
		out = append(out, d.data[from:in.at]...)
		if from = in.at; len(out) > 0 && out[len(out)-1] != '\n' {
			out = append(out, '\n')
		}
		head := in.head
		if len(out) == 0 {
			head = strings.TrimPrefix(head, "\n")
		}
		out = append(append(append(out, head...), in.lines...), in.foot...)
	}
	return d.replace(append(out, d.data[from:]...))
}

// Fill adds each key src sets that d does not and names them in src's order. One
// under a table d writes inline joins that table, written as Marshal writes a
// value. Any other comes as src writes it, with its own comments, where src has
// it among d's keys and tables. A value d holds at a key or over it, an array of
// tables among them, stays d's; src's arrays of tables are left out.
func (d *Document) Fill(src *Document) ([]Key, error) {
	was := *d
	inside, err := d.fillInside(src)
	if err == nil {
		var added []Key
		if added, err = d.fillLines(src); err == nil {
			return src.inOrder(inside, added), nil
		}
	}
	*d = was
	return nil, err
}

// inOrder is the keys of a and b, each in the order d sets them, in that order
func (d *Document) inOrder(a, b []Key) []Key {
	if len(a) == 0 || len(b) == 0 {
		return append(a, b...)
	}
	nth := make(map[string]int, len(d.stmts))
	for i, s := range d.stmts {
		if !s.header {
			nth[s.path().String()] = i
		}
	}
	out := append(a, b...)
	slices.SortStableFunc(out, func(x, y Key) int { return cmp.Compare(nth[x.String()], nth[y.String()]) })
	return out
}

// fillInside adds each key src sets that d lacks under a table d writes inline,
// outside any array of tables, to that table, and names them in src's order
func (d *Document) fillInside(src *Document) ([]Key, error) {
	if !slices.ContainsFunc(d.stmts, func(s statement) bool { return !s.header && d.data[s.value[0]] == '{' }) {
		return nil, nil
	}
	at := make(map[string]int) // d's statements setting an inline table, by their keys
	var arrays tables
	for i, s := range d.stmts {
		switch {
		case s.header && s.array:
			arrays.at(s.key).headed = true
		case !s.header && d.data[s.value[0]] == '{' && !arrays.headedOver(s.scope, s.key):
			at[s.path().String()] = i
		}
	}
	if len(at) == 0 {
		return nil, nil
	}
	var (
		added []Key
		under tables          // the arrays of tables src's headers name
		was   = map[int]any{} // what each of those statements reads as
		now   = map[int]any{} // and with the keys it gains
	)
	for _, s := range src.stmts {
		p := s.path()
		if s.header && s.array {
			under.at(p).headed = true
		}
		if s.header || under.headedOver(p) {
			continue
		}
		for n := len(p) - 1; n > 0; n-- {
			i, ok := at[p[:n].String()]
			if !ok {
				continue
			}
			if _, read := was[i]; !read {
				v, err := d.valueOf(d.stmts[i])
				if err != nil {
					return nil, err
				}
				was[i], now[i] = v, v
			}
			v, _ := lookup(src.tree, p)
			if _, held := lookup(now[i], p[n:]); held {
				break
			}
			if next, ok := with(now[i], p[n:], v); ok {
				now[i], added = next, append(added, p)
			}
			break
		}
	}
	if len(added) == 0 {
		return nil, nil
	}
	var out []byte
	from := 0
	for _, i := range slices.Sorted(maps.Keys(now)) {
		sh := d.shapeOf(d.stmts[i].value[0])
		text, err := d.rewrite(&sh, was[i], now[i])
		if err != nil {
			return nil, err
		}
		out, from = append(append(out, d.data[from:sh.from]...), text...), sh.to
	}
	return added, d.replace(append(out, d.data[from:]...))
}

// fillLines adds each key src sets that d does not as src writes it, with its own
// comments: after the one src sets before it in its table when d sets that, else
// after its table's header, else where Set puts it. A table d lacks comes as its
// header and that header's comments after the table src heads before it, else above
// the next one src heads that d has a header for, else where Set puts a new table.
func (d *Document) fillLines(src *Document) ([]Key, error) {
	var (
		added  []Key
		arrays tables // the arrays of tables src's headers name
		ins    []*insertion
		heads  []head             // the tables src heads, read when one is placed
		nth    = -1               // the index in heads of the table src headed last
		past   map[int]*insertion // what goes past a statement of d, by its end
	)
	ix := paths{ids: make(map[edge]int, 2*len(src.stmts)), known: make([]known, 1, 2*len(src.stmts)+1)}
	open := func(at spot) *insertion {
		if in := past[at.at]; in != nil && !at.table {
			return in
		}
		in := &insertion{spot: at}
		if ins = append(ins, in); !at.table {
			if past == nil {
				past = make(map[int]*insertion)
			}
			past[at.at] = in
		}
		return in
	}
	for _, s := range src.stmts {
		var buf [8]string
		p := s.pathIn(buf[:0]) // read here alone: a key that is kept is another copy
		if s.header && s.array {
			arrays.at(p).headed = true
		}
		if arrays.headedOver(p) {
			continue
		}
		if s.header {
			nth++
		}
		table := ix.of(p[:len(p)-1])
		id := ix.step(table, p[len(p)-1])
		prev := ix.known[table].last // the key src set before this one in its table
		if !s.header {
			ix.known[table].last = id
		}
		if ix.known[id].placed != nil || d.holds(p, &ix) {
			continue
		}
		ix.statements(d)
		var in *insertion
		switch {
		case s.header:
			if heads == nil {
				heads = ix.heads(src)
			}
			at, ok := spot{}, false
			if nth > 0 {
				if prev := ix.known[heads[nth-1].id].placed; prev != nil {
					// right after the table Fill placed, which hands it what it ends with
					at, ok = prev.spot, true
					at.head, prev.foot = "\n", ""
				} else {
					at, ok = d.after(heads[nth-1].last)
				}
			}
			if next := heads[nth].next; !ok && next >= 0 {
				at, ok = d.above(next), true
			}
			if !ok {
				at = d.newTable()
			}
			at.scope = s.key
			in = open(at)
		case prev > 0 && ix.known[prev].placed != nil:
			in = ix.known[prev].placed
		case prev > 0 && ix.known[prev].key > 0:
			st := d.stmts[ix.known[prev].key-1]
			in = open(spot{at: st.end, scope: st.scope})
		case ix.known[table].placed != nil:
			in = ix.known[table].placed
		case ix.known[table].header > 0:
			h := d.stmts[ix.known[table].header-1]
			in = open(spot{at: h.end, scope: h.key})
		default:
			pl, err := d.find(nil, s.path())
			if err != nil {
				return nil, err
			}
			if in = open(pl.spot); pl.spot.table {
				ix.known[table].placed = in
			}
		}
		in.lines = append(in.lines, src.lines(s, p[len(in.scope):])...)
		if ix.known[id].placed = in; !s.header {
			added = append(added, s.path())
		}
	}
	if len(ins) == 0 {
		return nil, nil
	}
	if err := d.splice(ins); err != nil {
		return nil, err
	}
	return added, nil
}

// holds reports d has a value at key or over it: its tree holds one there, or one
// other than a table at a prefix of key, or a statement of d sets key or a key
// it is inside
func (d *Document) holds(key Key, ix *paths) bool {
	m := d.tree
	for i, k := range key {
		v, ok := m[k]
		if !ok {
			ix.statements(d)
			n := 0
			for _, k := range key[:i+1] {
				if n = ix.step(n, k); ix.known[n].key > 0 {
					return true
				}
			}
			return false
		}
		if m, ok = v.(map[string]any); !ok {
			return true
		}
	}
	return true
}

// lines is s as d writes it, from its own comments through its line, a key spelled
// as key, indented as it is
func (d *Document) lines(s statement, key Key) []byte {
	out := d.data[s.lead:s.end]
	if !s.header && !slices.Equal(key, s.key) {
		line := d.data[s.start:s.end]
		indent := line[:len(line)-len(bytes.TrimLeft(line, " \t"))]
		out = slices.Concat(d.data[s.lead:s.start], indent, []byte(key.String()+" = "), d.data[s.value[0]:s.end])
	}
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = slices.Concat(out, []byte("\n"))
	}
	return out
}

// Rename gives what from names, a key, a table or a key of an inline table, the
// name to, its value as written, and loses no comment: where it stands, else as
// Delete takes it and where Set adds one, in a table written inline too. A key
// under an array is renamed in each table that sets it, to under that array: a to
// any table sets is refused, nothing changed. It reports whether from was set.
func (d *Document) Rename(from, to Key) (bool, error) {
	if len(from) == 0 || len(to) == 0 {
		return false, fmt.Errorf("two keys are needed")
	}
	for _, k := range to {
		if _, err := keyText(k); err != nil {
			return false, fmt.Errorf("key %s: %w", to, err)
		}
	}
	switch {
	case to.under(from):
		return false, fmt.Errorf("key %s is under key %s", to, from)
	case from.under(to):
		return false, fmt.Errorf("key %s is under key %s", from, to)
	}
	r := renaming{d: d, from: from, to: to}
	for from[r.c] == to[r.c] {
		r.c++
	}
	if err := r.within(0, len(d.stmts), d.tree, 0); err != nil || !r.some {
		return false, err
	}
	if reaches(d.tree, to) { // in a table of an array another key of the array leads to
		return false, fmt.Errorf("key %s is already set", to)
	}
	if err := r.write(); err != nil {
		return false, err
	}
	return true, nil
}

// reaches reports v holds key: in a table, or in a table of an array on the way
func reaches(v any, key Key) bool {
	if len(key) == 0 {
		return true
	}
	switch x := v.(type) {
	case map[string]any:
		sub, ok := x[key[0]]
		return ok && reaches(sub, key[1:])
	case []map[string]any:
		return slices.ContainsFunc(x, func(e map[string]any) bool { return reaches(e, key) })
	case []any:
		return slices.ContainsFunc(x, func(e any) bool { return reaches(e, key) })
	}
	return false
}

// renaming is one Rename, planned against the document as it stands: c parts from
// and to share, the bytes written otherwise where they stand, the statements that
// go, those whose comments go above the statement that takes them, and the keys
// that move among the statements
type renaming struct {
	d        *Document
	from, to Key
	c        int
	name     []byte // to past the parts it shares with from, as a key is written
	some     bool   // the document sets from
	edits    []edit
	stays    []int // the statements renamed where they stand
	gone     []bool
	above    []above
	groups   []moving
	unit     int // the run with last asked of, 1 more than its index, and whether it goes whole
	whole    bool
}

// edit is text in place of bytes of the document
type edit struct {
	from, to int
	text     []byte
}

// above is the statements whose comments become lines above the statement at over
type above struct {
	over  int
	stmts []int
}

// moving is the keys that move among the statements lo to hi, which write one table
// of the array of tables list, or the document for none
type moving struct {
	lo, hi int
	list   Key
	keys   []moved
}

// moved is a key Rename writes anew among the statements, as key: the statement at
// stmt with what goes with it, or for -1 a key of an inline table, its value under
// notes, the comments that table dropped with it
type moved struct {
	stmt  int
	key   Key
	value [2]int
	notes [][2]int
}

// within plans the rename among the statements lo to hi, which write the table t
// that n parts of from name: the document, or one table of an array of tables.
// Each table of an array on from's way is read, and to names a key of the same one.
func (r *renaming) within(lo, hi int, t map[string]any, n int) error {
	from, to := r.from, r.to
	var (
		cur  any = t
		set      = true
		list     = -1 // the parts of from naming an array on its way, under headers or inline
		tabs []map[string]any
	)
	for k := n; k < len(from) && set && list < 0; k++ {
		switch x := cur.(type) {
		case map[string]any:
			cur, set = x[from[k]]
		case []map[string]any:
			list, tabs = k, x
		case []any:
			list = k
		default:
			set = false
		}
	}
	if !set || list > r.c && !reaches(cur, from[list:]) { // no table of an array to is not under sets it
		return nil
	}
	var blocked error
	cur = t
	for k := n; k < len(to); k++ {
		m, ok := cur.(map[string]any)
		if !ok {
			if _, headed := cur.([]map[string]any); k == list && k <= r.c {
				break // an array from is under too: each of its tables is read
			} else if headed {
				blocked = fmt.Errorf("key %s is under the array of tables %s", to, to[:k])
			} else {
				blocked = fmt.Errorf("key %s is inside the value of %s", to, to[:k])
			}
			break
		}
		if cur, ok = m[to[k]]; !ok {
			break
		} else if k == len(to)-1 {
			return fmt.Errorf("key %s is already set", to)
		}
	}
	switch {
	case tabs == nil:
		return r.among(lo, hi, n, blocked)
	case blocked != nil:
		return blocked
	case r.c < list:
		return fmt.Errorf("key %s is under the array of tables %s", from, from[:list])
	}
	tab, own := 0, -1 // the table read, and its header
	for i := lo; i <= hi; i++ {
		if i < hi {
			if s := &r.d.stmts[i]; !s.header || !s.array || !slices.Equal(s.key, from[:list]) {
				continue
			}
		}
		if own >= 0 && tab < len(tabs) {
			if err := r.within(own, i, tabs[tab], list); err != nil {
				return err
			}
			tab++
		}
		own = i
	}
	return nil
}

// scene is the rename among the statements of one table. src and dst are the
// statements whose values, written inline, hold from and to, -1 for none; home is
// the inline table of dst's value that writes to, as rest.
type scene struct {
	src, dst int
	blocked  error
	held     *shape // src's value
	home     *shape
	rest     Key
	adds     []slot // what home gains
	notes    []byte // comment lines for above dst
	moves    []moved
}

// among plans the rename among the statements lo to hi, which n parts of from name
// the table of, with no array of tables under headers left on from's way. blocked
// is why to has no place there, for when from is set.
func (r *renaming) among(lo, hi, n int, blocked error) error {
	d, from, to := r.d, r.from, r.to
	sc := scene{src: -1, dst: -1, blocked: blocked}
	var named []int // the statements at or under from
	for i := lo; i < hi; i++ {
		s := &d.stmts[i]
		var buf [8]string
		p := s.pathIn(buf[:0])
		switch {
		case p.under(from):
			named = append(named, i)
		case !s.header && from.under(p):
			sc.src = i
		}
		if !s.header && len(p) < len(to) && to.under(p) {
			sc.dst = i
		}
	}
	switch {
	case len(named) == 0:
	case blocked != nil:
		return blocked
	case sc.dst >= 0: // nothing stays beside a value written inline: all goes into it
		if err := r.aim(&sc); err != nil {
			return err
		}
		for _, i := range named {
			r.strike(i)
		}
		keys, texts := r.held(named, from)
		for i, k := range keys {
			sc.adds = append(sc.adds, slot{i: -1, text: slices.Concat([]byte(slices.Concat(sc.rest, k).String()+" = "), texts[i])})
		}
		r.above = append(r.above, above{sc.dst, named})
	default:
		beside := len(to) == len(from) && r.c == len(from)-1 // to is in from's table
		for _, i := range named {
			switch s := &d.stmts[i]; {
			case len(s.scope) >= len(from): // under a header that is renamed
			case s.header || r.c >= len(s.scope) && (beside || len(s.scope)+len(s.key) > len(from)):
				// a header; a key under a header that is to's too, one that names from itself only in its table
				r.respell(s.start, len(s.scope))
				r.stays = append(r.stays, i)
			default:
				r.strike(i)
				sc.moves = append(sc.moves, moved{stmt: i, key: slices.Concat(to, s.path()[len(from):])})
			}
		}
	}
	r.some = r.some || len(named) > 0
	if sc.src >= 0 {
		s := &d.stmts[sc.src]
		value, base := d.shapeOf(s.value[0]), len(s.scope)+len(s.key)
		sc.held = &value
		if err := r.enter(&sc, &value, base, &value, base); err != nil {
			return err
		}
	}
	if len(sc.adds) > 0 {
		r.edits = append(r.edits, edit{sc.home.from, sc.home.to, r.redo(sc.home, nil, sc.adds, nil, nil)})
	}
	if len(sc.notes) > 0 {
		r.edits = append(r.edits, edit{d.stmts[sc.dst].start, d.stmts[sc.dst].start, sc.notes})
	}
	if len(sc.moves) > 0 {
		r.groups = append(r.groups, moving{lo, hi, from[:n], sc.moves})
	}
	return nil
}

// strike marks the statement at i as going
func (r *renaming) strike(i int) {
	if r.gone == nil {
		r.gone = make([]bool, len(r.d.stmts))
	}
	r.gone[i] = true
}

// respell writes to's parts, past those it shares with from, over from's in the key
// written at at, which starts base parts into from
func (r *renaming) respell(at, base int) {
	if r.name == nil {
		r.name = []byte(r.to[r.c:].String())
	}
	span := r.d.keySpan(at, r.c-base, len(r.from)-base-1)
	r.edits = append(r.edits, edit{span[0], span[1], r.name})
}

// aim reads where dst's value writes to
func (r *renaming) aim(sc *scene) error {
	if sc.home != nil {
		return nil
	}
	h := &r.d.stmts[sc.dst]
	top := r.d.shapeOf(h.value[0])
	var err error
	sc.home, sc.rest, err = r.room(&top, len(h.scope)+len(h.key))
	return err
}

// room is the inline table under root, which rooted parts of to name, that writes
// to, and to in it; an error where a value that is no table is in the way
func (r *renaming) room(root *shape, rooted int) (*shape, Key, error) {
	home, rest := root.reach(r.to[rooted:])
	if home.open != '{' {
		return nil, nil, fmt.Errorf("key %s is inside the value of %s", r.to, r.to[:len(r.to)-len(rest)])
	}
	return home, rest, nil
}

// inside plans the rename in the inline table s, which base parts of from name.
// root is the table to is read from, rooted parts in: the statement's value, or the
// table of an array s is in, where to names a key of the same table.
func (r *renaming) inside(sc *scene, s *shape, base int, root *shape, rooted int) error {
	d, from, to := r.d, r.from, r.to
	rest := from[base:]
	var named []*part
	for i := range s.parts {
		switch p := &s.parts[i]; {
		case p.key.under(rest):
			named = append(named, p)
		case rest.under(p.key):
			return r.enter(sc, &p.value, base+len(p.key), root, rooted)
		}
	}
	switch {
	case len(named) == 0:
		return nil
	case sc.blocked != nil:
		return sc.blocked
	case r.c < rooted && root != sc.held:
		return fmt.Errorf("key %s is under the array %s", from, from[:rooted])
	}
	r.some = true
	var (
		home  *shape // the inline table of this value that writes to, as trest
		trest Key
		lost  map[string]int // the comments the tables written again drop, by their text
	)
	if r.c >= rooted {
		var err error
		if home, trest, err = r.room(root, rooted); err != nil {
			return err
		} else if home == s {
			for _, p := range named {
				r.respell(p.from, base)
			}
			return nil
		}
	} else if sc.dst >= 0 {
		if err := r.aim(sc); err != nil {
			return err
		}
	}
	swap := func(of *shape, text []byte) {
		r.edits = append(r.edits, edit{of.from, of.to, text})
		if bytes.IndexByte(d.data[of.from:of.to], '#') < 0 {
			return
		}
		if lost == nil {
			lost = make(map[string]int)
		}
		commentsIn(d.data, [2]int{of.from, of.to}, func(_ int, c []byte) { lost[string(c)]++ })
		commentsIn(text, [2]int{0, len(text)}, func(_ int, c []byte) { lost[string(c)]-- })
	}
	if home == nil {
		swap(s, r.redo(s, rest, nil, nil, nil))
		for _, p := range named { // the comments inside a value that leaves go in its bytes
			if lost != nil {
				commentsIn(d.data, [2]int{p.value.from, p.value.to}, func(_ int, c []byte) { lost[string(c)]-- })
			}
		}
	} else {
		adds := make([]slot, len(named))
		for i, p := range named {
			key := slices.Concat(trest, p.key[len(rest):])
			adds[i] = slot{i: -1, text: slices.Concat([]byte(key.String()+" = "), d.data[p.value.from:p.value.to])}
		}
		switch {
		case s.from < home.from && home.to < s.to:
			swap(s, r.redo(s, rest, nil, home, r.redo(home, nil, adds, nil, nil)))
		case home.from < s.from && s.to < home.to:
			swap(home, r.redo(home, nil, adds, s, r.redo(s, rest, nil, nil, nil)))
		default:
			swap(s, r.redo(s, rest, nil, nil, nil))
			swap(home, r.redo(home, nil, adds, nil, nil))
		}
	}
	var indent []byte
	if sc.dst >= 0 {
		line := d.data[d.stmts[sc.dst].start:d.stmts[sc.dst].value[0]]
		indent = line[:len(line)-len(bytes.TrimLeft(line, " \t"))]
	}
	for _, p := range named {
		value := [2]int{p.value.from, p.value.to}
		var notes [][2]int
		if lost != nil {
			for _, beside := range [][2]int{{p.lead, p.from}, {p.to, p.end}} {
				commentsIn(d.data, beside, func(at int, c []byte) {
					if lost[string(c)] > 0 {
						lost[string(c)]--
						notes = append(notes, [2]int{at, at + len(c)})
					}
				})
			}
		}
		if sc.dst < 0 {
			sc.moves = append(sc.moves, moved{stmt: -1, key: slices.Concat(to, p.key[len(rest):]), value: value, notes: notes})
			continue
		}
		for _, n := range notes {
			sc.notes = append(append(append(sc.notes, indent...), d.data[n[0]:n[1]]...), '\n')
		}
		if home == nil {
			key := slices.Concat(sc.rest, p.key[len(rest):])
			sc.adds = append(sc.adds, slot{i: -1, text: slices.Concat([]byte(key.String()+" = "), d.data[value[0]:value[1]])})
		}
	}
	return nil
}

// enter plans the rename in the value v, which base parts of from name: an inline
// table, or an array, in every table of it
func (r *renaming) enter(sc *scene, v *shape, base int, root *shape, rooted int) error {
	if v.open == '{' {
		return r.inside(sc, v, base, root, rooted)
	}
	for i := range v.parts {
		e := &v.parts[i].value
		if err := r.enter(sc, e, base, e, base); err != nil {
			return err
		}
	}
	return nil
}

// redo is the inline table s written again: less its keys at or under gone, a table
// they leave empty kept as Delete keeps one; with adds, last; and with text where
// inner, a value under a key that stays, is written
func (r *renaming) redo(s *shape, gone Key, adds []slot, inner *shape, text []byte) []byte {
	d := r.d
	slots := make([]slot, len(s.parts), len(s.parts)+len(adds)+1)
	stays := 0 // the parts of gone that a key which stays is under
	for i := range s.parts {
		p := &s.parts[i]
		v := &p.value
		slots[i] = slot{i: i, text: d.data[v.from:v.to]}
		switch {
		case gone != nil && p.key.under(gone):
			slots[i].gone = true
			continue
		case inner != nil && v.from <= inner.from && inner.to <= v.to:
			slots[i].text = slices.Concat(d.data[v.from:inner.from], text, d.data[inner.to:v.to])
		}
		n := 0
		for n < len(gone) && n < len(p.key) && gone[n] == p.key[n] {
			n++
		}
		stays = max(stays, n)
	}
	if stays < len(gone)-1 {
		var empty any = map[string]any{}
		for q := len(gone) - 2; q > stays; q-- {
			empty = map[string]any{gone[q]: empty}
		}
		v, _ := spell(empty)
		slots = append(slots, slot{i: -1, text: slices.Concat([]byte(gone[:stays+1].String()+" = "), v)})
	}
	return d.emit(s, append(slots, adds...))
}

// held is the statements at idx, each at or under base, as an inline table writes
// them, by key under base: a key's value as written, a table no statement sets a key
// of as {}, and an array of tables, where its first header stands, as an array of
// its tables, each written so
func (r *renaming) held(idx []int, base Key) (keys []Key, texts [][]byte) {
	d := r.d
	type listing struct {
		at    int   // its place among keys
		stmts []int // its headers, and the statements under them
	}
	var (
		seen  tables // what the statements name; headed, a table written as empty
		lists = map[*tables]*listing{}
		all   []*listing
	)
	for _, i := range idx {
		seen.at(d.stmts[i].path())
	}
	for _, i := range idx {
		s := &d.stmts[i]
		p := s.path()
		var in *listing // the outermost array of tables it is under
		t := &seen
		for k := 0; k < len(p) && in == nil; k++ {
			t = t.sub[p[k]]
			in = lists[t]
		}
		switch {
		case in != nil:
			in.stmts = append(in.stmts, i)
			continue
		case !s.header:
			texts = append(texts, d.data[s.value[0]:s.value[1]])
		case s.array:
			in = &listing{at: len(keys), stmts: []int{i}}
			lists[t], all, texts = in, append(all, in), append(texts, nil)
		case len(t.sub) > 0 || t.headed:
			continue
		default:
			t.headed, texts = true, append(texts, []byte("{}"))
		}
		keys = append(keys, p[len(base):])
	}
	for _, l := range all {
		of := d.stmts[l.stmts[0]].key
		text := []byte{'['}
		for n := 0; n < len(l.stmts); {
			m := n + 1
			for m < len(l.stmts) {
				if s := &d.stmts[l.stmts[m]]; s.header && s.array && slices.Equal(s.key, of) {
					break
				}
				m++
			}
			if n > 0 {
				text = append(text, ", "...)
			}
			text = append(text, '{')
			ks, ts := r.held(l.stmts[n+1:m], of)
			for j, k := range ks {
				if j > 0 {
					text = append(text, ',')
				}
				text = append(append(append(append(text, ' '), k.String()...), " = "...), ts[j]...)
			}
			if len(ks) > 0 {
				text = append(text, ' ')
			}
			text, n = append(text, '}'), m
		}
		texts[l.at] = append(text, ']')
	}
	return keys, texts
}

// write makes the plan the document. Its edits and cuts are written in one pass; the
// keys that move among the statements are placed in that text, laid out with no
// parse; and the result is parsed once.
func (r *renaming) write() error {
	d := r.d
	for _, a := range r.above {
		h := &d.stmts[a.over]
		line := d.data[h.start:h.value[0]]
		indent := line[:len(line)-len(bytes.TrimLeft(line, " \t"))]
		var notes []byte
		for _, i := range a.stmts {
			s := &d.stmts[i]
			from, to := r.with(i)
			own := s.start // where what follows it on its line starts: past a key's value
			if !s.header {
				own = s.value[1]
			}
			for _, beside := range [][2]int{{from, s.start}, {own, to}} {
				commentsIn(d.data, beside, func(_ int, c []byte) {
					notes = append(append(append(notes, indent...), c...), '\n')
				})
			}
		}
		if len(notes) > 0 {
			r.edits = append(r.edits, edit{h.start, h.start, notes})
		}
	}
	if r.gone != nil {
		d.cuts(r.gone, func(from, to int) { r.edits = append(r.edits, edit{from: from, to: to}) })
	}
	slices.SortStableFunc(r.edits, func(a, b edit) int { return cmp.Compare(a.from, b.from) })
	at, n := 0, len(d.data)
	for _, e := range r.edits {
		n += len(e.text) - (e.to - e.from)
	}
	out := make([]byte, 0, n)
	for _, e := range r.edits {
		out, at = append(append(out, d.data[at:e.from]...), e.text...), e.to
	}
	out = append(out, d.data[at:]...)
	if len(r.groups) == 0 {
		return d.replace(out)
	}
	mid, kept := r.laid(out)
	if err := mid.splice(r.place(mid, kept)); err != nil {
		return err
	}
	*d = *mid
	return nil
}

// with is the bytes that go with the statement at i, which goes: its own comments and
// its lines, and where its run goes whole the run's comments on the side it ends
func (r *renaming) with(i int) (from, to int) {
	d := r.d
	k := d.unitOf(i)
	u := &d.units[k]
	if r.unit != k+1 {
		r.unit, r.whole = k+1, !slices.Contains(r.gone[u.first:u.last], false)
	}
	from, to = d.stmts[i].lead, d.stmts[i].end
	if r.whole && i == u.first {
		from = u.start
	}
	if r.whole && i == u.last-1 {
		to = u.end
	}
	return from, to
}

// laid is the document as out writes it, the plan's edits made: the statements that
// stay, each where it now stands, one renamed there under its new key, laid out
// with no parse. kept is each statement's index among them.
func (r *renaming) laid(out []byte) (mid *Document, kept []int) {
	d := r.d
	mid = &Document{data: out, foot: -1, stmts: make([]statement, 0, len(d.stmts))}
	kept = make([]int, len(d.stmts)+1)
	next, shift, stays := 0, 0, r.stays
	now := func(at int) int { // where the byte at at stands in out
		for ; next < len(r.edits) && r.edits[next].to <= at; next++ {
			shift += len(r.edits[next].text) - (r.edits[next].to - r.edits[next].from)
		}
		return at + shift
	}
	for i := range d.stmts {
		kept[i] = len(mid.stmts)
		if r.gone != nil && r.gone[i] {
			continue
		}
		s := d.stmts[i]
		end := s.end // layout takes a statement by its tokens and reads on to its line's end
		if d.data[end-1] == '\n' {
			end--
		}
		if len(stays) > 0 && stays[0] == i {
			s.key, stays = slices.Concat(r.to, s.path()[len(r.from):])[len(s.scope):], stays[1:]
		}
		if s.start = now(s.start); !s.header {
			s.value = [2]int{now(s.value[0]), now(s.value[1])}
		}
		s.end = now(end)
		mid.stmts = append(mid.stmts, s)
	}
	kept[len(d.stmts)] = len(mid.stmts)
	mid.layout()
	return mid, kept
}

// placed is lines Rename writes among the statements, in the insertion seat: a key
// under scope through its line's end, or what follows one; next stands after it
type placed struct {
	text  []byte
	next  *placed
	scope Key
	seat  int
}

// ref is a statement a key is placed after: one of the document's, 1 more than its
// index, or one Rename has placed
type ref struct {
	stmt int
	line *placed
}

// tail is where the next key of a table goes, as find reads the statements: after
// the last key under its header, or the header; with no header, after the last key
// written dotted through it
type tail struct {
	last, dotted ref
	headed       bool
}

// block is the lines m brings among the statements, its key written as rel: pre
// through the line that sets it, post its run's comments from under it; above and
// below report it brings its run's comments from that side
func (r *renaming) block(m *moved, rel Key) (pre, post []byte, above, below bool) {
	d := r.d
	if m.stmt < 0 {
		for _, n := range m.notes {
			pre = append(append(pre, d.data[n[0]:n[1]]...), '\n')
		}
		pre = append(append(append(pre, rel.String()+" = "...), d.data[m.value[0]:m.value[1]]...), '\n')
		return pre, nil, false, false
	}
	s := &d.stmts[m.stmt]
	from, to := r.with(m.stmt)
	pre = slices.Concat(d.data[from:s.lead], d.lines(*s, rel))
	if post = d.data[s.end:to]; len(post) > 0 && post[len(post)-1] != '\n' {
		post = slices.Concat(post, []byte("\n"))
	}
	return pre, post, from < s.lead, to > s.end
}

// place gives each key that moves among the statements the place Set gives a key the
// document lacks, each in turn as if those before it were written. mid is the
// document less what went, kept the index in it of each statement.
func (r *renaming) place(mid *Document, kept []int) []*insertion {
	var (
		ins   []*insertion
		first []*placed // each insertion's lines
	)
	blank := func(text []byte) bool {
		line, _, _ := bytes.Cut(text, []byte("\n"))
		return len(bytes.TrimSpace(line)) == 0
	}
	for gi := range r.groups {
		g := &r.groups[gi]
		ix := paths{ids: make(map[edge]int), known: make([]known, 1)}
		for _, m := range g.keys {
			ix.of(m.key[:len(m.key)-1])
		}
		tails := make([]tail, len(ix.known))
		tails[0].headed = true // a root key goes after root keys alone
		last := -1             // the last statement of the table of an array
		for i := kept[g.lo]; i < kept[g.hi]; i++ {
			s := &mid.stmts[i]
			var buf [8]string
			p := s.pathIn(buf[:0])
			if len(g.list) > 0 && p.under(g.list) {
				last = i
			}
			for n, q := 0, 0; ; q++ {
				switch t := &tails[n]; {
				case s.header && q == len(p):
					t.last, t.headed = ref{stmt: i + 1}, true
				case s.header:
				case q == len(s.scope):
					t.last = ref{stmt: i + 1}
				case q > len(s.scope) && q < len(p):
					t.dotted = ref{stmt: i + 1}
				}
				if q == len(p) {
					break
				}
				if n = ix.ids[edge{n, p[q]}]; n == 0 {
					break
				}
			}
		}
		var table *insertion // the table placed last where the document had none
		seats := map[int]int{}
		for k := range g.keys {
			m := &g.keys[k]
			parent := m.key[:len(m.key)-1]
			t := &tails[ix.of(parent)]
			after := t.dotted
			if t.headed {
				after = t.last
			}
			scope, seat := parent, -1
			switch {
			case after.line != nil:
				scope, seat = after.line.scope, after.line.seat
			case after.stmt > 0:
				s := &mid.stmts[after.stmt-1]
				if !t.headed {
					scope = s.scope
				}
				if seat = seats[after.stmt] - 1; seat < 0 {
					seat, seats[after.stmt] = len(ins), len(ins)+1
					ins, first = append(ins, &insertion{spot: spot{at: s.end, scope: scope}}), append(first, nil)
				}
			}
			var sp spot
			if seat < 0 {
				sp = mid.lacking(parent, last)
				if scope = sp.scope; sp.table && table != nil && table.at == sp.at {
					// right after the table placed there, which hands it what it ends with
					sp.head, sp.foot, table.foot = "\n["+parent.String()+"]\n", table.foot, ""
				}
			}
			pre, post, above, below := r.block(m, m.key[len(scope):])
			ln := &placed{text: pre, scope: scope, seat: seat}
			if seat < 0 {
				in := &insertion{spot: sp}
				if ln.seat = len(ins); sp.table {
					table = in
				}
				if above && sp.table { // a blank line under its header keeps the run's comments the statement's
					in.head += "\n"
				}
				if len(post) > 0 {
					ln.next = &placed{text: post, seat: ln.seat}
				}
				ins, first = append(ins, in), append(first, ln)
				t.last, t.headed = ref{line: ln}, true
				continue
			}
			follows := first[seat]
			if after.line != nil {
				follows = after.line.next
			}
			if above { // the line above it is a statement's
				ln.text = slices.Concat([]byte("\n"), pre)
			}
			// a blank line under its run's comments, unless one follows: a table or a foot starts with one
			if in := ins[seat]; below && (follows != nil && !blank(follows.text) ||
				follows == nil && !in.table && in.foot == "" && mid.apart(in.at).foot != "") {
				post = slices.Concat(post, []byte("\n"))
			}
			if ln.next = follows; len(post) > 0 {
				ln.next = &placed{text: post, next: follows, seat: seat}
			}
			if after.line != nil {
				after.line.next = ln
			} else {
				first[seat] = ln
			}
			// it is the last key of each table the one it follows was the last key of
			if me := (ref{line: ln}); t.headed {
				t.last = me
			} else {
				if o := &tails[ix.of(scope)]; o.last == after {
					o.last = me
				}
				for q := len(scope) + 1; q <= len(parent); q++ {
					if o := &tails[ix.of(parent[:q])]; o.dotted == after {
						o.dotted = me
					}
				}
			}
		}
	}
	for i, in := range ins {
		for l := first[i]; l != nil; l = l.next {
			in.lines = append(in.lines, l.text...)
		}
	}
	return ins
}

// commentsIn gives each the comments of data[r[0]:r[1]], which starts between tokens
func commentsIn(data []byte, r [2]int, each func(at int, text []byte)) {
	lx := Lexer{input: data[:r[1]], pos: r[0], line: 1, mode: bare}
	var t Token
	for lx.scan(&t); t.Type != TokenEOF; lx.scan(&t) {
		if t.Type == TokenComment {
			each(t.Pos, data[t.Pos:t.End])
		}
	}
}

// reach is the inline table under s that writes key, innermost, and key in it
func (s *shape) reach(key Key) (*shape, Key) {
	for i := range s.parts {
		if p := &s.parts[i]; s.open == '{' && len(p.key) < len(key) && key.under(p.key) {
			return p.value.reach(key[len(p.key):])
		}
	}
	return s, key
}

// keySpan is the bytes of parts a through b of the dotted key written at at, a
// header's past its brackets
func (d *Document) keySpan(at, a, b int) (span [2]int) {
	c := cursor{lx: Lexer{input: d.data, pos: at, line: 1, mode: bare}}
	for c.next(); c.t.Type == TokenLBracket; c.next() {
	}
	for n := 0; ; n++ {
		if n == a {
			span[0] = c.t.Pos
		}
		if n == b {
			span[1] = c.t.End
			return span
		}
		c.next() // the dot
		c.next()
	}
}

// replace makes data the document once it parses. What an edit changed has LF
// line ends throughout: a document with CRLF ends, all or some, would else keep
// both.
func (d *Document) replace(data []byte) error {
	if crlf := []byte("\r\n"); bytes.Equal(data, d.data) {
	} else if bytes.Contains(data, crlf) {
		data = bytes.ReplaceAll(data, crlf, []byte("\n"))
	} else {
		data = slices.Clip(data) // Bytes has no room an append would share
	}
	next, err := ParseDocument(data)
	if err != nil {
		return fmt.Errorf("edit refused: %w", err)
	}
	*d = *next
	return nil
}
