package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"

	"github.com/cryguy/justdownload/internal/hub"
)

// treeCacheEntry is hf's TreeCacheEntry, in its JSON key order.
type treeCacheEntry struct {
	Size      int64   `json:"size"`
	BlobID    string  `json:"blob_id"`
	LFSSHA256 *string `json:"lfs_sha256,omitempty"`
	LFSSize   *int64  `json:"lfs_size,omitempty"`
	XetHash   *string `json:"xet_hash,omitempty"`
}

type treeCacheFile struct {
	FormatVersion int                       `json:"format_version"`
	Files         map[string]treeCacheEntry `json:"files"`
}

func treeCachePath(folder, commit string) string {
	return filepath.Join(folder, "trees", commit+".json")
}

// readTreeCache is hf's read_tree_cache: the listing hf saved for a commit.
func readTreeCache(folder, commit string) ([]hub.Entry, bool) {
	raw, err := os.ReadFile(treeCachePath(folder, commit))
	if err != nil {
		return nil, false
	}
	var f treeCacheFile
	if json.Unmarshal(raw, &f) != nil || f.FormatVersion != 1 || f.Files == nil {
		return nil, false
	}
	entries := make([]hub.Entry, 0, len(f.Files))
	for path, e := range f.Files {
		if e.XetHash != nil && !sha256Hex.MatchString(*e.XetHash) {
			return nil, false
		}
		entry := hub.Entry{Path: path, Size: e.Size, BlobID: e.BlobID, ETag: e.BlobID}
		if e.LFSSHA256 != nil {
			entry.LFS = true
			entry.LFSSHA256 = *e.LFSSHA256
			entry.ETag = *e.LFSSHA256
			if e.LFSSize != nil {
				entry.LFSSize = *e.LFSSize
			}
		}
		if e.XetHash != nil {
			entry.XetHash = *e.XetHash
		}
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return entries, true
}

// writeTreeCache is hf's write_tree_cache. Failures are ignored, as in hf.
func writeTreeCache(folder, commit string, entries []hub.Entry) {
	f := treeCacheFile{FormatVersion: 1, Files: map[string]treeCacheEntry{}}
	for _, e := range entries {
		if e.XetHash != "" && !sha256Hex.MatchString(e.XetHash) {
			return
		}
		te := treeCacheEntry{Size: e.Size, BlobID: e.BlobID}
		if e.LFS {
			sha, size := e.LFSSHA256, e.LFSSize
			te.LFSSHA256, te.LFSSize = &sha, &size
		}
		if e.XetHash != "" {
			xet := e.XetHash
			te.XetHash = &xet
		}
		f.Files[e.Path] = te
	}
	raw, err := json.Marshal(f)
	if err != nil {
		return
	}
	var pretty bytes.Buffer
	if json.Indent(&pretty, raw, "", " ") != nil {
		return
	}
	path := treeCachePath(folder, commit)
	if os.MkdirAll(filepath.Dir(path), 0o777) != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "*.tmp")
	if err != nil {
		return
	}
	_, err = tmp.Write(pretty.Bytes())
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
}
