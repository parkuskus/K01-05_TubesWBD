package execution

import (
	"errors"
	"strings"
)

var ErrAmbiguousSQL = errors.New("unsupported SQL quoting; use complete PostgreSQL literals and E-prefixed backslash strings")

// maskSQLLiteralsAndComments preserves byte offsets for the batch rewriter.
// PostgreSQL E strings, dollar quotes and nested comments must have the same
// boundaries here as on the server, or transaction commands can be hidden.
// Quoted identifiers stay visible for internal-schema and UPDATE-target checks.
// This is a lexical guard, not a sandbox for functions or arbitrary SQL.
func maskSQLLiteralsAndComments(s string) (string, error) {
	buf := []byte(s)
	mask := func(start, end int) {
		for j := start; j < end; j++ {
			buf[j] = ' '
		}
	}
	for i := 0; i < len(s); {
		start := i
		switch {
		case strings.HasPrefix(s[i:], "--"):
			i += 2
			for i < len(s) && s[i] != '\n' && s[i] != '\r' {
				i++
			}
			mask(start, i)
		case strings.HasPrefix(s[i:], "/*"):
			i += 2
			depth := 1
			for i < len(s) && depth > 0 {
				switch {
				case strings.HasPrefix(s[i:], "/*"):
					depth++
					i += 2
				case strings.HasPrefix(s[i:], "*/"):
					depth--
					i += 2
				default:
					i++
				}
			}
			if depth != 0 {
				return "", ErrAmbiguousSQL
			}
			mask(start, i)
		case s[i] == '\'' || s[i] == '"':
			quote := s[i]
			escape := quote == '\'' && i > 0 && (s[i-1] == 'E' || s[i-1] == 'e') && (i == 1 || !sqlIdentifierByte(s[i-2]))
			// Unicode-escaped identifiers can obscure a protected schema name.
			if quote == '"' && i >= 2 && s[i-1] == '&' && (s[i-2] == 'U' || s[i-2] == 'u') {
				return "", ErrAmbiguousSQL
			}
			i++
			closed := false
			for i < len(s) {
				if quote == '\'' && s[i] == '\\' {
					if !escape || i+1 == len(s) {
						// Bare backslashes depend on standard_conforming_strings.
						return "", ErrAmbiguousSQL
					}
					i += 2
					continue
				}
				if s[i] == quote {
					i++
					if i < len(s) && s[i] == quote {
						i++
						continue
					}
					closed = true
					break
				}
				i++
			}
			if !closed {
				return "", ErrAmbiguousSQL
			}
			if quote == '\'' {
				mask(start, i)
			}
		case s[i] == '$' && (i == 0 || !sqlIdentifierByte(s[i-1])):
			if i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9' {
				i += 2
				for i < len(s) && s[i] >= '0' && s[i] <= '9' {
					i++
				}
				continue // Positional parameter, not a dollar-quote tag.
			}
			end := i + 1
			for end < len(s) && (s[end] == '_' || s[end] >= 'a' && s[end] <= 'z' || s[end] >= 'A' && s[end] <= 'Z' || s[end] >= '0' && s[end] <= '9') {
				end++
			}
			if end >= len(s) || s[end] != '$' {
				// Non-ASCII tags are valid PostgreSQL but outside this guard's
				// supported subset. Never scan their body as ordinary SQL.
				return "", ErrAmbiguousSQL
			}
			delimiter := s[i : end+1]
			closing := strings.Index(s[end+1:], delimiter)
			if closing < 0 {
				return "", ErrAmbiguousSQL
			}
			i = end + 1 + closing + len(delimiter)
			mask(start, i)
		default:
			i++
		}
	}
	return string(buf), nil
}

func sqlIdentifierByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '$' || b >= 128
}
