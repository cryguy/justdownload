package main

import (
	"encoding/json"
	"os"
	"testing"
)

// python_goldens.json comes from huggingface_hub 2.7.0 itself:
// filter_repo_objects for each pattern and path, and _format_size.
type pythonGoldens struct {
	Fnmatch []struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
		Match   bool   `json:"match"`
	} `json:"fnmatch"`
	Sizes []struct {
		N int64  `json:"n"`
		S string `json:"s"`
	} `json:"sizes"`
}

func loadGoldens(t *testing.T) pythonGoldens {
	t.Helper()
	raw, err := os.ReadFile("testdata/python_goldens.json")
	if err != nil {
		t.Fatal(err)
	}
	var g pythonGoldens
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestFilterFilesMatchesPython(t *testing.T) {
	g := loadGoldens(t)
	if len(g.Fnmatch) == 0 {
		t.Fatal("no golden cases")
	}
	for _, c := range g.Fnmatch {
		got := len(filterFiles([]string{c.Path}, []string{c.Pattern}, nil)) == 1
		if got != c.Match {
			t.Errorf("pattern %q path %q: got %v, Python says %v", c.Pattern, c.Path, got, c.Match)
		}
	}
}

func TestFilterFilesAllowAndIgnore(t *testing.T) {
	paths := []string{"a.json", "b.bin", "c.json", ".hidden.json"}
	got := filterFiles(paths, []string{"*.json"}, []string{".*"})
	want := []string{"a.json", "c.json"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := filterFiles(paths, nil, nil); len(got) != len(paths) {
		t.Fatalf("no patterns kept %v", got)
	}
	if got := filterFiles(paths, []string{}, nil); len(got) != 0 {
		t.Fatalf("an empty allow list must keep nothing, as in hf: %v", got)
	}
}

func TestFormatSizeMatchesPython(t *testing.T) {
	for _, c := range loadGoldens(t).Sizes {
		if got := formatSize(c.N); got != c.S {
			t.Errorf("formatSize(%d) = %q, Python says %q", c.N, got, c.S)
		}
	}
}

func TestParseHFURI(t *testing.T) {
	rev := func(s string) *string { return &s }
	cases := []struct {
		in       string
		typ, id  string
		revision *string
		path     string
		err      string
	}{
		{in: "hf://org/model", typ: "model", id: "org/model"},
		{in: "hf://datasets/org/ds/data/train.json", typ: "dataset", id: "org/ds", path: "data/train.json"},
		{in: "hf://datasets/org/ds@v1.0/data/", typ: "dataset", id: "org/ds", revision: rev("v1.0"), path: "data"},
		{in: "hf://datasets/org/ds@refs/pr/3/train.json", typ: "dataset", id: "org/ds", revision: rev("refs/pr/3"), path: "train.json"},
		{in: "hf://org/model/dir/file@1.txt", typ: "model", id: "org/model", path: "dir/file@1.txt"},
		{in: "hf://spaces/org/app@main", typ: "space", id: "org/app", revision: rev("main")},
		{in: "hf://", err: "Invalid HF URI: hf://. Empty body after 'hf://'."},
		{in: "hf://dataset/org/ds", err: "Invalid HF URI: hf://dataset/org/ds. Type prefix must be plural, got 'dataset/'. Did you mean 'datasets/'?"},
		{in: "hf://org", err: "Invalid HF URI: hf://org. Repository id must be 'namespace/name', got 'org'. "},
		{in: "hf://org/m@", err: "Invalid HF URI: hf://org/m@. Empty revision after '@'."},
	}
	for _, c := range cases {
		u, err := parseHFURI(c.in)
		if c.err != "" {
			if err == nil || err.Error() != c.err {
				t.Errorf("%s: err %v, want %q", c.in, err, c.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.in, err)
			continue
		}
		if u.repoType != c.typ || u.repoID != c.id || u.path != c.path || (u.revision == nil) != (c.revision == nil) || (u.revision != nil && *u.revision != *c.revision) {
			t.Errorf("%s: got %+v", c.in, u)
		}
	}
}
