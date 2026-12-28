package toml

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"unicode/utf8"
)

// Parser parses TOML tokens into a map[string]any
type Parser struct {
	root    map[string]any
	lexer   Lexer
	current map[string]any // the table keys are assigned to
	// Inline tables a key's value made, immutable per TOML spec: a few in place,
	// a set past them. One in an array no key can reach, so it is not held.
	frozen    [4]uintptr
	nfrozen   int
	frozenSet map[uintptr]bool
	curToken  Token
	// Value nesting depth (arrays / inline tables)
	depth int
	// Tables (maps) a document may create; 0 means DefaultMaxTables
	MaxTables int
	tables    int
	// Elements of the arrays being parsed, an inner array's above its parent's,
	// so each array is one allocation of its final length
	values []any
	// A Document's parser keeps each statement it reads in doc, as the span of
	// its tokens, its key copied to slab; last is where the token before
	// curToken ends
	doc  *Document
	slab []string
	last int
}

// Recursion bound for parseValue -> parseArray/parseInlineTable
const maxValueDepth = 1000

// DefaultMaxTables bounds the maps one document creates. Every dotted-key
// segment and header part is a map of about 350 bytes, so without a bound a
// 10 MiB file of dotted keys holds near 2 GB.
const DefaultMaxTables = 1 << 16

func NewParser(input []byte) *Parser {
	p := &Parser{lexer: Lexer{input: input, line: 1, mode: lean}, root: make(map[string]any)}
	p.current = p.root
	p.nextToken()
	return p
}

// newTable makes a map, counted against the document's table budget
func (p *Parser) newTable() (map[string]any, error) {
	p.tables++
	if limit := cmp.Or(p.MaxTables, DefaultMaxTables); p.tables > limit {
		return nil, fmt.Errorf("document exceeds %d tables at line %d", limit, p.curToken.Line)
	}
	return make(map[string]any), nil
}

// nextToken reads the token after curToken over it: the lexer stands where
// curToken ends, and its next byte is all a header reads ahead
func (p *Parser) nextToken() {
	p.last = p.curToken.End
	p.lexer.scan(&p.curToken)

	// Skip comments automatically
	for p.curToken.Type == TokenComment {
		p.lexer.scan(&p.curToken)
	}
}

func (p *Parser) Parse() (map[string]any, error) {
	if !utf8.Valid(p.lexer.input) {
		return nil, fmt.Errorf("invalid UTF-8")
	}
	for p.curToken.Type != TokenEOF {
		if p.curToken.Type == TokenNewline {
			p.nextToken()
			continue
		}

		if err := p.parseStatement(); err != nil {
			return nil, err
		}
		if p.curToken.Type != TokenNewline && p.curToken.Type != TokenEOF {
			return nil, fmt.Errorf("expected newline at line %d", p.curToken.Line)
		}
	}
	return p.root, nil
}

func (p *Parser) parseStatement() error {
	switch p.curToken.Type {
	case TokenLBracket:
		// Table Definition: [table] or [[array.table]]
		return p.parseTableDeclaration()
	case TokenIdent, TokenString:
		// Key-Value Pair: key = value
		return p.parseKeyValuePair(p.current)
	case TokenError:
		return fmt.Errorf("lexing error line %d: %s", p.curToken.Line, p.curToken.Literal)
	default:
		return fmt.Errorf("unexpected token line %d: %s", p.curToken.Line, p.show(p.curToken))
	}
}

// parseTableDeclaration handles [key] and [[key]]; the doubled brackets of
// an array of tables are one delimiter, so "[ [a] ]" is no header
func (p *Parser) parseTableDeclaration() error {
	isArray, start := p.lexer.byteAt(p.curToken.End) == '[', p.curToken.Pos
	if isArray {
		p.nextToken() // consume first [
	}
	p.nextToken() // consume [

	// Parse Key (dotted)
	var buf [4]string
	keys, err := p.parseKeyParts(buf[:0])
	if err != nil {
		return err
	}

	if isArray {
		if p.curToken.Type != TokenRBracket || p.lexer.byteAt(p.curToken.End) != ']' {
			return fmt.Errorf("expected ]] closing array table at line %d", p.curToken.Line)
		}
		p.nextToken() // consume first ]
	}

	if p.curToken.Type != TokenRBracket {
		return fmt.Errorf("expected closing bracket for table at line %d", p.curToken.Line)
	}
	p.nextToken() // consume final ]
	if p.doc != nil {
		s := p.keep(start, keys)
		s.header, s.array = true, isArray
	}

	// Define scope
	return p.setTableScope(keys, isArray)
}

// setTableScope navigates/creates the map structure and sets p.current
func (p *Parser) setTableScope(keys []string, isArrayOfTables bool) error {
	// Table declarations always start from root
	var ptr any = p.root

	for i, key := range keys {
		isLast := i == len(keys)-1
		currentMap, ok := ptr.(map[string]any)
		if !ok {
			return fmt.Errorf("key path conflict: %s is not a map", brief(key))
		}

		if isLast {
			if isArrayOfTables {
				// [[a.b]] -> Ensure 'b' is a slice of maps, append new map, set cursor to it
				var slice []map[string]any
				if val, exists := currentMap[key]; exists {
					if s, ok := val.([]map[string]any); ok {
						slice = s
					} else {
						return fmt.Errorf("key conflict: %s is not an array of tables", brief(key))
					}
				} else {
					slice = make([]map[string]any, 0)
				}

				newMap, err := p.newTable()
				if err != nil {
					return err
				}
				slice = append(slice, newMap)
				currentMap[key] = slice
				p.current = newMap
			} else {
				// [a.b] -> Ensure 'b' is a map, set cursor to it
				var targetMap map[string]any
				if val, exists := currentMap[key]; exists {
					if m, ok := val.(map[string]any); ok {
						// Inline tables cannot be reopened
						if p.isFrozen(m) {
							return fmt.Errorf("cannot extend inline table %s at line %d", brief(key), p.curToken.Line)
						}
						targetMap = m
					} else {
						return fmt.Errorf("key conflict: %s is not a table", brief(key))
					}
				} else {
					var err error
					if targetMap, err = p.newTable(); err != nil {
						return err
					}
					currentMap[key] = targetMap
				}
				p.current = targetMap
			}
		} else {
			// Intermediate key -> ensure map exists and traverse.
			// Traversal through an existing [[array]] descends into its last element.
			if val, exists := currentMap[key]; exists {
				if m, ok := val.(map[string]any); ok {
					// Inline tables cannot be extended via sub-tables
					if p.isFrozen(m) {
						return fmt.Errorf("cannot extend inline table %s at line %d", brief(key), p.curToken.Line)
					}
					ptr = m
				} else if slice, ok := val.([]map[string]any); ok {
					if len(slice) == 0 {
						return fmt.Errorf("cannot traverse empty array table %s", brief(key))
					}
					ptr = slice[len(slice)-1]
				} else {
					return fmt.Errorf("intermediate key %s is not a map", brief(key))
				}
			} else {
				newMap, err := p.newTable()
				if err != nil {
					return err
				}
				currentMap[key] = newMap
				ptr = newMap
			}
		}
	}
	return nil
}

func (p *Parser) parseKeyValuePair(scope map[string]any) error {
	start := p.curToken.Pos
	// Parse Key (dotted allowed: a.b.c = 1)
	var buf [4]string
	keys, err := p.parseKeyParts(buf[:0])
	if err != nil {
		return err
	}

	if p.curToken.Type != TokenEqual {
		return fmt.Errorf("expected '=' after key at line %d, got %s", p.curToken.Line, p.show(p.curToken))
	}
	p.nextToken() // consume =

	from := p.curToken.Pos
	val, err := p.parseValue()
	if err != nil {
		return err
	}
	if p.doc != nil {
		p.keep(start, keys).value = [2]int{from, p.last}
	}
	return p.assignValue(scope, keys, val)
}

// keep adds the statement just read, from start to the last token, to the
// Document being parsed, its key a copy: keys is on its reader's stack. The
// statement is filled where it stands, as a token is.
func (p *Parser) keep(start int, keys []string) *statement {
	d := p.doc
	n := len(d.stmts) // room for as many again
	if n == 0 {
		// At first for a statement a line, of 16 bytes or more: a guess that is
		// right for most, and bounded by the input where its lines are blank
		n = min(bytes.Count(p.lexer.input, []byte("\n")), len(p.lexer.input)/16) + 1
	}
	if len(d.stmts) == cap(d.stmts) {
		d.stmts = slices.Grow(d.stmts, n)
	}
	if cap(p.slab)-len(p.slab) < len(keys) { // the keys read so far stay where their statements hold them
		p.slab = make([]string, 0, max(n, len(keys)))
	}
	p.slab = append(p.slab, keys...)
	d.stmts = d.stmts[:len(d.stmts)+1]
	s := &d.stmts[len(d.stmts)-1]
	s.start, s.end, s.key = start, p.last, slices.Clip(p.slab[len(p.slab)-len(keys):])
	return s
}

// assignValue sets keys under scope to val, freezing val if it is an inline table
func (p *Parser) assignValue(scope map[string]any, keys []string, val any) error {
	currentMap := scope
	for i, key := range keys {
		if i == len(keys)-1 {
			// Final key, assign value
			if _, exists := currentMap[key]; exists {
				return fmt.Errorf("duplicate key %s at line %d", brief(key), p.curToken.Line)
			}
			currentMap[key] = val
			if m, ok := val.(map[string]any); ok {
				p.freeze(m)
			}
		} else {
			// Intermediate, ensure map
			if existing, exists := currentMap[key]; exists {
				if m, ok := existing.(map[string]any); ok {
					if p.isFrozen(m) {
						return fmt.Errorf("cannot extend inline table %s at line %d", brief(key), p.curToken.Line)
					}
					currentMap = m
				} else {
					return fmt.Errorf("intermediate key %s is not a map", brief(key))
				}
			} else {
				newMap, err := p.newTable()
				if err != nil {
					return err
				}
				currentMap[key] = newMap
				currentMap = newMap
			}
		}
	}
	return nil
}

// freeze marks an inline table no later key may extend
func (p *Parser) freeze(m map[string]any) {
	k := reflect.ValueOf(m).Pointer()
	if p.frozenSet == nil && p.nfrozen < len(p.frozen) {
		p.frozen[p.nfrozen] = k
		p.nfrozen++
		return
	}
	if p.frozenSet == nil {
		p.frozenSet = make(map[uintptr]bool)
		for _, f := range p.frozen {
			p.frozenSet[f] = true
		}
	}
	p.frozenSet[k] = true
}

func (p *Parser) isFrozen(m map[string]any) bool {
	k := reflect.ValueOf(m).Pointer()
	if p.frozenSet != nil {
		return p.frozenSet[k]
	}
	return slices.Contains(p.frozen[:p.nfrozen], k)
}

// parseKeyParts appends a dotted key's parts to keys, which callers keep on
// their stack
func (p *Parser) parseKeyParts(keys []string) ([]string, error) {
	for {
		// Rule: Tokens identified as Numbers are forbidden as keys
		if p.curToken.Type == TokenInteger || p.curToken.Type == TokenFloat {
			return nil, fmt.Errorf("numeric keys are forbidden: %s", brief(string(p.lexer.input[p.curToken.Pos:p.curToken.End])))
		}

		if p.curToken.Type == TokenString {
			// Rule: Even quoted strings shouldn't be pure numbers per instruction
			if numericKey(p.curToken.Literal) {
				return nil, fmt.Errorf("numeric string keys are forbidden: %s", brief(p.curToken.Literal))
			}
		}

		if p.curToken.Type != TokenIdent && p.curToken.Type != TokenString {
			return nil, fmt.Errorf("expected key, got %s", p.show(p.curToken))
		}

		if len(keys) >= maxValueDepth {
			return nil, fmt.Errorf("key nesting exceeds %d", maxValueDepth)
		}
		keys = append(keys, p.curToken.Literal)
		p.nextToken()

		if p.curToken.Type == TokenDot {
			p.nextToken()
			continue
		}
		break
	}
	return keys, nil
}

func (p *Parser) parseValue() (any, error) {
	// Guard unbounded recursion on nested
	p.depth++
	defer func() { p.depth-- }()
	if p.depth > maxValueDepth {
		return nil, fmt.Errorf("value nesting exceeds %d at line %d", maxValueDepth, p.curToken.Line)
	}

	switch p.curToken.Type {
	case TokenString:
		val := p.curToken.Literal
		p.nextToken()
		return val, nil
	case TokenInteger:
		lit := p.lexer.input[p.curToken.Pos:p.curToken.End]
		val, err := parseInteger(lit)
		if err != nil {
			return nil, fmt.Errorf("invalid integer %s at line %d: %w", brief(string(lit)), p.curToken.Line, numCause(err))
		}
		p.nextToken()
		return val, nil
	case TokenFloat:
		lit := p.lexer.input[p.curToken.Pos:p.curToken.End]
		val, err := strconv.ParseFloat(string(lit), 64)
		if err != nil {
			return nil, fmt.Errorf("invalid float %s at line %d: %w", brief(string(lit)), p.curToken.Line, numCause(err))
		}
		p.nextToken()
		return val, nil
	case TokenBool:
		val := p.curToken.Literal == "true"
		p.nextToken()
		return val, nil
	case TokenLBracket:
		return p.parseArray()
	case TokenLBrace:
		return p.parseInlineTable()
	}
	if p.curToken.Type == TokenIdent {
		// An unquoted value may be a secret: say what it is, not what it says
		return nil, fmt.Errorf("unquoted value at line %d: strings need quotes", p.curToken.Line)
	}
	return nil, fmt.Errorf("unexpected value token %s at line %d", p.show(p.curToken), p.curToken.Line)
}

// parseInteger reads a lexed integer: a prefixed one as strconv's base 0 does, the
// rest in base 10, so a leading zero is not octal. Neither keeps lit.
func parseInteger(lit []byte) (int64, error) {
	digits := lit
	if len(digits) > 0 && (digits[0] == '+' || digits[0] == '-') {
		digits = digits[1:]
	}
	if len(digits) > 2 && digits[0] == '0' && !isDigit(rune(digits[1])) {
		return strconv.ParseInt(string(lit), 0, 64)
	}
	return strconv.ParseInt(string(lit), 10, 64)
}

func (p *Parser) parseArray() ([]any, error) {
	p.nextToken() // consume [
	base := len(p.values)
	if p.values == nil {
		p.values = make([]any, 0, 8)
	}

	for p.curToken.Type != TokenRBracket {
		if p.curToken.Type == TokenNewline {
			p.nextToken()
			continue
		}

		val, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		p.values = append(p.values, val)

		for p.curToken.Type == TokenNewline {
			p.nextToken()
		}
		if p.curToken.Type == TokenComma {
			p.nextToken()
		} else if p.curToken.Type != TokenRBracket {
			return nil, fmt.Errorf("expected comma or closing bracket in array at line %d", p.curToken.Line)
		}
	}
	p.nextToken() // consume ]
	arr := make([]any, len(p.values)-base)
	copy(arr, p.values[base:])
	clear(p.values[base:])
	p.values = p.values[:base]
	return arr, nil
}

func (p *Parser) parseInlineTable() (map[string]any, error) {
	p.nextToken() // consume {
	m, err := p.newTable()
	if err != nil {
		return nil, err
	}

	for p.curToken.Type != TokenRBrace {
		if p.curToken.Type == TokenNewline {
			p.nextToken()
			continue
		}

		// Parse key = value
		var buf [4]string
		keys, err := p.parseKeyParts(buf[:0])
		if err != nil {
			return nil, err
		}

		if p.curToken.Type != TokenEqual {
			return nil, fmt.Errorf("expected '=' in inline table at line %d", p.curToken.Line)
		}
		p.nextToken()

		val, err := p.parseValue()
		if err != nil {
			return nil, err
		}

		// Inline tables can have dotted keys too: { a.b = 1 }
		if err := p.assignValue(m, keys, val); err != nil {
			return nil, err
		}

		for p.curToken.Type == TokenNewline {
			p.nextToken()
		}
		if p.curToken.Type == TokenComma {
			p.nextToken()
		} else if p.curToken.Type != TokenRBrace {
			return nil, fmt.Errorf("expected comma or closing brace in inline table at line %d", p.curToken.Line)
		}
	}
	p.nextToken() // consume }
	// The key this is the value of freezes it (assignValue), after the dotted
	// keys inside it ({a.b = 1}) built it
	return m, nil
}

// show is t as an error names it; a number's text, which the lexer leaves out,
// read back from the input
func (p *Parser) show(t Token) string {
	if t.Type == TokenInteger || t.Type == TokenFloat {
		t.Literal = string(p.lexer.input[t.Pos:t.End])
	}
	return t.String()
}

// brief quotes s for an error, cut to 32 bytes: a literal can be megabytes
func brief(s string) string {
	if len(s) > 32 {
		return fmt.Sprintf("%q... (%d bytes)", s[:32], len(s))
	}
	return fmt.Sprintf("%q", s)
}

// numCause drops strconv's copy of the literal, which brief already shows
func numCause(err error) error {
	if ne, ok := errors.AsType[*strconv.NumError](err); ok {
		return ne.Err
	}
	return err
}

// Keep the package's decimal-key restriction independent of numeric range.
func numericKey(s string) bool {
	if len(s) > 0 && (s[0] == '+' || s[0] == '-') {
		s = s[1:]
	}
	if s == "" {
		return false
	}
	for _, c := range s {
		if !isDigit(c) {
			return false
		}
	}
	return true
}

// Line is the 1-based line on which data writes what path names, a step a key,
// a string, or an index, an int: a key at its own text, a table at its header,
// else at the first statement that makes it, an element where it starts. It is
// 0 where data writes none or Parse refuses a token or a statement's form. It
// holds no table: what Parse refuses of the tables keys make is read as written.
func Line(data []byte, path ...any) int {
	for i, step := range path {
		if n, index := step.(int); index && n >= 0 && i > 0 {
			continue
		}
		if _, key := step.(string); !key {
			return 0
		}
	}
	if len(path) == 0 || !utf8.Valid(data) {
		return 0
	}
	// The path goes to each method and is no field: beside the lexer it would be
	// taken to leak, and a caller's steps would move to the heap
	f := finder{lx: Lexer{input: data, line: 1, mode: bare}, at: keysEnd(path, 0)}
	for f.next(); f.t.Type != TokenEOF; {
		if f.t.Type == TokenNewline {
			f.next()
		} else if !f.top(path) || f.t.Type != TokenNewline && f.t.Type != TokenEOF {
			return 0
		}
	}
	return f.line
}

// finder reads a document's tokens once for the line that writes what a path
// names. Statements are held to the path's keys before at, its end or the index
// of a table of an array under headers: passed counts that array's headers, and
// the one the index names moves at on. line is the answer so far; once done, or
// at the header of the table itself, no statement changes it.
type finder struct {
	lx         Lexer
	t          Token
	at, passed int
	line       int
	head, done bool
	// Where the keys of the header last read end among the path's, which a key
	// under it goes on from: -1 for a header neither on the path nor under it
	scope int
}

func (f *finder) next() {
	for f.lx.scan(&f.t); f.t.Type == TokenComment; f.lx.scan(&f.t) {
	}
}

// keysEnd is where the keys of path from i on end: an index, or path's end
func keysEnd(path []any, i int) int {
	for i < len(path) {
		if _, key := path[i].(string); !key {
			break
		}
		i++
	}
	return i
}

// top reads what stands at a document's top level: a header, or a key and
// its value
func (f *finder) top(path []any) bool {
	line := f.t.Line
	if f.t.Type != TokenLBracket {
		j, whole, ok := f.key(path, f.scope, f.at, f.scope >= 0 && !f.done)
		if !ok || f.t.Type != TokenEqual {
			return false
		}
		f.next()
		rest := -1
		switch last := f.at == len(path); {
		case f.done:
		case whole: // the key is path's, or path goes on inside its value
			if f.done = true; last && j == f.at {
				f.line = line
			} else {
				rest = j
			}
		case last && j == f.at && f.line == 0:
			f.line = line
		}
		return f.value(path, rest, 1)
	}
	array := f.lx.byteAt(f.t.End) == '['
	if array {
		f.next()
	}
	f.next()
	j, whole, ok := f.key(path, 0, f.at, !f.done)
	if array && ok {
		ok = f.t.Type == TokenRBracket && f.lx.byteAt(f.t.End) == ']'
		f.next()
	}
	if !ok || f.t.Type != TokenRBracket {
		return false
	}
	f.next()
	if f.scope = j; !whole && j < f.at {
		f.scope = -1
	}
	switch last := f.at == len(path); {
	case f.done:
	case array && whole && j < f.at:
		// An array of tables path goes through: the next table of one an index
		// chose, where that table's statements end, or one no index chose
		f.done = true
	case j < f.at:
	case last && whole && !array && !f.head:
		f.line, f.head = line, true
	case last && f.line == 0:
		f.line = line
	case last || !whole || !array:
	case f.passed < path[j].(int):
		f.passed++
	case j+1 == len(path):
		f.line, f.done = line, true
	default:
		f.at, f.passed = keysEnd(path, j+1), 0
	}
	return true
}

// key reads a dotted key and reports it is one. While on, each part is held to
// the next of path's keys from j, short of to and past the index of a table
// whose header was read: it gives where they end, and whether every part was
// one of them.
func (f *finder) key(path []any, j, to int, on bool) (at int, whole, ok bool) {
	for n := 0; n < maxValueDepth; n++ {
		if f.t.Type != TokenIdent && (f.t.Type != TokenString || f.numeric()) {
			break
		}
		if on && j < to {
			if _, index := path[j].(int); index {
				j++
			}
		}
		if on = on && j < to && f.spells(path[j].(string)); on {
			j++
		}
		if f.next(); f.t.Type != TokenDot {
			return j, on, true
		}
		f.next()
	}
	return j, false, false
}

// spells reports the key at the token reads as s. A bare lexer gives it no
// Literal where it reads as its source, a string's inside its quotes.
func (f *finder) spells(s string) bool {
	if f.t.Literal != "" {
		return f.t.Literal == s
	}
	if f.t.Type == TokenString {
		return string(f.lx.input[f.t.Pos+1:f.t.End-1]) == s
	}
	return string(f.lx.input[f.t.Pos:f.t.End]) == s
}

// numeric reports the string at the token reads as a number, no key to Parse
func (f *finder) numeric() bool {
	if f.t.Literal != "" {
		return numericKey(f.t.Literal)
	}
	i, end := f.t.Pos+1, f.t.End-1
	if c := f.lx.input[i]; c == '+' || c == '-' {
		i++
	}
	return i < end && f.lx.digits(i) == end
}

// value reads a value. Unless rest is -1, what path names from that step on
// is inside it.
func (f *finder) value(path []any, rest, depth int) bool {
	if depth > maxValueDepth {
		return false
	}
	lit := f.lx.input[f.t.Pos:f.t.End]
	switch f.t.Type {
	case TokenLBracket:
		return f.array(path, rest, depth)
	case TokenLBrace:
		return f.table(path, rest, depth)
	case TokenInteger:
		if _, err := parseInteger(lit); err != nil {
			return false
		}
	case TokenFloat:
		if _, err := strconv.ParseFloat(string(lit), 64); err != nil {
			return false
		}
	case TokenString, TokenBool:
	default:
		return false
	}
	f.next()
	return true
}

// array reads an array: the element path's index at rest names is at its
// own start, and holds what path names past it
func (f *finder) array(path []any, rest, depth int) bool {
	want := -1
	if rest >= 0 {
		if i, index := path[rest].(int); index {
			want = i
		}
	}
	f.next()
	for n := 0; ; n++ {
		for f.t.Type == TokenNewline {
			f.next()
		}
		if f.t.Type == TokenRBracket {
			break
		}
		in := -1
		if n == want {
			if in = rest + 1; in == len(path) {
				f.line, in = f.t.Line, -1
			}
		}
		if !f.value(path, in, depth+1) {
			return false
		}
		for f.t.Type == TokenNewline {
			f.next()
		}
		if f.t.Type == TokenComma {
			f.next()
		} else if f.t.Type != TokenRBracket {
			return false
		}
	}
	f.next()
	return true
}

// table reads an inline table as top reads the keys under a header: the
// first key that is path's from rest, or their start, holds what path names,
// and a table its dotted keys make is at the first of them
func (f *finder) table(path []any, rest, depth int) bool {
	to := -1 // where path's keys from rest end, -1 once none is to find here
	if rest >= 0 {
		to = keysEnd(path, rest)
	}
	first := 0
	f.next()
	for {
		for f.t.Type == TokenNewline {
			f.next()
		}
		if f.t.Type == TokenRBrace {
			break
		}
		line := f.t.Line
		j, whole, ok := f.key(path, rest, to, to >= 0)
		if !ok || f.t.Type != TokenEqual {
			return false
		}
		f.next()
		in := -1
		switch {
		case to < 0:
		case whole:
			if to = -1; j == len(path) {
				f.line = line
			} else {
				in = j
			}
		case j == to && first == 0:
			first = line
		}
		if !f.value(path, in, depth+1) {
			return false
		}
		for f.t.Type == TokenNewline {
			f.next()
		}
		if f.t.Type == TokenComma {
			f.next()
		} else if f.t.Type != TokenRBrace {
			return false
		}
	}
	if to == len(path) {
		f.line = first
	}
	f.next()
	return true
}
