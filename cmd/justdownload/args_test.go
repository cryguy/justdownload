package main

import (
	"reflect"
	"testing"
)

func TestParseArgs(t *testing.T) {
	o, err := parseArgs([]string{"org/m", "a.json", "--include", "*.json", "--include=*.txt", "--revision", "v1", "b.json", "--dry-run", "--format", "json", "--max-workers", "4", "--connections=8", "--no-truncate"})
	if err != nil {
		t.Fatal(err)
	}
	if o.repoID != "org/m" || !reflect.DeepEqual(o.filenames, []string{"a.json", "b.json"}) {
		t.Errorf("positionals: %q %q", o.repoID, o.filenames)
	}
	if !reflect.DeepEqual(o.include, []string{"*.json", "*.txt"}) || o.exclude != nil {
		t.Errorf("include %q exclude %q", o.include, o.exclude)
	}
	if o.revision == nil || *o.revision != "v1" || !o.dryRun || o.format != formatJSON || o.maxWorkers != 4 || o.connections != 8 || !o.noTruncate {
		t.Errorf("options: %+v", o)
	}

	o, err = parseArgs([]string{"org/m", "--", "--not-an-option"})
	if err != nil || !reflect.DeepEqual(o.filenames, []string{"--not-an-option"}) {
		t.Errorf("after --: %v %q", err, o.filenames)
	}

	o, err = parseArgs([]string{"org/m"})
	if err != nil || o.maxWorkers != defaultMaxWorkers || o.connections != defaultConnections || o.format != formatAuto {
		t.Errorf("defaults: %v %+v", err, o)
	}
	for _, args := range [][]string{nil, {"--format", "human"}, {"org/m", "-h"}, {"--help"}} {
		o, err := parseArgs(args)
		if err != nil || !o.help {
			t.Errorf("%q should show help: %v", args, err)
		}
	}
}

func TestParseArgsErrors(t *testing.T) {
	cases := []struct {
		args []string
		msg  string
	}{
		{[]string{"x/y", "--type", "foo"}, "Invalid value for '--type' / '--repo-type': 'foo' is not one of 'model', 'dataset', 'space', 'kernel'."},
		{[]string{"x/y", "--bogus"}, "No such option '--bogus'."},
		{[]string{"x/y", "--max-workers", "abc"}, "Invalid value for '--max-workers': 'abc' is not a valid integer."},
		{[]string{"x/y", "--revision"}, "Option '--revision' requires an argument."},
		{[]string{"x/y", "--dry-run=yes"}, "Option '--dry-run' does not take a value."},
		{[]string{"--dry-run"}, "Missing argument 'REPO_ID'."},
		{[]string{"x/y", "--json", "-q"}, "'--json' and '-q' are mutually exclusive."},
		{[]string{"x/y", "--format", "xml"}, "Invalid value for '--format': 'xml'. Valid values: auto, human, agent, json, quiet."},
		{[]string{"x/y", "--format"}, "Option '--format' requires a value."},
		{[]string{"x/y", "--connections", "0"}, "Invalid value for '--connections': 0 is not in the range x>=1."},
	}
	for _, c := range cases {
		_, err := parseArgs(c.args)
		ue, ok := err.(*usageError)
		if !ok || ue.msg != c.msg {
			t.Errorf("%q: got %v, want %q", c.args, err, c.msg)
		}
	}
}

func TestValidateRepoID(t *testing.T) {
	for _, ok := range []string{"foo", "foo/bar", "123", "Foo-BAR_foo.bar123"} {
		if err := validateRepoID(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	bad := map[string]string{
		"datasets/foo/bar": "Invalid value. Repo id must be in the form 'repo_name' or 'namespace/repo_name': 'datasets/foo/bar'. Use `repo_type` argument if needed.",
		".repo_id":         "Invalid value. Repo id must use alphanumeric chars, '-', '_' or '.'. The name cannot start or end with '-' or '.' and the maximum length is 96: '.repo_id'.",
		"foo--bar":         "Invalid value. Cannot have -- or .. in repo_id: 'foo--bar'.",
		"foo.git":          "Invalid value. Repo_id cannot end by '.git': 'foo.git'.",
	}
	for id, msg := range bad {
		if err := validateRepoID(id); err == nil || err.Error() != msg {
			t.Errorf("%q: got %v, want %q", id, err, msg)
		}
	}
}
