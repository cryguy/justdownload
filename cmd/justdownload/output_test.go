package main

import (
	"bytes"
	"testing"
)

func newTestPrinter(mode format, width int) (*printer, *bytes.Buffer, *bytes.Buffer) {
	var out, errOut bytes.Buffer
	return &printer{
		mode:      mode,
		color:     mode == formatHuman,
		stdout:    &out,
		stderr:    &errOut,
		newline:   "\n",
		width:     func() int { return width },
		unicodeOK: true,
	}, &out, &errOut
}

func TestResultInEveryMode(t *testing.T) {
	want := map[format]string{
		formatHuman: "\x1b[32m✓ Downloaded\x1b[0m\n  path: /c/é\n",
		formatAgent: "path=/c/é\n",
		formatJSON:  "{\"path\": \"/c/\\u00e9\"}\n",
		formatQuiet: "/c/é\n",
	}
	for mode, w := range want {
		p, out, _ := newTestPrinter(mode, 80)
		p.result("Downloaded", []string{"path"}, []string{"/c/é"})
		if out.String() != w {
			t.Errorf("%s: %q, want %q", mode, out.String(), w)
		}
	}
}

func TestErrorAndWarningLines(t *testing.T) {
	p, _, errOut := newTestPrinter(formatHuman, 80)
	p.error("boom")
	p.warning("careful")
	p.hint("try this")
	want := "\x1b[1m\x1b[31mError: boom\x1b[0m\n\x1b[33mWarning: careful\x1b[0m\n\x1b[90mHint: try this\x1b[0m\n"
	if errOut.String() != want {
		t.Fatalf("%q, want %q", errOut.String(), want)
	}
	p, _, errOut = newTestPrinter(formatQuiet, 80)
	p.error("boom")
	p.hint("hidden in quiet mode")
	if errOut.String() != "Error: boom\n" {
		t.Fatalf("quiet: %q", errOut.String())
	}
}

func TestTableTruncatesToTheTerminal(t *testing.T) {
	p, out, errOut := newTestPrinter(formatHuman, 30)
	rows := [][]cell{{{s: "a/very/long/path/to/some/model.safetensors"}, {s: "2.0M"}}, {{s: "b.json"}, {s: "-"}}}
	p.table([]string{"file", "size"}, rows, nil)
	want := "FILE                      SIZE\n------------------------- ----\na/very/long/path/to/so... 2.0M\nb.json                    -   \n"
	if out.String() != want {
		t.Fatalf("table:\n%q\nwant:\n%q", out.String(), want)
	}
	if errOut.String() != "\x1b[90mHint: Use `--no-truncate` or `--format json` to display full values.\x1b[0m\n" {
		t.Fatalf("hint: %q", errOut.String())
	}
}

func TestPyJSONString(t *testing.T) {
	cases := map[string]string{
		"plain":     `"plain"`,
		"q\"\\":     `"q\"\\"`,
		"tab\tnl\n": `"tab\tnl\n"`,
		"\x7f":      "\"\x7f\"",
		"é😀":        "\"\\u00e9\\ud83d\\ude00\"",
	}
	for in, want := range cases {
		if got := pyJSONString(in); got != want {
			t.Errorf("%q: %s, want %s", in, got, want)
		}
	}
}
