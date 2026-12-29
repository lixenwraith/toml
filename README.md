# toml

A deterministic TOML subset encoder, decoder and formatter using Go standard library,
with a macro expander for parsed documents (`macro`, below). Requires Go 1.27.1.

```go
type Settings struct {
    Name string `toml:"name"`
    Port uint16 `toml:"port"`
}
var settings Settings
err := toml.Unmarshal([]byte("name = \"service\"\nport = 8080\n"), &settings)
data, err := toml.Marshal(settings)
```

`NewParser(data).Parse()` returns `map[string]any`. `Decode(data, &target)`
converts an already parsed value. Errors leave the destination unchanged.
Missing struct fields retain their existing values; present maps and slices
replace old containers. Existing pointer defaults are retained without writing
through the original pointer. Fixed arrays require an exact input length.
Tags use `toml:"name,omitempty"`; an empty tag name
falls back to the Go field name. Matching is case sensitive. Unknown input keys
and unexported fields are ignored; `Unmapped(data, &target)` names the keys a
parsed value holds that no field takes, and a caller refusing them returns
`UnknownKeys(keys)`, which quotes each. A decode error names where it failed by
the key path the document spells: `rooms[1].width: cannot convert string to int`.
`Line(data, "rooms", 1, "width")` gives the line of the text that writes it.

## Values and conversions

| TOML value | Parsed Go value | Typed destinations |
| --- | --- | --- |
| Integer | `int64`, on every architecture | Checked integer and float types |
| Float | `float64` | Float types; integers only when integral and in range |
| String | `string` | `string`, `any` |
| Boolean | `bool` | `bool`, `any` |
| Array | `[]any` | Slices, fixed arrays, `any` |
| Table | `map[string]any` | Structs, string-keyed maps, `any` |
| Array of tables | `[]map[string]any` | Slices and fixed arrays, including pointer elements |

Direct `Decode` supports all signed/unsigned numeric widths and named numeric
types, including the full `uint64` range. Conversions reject overflow, negative
unsigned inputs, fractional-to-integer truncation, non-finite floats, and
integer-to-float precision loss. Float64-to-float32 rounding is allowed when in
range. Strings are not coerced to numbers by this package.

`Decode` is transactional, not a deep-copy or synchronization API. Interface
destinations retain input values (including map and slice references); unchanged
fields may retain existing references. A nil input is a no-op. Callers own
snapshot isolation and synchronization when values are shared between goroutines.

TOML integer literals have a signed 64-bit range. Consequently `Marshal` rejects
unsigned values above `MaxInt64`; callers may explicitly encode decimal strings
and interpret those in their application. Integer parsing and narrow destination
checks also work on 32-bit systems.

## Encoding and round trips

`Marshal` accepts a struct or string-keyed map, including pointers to them. Keys
are sorted, but a table holding `macro`, a macro invocation, opens with it and
then with `each`, as one is written. Scalar fields precede nested tables. Table path segments are quoted
individually, preserving dots, spaces, quotes and Unicode in keys. Mixed arrays
and nested table values use inline tables when needed. Struct `omitempty` is
honored; nil pointer/interface fields are omitted. Nil pointer/interface array
elements error, because TOML has no null value. Nil maps and slices encode as
empty containers. Duplicate struct tag names error.

Basic-string escapes emitted by the encoder (`\b`, `\f`, `\n`, `\r`, `\t`,
quotes, backslashes, Unicode escapes) decode symmetrically; the TOML 1.1 `\e`
and `\xHH` decode too. The encoder escapes the runes that can hide text, as
`Format` does (below). Invalid UTF-8 and unescaped control characters in
strings are rejected, as are control characters other than tab in comments and
a carriage return outside CRLF. A byte order mark that opens the input is read
past, and a `Document` leaves it out; another, there or further in, is refused.
Encoding and typed decoding
have recursion bounds (1000 levels), so cyclic traversals fail instead of
overflowing the stack. Parsing bounds individual value nesting and dotted paths;
combining paths can still produce trees that exceed the encoder's bound. A
document may create at most `DefaultMaxTables` (65536) tables, counting every
dotted-key segment and header part; set `Parser.MaxTables` before `Parse` to
change it. Errors quote keys, cut a key or a literal past 32 bytes, and never
repeat a string value. `Marshal` writes a table inline once its header path would pass 256
bytes, so output stays linear in depth.

`Marshal` writes an inline table as `{ a = 1 }` and a blank line above each
header but one opening the document; its output is what `Format` writes for it.
Comments and original formatting are not preserved by `Parse`/`Marshal`; a
`Document` edits a file in place, and `Format` rewrites one with its comments
kept.

## Editing a document in place

```go
doc, err := toml.ParseDocument(data)
err = doc.Decode(&settings)
unknown := doc.Unmapped(&settings)         // []toml.Key no field takes
removed, err := doc.Delete(toml.Key{"play", "effects"})
own := doc.Comments(toml.Key{"pattern"})   // the comments above each [[pattern]]
err = doc.Set(toml.Key{"play", "sfx"}, false)
added, err := doc.Fill(shipped)             // keys a newer template sets, with their comments
renamed, err := doc.Rename(toml.Key{"play", "sfx"}, toml.Key{"audio", "effects"})
line := doc.Line("pattern", 1, "name")      // the line that writes it, 0 for none
data = doc.Bytes()
```

`ParseDocument` parses as `Parse` does and keeps the bytes. An edit rewrites only
what it changes, a statement or the part of a value that reads otherwise, with
the comments that are theirs, so blank lines, order, every other comment and the
spelling of every other value stay as written; the result is parsed again, and
an edit it would not parse after is refused with the document unchanged. An edit
that changes the document writes LF line ends throughout: CRLF ends, all or
some, are gone once one does.

A group of comment lines belongs to whichever side fewer blank lines part it
from, the side below on a tie: the statement right under it, or the run of
statements (lines no blank line parts) above or below it. The file's start and
end count as sides, so a comment at the top with a blank line under it, or at
the end with one above it, belongs to the file and stays, while one touching
the last statement is that statement's run's. Between two runs, several groups
split at the widest gap.

- `Set` gives a key a value and writes only what then reads otherwise, encoding
  what is new as `Marshal` writes a value. The value is compared as `Parse` reads
  it, so the tree `Tree` hands out may be changed and set again.
  - A value that reads the same stays as written: `0x10` set to 16, an array
    over several lines set to its own elements.
  - An inline table keeps each key's place and spelling. A key that reads
    otherwise is written again where it stands, one the value lacks goes with
    the lines that are its own, and a new one is added last. A key inside one
    is named through it, at any depth: `Set(Key{"state", "x"}, 25)` for
    `state = { macro = "Pylon", x = 20 }`, added when it is missing.
  - An array keeps each element that reads the same, with its comments. The
    elements are paired in order: those that read alike, then the tables that
    are kin, half the keys of the larger reading the same, then the rest by
    their places. One changed is written again in its place, one gone takes its
    lines, and a new one stands as the element before it does, on a line of its
    own or beside it. A stretch with over 4096 pairs to compare goes by place.
  - A table under headers or dotted keys is set a key at a time: each key of
    the value where it stands, or added, and every other key deleted.
  - An array of tables under `[[headers]]` keeps each table that reads the
    same. One changed is set as a table is, within its own statements; one gone
    goes with its comments; a new one is written as `Marshal` writes a table,
    below the table before it.
  - A key the document lacks goes after the last key of its table, spelled as
    that key is (`play.mouse` beside `play.hud`), else after the table's header,
    else in a `[table]` appended at the end, above the file's closing comments.
    A root key with no other goes above the first table and its comments, or
    with no table above the file's closing comments.
  - It fails for a key under an array of tables, which has no way to name one
    table (set the array); for a key inside a value that is no table; and for a
    value that is no table over a table under headers, or no array of tables
    over an array of them.
  - Tables under headers are set a statement at a time, a parse each.
- `Delete` removes each key given and every key under it: each statement setting
  one and each header naming one, in every table of an array of tables, each with
  its comments. A run of statements going whole takes the comments that belong to
  it and one blank run beside it. A key inside an inline table goes from it,
  and from every table of an array it is reached through: `items.odd` from each
  table of `items = [{ id = 1, odd = 1 }, { id = 2 }]`. It reports whether it
  removed anything. Any number of keys is one edit: the document is parsed once
  for them, and once more where a key went from an inline value.
- `Comments` gives what `Delete` takes from above each `[[key]]` header of an
  array of tables, one element a header in the document's order, so element i
  is table i of the array in `Tree`: the comment lines that are that table's
  own, as written, each run of blank lines among or under them cut to one. A
  table with none gives nil, as does a key that is not an array of tables
  written with headers. A caller that deletes the array and writes its tables
  anew puts each element under one blank line and above its table's header:
  the comments are that table's again, a tie going below, and doing it twice
  changes no byte. A comment inside a table (above a key or a sub-table's
  header, under its last key, at a line's end) is not returned and is lost; one
  that ends what is left of the document, a blank line above it, becomes the
  first table's.
- `Fill` adds each key another document sets that this one does not, as that one
  writes it with the comments that are its own there, and names them: a newer
  template's keys reach a file a person edited, every line of the file kept. A key
  under a table the file writes inline joins that table as `Set` adds one, without
  the template's comments, which a line has no room for. Any other key
  goes after the one the template sets before it in its table when the file sets
  that, else after its table's header, else where `Set` puts it. A table the file
  lacks comes as its header and that header's comments after the table the
  template heads before it, else above the next one the template heads that the
  file has a header for, else where `Set` puts a new table, a blank line apart, so
  the file keeps the template's order. A value the file holds at a key or over it
  (its own, or an array of tables) stays the file's; the template's arrays of
  tables are left out. The edit is one splice and one parse, and one more of each
  where an inline table gains a key, linear in both.
- `Rename` gives a key another name and keeps its value as written, with its
  comments: a key, a table under headers or dotted keys, an array of tables, or
  a key of an inline table. It reports whether the document set the key.
  - A key renamed in its table changes its own text alone, and a table each
    header and dotted key at or under it, where they stand: `[old]` and
    `[old.sub]` become `[new.t]` and `[new.t.sub]`. So does a key of an inline
    table whose new name is written in that table. Only the parts of a key
    that differ are written again.
  - A key that changes tables moves. It goes as `Delete` takes it, its table
    staying as `Delete` leaves one, and comes where `Set` adds a key the document
    lacks, as it was written. A key of a renamed table moves so too where it
    cannot stay, each in turn: a dotted key under a header that is not the new
    name's, and every statement when the new name is inside a table written
    inline.
  - A table written inline takes a table whole, as its last keys, dotted from
    it: each key with its value as written, a table that sets no key as `{}`,
    and an array of tables, where its first header stood, as an array of inline
    tables, which `Tree` then holds as `[]any`. `[old]` with `x = 1` and
    `[old.sub]` with `y = 2`, renamed `n.t`, give `n = { t.x = 1, t.sub.y = 2 }`.
  - A move loses no comment. What `Delete` takes with the key comes with it: the
    comments that are its own, and where its run goes whole the run's, above and
    below, in their order and a blank line apart as they were. Into a table
    written inline the values go alone, and those comments become lines above
    the statement that writes the table, in the document's order; out of one the
    key becomes a statement under the comments the table dropped with it.
  - A key under an array, of tables under `[[headers]]` or of inline tables, is
    that key of every table of the array: `Rename(Key{"hosts", "addr"},
    Key{"hosts", "name"})` renames it in each table that sets it, by these rules
    within that table. The new name is under the same array: a key neither
    leaves an array nor enters one.
  - It refuses, the document unchanged: a new name any table sets, even a
    table of the array that does not set the key; one under a value that is no
    table, in a table that sets the key; a key under an array the other is not
    under; a key under the other; a part toml cannot write.
  - The rename back gives the values back, not every byte: comments that went
    above an inline table's statement stay there, a table that went into one
    comes back under a header, and its arrays of tables written inline.
  - Any rename is one parse: what it cuts and what it writes where it stands
    are one text, the keys that move are placed in it, and the result is parsed.
- `Line` gives the 1-based line on which the document writes what a path names,
  0 where it writes no such thing. A step is a key, a string, or an int, the
  index of an array's element or of a table of an array of tables, as
  `macro.Error.Path` spells a place: `Line("strip", "left", 1, "every")`,
  `Line(fault.Path...)`. A key is at its own text, as a statement, under a
  header or inside an inline table; a table at its header, else at the first
  statement that makes it; an element where it starts, a table of an array of
  tables at its `[[header]]`.
  - It is the function `Line(data, path...)` on the document's bytes, which
    needs no `Document`: a program that parses a file and edits none asks it of
    the text, and links nothing of the editing.
  - No position is kept for it: a call reads the whole text once, and allocates
    nothing but a string written with escapes, which suits an error's text and
    not a loop.
  - It is 0 for a text of which `Parse` refuses a token or a statement's
    form, wherever the fault stands. It holds no table: what `Parse` refuses
    of the tables keys make, a key set twice, a table that cannot be extended,
    more tables than its bound, is read as written, a key at its own text and
    the first of one set twice.
- `Unmapped` names the keys no field of the destination takes, matched as `Decode`
  matches them (tags, then field names; unexported and `-` fields take nothing),
  each once and sorted. A map or interface destination takes every key under it;
  a key under an array of tables is named without its index. The function of the
  same name reads any value `Parse` produced, a table inside one included.
- `Key` is a dotted path, one segment per part; `Key.String` spells it as a
  document would, quoting segments that need it.

A token's `Pos` and `End` are its byte offsets in the input, and its `Col` the
column it starts at, in runes from 0 and past a byte order mark.

## Formatting

```go
out, err := toml.Format(data)
out, err = toml.Formatter{Indent: "  ", IndentTables: true, Align: true}.Format(data)
```

`Format` writes a document spaced as `Marshal` writes one: one space around `=`
and after a comma, `[1, 2]`, `{ a = 1 }`, `[a.b]`, LF line ends. A value's lines
go a level deeper than the line its opening bracket is on, and an array or
inline table has a trailing comma exactly when its closing bracket has a line of
its own. Keys, scalars and comments keep their spelling; a run of blank lines
becomes one.

Every comment stays with what it belongs to, as a `Document` reads it, and the
result's blank lines say so again: two blank lines follow a group of comments
that belongs to what is above it, after a blank line. Each table is written
once, at its first header. The keys of a header opening a table again go there,
a blank line apart, the header's comments above them; a dotted key reaching a
table that has a header moves into it, spelled from it, with its own comments.
Tables of an array of tables stay as written.

- `Indent` is one level, up to 8 tabs or spaces; a tab when empty.
- `IndentTables` puts a table a level deeper for each table it is under whose
  header comes before it: `[a.b]` after `[a]`.
- `Align` lines up the `=` and the comments of keys on consecutive lines, with
  spaces. A comment or blank line, a value of several lines, a key over 32 runes
  or a line over 80 ends the run.

A line indents no deeper than 16 levels, so a result stays within a fixed
multiple of its source. `Format` refuses what `Parse` refuses, and a comment
holding a bidirectional embedding, override or isolate (U+202A to U+202E, U+2066
to U+2069) or a line break other than LF (U+0085, U+2028, U+2029): such a rune
can show a reader text other than what parses, and a comment has no escape for
it. In a string or quoted key it is written as its `\u` escape. A result that
would not parse to the same values is refused. `CheckComments(data)` makes the
refusal of such a comment alone, with the same error: it reads the comments of
a document that parses and writes nothing.

`Parse`, `Unmarshal` and `Decode` never format: they skip a comment without
reading its text.

## Macros

```go
import "github.com/lixenwraith/toml/macro"

doc, err := toml.NewParser(data).Parse()
doc, err = macro.ExpandDocument(doc) // a document that defines its own macros, checked whole
err = toml.Decode(doc, &target)

set := macro.NewSet()        // one set shared by several documents
_, err = set.Define(library) // reads library's [macros]; a name defined twice is an error
doc, err = set.Expand(doc)   // doc defines none; its invocations use the set

var b macro.Budget           // one bound for a group of documents
doc, err = set.ExpandIn(&b, doc)

err = set.Check()            // what the set's bodies invoke resolves
for _, m := range set.Macros() { // each macro's doc line, base and parameters
    fmt.Println(m.Name, m.Doc)
}
```

A macro is data in the document, expanded on the parsed tree between `Parse`
and `Decode`, so nothing downstream of decoding sees anything but plain tables.
A macro is a `[macros.<Name>]` table, its name letters, digits and `_`, the
first no digit:

- `params`: parameter name to type: `int`, `float` (an integer is accepted),
  `bool`, `string`, `table`, `array` or `any`; `macro` and `each` are reserved.
  `index` is an `int` whose default is its invocation's place in its `each`,
  counted from zero, and zero where the invocation stands alone.
- `defaults`: values for optional parameters; every other parameter is required.
- `doc`: one line for authors, which `Macros` returns.
- `docs`: a line for a parameter, name to text, and `order`: the parameters'
  places in a form that lists them, an array of their names, those it leaves
  out following by name. Neither changes what the macro expands to.
- `body`: any value: a table, an array, a string or a number.
- `base` and `with`, in place of `body`: the macro is written over another
  (below).

Inside a body, `${name}` names a parameter, in a string or in a key, and
`$name` is the same reference: the longest name that follows the `$`, so the
braces stay where a letter, a digit or `_` comes after (`"${side}_total"`). A
string that is exactly one reference becomes the argument itself, of any type;
elsewhere the argument is spliced into the text and must be a string, an integer
or a boolean. `$$` is a literal `$`; any other `$` in a body is an error. Only
bodies are templates: an argument's own text is never scanned.

Any other `${...}` is an expression over the macro's parameters, computed each
time the body is instantiated. Where a reference may stand, it stands: a whole
string gives its value, of any type, and inside text or a key it is spliced, a
string, an integer or a boolean.

```toml
[macros.Show]
params = { button = "int" }
body = { button = "$button", delay_ms = "${100 + button * 200}", pad = "pad${button % 4 + 1}" }
```

- **Values** are integers, floats, booleans, strings, and the tables and
  arrays arguments hold. A number is written as the parser reads one, unsigned
  (`7`, `0x1F`, `1.5`, `1e3`), a string between single quotes with no escapes
  (`'boss'`), and `true` and `false` as themselves.
- **A parameter reads as its type**: a `float` parameter is a float however its
  argument was written, and an `any` parameter, an element and a field are what
  was written.
- **Arithmetic**, `+ - * / %` and a leading `-`. Integers are 64-bit and
  checked: an overflow and a division by zero are errors, and `/` and `%`
  between integers truncate toward zero. A float on either side makes a float,
  each operation rounded alone, and a result that is not finite is an error.
- **Comparison**, `== != < <= > >=`, of two numbers or two strings, and for
  the first two of two booleans. `&&`, `||` and `!` take booleans and compute
  no more than they need, and `c ? a : b` computes one of its two.
- **Parts**: `t.name` is a table's field, `a[i]` an array's element counted
  from zero, and `t[key]` a field under a computed key. A field the table lacks
  and an index outside the array are errors.
- **Functions**: `abs(x)`; `min` and `max` of two to eight, a float among them
  making the result one; `len(array)`; `range(n)`, `range(from, to)` and
  `range(from, to, step)`, an array of integers that leaves `to` out;
  `str(x)`, an integer or a boolean as text; `ord(s)`, the code point of a
  one-character string; `pi()`. A name is a function only before its `(`, so a
  parameter may share it.

There are no loops and no functions of an author's own: a macro is the function
and `each` the loop. Nothing computed depends on the machine: no operation is
fused with another, a float is never written into text, and the functions whose
results differ between architectures are left out.

Any table with a `macro` key is an invocation; its other keys are arguments,
checked against the parameters' types. Bodies may invoke other macros and
arguments may be invocations: arguments are expanded where they are written,
then bound, then the body is substituted and expanded in turn. Where an
invocation stands decides what it becomes:

- a value: the expansion;
- an array element: an array expansion spliced into the array, any other one
  element;
- an array element holding `each`: an expansion for each element of the arrays
  in `each`, every one spliced or appended so. `each` anywhere else is an error.

`each` is a table of arguments, at least one, read once they are expanded:

- An array is zipped: an element to an expansion, each checked against the
  parameter's type. The arrays are all of one length.
- Any other value is shared: every expansion takes it, exactly as it takes an
  argument written beside `each`, and it is checked against the parameter's
  type itself.
- With no array in it, `each` expands once.
- A parameter named in `each` and also given beside it is an error.
- An array in `each` is always zipped, whatever its parameter's type: one that
  every expansion takes whole, for an `array` or `any` parameter, is written
  beside `each`.

```toml
[macros.Note]
doc = "One note: pos, deg, dur in steps, vel"
params = { pos = "int", deg = "int", dur = "int", vel = "float" }
defaults = { dur = 1, vel = 0.5 }
body = { pos = "${pos}", deg = "${deg}", dur = "${dur}", vel = "${vel}" }

[[track]]
instr = "lead"
event = [{ macro = "Note", each = { pos = [0, 4, 8], deg = [0, 2, 4], vel = 0.8 } }]
```

A table may also hold `expand`: an invocation, or an array of them, where
`each` may stand as in any array. Each must expand to a table, and the table
holding `expand` takes that table's keys beside its own, so one invocation
writes several keys of a table:

```toml
[macros.Leg]
params = { name = "string", i = "index", to = "string" }
body = { "$name$i" = { parent = "Root", target = "$to" } }

[states]
Idle = { parent = "Root" }

[[states.expand]]
macro = "Leg"
name = "Hook"
each = { to = ["Aim", "Fire"] }
```

`states` then holds `Idle`, `Hook0` and `Hook1`. Where two of them hold a table
under one key, the table's own or an expansion's, the two merge key by key, at
any depth, so a block at a document's root brings its states and its region to
tables the document writes too; any other two values under one key are an error
that names the key. A body's tables take `expand` as a document's do. The key is
reserved as `macro` and `each` are: no parameter has the name, an invocation and
an `each` do not hold it, and arguments do not spell it.

A default is checked as written, so one that invokes is a `table` or `any`
parameter's. It expands when its parameter is used and is one value there, as
the same invocation given as an argument is, checked again against the
parameter's type; one that holds `each` is refused. A document built in Go may
hold any integer or float type where the parser gives `int64` and `float64`.

A macro that is one invocation of another is written over it: `base` names the
other, `with` holds the arguments it fixes.

```toml
[macros.Line]
doc = "A line on instr: a note per pos and deg, at one vel or at one each"
params = { instr = "string", pos = "array", deg = "array", vel = "any", follow = "bool" }
defaults = { vel = 0.5, follow = true }
body = { instr = "${instr}", follow_chord = "${follow}", event = [
  { macro = "Note", each = { pos = "${pos}", deg = "${deg}", vel = "${vel}" } },
] }

[macros.Lead]
doc = "A lead line in absolute degrees of the key"
base = "Line"
defaults = { instr = "lead" }
with = { follow = false }

[macros.Stab]
doc = "One note of the key on a beat"
base = "Lead"
params = { beat = "int", deg = "int" }
with = { pos = ["${beat}"], deg = ["${deg}"] }
```

- A definition has `body` or `base`, never both, and `with` only beside `base`.
- `base` is a macro's name as written, never a template: one of the same
  document's macros, whatever the order of their names, or one the set already
  holds. A base a later `Define` brings is unknown, and a macro that is its own
  base through any chain is an error.
- `with` holds arguments of the base and nothing else: each key is a parameter
  of the base, so neither `macro` nor `each`.
- The macro's parameters are the base's that `with` does not set, left open
  with the base's type and default, and those its own `params` declares: new
  names, or names `with` sets, where the base's parameter is fixed and the
  macro's own stands under the name, of whatever type it declares (`deg` above,
  an array to `Lead` and an integer to `Stab`). Declaring a name the base leaves
  open is an error.
- `defaults` gives or replaces the default of any of those parameters, checked
  against that parameter's type, and `docs` its line: an open parameter keeps
  the base's until the macro gives another. `order` is the macro's own.
- `with` is a template as a body is: `${name}` names any of the macro's
  parameters. A value in it written without `$` that invokes nothing is checked
  against the base's type when the definition is read; any other is checked at
  expansion, as an argument is.
- The macro expands exactly as the body `{ macro = <base>, <with>, p = "${p}"
  for each open parameter p }` would: at that body's cost, one invocation deeper
  than its base, and refused where that body is, the error naming `with` for
  `body`. An open parameter left out is so passed its default, and one that
  invokes expands there.

Definitions are checked when read: a name that is no identifier, an unknown key,
an unknown type, a default of the wrong type, a reference or an expression
naming no parameter, an expression that cannot be read, a parameter the
definition declares and no template of it names, and a `base` or `with` breaking
a rule above are errors before any use. A body is read once, into the template
every invocation instantiates, so an expansion costs what it reads and writes:
the document, and the values it writes. Expansion is a pure function of the
documents given, so equal bytes expand to equal trees.

`ExpandOrigin` is `ExpandIn` that also returns an `Origin`: where the document
wrote each part of the result. `Key` and `Element` walk it as a path walks the
result. `Element` gives the index of the element the document wrote, which the
elements one invocation spliced in or gave under `each` share, and `Invoked`
says an invocation wrote the part, so nothing under it is the document's. For a
key an `expand` wrote, `Expand` says which invocation: its place in the key's
array, -1 where it stands there alone, and how many tables above the key's own
the one holding `expand` is; a key another of them merged in below has an
origin of its own, so the deepest on a path is the key's writer. A nil `Origin` is a part written as it stands. A
fault found in a decoded result is so placed on what its author wrote:

```go
out, origin, err := set.ExpandOrigin(nil, doc) // nil: a budget of its own
written, at := origin.Key("states").Key("A").Key("on_enter").Element(4)
// written is on_enter's element as the document counts it; at.Invoked() says
// an invocation stands there
```

`Check` judges a set every `Define` has been given: what its bodies and defaults
invoke by a name written out. A macro the set lacks, an argument the macro does
not take, one written out of the wrong type, a required one left out, `each`
where no array holds it, and a macro that always reaches itself are errors
there, under an `expand` as anywhere, where `Expand` reports them only for a
document that reaches them. A name spelled from arguments is not judged.
`ExpandDocument` holds its document's whole set, and checks it so before it
expands.

`Macros` lists a set's macros for a tool, in the order of their names: each
`Macro` with its `doc` line and its base, and its parameters in their places,
each `Param` with its line, its type, its default as written or that it is
required, and whether its base left it open. What it returns is the caller's
own.

`Expand` does not modify its document, and its result shares no table or array
with the document or the set: writing over a result reaches neither. Arrays come
back as `[]any`, whatever form the parser gave them. `Define` leaves its
document as it was, keeps a copy of the `[macros]` it read, and returns the
document without them, which shares the document's other values. That remainder
is what `Expand` takes: it refuses a document still holding `[macros]`, so a
file meant only to invoke cannot define. The zero `Set` is an empty one. Once
defined a set is only read, so any number of goroutines may expand and fold
through it; `Define` is not for concurrent use.

A document may come from a peer, so every expansion is bounded, and passing a
bound is an error:

- a macro reached again through its own expansion, and invocations nested
  deeper than 32, a base being one;
- `Set.MaxValues` values written by one `Expand`, `DefaultMaxValues` (2^18)
  when zero: each value a body writes, a copied argument's or default's among
  them. An expression is charged as it computes: a value for each term, each
  time, and a table or an array it gives is copied and charged as a placed
  argument is. A `range` is built only where an array is taken from it, its
  elements charged first: its length and its elements are read without it.
  Text costs its length: a value more for each 256 bytes a text or a spelled
  key writes, and for each 256 a comparison of two strings reads.
  `ExpandIn` spends a `Budget` in that budget's place: the documents
  expanded under one `Budget` share its `Max`, and its `Spent` is what they
  wrote. A loader whose files must be bounded together passes them one; a
  nil `Budget` is one of the call's own;
- a result nested deeper than 1000 levels, which is what `Decode` and `Marshal`
  take, and a document nested so before it expands, its invocations among
  them, one the argument of the next;
- a macro of more than 64 parameters, those a base leaves open among them;
- an expression of more than 256 terms or nested deeper than 32, and a text
  or a key of more than 64 references, each refused where it passes the bound
  as it is read, and a `range` of more than 2^16 elements;
- more than 2^16 parameters left open by bases through one set: each costs its
  macro what a declared one does, and its document nothing.

An error names the invocation path through every macro involved,
`states.A: macro "Tower": body.on_enter[0]: unknown macro "Emit"`, each key as a
document writes it, and `with` for `body` in a macro over a base. What it quotes
of a document is cut to 32 bytes and a path to 64 steps, so an error stays small
whatever the document.

That error is an `*Error`, which holds what its text spells. `Path` is the way
down the document to the invocation, a string a key and an int an element's
index as written. `Err` is the fault there: an `*Error` again for the macro
entered, its `Macro` named and its `Path` the way down the definition, and so
on to what is wrong. One from `Define` or `Check` starts at its macro, so a
loader of several files can name the one that defines it:

```go
var fault *macro.Error
if errors.As(err, &fault) && fault.Macro != "" {
    // a definition's own: under macros.<fault.Macro>, at fault.Path
}
```

`Fold` is the inverse of `Expand`: given an expanded value, a whole document or
a part of one, it returns the value with every part that an invocation of one of
the set's macros expands to replaced by that invocation, a table holding `macro`
and its arguments. What no macro expands to stays as it is, which is never an
error.

```go
value, err := set.Expand(doc)
folded, err := set.Fold(value) // expands to value again
```

- **Where it looks.** At every level: each table, and each run of an array's
  elements. A run that a macro whose body is an array expands to becomes one
  element; an array is never an invocation as a whole.
- **Through bodies.** A body is matched as what it expands to, through the
  macros it invokes and any base. `each` reads backwards: an argument comes
  back as one value where every expansion agrees and the parameter takes one,
  and as an array where they differ or the parameter is an `array`.
- **Which.** The fewest values written, counted as below, a table, an array
  and a scalar each one: a macro over a base before its base, and a table left
  a table where its own folded parts write fewer than an invocation of the
  whole. An invocation that writes as many as the table it replaces stands.
  Then the fewest arguments, then the first name, so one value always folds
  one way.
- **Defaults.** An argument equal to its parameter's default is left out.
- **Computed values.** What a body computes is checked, never solved for: once
  the rest of the body has bound its parameters, the expression is computed and
  compared. A parameter only expressions read is so left to its default: its
  macro folds where the value is what the default computes, and nowhere else,
  and with no default, or a table read only through its fields, not at all. A
  column an `each` computes is computed once, after the fields beside its
  array have been read, and a key an expression spells from the other fields
  of its table. An `index` is its place in a body's own `each`, and is written
  as an argument only where it is not the place.
- **The same value.** A fold's expansion is its value again under one rule,
  made for what `Marshal` writes of a Go struct, where a field at its zero
  value is absent and a float field writes `1.0` where a body wrote `1`:
  - the expansion may hold a key the value leaves out, where it holds a zero
    value: `0`, `0.0`, `false`, `""`, an empty array, or a table of nothing
    else;
  - an integer and the float of exactly its value are one number.

  It is never read the other way: a fold drops no key its value holds. In
  counting, a key holding a zero costs nothing in the value, there or not, and
  what it writes in a body, so a struct's shape folds to the invocations its
  expansion does, one that spells such a zero included. A table that holds no
  table and no array, or a run of such tables, costs only what it holds, so
  none is written as an invocation of more values. A zero left out of an `any`
  parameter is written `0`, unless a value that is there says which zero it is.
- **Checked.** What a fold writes, the expander itself expands, and the result
  is compared with the value under that rule before `Fold` returns. An
  invocation that does not come back is dropped and its part left as it was.
- **A fixed point.** Folding a fold's expansion gives the fold again.
- **Left alone.** A body that invokes by a name spelled from arguments
  (`"${theme}Fg"`); a value computed from a parameter nothing else in the body
  gives; a table that takes keys from an `expand`, which a fold neither reads
  back nor writes; text around more than one reference still unknown, whose
  split nothing settles; an `each` written as one reference; a table holding
  nothing but zero values; and macros the set does not hold. A run of single
  elements is not gathered into one invocation with `each`: only a body's own
  `each` is read back.

`Fold` does not modify its value, and its result shares no table or array with
the value or the set; arrays come back as `[]any`. It spends no caller's budget,
and what it writes expands within `Set.MaxValues`. It refuses what `Expand`
refuses, a value holding `[macros]` or nested deeper than 1000 levels, and it is
bounded: a fold takes at most 64 steps, a value read, compared or written or a
term computed, for each value of its input times each value and term the set's
macros hold, and passing that is an error.

## Deliberate subset and deviations

- Datetime syntax is unsupported. Use quoted strings and parse them in the
  application; this package does not handle `time.Time` or custom marshal hooks.
- Literal strings and multiline strings, digit separators, and `inf`/`nan` are
  unsupported. A string is written in double quotes, a backslash in it as `\\`:
  `"C:\\dir"`, or `"C:/dir"`.
- Decimal integer keys (including quoted keys, optional signs and values beyond
  int64) are forbidden. This restriction also applies to the encoder.
- String escapes invalid in every TOML version are preserved verbatim as a
  documented relaxation.
- Explicit table headers may reopen existing tables, and dotted keys may extend
  a table a header defined. Inline tables cannot be extended later.
- Inline tables allow newlines and trailing commas. Arrays require commas,
  including between lines. Top-level statements require newline separation.
- Signed radix integers and uppercase radix prefixes are accepted extensions.
- Leading zeros are accepted in decimal numbers; `0123` means decimal 123,
  not octal. Use `0o123` for octal.
- Embedded struct fields are not promoted. Custom marshal interfaces are not
  supported. Decode input containers are the parser's generic maps/slices.

## License

BSD-3-Clause
