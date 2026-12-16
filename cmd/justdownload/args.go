package main

import (
	"fmt"
	"strconv"
	"strings"
)

// options are hf download's arguments plus --connections.
type options struct {
	repoID      string
	filenames   []string
	repoType    string // "" when not given
	revision    *string
	include     []string // nil when not given
	exclude     []string // nil when not given
	cacheDir    *string
	localDir    *string
	force       bool
	dryRun      bool
	token       *string
	maxWorkers  int
	connections int
	format      format
	noTruncate  bool
	help        bool
}

const (
	defaultMaxWorkers  = 2
	defaultConnections = 16
)

// usageError is click's UsageError: printed under the usage line, exit 2.
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

func usagef(format string, args ...any) error {
	return &usageError{fmt.Sprintf(format, args...)}
}

var repoTypes = []string{"model", "dataset", "space", "kernel"}

// parseArgs parses args as hf's click command would: the global formatting
// flags first, then options and arguments in any order until "--".
func parseArgs(args []string) (*options, error) {
	args = append([]string(nil), args...)
	o := &options{maxWorkers: defaultMaxWorkers, connections: defaultConnections}
	var err error
	if o.format, args, err = consumeFormatFlags(args); err != nil {
		return nil, err
	}
	if o.noTruncate, args, err = consumeNoTruncate(args); err != nil {
		return nil, err
	}
	if len(args) == 0 {
		o.help = true
		return o, nil
	}

	var positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if arg == "-h" || arg == "--help" {
			o.help = true
			return o, nil
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positional = append(positional, arg)
			continue
		}
		name, value, hasValue := strings.Cut(arg, "=")
		takeValue := func() (string, error) {
			if hasValue {
				return value, nil
			}
			if i+1 >= len(args) {
				return "", usagef("Option '%s' requires an argument.", name)
			}
			i++
			return args[i], nil
		}
		noValue := func() error {
			if hasValue {
				return usagef("Option '%s' does not take a value.", name)
			}
			return nil
		}
		switch name {
		case "--type", "--repo-type":
			v, err := takeValue()
			if err != nil {
				return nil, err
			}
			if !contains(repoTypes, v) {
				return nil, usagef("Invalid value for '--type' / '--repo-type': '%s' is not one of 'model', 'dataset', 'space', 'kernel'.", v)
			}
			o.repoType = v
		case "--revision":
			v, err := takeValue()
			if err != nil {
				return nil, err
			}
			o.revision = &v
		case "--include":
			v, err := takeValue()
			if err != nil {
				return nil, err
			}
			o.include = append(o.include, v)
		case "--exclude":
			v, err := takeValue()
			if err != nil {
				return nil, err
			}
			o.exclude = append(o.exclude, v)
		case "--cache-dir":
			v, err := takeValue()
			if err != nil {
				return nil, err
			}
			o.cacheDir = &v
		case "--local-dir":
			v, err := takeValue()
			if err != nil {
				return nil, err
			}
			o.localDir = &v
		case "--token":
			v, err := takeValue()
			if err != nil {
				return nil, err
			}
			o.token = &v
		case "--max-workers", "--connections":
			v, err := takeValue()
			if err != nil {
				return nil, err
			}
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return nil, usagef("Invalid value for '%s': '%s' is not a valid integer.", name, v)
			}
			if name == "--max-workers" {
				o.maxWorkers = n
				continue
			}
			if n < 1 {
				return nil, usagef("Invalid value for '--connections': %d is not in the range x>=1.", n)
			}
			o.connections = n
		case "--force-download", "--no-force-download":
			if err := noValue(); err != nil {
				return nil, err
			}
			o.force = name == "--force-download"
		case "--dry-run", "--no-dry-run":
			if err := noValue(); err != nil {
				return nil, err
			}
			o.dryRun = name == "--dry-run"
		default:
			return nil, usagef("No such option '%s'.", name)
		}
	}
	if len(positional) == 0 {
		return nil, usagef("Missing argument 'REPO_ID'.")
	}
	o.repoID = positional[0]
	o.filenames = positional[1:]
	return o, nil
}

func consumeFormatFlags(args []string) (format, []string, error) {
	chosen := formatAuto
	flag := ""
	conflict := func(next string) error {
		if flag != "" {
			return usagef("'%s' and '%s' are mutually exclusive.", flag, next)
		}
		return nil
	}
	for i := 0; i < len(args); {
		arg := args[i]
		if arg == "--" {
			break
		}
		switch {
		case arg == "--format":
			if err := conflict("--format"); err != nil {
				return "", nil, err
			}
			if i+1 >= len(args) {
				return "", nil, usagef("Option '--format' requires a value.")
			}
			f, err := parseFormat(args[i+1])
			if err != nil {
				return "", nil, err
			}
			chosen, flag = f, "--format"
			args = append(args[:i], args[i+2:]...)
		case strings.HasPrefix(arg, "--format="):
			if err := conflict("--format"); err != nil {
				return "", nil, err
			}
			f, err := parseFormat(strings.TrimPrefix(arg, "--format="))
			if err != nil {
				return "", nil, err
			}
			chosen, flag = f, "--format"
			args = append(args[:i], args[i+1:]...)
		case arg == "--json":
			if err := conflict("--json"); err != nil {
				return "", nil, err
			}
			chosen, flag = formatJSON, "--json"
			args = append(args[:i], args[i+1:]...)
		case arg == "-q" || arg == "--quiet":
			if err := conflict(arg); err != nil {
				return "", nil, err
			}
			chosen, flag = formatQuiet, arg
			args = append(args[:i], args[i+1:]...)
		default:
			i++
		}
	}
	return chosen, args, nil
}

func parseFormat(v string) (format, error) {
	switch f := format(v); f {
	case formatAuto, formatHuman, formatAgent, formatJSON, formatQuiet:
		return f, nil
	}
	return "", usagef("Invalid value for '--format': '%s'. Valid values: auto, human, agent, json, quiet.", v)
}

func consumeNoTruncate(args []string) (bool, []string, error) {
	found := false
	for i := 0; i < len(args); {
		arg := args[i]
		if arg == "--" {
			break
		}
		if arg == "--no-truncate" {
			found = true
			args = append(args[:i], args[i+1:]...)
			continue
		}
		if strings.HasPrefix(arg, "--no-truncate=") {
			return false, nil, usagef("Option '--no-truncate' does not take a value.")
		}
		i++
	}
	return found, args, nil
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

const usageLine = "Usage: justdownload [OPTIONS] REPO_ID [FILENAMES]..."

const helpText = usageLine + `

  Download files from the Hub, keeping every byte already downloaded.

Arguments:
  REPO_ID         The ID of the repo (e.g. ` + "`username/repo-name`" + ` or
                  ` + "`spaces/username/repo-name`" + `).  [required]
  [FILENAMES]...  Files to download (e.g. ` + "`config.json`" + `,
                  ` + "`data/metadata.jsonl`" + `).

Options:
  --type, --repo-type [model|dataset|space|kernel]
                                  The type of repository (model, dataset,
                                  space, or kernel).  [default: (model)]
  --revision TEXT                 Git revision id which can be a branch name,
                                  a tag, or a commit hash.
  --include TEXT                  Glob patterns to include from files to
                                  download. eg: *.json
  --exclude TEXT                  Glob patterns to exclude from files to
                                  download.
  --cache-dir TEXT                Directory where to save files.
  --local-dir TEXT                If set, the downloaded file will be placed
                                  under this directory. Check out https://hugg
                                  ingface.co/docs/huggingface_hub/guides/downl
                                  oad#download-files-to-a-local-folder for
                                  more details.
  --force-download / --no-force-download
                                  If True, the files will be downloaded even
                                  if they are already cached.  [default: no-
                                  force-download]
  --dry-run / --no-dry-run        If True, perform a dry run without actually
                                  downloading the file.  [default: no-dry-run]
  --token TEXT                    A User Access Token generated from
                                  https://huggingface.co/settings/tokens.
  --max-workers INTEGER           Maximum number of files to download at
                                  once.  [default: 2]
  --connections INTEGER           Maximum number of connections per file.
                                  [default: 16]
  -h, --help                      Show this message and exit.

Formatting options:
  --format [auto|human|agent|json|quiet]
                                  Output format. Defaults to 'auto' which
                                  picks 'agent' or 'human' based on the
                                  terminal.
  --json                          JSON output. Equivalent to '--format json'.
  -q, --quiet                     Quiet output (one ID per line). Equivalent
                                  to '--format quiet'.
  --no-truncate                   Do not truncate scalar values in human
                                  tables (list/dict columns stay shortened).

Examples
  $ justdownload meta-llama/Llama-3.2-1B-Instruct
  $ justdownload meta-llama/Llama-3.2-1B-Instruct config.json tokenizer.json
  $ justdownload meta-llama/Llama-3.2-1B-Instruct --include "*.safetensors"
  --exclude "*.bin"
  $ justdownload meta-llama/Llama-3.2-1B-Instruct --local-dir ./models/llama
  $ justdownload HuggingFaceM4/FineVision art/ --repo-type dataset
  $ justdownload hf://datasets/HuggingFaceH4/ultrachat_200k
`
