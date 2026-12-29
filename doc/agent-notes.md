# Agent Notes

What agents working on toml learned that no rule in [AGENTS.md](../AGENTS.md)
and nothing in the [README](../README.md) states: facts that cost a session an
hour to rediscover, and how to check them. Read it before starting. When a task
teaches you one, add it in the same PR, one bullet under its topic; delete a
note that proves wrong or that a document now states, and link the document
instead.

## The macro expander

- What `expander` holds is taken to leak, so a pointer kept in it moves its
  target to the heap: a `*call` there costs an allocation an invocation, a
  `*Budget` one an `Expand`. Copy the value in and write it back after the
  walk. `BenchmarkExpand` allocates 9,676 times an expansion; a change that
  adds none keeps that figure.
- The compiler reads `Define`'s own copy of `[macros]`, which holds no
  `[]map[string]any`: a template's static value is `[]any` all the way down,
  and the fold's comparisons (`same`, `nth`, `splice`) read nothing else.
- An expression's `scope` is a struct that holds the expander or the folder,
  never an interface: a method called through one moves the expander to the
  heap, an allocation an `Expand`.
- A `range` is a `series` until an array is taken from it. Built where it is
  read, a fold that tries an `each` from every position of a long array
  computes the range at each of them and passes its bound.
- A fit `found` writes wrong fails no test by name: the whole result does not
  expand back, the fold runs again with every fit expanded, and the value
  comes back unfolded, or as `fold exceeds` its steps on a long array.
- The fuzz targets change a seed's bytes, which seldom leaves a document that
  still defines. A panic in the fold and two folds that fold again were found
  by building whole sets at random, macros of every form and a document that
  invokes them, and by changing a seed's parsed tree a value at a time, each
  checked as the targets check.
- An error's steps gather in a `trail`, innermost first, and `in` closes them
  into the `*Error` a caller reads. A new exported call that returns an
  expansion's or a definition's error closes it so: left open it is a `*trail`,
  which `errors.As` does not find as an `*Error`.
- A fuzz seed that does not define tests nothing: both targets return at the
  first refusal. A seed with a parameter no template names, or a macro name
  that is no identifier, is such a seed.
- On a shared machine `BenchmarkExpand` and `BenchmarkFold` vary by a third
  from run to run. Compare allocations, and take times back to back, several
  rounds each.

## The parser and the Document

- A `Token` is seven words and is returned through memory: each call it passes
  through copies it. Fill it in place (`Lexer.scan`), and assign a struct that
  holds a pointer a field at a time: assigned whole it goes through the
  collector's bulk barrier while it marks, which on one pinned core is most of
  an allocating benchmark.
- The tests call unexported names (`statement.path()`, `d.stmts`, `d.inline`,
  `d.foot`, `same`, `with`, `value`, `bom`, `Key.under`, `reaches`), and
  FuzzDocument keeps `c.stmts` and `c.Tree()` across an edit: an edit makes a
  new Document's slices and never rewrites the old ones. `Rename` plans against
  the document as it stands and changes nothing before its one parse.
- A decode into a map destination names whichever fault the map ranges to
  first, so two runs of one binary disagree: compare such errors as sets.
- `Delete` matches a key by its spelling, so a key holding a byte that is no
  UTF-8 matches the statement spelled with U+FFFD there (`spelled`).
- A change to the lexer, the parser, the Document or the decoder is held to the
  last release by a property test kept outside the tree: both packages, the
  release's copied under another import path, are fed the same generated and
  mutated documents, and every result, error text and edited byte must agree.
- Keys and strings are cut from buffers of up to 1 KB (`chunk` in lexer.go), so
  a string kept from a tree that is dropped keeps its neighbors' bytes too.
- A statement's path leaves out the index of an array of tables, so one path
  names a key of every table of the array, which `Delete` relies on. Code that
  must name one value narrows the statements with `span`, as `Set` does, or
  reads each table's statements from its header to the next, as `Rename` does:
  `lookup` walks tables alone, `reaches` the tables of arrays too.
- `Line` reads the grammar a second time (`finder`, parser.go), with each of
  Parse's refusals of the text: a rule added to the parser goes there too, and
  FuzzParse fails where one is missing. What Parse refuses for the keys alone
  is named in the test's `collides`, by the error's first words.
- A text whose keys collide is read as written: the key that is the path's
  decides, the first of two, and the tests hold that. A branch that would
  choose further, clearing the line at an array of tables no index chose,
  changes nothing a document that parses shows, and a mutant of it survives.
- A lexer whose reader takes positions alone is `bare`: a lean one copies every
  key and string into its words. `BenchmarkLine` allocates nothing, and a
  change that adds a Literal shows there and in `BenchmarkFormat`.
- What a struct holds beside a `Lexer` is taken to leak, as a token is filled
  through a pointer: a `[]any` path kept in `finder` moved each string step of
  a caller to the heap, 16 B a step, which no benchmark with a path built
  ahead shows. The path is an argument of each method.
- A dotted key respelled where it stands cannot name a place inside a value
  written inline: it is a `duplicate key` beside the table's own key, or
  `cannot extend inline table`. `Rename` moves such a key, and a header, into
  the value.
- A key that leaves an inline table takes the lines above it and its line's
  end, unless it shares that line: `emit` hands them to the part beside it.
  What stands between its value and its comma, a comment where the comma is on
  a later line, goes with it always. `Rename` asks no rule which: it counts the
  comments of each inline table it writes again, before and after, less those
  inside a value that leaves, and carries that many of those it reads beside
  the key, the lines above it and all from its value's end to its line's end.
- `Delete` leaves `a = {}` where the last dotted key of a table goes from an
  inline table: `missing` writes what the keys kept no longer set. `redo`
  repeats that for the keys a rename takes out.
- FuzzDocument takes an error from a rename only where `renamedTree`, the rule
  on values, refuses. While it let every rename into an inline table fail, a
  fault there went unseen. Mutated bytes seldom build such layouts: write
  generated documents (dotted keys under headers, inline tables in inline
  tables, arrays whose tables differ) to `testdata/fuzz/FuzzDocument` for a
  run, and try every key against every name.
- `place` is `find`'s rule kept for many keys in one pass: a change to where
  `Set` adds a key goes to both. The property test outside the tree holds
  them equal: where the last release renamed, every byte agrees.
- `layout` takes a statement by its tokens, the last of them before its line's
  end. `laid` hands it a laid-out statement's end less the newline.
- `replace` keeps the text an edit built, clipped, and copies it only to take a
  CRLF out: `Bytes` has no capacity past its length. The property test outside
  the tree compares capacities too, and the release's copy had the allocator's
  rounding: there `Bytes` is compared by content.
- A struct holding a pointer beside a field that reaches the heap takes the
  pointer's target there: `scene` held the plan, an allocation a rename. The
  plan holds its Document so: one a caller keeps by value moves to the heap.
