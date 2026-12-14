package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// worktreeHash names a work tree file's content, so a later hunk revert can refuse a file that changed since.
func worktreeHash(root, rel string) string {
	fp := filepath.Join(root, rel)
	st, err := os.Lstat(fp)
	if err != nil || !st.Mode().IsRegular() || st.Size() > worktreeHashMax {
		return ""
	}
	f, err := os.Open(fp)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, worktreeHashMax+1)); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

const worktreeHashMax = 8 << 20

type gitIndexEntry struct {
	mode  string
	oid   string
	stage string
	path  string
}

func allowedGitFileMode(mode string) bool {
	return mode == "100644" || mode == "100755" || mode == "120000"
}

func cleanRepoRel(root, rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	if rel == "" || filepath.IsAbs(rel) || strings.HasPrefix(rel, "-") || strings.ContainsRune(rel, 0) {
		return "", orchBadRequest("path must be relative to the repository")
	}
	clean := filepath.Clean(rel)
	if !filepath.IsLocal(clean) || clean == "." {
		return "", orchBadRequest("path is outside the repository")
	}
	r, ok := relInside(root, filepath.Join(root, clean))
	if !ok || r == "." || r == ".git" || strings.HasPrefix(r, ".git/") {
		return "", orchBadRequest("path is outside the repository")
	}
	return filepath.ToSlash(r), nil
}

func parseGitIndexEntries(raw []byte) []gitIndexEntry {
	var out []gitIndexEntry
	for _, rec := range bytes.Split(raw, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		meta, pathPart, ok := bytes.Cut(rec, []byte{'\t'})
		if !ok {
			continue
		}
		fields := strings.Fields(string(meta))
		if len(fields) < 3 {
			continue
		}
		out = append(out, gitIndexEntry{
			mode:  fields[0],
			oid:   fields[1],
			stage: fields[2],
			path:  string(pathPart),
		})
	}
	return out
}

func gitIndexEntriesForPaths(ctx context.Context, root string, paths []string) (map[string][]gitIndexEntry, error) {
	byPath := make(map[string][]gitIndexEntry, len(paths))
	if len(paths) == 0 {
		return byPath, nil
	}
	gr := gitRun{ctx: ctx, dir: root, env: literalEnv}
	const chunk = 256
	for start := 0; start < len(paths); start += chunk {
		end := min(start+chunk, len(paths))
		args := make([]string, 0, 3+(end-start))
		args = append(args, "ls-files", "-s", "-z", "--")
		args = append(args, paths[start:end]...)
		out, _, err := gr.run(args...)
		if err != nil {
			return nil, err
		}
		for _, e := range parseGitIndexEntries([]byte(out)) {
			byPath[e.path] = append(byPath[e.path], e)
		}
	}
	return byPath, nil
}

func fileStateFingerprintWithIndex(root, p string, indexEntries []gitIndexEntry) string {
	h := sha256.New()
	_, _ = io.WriteString(h, "path:")
	_, _ = io.WriteString(h, p)
	_, _ = h.Write([]byte{0})
	if len(indexEntries) == 0 {
		_, _ = io.WriteString(h, "index:none")
		_, _ = h.Write([]byte{0})
	} else {
		for _, e := range indexEntries {
			_, _ = io.WriteString(h, "index:")
			_, _ = io.WriteString(h, e.mode)
			_, _ = io.WriteString(h, " ")
			_, _ = io.WriteString(h, e.oid)
			_, _ = io.WriteString(h, " ")
			_, _ = io.WriteString(h, e.stage)
			_, _ = h.Write([]byte{0})
		}
	}
	full := filepath.Join(root, filepath.FromSlash(p))
	st, err := os.Lstat(full)
	if err != nil {
		if os.IsNotExist(err) {
			_, _ = io.WriteString(h, "wt:missing")
			_, _ = h.Write([]byte{0})
			return hex.EncodeToString(h.Sum(nil))
		}
		return ""
	}
	switch {
	case st.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(full)
		if err != nil {
			return ""
		}
		_, _ = io.WriteString(h, "wt:symlink:")
		_, _ = io.WriteString(h, strconv.FormatUint(uint64(st.Mode().Perm()), 8))
		_, _ = io.WriteString(h, ":")
		_, _ = io.WriteString(h, target)
		_, _ = h.Write([]byte{0})
	case st.Mode().IsRegular():
		f, err := os.Open(full)
		if err != nil {
			return ""
		}
		defer f.Close()
		_, _ = io.WriteString(h, "wt:file:")
		_, _ = io.WriteString(h, strconv.FormatUint(uint64(st.Mode().Perm()), 8))
		_, _ = io.WriteString(h, ":")
		_, _ = io.WriteString(h, strconv.FormatInt(st.Size(), 10))
		_, _ = h.Write([]byte{0})
		if _, err := io.Copy(h, f); err != nil {
			return ""
		}
		_, _ = h.Write([]byte{0})
	case st.IsDir():
		_, _ = io.WriteString(h, "wt:dir:")
		_, _ = io.WriteString(h, strconv.FormatUint(uint64(st.Mode().Perm()), 8))
		_, _ = h.Write([]byte{0})
	default:
		_, _ = io.WriteString(h, "wt:other:")
		_, _ = io.WriteString(h, strconv.FormatUint(uint64(st.Mode()), 8))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// fileStateFingerprint hashes both git index entries and worktree file state for rel.
func fileStateFingerprint(root, rel string) string {
	p, err := cleanRepoRel(root, rel)
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), orchGitTimeout)
	defer cancel()
	byPath, err := gitIndexEntriesForPaths(ctx, root, []string{p})
	if err != nil {
		return ""
	}
	return fileStateFingerprintWithIndex(root, p, byPath[p])
}

// addWorktreeHashes sets Fingerprint on all diff files and Hash on modified text worktree files.
func addWorktreeHashes(root, to string, files []orchDiffFile) {
	if len(files) == 0 {
		return
	}
	norm := make([]string, len(files))
	seen := make(map[string]struct{}, len(files))
	var paths []string
	for i := range files {
		if to == "worktree" && files[i].Status == "modified" && !files[i].Binary {
			files[i].Hash = worktreeHash(root, files[i].Path)
		}
		p, err := cleanRepoRel(root, files[i].Path)
		if err != nil {
			continue
		}
		norm[i] = p
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), orchGitTimeout)
	defer cancel()
	byPath, err := gitIndexEntriesForPaths(ctx, root, paths)
	if err != nil {
		return
	}
	for i := range files {
		if norm[i] != "" {
			files[i].Fingerprint = fileStateFingerprintWithIndex(root, norm[i], byPath[norm[i]])
		}
	}
}

// revertHunk removes one hunk of a head-to-worktree style diff from the work tree file, and nothing else.
func revertHunk(root, rel, hunk, hash string) error {
	if rel == "" || filepath.IsAbs(rel) {
		return orchBadRequest("path must be relative to the repository")
	}
	if r, ok := relInside(root, filepath.Join(root, rel)); !ok || r == "." {
		return orchBadRequest("path is outside the repository")
	}
	if !strings.HasPrefix(hunk, "@@ -") {
		return orchBadRequest("hunk must start with its @@ header")
	}
	if !strings.HasSuffix(hunk, "\n") {
		hunk += "\n"
	}
	for i, ln := range strings.Split(strings.TrimSuffix(hunk, "\n"), "\n") {
		if i > 0 && ln != "" && !strings.ContainsRune(" +-\\", rune(ln[0])) {
			return orchBadRequest("hunk has a line that is not part of a diff")
		}
	}
	if hash == "" || worktreeHash(root, rel) != hash {
		return orchConflict("the file changed since the diff was read; reload the diff")
	}
	p := filepath.ToSlash(rel)
	patch := []byte("diff --git a/" + p + " b/" + p + "\n--- a/" + p + "\n+++ b/" + p + "\n" + hunk)
	ctx, cancel := context.WithTimeout(context.Background(), orchGitTimeout)
	defer cancel()
	for _, args := range [][]string{{"apply", "-R", "--check", "-"}, {"apply", "-R", "-"}} {
		if _, _, err := (gitRun{ctx: ctx, dir: root, env: literalEnv, stdin: patch}).run(args...); err != nil {
			return orchConflict("git could not revert this block: " + firstLine(strings.TrimSpace(err.Error())))
		}
	}
	return nil
}

// revertFile restores a single regular file or symlink to HEAD or removes an untracked file after verifying fingerprint.
func revertFile(root, rel, fingerprint string) error {
	fingerprint = strings.TrimSpace(fingerprint)
	if fingerprint == "" {
		return orchBadRequest("fingerprint is required")
	}
	p, err := cleanRepoRel(root, rel)
	if err != nil {
		return err
	}
	if lead := symlinkLead(root, p); lead != "" {
		return orchBadRequest("path crosses a symlink: " + lead)
	}
	ctx, cancel := context.WithTimeout(context.Background(), orchGitTimeout)
	defer cancel()
	gr := gitRun{ctx: ctx, dir: root, env: literalEnv}

	if lsTreeOut, _, err := gr.run("ls-tree", "-z", "HEAD", "--", p); err == nil {
		for _, rec := range bytes.Split([]byte(lsTreeOut), []byte{0}) {
			if len(rec) == 0 {
				continue
			}
			meta, pathPart, ok := bytes.Cut(rec, []byte{'\t'})
			if !ok || string(pathPart) != p {
				continue
			}
			fields := strings.Fields(string(meta))
			if len(fields) >= 2 && (fields[1] != "blob" || !allowedGitFileMode(fields[0])) {
				return orchBadRequest("only regular files and symlinks can be reverted")
			}
		}
	}

	inHead := false
	if out, _, err := gr.run("cat-file", "-t", "HEAD:"+p); err == nil {
		objType := strings.TrimSpace(string(out))
		if objType != "blob" {
			return orchBadRequest("only regular files and symlinks can be reverted")
		}
		inHead = true
	}

	idxOut, _, err := gr.run("ls-files", "-s", "-z", "--", p)
	if err != nil {
		return gitFail(422, "git ls-files failed", err)
	}
	var exactIdx []gitIndexEntry
	for _, e := range parseGitIndexEntries([]byte(idxOut)) {
		if strings.HasPrefix(e.path, p+"/") {
			return orchBadRequest("cannot revert a directory")
		}
		if e.path != p {
			continue
		}
		if !allowedGitFileMode(e.mode) {
			return orchBadRequest("only regular files and symlinks can be reverted")
		}
		exactIdx = append(exactIdx, e)
	}
	inIndex := len(exactIdx) > 0

	full := filepath.Join(root, filepath.FromSlash(p))
	st, lstatErr := os.Lstat(full)
	if lstatErr == nil {
		if st.IsDir() {
			return orchBadRequest("cannot revert a directory")
		}
		if !st.Mode().IsRegular() && st.Mode()&os.ModeSymlink == 0 {
			return orchBadRequest("only regular files and symlinks can be reverted")
		}
	} else if !os.IsNotExist(lstatErr) {
		return lstatErr
	}

	curFP := fileStateFingerprintWithIndex(root, p, exactIdx)
	if curFP == "" || curFP != fingerprint {
		return orchConflict("file changed since diff was loaded; refresh and retry")
	}

	if inHead {
		if _, _, err := gr.run("checkout", "HEAD", "--", p); err != nil {
			return gitFail(422, "git checkout failed", err)
		}
		return nil
	}
	if inIndex {
		if _, _, err := gr.run("rm", "-f", "--", p); err != nil {
			return gitFail(422, "git rm failed", err)
		}
		return nil
	}
	if lstatErr != nil {
		return orchBadRequest("file does not exist")
	}
	rootFD, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer rootFD.Close()
	if err := rootFD.Remove(filepath.FromSlash(p)); err != nil {
		return err
	}
	removeEmptyParents(root, full)
	return nil
}

func (m *OrchManager) hunkRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/orch/git/revert-hunk", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Thread string `json:"thread"`
			Cwd    string `json:"cwd"`
			Path   string `json:"path"`
			Hunk   string `json:"hunk"`
			Hash   string `json:"hash"`
		}
		if !decodeOptional(w, r, &in) {
			return
		}
		cwd := in.Cwd
		if in.Thread != "" {
			th, err := m.store.Thread(in.Thread)
			if err != nil {
				orchWriteErr(w, err)
				return
			}
			cwd = th.Cwd
		} else if !filepath.IsAbs(cwd) || !knownCwd(cwd) {
			orchWriteErr(w, &orchHTTPError{http.StatusForbidden, "cwd is not the folder of a watched session or a driven thread"})
			return
		}
		root := gitTop(cwd)
		if root == "" {
			orchWriteErr(w, orchConflict("not a git repository"))
			return
		}
		unlock := m.git.lockRepo(root) // no checkpoint or commit reads the file between the check and the apply
		defer unlock()
		if err := revertHunk(root, in.Path, in.Hunk, in.Hash); err != nil {
			gitWriteErr(w, err)
			return
		}
		writeJSON(w, map[string]any{"ok": true, "hash": worktreeHash(root, in.Path)})
	})
	mux.HandleFunc("POST /api/orch/git/revert-file", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ThreadID    string `json:"threadId"`
			Thread      string `json:"thread"`
			Cwd         string `json:"cwd"`
			Path        string `json:"path"`
			Fingerprint string `json:"fingerprint"`
		}
		if !decodeOptional(w, r, &in) {
			return
		}
		fp := strings.TrimSpace(in.Fingerprint)
		if fp == "" {
			orchWriteErr(w, orchBadRequest("fingerprint is required"))
			return
		}
		tid := firstOf(strings.TrimSpace(in.ThreadID), strings.TrimSpace(in.Thread))
		cwd := in.Cwd
		if tid != "" {
			th, err := m.store.Thread(tid)
			if err != nil {
				orchWriteErr(w, err)
				return
			}
			if activeStatus(th.Status) {
				orchWriteErr(w, orchConflict("wait until the thread finishes its turn"))
				return
			}
			cwd = th.Cwd
		} else if !filepath.IsAbs(cwd) || !knownCwd(cwd) {
			orchWriteErr(w, &orchHTTPError{http.StatusForbidden, "cwd is not the folder of a watched session or a driven thread"})
			return
		}
		root := gitTop(cwd)
		if root == "" {
			orchWriteErr(w, orchConflict("not a git repository"))
			return
		}
		unlock := m.git.lockRepo(root)
		defer unlock()
		if tid != "" {
			if th, err := m.store.Thread(tid); err == nil && activeStatus(th.Status) {
				orchWriteErr(w, orchConflict("wait until the thread finishes its turn"))
				return
			}
		}
		if busy := m.repoBusy(root); busy != "" {
			orchWriteErr(w, orchConflict("another thread is running in this repository"))
			return
		}
		if err := revertFile(root, in.Path, fp); err != nil {
			gitWriteErr(w, err)
			return
		}
		writeJSON(w, map[string]any{"ok": true})
	})
}
