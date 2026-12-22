// Package macro expands macros in a parsed TOML document, and folds a value
// back into them. A macro is data under the document's [macros] table; a table
// carrying a "macro" key invokes one and is replaced by its body, the arguments
// substituted. Both read nothing but what they are given, so equal bytes expand
// to equal trees on every peer. Syntax: the Macros section of the module README.
package macro

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"strconv"
	"strings"
)

// Reserved keys; keyMacros is read at a document's root only.
const (
	keyMacros = "macros"
	keyInvoke = "macro"
	keyEach   = "each"
	keyExpand = "expand"
)

// DefaultMaxValues bounds the values one Expand writes, or the expansions
// under one Budget.
const DefaultMaxValues = 1 << 18

// Bounds no document can exceed: invocation nesting, the nesting of a result,
// which is what Decode and Marshal take, a macro's parameters, which an
// invocation flags in one word, and the parameters bases leave open through one
// set, each as costly as a declared one though no document writes it.
const (
	maxDepth   = 32
	maxNesting = 1000
	maxParams  = 64
	maxOpen    = 1 << 16
	maxSteps   = 64  // steps of a path an error spells
	maxRefs    = 64  // references and expressions one text splices
	textUnit   = 256 // bytes of text one value of the budget writes or compares
)

var (
	errDefinitions = errors.New("[macros] is not allowed in this document")
	errEach        = errors.New("each must be a table of arguments")
	errEachValue   = errors.New("each expands only inside an array")
	errExpand      = errors.New("expand takes an invocation or an array of them")
	errNesting     = fmt.Errorf("nests deeper than %d", maxNesting)
)

// kind is a parameter's type, and what a value is. A float parameter takes an
// integer too, as the decoder does.
type kind uint8

const (
	kindAny kind = iota
	kindArray
	kindBool
	kindFloat
	kindInt
	kindString
	kindTable
	kindOther // a Go value no document holds: only an any parameter takes it
)

var kindNames = [...]string{"any", "array", "bool", "float", "int", "string", "table"}

// typeIndex is the type of an int parameter whose default is its invocation's
// place in its each, from zero, and zero where there is none
const typeIndex = "index"

func kindOf(v any) kind {
	switch v.(type) {
	case int64, int, int8, int16, int32, uint, uint8, uint16, uint32, uint64:
		return kindInt
	case float64, float32:
		return kindFloat
	case bool:
		return kindBool
	case string:
		return kindString
	case map[string]any:
		return kindTable
	case []any, []map[string]any, series:
		return kindArray
	}
	return kindOther
}

func kindName(v any) string {
	if k := kindOf(v); k != kindOther {
		return kindNames[k]
	}
	return fmt.Sprintf("%T", v)
}

func (k kind) holds(v any) bool {
	got := kindOf(v)
	return k == kindAny || k == got || k == kindFloat && got == kindInt
}

type param struct {
	kind  kind
	doc   string
	value any  // the default as written
	def   node // the default, which may invoke
}

// macro is a definition compiled once. Its parameters are sorted by name, and a
// parameter's index is its slot in an invocation's arguments.
type macro struct {
	name     string
	doc      string
	names    []string // the parameters' names
	params   []param
	places   []int  // the slots as a form lists them, nil for the order of names
	required uint64 // slots with no default
	index    uint64 // slots whose default is the invocation's place in its each
	open     uint64 // slots its base left open
	body     node   // over a base, the invocation of it that a body would write
	part     string // body, or with over a base: the body's name in an error's path
	base     string // the base's name
}

func (m *macro) slot(name string) (int, bool) { return slices.BinarySearch(m.names, name) }

type op uint8

const (
	opValue  op = iota // a scalar
	opStatic           // a table or array nothing is substituted in: copied
	opArg              // "${name}": the argument itself
	opText             // text around references
	opArray
	opTable
	opInvoke // a table holding the macro key: elems are its name, then its each
	opExpr   // "${a + b}": a value computed from arguments, its formula the node's value
)

// node is a value of a body as an invocation instantiates it; size and height
// are a static one's values and nesting
type node struct {
	op      op
	dynamic bool // opTable: a key is spelled from arguments
	spread  bool // opTable: its expand is an array, where each may stand
	late    bool // an each under it computes a column: a fold reads it after its siblings
	slot    int
	size    int
	height  int
	value   any
	segs    []segment
	elems   []node  // opArray's elements; opInvoke's name and each; opTable's expand
	fields  []field // sorted by key as written
}

type field struct {
	key  string
	segs []segment // a key spelled from arguments
	node node
}

type segment struct {
	text string
	slot int      // the parameter spliced in, -1 for text
	x    *formula // an expression spliced in, its slot -1
}

// Set holds the macros a group of documents may invoke. The zero value is an
// empty set. Once defined a set is only read: any number of goroutines may
// expand and fold through it, but Define is not for concurrent use.
type Set struct {
	// MaxValues bounds the values one Expand may write, and what a Fold
	// writes; 0 means DefaultMaxValues
	MaxValues int
	macros    map[string]*macro
	open      int // parameters its macros take from their bases
}

// Budget bounds the values the expansions given it write together. The zero
// value bounds them at DefaultMaxValues.
type Budget struct {
	Max   int // the most they may write; 0 means DefaultMaxValues
	Spent int // what they have written
}

func NewSet() *Set { return &Set{} }

// Macro is one of a set's macros as a tool reads it: its doc line, the macro it
// is written over, and its parameters in their places, which are the order of
// their names where the definition gives none.
type Macro struct {
	Name   string
	Doc    string
	Base   string
	Params []Param
}

// Param is a parameter of a Macro. Default is the default as written, the
// caller's own copy, and nil where the parameter is Required.
type Param struct {
	Name     string
	Doc      string
	Kind     string // int, float, bool, string, table, array, any or index
	Default  any
	Required bool
	Open     bool // a parameter of the base that with left open
}

// Macros lists the set's macros in the order of their names.
func (s *Set) Macros() []Macro {
	out := make([]Macro, 0, len(s.macros))
	for _, name := range sortedKeys(s.macros) {
		m := s.macros[name]
		sig := Macro{Name: name, Doc: m.doc, Base: m.base, Params: make([]Param, len(m.params))}
		for place := range m.params {
			slot := place
			if m.places != nil {
				slot = m.places[place]
			}
			in := &m.params[slot]
			p := Param{Name: m.names[slot], Doc: in.doc, Kind: kindNames[in.kind], Required: m.required>>slot&1 != 0, Open: m.open>>slot&1 != 0}
			if m.index>>slot&1 != 0 {
				p.Kind = typeIndex
			}
			if !p.Required {
				p.Default, _ = clone(in.value)
			}
			sig.Params[place] = p
		}
		out = append(out, sig)
	}
	return out
}

// ExpandDocument expands a document that defines its own macros. Its set is
// whole, so it is checked as Check checks one: a fault in a macro is the
// document's whether or not an invocation reaches it.
func ExpandDocument(doc map[string]any) (map[string]any, error) {
	var s Set
	rest, err := s.Define(doc)
	if err == nil {
		err = s.Check()
	}
	if err != nil {
		return nil, err
	}
	return s.Expand(rest)
}

// Define reads doc's [macros] into the set and returns doc without them. doc
// is not modified and the set keeps a copy, so the two share nothing. A name
// defined twice is an error across documents too, so a library cannot silently
// shadow its user. A base is one of doc's macros, in any order of names, or one
// the set holds already.
func (s *Set) Define(doc map[string]any) (map[string]any, error) {
	raw, ok := doc[keyMacros]
	if !ok {
		return doc, nil
	}
	rest := make(map[string]any, len(doc)-1)
	for k, v := range doc {
		if k != keyMacros {
			rest[k] = v
		}
	}
	held, err := copied(raw, 0)
	if err != nil {
		return nil, fmt.Errorf("macros: %w", err)
	}
	table, ok := held.(map[string]any)
	if !ok {
		return nil, errors.New("macros must be a table")
	}
	if s.macros == nil {
		s.macros = make(map[string]*macro)
	}
	names := sortedKeys(table)
	waiting := map[string]*macro{} // those over a base, until it is built
	for _, name := range names {
		if !validName(name) {
			return nil, fmt.Errorf("macro %s: not a usable name", quote(name))
		}
		if _, dup := s.macros[name]; dup {
			return nil, in(errors.New("defined twice"), name)
		}
		m, err := define(name, table[name])
		if err != nil {
			return nil, in(err, name)
		}
		if m.part == "with" {
			waiting[name] = m
		} else {
			s.macros[name] = m
		}
	}
	// A base may sort after the macro over it and be over another in turn, so a
	// chain of them is built from its far end; a name leaves waiting as it joins
	// one, so a long chain is walked once and costs no stack
	for _, name := range names {
		var chain []*macro
		for m := waiting[name]; m != nil; m = waiting[m.base] {
			chain = append(chain, m)
			delete(waiting, m.name)
		}
		for _, m := range slices.Backward(chain) {
			base := s.macros[m.base]
			if _, here := table[m.base]; base == nil && here {
				return nil, in(fmt.Errorf("its own base through %s", quote(m.name)), m.base)
			} else if base == nil {
				return nil, in(fmt.Errorf("unknown base %s", quote(m.base)), m.name)
			}
			def := table[m.name].(map[string]any)
			if err := m.build(def, base); err != nil {
				return nil, in(err, m.name)
			}
			with, _ := def["with"].(map[string]any)
			open := len(base.names) - len(with)
			if open > maxOpen-s.open {
				return nil, in(fmt.Errorf("bases leave more than %d parameters open", maxOpen), m.name)
			}
			s.open += open
			s.macros[m.name] = m
		}
	}
	return rest, nil
}

// define reads a definition. One over a base comes back unbuilt: its
// parameters are its base's too, and the base may not be read yet.
func define(name string, raw any) (*macro, error) {
	def, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New("definition must be a table")
	}
	for _, key := range sortedKeys(def) {
		if !slices.Contains([]string{"base", "body", "defaults", "doc", "docs", "order", "params", "with"}, key) {
			return nil, fmt.Errorf("unknown key %s", quote(key))
		}
	}
	doc, ok := def["doc"].(string)
	if def["doc"] != nil && !ok {
		return nil, errors.New("doc must be a string")
	}
	_, body := def["body"]
	base, over := def["base"]
	_, with := def["with"]
	m := &macro{name: name, doc: doc, part: "body"}
	switch {
	case body && over:
		return nil, errors.New("body and base are both given")
	case with && !over:
		return nil, errors.New("with stands only beside base")
	case !body && !over:
		return nil, errors.New("body is missing")
	case body:
		return m, m.build(def, nil)
	}
	if m.base, ok = base.(string); !ok {
		return nil, errors.New("base must be a macro's name")
	}
	m.part = "with"
	return m, nil
}

// build reads m's parameters, defaults and body from its definition. Over a
// base the body is with, an argument for each parameter of the base.
func (m *macro) build(def map[string]any, base *macro) error {
	params, ok := def["params"].(map[string]any)
	switch {
	case def["params"] != nil && !ok:
		return errors.New("params must be a table of name = type")
	case len(params) > maxParams:
		return fmt.Errorf("more than %d parameters", maxParams)
	}
	m.names, m.params = sortedKeys(params), make([]param, len(params))
	for slot, key := range m.names {
		typ, _ := params[key].(string)
		k := slices.Index(kindNames[:], typ)
		if typ == typeIndex {
			k, m.index = int(kindInt), m.index|1<<slot
		}
		switch {
		case !validName(key) || key == keyInvoke || key == keyEach || key == keyExpand:
			return fmt.Errorf("parameter %s: not a usable name", quote(key))
		case k < 0:
			return fmt.Errorf("parameter %s: type must be one of %s, %s", quote(key), strings.Join(kindNames[:], ", "), typeIndex)
		}
		m.params[slot].kind = kind(k)
	}
	m.required = (1<<len(m.params) - 1) &^ m.index
	with, ok := def["with"].(map[string]any)
	if def["with"] != nil && !ok {
		return errors.New("with must be a table of arguments")
	}
	if base != nil {
		if err := m.adopt(base, with); err != nil {
			return err
		}
	}

	if err := m.form(def); err != nil {
		return err
	}
	defaults, ok := def["defaults"].(map[string]any)
	if def["defaults"] != nil && !ok {
		return errors.New("defaults must be a table")
	}
	c := compiler{m: m}
	for _, key := range sortedKeys(defaults) {
		slot, ok := m.slot(key)
		if !ok {
			return fmt.Errorf("default for undeclared parameter %s", quote(key))
		}
		p := &m.params[slot]
		switch {
		case m.index>>slot&1 != 0:
			return fmt.Errorf("default for %s: an index parameter's is its place", quote(key))
		case !p.kind.holds(defaults[key]):
			return fmt.Errorf("default for %s: want %s, got %s", quote(key), kindNames[p.kind], kindName(defaults[key]))
		}
		n, _, err := c.compile(defaults[key], 0)
		if err == nil && n.op == opInvoke && len(n.elems) > 1 {
			err = errEachValue // a default is one value wherever it is used
		}
		if err != nil {
			return at(at(err, key), "defaults")
		}
		p.value, p.def = defaults[key], n
		m.required &^= 1 << slot
	}

	// A reference to an undeclared parameter is a typo; catch it before any use
	c.template = true
	if base == nil {
		n, _, err := c.compile(def["body"], 0)
		if m.body = n; err != nil {
			return at(err, "body")
		}
		return c.unused(params)
	}
	m.body = node{op: opInvoke, elems: []node{{op: opValue, value: base.name, size: 1}}, fields: make([]field, len(base.names))}
	for slot, key := range base.names {
		f := &m.body.fields[slot]
		f.key = key
		v, set := with[key]
		if !set {
			f.node.op = opArg
			f.node.slot, _ = m.slot(key)
			continue
		}
		n, plain, err := c.compile(v, 1)
		if err != nil {
			return at(at(err, key), "with")
		}
		// Written without $ and invoking nothing, v is every invocation's
		// argument, so its type is settled now
		if k := base.params[slot].kind; plain && !k.holds(v) {
			return at(in(fmt.Errorf("argument %s: want %s, got %s", quote(key), kindNames[k], kindName(v)), base.name), "with")
		}
		f.node = n
	}
	return c.unused(params)
}

// form reads what a tool shows of m's parameters: docs, a line for each it
// names, and order, their places, those it leaves out following by name
func (m *macro) form(def map[string]any) error {
	docs, ok := def["docs"].(map[string]any)
	if def["docs"] != nil && !ok {
		return errors.New("docs must be a table of name = line")
	}
	for _, key := range sortedKeys(docs) {
		slot, declared := m.slot(key)
		line, ok := docs[key].(string)
		switch {
		case !declared:
			return fmt.Errorf("doc for undeclared parameter %s", quote(key))
		case !ok:
			return fmt.Errorf("doc for %s must be a string", quote(key))
		}
		m.params[slot].doc = line
	}
	order, ok := def["order"].([]any)
	if def["order"] != nil && !ok {
		return errors.New("order must be an array of parameter names")
	}
	if order == nil {
		return nil
	}
	placed := uint64(0)
	m.places = make([]int, 0, len(m.params))
	for _, v := range order {
		key, _ := v.(string)
		slot, declared := m.slot(key)
		switch {
		case !declared:
			return fmt.Errorf("order names undeclared parameter %s", quote(key))
		case placed>>slot&1 != 0:
			return fmt.Errorf("order names parameter %s twice", quote(key))
		}
		m.places, placed = append(m.places, slot), placed|1<<slot
	}
	for slot := range m.params {
		if placed>>slot&1 == 0 {
			m.places = append(m.places, slot)
		}
	}
	return nil
}

// unused refuses a parameter a definition declares and no template of it names
func (c *compiler) unused(declared map[string]any) error {
	for _, key := range sortedKeys(declared) {
		if slot, _ := c.m.slot(key); c.used>>slot&1 == 0 {
			return fmt.Errorf("parameter %s is never used", quote(key))
		}
	}
	return nil
}

// adopt gives m the parameters of base that with does not set, each with the
// base's type and default, beside the ones m declares
func (m *macro) adopt(base *macro, with map[string]any) error {
	for _, key := range sortedKeys(with) {
		if _, ok := base.slot(key); !ok {
			return at(in(fmt.Errorf("unknown argument %s", quote(key)), base.name), "with")
		}
	}
	names := slices.Clone(m.names)
	for _, key := range base.names {
		_, set := with[key]
		if _, declared := m.slot(key); declared && !set {
			return fmt.Errorf("parameter %s: the base leaves it open", quote(key))
		} else if !set {
			names = append(names, key)
		}
	}
	if len(names) > maxParams {
		return fmt.Errorf("more than %d parameters", maxParams)
	}
	slices.Sort(names)
	params, required, index, left := make([]param, len(names)), uint64(0), uint64(0), uint64(0)
	for slot, key := range names {
		from, at := base, 0
		if own, declared := m.slot(key); declared {
			from, at = m, own
		} else {
			at, _ = base.slot(key)
			left |= 1 << slot
		}
		params[slot] = from.params[at]
		required, index = required|(from.required>>at&1)<<slot, index|(from.index>>at&1)<<slot
	}
	m.names, m.params, m.required, m.index, m.open = names, params, required, index, left
	return nil
}

// compiler reads a macro's body into the template its invocations instantiate,
// or a default, whose text is not a template
type compiler struct {
	m        *macro
	template bool
	used     uint64 // the slots a template names
}

// compile reads v. plain reports a node that is v as written, so that the value
// holding it can stay one static node.
func (c *compiler) compile(v any, depth int) (n node, plain bool, err error) {
	if depth > maxNesting {
		return n, false, errNesting
	}
	switch v := v.(type) {
	case string:
		if c.template && strings.Contains(v, "$") {
			return c.text(v)
		}
	case map[string]any:
		return c.table(v, depth, false)
	case []any:
		return c.array(v, depth)
	}
	return node{op: opValue, value: v, size: 1}, true, nil
}

func (c *compiler) text(s string) (node, bool, error) {
	segs, err := c.parse(s)
	switch {
	case err != nil:
		return node{}, false, err
	case len(segs) > 1:
		return node{op: opText, segs: segs}, false, nil
	case segs[0].x != nil:
		return node{op: opExpr, value: segs[0].x}, false, nil
	case segs[0].slot < 0:
		return node{op: opValue, value: segs[0].text, size: 1}, false, nil
	}
	return node{op: opArg, slot: segs[0].slot}, false, nil
}

// parse splits a template into text and what is spliced in: a reference,
// ${name} or $name, the longest name that follows, or the expression any
// other ${...} holds; $$ is a literal $
func (c *compiler) parse(s string) ([]segment, error) {
	var segs []segment
	var lit strings.Builder
	refs := 0
	for i := 0; i < len(s); {
		if s[i] != '$' {
			lit.WriteByte(s[i])
			i++
			continue
		}
		if strings.HasPrefix(s[i:], "$$") {
			lit.WriteByte('$')
			i += 2
			continue
		}
		seg, end := segment{slot: -1}, i+1
		for end < len(s) && nameByte(s[end], end > i+1) {
			end++
		}
		name := s[i+1 : end]
		if braced := strings.HasPrefix(s[i:], "${"); braced {
			// A name alone is a reference, but true and false where no parameter is
			// so named: those are the expression's own
			closed := strings.IndexByte(s[i:], '}')
			if closed > 0 && validName(s[i+2:i+closed]) && !c.literal(s[i+2:i+closed]) {
				name, end = s[i+2:i+closed], i+closed+1
			} else {
				var err error
				if seg.x, end, err = c.formula(s, i+2); err != nil {
					return nil, err
				}
			}
		} else if name == "" {
			return nil, errors.New("a literal $ is written $$")
		}
		if seg.x == nil {
			slot, ok := c.m.slot(name)
			if !ok {
				return nil, fmt.Errorf("undeclared parameter %s", quote(name))
			}
			seg.slot, c.used = slot, c.used|1<<slot
		}
		if lit.Len() > 0 {
			segs = append(segs, segment{text: lit.String(), slot: -1})
			lit.Reset()
		}
		if segs, refs = append(segs, seg), refs+1; refs > maxRefs {
			return nil, fmt.Errorf("more than %d references in one text", maxRefs)
		}
		i = end
	}
	if lit.Len() > 0 || len(segs) == 0 {
		segs = append(segs, segment{text: lit.String(), slot: -1})
	}
	return segs, nil
}

// literal reports name is a boolean an expression writes, no parameter's name
func (c *compiler) literal(name string) bool {
	_, declared := c.m.slot(name)
	return !declared && (name == "true" || name == "false")
}

// table reads a table: an invocation when it holds the macro key, one static
// node when nothing in it is substituted, unless keep asks for its fields
func (c *compiler) table(t map[string]any, depth int, keep bool) (node, bool, error) {
	keys := sortedKeys(t)
	_, invokes := t[keyInvoke]
	n := node{op: opTable, size: 1}
	// What expand brings is no field: an invocation takes the key as an
	// argument, which no macro has, and an each has no place for it
	if spread, expands := t[keyExpand]; expands && keep {
		return n, false, at(errors.New("each takes arguments, not expand"), keyExpand)
	} else if expands && !invokes {
		keys, keep = slices.DeleteFunc(keys, func(k string) bool { return k == keyExpand }), true
		if err := c.expansions(&n, spread, depth+1); err != nil {
			return n, false, at(err, keyExpand)
		}
	}
	if invokes || keep {
		n.fields = make([]field, len(keys))
	}
	for i, k := range keys {
		f := field{key: k}
		plain := true
		if c.template && strings.Contains(k, "$") {
			segs, err := c.parse(k)
			if err != nil {
				return n, false, at(err, k)
			}
			if plain = false; len(segs) == 1 && segs[0].slot < 0 && segs[0].x == nil {
				f.key = segs[0].text
			} else {
				f.segs, n.dynamic = segs, true
			}
		}
		var same bool
		var err error
		if lists, ok := t[k].(map[string]any); ok && k == keyEach && invokes {
			f.node, same, err = c.table(lists, depth+1, true)
		} else {
			f.node, same, err = c.compile(t[k], depth+1)
		}
		if err != nil {
			return n, false, at(err, k)
		}
		if !(plain && same) && n.fields == nil {
			n.fields = make([]field, len(keys))
			for j, prev := range keys[:i] {
				n.fields[j] = field{key: prev, node: static(t[prev])}
			}
		}
		if n.fields != nil {
			n.fields[i] = f
		}
		n.size, n.height, n.late = n.size+f.node.size, max(n.height, f.node.height), n.late || f.node.late
	}
	n.height++
	switch {
	case invokes && !n.dynamic:
		return invocation(n.fields), false, nil
	case n.fields == nil:
		return node{op: opStatic, value: t, size: n.size, height: n.height}, true, nil
	}
	return n, false, nil
}

// expansions reads a table's expand into n: an invocation, or an array of
// them, whose results' keys the table takes beside its own
func (c *compiler) expansions(n *node, raw any, depth int) error {
	list, listed := raw.([]any)
	if n.spread = listed; !listed {
		list = []any{raw}
	}
	for i, el := range list {
		inv, ok := el.(map[string]any)
		_, invokes := inv[keyInvoke]
		sub, _, err := node{}, false, errExpand
		if ok && invokes {
			sub, _, err = c.table(inv, depth+1, false)
		}
		if err != nil && listed {
			return atIndex(err, i)
		} else if err != nil {
			return err
		}
		n.elems = append(n.elems, sub)
		n.size, n.height, n.late = n.size+sub.size, max(n.height, sub.height), n.late || sub.late
	}
	return nil
}

// formula is the expression an opExpr node computes
func (n *node) formula() *formula { return n.value.(*formula) }

// invocation is a table holding the macro key: its name, its each table, and
// the fields that are its arguments
func invocation(fields []field) node {
	n := node{op: opInvoke, elems: make([]node, 1, 2)}
	for _, f := range fields {
		switch n.late = n.late || f.node.late; f.key {
		case keyInvoke:
			n.elems[0] = f.node
		case keyEach:
			n.elems = append(n.elems, f.node)
			for i := range f.node.fields {
				n.late = n.late || f.node.fields[i].node.op == opExpr
			}
		default:
			n.fields = append(n.fields, f)
		}
	}
	return n
}

func (c *compiler) array(a []any, depth int) (node, bool, error) {
	n := node{op: opArray, size: 1}
	for i, el := range a {
		sub, plain, err := c.compile(el, depth+1)
		if err != nil {
			return n, false, atIndex(err, i)
		}
		if !plain && n.elems == nil {
			n.elems = make([]node, len(a))
			for j, prev := range a[:i] {
				n.elems[j] = static(prev)
			}
		}
		if n.elems != nil {
			n.elems[i] = sub
		}
		n.size, n.height, n.late = n.size+sub.size, max(n.height, sub.height), n.late || sub.late
	}
	n.height++
	if n.elems == nil {
		return node{op: opStatic, value: a, size: n.size, height: n.height}, true, nil
	}
	return n, false, nil
}

// static is the node of a value compile found plain
func static(v any) node {
	n := node{op: opValue, value: v}
	if n.size, n.height = measure(v); n.height > 0 {
		n.op = opStatic
	}
	return n
}

// measure is the values in v and its nesting, 0 for a scalar
func measure(v any) (size, height int) {
	size = 1
	switch v := v.(type) {
	case map[string]any:
		for _, x := range v {
			s, h := measure(x)
			size, height = size+s, max(height, h)
		}
	case []any:
		for _, x := range v {
			s, h := measure(x)
			size, height = size+s, max(height, h)
		}
	default:
		return 1, 0
	}
	return size, height + 1
}

// Check reports the first invocation a body or a default writes that cannot
// expand as written: a macro the set lacks, an argument it does not take, one
// written out of the wrong type or a required one left out, each as a value,
// or a macro that always reaches itself. A name spelled from arguments is not
// judged, so Check is for a set every Define has been given.
func (s *Set) Check() error {
	names := sortedKeys(s.macros)
	for _, name := range names {
		m := s.macros[name]
		err := at(s.check(&m.body, false), m.part)
		for slot := 0; slot < len(m.params) && err == nil; slot++ {
			if m.open>>slot&1 == 0 {
				err = at(at(s.check(&m.params[slot].def, false), m.names[slot]), "defaults")
			}
		}
		if err != nil {
			return in(err, name)
		}
	}
	// A macro whose body invokes it again by name, each aside, never expands
	state := make(map[string]int8, len(names))
	var chain []string
	var visit func(name string) error
	visit = func(name string) error {
		switch state[name] {
		case 1:
			from := slices.Index(chain, name)
			spelled := make([]string, 0, min(len(chain)-from, maxDepth+1))
			for _, link := range chain[from:] {
				if len(spelled) == maxDepth {
					spelled = append(spelled, "...")
					break
				}
				spelled = append(spelled, spell(link))
			}
			return in(fmt.Errorf("invokes itself through %s", strings.Join(spelled, " → ")), name)
		case 2:
			return nil
		}
		state[name], chain = 1, append(chain, name)
		for _, next := range s.macros[name].body.invoked(nil) {
			if s.macros[next] != nil {
				if err := visit(next); err != nil {
					return err
				}
			}
		}
		state[name], chain = 2, chain[:len(chain)-1]
		return nil
	}
	for _, name := range names {
		if err := visit(name); err != nil {
			return err
		}
	}
	return nil
}

// check judges the invocations under n, an array's element where element is set
func (s *Set) check(n *node, element bool) error {
	switch n.op {
	case opArray:
		for i := range n.elems {
			if err := s.check(&n.elems[i], true); err != nil {
				return atIndex(err, i)
			}
		}
	case opTable:
		for i := range n.fields {
			if err := s.check(&n.fields[i].node, false); err != nil {
				return at(err, n.fields[i].key)
			}
		}
		for i := range n.elems {
			if err := s.check(&n.elems[i], n.spread); err != nil && n.spread {
				return at(atIndex(err, i), keyExpand)
			} else if err != nil {
				return at(err, keyExpand)
			}
		}
	case opInvoke:
		return s.checkInvoke(n, element)
	}
	return nil
}

func (s *Set) checkInvoke(n *node, element bool) error {
	if len(n.elems) > 1 && !element {
		return errEachValue
	}
	var m *macro
	if name := &n.elems[0]; name.op == opValue {
		text, ok := name.value.(string)
		if !ok {
			return errors.New("macro name must be a string")
		}
		if m = s.macros[text]; m == nil {
			return fmt.Errorf("unknown macro %s", quote(text))
		}
	}
	given, settled := uint64(0), m != nil
	for i := range n.fields {
		f := &n.fields[i]
		if m != nil {
			slot, ok := m.slot(f.key)
			if !ok {
				return in(fmt.Errorf("unknown argument %s", quote(f.key)), m.name)
			}
			if k := m.params[slot].kind; (f.node.op == opValue || f.node.op == opStatic) && !k.holds(f.node.value) {
				return in(fmt.Errorf("argument %s: want %s, got %s", quote(f.key), kindNames[k], kindName(f.node.value)), m.name)
			}
			given |= 1 << slot
		}
		if err := s.check(&f.node, false); err != nil {
			return at(err, f.key)
		}
	}
	if len(n.elems) > 1 {
		each := &n.elems[1]
		if settled = settled && each.op == opTable && !each.dynamic; settled {
			for i := range each.fields {
				slot, ok := m.slot(each.fields[i].key)
				switch {
				case !ok:
					return in(fmt.Errorf("each: unknown argument %s", quote(each.fields[i].key)), m.name)
				case given>>slot&1 != 0:
					return in(fmt.Errorf("each: argument %s is also given directly", quote(each.fields[i].key)), m.name)
				}
				given |= 1 << slot
			}
		}
		if err := s.check(each, false); err != nil {
			return at(err, keyEach)
		}
	}
	if settled && m.required&^given != 0 {
		name := m.names[bits.TrailingZeros64(m.required&^given)]
		return in(fmt.Errorf("missing argument %s", quote(name)), m.name)
	}
	return nil
}

// invoked adds the macros n invokes by a name written out, each aside
func (n *node) invoked(names []string) []string {
	if n.op == opInvoke && len(n.elems) == 1 && n.elems[0].op == opValue {
		if text, ok := n.elems[0].value.(string); ok {
			names = append(names, text)
		}
	}
	for i := range n.elems {
		if n.op != opInvoke || i > 0 {
			names = n.elems[i].invoked(names)
		}
	}
	for i := range n.fields {
		names = n.fields[i].node.invoked(names)
	}
	return names
}

// Expand returns doc with every invocation replaced, under a budget of its own
// of MaxValues. doc is not modified, and the result shares no table or array
// with it or with the set. Arrays come back as []any, whatever form the parser
// gave them.
func (s *Set) Expand(doc map[string]any) (map[string]any, error) {
	return s.expand(nil, doc, nil)
}

// ExpandIn is Expand under b in place of a budget of the call's own: the
// documents expanded under one Budget are bounded together, and its Spent is
// what they wrote. A nil b is a budget of the call's own.
func (s *Set) ExpandIn(b *Budget, doc map[string]any) (map[string]any, error) {
	return s.expand(b, doc, nil)
}

// ExpandOrigin is ExpandIn that also returns where doc wrote each part of the
// result: nil where it wrote all of it as it stands.
func (s *Set) ExpandOrigin(b *Budget, doc map[string]any) (map[string]any, *Origin, error) {
	o := &Origin{}
	out, err := s.expand(b, doc, o)
	if err != nil || !o.traced() {
		o = nil
	}
	return out, o, err
}

// Origin is where a document wrote a table or an array of its expansion. A nil
// Origin is a part the document wrote as it stands.
type Origin struct {
	invoked bool
	spread  bool               // an invocation under an expand key wrote it
	element int                // which element of the key, -1 for one alone there
	above   int                // the tables between its own and the one holding the key
	keys    map[string]*Origin // a table's values with an invocation in or under them
	spans   []span             // an array's written elements, where one of them invokes
}

// span is a written element of an array: the elements it gave the result, and
// its origin where an invocation stands in it or under it
type span struct {
	n  int
	of *Origin
}

var byInvocation = &Origin{invoked: true}

// Key is the origin of the value o's table holds under key.
func (o *Origin) Key(key string) *Origin {
	if o == nil {
		return nil
	}
	return o.keys[key]
}

// Element is the origin of element i of o's array, and the index of the element
// the document wrote it as: one invocation's elements share theirs.
func (o *Origin) Element(i int) (written int, of *Origin) {
	if o == nil || o.spans == nil {
		return i, nil
	}
	for j, s := range o.spans {
		if i < s.n {
			return j, s.of
		}
		i -= s.n
	}
	return len(o.spans) + i, nil
}

// Invoked reports that an invocation wrote o's part of the result, so nothing
// under it is the document's.
func (o *Origin) Invoked() bool { return o != nil && o.invoked }

// Expand reports that the invocation is one under an expand key: element is its
// place in that key's array, -1 where it stands there alone, and above counts
// the tables between o's own and the one that holds the key, 0 for o's own.
func (o *Origin) Expand() (element, above int, ok bool) {
	if o == nil || !o.spread {
		return 0, 0, false
	}
	return o.element, o.above, true
}

// under is an origin for a value under o's part, nil where none is kept
func (o *Origin) under() *Origin {
	if o == nil {
		return nil
	}
	return &Origin{}
}

func (o *Origin) traced() bool {
	return o != nil && (o.invoked || o.keys != nil || o.spans != nil)
}

// settle drops the spans of an array no element of which invokes
func (o *Origin) settle() {
	if o != nil && !slices.ContainsFunc(o.spans, func(s span) bool { return s.of != nil }) {
		o.spans = nil
	}
}

func (s *Set) expand(b *Budget, doc map[string]any, o *Origin) (map[string]any, error) {
	if _, ok := doc[keyMacros]; ok {
		return nil, errDefinitions
	}
	if b == nil {
		b = &Budget{Max: s.MaxValues}
	}
	e := expander{set: s, limit: cmp.Or(b.Max, DefaultMaxValues), spent: b.Spent}
	out, _, err := e.walk(doc, 0, o)
	if b.Spent = e.spent; err != nil {
		return nil, in(err, "")
	}
	table, ok := out.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("document expands to a %s, not a table", kindName(out))
	}
	return table, nil
}

type expander struct {
	set   *Set
	limit int
	spent int      // of its budget
	nest  int      // the document's invocations being expanded, one an argument of the next
	stack []string // macros being expanded, outermost first
	args  []arg    // the arguments of the invocations being expanded, a call each
	keys  []string // the sorted keys of the tables being read, a run each
}

// arg is an argument and its nesting, 0 for a scalar
type arg struct {
	v any
	h int
}

// call is one invocation: its arguments are e.args[base+slot], and the lists
// of its each follow them, in slot order
type call struct {
	m     *macro
	base  int
	count int    // times the body is instantiated
	given uint64 // slots holding an argument; the rest take their default
	each  uint64 // slots bound per element of a list
}

func (e *expander) spend(n int) error {
	if n > e.limit-e.spent {
		e.spent = max(e.spent, e.limit)
		return fmt.Errorf("expansion exceeds %d values", e.limit)
	}
	e.spent += n
	return nil
}

// sorted puts t's keys, sorted, on e.keys and returns where they start. They
// are read by index, since a table under t moves the slice, and cut off after.
func (e *expander) sorted(t map[string]any) int {
	base := len(e.keys)
	for k := range t {
		e.keys = append(e.keys, k)
	}
	slices.Sort(e.keys[base:])
	return base
}

// walk copies v, a value of a document, for depth d of the result, with every
// invocation in it expanded; h is the copy's nesting. o, where it is asked
// for, takes where v wrote what.
func (e *expander) walk(v any, d int, o *Origin) (out any, h int, err error) {
	switch v := v.(type) {
	case map[string]any:
		if _, ok := v[keyInvoke]; ok {
			if o != nil {
				o.invoked = true
			}
			return e.invoke(v, d, nil)
		}
		if d >= maxNesting {
			return nil, 0, errNesting
		}
		out := make(map[string]any, len(v))
		base := e.sorted(v)
		expands := false
		for i := base; i < base+len(v); i++ {
			k := e.keys[i]
			if k == keyExpand {
				expands = true
				continue
			}
			under := o.under()
			x, xh, err := e.walk(v[k], d+1, under)
			if err != nil {
				return nil, 0, at(err, k)
			}
			if out[k], h = x, max(h, xh); under.traced() {
				if o.keys == nil {
					o.keys = map[string]*Origin{}
				}
				o.keys[k] = under
			}
		}
		e.keys = e.keys[:base]
		if expands {
			if h, err = e.siblings(v[keyExpand], out, d, h, o); err != nil {
				return nil, 0, at(err, keyExpand)
			}
		}
		return out, h + 1, nil
	case []any:
		if d >= maxNesting {
			return nil, 0, errNesting
		}
		out := make([]any, 0, len(v))
		for i, el := range v {
			if out, h, err = e.element(el, i, d, out, h, o); err != nil {
				return nil, 0, err
			}
		}
		o.settle()
		return out, h + 1, nil
	case []map[string]any:
		if d >= maxNesting {
			return nil, 0, errNesting
		}
		out := make([]any, 0, len(v))
		for i, el := range v {
			if out, h, err = e.element(el, i, d, out, h, o); err != nil {
				return nil, 0, err
			}
		}
		o.settle()
		return out, h + 1, nil
	}
	return v, 0, nil
}

// element appends an array's element i to out, expanded: an invocation's
// results, an array among them spliced in, or the element itself. o takes the
// span of the result it gave.
func (e *expander) element(el any, i, d int, out []any, h int, o *Origin) ([]any, int, error) {
	if t, ok := el.(map[string]any); ok {
		if _, ok := t[keyInvoke]; ok {
			before := len(out)
			_, xh, err := e.invoke(t, d+1, &out)
			if o != nil {
				o.spans = append(o.spans, span{len(out) - before, byInvocation})
			}
			return out, max(h, xh), atIndex(err, i)
		}
	}
	under := o.under()
	x, xh, err := e.walk(el, d+1, under)
	if o != nil {
		if !under.traced() {
			under = nil
		}
		o.spans = append(o.spans, span{1, under})
	}
	return append(out, x), max(h, xh), atIndex(err, i)
}

// siblings expands a document table's expand, an invocation or an array of
// them, and gives the table at depth d the keys of each result; h is the
// nesting of the table's values, and o takes which invocation wrote what
func (e *expander) siblings(raw any, out map[string]any, d, h int, o *Origin) (int, error) {
	if inv, ok := raw.(map[string]any); ok {
		if _, invokes := inv[keyInvoke]; !invokes {
			return h, errExpand
		}
		x, xh, err := e.invoke(inv, d, nil)
		if err == nil {
			err = join(out, x, o, -1)
		}
		return max(h, xh-1), err
	}
	var results []any
	one := func(el any, i int) error {
		inv, ok := el.(map[string]any)
		if _, invokes := inv[keyInvoke]; !ok || !invokes {
			return atIndex(errExpand, i)
		}
		_, xh, err := e.invoke(inv, d, &results)
		for _, x := range results {
			if err == nil {
				err = join(out, x, o, i)
			}
		}
		results, h = results[:0], max(h, xh-1)
		return atIndex(err, i)
	}
	switch list := raw.(type) {
	case []any:
		for i, el := range list {
			if err := one(el, i); err != nil {
				return h, err
			}
		}
	case []map[string]any:
		for i, el := range list {
			if err := one(el, i); err != nil {
				return h, err
			}
		}
	default:
		return h, errExpand
	}
	return h, nil
}

// join gives a table the keys of x, what element of its expand expanded to
func join(out map[string]any, x any, o *Origin, element int) error {
	table, ok := x.(map[string]any)
	if !ok {
		return fmt.Errorf("want a table to take keys from, got %s", kindName(x))
	}
	return merge(out, table, o, element, 0)
}

// merge moves src's keys into dst, a table meeting a table key by key at any
// depth; two other values under one key are an error that names the key
func merge(dst, src map[string]any, o *Origin, element, above int) error {
	if o != nil && o.keys == nil {
		o.keys = map[string]*Origin{}
	}
	for _, k := range sortedKeys(src) {
		have, twice := dst[k]
		if !twice {
			if dst[k] = src[k]; o != nil {
				o.keys[k] = &Origin{invoked: true, spread: true, element: element, above: above}
			}
			continue
		}
		a, _ := have.(map[string]any)
		b, _ := src[k].(map[string]any)
		if a == nil || b == nil {
			return fmt.Errorf("key %s is written twice", quote(k))
		}
		// A table met with no origin is its writer's: the document's own, or
		// the invocation's that wrote the table it stands in
		var under *Origin
		if o != nil {
			if under = o.keys[k]; under == nil {
				under = &Origin{invoked: o.spread, spread: o.spread, element: o.element, above: o.above + 1}
				o.keys[k] = under
			}
		}
		if err := merge(a, b, under, element, above+1); err != nil {
			return at(err, k)
		}
	}
	return nil
}

// open finds the macro an invocation names
func (e *expander) open(name any) (*macro, error) {
	s, ok := name.(string)
	if !ok {
		return nil, errors.New("macro name must be a string")
	}
	m := e.set.macros[s]
	switch {
	case m == nil:
		return nil, fmt.Errorf("unknown macro %s", quote(s))
	case slices.Contains(e.stack, s):
		chain := make([]string, len(e.stack))
		for i, name := range e.stack {
			chain[i] = spell(name)
		}
		return nil, in(fmt.Errorf("invokes itself through %s", strings.Join(chain, " → ")), s)
	case len(e.stack) >= maxDepth:
		return nil, fmt.Errorf("macros nest deeper than %d", maxDepth)
	}
	return m, nil
}

func (e *expander) push(m *macro) call {
	base := len(e.args)
	e.args = append(e.args, make([]arg, len(m.params))...)
	return call{m: m, base: base, count: 1}
}

// invoke is invokeRaw for an invocation a document writes. One may be an
// argument of the next at one depth of the result, so their own nesting is
// held to what a result's may be.
func (e *expander) invoke(inv map[string]any, d int, dst *[]any) (any, int, error) {
	if e.nest >= maxNesting {
		return nil, 0, errNesting
	}
	e.nest++
	v, h, err := e.invokeRaw(inv, d, false, dst)
	e.nest--
	return v, h, err
}

// invokeRaw expands the invocation a table is, in a document or once a body's
// keys are spelled: expanded says its values already are. As an array's element
// it appends its results to dst; as a value it gives one.
func (e *expander) invokeRaw(inv map[string]any, d int, expanded bool, dst *[]any) (any, int, error) {
	lists, iterated := inv[keyEach]
	if iterated && dst == nil {
		return nil, 0, errEachValue
	}
	if table, _ := lists.(map[string]any); table[keyExpand] != nil {
		return nil, 0, at(at(errors.New("each takes arguments, not expand"), keyExpand), keyEach)
	}
	m, err := e.open(inv[keyInvoke])
	if err != nil {
		return nil, 0, err
	}
	// Arguments are expanded where they are written, before binding
	c := e.push(m)
	base := e.sorted(inv)
	for i := base; i < base+len(inv); i++ {
		k := e.keys[i]
		if k == keyInvoke || k == keyEach {
			continue
		}
		slot, ok := m.slot(k)
		if !ok {
			return nil, 0, in(fmt.Errorf("unknown argument %s", quote(k)), m.name)
		}
		v, h := inv[k], 0
		if expanded {
			_, h = measure(v)
		} else if v, h, err = e.walk(v, d, nil); err != nil {
			return nil, 0, at(err, k)
		}
		if err := e.put(&c, slot, v, h); err != nil {
			return nil, 0, in(err, m.name)
		}
	}
	e.keys = e.keys[:base]
	if iterated {
		h := 0
		if expanded {
			_, h = measure(lists)
		} else if lists, h, err = e.walk(lists, d, nil); err != nil {
			return nil, 0, at(err, keyEach)
		}
		if err := e.lists(&c, lists, h); err != nil {
			return nil, 0, in(err, m.name)
		}
	}
	return e.run(&c, d, dst)
}

// invokeNode expands an invocation a body holds. An argument that is a
// reference or static is lent to the macro invoked, which copies what it places.
func (e *expander) invokeNode(n *node, f *call, d int, dst *[]any) (any, int, error) {
	if len(n.elems) > 1 && dst == nil {
		return nil, 0, errEachValue
	}
	name, _, err := e.inst(&n.elems[0], f, d)
	if err != nil {
		return nil, 0, at(err, keyInvoke)
	}
	m, err := e.open(name)
	if err != nil {
		return nil, 0, err
	}
	c := e.push(m)
	for i := range n.fields {
		fld := &n.fields[i]
		slot, ok := m.slot(fld.key)
		if !ok {
			return nil, 0, in(fmt.Errorf("unknown argument %s", quote(fld.key)), m.name)
		}
		v, h, err := e.pass(&fld.node, f, d)
		if err != nil {
			return nil, 0, at(err, fld.key)
		}
		if err := e.put(&c, slot, v, h); err != nil {
			return nil, 0, in(err, m.name)
		}
	}
	if len(n.elems) == 1 {
		return e.run(&c, d, dst)
	}
	if each := &n.elems[1]; each.op == opTable && !each.dynamic && len(each.fields) > 0 {
		for i := range each.fields {
			fld := &each.fields[i]
			v, h, err := e.pass(&fld.node, f, d)
			if err != nil {
				return nil, 0, at(at(err, fld.key), keyEach)
			}
			if err := e.list(&c, fld.key, v, h); err != nil {
				return nil, 0, in(err, m.name)
			}
		}
		return e.run(&c, d, dst)
	}
	lists, h, err := e.inst(&n.elems[1], f, d)
	if err != nil {
		return nil, 0, at(err, keyEach)
	}
	if err := e.lists(&c, lists, h); err != nil {
		return nil, 0, in(err, m.name)
	}
	return e.run(&c, d, dst)
}

// pass is an argument for an invocation in a body: a reference or a static
// value as it stands, lent, else a value made for it
func (e *expander) pass(n *node, f *call, d int) (any, int, error) {
	switch n.op {
	case opArg:
		return e.use(f, n.slot, d, false)
	case opValue, opStatic:
		return n.value, n.height, nil
	}
	return e.inst(n, f, d)
}

// eval computes a body's expression for call c, charging what it computes
func (e *expander) eval(x *formula, c *call, d int) (any, error) {
	sc := scope{e: e, c: *c, d: d}
	v, err := x.root.eval(&sc)
	if err != nil {
		return nil, fmt.Errorf("expression %s: %w", quote(x.text), err)
	}
	return v, nil
}

// compute is eval for a value that stands at depth d of the result or is an
// argument: a scalar charged as one value, a table or an array copied, so no
// two places share one, its values charged first and its nesting checked
func (e *expander) compute(x *formula, c *call, d int) (any, int, error) {
	v, err := e.eval(x, c, d)
	if err != nil {
		return nil, 0, err
	}
	r, ranged := v.(series)
	n, h := measure(v)
	switch {
	case ranged:
		n, h = r.count+1, 1
	case h == 0:
		return v, 0, e.spend(1)
	}
	if d+h > maxNesting {
		return nil, 0, errNesting
	}
	if err := e.spend(n); err != nil {
		return nil, 0, err
	}
	if ranged {
		return r.build(), 1, nil
	}
	v, _ = clone(v)
	return v, h, nil
}

func (e *expander) put(c *call, slot int, v any, h int) error {
	if k := c.m.params[slot].kind; !k.holds(v) {
		return fmt.Errorf("argument %s: want %s, got %s", quote(c.m.names[slot]), kindNames[k], kindName(v))
	}
	e.args[c.base+slot] = arg{v, h}
	c.given |= 1 << slot
	return nil
}

// lists reads an each table, whose nesting is h: its arrays all one length
func (e *expander) lists(c *call, v any, h int) error {
	table, ok := v.(map[string]any)
	if !ok || len(table) == 0 {
		return errEach
	}
	base := e.sorted(table)
	// The arrays are bound with one nesting, the table's less its own level. A
	// shared value is no part of that beside each, so with one in the table the
	// arrays are measured.
	zh := h - 1
	for i := base; i < base+len(table); i++ {
		if _, zipped := table[e.keys[i]].([]any); zipped {
			continue
		}
		zh = 0
		for j := base; j < base+len(table); j++ {
			if list, zipped := table[e.keys[j]].([]any); zipped {
				_, lh := measure(list)
				zh = max(zh, lh)
			}
		}
		break
	}
	for i := base; i < base+len(table); i++ {
		x, xh := table[e.keys[i]], zh
		if _, zipped := x.([]any); !zipped {
			_, xh = measure(x) // its own nesting, as an argument beside each has
		}
		if err := e.list(c, e.keys[i], x, xh); err != nil {
			return err
		}
	}
	e.keys = e.keys[:base]
	return nil
}

// list binds one parameter of an each: to its array, an element an expansion,
// or to a value that is no array, which every expansion shares as an argument
// beside each. Keys arrive sorted, as slots are, so the arrays stand after the
// arguments in slot order.
func (e *expander) list(c *call, key string, v any, h int) error {
	slot, declared := c.m.slot(key)
	if !declared {
		return fmt.Errorf("each: unknown argument %s", quote(key))
	}
	list, zipped := v.([]any)
	switch {
	case c.given&(1<<slot) != 0:
		return fmt.Errorf("each: argument %s is also given directly", quote(key))
	case !zipped:
		if err := e.put(c, slot, v, h); err != nil {
			return fmt.Errorf("each: %w", err)
		}
		return nil
	case c.each != 0 && len(list) != c.count:
		return fmt.Errorf("each: argument %s has %d elements, the others %d", quote(key), len(list), c.count)
	}
	for i, x := range list {
		if k := c.m.params[slot].kind; !k.holds(x) {
			return fmt.Errorf("each: argument %s[%d]: want %s, got %s", quote(key), i, kindNames[k], kindName(x))
		}
	}
	e.args = append(e.args, arg{list, h})
	c.each, c.count = c.each|1<<slot, len(list)
	return nil
}

// run instantiates c's body once, or once per element of its lists, zipped, and
// ends the call. In an array each result is appended to dst, an array spliced in.
func (e *expander) run(c *call, d int, dst *[]any) (v any, h int, err error) {
	m := c.m
	if missing := m.required &^ (c.given | c.each); missing != 0 {
		name := m.names[bits.TrailingZeros64(missing)]
		return nil, 0, in(fmt.Errorf("missing argument %s", quote(name)), m.name)
	}
	auto := m.index &^ (c.given | c.each)
	c.given |= c.each | auto
	e.stack = append(e.stack, m.name)
	for i := range c.count {
		for a := auto; a != 0; a &= a - 1 {
			e.args[c.base+bits.TrailingZeros64(a)] = arg{int64(i), 0}
		}
		next := c.base + len(m.params)
		for each := c.each; each != 0; each &= each - 1 {
			l := e.args[next]
			e.args[c.base+bits.TrailingZeros64(each)] = arg{l.v.([]any)[i], max(l.h-1, 0)}
			next++
		}
		x, xh, err := e.inst(&m.body, c, d)
		if err != nil {
			return nil, 0, in(at(err, m.part), m.name)
		}
		list, splice := x.([]any)
		switch {
		case dst == nil:
			v, h = x, xh
		case splice:
			*dst, h = append(*dst, list...), max(h, xh-1)
		default:
			*dst, h = append(*dst, x), max(h, xh)
		}
	}
	e.stack = e.stack[:len(e.stack)-1]
	clear(e.args[c.base:])
	e.args = e.args[:c.base]
	return v, h, nil
}

// use reads a parameter: its argument, else its default. For a place in the
// result at depth d a table or array is copied, so no two places share one; for
// another invocation it is lent as it stands.
func (e *expander) use(c *call, slot, d int, place bool) (v any, h int, err error) {
	if c.given&(1<<slot) != 0 {
		a := e.args[c.base+slot]
		v, h = a.v, a.h
	} else if p := &c.m.params[slot]; p.def.op == opValue || p.def.op == opStatic {
		v, h = p.def.value, p.def.height
	} else {
		// A default that invokes is expanded for this use, to one value
		if v, h, err = e.inst(&p.def, nil, d); err == nil && !p.kind.holds(v) {
			err = fmt.Errorf("default for %s: want %s, got %s", quote(c.m.names[slot]), kindNames[p.kind], kindName(v))
		}
		return v, h, err
	}
	if !place {
		return v, h, nil
	}
	if d+h > maxNesting {
		return nil, 0, errNesting
	}
	n := 1
	if h > 0 {
		v, n = clone(v)
	}
	return v, h, e.spend(n)
}

// inst instantiates a body's node for one call, at depth d of the result
func (e *expander) inst(n *node, c *call, d int) (any, int, error) {
	switch n.op {
	case opValue:
		return n.value, 0, e.spend(1)
	case opStatic:
		if d+n.height > maxNesting {
			return nil, 0, errNesting
		}
		if err := e.spend(n.size); err != nil {
			return nil, 0, err
		}
		v, _ := clone(n.value)
		return v, n.height, nil
	case opArg:
		return e.use(c, n.slot, d, true)
	case opText:
		s, err := e.text(n.segs, c)
		if err != nil {
			return nil, 0, err
		}
		return s, 0, e.spend(1)
	case opExpr:
		return e.compute(n.formula(), c, d)
	case opArray:
		return e.instArray(n, c, d)
	case opTable:
		t, h, err := e.instTable(n, c, d)
		if err != nil {
			return nil, 0, err
		}
		if _, invokes := t[keyInvoke]; invokes && n.dynamic {
			return e.invokeRaw(t, d, true, nil)
		}
		return t, h, nil
	}
	return e.invokeNode(n, c, d, nil)
}

func (e *expander) instArray(n *node, c *call, d int) (any, int, error) {
	if d >= maxNesting {
		return nil, 0, errNesting
	}
	if err := e.spend(1); err != nil {
		return nil, 0, err
	}
	out, h := make([]any, 0, len(n.elems)), 0
	for i := range n.elems {
		var x any
		var xh int
		var err error
		switch el := &n.elems[i]; {
		case el.op == opInvoke:
			_, xh, err = e.invokeNode(el, c, d+1, &out)
		case el.op == opTable && el.dynamic:
			var t map[string]any
			if t, xh, err = e.instTable(el, c, d+1); err != nil {
				break
			}
			if _, invokes := t[keyInvoke]; invokes {
				_, xh, err = e.invokeRaw(t, d+1, true, &out)
			} else {
				out = append(out, t)
			}
		default:
			if x, xh, err = e.inst(el, c, d+1); err == nil {
				out = append(out, x)
			}
		}
		if err != nil {
			return nil, 0, atIndex(err, i)
		}
		h = max(h, xh)
	}
	return out, h + 1, nil
}

// instTable instantiates a table's fields. A key spelled from arguments is
// checked against the others: two arguments may spell one key.
func (e *expander) instTable(n *node, c *call, d int) (map[string]any, int, error) {
	if d >= maxNesting {
		return nil, 0, errNesting
	}
	if err := e.spend(1); err != nil {
		return nil, 0, err
	}
	out, h := make(map[string]any, len(n.fields)), 0
	for i := range n.fields {
		f := &n.fields[i]
		key := f.key
		if f.segs != nil {
			var err error
			if key, err = e.text(f.segs, c); err != nil {
				return nil, 0, at(err, f.key)
			} else if key == keyExpand {
				return nil, 0, at(fmt.Errorf("arguments spell the key %s, which no table holds", keyExpand), f.key)
			}
		}
		if _, dup := out[key]; dup && n.dynamic {
			return nil, 0, at(fmt.Errorf("key %s appears twice after substitution", quote(key)), f.key)
		}
		v, vh, err := e.inst(&f.node, c, d+1)
		if err != nil {
			return nil, 0, at(err, f.key)
		}
		out[key], h = v, max(h, vh)
	}
	// What its expand brings: each invocation's result a table of keys
	var results []any
	for i := range n.elems {
		el, dst := &n.elems[i], &results
		if !n.spread {
			dst = nil
		}
		var x any
		var xh int
		var err error
		if el.op == opInvoke {
			x, xh, err = e.invokeNode(el, c, d, dst)
		} else if x, xh, err = e.instTable(el, c, d); err == nil {
			// Its keys were spelled from arguments: it holds the macro key as written
			x, xh, err = e.invokeRaw(x.(map[string]any), d, true, dst)
		}
		if dst == nil {
			results = append(results, x)
		}
		for _, x := range results {
			if err == nil {
				err = join(out, x, nil, i)
			}
		}
		if results, h = results[:0], max(h, xh-1); err != nil && n.spread {
			return nil, 0, at(atIndex(err, i), keyExpand)
		} else if err != nil {
			return nil, 0, at(err, keyExpand)
		}
	}
	return out, h + 1, nil
}

// text splices arguments and what expressions compute into a template's text:
// each a string, an integer or a boolean. What it writes past a value's worth
// of bytes is charged as it is written, so a long argument is not spliced free.
func (e *expander) text(segs []segment, c *call) (string, error) {
	var b strings.Builder
	paid := 0
	for i := range segs {
		if owed := b.Len() / textUnit; owed > paid {
			if err := e.spend(owed - paid); err != nil {
				return "", err
			}
			paid = owed
		}
		s := &segs[i]
		if s.slot < 0 && s.x == nil {
			b.WriteString(s.text)
			continue
		}
		var v any
		if s.x != nil {
			var err error
			if v, err = e.eval(s.x, c, 0); err != nil {
				return "", err
			}
		} else if v = c.m.params[s.slot].value; c.given&(1<<s.slot) != 0 {
			v = e.args[c.base+s.slot].v
		}
		switch v := v.(type) {
		case string:
			b.WriteString(v)
		case int64:
			b.WriteString(strconv.FormatInt(v, 10))
		case bool:
			b.WriteString(strconv.FormatBool(v))
		default:
			if kindOf(v) != kindInt && s.x != nil {
				return "", fmt.Errorf("expression %s: a %s cannot be part of a string", quote(s.x.text), kindName(v))
			} else if kindOf(v) != kindInt {
				return "", fmt.Errorf("%s argument %s cannot be part of a string", kindName(v), quote(c.m.names[s.slot]))
			}
			fmt.Fprint(&b, v)
		}
	}
	return b.String(), e.spend(b.Len()/textUnit - paid)
}

// copied is clone for a tree no bound has been checked on: it refuses one
// nested past what a result may be
func copied(v any, d int) (any, error) {
	if d > maxNesting {
		return nil, errNesting
	}
	var err error
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, x := range v {
			if out[k], err = copied(x, d+1); err != nil {
				return nil, err
			}
		}
		return out, nil
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			if out[i], err = copied(x, d+1); err != nil {
				return nil, err
			}
		}
		return out, nil
	case []map[string]any:
		out := make([]any, len(v))
		for i, x := range v {
			if out[i], err = copied(x, d+1); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return v, nil
}

// clone copies v, arrays as []any, and counts the values in it
func clone(v any) (any, int) {
	n := 1
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, x := range v {
			c, m := clone(x)
			out[k], n = c, n+m
		}
		return out, n
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			c, m := clone(x)
			out[i], n = c, n+m
		}
		return out, n
	case []map[string]any:
		out := make([]any, len(v))
		for i, x := range v {
			c, m := clone(x)
			out[i], n = c, n+m
		}
		return out, n
	}
	return v, 1
}

// foldSteps bounds a fold: the steps it may take, a value read, compared or
// written, for each value of its input times each value the set's macros hold
const foldSteps = 64

// part is a table or array of a value being folded: its keys sorted or its
// elements, a scalar as it stands and a table or array a part of its own
type part struct {
	table bool
	lent  bool // an array of values an each took, the fold's own until a fit keeps it
	run   bool // an element that folds into a run with its neighbours
	zero  bool // a value a key may leave out: an empty array, a table of nothing else
	flat  bool // holds no table and no array, but those a key may leave out
	keys  []string
	kids  []any
	cost  int   // the values it is written in once folded, a zero under a key none
	fit   *fit  // a table: the invocation it folds to, nil for none
	runs  []run // an array: the elements that fold together
}

// fit is a macro and the arguments under which it expands to a part, or to a
// run of an array's elements up to to
type fit struct {
	m    *macro
	args []any // by slot: a scalar, a part, or left for one its default gives
	cost int   // the values the invocation writes
	save int   // those it writes fewer than what it replaces
	n    int   // its arguments
	to   int
}

type run struct {
	from int
	fit
}

// shape is a macro that expands to a table, and the keys the table may hold as
// a set of bits, one a key by its hash: every bit where arguments spell a key
type shape struct {
	m    *macro
	keys uint64
}

// left stands for an argument an invocation leaves to its default, and unknown
// for a zero an each took of an any parameter: written 0, unless a value that
// is there says which zero it is
var (
	left    = new(part)
	unknown = &part{cost: 1, zero: true}
)

// slot is a parameter while a body is matched: free until a value is found for
// it, bound to one of the input's, blank where all that is known of an any
// parameter is that it is some zero, plain with one of the set's values, or
// given by the node an invocation or a default wrote, read in its own frame
type slot struct {
	state uint8
	val   any
	node  *node
	in    frame
}

const (
	free uint8 = iota
	bound
	blank
	plain
	given
)

// frame is a macro whose body is being matched: its slots are slots[base:]
type frame struct {
	m    *macro
	base int
}

// check is a computed value met before the parameters it reads were settled:
// an expression, or a text holding one, its frame, and what stands in its place
type check struct {
	expr *formula
	segs []segment
	fr   frame
	x    any
	here bool
}

// What an expression reads of a parameter still free: nothing, so its value
// waits for the rest of the body; its default, which the parameter is then held
// to; or, once nothing more can bind it, its default or its type's zero
const (
	unsettled uint8 = iota
	commit
	final
)

type folder struct {
	set     *Set
	exp     expander // spends a budget of the fold's own
	tables  []shape  // by name: the macros a table may be an invocation of
	splices []*macro // those whose expansion an array takes element by element
	next    []int    // where in an array each of splices is tried next
	count   int      // the values read
	parts   int      // the tables and arrays among them
	named   int      // the keys of the tables
	steps   int
	limit   int
	over    bool
	careful bool // every fit is expanded before it stands
	depth   int  // invocations entered
	eager   int  // elements taken by an each whose length the body leaves open
	blanks  int  // the values the body in hand writes under keys that hold a zero
	void    int  // keys entered that hold a zero, or are left out for one
	shut    int  // parts entered that are folded, whose own keys are not written
	slots   []slot
	later   []check // computed values that wait for their body to bind its parameters
	cols    []any   // the computed columns of the eaches being matched, nil for a written one
	reading uint8   // what an expression reads of a parameter still free
	loose   uint64  // the root's parameters an each in hand binds from its elements
	trail   []int   // the slots bound, so a failed expansion of an each is undone
	pool    []part  // what read has yet to take: parts, their keys, their values
	keys    []string
	kids    []any
	seen    []bool
	ints    []int
	vals    []any
	lists   []part
	elems   []any
	args    []any
	fits    []fit
}

// Fold returns v, an expanded value, with every table and every run of an
// array's elements that an invocation of one of the set's macros expands to
// replaced by that invocation: the inverse of Expand, its rules in the README.
// v is not modified and the result shares nothing with it. What no macro
// expands to stays as it is; a fold that passes its bound is an error.
func (s *Set) Fold(v any) (any, error) {
	if t, ok := v.(map[string]any); ok {
		if _, ok := t[keyMacros]; ok {
			return nil, errDefinitions
		}
	}
	f := folder{set: s}
	f.exp.set = s
	if err := f.tally(v, 0); err != nil {
		return nil, err
	}
	f.pool, f.keys, f.kids = make([]part, f.parts+1), make([]string, f.named), make([]any, f.count)
	root := f.read(v)
	weight := 1
	for _, name := range sortedKeys(s.macros) {
		m := s.macros[name]
		weight += 1 + m.body.weight()
		for i := range m.params {
			weight += m.params[i].def.weight()
		}
		n := s.result(m, 0)
		table, _ := n.value.(map[string]any)
		switch _, list := n.value.([]any); {
		case n.op == opArray || list:
			f.splices = append(f.splices, m)
		case table != nil:
			keys := uint64(0)
			for k := range table {
				keys |= bit(k)
			}
			f.tables = append(f.tables, shape{m, keys})
		case n.op == opTable:
			keys := uint64(0)
			for i := range n.fields {
				keys |= bit(n.fields[i].key)
			}
			if n.dynamic {
				keys = math.MaxUint64
			}
			f.tables = append(f.tables, shape{m, keys})
		}
	}
	f.next = make([]int, len(f.splices))
	if f.limit = math.MaxInt; f.count < f.limit/foldSteps/weight {
		f.limit = foldSteps * (f.count + 1) * weight
	}
	// A fit is trusted first and the whole result expanded once; only a result
	// that does not come back has every fit expanded as it is chosen
	for range 2 {
		f.fold(root, 0)
		if out := f.write(root); f.holds(out, root, nil, 0) {
			return out, nil
		}
		f.careful = true
	}
	if f.over {
		return nil, fmt.Errorf("fold exceeds %d steps", f.limit)
	}
	out, _ := clone(v)
	return out, nil
}

// param is a parameter as an expression reads it, where the fold has settled it
func (f *folder) param(fr frame, i int) (any, error) {
	v, err := f.settled(fr, i)
	return reads(fr.m.params[i].kind, v), err
}

// settled is the value the fold holds for a parameter: what gives it, what it
// is bound to, or for one still free what f.reading says
func (f *folder) settled(fr frame, i int) (any, error) {
	at := fr.base + i
	switch s := f.slots[at]; {
	case s.state == given:
		return f.value(s.node, s.in)
	case s.state == bound || s.state == plain || s.state == blank && f.reading == final:
		return s.val, nil
	case s.state != free || f.reading == unsettled:
		return nil, errUnsettled
	}
	// One still free that an each binds from its elements is never a default:
	// any in a body's own each, and the root's an each in hand holds
	p := &fr.m.params[i]
	switch required := fr.m.required>>i&1 != 0; {
	case fr.base != 0 || f.loose>>i&1 != 0:
		return nil, errUnsettled
	case fr.m.index>>i&1 != 0:
		// The body in hand is written alone, so its place is the first
		if f.reading == commit {
			f.slots[at] = slot{state: plain, val: int64(0)}
			f.trail = append(f.trail, at)
		}
		return int64(0), nil
	case required && f.reading == final:
		return zero(p.kind), nil
	case required:
		return nil, errUnsettled
	case f.reading == commit:
		f.slots[at] = slot{state: given, node: &p.def}
		f.trail = append(f.trail, at)
	}
	return f.value(&p.def, frame{})
}

// value is what a node gives a parameter an expression reads: a value, a
// reference, an expression or a text, and nothing a body would have to build
func (f *folder) value(n *node, fr frame) (any, error) {
	switch n.op {
	case opValue, opStatic:
		return n.value, nil
	case opArg:
		return f.settled(fr, n.slot)
	case opExpr:
		return f.eval(n.formula(), fr)
	case opText:
		var b strings.Builder
		for i := range n.segs {
			t, ok := f.piece(&n.segs[i], fr)
			if !ok {
				return nil, errUnsettled
			}
			b.WriteString(t)
		}
		return b.String(), nil
	}
	return nil, errUnsettled
}

func (f *folder) eval(x *formula, fr frame) (any, error) {
	sc := scope{f: f, fr: fr}
	return x.root.eval(&sc)
}

// compute is eval with a parameter still free read as how says
func (f *folder) compute(x *formula, fr frame, how uint8) (any, error) {
	was := f.reading
	f.reading = how
	v, err := f.eval(x, fr)
	f.reading = was
	return v, err
}

// is reports v, what an expression computed, is x, or with here false is a
// zero value a key may leave out
func (f *folder) is(v, x any, here bool) bool {
	p, ok := v.(*part)
	r, ranged := v.(series)
	switch {
	case ok && !here:
		return f.zero(p)
	case ok:
		return f.equal(p, x)
	case ranged:
		// Its length is compared before any element is
		q, _ := x.(*part)
		ok = r.count == 0 && !here || q != nil && !q.table && len(q.kids) == r.count
		for i := 0; i < r.count && ok && here; i++ {
			ok = f.same(r.at(i), q.kids[i])
		}
		return ok
	case !here:
		return f.blank(v)
	}
	return f.same(v, x)
}

// judge settles the computed values that waited since mark, the texts first,
// since a text may still bind a parameter an expression reads
func (f *folder) judge(mark int, how uint8) bool {
	if len(f.later) == mark {
		return true
	}
	ok, was := true, f.reading
	f.reading = how
	for pass := 0; pass < 2 && ok; pass++ {
		for i := mark; i < len(f.later) && ok; i++ {
			switch c := f.later[i]; {
			case (c.segs != nil) != (pass == 0):
			case c.segs != nil:
				ok = f.text(c.segs, c.fr, c.x.(string), false)
			default:
				v, err := f.eval(c.expr, c.fr)
				ok = err == nil && f.is(v, c.x, c.here)
			}
		}
	}
	f.reading, f.later = was, f.later[:mark]
	return ok
}

// weight is the values a template holds
func (n *node) weight() int {
	if n.op == opStatic {
		return n.size
	}
	w := 1
	if n.op == opExpr {
		w += n.formula().terms
	}
	for i := range n.segs {
		if x := n.segs[i].x; x != nil {
			w += x.terms
		}
	}
	for i := range n.elems {
		w += n.elems[i].weight()
	}
	for i := range n.fields {
		w += n.fields[i].node.weight()
	}
	return w
}

// result is the node a macro's body writes its value from, through any base
func (s *Set) result(m *macro, depth int) *node {
	n := &m.body
	if n.op == opInvoke && depth < maxDepth {
		name, _ := n.elems[0].value.(string)
		if b := s.macros[name]; b != nil {
			return s.result(b, depth+1)
		}
	}
	return n
}

// wrote counts a value the body in hand writes under a key holding a zero
func (f *folder) wrote() {
	if f.void > 0 && f.shut == 0 {
		f.blanks++
	}
}

func (f *folder) step() bool {
	if f.steps++; f.steps > f.limit {
		f.over = true
	}
	return !f.over
}

// tally counts the values of v, its tables and arrays, and the keys of its
// tables, so that read takes every part from three arrays
func (f *folder) tally(v any, d int) error {
	f.count++
	var err error
	switch v := v.(type) {
	case map[string]any:
		f.parts, f.named = f.parts+1, f.named+len(v)
		for _, x := range v {
			if err = cmp.Or(err, f.tally(x, d+1)); d >= maxNesting {
				return errNesting
			}
		}
	case []any:
		f.parts++
		for _, x := range v {
			if err = cmp.Or(err, f.tally(x, d+1)); d >= maxNesting {
				return errNesting
			}
		}
	case []map[string]any:
		f.parts++
		for _, x := range v {
			if err = cmp.Or(err, f.tally(x, d+1)); d >= maxNesting {
				return errNesting
			}
		}
	}
	return err
}

// read copies the shape of v into parts
func (f *folder) read(v any) any {
	p := &f.pool[0]
	switch v := v.(type) {
	case map[string]any:
		f.pool, p.table, p.keys, p.kids = f.pool[1:], true, f.keys[:0:len(v)], f.kids[:len(v):len(v)]
		f.keys, f.kids = f.keys[len(v):], f.kids[len(v):]
		for k := range v {
			p.keys = append(p.keys, k)
		}
		slices.Sort(p.keys)
		for i, k := range p.keys {
			p.kids[i] = f.read(v[k])
		}
	case []any:
		f.pool, p.kids, f.kids = f.pool[1:], f.kids[:len(v):len(v)], f.kids[len(v):]
		for i, x := range v {
			p.kids[i] = f.read(x)
		}
	case []map[string]any:
		f.pool, p.kids, f.kids = f.pool[1:], f.kids[:len(v):len(v)], f.kids[len(v):]
		for i, x := range v {
			p.kids[i] = f.read(x)
		}
	default:
		return v
	}
	return p
}

// fold settles what x and every part under it are written as, the inner first:
// an argument is itself a folded part, so a fit's cost is known when it is met
func (f *folder) fold(x any, d int) {
	p, ok := x.(*part)
	if !ok || f.over {
		return
	}
	for _, k := range p.kids {
		f.fold(k, d+1)
	}
	// A key holding a zero costs nothing, there or not, so a value costs the same
	// in every shape the fold calls the same, and folds the same from each
	p.fit, p.runs, p.run, p.cost, p.zero, p.flat = nil, p.runs[:0], false, 1, p.table || len(p.kids) == 0, true
	keys := uint64(0)
	for i, k := range p.kids {
		if q, ok := k.(*part); ok && !q.zero {
			p.flat = false
		}
		if !p.table {
			p.cost += cost(k)
		} else if keys |= bit(p.keys[i]); !f.zero(k) {
			p.cost, p.zero = p.cost+cost(k), false
		}
	}
	if p.table {
		f.table(p, keys, d)
	} else {
		f.array(p, d)
	}
}

func cost(x any) int {
	if p, ok := x.(*part); ok {
		return p.cost
	}
	return 1
}

// table tries every macro on a table whose keys are keys. A macro writes them
// only if its own include them all, so most are refused before anything is
// matched; a table holding nothing but zeros is left as it is, or it would
// fold to an invocation holding one, without end.
func (f *folder) table(p *part, keys uint64, d int) {
	for i := 0; i < len(f.tables) && !p.zero && !f.over; i++ {
		if keys&^f.tables[i].keys != 0 {
			continue
		}
		root := f.enter(f.tables[i].m)
		if f.match(&root.m.body, root, p, true) && f.judge(0, final) {
			f.found(root, p.cost, 0, p.flat)
		}
		f.later = f.later[:0]
		f.leave(root)
	}
	if p.fit = f.choose(p, 0, d); p.fit != nil {
		p.cost = p.fit.cost
	}
}

// bit is a key's place in a set of keys
func bit(key string) uint64 {
	h := uint32(2166136261)
	for i := range len(key) {
		h = (h ^ uint32(key[i])) * 16777619
	}
	return 1 << (h >> 26)
}

// array tries every macro that expands to an array on the elements from each
// position. One whose each ran over elements is tried again only past them, so
// a long run is read once, not once from each of its elements.
func (f *folder) array(p *part, d int) {
	clear(f.next)
	for pos := 0; pos < len(p.kids) && len(f.splices) > 0; pos++ {
		for i := 0; i < len(f.splices) && !f.over; i++ {
			if f.next[i] > pos {
				continue
			}
			root := f.enter(f.splices[i])
			f.eager = 0
			if to, ok := f.splice(&root.m.body, root, p.kids, pos, len(p.kids)); ok && to > pos && f.judge(0, final) {
				most, flat := 0, true
				for _, k := range p.kids[pos:to] {
					q, ok := k.(*part)
					most, flat = most+cost(k), flat && (!ok || q.flat)
				}
				f.found(root, most, to, flat)
			}
			f.later = f.later[:0]
			f.leave(root)
			f.next[i] = pos + f.eager
		}
		if c := f.choose(p, pos, d); c != nil {
			for _, k := range p.kids[pos:c.to] {
				if q, ok := k.(*part); ok {
					q.run = true
				}
			}
			p.runs = append(p.runs, run{pos, *c})
			p.cost -= c.save
			pos = c.to - 1
		}
	}
}

// found notes the macro whose body just matched, unless its invocation would
// write more than the most values it replaces: its arguments, one equal to its
// default left out, and one nothing settled given its type's zero value
func (f *folder) found(fr frame, most, to int, flat bool) {
	m, at, blanks := fr.m, len(f.args), f.blanks
	c := fit{m: m, cost: 2, to: to}
	for i := range m.params {
		s, v := f.slots[fr.base+i], any(left)
		switch required := m.required>>i&1 != 0; {
		case s.state == given, m.index>>i&1 != 0 && (s.state == free || sameScalar(int64(0), s.val)):
			// held to its default by what computed from it, or at its place
		case s.state != free && (required || !f.match(&m.params[i].def, frame{}, s.val, s.state == bound)):
			v = s.val
		case s.state == free && required:
			v = zero(m.params[i].kind)
		}
		if v != any(left) {
			c.cost, c.n = c.cost+cost(v), c.n+1
		}
		f.args = append(f.args, v)
	}
	// What the invocation replaces is the table as its macro writes it, the
	// zeros a struct leaves out among them, so that an entry the author wrote
	// as an invocation stays one from a struct's shape. A table of scalars is
	// what it holds: a note is not written longer for the zeros its macro spells.
	if flat {
		blanks = 0
	}
	if c.save = most - c.cost; c.save+blanks < 0 {
		f.args = f.args[:at]
		return
	}
	c.args = f.args[at:]
	f.fits = append(f.fits, c)
}

// choose takes the fit found for p, or for its elements from pos, that saves
// the most values, then has the fewest arguments, then the first name; when
// careful, the first of them that expands to what it replaces
func (f *folder) choose(p *part, pos, d int) (best *fit) {
	slices.SortFunc(f.fits, func(a, b fit) int {
		return cmp.Or(cmp.Compare(b.save, a.save), cmp.Compare(a.n, b.n), cmp.Compare(a.m.name, b.m.name))
	})
	for i := range f.fits {
		c := &f.fits[i]
		var kids []any
		if !p.table {
			kids = p.kids[pos:c.to]
		}
		if !f.careful || f.holds(f.invocation(c), p, kids, d) {
			best = &fit{}
			*best = *c
			best.args = slices.Clone(c.args)
			for i, v := range best.args {
				best.args[i] = keep(v)
			}
			break
		}
	}
	f.fits, f.args, f.lists, f.elems = f.fits[:0], f.args[:0], f.lists[:0], f.elems[:0]
	return best
}

// keep is an argument of a fit that stands, an array the fold lent it copied:
// the fold takes the next part's arrays from the same place
func keep(v any) any {
	p, ok := v.(*part)
	if !ok || !p.lent {
		return v
	}
	out := &part{kids: slices.Clone(p.kids), cost: p.cost, zero: p.zero}
	for i, k := range out.kids {
		out.kids[i] = keep(k)
	}
	return out
}

// holds expands v with the expander itself and reports the result is what it
// replaces: x, or kids where v is an array's element at depth d. What it spends
// counts toward the fold's bound and stays within a budget of the set's size.
func (f *folder) holds(v, x any, kids []any, d int) bool {
	if f.over {
		return false
	}
	e := &f.exp
	e.limit = min(cmp.Or(f.set.MaxValues, DefaultMaxValues), f.limit-f.steps)
	e.stack, e.args, e.keys, e.spent = e.stack[:0], e.args[:0], e.keys[:0], 0
	var out any
	var err error
	if kids == nil {
		out, _, err = e.walk(v, d, nil)
	} else if out, _, err = e.element(v, 0, d, nil, 0, nil); err == nil && len(out.([]any)) != len(kids) {
		err = errEach
	}
	if f.steps += e.spent; err != nil || !f.step() {
		return false
	}
	if kids == nil {
		return f.same(out, x)
	}
	for i, k := range kids {
		if !f.same(out.([]any)[i], k) {
			return false
		}
	}
	return true
}

// write is x as it folds: a value of the caller's own
func (f *folder) write(x any) any {
	p, ok := x.(*part)
	switch {
	case !ok:
		return x
	case p == unknown:
		return int64(0)
	case p.fit != nil:
		return f.invocation(p.fit)
	case p.table:
		out := make(map[string]any, len(p.keys))
		for i, k := range p.keys {
			out[k] = f.write(p.kids[i])
		}
		return out
	}
	out, runs := make([]any, 0, len(p.kids)), p.runs
	for i := 0; i < len(p.kids); i++ {
		if len(runs) > 0 && runs[0].from == i {
			out, i, runs = append(out, f.invocation(&runs[0].fit)), runs[0].to-1, runs[1:]
		} else {
			out = append(out, f.write(p.kids[i]))
		}
	}
	return out
}

func (f *folder) invocation(c *fit) any {
	out := make(map[string]any, c.n+1)
	out[keyInvoke] = c.m.name
	for i, v := range c.args {
		if v != any(left) {
			out[c.m.names[i]] = f.write(v)
		}
	}
	return out
}

// enter opens a frame for m, its parameters free
func (f *folder) enter(m *macro) frame {
	base := len(f.slots)
	if base == 0 {
		f.trail, f.blanks, f.void = f.trail[:0], 0, 0
	}
	f.slots = append(f.slots, make([]slot, len(m.params))...)
	f.depth++
	return frame{m, base}
}

// leave closes a frame. Its slots stay while a computed value waits, which may
// read them when it is judged.
func (f *folder) leave(fr frame) {
	if f.depth--; len(f.later) > 0 {
		return
	}
	clear(f.slots[fr.base:])
	f.slots = f.slots[:fr.base]
}

// invoke opens the frame of the macro an invocation in a body names, each
// argument given by the node the invocation writes for it. It fails where the
// name is spelled from arguments, which is left alone.
func (f *folder) invoke(n *node, fr frame) (frame, bool) {
	name, _ := n.elems[0].value.(string)
	m := f.set.macros[name]
	if n.elems[0].op != opValue || m == nil || f.depth >= maxDepth {
		return frame{}, false
	}
	// Arguments and parameters are both sorted by name, so they are merged
	in, j := f.enter(m), 0
	for i := range n.fields {
		for j < len(m.names) && m.names[j] < n.fields[i].key {
			j++
		}
		if j == len(m.names) || m.names[j] != n.fields[i].key {
			f.leave(in)
			return frame{}, false
		}
		f.slots[in.base+j] = slot{state: given, node: &n.fields[i].node, in: fr}
	}
	return in, true
}

// defaults gives every parameter still free its default, but those an each
// binds: one with no default is an argument missing, and an index's is the
// first place, which an each moves on as it goes
func (f *folder) defaults(in frame, each uint64) bool {
	for i := range in.m.params {
		s := &f.slots[in.base+i]
		switch {
		case s.state != free || each>>i&1 != 0:
		case in.m.required>>i&1 != 0:
			return false
		case in.m.index>>i&1 != 0:
			*s = slot{state: plain, val: int64(0)}
		default:
			*s = slot{state: given, node: &in.m.params[i].def}
		}
	}
	return true
}

// match reports the node, instantiated in fr, is x, or with here false is a
// zero value a key may leave out. A free parameter it meets is bound to what
// stands there.
func (f *folder) match(n *node, fr frame, x any, here bool) bool {
	if !f.step() {
		return false
	}
	p, _ := x.(*part)
	shut := 0
	if p != nil && (p.fit != nil || p.run) {
		shut = 1
	}
	if n.op != opStatic && n.op != opArg && n.op != opInvoke {
		f.wrote()
	}
	switch n.op {
	case opValue:
		if !here {
			return zeroScalar(n.value)
		}
		return sameScalar(n.value, x)
	case opStatic:
		if !here {
			return f.blank(n.value)
		}
		return f.same(n.value, x)
	case opArg:
		return f.arg(fr, n.slot, x, here)
	case opText:
		// Under a key the value leaves out it is the empty string it may spell
		s, ok := x.(string)
		return (ok || !here) && f.text(n.segs, fr, s, true)
	case opExpr:
		v, err := f.eval(n.formula(), fr)
		if err == errUnsettled && f.reading == unsettled {
			f.later = append(f.later, check{expr: n.formula(), fr: fr, x: x, here: here})
			return true
		}
		return err == nil && f.is(v, x, here)
	case opArray:
		if here && (p == nil || p.table) {
			return false
		}
		var kids []any
		if here {
			kids = p.kids
		}
		f.shut += shut
		to, ok := f.elements(n, fr, kids, 0, len(kids))
		f.shut -= shut
		return ok && to == len(kids)
	case opTable:
		if here && (p == nil || !p.table) || len(n.elems) > 0 {
			return false // what an expand brings is never read back
		}
		var keys []string
		var kids []any
		if here {
			keys, kids = p.keys, p.kids
		}
		base, at := len(f.seen), len(f.ints)
		f.seen, f.shut = append(f.seen, make([]bool, len(keys))...), f.shut+shut
		ok := f.fields(n, fr, keys, kids, base, at)
		f.seen, f.ints, f.shut = f.seen[:base], f.ints[:at], f.shut-shut
		return ok
	}
	if len(n.elems) > 1 {
		return false // each expands only inside an array
	}
	in, ok := f.invoke(n, fr)
	if !ok {
		return false
	}
	ok = f.defaults(in, 0) && f.match(&in.m.body, in, x, here)
	f.leave(in)
	return ok
}

// arg matches x against a parameter: through the node that gives it, against
// the value it holds, or, free, by binding it to x
func (f *folder) arg(fr frame, i int, x any, here bool) bool {
	switch s := f.slots[fr.base+i]; s.state {
	case given:
		return f.match(s.node, s.in, x, here)
	case plain:
		if !here {
			return f.blank(s.val)
		}
		return f.same(s.val, x)
	case bound:
		if f.wrote(); !here {
			return f.zero(s.val)
		}
		return f.equal(s.val, x)
	case blank:
		if here && !f.zero(x) {
			return false
		}
	}
	f.wrote()
	// An absent key is a zero of the parameter's type; of an any parameter it
	// says no more than that, until a key that is there says which zero
	k, state := fr.m.params[i].kind, bound
	if !here {
		if x = zero(k); k == kindAny {
			state = blank
		}
	} else if x, here = take(k, x); !here {
		return false
	}
	f.slots[fr.base+i] = slot{state: state, val: x}
	f.trail = append(f.trail, fr.base+i)
	return true
}

// undo frees the slots bound since mark that are still open
func (f *folder) undo(mark int) {
	for _, i := range f.trail[mark:] {
		if i < len(f.slots) {
			f.slots[i] = slot{}
		}
	}
	f.trail = f.trail[:mark]
}

// take is x as a parameter of kind k takes it, a whole float as the integer an
// int parameter wants, so a value folds the same whichever of the two it holds
func take(k kind, x any) (any, bool) {
	if p, ok := x.(*part); ok {
		return x, k == kindAny || k == kindTable && p.table || k == kindArray && !p.table
	}
	if _, fl, nk := number(x); k == kindInt && nk == kindFloat {
		if n, ok := whole(fl); ok {
			return n, true
		}
	}
	return x, k.holds(x)
}

// whole is the integer a float is exactly. Past an int64 a conversion is what
// the machine makes of it, so the range is judged first.
func whole(f float64) (int64, bool) {
	if f >= -0x1p63 && f < 0x1p63 && float64(int64(f)) == f {
		return int64(f), true
	}
	return 0, false
}

// zero is the value an absent key stands for, to a parameter of kind k
func zero(k kind) any {
	switch k {
	case kindArray:
		return &part{cost: 1, zero: true}
	case kindTable:
		return &part{table: true, cost: 1, zero: true}
	case kindBool:
		return false
	case kindFloat:
		return 0.0
	case kindString:
		return ""
	}
	return int64(0)
}

// fields matches a table: its fields under their keys, then those whose key is
// spelled from arguments, and no key of the table left over. A field that is a
// comparison goes before one that reads a table or an array, so a macro that
// does not fit is refused before its long parts are read, and one whose each
// computes a column last, when its siblings have bound what the column reads.
func (f *folder) fields(n *node, fr frame, keys []string, kids []any, base, at int) bool {
	// Fields and keys are both sorted, so a field's key is mostly the next one
	found, next := 0, 0
	for i := range n.fields {
		j, ok := next, next < len(keys) && keys[next] == n.fields[i].key
		if !ok {
			j, ok = slices.BinarySearch(keys, n.fields[i].key)
		}
		if ok = ok && n.fields[i].segs == nil; ok {
			f.seen[base+j], found, next = true, found+1, j+1
		} else {
			j = -1
		}
		f.ints = append(f.ints, j)
	}
	if !n.dynamic && found < len(keys) {
		return false
	}
	passes := 2
	if n.late {
		passes = 3
	}
	for pass := range passes {
		for i := range n.fields {
			fld := &n.fields[i]
			rank := 0
			if fld.node.late {
				rank = 2
			} else if fld.node.op >= opArray {
				rank = 1
			}
			if fld.segs != nil || rank != pass {
				continue
			}
			var x any
			j, void := f.ints[at+i], 1
			if j >= 0 {
				if x = kids[j]; !f.zero(x) {
					void = 0
				}
			}
			f.void += void
			ok := f.match(&fld.node, fr, x, j >= 0)
			if f.void -= void; !ok {
				return false
			}
		}
	}
	for i := range n.fields {
		if fld := &n.fields[i]; fld.segs != nil && !f.spelled(fld, fr, keys, kids, base) {
			return false
		}
	}
	return !slices.Contains(f.seen[base:base+len(keys)], false)
}

// spelled matches a field whose key is spelled from arguments, under the one
// key still untaken that its text fits; none, or more than one, is not settled
func (f *folder) spelled(fld *field, fr frame, keys []string, kids []any, base int) bool {
	at, mark := -1, len(f.trail)
	for j, k := range keys {
		if !f.seen[base+j] && f.text(fld.segs, fr, k, false) {
			if f.undo(mark); at >= 0 {
				return false
			}
			at = j
		}
	}
	if at < 0 || !f.text(fld.segs, fr, keys[at], false) {
		return false
	}
	f.seen[base+at] = true
	if f.zero(kids[at]) {
		f.void++
		defer func() { f.void-- }()
	}
	return f.match(&fld.node, fr, kids[at], true)
}

// text matches s against a template's text. With every reference known it is
// the text they spell; one free reference takes what the text around it
// leaves; more than one is a split nothing settles. An expression not settled
// yet is solved by nothing: where wait allows, the text waits for it.
func (f *folder) text(segs []segment, fr frame, s string, wait bool) bool {
	whole, open := s, -1
	for i := range segs {
		t, ok := f.piece(&segs[i], fr)
		switch {
		case !ok && segs[i].x != nil:
			if wait = wait && f.reading == unsettled; wait {
				f.later = append(f.later, check{segs: segs, fr: fr, x: whole, here: true})
			}
			return wait
		case !ok && open >= 0:
			return false
		case !ok:
			open = i
		case open < 0 && strings.HasPrefix(s, t):
			s = s[len(t):]
		case open < 0:
			return false
		}
	}
	if open < 0 {
		return s == ""
	}
	for i := len(segs) - 1; i > open; i-- {
		t, _ := f.piece(&segs[i], fr)
		if !strings.HasSuffix(s, t) {
			return false
		}
		s = s[:len(s)-len(t)]
	}
	var v any = s
	switch k := fr.m.params[segs[open].slot].kind; k {
	case kindInt, kindFloat:
		n, err := strconv.ParseInt(s, 10, 64)
		if v = n; err != nil || strconv.FormatInt(n, 10) != s {
			return false
		}
	case kindBool:
		if v = s == "true"; s != "true" && s != "false" {
			return false
		}
	case kindArray, kindTable:
		return false
	}
	return f.arg(fr, segs[open].slot, v, true)
}

// piece is the text a segment splices in, once it is known: its own, or its
// parameter's or its expression's value, a string, an integer or a boolean
func (f *folder) piece(seg *segment, fr frame) (string, bool) {
	if seg.x != nil {
		v, err := f.eval(seg.x, fr)
		switch v := v.(type) {
		case string:
			return v, err == nil
		case bool:
			return strconv.FormatBool(v), err == nil
		}
		i, _, k := number(v)
		return strconv.FormatInt(i, 10), err == nil && k == kindInt
	}
	if seg.slot < 0 {
		return seg.text, true
	}
	s := f.slots[fr.base+seg.slot]
	for s.state == given && s.node.op == opArg {
		s = f.slots[s.in.base+s.node.slot]
	}
	if s.state == given && s.node.op == opValue {
		s.state, s.val = plain, s.node.value
	}
	switch v := s.val.(type) {
	case string:
		return v, s.state == bound || s.state == plain
	case bool:
		return strconv.FormatBool(v), s.state == bound || s.state == plain
	}
	i, _, k := number(s.val)
	return strconv.FormatInt(i, 10), k == kindInt && (s.state == bound || s.state == plain)
}

// resolve follows a reference to the node its parameter is given by, and stops
// at one whose parameter is free or holds a value
func (f *folder) resolve(n *node, fr frame) (*node, frame) {
	for n.op == opArg {
		s := f.slots[fr.base+n.slot]
		if s.state != given {
			break
		}
		n, fr = s.node, s.in
	}
	return n, fr
}

// elements matches a body's array against kids[pos:end] and returns where it
// stops. An invocation takes what it expands to, and leaves an element for each
// plain one after it.
func (f *folder) elements(n *node, fr frame, kids []any, pos, end int) (int, bool) {
	rest := 0
	for i := range n.elems {
		if n.elems[i].op != opInvoke {
			rest++
		}
	}
	for i := range n.elems {
		el, in, ok := &n.elems[i], fr, false
		if el.op != opInvoke {
			rest--
		}
		switch {
		case el.op == opInvoke:
			pos, ok = f.each(el, in, kids, pos, end-rest)
		case pos < end-rest && f.match(el, in, kids[pos], true):
			pos, ok = pos+1, true
		}
		if !ok {
			return pos, false
		}
	}
	return pos, true
}

// splice matches what an invocation's body gives an array: the elements of an
// array one by one, any other value as one element
func (f *folder) splice(n *node, fr frame, kids []any, pos, end int) (int, bool) {
	if !f.step() {
		return pos, false
	}
	var list []any
	switch n.op {
	case opArray:
		return f.elements(n, fr, kids, pos, end)
	case opInvoke:
		in, ok := f.invoke(n, fr)
		if !ok || len(n.elems) > 1 {
			return pos, false
		}
		if ok = f.defaults(in, 0); ok {
			pos, ok = f.splice(&in.m.body, in, kids, pos, end)
		}
		f.leave(in)
		return pos, ok
	case opArg:
		switch s := f.slots[fr.base+n.slot]; s.state {
		case given:
			return f.splice(s.node, s.in, kids, pos, end)
		case bound:
			if p, ok := s.val.(*part); ok && !p.table {
				for _, k := range p.kids {
					if pos >= end || !f.equal(k, kids[pos]) {
						return pos, false
					}
					pos++
				}
				return pos, true
			}
		case plain:
			list, _ = s.val.([]any)
		case free, blank:
			return pos, false // one element or several: nothing settles which
		}
	case opStatic:
		list, _ = n.value.([]any)
	case opExpr:
		// How many elements it gives is not known until it is computed
		v, err := f.eval(n.formula(), fr)
		if r, ok := v.(series); ok {
			for i := 0; i < r.count; i, pos = i+1, pos+1 {
				if pos >= end || !f.same(r.at(i), kids[pos]) {
					return pos, false
				}
			}
			return pos, true
		}
		if p, ok := v.(*part); ok && !p.table {
			v, list = nil, p.kids
		} else if list, _ = v.([]any); list == nil && err == nil {
			if pos >= end || !f.is(v, kids[pos], true) {
				return pos, false
			}
			return pos + 1, true
		}
		if err != nil {
			return pos, false
		}
	}
	if list != nil {
		for _, v := range list {
			if pos >= end || !f.is(v, kids[pos], true) {
				return pos, false
			}
			pos++
		}
		return pos, true
	}
	if pos >= end || !f.match(n, fr, kids[pos], true) {
		return pos, false
	}
	return pos + 1, true
}

// each matches an invocation that is an array's element: its body once, or
// once for each element of the arrays in its each. Where every array is an
// argument still free, the body is matched for as long as it fits, and each
// such argument comes back as the values it took.
func (f *folder) each(n *node, fr frame, kids []any, pos, end int) (int, bool) {
	in, ok := f.invoke(n, fr)
	if !ok {
		return pos, false
	}
	defer f.leave(in)
	if len(n.elems) == 1 {
		if !f.defaults(in, 0) {
			return pos, false
		}
		return f.splice(&in.m.body, in, kids, pos, end)
	}
	lists, lf := f.resolve(&n.elems[1], fr)
	if lists.op != opTable || lists.dynamic || len(lists.fields) == 0 {
		return pos, false
	}
	// The slots each binds; the fields whose argument is still free, loose, and
	// those of them whose argument cannot be an array, fixed. A field's slot and
	// its argument's, -1 unless loose, go on ints.
	var each, loose, fixed uint64
	count, open, at, arrays, cols, held := -1, 0, len(f.ints), false, len(f.cols), f.loose
	defer func() { f.ints, f.cols, f.loose = f.ints[:at], f.cols[:cols], held }()
	// A computed column is computed once, from what is settled by now: a
	// parameter still free is held to its default, and one with none is not read
	computed := false
	for i := range lists.fields {
		n, nf := f.resolve(&lists.fields[i].node, lf)
		if n.op != opExpr {
			continue
		}
		if !computed {
			computed, f.cols = true, append(f.cols, make([]any, len(lists.fields))...)
		}
		var err error
		if f.cols[cols+i], err = f.compute(n.formula(), nf, commit); err != nil {
			return pos, false
		}
	}
	for i := range lists.fields {
		j, ok := in.m.slot(lists.fields[i].key)
		if !ok || f.slots[in.base+j].state != free {
			return pos, false
		}
		each |= 1 << j
		outer := -1
		switch _, n := f.column(lists, lf, cols, i, 0, computed); {
		case n == isFree:
			arg, fr := f.resolve(&lists.fields[i].node, lf)
			if k := fr.m.params[arg.slot].kind; k == kindAny || k == kindArray {
				arrays = true
			} else {
				fixed |= 1 << i
			}
			if outer, loose, open = fr.base+arg.slot, loose|1<<i, open+1; fr.base == 0 {
				f.loose |= 1 << arg.slot
			}
		case n >= 0 && count >= 0 && n != count:
			return pos, false
		case n >= 0:
			count = n
		}
		f.ints = append(f.ints, in.base+j, outer)
	}
	// An index the invocation leaves out is each expansion's place
	places := uint64(0)
	for i := in.m.index &^ each; i != 0; i &= i - 1 {
		if f.slots[in.base+bits.TrailingZeros64(i)].state == free {
			places |= i & -i
		}
	}
	if !f.defaults(in, each) {
		return pos, false
	}
	// With no array in it, each expands once; so it does where none of its
	// arguments still free can be one
	if count < 0 && !arrays {
		count = 1
	}
	known := count >= 0
	base, done, unset := len(f.vals), 0, loose
	defer func() { f.vals = f.vals[:base] }()
	for ; !known || done < count; done++ {
		mark, blanks, waits, top := len(f.trail), f.blanks, len(f.later), len(f.slots)
		for i := range lists.fields {
			f.slots[f.ints[at+2*i]], _ = f.column(lists, lf, cols, i, done, computed)
		}
		for i := places; i != 0; i &= i - 1 {
			f.slots[in.base+bits.TrailingZeros64(i)].val = int64(done)
		}
		next, ok := f.splice(&in.m.body, in, kids, pos, end)
		// What waited in this expansion is judged before the next binds its slots over
		if ok = ok && f.judge(waits, unsettled); !ok {
			f.later = f.later[:waits]
		}
		if len(f.slots) > top {
			clear(f.slots[top:])
			f.slots = f.slots[:top]
		}
		for i := 0; i < len(lists.fields) && ok; i++ {
			if j := f.ints[at+2*i]; loose>>i&1 != 0 {
				v := f.slots[j].val
				switch f.slots[j].state {
				case free:
					v = zero(in.m.params[j-in.base].kind)
				case blank:
					v, unset = unknown, unset&^(1<<i)
				default:
					unset &^= 1 << i
				}
				f.vals = append(f.vals, v)
			}
		}
		// A run ends before an expansion its arguments could not spell: one that
		// gives an argument which is no array a second value, or one argument two
		ok = ok && f.spells(lists, loose&^unset, fixed, f.ints[at:], f.vals[base:], done, open)
		if !ok && known {
			// A count the set does not write is read once: the next try starts past it
			if computed {
				f.eager += done
			}
			return pos, false
		} else if !ok || next == pos && !known {
			f.vals = f.vals[:base+done*open]
			f.undo(mark)
			f.blanks = blanks
			break
		}
		pos = next
	}
	if !known || computed {
		f.eager += done
	}
	return pos, f.gather(lists, lf, loose, unset, f.vals[base:], done, known)
}

// spells reports the values the latest expansion of an each took can stand
// with those before: set are the loose fields an expansion has read, their
// arguments' slots at ints[2*i+1], and vals holds open values an expansion
func (f *folder) spells(lists *node, set, fixed uint64, ints []int, vals []any, done, open int) bool {
	c := 0
	for i := range lists.fields {
		if ints[2*i+1] < 0 {
			continue
		}
		v := vals[done*open+c]
		if set>>i&1 != 0 && fixed>>i&1 != 0 && done > 0 && !f.equal(vals[c], v) {
			return false
		}
		for j, d := 0, 0; j < i && set>>i&1 != 0; j++ {
			if ints[2*j+1] == ints[2*i+1] && set>>j&1 != 0 && !f.equal(vals[done*open+d], v) {
				return false
			}
			if ints[2*j+1] >= 0 {
				d++
			}
		}
		c++
	}
	return true
}

const (
	isShared = -1 - iota // what nth reports of a value that is no array
	isFree
)

// column is nth for field i of an each, whose columns stand at cols where one
// of them is computed
func (f *folder) column(lists *node, lf frame, cols, i, at int, computed bool) (slot, int) {
	if !computed {
		return f.nth(&lists.fields[i].node, lf, at)
	}
	var list []any
	s := slot{state: plain}
	switch col := f.cols[cols+i].(type) {
	case nil:
		return f.nth(&lists.fields[i].node, lf, at)
	case series:
		if at < col.count {
			s.val = col.at(at)
		}
		return s, col.count
	case []any:
		list = col
	case *part:
		if s.state = bound; col.table {
			s.val = col
			return s, isShared
		}
		list = col.kids
	default:
		s.val = col
		return s, isShared
	}
	if at >= len(list) {
		return slot{}, len(list)
	}
	s.val = list[at]
	return s, len(list)
}

// nth is what an each gives a parameter in its expansion i, and the length of
// the array that comes from: isShared for a value every expansion takes,
// isFree for an argument nothing has settled yet
func (f *folder) nth(n *node, fr frame, i int) (slot, int) {
	n, fr = f.resolve(n, fr)
	var list []any
	switch n.op {
	case opArg:
		s := f.slots[fr.base+n.slot]
		if s.state == free {
			return slot{}, isFree
		}
		if p, ok := s.val.(*part); ok && !p.table {
			if i < len(p.kids) {
				s.val = p.kids[i]
			}
			return s, len(p.kids)
		}
		if list, _ = s.val.([]any); list == nil {
			return s, isShared
		}
	case opArray:
		if i < len(n.elems) {
			return slot{state: given, node: &n.elems[i], in: fr}, len(n.elems)
		}
		return slot{}, len(n.elems)
	case opStatic:
		list, _ = n.value.([]any)
	}
	if list == nil {
		return slot{state: given, node: n, in: fr}, isShared
	}
	if i < len(list) {
		return slot{state: plain, val: list[i]}, len(list)
	}
	return slot{}, len(list)
}

// gather binds the arguments an each left free to the values its expansions
// took, done of them for each loose field in turn: their array, or one value
// where they all agree and the parameter takes one, which a field in unset,
// that no expansion read, leaves free. Where no array is left to count the
// expansions by, the first argument that can be one is.
func (f *folder) gather(lists *node, lf frame, loose, unset uint64, vals []any, done int, known bool) bool {
	open, counted := bits.OnesCount64(loose), known || done == 1
	if f.steps += done; !f.step() {
		return false
	}
	var arrays uint64 // the loose fields, in their order, whose values stay an array
	for pass := range 2 {
		c := 0
		for i := range lists.fields {
			if loose>>i&1 == 0 {
				continue
			}
			n, fr := f.resolve(&lists.fields[i].node, lf)
			k := fr.m.params[n.slot].kind
			switch {
			case pass == 0:
				agree := done > 0
				for j := 1; j < done && agree; j++ {
					agree = f.equal(vals[c], vals[j*open+c])
				}
				if agree {
					a, _ := vals[c].(*part)
					_, agree = take(k, vals[c])
					agree = agree && (a == nil || a.table) || a == unknown && k != kindArray
				}
				if !agree && done > 0 {
					arrays, counted = arrays|1<<c, true
				}
			case !counted && (k == kindAny || k == kindArray), arrays>>c&1 != 0:
				at := len(f.elems)
				f.elems = append(f.elems, make([]any, done)...)
				f.lists = append(f.lists, part{kids: f.elems[at:len(f.elems):len(f.elems)], cost: 1, lent: true, zero: done == 0})
				list := &f.lists[len(f.lists)-1]
				for j := range done {
					list.kids[j] = vals[j*open+c]
					list.cost += cost(list.kids[j])
				}
				if counted = true; !f.arg(fr, n.slot, list, true) {
					return false
				}
			case done > 0 && unset>>i&1 == 0:
				// The value they agree on is the first that says what it is
				v := any(unknown)
				for j := 0; j < done && v == any(unknown); j++ {
					v = vals[j*open+c]
				}
				if !f.arg(fr, n.slot, v, v != any(unknown)) {
					return false
				}
			}
			c++
		}
	}
	return counted
}

// same reports v, a value of the set or of an expansion, is x under the fold's
// rule: v may hold a key x leaves out, where it holds a zero value, and an
// integer may stand for the float of its value
func (f *folder) same(v, x any) bool {
	if f.wrote(); !f.step() {
		return false
	}
	p, _ := x.(*part)
	table, _ := v.(map[string]any)
	list, isList := v.([]any)
	switch {
	case p == unknown:
		return f.blank(v)
	case table == nil && !isList:
		return p == nil && sameScalar(v, x)
	case p == nil || p.table == isList || isList && len(list) != len(p.kids):
		return false
	case p.fit != nil || p.run:
		f.shut++
		defer func() { f.shut-- }()
	}
	for i := range list {
		if !f.same(list[i], p.kids[i]) {
			return false
		}
	}
	for i, k := range p.keys {
		w, ok := table[k]
		void := 0
		if f.zero(p.kids[i]) {
			void = 1
		}
		f.void += void
		ok = ok && f.same(w, p.kids[i])
		if f.void -= void; !ok {
			return false
		}
	}
	// Every key is read whatever a map's order, so a fold's steps are its
	// input's alone
	ok := true
	f.void++
	for k, w := range table {
		if _, held := slices.BinarySearch(p.keys, k); len(p.keys) < len(table) && !held {
			ok = f.blank(w) && ok
		}
	}
	f.void--
	return ok
}

// equal is same of a, a value of the fold's input written where b stands
func (f *folder) equal(a, b any) bool {
	if !f.step() {
		return false
	}
	p, _ := a.(*part)
	q, _ := b.(*part)
	switch {
	case p == unknown || q == unknown:
		return f.zero(a) && f.zero(b)
	case p == nil || q == nil:
		return p == nil && q == nil && sameScalar(a, b)
	case p.table != q.table || !p.table && len(p.kids) != len(q.kids):
		return false
	case !p.table:
		for i := range p.kids {
			if !f.equal(p.kids[i], q.kids[i]) {
				return false
			} else if p.kids[i] == any(unknown) {
				p.kids[i] = q.kids[i]
			}
		}
		return true
	}
	j := 0
	for i, k := range p.keys {
		if j < len(q.keys) && q.keys[j] == k {
			if !f.equal(p.kids[i], q.kids[j]) {
				return false
			}
			j++
		} else if !f.zero(p.kids[i]) {
			return false
		}
	}
	return j == len(q.keys)
}

// zero reports x, a value of the fold's input, is one a key may leave out
func (f *folder) zero(x any) bool {
	if p, ok := x.(*part); ok {
		return p.zero
	}
	return zeroScalar(x)
}

// blank is zero of a value of the set or of an expansion, read whole and
// counted where it stands under a key
func (f *folder) blank(v any) bool {
	f.wrote()
	switch v := v.(type) {
	case map[string]any:
		ok := f.step()
		for _, w := range v {
			ok = f.blank(w) && ok
		}
		return ok
	case []any:
		return len(v) == 0
	}
	return zeroScalar(v)
}

func zeroScalar(v any) bool {
	switch v := v.(type) {
	case string:
		return v == ""
	case bool:
		return !v
	}
	i, fl, k := number(v)
	return k != kindOther && i == 0 && fl == 0
}

// sameScalar reports two scalars are one value, an integer and the float of
// exactly its value among them
func sameScalar(a, b any) bool {
	ai, af, ak := number(a)
	bi, bf, bk := number(b)
	switch {
	case ak == kindOther || bk == kindOther:
		k := kindOf(a)
		return (k == kindString || k == kindBool) && a == b
	case ak == bk:
		return ai == bi && af == bf
	case ak == kindInt:
		n, ok := whole(bf)
		return ok && n == ai
	}
	n, ok := whole(af)
	return ok && n == bi
}

// number reads an integer or a float of any Go type a document may hold
func number(v any) (int64, float64, kind) {
	switch v := v.(type) {
	case int64:
		return v, 0, kindInt
	case float64:
		return 0, v, kindFloat
	case int:
		return int64(v), 0, kindInt
	case int8:
		return int64(v), 0, kindInt
	case int16:
		return int64(v), 0, kindInt
	case int32:
		return int64(v), 0, kindInt
	case uint:
		return int64(v), 0, kindInt
	case uint8:
		return int64(v), 0, kindInt
	case uint16:
		return int64(v), 0, kindInt
	case uint32:
		return int64(v), 0, kindInt
	case uint64:
		return int64(v), 0, kindInt
	case float32:
		return 0, float64(v), kindFloat
	}
	return 0, 0, kindOther
}

// Error is a fault and where it stands: at Path of the document, or of the
// definition of Macro where one is named. A step of Path is a key, a string,
// or the index of an array's element as written, an int. Err is what is wrong
// there: an *Error in its turn where the invocation at Path met a fault of its
// macro's, which with no Path is the macro as invoked.
type Error struct {
	Macro string
	Path  []any
	Err   error
}

func (e *Error) Unwrap() error { return e.Err }

// entered is a macro's name among the steps of a path
type entered string

// Error names the invocation path through every macro involved:
// states.A: macro "M": body.on_enter[0]: unknown macro "N". A path of more than
// maxSteps steps shows its outer and inner halves.
func (e *Error) Error() string {
	var steps []any
	var cause error
	for f := e; f != nil; f, _ = cause.(*Error) {
		if f.Macro != "" {
			steps = append(steps, entered(f.Macro))
		}
		steps, cause = append(steps, f.Path...), f.Err
	}
	var b strings.Builder
	keys := 0 // steps of the path being spelled
	for i := 0; i < len(steps); i++ {
		if len(steps) > maxSteps && i == maxSteps/2 {
			b.WriteString(" ... ")
			i, keys = len(steps)-maxSteps/2, 0
		}
		switch s := steps[i].(type) {
		case entered:
			if b.Len() > 0 {
				b.WriteString(": ")
			} else if e.Macro == "" {
				b.WriteString("document: ")
			}
			b.WriteString("macro " + quote(string(s)) + ": ")
			keys = 0
		case int:
			b.WriteString("[" + strconv.Itoa(s) + "]")
			keys++
		case string:
			if keys > 0 {
				b.WriteByte('.')
			}
			b.WriteString(spell(s))
			keys++
		}
	}
	switch {
	case b.Len() == 0:
		b.WriteString("document: ")
	case keys > 0:
		b.WriteString(": ")
	}
	b.WriteString(cause.Error())
	return b.String()
}

// trail is the steps an error has left behind, innermost first: one added by
// each value the expansion leaves on its way out, so a path costs nothing
// until in closes it
type trail struct {
	steps []any
	err   error
}

func (t *trail) Unwrap() error { return t.err }

func (t *trail) Error() string {
	steps := slices.Clone(t.steps)
	slices.Reverse(steps)
	return (&Error{Path: steps, Err: t.err}).Error()
}

func locate(err error, step any) error {
	if err == nil {
		return nil
	}
	t, ok := err.(*trail)
	if !ok {
		t = &trail{err: err}
	}
	t.steps = append(t.steps, step)
	return t
}

func at(err error, key string) error { return locate(err, key) }
func atIndex(err error, i int) error { return locate(err, i) }

// in closes the steps err left in the definition of macro, or in the document
// where none is named
func in(err error, macro string) error {
	if err == nil {
		return nil
	}
	e := &Error{Macro: macro, Err: err}
	if t, ok := err.(*trail); ok {
		slices.Reverse(t.steps)
		e.Path, e.Err = t.steps, t.err
	}
	return e
}

// quote spells text a document supplied for an error: quoted, and cut to 32 bytes
func quote(s string) string {
	if len(s) > 32 {
		return fmt.Sprintf("%q... (%d bytes)", s[:32], len(s))
	}
	return strconv.Quote(s)
}

// spell is a key or a name in an error's path: as written when it is a short
// bare key, else quoted
func spell(s string) string {
	for _, c := range s {
		if c != '_' && c != '-' && (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return quote(s)
		}
	}
	if s == "" || len(s) > 32 {
		return quote(s)
	}
	return s
}

func validName(s string) bool {
	for i := range len(s) {
		if !nameByte(s[i], i > 0) {
			return false
		}
	}
	return s != ""
}

// nameByte reports c may stand in a name: a letter or _, and past the first a digit
func nameByte(c byte, later bool) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || later && c >= '0' && c <= '9'
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
