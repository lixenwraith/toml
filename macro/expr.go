package macro

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Bounds of an expression: the terms it holds, refused as they are read, its
// nesting, and the elements one range writes
const (
	maxTerms     = 256
	maxExprDepth = 32
	maxRange     = 1 << 16
)

var (
	errOverflow  = errors.New("integer overflow")
	errUnsettled = errors.New("a parameter is not settled")
)

type xop uint8

const (
	xLit   xop = iota
	xArg       // a parameter, by slot
	xField     // args[0].name, the name in val
	xIndex     // args[0][args[1]]
	xNeg
	xNot
	xAdd
	xSub
	xMul
	xDiv
	xMod
	xEq
	xNe
	xLt
	xLe
	xGt
	xGe
	xAnd
	xOr
	xIf
	xCall // a builtin, by slot
)

// expr is a term of an expression
type expr struct {
	op   xop
	slot int
	val  any
	args []expr
}

// series is the array a range gives, built only where a place or an each takes
// it: its length and its elements cost a fold or an expansion nothing more
type series struct {
	from, step uint64
	count      int
}

func (r series) at(i int) int64 { return int64(r.from + uint64(i)*r.step) }

func (r series) build() []any {
	out := make([]any, r.count)
	for i := range out {
		out[i] = r.at(i)
	}
	return out
}

// formula is what stands between ${ and } and is no bare name: its text for an
// error, and its terms
type formula struct {
	text  string
	terms int
	root  expr
}

var binaries = [...]struct {
	text string
	op   xop
	prec int
}{
	{"||", xOr, 1}, {"&&", xAnd, 2},
	{"==", xEq, 3}, {"!=", xNe, 3}, {"<=", xLe, 3}, {">=", xGe, 3}, {"<", xLt, 3}, {">", xGt, 3},
	{"+", xAdd, 4}, {"-", xSub, 4},
	{"*", xMul, 5}, {"/", xDiv, 5}, {"%", xMod, 5},
}

// builtins by name, sorted, with the fewest and the most arguments each takes.
// A name is a function only before its (, so a parameter may share it.
var builtins = [...]struct {
	name     string
	min, max int
}{
	{"abs", 1, 1}, {"len", 1, 1}, {"max", 2, 8}, {"min", 2, 8}, {"ord", 1, 1}, {"pi", 0, 0}, {"range", 1, 3}, {"str", 1, 1},
}

const (
	fnAbs = iota
	fnLen
	fnMax
	fnMin
	fnOrd
	fnPi
	fnRange
	fnStr
)

type exprParser struct {
	c     *compiler
	src   string
	pos   int
	terms int
}

// formula compiles the expression of template s that opens at from, past its
// ${, and returns where the template goes on, past its }
func (c *compiler) formula(s string, from int) (*formula, int, error) {
	p := exprParser{c: c, src: s, pos: from}
	root, err := p.ternary(0)
	if err == nil && !p.take("}") {
		if err = errors.New("unterminated ${"); p.pos < len(s) {
			err = fmt.Errorf("unexpected %s", quote(s[p.pos:]))
		}
	}
	if err != nil {
		return nil, 0, fmt.Errorf("expression %s: %w", quote(s[from:]), err)
	}
	return &formula{text: strings.TrimSpace(s[from : p.pos-1]), terms: p.terms, root: root}, p.pos, nil
}

func (p *exprParser) skip() {
	for p.pos < len(p.src) && strings.IndexByte(" \t\r\n", p.src[p.pos]) >= 0 {
		p.pos++
	}
}

func (p *exprParser) take(s string) bool {
	if p.skip(); strings.HasPrefix(p.src[p.pos:], s) {
		p.pos += len(s)
		return true
	}
	return false
}

// term counts x, and refuses the expression that holds one too many as it is read
func (p *exprParser) term(x expr, err error) (expr, error) {
	if p.terms++; err == nil && p.terms > maxTerms {
		err = fmt.Errorf("more than %d terms", maxTerms)
	}
	return x, err
}

func (p *exprParser) ternary(depth int) (expr, error) {
	cond, err := p.binary(1, depth)
	if err != nil || !p.take("?") {
		return cond, err
	}
	a, err := p.ternary(depth + 1)
	if err != nil {
		return a, err
	}
	if !p.take(":") {
		return a, errors.New("? without :")
	}
	b, err := p.ternary(depth + 1)
	return p.term(expr{op: xIf, args: []expr{cond, a, b}}, err)
}

func (p *exprParser) binary(least, depth int) (expr, error) {
	if depth > maxExprDepth {
		return expr{}, fmt.Errorf("nests deeper than %d", maxExprDepth)
	}
	left, err := p.unary(depth)
	for err == nil {
		p.skip()
		i := 0
		for i < len(binaries) && !(binaries[i].prec >= least && strings.HasPrefix(p.src[p.pos:], binaries[i].text)) {
			i++
		}
		if i == len(binaries) {
			break
		}
		p.pos += len(binaries[i].text)
		var right expr
		if right, err = p.binary(binaries[i].prec+1, depth+1); err == nil {
			left, err = p.term(expr{op: binaries[i].op, args: []expr{left, right}}, nil)
		}
	}
	return left, err
}

func (p *exprParser) unary(depth int) (expr, error) {
	if depth > maxExprDepth {
		return expr{}, fmt.Errorf("nests deeper than %d", maxExprDepth)
	}
	for _, sign := range [...]struct {
		text string
		op   xop
	}{{"-", xNeg}, {"!", xNot}} {
		if p.take(sign.text) {
			x, err := p.unary(depth + 1)
			return p.term(expr{op: sign.op, args: []expr{x}}, err)
		}
	}
	x, err := p.primary(depth)
	// A field or an element of what stands before, any number of them
	for err == nil {
		switch {
		case p.take("."):
			name := p.name()
			if name == "" {
				return x, errors.New("a field's name is missing after .")
			}
			x, err = p.term(expr{op: xField, val: name, args: []expr{x}}, nil)
		case p.take("["):
			var i expr
			if i, err = p.ternary(depth + 1); err == nil && !p.take("]") {
				err = errors.New("missing ]")
			}
			x, err = p.term(expr{op: xIndex, args: []expr{x, i}}, err)
		default:
			return x, nil
		}
	}
	return x, err
}

// name takes the name at the parser's place, none where no name stands
func (p *exprParser) name() string {
	start := p.pos
	for p.pos < len(p.src) && nameByte(p.src[p.pos], p.pos > start) {
		p.pos++
	}
	return p.src[start:p.pos]
}

func (p *exprParser) primary(depth int) (expr, error) {
	switch p.skip(); {
	case p.pos == len(p.src):
		return expr{}, errors.New("unterminated ${")
	case p.take("("):
		x, err := p.ternary(depth + 1)
		if err == nil && !p.take(")") {
			err = errors.New("missing )")
		}
		return x, err
	case p.take("'"):
		end := strings.IndexByte(p.src[p.pos:], '\'')
		if end < 0 {
			return expr{}, errors.New("unterminated '")
		}
		s := p.src[p.pos : p.pos+end]
		p.pos += end + 1
		return p.term(expr{op: xLit, val: s}, nil)
	case p.src[p.pos] >= '0' && p.src[p.pos] <= '9':
		return p.term(p.number())
	}
	word := p.name()
	if word == "" {
		return expr{}, fmt.Errorf("unexpected %s", quote(p.src[p.pos:]))
	}
	if p.take("(") {
		return p.call(word, depth)
	}
	slot, declared := p.c.m.slot(word)
	switch {
	case declared:
		p.c.used |= 1 << slot
		return p.term(expr{op: xArg, slot: slot}, nil)
	case p.c.literal(word):
		return p.term(expr{op: xLit, val: word == "true"}, nil)
	}
	return expr{}, fmt.Errorf("undeclared parameter %s", quote(word))
}

// number reads a literal as the TOML subset writes one, unsigned: decimal, or
// hex, octal or binary under its prefix, a fraction or an exponent making a float
func (p *exprParser) number() (expr, error) {
	s, start := p.src, p.pos
	digits := func(i int, of string) int {
		for i < len(s) && strings.IndexByte(of, s[i]) >= 0 {
			i++
		}
		return i
	}
	const decimal = "0123456789"
	if of := radix(s[start:]); of != "" {
		if p.pos = digits(start+2, of); p.pos == start+2 {
			return expr{}, fmt.Errorf("%s holds no digits", quote(s[start:p.pos]))
		}
		n, err := strconv.ParseInt(s[start:p.pos], 0, 64)
		if err != nil {
			return expr{}, fmt.Errorf("integer %s is out of range", quote(s[start:p.pos]))
		}
		return expr{op: xLit, val: n}, nil
	}
	i, float := digits(start, decimal), false
	if i+1 < len(s) && s[i] == '.' && strings.IndexByte(decimal, s[i+1]) >= 0 {
		i, float = digits(i+1, decimal), true
	}
	if j := i + 1; i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		if j < len(s) && (s[j] == '+' || s[j] == '-') {
			j++
		}
		if j < len(s) && strings.IndexByte(decimal, s[j]) >= 0 {
			i, float = digits(j, decimal), true
		}
	}
	p.pos = i
	if !float {
		n, err := strconv.ParseInt(s[start:i], 10, 64)
		if err != nil {
			return expr{}, fmt.Errorf("integer %s is out of range", quote(s[start:i]))
		}
		return expr{op: xLit, val: n}, nil
	}
	f, err := strconv.ParseFloat(s[start:i], 64)
	if err != nil {
		return expr{}, fmt.Errorf("float %s is out of range", quote(s[start:i]))
	}
	return expr{op: xLit, val: f}, nil
}

// radix is the digits a prefixed integer at the head of s is written in
func radix(s string) string {
	if len(s) < 2 || s[0] != '0' {
		return ""
	}
	switch s[1] {
	case 'x', 'X':
		return "0123456789abcdefABCDEF"
	case 'o', 'O':
		return "01234567"
	case 'b', 'B':
		return "01"
	}
	return ""
}

func (p *exprParser) call(word string, depth int) (expr, error) {
	fn, ok := slices.BinarySearchFunc(builtins[:], word, func(b struct {
		name     string
		min, max int
	}, w string) int {
		return strings.Compare(b.name, w)
	})
	if !ok {
		return expr{}, fmt.Errorf("unknown function %s", quote(word))
	}
	var args []expr
	for !p.take(")") {
		if len(args) > 0 && !p.take(",") {
			return expr{}, errors.New("missing , or )")
		}
		a, err := p.ternary(depth + 1)
		if err != nil {
			return expr{}, err
		}
		if args = append(args, a); len(args) > builtins[fn].max {
			break
		}
	}
	if b := builtins[fn]; len(args) < b.min || len(args) > b.max {
		if b.min == b.max {
			return expr{}, fmt.Errorf("%s takes %d, not %d arguments", word, b.min, len(args))
		}
		return expr{}, fmt.Errorf("%s takes %d to %d arguments", word, b.min, b.max)
	}
	return p.term(expr{op: xCall, slot: fn, args: args}, nil)
}

// scope is where an expression is computed: a call of the expander's, a copy
// so that no invocation's own escapes, or a frame of the fold's
type scope struct {
	e  *expander
	c  call
	d  int
	f  *folder
	fr frame
}

func (s *scope) param(slot int) (any, error) {
	if s.e == nil {
		return s.f.param(s.fr, slot)
	}
	v, _, err := s.e.use(&s.c, slot, s.d, false)
	return reads(s.c.m.params[slot].kind, v), err
}

// spend charges what an expression computes as it computes it, to the
// expansion's budget or to the fold's steps
func (s *scope) spend(n int) error {
	if s.e != nil {
		return s.e.spend(n)
	}
	if s.f.steps += n; !s.f.step() {
		return errUnsettled
	}
	return nil
}

// reads is v as an expression reads a parameter of kind k: a number as an
// int64 or a float64, and a float parameter's as a float however it was written
func reads(k kind, v any) any {
	switch i, f, nk := number(v); {
	case nk == kindInt && k == kindFloat:
		return float64(i)
	case nk == kindInt:
		return i
	case nk == kindFloat:
		return f
	}
	return v
}

// eval computes x in s, a term charged as it is computed: integers checked
// for overflow and floats one rounded operation at a time, so equal parameters
// give equal values on every platform
func (x *expr) eval(s *scope) (any, error) {
	if err := s.spend(1); err != nil {
		return nil, err
	}
	switch x.op {
	case xLit:
		return x.val, nil
	case xArg:
		return s.param(x.slot)
	case xCall:
		return x.call(s)
	case xIf, xAnd, xOr:
		c, err := x.args[0].eval(s)
		b, ok := c.(bool)
		switch {
		case err != nil:
			return nil, err
		case !ok:
			return nil, fmt.Errorf("want bool, got %s", kindName(c))
		case x.op == xIf && b:
			return x.args[1].eval(s)
		case x.op == xIf:
			return x.args[2].eval(s)
		case b == (x.op == xOr):
			return b, nil
		}
		c, err = x.args[1].eval(s)
		if b, ok = c.(bool); err == nil && !ok {
			err = fmt.Errorf("want bool, got %s", kindName(c))
		}
		return b, err
	}
	a, err := x.args[0].eval(s)
	if err != nil {
		return nil, err
	}
	switch x.op {
	case xNot:
		b, ok := a.(bool)
		if !ok {
			return nil, fmt.Errorf("want bool, got %s", kindName(a))
		}
		return !b, nil
	case xNeg:
		return arith(xSub, int64(0), a)
	case xField:
		return fieldOf(a, x.val.(string))
	}
	b, err := x.args[1].eval(s)
	switch {
	case err != nil:
		return nil, err
	case x.op == xIndex:
		return elementOf(a, b)
	case x.op >= xEq && x.op <= xGe:
		c, err := s.compare(a, b, x.op == xEq || x.op == xNe)
		return [...]bool{c == 0, c != 0, c < 0, c <= 0, c > 0, c >= 0}[x.op-xEq], err
	}
	return arith(x.op, a, b)
}

// compare is compare charged for the bytes two strings are read by
func (s *scope) compare(a, b any, equality bool) (int, error) {
	if as, ok := a.(string); ok {
		if bs, ok := b.(string); ok && min(len(as), len(bs)) >= textUnit {
			if err := s.spend(min(len(as), len(bs)) / textUnit); err != nil {
				return 0, err
			}
		}
	}
	return compare(a, b, equality)
}

// fieldOf is the value a table holds under name
func fieldOf(v any, name string) (any, error) {
	switch t := v.(type) {
	case map[string]any:
		if x, ok := t[name]; ok {
			return x, nil
		}
		return nil, fmt.Errorf("no field %s", quote(name))
	case *part:
		if j, ok := slices.BinarySearch(t.keys, name); ok && t.table {
			return t.kids[j], nil
		}
		return nil, errUnsettled
	}
	return nil, fmt.Errorf("%s has no field %s", kindName(v), quote(name))
}

// elementOf is the value an array holds at index i, counted from zero, or a
// table under the key i
func elementOf(v, i any) (any, error) {
	if key, ok := i.(string); ok {
		return fieldOf(v, key)
	}
	var list []any
	size := 0
	switch t := v.(type) {
	case []any:
		list, size = t, len(t)
	case series:
		size = t.count
	case *part:
		if t.table {
			return nil, errUnsettled
		}
		list, size = t.kids, len(t.kids)
	default:
		return nil, fmt.Errorf("%s has no elements", kindName(v))
	}
	n, _, k := number(i)
	switch {
	case k != kindInt:
		return nil, fmt.Errorf("an index is an integer, got %s", kindName(i))
	case n < 0 || n >= int64(size):
		return nil, fmt.Errorf("index %d is outside an array of %d", n, size)
	case list == nil:
		return v.(series).at(int(n)), nil
	}
	return list[n], nil
}

func arith(op xop, a, b any) (any, error) {
	ai, af, ak := number(a)
	bi, bf, bk := number(b)
	if ak == kindOther || bk == kindOther {
		return nil, fmt.Errorf("want numbers, got %s and %s", kindName(a), kindName(b))
	}
	if ak == kindInt && bk == kindInt {
		switch op {
		case xAdd:
			if r := ai + bi; (r > ai) == (bi > 0) {
				return r, nil
			}
			return nil, errOverflow
		case xSub:
			if r := ai - bi; (r < ai) == (bi > 0) {
				return r, nil
			}
			return nil, errOverflow
		case xMul:
			if ai == 0 || bi == 0 {
				return int64(0), nil
			}
			if r := ai * bi; r/bi == ai && !(ai == -1 && bi == math.MinInt64) && !(bi == -1 && ai == math.MinInt64) {
				return r, nil
			}
			return nil, errOverflow
		}
		// Go's own: the quotient truncated toward zero, the remainder the dividend's sign
		switch {
		case bi == 0:
			return nil, errors.New("division by zero")
		case bi == -1 && op == xMod:
			return int64(0), nil
		case bi == -1 && ai == math.MinInt64:
			return nil, errOverflow
		case op == xDiv:
			return ai / bi, nil
		}
		return ai % bi, nil
	}
	if ak == kindInt {
		af = float64(ai)
	}
	if bk == kindInt {
		bf = float64(bi)
	}
	// Each result is converted, so no platform fuses two operations into one rounding
	var r float64
	switch op {
	case xAdd:
		r = float64(af + bf)
	case xSub:
		r = float64(af - bf)
	case xMul:
		r = float64(af * bf)
	case xDiv:
		if bf == 0 {
			return nil, errors.New("division by zero")
		}
		r = float64(af / bf)
	default:
		return nil, errors.New("% wants integers")
	}
	if math.IsInf(r, 0) || math.IsNaN(r) {
		return nil, errors.New("float overflow")
	}
	return r, nil
}

// compare orders two numbers, two strings or, for equality alone, two booleans
func compare(a, b any, equality bool) (int, error) {
	ai, af, ak := number(a)
	bi, bf, bk := number(b)
	switch {
	case ak == kindInt && bk == kindInt:
		return cmpOrdered(ai, bi), nil
	case ak != kindOther && bk != kindOther:
		if ak == kindInt {
			af = float64(ai)
		}
		if bk == kindInt {
			bf = float64(bi)
		}
		return cmpOrdered(af, bf), nil
	}
	as, aok := a.(string)
	bs, bok := b.(string)
	ab, abok := a.(bool)
	bb, bbok := b.(bool)
	switch {
	case aok && bok:
		return strings.Compare(as, bs), nil
	case abok && bbok && equality && ab == bb:
		return 0, nil
	case abok && bbok && equality:
		return 1, nil
	}
	return 0, fmt.Errorf("cannot compare %s and %s", kindName(a), kindName(b))
}

func cmpOrdered[T int64 | float64](a, b T) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func (x *expr) call(s *scope) (any, error) {
	var vals [8]any
	for i := range x.args {
		v, err := x.args[i].eval(s)
		if err != nil {
			return nil, err
		}
		vals[i] = v
	}
	a := vals[0]
	switch x.slot {
	case fnPi:
		return math.Pi, nil
	case fnAbs:
		if c, err := compare(a, int64(0), false); err != nil || c >= 0 {
			return a, err
		}
		return arith(xSub, int64(0), a)
	case fnLen:
		switch t := a.(type) {
		case []any:
			return int64(len(t)), nil
		case series:
			return int64(t.count), nil
		case *part:
			if !t.table {
				return int64(len(t.kids)), nil
			}
		}
		return nil, fmt.Errorf("len wants an array, got %s", kindName(a))
	case fnMax, fnMin:
		// The kind is the arguments' and not the winner's: a float among them
		// makes the result one
		float := false
		for _, v := range vals[:len(x.args)] {
			c, err := s.compare(v, a, false)
			if err != nil {
				return nil, err
			}
			if _, _, k := number(v); k == kindFloat {
				float = true
			}
			if c != 0 && c < 0 == (x.slot == fnMin) {
				a = v
			}
		}
		if i, _, k := number(a); float && k == kindInt {
			return float64(i), nil
		}
		return a, nil
	case fnOrd:
		str, _ := a.(string)
		if r, size := utf8.DecodeRuneInString(str); str != "" && size == len(str) && (r != utf8.RuneError || size == 3) {
			return int64(r), nil
		}
		return nil, errors.New("ord wants a string of one character")
	case fnStr:
		switch v := a.(type) {
		case string:
			return v, nil
		case bool:
			return strconv.FormatBool(v), nil
		}
		if i, _, k := number(a); k == kindInt {
			return strconv.FormatInt(i, 10), nil
		}
		return nil, fmt.Errorf("str wants a string, an integer or a boolean, got %s", kindName(a))
	}
	// range(n), range(from, to), range(from, to, step): to is left out
	var from, to, step uint64 = 0, 0, 1
	for i, v := range vals[:len(x.args)] {
		n, _, k := number(v)
		if k != kindInt {
			return nil, fmt.Errorf("range wants integers, got %s", kindName(v))
		}
		switch {
		case len(x.args) == 1 || i == 1:
			to = uint64(n)
		case i == 0:
			from = uint64(n)
		default:
			step = uint64(n)
		}
	}
	// Counted in unsigned words, where no difference of two integers overflows
	span, stride := to-from, step
	switch {
	case step == 0:
		return nil, errors.New("range steps by zero")
	case int64(step) < 0:
		span, stride = from-to, -step
	}
	count := uint64(0)
	if (int64(step) > 0) == (int64(from) < int64(to)) && from != to {
		count = (span-1)/stride + 1
	}
	if count > maxRange {
		return nil, fmt.Errorf("range of more than %d elements", maxRange)
	}
	return series{from, step, int(count)}, nil
}
