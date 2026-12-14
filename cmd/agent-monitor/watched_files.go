package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"
)

type claudeFileEdit struct {
	path   string
	failed bool
}

type watchedFilesEntry struct {
	mu      sync.Mutex
	fi      os.FileInfo
	head    [sha256.Size]byte
	headLen int
	mark    [sha256.Size]byte
	markOff int64
	off     int64
	lastUse time.Time
	edits   map[string]claudeFileEdit
	pending map[string]bool
	ix      *wIndex
	parser  *wParser
	paths   []string
}

var watchedFilesCache = struct {
	mu sync.Mutex
	m  map[string]*watchedFilesEntry
}{m: map[string]*watchedFilesEntry{}}

var (
	bNameEdit         = []byte(`"name":"Edit"`)
	bNameWrite        = []byte(`"name":"Write"`)
	bNameMultiEdit    = []byte(`"name":"MultiEdit"`)
	bNameNotebookEdit = []byte(`"name":"NotebookEdit"`)
)

func watchedFilesEntryFor(path string) *watchedFilesEntry {
	watchedFilesCache.mu.Lock()
	defer watchedFilesCache.mu.Unlock()
	e := watchedFilesCache.m[path]
	if e == nil {
		if len(watchedFilesCache.m) >= watchedCacheMax {
			var oldK string
			var old time.Time
			for k, v := range watchedFilesCache.m {
				if oldK == "" || v.lastUse.Before(old) {
					oldK, old = k, v.lastUse
				}
			}
			delete(watchedFilesCache.m, oldK)
		}
		e = &watchedFilesEntry{}
		watchedFilesCache.m[path] = e
	}
	e.lastUse = time.Now()
	return e
}

// watchedSessionFiles lists every file the session's completed edits touched, incrementally cached by file offset.
func watchedSessionFiles(ref watchedRef) ([]string, error) {
	e := watchedFilesEntryFor(ref.Path)
	e.mu.Lock()
	defer e.mu.Unlock()
	f, err := os.Open(ref.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	head := make([]byte, min(st.Size(), watchedHeadLen))
	if _, err := io.ReadFull(io.NewSectionReader(f, 0, int64(len(head))), head); err != nil {
		return nil, err
	}
	rewritten := e.fi != nil && (st.ModTime().Before(e.fi.ModTime()) || len(head) < e.headLen ||
		sha256.Sum256(head[:e.headLen]) != e.head)
	if !rewritten && e.markOff > 0 && st.Size() >= e.markOff {
		if h, err := hashBefore(f, e.markOff); err != nil || h != e.mark {
			rewritten = true
		}
	}
	if e.fi == nil || !os.SameFile(e.fi, st) || st.Size() < e.off || rewritten {
		e.off, e.markOff = 0, 0
		e.edits = map[string]claudeFileEdit{}
		e.pending = map[string]bool{}
		e.ix, e.parser, e.paths = nil, nil, nil
	}
	e.fi, e.head, e.headLen = st, sha256.Sum256(head), len(head)
	if e.off == st.Size() && e.paths != nil {
		return append([]string(nil), e.paths...), nil
	}
	if ref.Tool == ToolClaude {
		end, err := forEachLine(f, e.off, st.Size(), func(_ int64, line []byte) {
			e.claudeFileLine(line)
		})
		if err != nil {
			return nil, err
		}
		e.off = end
		seen := map[string]bool{}
		paths := []string{}
		for _, ed := range e.edits {
			if !ed.failed && ed.path != "" && !seen[ed.path] {
				seen[ed.path] = true
				paths = append(paths, ed.path)
			}
		}
		sort.Strings(paths)
		e.paths = paths
	} else {
		if e.ix == nil {
			e.ix = &wIndex{}
		}
		if err := e.ix.scan(f, ref.Tool, st.Size()); err != nil {
			return nil, err
		}
		if e.parser == nil {
			e.parser = &wParser{tool: ref.Tool, thread: ref.ID, ix: e.ix, pending: map[string]*wItem{},
				cwd: ref.Cwd, model: ref.Model, dup: map[string]int64{}, bgByID: map[string]*wItem{}}
		}
		if err := e.parser.advance(f, e.ix.off); err != nil {
			return nil, err
		}
		e.off = e.ix.off
		out := &WatchedItems{}
		e.parser.collect(out, -1, 0, -1)
		e.paths = editedPaths(out.Items)
	}
	if h, err := hashBefore(f, e.off); err == nil {
		e.mark, e.markOff = h, e.off
	}
	return append([]string(nil), e.paths...), nil
}

func (e *watchedFilesEntry) claudeFileLine(line []byte) {
	if len(line) == 0 {
		return
	}
	switch claudeRecordKind(line) {
	case claudeKindAsst:
		if !bytes.Contains(line, bToolUseType) {
			return
		}
		if !bytes.Contains(line, bNameEdit) && !bytes.Contains(line, bNameWrite) &&
			!bytes.Contains(line, bNameMultiEdit) && !bytes.Contains(line, bNameNotebookEdit) {
			return
		}
		var j wClaudeLine
		if json.Unmarshal(line, &j) != nil || j.IsSidechain || j.Type != "assistant" || j.Message == nil {
			return
		}
		var parts []wClaudePart
		if len(j.Message.Content) == 0 || j.Message.Content[0] != '[' || json.Unmarshal(j.Message.Content, &parts) != nil {
			return
		}
		for _, p := range parts {
			if p.Type != "tool_use" || p.ID == "" {
				continue
			}
			switch p.Name {
			case "Edit", "Write", "MultiEdit", "NotebookEdit":
				if path := claudeStr(p.Input, "file_path", "notebook_path"); path != "" {
					e.edits[p.ID] = claudeFileEdit{path: path}
					e.pending[p.ID] = true
				}
			}
		}
	case claudeKindUser:
		if len(e.pending) == 0 || !bytes.Contains(line, bToolResult) || !e.hasPendingResult(line) {
			return
		}
		var j wClaudeLine
		if json.Unmarshal(line, &j) != nil || j.IsSidechain || j.IsMeta || j.IsCompactSummary || j.Type != "user" || j.Message == nil {
			return
		}
		var parts []wClaudePart
		if len(j.Message.Content) == 0 || j.Message.Content[0] != '[' || json.Unmarshal(j.Message.Content, &parts) != nil {
			return
		}
		for _, p := range parts {
			if p.Type != "tool_result" || !e.pending[p.ToolUseID] {
				continue
			}
			ed := e.edits[p.ToolUseID]
			ed.failed = p.IsError
			e.edits[p.ToolUseID] = ed
			delete(e.pending, p.ToolUseID)
		}
	}
}

func (e *watchedFilesEntry) hasPendingResult(line []byte) bool {
	for rest := line; ; {
		i := bytes.Index(rest, bToolUseIDKey)
		if i < 0 {
			return false
		}
		rest = rest[i+len(bToolUseIDKey):]
		if j := bytes.IndexByte(rest, '"'); j > 0 && e.pending[string(rest[:j])] {
			return true
		}
	}
}

func editedPaths(items []*OItem) []string {
	seen := map[string]bool{}
	paths := []string{}
	for _, it := range items {
		if it.Kind != "fileChange" || it.Status == "declined" || it.Status == "failed" {
			continue
		}
		for _, f := range it.Files {
			if f.Path != "" && !seen[f.Path] {
				seen[f.Path] = true
				paths = append(paths, f.Path)
			}
		}
	}
	sort.Strings(paths)
	return paths
}

func serveWatchedFiles(w http.ResponseWriter, id string) {
	ref := resolveWatched(id)
	if !ref.Resolved || ref.Path == "" {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "no transcript for session"})
		return
	}
	var paths []string
	var err error
	switch {
	case ref.Tool == ToolClaude || ref.Tool == ToolCodex:
		paths, err = watchedSessionFiles(ref)
	case ref.Tool == ToolCursor:
		var items []*OItem
		items, _, err = cursorRefItems(ref)
		paths = editedPaths(items)
	case ref.Tool == ToolOpencode:
		var items []*OItem
		items, _, err = opencodeItemsFor(ref.ID, ref.Path)
		paths = editedPaths(items)
	default:
		writeJSONStatus(w, http.StatusNotImplemented, map[string]any{"error": "edited files are not read for " + string(ref.Tool) + " yet"})
		return
	}
	if errors.Is(err, fs.ErrNotExist) {
		paths, err = []string{}, nil
	}
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{"paths": paths})
}
