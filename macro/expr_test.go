package macro

import (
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
// built, wherever in the expression the range stands.
func TestWhatAnExpressionComputesIsCharged(t *testing.T) {
	const doc = "[out]\nv = [{ macro = \"M\", each = { n = [1, 2, 3, 4, 5, 6, 7, 8, 9, 10] } }]\n"
	_, plain, err := through(t, "[macros.M]\nparams = { n = \"int\" }\nbody = \"$n\"\n"+doc)
	_, computed, cerr := through(t, "[macros.M]\nparams = { n = \"int\" }\nbody = \"${n + 0}\"\n"+doc)
	if err != nil || cerr != nil || computed-plain != 30 {
		t.Fatalf("ten values cost %d as they stand and %d computed from three terms (%v, %v)", plain, computed, err, cerr)
	}
	for _, c := range [][2]string{
		{`"${len(range(65536)) + len(range(65536))}"`, "expansion exceeds 1000 values"},
		{`"${range(65537)}"`, "range of more than 65536 elements"},
		{`"${range(0, 9223372036854775807, 1)}"`, "range of more than 65536 elements"},
		{`"${range(1, 2, 0)}"`, "range steps by zero"},
	} {
		s := Set{MaxValues: 1000}
		rest, err := s.Define(parse(t, "[macros.M]\nbody = "+c[0]+"\n[out]\nv = { macro = \"M\" }\n"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Expand(rest); err == nil || !strings.Contains(err.Error(), c[1]) {
			t.Errorf("%s: got %v, want %q", c[0], err, c[1])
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
