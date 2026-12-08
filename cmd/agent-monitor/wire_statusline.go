package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const statuslineID = "statusLine"

func statuslineStep(file string) wireStep {
	return wireStep{"statusline", func(c *wireCtx) wireResult { return c.statuslineStep(file) }}
}

// statuslineValue is the new statusLine member; a previous command stays as the chained command.
func statuslineValue(bin string, b []byte, sl *jnode) (val any, prevCmd string, err error) {
	cmd := shellQuote(bin) + " " + statuslineCmd
	o := obj{{"type", "command"}}
	if sl != nil {
		var t, pc string
		var ok bool
		if sl.kind != '{' {
			return nil, "", errors.New("statusLine is not an object")
		}
		if t, ok = sl.get("type").str(b); !ok || t != "command" {
			return nil, "", errors.New("statusLine is not a command")
		}
		if pc, ok = sl.get("command").str(b); !ok || strings.TrimSpace(pc) == "" {
			return nil, "", errors.New("statusLine has no command")
		}
		prevCmd = pc
		cmd += " --chain " + shellQuote(pc)
	}
	o = append(o, kv{"command", cmd})
	if p := sl.get("padding"); p != nil && p.kind == 'o' {
		o = append(o, kv{"padding", json.RawMessage(b[p.start:p.end])})
	}
	return o, prevCmd, nil
}

// statuslineStep sets a Claude config dir's statusLine to the collector and keeps the old command as the chained one.
func (c *wireCtx) statuslineStep(file string) wireResult {
	path := file
	if !filepath.IsAbs(path) {
		path = filepath.Join(c.home, file)
	}
	res := c.res("claude", "statusline", path)
	var raw []byte
	exists := false
	if b, err := os.ReadFile(path); err == nil {
		raw, exists = b, true
	}
	base, fresh := raw, ""
	if !exists || emptyDoc(raw) {
		base, fresh = []byte("{\n}\n"), "absent"
		if exists {
			fresh = "empty"
		}
	}
	snippet := "set statusLine in " + c.rel(path) + " to: " + string(jsonText(obj{{"type", "command"}, {"command", shellQuote(c.bin()) + " " + statuslineCmd}}))
	root, err := parseJSONSpans(base)
	if err != nil || root.kind != '{' {
		res.Action, res.Detail = "manual", snippet
		return res
	}
	prev := c.led.find("claude", res.File, statuslineID)
	if c.force["claude"] && prev != nil && prev.Removed {
		c.dropLedger("claude", res.File, statuslineID)
		prev = nil
	}
	sl := root.get(statuslineID)
	if sl != nil && strings.Contains(string(base[sl.start:sl.end]), statuslineCmd) {
		return c.adopt(res, prev, statuslineID, "statusline")
	}
	if prev != nil {
		return c.tombstone(res, prev)
	}
	var written, prevText string
	var created []string
	plan := func(b []byte) ([]byte, error) {
		r, err := parseJSONSpans(b)
		if err != nil || r.kind != '{' {
			return nil, errors.New("not a JSON object")
		}
		m := r.get(statuslineID)
		val, prevCmd, err := statuslineValue(c.bin(), b, m)
		if err != nil {
			return nil, err
		}
		written, prevText, created = string(jsonText(val)), "", nil
		if prevCmd != "" {
			res.Entries = []string{"statusLine: replaced, keeps your command " + prevCmd + " as the chained command"}
		} else {
			res.Entries = []string{"statusLine: added"}
		}
		var out []byte
		if m != nil {
			prevText = string(b[m.start:m.end])
			out = splice(b, m.start, m.end, written)
		} else if out, created, err = putAtPath(b, []string{statuslineID}, val); err != nil {
			return nil, err
		}
		if !json.Valid(out) {
			return nil, errors.New("result is not valid JSON")
		}
		return out, nil
	}
	res.Action = "added"
	if _, err := plan(base); err != nil {
		return c.failed(res, err, snippet)
	}
	res.Detail = "set statusLine in " + c.rel(path) + " to: " + written
	if !c.allow("statusline") {
		return c.held(res)
	}
	err = c.modify(path, func(old []byte, ex bool) ([]byte, error) {
		b := old
		if !ex || emptyDoc(old) {
			b = []byte("{\n}\n")
		}
		return plan(b)
	})
	if err != nil {
		return c.failed(res, err, snippet)
	}
	if !c.dry {
		e := ledgerEntry{Agent: "claude", Kind: "statusline", File: res.File, ID: statuslineID, Action: "added", Via: "splice",
			Path: []string{statuslineID}, Created: created, Written: written}
		if prevText != "" {
			e.Via, e.Prev = "replace", prevText
		}
		if fresh != "" {
			e.Fresh, e.Orig, e.Tmpl = fresh, string(raw), "{\n}\n"
		}
		c.setLedger(e)
	}
	c.restartFlag(&res)
	return res
}
