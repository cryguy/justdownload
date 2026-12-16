package fetch

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
)

// stateVersion is bumped whenever stateFile changes shape; a state of
// another version is discarded with its partial.
const stateVersion = 1

// stateFile is the JSON next to a partial file, its only memory across runs:
// {"version":1,"size":N,"digest":"sha256:<hex>","done":[[start,end],...]},
// where each [start,end) is a finished, half-open byte range.
type stateFile struct {
	Version int        `json:"version"`
	Size    int64      `json:"size"`
	Digest  string     `json:"digest"`
	Done    [][2]int64 `json:"done"`
}

// digestName names a digest as the state file and error messages do.
func digestName(d Digest) string {
	switch d.Algo {
	case SHA256:
		return "sha256:" + strings.ToLower(d.Hex)
	case GitSHA1:
		return "gitsha1:" + strings.ToLower(d.Hex)
	}
	return ""
}

// loadState returns the finished ranges the state at path records for a file
// of this size and digest whose partial holds onDisk bytes, or false when the
// state is missing, unreadable, from another file, or names bytes past the
// partial's end.
func loadState(path string, size int64, dg Digest, onDisk int64) (ranges, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var st stateFile
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, false
	}
	if st.Version != stateVersion || st.Size != size || st.Digest != digestName(dg) {
		return nil, false
	}
	var done ranges
	var prev int64
	for _, r := range st.Done {
		if r[0] < prev || r[0] >= r[1] || r[1] > size {
			return nil, false
		}
		done = done.add(span{r[0], r[1]})
		prev = r[1]
	}
	if len(done) > 0 && done[len(done)-1].end > onDisk {
		return nil, false
	}
	return done, true
}

// writeState replaces the state at path through a synced temp file, so a
// crash leaves the old state or the new one, never a torn one.
func writeState(path string, size int64, dg Digest, done ranges) error {
	st := stateFile{Version: stateVersion, Size: size, Digest: digestName(dg), Done: make([][2]int64, 0, len(done))}
	for _, s := range done {
		st.Done = append(st.Done, [2]int64{s.start, s.end})
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func removeState(path string) error {
	for _, p := range []string{path, path + ".tmp"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
