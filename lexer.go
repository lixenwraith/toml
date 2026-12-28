package toml

import (
	"bytes"
	"fmt"
	"strings"
	"unicode/utf8"
)

type Lexer struct {
	input []byte
	pos   int
	line  int
	col   int
	// mode is which tokens carry their text as a Literal: a reader that takes it
	// from Pos and End asks for less, and the lexer allocates none of the rest
	mode uint8
	// words holds the keys and strings a lean lexer has read from wordsAt on,
	// one after another, each cut from it
	words   *strings.Builder
	wordsAt int
}

// A lexer's modes. A lean one, a parser's, gives a comment or a number no
// Literal; a bare one none to a key or a string either, but for a string with
// escapes, which reads as no part of the input.
const (
	full = iota
	lean
	bare
)

func NewLexer(input []byte) *Lexer {
	return &Lexer{input: input, line: 1}
}

func (l *Lexer) NextToken() Token {
	var t Token
	l.scan(&t)
	return t
}

// scan reads the next token into t, where its reader keeps it: a Token
// returned is copied on each of the calls it passes through
func (l *Lexer) scan(t *Token) {
	l.skipWhitespace()
	start := l.pos
	t.Col = l.col // where the token starts: nothing that reads it on sets one
	l.next(t)
	t.Pos, t.End = start, l.pos
}

func (l *Lexer) next(t *Token) {
	if l.pos >= len(l.input) {
		l.set(t, TokenEOF, "")
		return
	}

	ch := l.peek()
	switch ch {
	case '\n':
		l.pos++
		l.line++
		l.col = 0
		l.set(t, TokenNewline, "\n")
	case '#':
		l.readComment(t)
	case '=':
		l.mark(t, TokenEqual, "=")
	case '.':
		l.mark(t, TokenDot, ".")
	case ',':
		l.mark(t, TokenComma, ",")
	case '[':
		l.mark(t, TokenLBracket, "[")
	case ']':
		l.mark(t, TokenRBracket, "]")
	case '{':
		l.mark(t, TokenLBrace, "{")
	case '}':
		l.mark(t, TokenRBrace, "}")
	case '"':
		l.readString(t)
	case '+':
		if isDigit(rune(l.byteAt(l.pos + 1))) {
			l.readNumber(t)
		} else {
			// Lone + is invalid TOML
			l.advance()
			l.set(t, TokenError, "unexpected character: +")
		}
	default:
		switch {
		case isDigit(ch) || ch == '-' && isDigit(rune(l.byteAt(l.pos+1))):
			l.readNumber(t)
		case isAlpha(ch) || ch == '_' || ch == '-': // a bare key may start with a hyphen, not a digit
			l.readIdent(t)
		default:
			l.advance()
			l.set(t, TokenError, fmt.Sprintf("unexpected character: %q", ch))
		}
	}
}

// mark takes the one-byte token at pos
func (l *Lexer) mark(t *Token, typ TokenType, literal string) {
	l.pos++
	l.col++
	l.set(t, typ, literal)
}

func (l *Lexer) readNumber(t *Token) {
	start := l.pos
	i := start
	if c := l.input[i]; c == '+' || c == '-' {
		i++
	}

	// Radix prefix
	if l.byteAt(i) == '0' {
		var digit func(rune) bool
		var none string
		switch l.byteAt(i + 1) {
		case 'x', 'X':
			digit, none = isHexDigit, "invalid hex: no digits after prefix"
		case 'o', 'O':
			digit, none = isOctalDigit, "invalid octal: no digits after prefix"
		case 'b', 'B':
			digit, none = isBinaryDigit, "invalid binary: no digits after prefix"
		}
		if digit != nil {
			i += 2
			j := i
			for j < len(l.input) && digit(rune(l.input[j])) {
				j++
			}
			l.skipTo(j)
			if j == i {
				l.set(t, TokenError, none)
				return
			}
			l.number(t, TokenInteger, start)
			return
		}
	}

	typ := TokenInteger
	i = l.digits(i)
	// Fractional part: '.' followed by digit
	if l.byteAt(i) == '.' && isDigit(rune(l.byteAt(i+1))) {
		typ, i = TokenFloat, l.digits(i+1)
		if l.byteAt(i) == '.' && isDigit(rune(l.byteAt(i+1))) {
			l.skipTo(i)
			l.set(t, TokenError, "invalid number: multiple decimal points")
			return
		}
	}
	// Exponent: e/E followed by optional sign and digits
	if c := l.byteAt(i); c == 'e' || c == 'E' {
		j := i + 1
		if c := l.byteAt(j); c == '+' || c == '-' {
			j++
		}
		if isDigit(rune(l.byteAt(j))) {
			typ, i = TokenFloat, l.digits(j)
		}
	}
	l.skipTo(i)
	l.number(t, typ, start)
}

func (l *Lexer) number(t *Token, typ TokenType, start int) {
	l.set(t, typ, "")
	if l.mode == full {
		t.Literal = string(l.input[start:l.pos])
	}
}

// digits is the offset past the decimal digits at i
func (l *Lexer) digits(i int) int {
	for i < len(l.input) && isDigit(rune(l.input[i])) {
		i++
	}
	return i
}

func (l *Lexer) readIdent(t *Token) {
	start, i := l.pos, l.pos
	for i < len(l.input) {
		if c := rune(l.input[i]); isAlpha(c) || isDigit(c) || c == '_' || c == '-' {
			i++
		} else {
			break
		}
	}
	l.skipTo(i)
	switch lit := l.input[start:i]; string(lit) {
	case "true":
		l.set(t, TokenBool, "true")
	case "false":
		l.set(t, TokenBool, "false")
	default:
		l.set(t, TokenIdent, l.text(start, i))
	}
}

// chunk bounds the text a lean lexer gathers in one allocation, and so what a
// key or a string kept from a document keeps with it
const chunk = 1 << 10

// text is input[a:b] as a string. A lean lexer writes a short one after the last
// in words, which never rewrites what it holds, and cuts it from there: one
// allocation for a run of keys and strings, where each took its own.
func (l *Lexer) text(a, b int) string {
	n := b - a
	if l.mode != lean || n == 0 || n > chunk/4 {
		if l.mode == bare {
			return ""
		}
		return string(l.input[a:b])
	}
	if l.words == nil || l.words.Cap()-l.words.Len() < n {
		// Room for the words of what is left to read: a quarter of it, or of a
		// short input 32 bytes, until the words so far say what share they are
		rest := min(len(l.input)-b, 8*chunk)
		room := max(rest/4, min(rest, 32))
		if l.words != nil {
			room = rest * l.words.Len() / max(a-l.wordsAt, 1) * 9 / 8
		}
		l.words, l.wordsAt = new(strings.Builder), a
		l.words.Grow(min(chunk, n+room))
	}
	at := l.words.Len()
	l.words.Write(l.input[a:b])
	return l.words.String()[at:]
}

// set makes t a token on the lexer's line, a field at a time: a Token assigned
// whole is moved through the collector's barrier
func (l *Lexer) set(t *Token, typ TokenType, literal string) {
	t.Type, t.Literal, t.Line = typ, literal, l.line
}

func (l *Lexer) advance() rune {
	if l.pos >= len(l.input) {
		return 0
	}
	r, w := rune(l.input[l.pos]), 1
	if r >= utf8.RuneSelf {
		r, w = utf8.DecodeRune(l.input[l.pos:])
	}
	l.pos += w
	if r == '\n' {
		l.line++
		l.col = 0
	} else {
		l.col++
	}
	return r
}

// skipTo advances to i over single-byte runes on one line
func (l *Lexer) skipTo(i int) {
	l.col += i - l.pos
	l.pos = i
}

func (l *Lexer) peek() rune {
	if l.pos >= len(l.input) {
		return 0
	}
	if c := l.input[l.pos]; c < utf8.RuneSelf {
		return rune(c)
	}
	r, _ := utf8.DecodeRune(l.input[l.pos:])
	return r
}

// byteAt is the input byte at i, 0 past the end
func (l *Lexer) byteAt(i int) byte {
	if i < len(l.input) {
		return l.input[i]
	}
	return 0
}

// bom is the byte order mark some editors open a UTF-8 file with
var bom = []byte("\xef\xbb\xbf")

// skipWhitespace takes a CR only as part of CRLF: a lone one would let a
// terminal hide what precedes it on the line, so it lexes as an error. A byte
// order mark that opens the input is no part of it.
func (l *Lexer) skipWhitespace() {
	if l.pos == 0 && bytes.HasPrefix(l.input, bom) {
		l.pos = len(bom)
	}
	i := l.pos
	for i < len(l.input) {
		if c := l.input[i]; c == ' ' || c == '\t' || c == '\r' && l.byteAt(i+1) == '\n' {
			i++
		} else {
			break
		}
	}
	l.skipTo(i)
}

// readComment refuses control characters but tab, as TOML does: an ESC or a
// lone CR in a comment can hide the key after it from a reader.
func (l *Lexer) readComment(t *Token) {
	start := l.pos + 1 // past its #
	i, bad, high := start, false, byte(0)
	for ; i < len(l.input); i++ {
		c := l.input[i]
		if c < 0x20 && c != '\t' || c == 0x7f {
			bad = c != '\n' && (c != '\r' || l.byteAt(i+1) != '\n')
			break
		}
		high |= c
	}
	// A column a rune: one read past ASCII is counted again, by its runes
	if l.col += 1 + i - start; high >= utf8.RuneSelf {
		l.col += utf8.RuneCount(l.input[start:i]) - (i - start)
	}
	l.pos = i
	switch {
	case bad:
		l.set(t, TokenError, fmt.Sprintf("control character %q in comment", rune(l.input[i])))
	case l.mode != full:
		l.set(t, TokenComment, "")
	default:
		l.set(t, TokenComment, string(l.input[start:i]))
	}
}

// readString takes a string without escapes in one allocation, the string itself
func (l *Lexer) readString(t *Token) {
	l.advance() // opening quote
	start := l.pos
	for i := start; i < len(l.input); i++ {
		c := l.input[i]
		if c == '"' {
			l.col += utf8.RuneCount(l.input[start:i]) + 1
			l.pos = i + 1
			l.set(t, TokenString, l.text(start, i))
			return
		}
		if c == '\\' || c < 0x20 && c != '\t' || c == 0x7f {
			break
		}
	}
	l.readEscaped(t)
}

// readEscaped decodes a string's escapes into one buffer sized to its source,
// which an escape only shortens
func (l *Lexer) readEscaped(t *Token) {
	var result strings.Builder
	result.Grow(l.stringBound())
	escaped := false

	for l.pos < len(l.input) {
		ch := l.peek()
		if ch < 0x20 && ch != '\t' || ch == 0x7f {
			l.set(t, TokenError, "unterminated string: newline in basic string")
			return
		}
		if ch == '"' && !escaped {
			l.advance()
			l.set(t, TokenString, result.String())
			return
		}
		if ch == '\\' && !escaped {
			escaped = true
			l.advance()
			continue
		}
		if escaped {
			switch ch {
			case '"':
				result.WriteByte('"')
			case '\\':
				result.WriteByte('\\')
			case 'n':
				result.WriteByte('\n')
			case 't':
				result.WriteByte('\t')
			case 'r':
				result.WriteByte('\r')
			case 'b':
				result.WriteByte('\b')
			case 'f':
				result.WriteByte('\f')
			case 'e':
				result.WriteByte(0x1b)
			case 'x', 'u', 'U':
				n := 2
				switch ch {
				case 'u':
					n = 4
				case 'U':
					n = 8
				}
				l.advance() // consume 'x'/'u'/'U'
				var code rune
				for j := 0; j < n; j++ {
					d, ok := hexDigitVal(l.peek())
					if !ok {
						l.set(t, TokenError, "invalid unicode escape: expected hex digit")
						return
					}
					code = code<<4 | rune(d)
					l.advance()
				}
				// ValidRune rejects surrogates and > U+10FFFF (spec: scalar values only).
				// \UFFFFFFFF overflows rune's sign bit -> negative -> rejected here too.
				if !utf8.ValidRune(code) {
					l.set(t, TokenError, fmt.Sprintf("invalid unicode escape: U+%X is not a scalar value", code))
					return
				}
				result.WriteRune(code)
				escaped = false
				continue // hex digits already consumed; skip trailing l.advance()
			default:
				// Unknown escape, invalid in every TOML version: preserve backslash and full rune
				result.WriteByte('\\')
				result.WriteRune(ch)
			}
			escaped = false
		} else {
			_, w := utf8.DecodeRune(l.input[l.pos:])
			result.Write(l.input[l.pos : l.pos+w])
		}
		l.advance()
	}
	l.set(t, TokenError, "unterminated string")
}

// stringBound is the source length of the string at pos, through its closing
// quote, a line's end or the input's
func (l *Lexer) stringBound() int {
	for i := l.pos; i < len(l.input); i++ {
		switch c := l.input[i]; {
		case c == '\\':
			i++
		case c == '"', c < 0x20 && c != '\t', c == 0x7f:
			return i - l.pos
		}
	}
	return len(l.input) - l.pos
}

func isDigit(r rune) bool {
	return r >= '0' && r <= '9'
}

func isAlpha(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

func isHexDigit(r rune) bool {
	return isDigit(r) || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')
}

func hexDigitVal(r rune) (int, bool) {
	switch {
	case r >= '0' && r <= '9':
		return int(r - '0'), true
	case r >= 'a' && r <= 'f':
		return int(r-'a') + 10, true
	case r >= 'A' && r <= 'F':
		return int(r-'A') + 10, true
	}
	return 0, false
}

func isOctalDigit(r rune) bool {
	return r >= '0' && r <= '7'
}

func isBinaryDigit(r rune) bool {
	return r == '0' || r == '1'
}
