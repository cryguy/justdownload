// Command justdownload is hf download that keeps every byte it already got:
// the same arguments, output and cache, with each file fetched over many
// connections and resumed where it stopped.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/cryguy/justdownload/internal/fetch"
	"github.com/cryguy/justdownload/internal/hfcache"
	"github.com/cryguy/justdownload/internal/hub"
)

// version is set by scripts/build.sh.
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), terminationSignals...)
	defer stop()
	home, _ := os.UserHomeDir()
	stdoutTTY, stdoutWidth := terminal(os.Stdout)
	stderrTTY, stderrWidth := terminal(os.Stderr)
	os.Exit(run(ctx, os.Args[1:], &system{
		stdout:      os.Stdout,
		stderr:      os.Stderr,
		getenv:      os.Getenv,
		home:        home,
		stdoutTTY:   stdoutTTY,
		stderrTTY:   stderrTTY,
		width:       func() int { return columns(os.Getenv, stdoutWidth) },
		stderrWidth: func() int { return columns(os.Getenv, stderrWidth) },
		http:        &http.Client{},
		now:         time.Now,
		sleep:       sleepCtx,
	}))
}

// system is everything run takes from the process, so tests can fake it.
type system struct {
	stdout, stderr       io.Writer
	getenv               func(string) string
	home                 string
	stdoutTTY, stderrTTY bool
	// width is the table width hf would use; stderrWidth bounds progress lines.
	width, stderrWidth func() int
	http               *http.Client
	now                func() time.Time
	sleep              func(context.Context, time.Duration) error
	// observe, if set, sees every file's progress reports.
	observe func(name string, p fetch.Progress)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func newline() string {
	if runtime.GOOS == "windows" {
		return "\r\n"
	}
	return "\n"
}

// run is the whole command; it returns the exit code.
func run(ctx context.Context, args []string, sys *system) int {
	nl := newline()
	o, err := parseArgs(args)
	if err != nil {
		var ue *usageError
		if errors.As(err, &ue) {
			io.WriteString(sys.stderr, strings.ReplaceAll(usageLine+"\nTry 'justdownload --help' for help.\n\nError: "+ue.msg+"\n", "\n", nl))
			return 2
		}
		fmt.Fprintf(sys.stderr, "Error: %v%s", err, nl)
		return 1
	}
	if o.help {
		io.WriteString(sys.stdout, strings.ReplaceAll(helpText, "\n", nl))
		return 0
	}

	env := hub.LoadEnv(sys.getenv, sys.home)
	mode := o.format
	if mode == formatAuto {
		mode = formatHuman
		if detectAgent(ctx, sys.getenv, env.Home, env.Endpoint, env.Offline, sys.http, sys.now()) {
			mode = formatAgent
		}
	}
	p := &printer{
		mode:       mode,
		color:      mode == formatHuman && sys.getenv("NO_COLOR") == "",
		stdout:     sys.stdout,
		stderr:     sys.stderr,
		newline:    nl,
		noTruncate: o.noTruncate,
		width:      sys.width,
		unicodeOK:  unicodeStdout(sys),
	}
	progress := mode == formatHuman
	switch env.DisableProgressBars {
	case hub.True:
		progress = false
	case hub.False:
		progress = true
	}
	b := &board{enabled: progress, w: sys.stderr, tty: sys.stderrTTY, width: sys.stderrWidth, now: sys.now, newline: nl, observe: sys.observe}

	result, infos, err := download(ctx, o, env, p, b, sys)
	if err != nil {
		if ctx.Err() != nil {
			io.WriteString(sys.stderr, nl+"Aborted!"+nl)
			return 1
		}
		p.error(cliMessage(err))
		return 1
	}
	if o.dryRun {
		printDryRun(p, infos)
		return 0
	}
	p.result("Downloaded", []string{"path"}, []string{result})
	return 0
}

var repoIDPattern = regexp.MustCompile(`^(?:\b[\w\-.]{1,96}\b/)?\b[\w\-.]{1,96}\b$`)

// validateRepoID is hf's validate_repo_id.
func validateRepoID(id string) error {
	if strings.Count(id, "/") > 1 {
		return &valueError{fmt.Sprintf("Repo id must be in the form 'repo_name' or 'namespace/repo_name': '%s'. Use `repo_type` argument if needed.", id)}
	}
	if !repoIDPattern.MatchString(id) {
		return &valueError{fmt.Sprintf("Repo id must use alphanumeric chars, '-', '_' or '.'. The name cannot start or end with '-' or '.' and the maximum length is 96: '%s'.", id)}
	}
	if strings.Contains(id, "--") || strings.Contains(id, "..") {
		return &valueError{fmt.Sprintf("Cannot have -- or .. in repo_id: '%s'.", id)}
	}
	if strings.HasSuffix(id, ".git") {
		return &valueError{fmt.Sprintf("Repo_id cannot end by '.git': '%s'.", id)}
	}
	return nil
}

// download is hf download's body: it returns the path to print, or the
// dry-run rows.
func download(ctx context.Context, o *options, env hub.Env, p *printer, b *board, sys *system) (string, []dryRunInfo, error) {
	if o.localDir != nil && o.cacheDir != nil {
		return "", nil, &cliError{"Cannot use both `--local-dir` and `--cache-dir` at the same time. Use `--cache-dir` (or set the HF_HOME environment variable) for shared caching, or `--local-dir` for a one-off download to a specific directory."}
	}
	repoID, repoType, revision := o.repoID, o.repoType, o.revision
	filenames := o.filenames
	if strings.HasPrefix(repoID, "hf://") {
		if repoType != "" {
			return "", nil, &cliError{fmt.Sprintf("'--repo-type' cannot be used with an 'hf://' URI ('%s').", repoID)}
		}
		if revision != nil {
			return "", nil, &cliError{fmt.Sprintf("'--revision' cannot be used with an 'hf://' URI ('%s').", repoID)}
		}
		uri, err := parseHFURI(repoID)
		if err != nil {
			return "", nil, err
		}
		if uri.bucket {
			return "", nil, &cliError{"Buckets are not supported by `hf download`. Use `hf sync` instead."}
		}
		path := uri.path
		if path != "" && strings.HasSuffix(repoID, "/") {
			path += "/"
		}
		if path != "" {
			if len(filenames) > 0 {
				return "", nil, &cliError{fmt.Sprintf("Cannot combine a file path in the hf:// URI ('%s') with positional filenames %s.", path, pyRepr(filenames))}
			}
			filenames = []string{path}
		}
		repoID, repoType, revision = uri.repoID, uri.repoType, uri.revision
	}
	if repoType == "" {
		repoType = "model"
	}
	rev := "main"
	if revision != nil {
		rev = *revision
	}

	var subfolders, regular []string
	for _, f := range filenames {
		if strings.HasSuffix(f, "/") {
			subfolders = append(subfolders, f)
			continue
		}
		regular = append(regular, f)
	}
	if len(subfolders) > 0 {
		if len(o.include) > 0 {
			return "", nil, &cliError{fmt.Sprintf("Cannot combine subfolder argument ('%s') with `--include`. Please use `--include \"%s*\"` instead.", subfolders[0], subfolders[0])}
		}
		if len(o.exclude) > 0 {
			return "", nil, &cliError{fmt.Sprintf("Cannot combine subfolder argument ('%s') with `--exclude`. Please use `--include \"%s*\"` with `--exclude` instead.", subfolders[0], subfolders[0])}
		}
	}
	if len(regular) > 0 {
		if len(o.include) > 0 {
			p.warning("Ignoring `--include` since filenames have been explicitly set.")
		}
		if len(o.exclude) > 0 {
			p.warning("Ignoring `--exclude` since filenames have been explicitly set.")
		}
	}

	token := ""
	switch {
	case o.token != nil:
		p.warning("`--token <value>` leaves your token in your shell history and in process listings. Run `hf auth login` once, or export `HF_TOKEN`, and drop the flag.")
		token = *o.token
	case !env.DisableImplicitToken:
		token = env.Token(sys.getenv, os.ReadFile)
	}

	if err := validateRepoID(repoID); err != nil {
		return "", nil, err
	}
	cacheDir := env.HubCache
	if o.cacheDir != nil {
		cacheDir = *o.cacheDir
	}
	cacheDir = resolvePath(cacheDir, sys.home)
	localDir := ""
	if o.localDir != nil {
		localDir = resolvePath(*o.localDir, sys.home)
	}

	d := &downloader{
		o:        o,
		env:      env,
		hub:      &hub.Client{Endpoint: env.Endpoint, Token: token, UserAgent: "justdownload/" + version, HTTP: sys.http},
		http:     sys.http,
		p:        p,
		board:    b,
		cacheDir: cacheDir,
		localDir: localDir,
		repoType: repoType,
		repoID:   repoID,
		sleep:    sys.sleep,
		now:      sys.now,
	}
	var warnOnce sync.Once
	d.linker = &hfcache.Linker{
		DisableSymlinks: env.DisableSymlinks,
		OnNoSymlinks: func(dir string) {
			if env.DisableSymlinksWarning {
				return
			}
			warnOnce.Do(func() { p.log(hfcache.SymlinkWarning(dir)) })
		},
	}
	b.start()
	defer b.close()

	if len(regular) == 1 && len(subfolders) == 0 {
		var path string
		var info *dryRunInfo
		var err error
		if localDir != "" {
			path, info, err = d.fileToLocalDir(ctx, rev, regular[0])
		} else {
			repo, rerr := hfcache.NewRepo(cacheDir, repoType, repoID)
			if rerr != nil {
				return "", nil, &valueError{rerr.Error()}
			}
			path, info, err = d.fileToCache(ctx, repo, rev, regular[0])
		}
		if err != nil || info == nil {
			return path, nil, err
		}
		return "", []dryRunInfo{*info}, nil
	}
	var allow, ignore []string
	if len(regular) == 0 && len(subfolders) == 0 {
		allow, ignore = o.include, o.exclude
	} else {
		allow = append(allow, regular...)
		for _, s := range subfolders {
			allow = append(allow, strings.TrimRight(s, "/")+"/**")
		}
	}
	return d.snapshot(ctx, rev, allow, ignore)
}

// resolvePath is Path(p).expanduser().resolve(): absolute, with the
// symlinks of the part that exists resolved.
func resolvePath(p, home string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		p = filepath.Join(home, p[1:])
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	existing, rest := abs, ""
	for {
		if real, err := filepath.EvalSymlinks(existing); err == nil {
			return filepath.Join(real, rest)
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return abs
		}
		rest = filepath.Join(filepath.Base(existing), rest)
		existing = parent
	}
}

func printDryRun(p *printer, infos []dryRunInfo) {
	will := 0
	var total int64
	known := true
	for _, i := range infos {
		if !i.willDownload {
			continue
		}
		will++
		if i.size < 0 {
			known = false
			continue
		}
		total += i.size
	}
	totalText := "an unknown size"
	if known {
		totalText = formatSize(total)
	}
	p.text(fmt.Sprintf("[dry-run] Will download %d files (out of %d) totalling %s.", will, len(infos), totalText))
	sorted := sortedDryRun(infos)
	rows := make([][]cell, len(sorted))
	raw := make([]map[string]any, len(sorted))
	for i, info := range sorted {
		size := "-"
		if info.willDownload && info.size >= 0 {
			size = formatSize(info.size)
		}
		rows[i] = []cell{{s: info.filename}, {s: size}}
		raw[i] = map[string]any{"file": info.filename, "size": size}
	}
	p.table([]string{"file", "size"}, rows, raw)
}

// unicodeStdout reports whether Python would encode "✓" on stdout: on
// Windows a redirected stdout uses the ANSI code page unless told otherwise.
func unicodeStdout(sys *system) bool {
	if runtime.GOOS != "windows" || sys.stdoutTTY {
		return true
	}
	if sys.getenv("PYTHONUTF8") == "1" {
		return true
	}
	enc := strings.ToLower(sys.getenv("PYTHONIOENCODING"))
	return strings.HasPrefix(enc, "utf")
}
