package main

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// format is one of hf's output modes.
type format string

const (
	formatAuto  format = "auto"
	formatHuman format = "human"
	formatAgent format = "agent"
	formatJSON  format = "json"
	formatQuiet format = "quiet"
)

const (
	ansiGray   = "\x1b[90m"
	ansiGreen  = "\x1b[32m"
	ansiRed    = "\x1b[1m\x1b[31m"
	ansiYellow = "\x1b[33m"
	ansiReset  = "\x1b[0m"
)

// printer writes what hf's Output writes, in the same mode rules.
type printer struct {
	mode       format
	color      bool
	stdout     io.Writer
	stderr     io.Writer
	newline    string
	noTruncate bool
	width      func() int
	// unicodeOK is false where hf would fall back to ASCII decorations.
	unicodeOK bool
}

func (p *printer) paint(code, s string) string {
	if !p.color {
		return s
	}
	return code + s + ansiReset
}

func (p *printer) line(w io.Writer, s string) {
	io.WriteString(w, strings.ReplaceAll(s, "\n", p.newline)+p.newline)
}

// result prints a success summary, as Output.result does.
func (p *printer) result(message string, keys []string, values []string) {
	switch p.mode {
	case formatHuman:
		check := "✓"
		if !p.unicodeOK {
			check = "[OK]"
		}
		parts := []string{p.paint(ansiGreen, check+" "+message)}
		for i, k := range keys {
			parts = append(parts, "  "+k+": "+values[i])
		}
		p.line(p.stdout, strings.Join(parts, "\n"))
	case formatAgent:
		var parts []string
		for i, k := range keys {
			parts = append(parts, k+"="+values[i])
		}
		if len(parts) == 0 {
			p.line(p.stdout, message)
			return
		}
		p.line(p.stdout, strings.Join(parts, " "))
	case formatJSON:
		if len(keys) == 0 {
			p.line(p.stdout, "")
			return
		}
		p.line(p.stdout, pyJSONObject(keys, values))
	case formatQuiet:
		if len(values) > 0 {
			p.line(p.stdout, values[0])
		}
	}
}

// text prints a free-form message to stdout in human and agent modes only.
func (p *printer) text(msg string) {
	switch p.mode {
	case formatHuman:
		p.line(p.stdout, msg)
	case formatAgent:
		p.line(p.stdout, stripANSI(msg))
	}
}

func (p *printer) warning(msg string) {
	if p.mode == formatHuman {
		p.line(p.stderr, p.paint(ansiYellow, "Warning: "+msg))
		return
	}
	p.line(p.stderr, "Warning: "+msg)
}

func (p *printer) error(msg string) {
	if p.mode == formatHuman {
		p.line(p.stderr, p.paint(ansiRed, "Error: "+msg))
		return
	}
	p.line(p.stderr, "Error: "+msg)
}

func (p *printer) log(msg string) {
	switch p.mode {
	case formatQuiet:
	case formatHuman:
		p.line(p.stderr, p.paint(ansiGray, msg))
	default:
		p.line(p.stderr, msg)
	}
}

func (p *printer) hint(msg string) { p.log("Hint: " + msg) }

// cell is a table value: a string, or a number that aligns right.
type cell struct {
	s       string
	numeric bool
}

// table prints rows as Output.table does. rows[i][j] is under headers[j];
// raw[i] is the row as JSON for json mode.
func (p *printer) table(headers []string, rows [][]cell, raw []map[string]any) {
	if len(rows) == 0 {
		switch p.mode {
		case formatHuman, formatAgent:
			p.line(p.stdout, "No results found.")
		case formatJSON:
			p.line(p.stdout, "[]")
		}
		return
	}
	switch p.mode {
	case formatHuman:
		head := make([]string, len(headers))
		for i, h := range headers {
			head[i] = toHeader(h)
		}
		body := make([][]string, len(rows))
		for i, r := range rows {
			body[i] = make([]string, len(r))
			for j, c := range r {
				body[i][j] = singleLine(c.s)
			}
		}
		truncated := p.truncate(head, body)
		right := make([]bool, len(headers))
		for j := range headers {
			right[j] = true
			for _, r := range rows {
				if !r[j].numeric {
					right[j] = false
				}
			}
		}
		p.line(p.stdout, tabulate(head, body, right))
		if truncated {
			p.hint("Use `--no-truncate` or `--format json` to display full values.")
		}
	case formatAgent:
		p.line(p.stdout, strings.Join(headers, "\t"))
		for _, r := range rows {
			cells := make([]string, len(r))
			for j, c := range r {
				cells[j] = singleLine(c.s)
			}
			p.line(p.stdout, strings.Join(cells, "\t"))
		}
	case formatJSON:
		var b strings.Builder
		b.WriteString("[")
		for i, item := range raw {
			if i > 0 {
				b.WriteString(", ")
			}
			keys := make([]string, 0, len(headers))
			vals := make([]any, 0, len(headers))
			for _, h := range headers {
				keys = append(keys, h)
				vals = append(vals, item[h])
			}
			b.WriteString(pyJSONObjectAny(keys, vals))
		}
		b.WriteString("]")
		p.line(p.stdout, b.String())
	case formatQuiet:
		for _, r := range rows {
			p.line(p.stdout, escapeControl(r[0].s))
		}
	}
}

// truncate shortens cells in place to fit the terminal, as _truncate_columns.
func (p *printer) truncate(headers []string, rows [][]string) bool {
	if p.noTruncate || len(rows) == 0 {
		return false
	}
	n := len(headers)
	natural := make([]int, n)
	for c := range headers {
		natural[c] = runeLen(headers[c])
		for _, r := range rows {
			natural[c] = max(natural[c], runeLen(r[c]))
		}
	}
	budget := p.width() - max(0, n-1)
	if sum(natural) <= budget {
		return false
	}
	caps := append([]int(nil), natural...)
	floors := make([]int, n)
	for c, h := range headers {
		floors[c] = max(runeLen(h), 4)
	}
	for sum(caps) > budget {
		widest := -1
		for i, w := range caps {
			if w > floors[i] && (widest < 0 || w > caps[widest]) {
				widest = i
			}
		}
		if widest < 0 {
			break
		}
		caps[widest]--
	}
	truncated := false
	for _, r := range rows {
		for c, s := range r {
			if runeLen(s) > caps[c] {
				truncated = true
				r[c] = string([]rune(s)[:caps[c]-3]) + "..."
			}
		}
	}
	return truncated
}

func tabulate(headers []string, rows [][]string, right []bool) string {
	widths := make([]int, len(headers))
	for c, h := range headers {
		widths[c] = runeLen(h)
		for _, r := range rows {
			widths[c] = max(widths[c], runeLen(r[c]))
		}
	}
	row := func(cells []string) string {
		out := make([]string, len(cells))
		for c, s := range cells {
			pad := strings.Repeat(" ", widths[c]-runeLen(s))
			if right[c] {
				out[c] = pad + s
				continue
			}
			out[c] = s + pad
		}
		return strings.Join(out, " ")
	}
	dashes := make([]string, len(headers))
	for c, w := range widths {
		dashes[c] = strings.Repeat("-", w)
	}
	lines := []string{row(headers), row(dashes)}
	for _, r := range rows {
		lines = append(lines, row(r))
	}
	return strings.Join(lines, "\n")
}

var camelBoundary = regexp.MustCompile(`([a-z])([A-Z])`)

func toHeader(name string) string {
	return strings.ToUpper(camelBoundary.ReplaceAllString(name, "${1}_${2}"))
}

var ansiPattern = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func stripANSI(s string) string { return ansiPattern.ReplaceAllString(s, "") }

// singleLine collapses whitespace runs to one space, as " ".join(s.split()).
func singleLine(s string) string {
	return escapeControl(strings.Join(strings.FieldsFunc(s, pyIsSpace), " "))
}

// escapeControl escapes what Python's str.isprintable rejects, the way
// repr() spells it.
func escapeControl(s string) string {
	var b strings.Builder
	for _, r := range s {
		if pyPrintable(r) {
			b.WriteRune(r)
			continue
		}
		b.WriteString(pyEscape(r))
	}
	return b.String()
}

func pyIsSpace(r rune) bool {
	switch r {
	case 0x1c, 0x1d, 0x1e, 0x1f, 0x85:
		return true
	}
	return unicode.IsSpace(r)
}

func pyPrintable(r rune) bool {
	if r == ' ' {
		return true
	}
	if unicode.IsSpace(r) {
		return false
	}
	return unicode.IsPrint(r) || unicode.Is(unicode.Co, r)
}

func pyEscape(r rune) string {
	switch r {
	case '\n':
		return `\n`
	case '\r':
		return `\r`
	case '\t':
		return `\t`
	}
	switch {
	case r < 0x100:
		return fmt.Sprintf(`\x%02x`, r)
	case r < 0x10000:
		return fmt.Sprintf(`\u%04x`, r)
	default:
		return fmt.Sprintf(`\U%08x`, r)
	}
}

// pyJSONObject renders a string-valued object as Python's json.dumps does:
// ", " and ": " separators, non-ASCII escaped.
func pyJSONObject(keys, values []string) string {
	vals := make([]any, len(values))
	for i, v := range values {
		vals[i] = v
	}
	return pyJSONObjectAny(keys, vals)
}

func pyJSONObjectAny(keys []string, values []any) string {
	var b strings.Builder
	b.WriteString("{")
	for i, k := range keys {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(pyJSONString(k))
		b.WriteString(": ")
		switch v := values[i].(type) {
		case nil:
			b.WriteString("null")
		case string:
			b.WriteString(pyJSONString(v))
		case int64:
			b.WriteString(strconv.FormatInt(v, 10))
		case bool:
			b.WriteString(strconv.FormatBool(v))
		default:
			raw, _ := json.Marshal(v)
			b.Write(raw)
		}
	}
	b.WriteString("}")
	return b.String()
}

func pyJSONString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			switch {
			case r < 0x20 || (r > 0x7f && r < 0x10000):
				fmt.Fprintf(&b, `\u%04x`, r)
			case r >= 0x10000:
				r1, r2 := utf16Pair(r)
				fmt.Fprintf(&b, `\u%04x\u%04x`, r1, r2)
			default:
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func utf16Pair(r rune) (rune, rune) {
	r -= 0x10000
	return 0xd800 + (r>>10)&0x3ff, 0xdc00 + r&0x3ff
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }

func sum(xs []int) int {
	t := 0
	for _, x := range xs {
		t += x
	}
	return t
}

// formatSize is hf's _format_size: decimal units, one decimal.
func formatSize(n int64) string {
	f := float64(n)
	for _, unit := range []string{"", "K", "M", "G", "T", "P", "E", "Z"} {
		if f < 1000 && f > -1000 {
			return pyFixed1(f) + unit
		}
		f /= 1000
	}
	return pyFixed1(f) + "Y"
}

// pyFixed1 is Python's f"{x:3.1f}": round half to even on the binary value,
// padded to 3 characters.
func pyFixed1(x float64) string {
	s := strconv.FormatFloat(x, 'f', 1, 64)
	if len(s) < 3 {
		s = strings.Repeat(" ", 3-len(s)) + s
	}
	return s
}
