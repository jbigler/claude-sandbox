package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// This file changes one list in a TOML text and leaves every other byte alone,
// so comments and layout survive. It only has to handle ordinary layouts:
// editConfig re-reads the result and refuses it if the meaning is wrong.

// skip returns the end of the string or comment starting at s[i], or i+1.
func skip(s string, i int) int {
	switch s[i] {
	case '#':
		if n := strings.IndexByte(s[i:], '\n'); n >= 0 {
			return i + n
		}
		return len(s)
	case '"', '\'':
		q := s[i : i+1]
		if strings.HasPrefix(s[i:], q+q+q) {
			q = q + q + q
		}
		for j := i + len(q); j < len(s); j++ {
			if s[j] == '\\' && q[0] == '"' {
				j++
			} else if strings.HasPrefix(s[j:], q) {
				return j + len(q)
			}
		}
		return len(s)
	}
	return i + 1
}

// stmt is one header or key/value at text[start:end], without its newline.
type stmt struct {
	path       []string // full path of the table or key
	header     bool
	start, end int
	value      int // offset after '='
}

// keyPath lets the TOML parser read a header or key, quoting and all.
func keyPath(src string) (path []string) {
	var m map[string]any
	if _, err := toml.Decode(strings.TrimSpace(src), &m); err != nil {
		return nil
	}
	for len(m) == 1 {
		for k, v := range m {
			path = append(path, k)
			m, _ = v.(map[string]any)
		}
	}
	return path
}

func statements(s string) (out []stmt) {
	var table []string
	for i := 0; i < len(s); {
		if strings.IndexByte(" \t\r\n", s[i]) >= 0 {
			i++
			continue
		}
		if s[i] == '#' {
			i = skip(s, i)
			continue
		}
		st := stmt{start: i, header: s[i] == '['}
		depth := 0
		for i < len(s) && !(s[i] == '\n' && depth == 0) {
			switch s[i] {
			case '[', '{':
				depth++
			case ']', '}':
				depth--
			case '=':
				if st.value == 0 {
					st.value = i + 1
				}
			}
			i = skip(s, i)
		}
		st.end = i
		if st.header {
			table = keyPath(s[st.start:st.end])
			st.path = table
		} else if st.value > 0 {
			st.path = append(slices.Clone(table), keyPath(s[st.start:st.value]+"0")...)
		}
		out = append(out, st)
	}
	return out
}

func literal(v any) string {
	if s, ok := v.(string); ok {
		return fmt.Sprintf("%q", s)
	}
	return fmt.Sprint(v)
}

func sameValue(tok string, v any) bool {
	var a, b struct{ X any }
	_, e1 := toml.Decode("X = "+tok, &a)
	_, e2 := toml.Decode("X = "+literal(v), &b)
	return e1 == nil && e2 == nil && a.X == b.X
}

func splice(s string, from, to int, with string) string { return s[:from] + with + s[to:] }

// editList adds v to, or removes it from, the list at table.key.
func editList(s string, table []string, key string, v any, remove bool) string {
	path := append(slices.Clone(table), key)
	last, firstHeader := -1, -1 // last statement of the table
	for _, st := range statements(s) {
		if !st.header && slices.Equal(st.path, path) {
			if remove {
				return removeItem(s, st, v)
			}
			return addItem(s, st, v)
		}
		if st.header && firstHeader < 0 {
			firstHeader = st.start
		}
		inTable := len(table) == 0 && firstHeader < 0 ||
			len(table) > 0 && (st.header && slices.Equal(st.path, table) ||
				!st.header && len(st.path) == len(path) && slices.Equal(st.path[:len(table)], table))
		if inTable {
			last = st.end
		}
	}
	line := key + " = [" + literal(v) + "]"
	switch {
	case remove:
		return s
	case last >= 0:
		return splice(s, last, last, "\n"+line)
	case len(table) == 0:
		return line + "\n" + s
	}
	if s != "" {
		s = strings.TrimRight(s, "\r\n") + "\n\n"
	}
	return s + fmt.Sprintf("[%s.%s]\n%s\n", table[0], literal(table[1]), line)
}

type span struct{ start, end int }

// items returns the elements of the list in st, and its brackets.
func items(s string, st stmt) (list []span, open, closing int) {
	open = st.value + strings.IndexByte(s[st.value:st.end], '[')
	if open < st.value {
		return nil, -1, -1
	}
	for i := open + 1; i < st.end; {
		switch s[i] {
		case ' ', '\t', '\r', '\n', ',':
			i++
		case '#':
			i = skip(s, i)
		case ']':
			return list, open, i
		default:
			from := i
			for i < st.end && strings.IndexByte(" \t\r\n,]#", s[i]) < 0 {
				i = skip(s, i)
			}
			list = append(list, span{from, i})
		}
	}
	return nil, -1, -1
}

func lineEnd(s string, i int) int {
	if n := strings.IndexByte(s[i:], '\n'); n >= 0 {
		return i + n
	}
	return len(s)
}

func addItem(s string, st stmt, v any) string {
	list, open, closing := items(s, st)
	if open < 0 {
		return s
	}
	if len(list) == 0 {
		return splice(s, open+1, open+1, literal(v))
	}
	end := list[len(list)-1].end
	// Is there already a comma after the last element (perhaps past comments)?
	comma := -1
	for i := end; i < closing; i = skip(s, i) {
		if s[i] == ',' {
			comma = i
			break
		}
	}
	if comma < 0 {
		s = splice(s, end, end, ",")
		comma, closing = end, closing+1
	}
	eol := lineEnd(s, comma)
	if eol > closing { // the list closes on this line
		return splice(s, comma+1, closing, " "+literal(v))
	}
	eol = len(strings.TrimRight(s[:eol], "\r"))
	from := strings.LastIndexByte(s[:end], '\n') + 1
	indent := s[from:end][:len(s[from:end])-len(strings.TrimLeft(s[from:end], " \t"))]
	return splice(s, eol, eol, "\n"+indent+literal(v)+",")
}

func removeItem(s string, st stmt, v any) string {
	list, _, _ := items(s, st)
	for n := len(list) - 1; n >= 0; n-- { // backwards: offsets stay valid
		it := list[n]
		if !sameValue(s[it.start:it.end], v) {
			continue
		}
		bol, eol := strings.LastIndexByte(s[:it.start], '\n')+1, lineEnd(s, it.end)
		rest := strings.TrimLeft(strings.TrimLeft(s[it.end:eol], " \t"), ",")
		rest = strings.TrimSpace(rest)
		switch {
		case strings.TrimSpace(s[bol:it.start]) == "" && (rest == "" || rest[0] == '#') && eol < len(s):
			s = splice(s, bol, eol+1, "") // alone on its line: drop the line
		case n+1 < len(list):
			s = splice(s, it.start, list[n+1].start, "")
		case n > 0:
			s = splice(s, list[n-1].end, it.end, "")
		default:
			s = splice(s, it.start, it.end, "")
			// A lone trailing comma isn't valid TOML.
			if t := strings.TrimLeft(s[it.start:], " \t"); strings.HasPrefix(t, ",") {
				s = splice(s, it.start, len(s)-len(t)+1, "")
			}
		}
	}
	return s
}
