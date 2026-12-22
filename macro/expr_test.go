package macro

import (
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// An expression computes from its macro's parameters wherever a reference may
// stand: as a whole value, which keeps its type, spliced into text or a key, as
// an invocation's name, argument or each, and in a with.
func TestAnExpressionComputesFromItsParameters(t *testing.T) {
	equal(t, expand(t, `
[macros.Show]
params = { button = "int", loud = "bool", name = "string" }
defaults = { loud = false, name = "a" }
[macros.Show.body]
delay_ms = "${100 + button * 200}"
"pad${button + 1}" = "${button % 2 == 0 ? 'even' : 'odd'}"
text = "b$button-${str(button * 2)}"
both = "${loud && button > 2 || name == 'z'}"
least = "${min(button, 3)}"
most = "${max(button, 3, 2)}"
dist = "${abs(button - 10)}"
code = "${ord(name)}"
neg = "${-button}"
not = "${!loud}"
grouped = "${(1 + 2) * 3}"
steps = "${range(0, button * 4, 4)}"
back = "${range(3, 0, -1)}"

[macros.Pick]
params = { big = "bool", n = "int" }
body = [{ macro = "${big ? 'Large' : 'Small'}", each = { i = "${range(n)}" } }]
[macros.Large]
params = { i = "int" }
body = { large = "$i" }
[macros.Small]
params = { i = "int" }
body = { small = "${i * 10}" }
[macros.Twice]
base = "Small"
params = { k = "int" }
with = { i = "${k * 2}" }

[out]
row = [{ macro = "Show", each = { button = [1, 4] } }]
picked = [{ macro = "Pick", big = false, n = 2 }]
twice = { macro = "Twice", k = 3 }
turn = { macro = "Small", i = 0 }
`), `
[out]
picked = [{ small = 0 }, { small = 10 }]
twice = { small = 60 }
turn = { small = 0 }
[[out.row]]
delay_ms = 300
pad2 = "odd"
text = "b1-2"
both = false
least = 1
most = 3
dist = 9
code = 97
neg = -1
not = true
grouped = 9
steps = [0]
back = [3, 2, 1]
[[out.row]]
delay_ms = 900
pad5 = "even"
text = "b4-8"
both = false
least = 3
most = 4
dist = 6
code = 97
neg = -4
not = true
grouped = 9
steps = [0, 4, 8, 12]
back = [3, 2, 1]
`)
	for _, c := range [][2]string{
		{`"v${x / 2.0}"`, `a float cannot be part of a string`},
		{`"${x + 'a'}"`, `want numbers, got int and string`},
		{`"${x ? 1 : 2}"`, `want bool, got int`},
		{`"${x + y}"`, `undeclared parameter "y"`},
		{`"${sqrt(x)}"`, `unknown function "sqrt"`},
		{`"${x > 1 ? 2}"`, `? without :`},
		{`"${(x + 1}"`, `missing )`},
		{`"${x + }"`, `unexpected "}"`},
		{`"${x +"`, `unterminated ${`},
		{`"${abs(x, 1)}"`, `abs takes 1, not 2 arguments`},
		{`"${ord('ab') + x}"`, `ord wants a string of one character`},
	} {
		refuse(t, "[macros.M]\nparams = { x = \"int\" }\nbody = "+c[0]+"\n[out]\nv = { macro = \"M\", x = 1 }\n", c[1])
	}
}

// A parameter's type decides what an expression reads: a float parameter is a
// float however it was written, an any parameter what was written. Between
// integers / and % truncate toward zero, and a float among min's or max's
// arguments makes the result one.
func TestAParametersTypeDecidesWhatAnExpressionReads(t *testing.T) {
	equal(t, expand(t, `
[macros.K]
params = { vel = "float", n = "int", raw = "any" }
defaults = { vel = 1 }
[macros.K.body]
half = "${vel / 2}"
third = "${n / 3}"
rem = "${n % 3}"
as_written = "${raw / 2}"
mixed = "${n + 0.5}"
least = "${min(n, 1.5)}"
most = "${max(1, 1.0)}"
[out]
a = { macro = "K", n = 7, raw = 1 }
b = { macro = "K", vel = 3, n = -7, raw = 1.0 }
`), `
[out]
a = { half = 0.5, third = 2, rem = 1, as_written = 0, mixed = 7.5, least = 1.5, most = 1.0 }
b = { half = 1.5, third = -2, rem = -1, as_written = 0.5, mixed = -6.5, least = -7.0, most = 1.0 }
`)
	// true and false are the booleans wherever an expression may stand, alone
	// between braces too, but where a parameter has the name
	equal(t, expand(t, `
[macros.B]
params = { "false" = "int" }
body = { yes = "${true}", own = "${false}", not = "${!true || false > 1}" }
[out]
v = { macro = "B", "false" = 2 }
`), `
[out]
v = { yes = true, own = 2, not = true }
`)
}

// A number in an expression is written as the parser reads one, unsigned, and
// is the value the parser gives: what the parser refuses an expression does.
func TestANumberInAnExpressionIsTheParsersOwn(t *testing.T) {
	for _, lit := range []string{"0", "7", "010", "0x1F", "0o17", "0b101", "1.5", "1e3", "1.5e-3", "2E+2", "9223372036854775807"} {
		got := expand(t, "[macros.L]\nbody = \"${"+lit+"}\"\n[out]\nv = { macro = \"L\" }\n")["out"].(map[string]any)["v"]
		if want := parse(t, "v = "+lit+"\n")["v"]; !reflect.DeepEqual(got, want) {
			t.Errorf("${%s} is %T %v, and the parser's is %T %v", lit, got, got, want, want)
		}
	}
	for _, lit := range []string{"1_000", "0x", "0b2", ".5", "1e", "inf", "nan", "0x1p4", "9223372036854775808", "1e999"} {
		if _, err := ExpandDocument(parse(t, "[macros.L]\nbody = \"${"+lit+"}\"\n")); err == nil {
			t.Errorf("${%s} was read", lit)
		}
	}
}

// A field of a table and an element of an array are read from an argument:
// by name, by an index counted from zero, or by a key that is computed.
func TestAFieldOrAnElementIsReadFromAnArgument(t *testing.T) {
	const cell = `
[macros.Cell]
params = { at = "table", hp = "array", rank = "int", colors = "table", theme = "string" }
defaults = { hp = [10, 20, 30], colors = { cave = { fg = 7 }, sky = { fg = 9 } }, theme = "cave" }
[macros.Cell.body]
x = "${at.x}"
hp = "${hp[rank - 1]}"
second = "${at.legs[1].y}"
fg = "${colors[theme].fg}"
last = "${hp[len(hp) - 1]}"
legs = "${at.legs}"
`
	equal(t, expand(t, cell+`
[out]
c = { macro = "Cell", at = { x = 3, legs = [{ y = 1 }, { y = 2 }] }, rank = 2 }
`), `
[out]
c = { x = 3, hp = 20, second = 2, fg = 7, last = 30, legs = [{ y = 1 }, { y = 2 }] }
`)
	for _, c := range [][2]string{
		{`at = { x = 3, legs = [{ y = 1 }, { y = 2 }] }, rank = 4`, `body.hp: expression "hp[rank - 1]": index 3 is outside an array of 3`},
		{`at = { legs = [{ y = 1 }, { y = 2 }] }, rank = 1`, `expression "at.x": no field "x"`},
		{`at = { x = 3, legs = [] }, rank = 1`, `index 1 is outside an array of 0`},
		{`at = { x = 3, legs = [{ y = 1 }, 2] }, rank = 1`, `int has no field "y"`},
		{`at = { x = 3, legs = [{ y = 1 }, { y = 2 }] }, rank = 1, theme = "sea"`, `no field "sea"`},
	} {
		refuse(t, cell+"[out]\nc = { macro = \"Cell\", "+c[0]+" }\n", c[1])
	}
	refuse(t, "[macros.M]\nparams = { hp = \"array\" }\nbody = \"${hp[1.5]}\"\n[out]\nv = { macro = \"M\", hp = [1] }\n", `an index is an integer, got float`)
}

// An expression holds at most 256 terms and nests at most 32 deep, and one that
// holds more is refused where the bound is passed, whatever follows.
func TestAnExpressionsSizeIsBoundedAsItIsRead(t *testing.T) {
	sum := func(n int) string { return strings.TrimSuffix(strings.Repeat("1+", n), "+") }
	nested := func(n int) string { return strings.Repeat("(", n) + "1" + strings.Repeat(")", n) }
	for _, c := range []struct{ name, expr, want string }{
		{"255 terms", sum(128), ""},
		{"257 terms", sum(129), "more than 256 terms"},
		{"257 terms and then no expression", sum(200) + " @ " + strings.Repeat("x", 1<<16), "more than 256 terms"},
		{"32 deep", nested(maxExprDepth), ""},
		{"33 deep", nested(maxExprDepth + 1), "nests deeper than 32"},
	} {
		_, err := ExpandDocument(parse(t, "[macros.M]\nbody = \"${"+c.expr+"}\"\n"))
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: got %.200v, want %q", c.name, err, c.want)
		}
	}
}

// What an expression computes is charged to the expansion's budget as it is
// computed: a term each time it is, and a range's elements before they are
// built, which is where an array is taken from it and nowhere before.
func TestWhatAnExpressionComputesIsCharged(t *testing.T) {
	const doc = "[out]\nv = [{ macro = \"M\", each = { n = [1, 2, 3, 4, 5, 6, 7, 8, 9, 10] } }]\n"
	_, plain, err := through(t, "[macros.M]\nparams = { n = \"int\" }\nbody = \"$n\"\n"+doc)
	_, computed, cerr := through(t, "[macros.M]\nparams = { n = \"int\" }\nbody = \"${n + 0}\"\n"+doc)
	if err != nil || cerr != nil || computed-plain != 30 {
		t.Fatalf("ten values cost %d as they stand and %d computed from three terms (%v, %v)", plain, computed, err, cerr)
	}
	for _, c := range [][2]string{
		{`"${range(65536)}"`, "expansion exceeds 1000 values"},
		{`"${` + strings.Repeat("len(range(65536)) + ", 50) + `range(65536)[65535]}"`, ""},
		{`"${range(65537)}"`, "range of more than 65536 elements"},
		{`"${range(0, 9223372036854775807, 1)}"`, "range of more than 65536 elements"},
		{`"${range(1, 2, 0)}"`, "range steps by zero"},
	} {
		s := Set{MaxValues: 1000}
		rest, err := s.Define(parse(t, "[macros.M]\nbody = "+c[0]+"\n[out]\nv = { macro = \"M\" }\n"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Expand(rest); c[1] == "" && err != nil || c[1] != "" && (err == nil || !strings.Contains(err.Error(), c[1])) {
			t.Errorf("%.60s: got %v, want %q", c[0], err, c[1])
		}
	}
}

// A table or an array an expression gives is a copy, counted and measured as a
// placed argument is: no two places share it, a document that doubles it runs
// out of budget, and a result is no deeper for it than a result may be.
func TestAComputedTableOrArrayIsACopy(t *testing.T) {
	var s Set
	doc, err := s.Define(parse(t, `
[macros.M]
params = { xs = "array", at = "table" }
defaults = { xs = [1, [2]] }
body = { a = "${(xs)}", b = "${true ? xs : xs}", c = "${at.cell}", d = "${xs[1]}", e = [{ macro = "N", each = { v = "${at.list}" } }] }
[macros.N]
params = { v = "any" }
body = "$v"
[out]
v = { macro = "M", at = { cell = { k = [3] }, list = [[4], { l = 5 }] } }
`))
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.Expand(doc)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := clone(first)
	held := map[uintptr]bool{}
	hold(t, held, first)
	hold(t, held, doc)
	scribble(first)
	if second, err := s.Expand(doc); err != nil || !reflect.DeepEqual(any(second), want) {
		t.Fatalf("writing over the result changed the next expansion: %v", err)
	}

	bomb := `{ macro = "D", a = [1] }`
	for range 24 {
		bomb = `{ macro = "D", a = ` + bomb + ` }`
	}
	small := Set{MaxValues: 2000}
	if doc, err = small.Define(parse(t, "[macros.D]\nparams = { a = \"array\" }\nbody = [\"${(a)}\", \"${(a)}\"]\n[out]\nv = "+bomb+"\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := small.Expand(doc); err == nil || !strings.Contains(err.Error(), "expansion exceeds 2000 values") {
		t.Fatalf("a doubling document of %d bytes: %v", len(bomb), err)
	}

	deep := strings.Repeat("[", 990)
	shut := strings.Repeat("]", 990)
	refuse(t, "[macros.M]\nparams = { a = \"array\" }\nbody = "+deep+"\"${(a)}\""+shut+"\n[out]\nv = { macro = \"M\", a = "+deep+shut+" }\n", "nests deeper than "+strconv.Itoa(maxNesting))
}

// Integers are checked and floats stay finite: an overflow, a division by zero
// and a float past the largest are errors, never a wrapped or infinite value.
func TestArithmeticRefusesWhatItCannotHold(t *testing.T) {
	for _, c := range [][2]string{
		{`"${9223372036854775807 + n}"`, "integer overflow"},
		{`"${-9223372036854775807 - 1 - n}"`, "integer overflow"},
		{`"${4611686018427387904 * (n + 1)}"`, "integer overflow"},
		{`"${(-9223372036854775807 - n) / -1}"`, "integer overflow"},
		{`"${abs(-9223372036854775807 - n)}"`, "integer overflow"},
		{`"${n / (n - 1)}"`, "division by zero"},
		{`"${n % (n - 1)}"`, "division by zero"},
		{`"${1.5 / (n - 1)}"`, "division by zero"},
		{`"${1e308 * (n + 9)}"`, "float overflow"},
		{`"${1.5 % n}"`, "% wants integers"},
	} {
		refuse(t, "[macros.M]\nparams = { n = \"int\" }\nbody = "+c[0]+"\n[out]\nv = { macro = \"M\", n = 1 }\n", c[1])
	}
	equal(t, expand(t, "[macros.M]\nparams = { n = \"int\" }\nbody = [\"${(-9223372036854775807 - n) % -1}\", \"${-9223372036854775807 - n}\"]\n[out]\nv = [{ macro = \"M\", n = 1 }]\n"),
		"[out]\nv = [0, -9223372036854775808]\n")
}

// A fold checks a computed value once the rest of its body has bound its
// parameters, wherever in the body the two stand and through an invocation,
// and reads an each's computed column after the fields beside it, so what
// folds does not turn on how a body's keys sort.
func TestAComputedValueIsCheckedOnceItsBodyHasBoundItsParameters(t *testing.T) {
	folds(t, `
[macros.Early]
params = { n = "int" }
body = { a = "${n * 2}", z = ["$n"] }
[macros.Late]
params = { n = "int" }
body = { kind = "late", a = ["$n"], z = "${n * 2}" }
[macros.Deep]
params = { n = "int", side = "string" }
body = { kind = "deep", in = { v = "${n + 1}", id = "${side}_${n + 1}" }, n = ["$n"] }
[macros.Keyed]
params = { n = "int" }
body = { kind = "keyed", n = "$n", "k${n % 2}" = [true] }
[macros.Inner]
params = { k = "int" }
body = { v = "${k * 2}" }
[macros.Outer]
params = { n = "int" }
body = { kind = "outer", a = { macro = "Inner", k = "${n + 0}" }, z = ["$n"] }
[macros.Steps]
params = { n = "int" }
body = { kind = "steps", a = [{ macro = "Inner", each = { k = "${range(1, n + 1)}" } }], z = ["$n"] }

[doc]
early = { a = 6, z = [3] }
late = { kind = "late", a = [3], z = 6 }
deep = { kind = "deep", in = { v = 4, id = "l_4" }, n = [3] }
keyed = { kind = "keyed", n = 3, k1 = [true] }
outer = { kind = "outer", a = { v = 6 }, z = [3] }
steps = { kind = "steps", a = [{ v = 2 }, { v = 4 }, { v = 6 }], z = [3] }
wrong = { kind = "late", a = [3], z = 7 }
other = { kind = "deep", in = { v = 4, id = "l_5" }, n = [3] }
`, `
[doc]
early = { macro = "Early", n = 3 }
late = { macro = "Late", n = 3 }
deep = { macro = "Deep", n = 3, side = "l" }
keyed = { macro = "Keyed", n = 3 }
outer = { macro = "Outer", n = 3 }
steps = { macro = "Steps", n = 3 }
wrong = { kind = "late", a = [3], z = 7 }
other = { kind = "deep", in = { v = 4, id = "l_5" }, n = [3] }
`)
}

// A parameter only expressions read is never solved for: its macro folds
// where the value is what its default computes, and is left alone elsewhere.
func TestAParameterOnlyExpressionsReadFoldsAtItsDefault(t *testing.T) {
	folds(t, `
[macros.Hit]
params = { pos = "int" }
body = { hit = true, pos = "$pos" }
[macros.Kick]
params = { bars = "int" }
defaults = { bars = 1 }
body = [{ macro = "Hit", each = { pos = "${range(0, bars * 8, 4)}" } }]
[macros.Twice]
params = { n = "int" }
defaults = { n = 2 }
body = { twice = "${n * 2}", tag = "t" }
[macros.At]
params = { at = "table" }
defaults = { at = { x = 1, y = 2 } }
body = { kind = "at", x = "${at.x}", y = "${at.y}" }
[macros.Cell]
params = { cell = "table" }
body = { kind = "cell", x = "${cell.x}" }

[doc]
one = [{ macro = "Kick" }]
two = [{ macro = "Kick", bars = 2 }]
four = { twice = 4, tag = "t" }
six = { twice = 6, tag = "t" }
at = { kind = "at", x = 1, y = 2 }
moved = { kind = "at", x = 5, y = 2 }
cell = { kind = "cell", x = 5 }
`, `
[doc]
one = [{ macro = "Kick" }]
two = [{ macro = "Kick" }, { macro = "Hit", pos = 8 }, { macro = "Hit", pos = 12 }]
four = { macro = "Twice" }
six = { twice = 6, tag = "t" }
at = { macro = "At" }
moved = { kind = "at", x = 5, y = 2 }
cell = { kind = "cell", x = 5 }
`)
}

// A column a range gives is computed once an each and never built to be read:
// a long run folds to its invocation well within the fold's bound, and one
// shorter than the column, which is left as it is, is read once to find so.
func TestALongRunOfAComputedColumnFoldsWithinItsBound(t *testing.T) {
	var s Set
	doc, err := s.Define(parse(t, `
[macros.Tick]
params = { i = "int" }
body = { tick = true, beat = "${i % 4 + 1}" }
[macros.Clock]
params = { n = "int" }
defaults = { n = 4096 }
body = [{ macro = "Tick", each = { i = "${range(n)}" } }]
[doc]
c = [{ macro = "Clock", n = 4000 }]
`))
	if err != nil {
		t.Fatal(err)
	}
	short, err := s.Expand(doc)
	if err != nil {
		t.Fatal(err)
	}
	folded, err := s.Fold(short)
	if err != nil || strings.Contains(fmt.Sprint(folded), "macro:Clock") {
		t.Fatalf("a run of 4000 short of a column of 4096: %.200v (%v)", folded, err)
	}
	if back, err := s.Expand(folded.(map[string]any)); err != nil || !covers(back, short) {
		t.Fatalf("its fold does not expand back: %v", err)
	}

	folds(t, `
[macros.Hit]
params = { pos = "int", vel = "float" }
body = { hit = true, pos = "$pos", vel = "$vel" }
[macros.Run]
params = { n = "int", vel = "float" }
defaults = { n = 16000 }
body = [{ macro = "Hit", each = { pos = "${range(n)}" }, vel = "$vel" }]

[doc]
run = [{ macro = "Run", vel = 0.5 }]
`, `
[doc]
run = [{ macro = "Run", vel = 0.5 }]
`)
}

// An index parameter is an integer whose default is its invocation's place in
// its each, counted from zero, and zero where it stands alone. It may be given
// as any argument is, and a macro over a base passes its own place on.
func TestAnIndexIsAnInvocationsPlaceInItsEach(t *testing.T) {
	const row = `
[macros.Row]
params = { name = "string", i = "index", gap = "int" }
defaults = { gap = 10 }
body = { name = "$name", i = "$i", at = "${(i + 1) * gap}" }
[macros.Tall]
base = "Row"
with = { gap = 50 }
[macros.Grid]
params = { names = "array" }
body = { kind = "grid", rows = [{ macro = "Row", each = { name = "$names" } }] }
`
	equal(t, expand(t, row+`
[out]
rows = [{ macro = "Row", each = { name = ["a", "b", "c"] } }]
alone = { macro = "Row", name = "z" }
given = [{ macro = "Row", name = "y", i = 7 }, { macro = "Row", each = { name = ["p", "q"], i = [5, 6] } }]
tall = [{ macro = "Tall", each = { name = ["s", "t"] } }]
`), `
[out]
rows = [{ name = "a", i = 0, at = 10 }, { name = "b", i = 1, at = 20 }, { name = "c", i = 2, at = 30 }]
alone = { name = "z", i = 0, at = 10 }
given = [{ name = "y", i = 7, at = 80 }, { name = "p", i = 5, at = 60 }, { name = "q", i = 6, at = 70 }]
tall = [{ name = "s", i = 0, at = 50 }, { name = "t", i = 1, at = 100 }]
`)
	refuse(t, strings.Replace(row, "defaults = { gap = 10 }", "defaults = { gap = 10, i = 3 }", 1), `default for "i": an index parameter's is its place`)
	var s Set
	if _, err := s.Define(parse(t, row)); err != nil {
		t.Fatal(err)
	}
	if p := s.Macros()[1].Params[1]; p.Name != "i" || p.Kind != "index" || p.Required || p.Default != nil {
		t.Fatalf("Row's index is listed as %+v", p)
	}
	// A fold binds an index by its place in a body's own each, and writes one
	// only where it is not the place
	folds(t, row+`
[doc]
grid = { kind = "grid", rows = [{ name = "a", i = 0, at = 10 }, { name = "b", i = 1, at = 20 }] }
first = { name = "z", i = 0, at = 10 }
third = { name = "y", i = 2, at = 30 }
skewed = { kind = "grid", rows = [{ name = "a", i = 0, at = 10 }, { name = "b", i = 5, at = 60 }] }
`, `
[doc]
grid = { macro = "Grid", names = ["a", "b"] }
first = { macro = "Row", name = "z" }
third = { macro = "Row", name = "y", i = 2 }
skewed = { kind = "grid", rows = [{ macro = "Row", name = "a" }, { macro = "Row", name = "b", i = 5 }] }
`)
}

// A table's expand is an invocation, or an array of them where each may
// stand, and the table takes the keys of what each expands to beside its own:
// a table meeting a table merges key by key, at any depth, in a document and
// in a body alike.
func TestExpandGivesATableTheKeysOfItsInvocations(t *testing.T) {
	const blocks = `
[macros.Leg]
params = { name = "string", i = "index", next = "string" }
body = { "$name$i" = { parent = "Root", to = "$next" } }
[macros.Route]
params = { name = "string", legs = "array" }
[macros.Route.body]
"${name}Start" = { parent = "Root" }
expand = [{ macro = "Leg", name = "$name", each = { next = "$legs" } }]
[macros.Encounter]
params = { id = "string" }
[macros.Encounter.body]
states = { "${id}Boot" = { parent = "Root" } }
regions = { "$id" = { initial = "${id}Boot" } }
[macros.Pair]
body = [1, 2]
`
	const doc = `
[states]
Hand = { parent = "Root" }
[[states.expand]]
macro = "Route"
name = "Hook"
legs = ["a", "b"]
[[expand]]
macro = "Encounter"
id = "q1"
[one]
kept = 1
expand = { macro = "Leg", name = "Solo", next = "z" }
`
	var s Set
	rest, err := s.Define(parse(t, blocks+doc))
	if err != nil {
		t.Fatal(err)
	}
	got, o, err := s.ExpandOrigin(nil, rest)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, got, `
[states]
Hand = { parent = "Root" }
HookStart = { parent = "Root" }
Hook0 = { parent = "Root", to = "a" }
Hook1 = { parent = "Root", to = "b" }
q1Boot = { parent = "Root" }
[regions]
q1 = { initial = "q1Boot" }
[one]
kept = 1
Solo0 = { parent = "Root", to = "z" }
`)
	// An origin says which invocation of which expand wrote a key, and how many
	// tables above the key's own the expand stands
	for _, c := range []struct {
		at             *Origin
		element, above int
		spread         bool
	}{
		{o.Key("states").Key("Hook1"), 0, 0, true},
		{o.Key("states").Key("q1Boot"), 0, 1, true},
		{o.Key("regions"), 0, 0, true},
		{o.Key("one").Key("Solo0"), -1, 0, true},
		{o.Key("states").Key("Hand"), 0, 0, false},
		{o.Key("states"), 0, 0, false},
	} {
		if element, above, spread := c.at.Expand(); element != c.element || above != c.above || spread != c.spread || spread != c.at.Invoked() {
			t.Errorf("an origin reads element %d, %d above, %v; want %d, %d, %v", element, above, spread, c.element, c.above, c.spread)
		}
	}
	// Where two invocations of one expand write into one table, each key under
	// it is its own writer's: the deepest origin on a path says which
	var two Set
	rest, err = two.Define(parse(t, "[macros.A]\nbody = { t = { u = { a = 1 } } }\n[macros.B]\nbody = { t = { u = { b = 2 } } }\n[x]\nexpand = [{ macro = \"A\" }, { macro = \"B\" }]\n"))
	if err != nil {
		t.Fatal(err)
	}
	_, both, err := two.ExpandOrigin(nil, rest)
	if err != nil {
		t.Fatal(err)
	}
	u := both.Key("x").Key("t").Key("u")
	if element, above, ok := u.Expand(); !ok || element != 0 || above != 1 || u.Key("a") != nil {
		t.Errorf("a table the first invocation wrote reads element %d, %d above, %v", element, above, ok)
	}
	if element, above, ok := u.Key("b").Expand(); !ok || element != 1 || above != 2 {
		t.Errorf("a key the second merged into it reads element %d, %d above, %v", element, above, ok)
	}
	// A fold reads no expand back and writes none: the keys stay as they are
	if folded, err := s.Fold(got); err != nil || !reflect.DeepEqual(folded, any(got)) {
		t.Fatalf("the fold is %v (%v)", folded, err)
	}
	for _, c := range []struct{ name, src, want string }{
		{"a key written twice", blocks + "[states]\nHook0 = 1\nexpand = [{ macro = \"Route\", name = \"Hook\", legs = [\"a\"] }]\n", `states.expand[0]: key "Hook0" is written twice`},
		{"a key written twice under a table", blocks + "[regions]\nq1 = { initial = \"x\" }\n[[expand]]\nmacro = \"Encounter\"\nid = \"q1\"\n", `expand[0].regions.q1: key "initial" is written twice`},
		{"an expansion that is no table", blocks + "[x]\nexpand = { macro = \"Pair\" }\n", `x.expand: want a table to take keys from, got array`},
		{"a value that invokes nothing", blocks + "[x]\nexpand = [{ a = 1 }]\n", `x.expand[0]: expand takes an invocation or an array of them`},
		{"a scalar", blocks + "[x]\nexpand = 5\n", `x.expand: expand takes an invocation or an array of them`},
		{"each where it stands alone", blocks + "[x]\nexpand = { macro = \"Leg\", name = \"n\", each = { next = [\"a\"] } }\n", `x.expand: each expands only inside an array`},
		{"under each", blocks + "[x]\ny = [{ macro = \"Leg\", name = \"n\", each = { expand = { macro = \"Pair\" } } }]\n", `each.expand: each takes arguments, not expand`},
		{"a parameter of the name", "[macros.M]\nparams = { expand = \"int\" }\nbody = \"$expand\"\n", `parameter "expand": not a usable name`},
		{"a key arguments spell", "[macros.M]\nparams = { k = \"string\" }\nbody = { \"$k\" = 1 }\n[x]\ny = { macro = \"M\", k = \"expand\" }\n", `arguments spell the key expand, which no table holds`},
		{"in a body, read when defined", "[macros.M]\nbody = { expand = [1] }\n", `macro "M": body.expand[0]: expand takes an invocation or an array of them`},
	} {
		if _, err := ExpandDocument(parse(t, c.src)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.name, err, c.want)
		}
	}
	var loose Set
	if _, err := loose.Define(parse(t, "[macros.M]\nbody = { expand = [{ macro = \"Nope\" }] }\n")); err != nil {
		t.Fatal(err)
	}
	if err := loose.Check(); err == nil || err.Error() != `macro "M": body.expand[0]: unknown macro "Nope"` {
		t.Fatalf("Check of a body whose expand names no macro: %v", err)
	}
}

// A parameter an each is binding from its elements is not held to its default
// by a column computed under it: the fold leaves what it cannot settle.
func TestAParameterAnEachBindsIsNotHeldToItsDefault(t *testing.T) {
	folds(t, `
[macros.B]
params = { v = "int" }
body = { b = "$v" }
[macros.A]
params = { a = "int", q = "array" }
body = [{ a = "$a" }, { macro = "B", each = { v = "${q[0] > 0 ? q : q}" } }]
[macros.R]
params = { xs = "array" }
defaults = { xs = [1, 2] }
body = [{ macro = "A", each = { a = "${xs}" }, q = "${xs}" }]
[doc]
v = [{ macro = "R" }]
`, `
[doc]
v = [{ a = 1 }, { b = 1 }, { b = 2 }, { a = 2 }, { b = 1 }, { b = 2 }]
`)
}

// A text splices at most 64 references, refused as it is read, and what it
// writes past 256 bytes is charged a value for each 256, as a comparison of two
// strings is for what it reads: a long argument buys no more than its length.
func TestATextIsBoundedInItsReferencesAndChargedForItsBytes(t *testing.T) {
	for n, want := range map[int]string{maxRefs: "", maxRefs + 1: "more than 64 references in one text"} {
		_, err := ExpandDocument(parse(t, "[macros.M]\nparams = { a = \"string\" }\nbody = \""+strings.Repeat("$a", n)+strings.Repeat(" @", 1<<14)+"\"\n"))
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%d references: got %.120v, want %q", n, err, want)
		}
	}
	long := strings.Repeat("k", 100<<10)
	for _, c := range []struct{ name, body, arg, want string }{
		{"a short text", `"$a-$a"`, "k", ""},
		{"a long argument spliced", `"$a$a$a$a"`, long, "expansion exceeds 5000 values"},
		{"a long key spelled", `{ "$a$a$a$a" = 1 }`, long, "expansion exceeds 5000 values"},
		{"long strings compared", `"${a == a && a <= a && a != a || a < a}"`, long, "expansion exceeds 5000 values"},
	} {
		s := Set{MaxValues: 5000}
		rest, err := s.Define(parse(t, "[macros.M]\nparams = { a = \"string\", i = \"index\" }\nbody = [\"$i\", "+c.body+"]\n[out]\nv = [{ macro = \"M\", a = \""+c.arg+"\", each = { i = [0, 1, 2, 3] } }]\n"))
		if err != nil {
			t.Fatal(err)
		}
		var b Budget
		b.Max = 5000
		if _, err := s.ExpandIn(&b, rest); c.want == "" && (err != nil || b.Spent != 4*3) || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: got %.120v having spent %d, want %q", c.name, err, b.Spent, c.want)
		}
	}
}

// A float past what an int64 holds is no integer's value, on every machine:
// what a conversion out of range gives is the machine's own.
func TestAFloatPastAnInt64IsNoInteger(t *testing.T) {
	for f, want := range map[float64]bool{0x1p63: false, -0x1p63: true, 0x1p62: true, 1.5: false, math.Inf(1): false, math.NaN(): false} {
		if _, ok := whole(f); ok != want {
			t.Errorf("whole(%v) is %v", f, ok)
		}
	}
	if x, ok := take(kindInt, 0x1p63); ok || sameScalar(int64(math.MaxInt64), 0x1p63) || sameScalar(0x1p63, int64(math.MaxInt64)) {
		t.Errorf("2^63 is taken for an integer: %v", x)
	}
	if !sameScalar(int64(math.MinInt64), -0x1p63) || !sameScalar(3.0, int64(3)) {
		t.Error("an integer is not the float of exactly its value")
	}
}
