// Package postgres is the PostgreSQL adapter: it parses state files and
// (later) talks to Postgres for hashing, planning and applying.
package postgres

import (
	"fmt"
	"strings"
)

type tokKind int

const (
	tIdent   tokKind = iota // keyword or identifier; val is lower-cased unless quoted
	tQuoted                 // "quoted identifier"; val is unescaped
	tString                 // '...', E'...', $tag$...$tag$
	tNumber                 //
	tPunct                  // ( ) , ; . [ ] and operators
	tComment                // -- line comment; val is the text after "--"
)

type token struct {
	kind       tokKind
	val        string
	line       int
	start, end int // byte offsets in source
}

func (t token) is(kw string) bool { return t.kind == tIdent && t.val == kw }

// lexError is a lexer failure at a line.
type lexError struct {
	line int
	msg  string
}

func (e *lexError) Error() string { return fmt.Sprintf("line %d: %s", e.line, e.msg) }

// lex splits Postgres SQL into tokens. Block comments are dropped; line
// comments are kept (annotations live in them).
func lex(src string) ([]token, *lexError) {
	var toks []token
	line := 1
	i := 0
	n := len(src)
	emit := func(k tokKind, val string, start, startLine int) {
		toks = append(toks, token{kind: k, val: val, line: startLine, start: start, end: i})
	}
	for i < n {
		c := src[i]
		start, startLine := i, line
		switch {
		case c == '\n':
			line++
			i++
		case c == ' ' || c == '\t' || c == '\r' || c == '\f':
			i++
		case c == '-' && i+1 < n && src[i+1] == '-':
			j := strings.IndexByte(src[i:], '\n')
			if j < 0 {
				j = n - i
			}
			i += j
			emit(tComment, strings.TrimRight(src[start+2:i], "\r"), start, startLine)
		case c == '/' && i+1 < n && src[i+1] == '*':
			depth := 0
			for i < n {
				switch {
				case strings.HasPrefix(src[i:], "/*"):
					depth++
					i += 2
				case strings.HasPrefix(src[i:], "*/"):
					depth--
					i += 2
				default:
					if src[i] == '\n' {
						line++
					}
					i++
				}
				if depth == 0 {
					break
				}
			}
			if depth != 0 {
				return nil, &lexError{startLine, "unterminated /* comment"}
			}
		case c == '\'' || ((c == 'E' || c == 'e') && i+1 < n && src[i+1] == '\''):
			if c != '\'' {
				i++
			}
			backslash := c != '\''
			i++
			closed := false
			for i < n {
				ch := src[i]
				if ch == '\n' {
					line++
				}
				if backslash && ch == '\\' {
					i += 2
					continue
				}
				if ch == '\'' {
					if i+1 < n && src[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, &lexError{startLine, "unterminated string"}
			}
			emit(tString, src[start:i], start, startLine)
		case c == '"':
			i++
			var b strings.Builder
			closed := false
			for i < n {
				if src[i] == '"' {
					if i+1 < n && src[i+1] == '"' {
						b.WriteByte('"')
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				if src[i] == '\n' {
					line++
				}
				b.WriteByte(src[i])
				i++
			}
			if !closed {
				return nil, &lexError{startLine, "unterminated quoted identifier"}
			}
			emit(tQuoted, b.String(), start, startLine)
		case c == '$' && dollarTag(src[i:]) != "":
			tag := dollarTag(src[i:])
			end := strings.Index(src[i+len(tag):], tag)
			if end < 0 {
				return nil, &lexError{startLine, "unterminated " + tag + " string"}
			}
			body := src[i : i+len(tag)+end+len(tag)]
			line += strings.Count(body, "\n")
			i += len(body)
			emit(tString, body, start, startLine)
		case isIdentStart(c):
			for i < n && isIdentPart(src[i]) {
				i++
			}
			emit(tIdent, strings.ToLower(src[start:i]), start, startLine)
		case c >= '0' && c <= '9':
			for i < n && (isIdentPart(src[i]) || src[i] == '.') {
				i++
			}
			emit(tNumber, src[start:i], start, startLine)
		default:
			i++
			emit(tPunct, src[start:i], start, startLine)
		}
	}
	return toks, nil
}

// dollarTag returns "$tag$" if s starts with a dollar-quote opener.
func dollarTag(s string) string {
	if len(s) < 2 || s[0] != '$' {
		return ""
	}
	for j := 1; j < len(s); j++ {
		switch c := s[j]; {
		case c == '$':
			return s[:j+1]
		case isIdentPart(c) && (j != 1 || c < '0' || c > '9'):
		default:
			return ""
		}
	}
	return ""
}

func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}

func isIdentPart(c byte) bool { return isIdentStart(c) || (c >= '0' && c <= '9') || c == '$' }
