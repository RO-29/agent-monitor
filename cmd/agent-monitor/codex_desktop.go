package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	_ "modernc.org/sqlite"
)

const codexDesktopBundleID = "com.openai.codex"

var (
	errCodexControlSocketUnavailable = errors.New("codex app-server control socket unavailable")

	// Test seams for host bundle paths, PATH lookup, and desktop launchers.
	codexDesktopBundleCandidates = []string{"/Applications/ChatGPT.app"}
	codexLookPathFn              = exec.LookPath
	codexDesktopOpenFn           = defaultCodexDesktopOpen
	codexQueueCLIFn              = defaultCodexQueueCLI
	codexQueueRPCFn              = codexQueueViaRPC
)

// CodexDesktopStatus describes the local Codex Desktop app, control socket, and preferred CLI binary.
type CodexDesktopStatus struct {
	Installed          bool   `json:"installed"`
	BundleID           string `json:"bundleId"`
	BundlePath         string `json:"bundlePath,omitempty"`
	Version            string `json:"version,omitempty"`
	Running            bool   `json:"running"`
	PID                int    `json:"pid,omitempty"`
	ControlSocket      string `json:"controlSocket,omitempty"`
	ControlSocketAlive bool   `json:"controlSocketAlive"`
	BinaryPath         string `json:"binaryPath,omitempty"`
}

func codexHomeDir() string {
	if v := strings.TrimSpace(os.Getenv("CODEX_HOME")); v != "" {
		return v
	}
	return filepath.Join(homeDir(), ".codex")
}

func codexBinaryOverride() string {
	if v := strings.TrimSpace(os.Getenv("AGENT_MONITOR_CODEX_BIN")); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv("CODEX_BIN"))
}

func codexDesktopSupportDir() string {
	if v := strings.TrimSpace(os.Getenv("CODEX_DESKTOP_SUPPORT_DIR")); v != "" {
		return v
	}
	return filepath.Join(homeDir(), "Library", "Application Support", "Codex")
}

func codexControlSocketPath() string {
	return filepath.Join(codexHomeDir(), "app-server-control", "app-server-control.sock")
}

func codexControlSocketAvailable() (string, bool) {
	sock := codexControlSocketPath()
	fi, err := os.Stat(sock)
	if err != nil || fi.Mode()&os.ModeSocket == 0 {
		return "", false
	}
	return sock, true
}

func codexControlSocketAlive(sock string) bool {
	if sock == "" {
		return false
	}
	conn, err := net.DialTimeout("unix", sock, 250*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func isExecutableFile(p string) bool {
	if p == "" {
		return false
	}
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0
}

// codexPlistStrings extracts top-level key/string pairs from an Apple XML Info.plist.
func codexPlistStrings(plistPath string) map[string]string {
	raw, err := os.ReadFile(plistPath)
	if err != nil {
		return nil
	}
	dec := xml.NewDecoder(bytes.NewReader(raw))
	out := map[string]string{}
	dictDepth, arrayDepth := 0, 0
	var curKey string
	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return out
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "dict":
				dictDepth++
			case "array":
				arrayDepth++
				if dictDepth == 1 && arrayDepth == 1 {
					curKey = ""
				}
			case "key":
				if dictDepth == 1 && arrayDepth == 0 {
					var k string
					if dec.DecodeElement(&k, &t) == nil {
						curKey = strings.TrimSpace(k)
					}
				}
			case "string":
				if dictDepth == 1 && arrayDepth == 0 && curKey != "" {
					var v string
					if dec.DecodeElement(&v, &t) == nil {
						out[curKey] = strings.TrimSpace(v)
					}
					curKey = ""
				}
			default:
				if dictDepth == 1 && arrayDepth == 0 {
					curKey = ""
				}
			}
		case xml.EndElement:
			if t.Name.Local == "dict" && dictDepth > 0 {
				dictDepth--
			} else if t.Name.Local == "array" && arrayDepth > 0 {
				arrayDepth--
			}
		}
	}
	return out
}

func codexBundleMatchesID(bundlePath, wantID string) bool {
	if bundlePath == "" {
		return false
	}
	vals := codexPlistStrings(filepath.Join(bundlePath, "Contents", "Info.plist"))
	return vals["CFBundleIdentifier"] == wantID
}

// codexDesktopBundlePath resolves the installed com.openai.codex app bundle.
func codexDesktopBundlePath() string {
	if v := strings.TrimSpace(os.Getenv("CODEX_DESKTOP_APP")); v != "" {
		if codexBundleMatchesID(v, codexDesktopBundleID) {
			return v
		}
		return ""
	}
	for _, cand := range codexDesktopBundleCandidates {
		if codexBundleMatchesID(cand, codexDesktopBundleID) {
			return cand
		}
	}
	return ""
}

func codexDesktopBundleVersion(bundlePath string) string {
	if bundlePath == "" {
		return ""
	}
	vals := codexPlistStrings(filepath.Join(bundlePath, "Contents", "Info.plist"))
	return firstOf(vals["CFBundleShortVersionString"], vals["CFBundleVersion"])
}

func codexDesktopAppInstalled() bool {
	return codexDesktopBundlePath() != ""
}

// codexSingletonLockPID reads Electron's SingletonLock (<host>-<pid>) and checks process liveness.
func codexSingletonLockPID(lockPath string) (int, bool) {
	target, err := os.Readlink(lockPath)
	if err != nil {
		raw, rerr := os.ReadFile(lockPath)
		if rerr != nil {
			return 0, false
		}
		target = strings.TrimSpace(string(raw))
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return 0, false
	}
	pidStr := target
	if idx := strings.LastIndex(target, "-"); idx >= 0 {
		pidStr = target[idx+1:]
	}
	pid, err := strconv.Atoi(strings.TrimSpace(pidStr))
	if err != nil || pid <= 0 {
		return 0, false
	}
	err = syscall.Kill(pid, 0)
	return pid, err == nil || errors.Is(err, syscall.EPERM)
}

func codexDesktopRunning() bool {
	_, alive := codexSingletonLockPID(filepath.Join(codexDesktopSupportDir(), "SingletonLock"))
	return alive
}

// codexBinaryPath resolves the preferred codex binary: daemon (0.178.0), app bundle, then PATH.
func codexBinaryPath() string {
	if ov := codexBinaryOverride(); ov != "" {
		return ov
	}
	daemonBin := filepath.Join(codexHomeDir(), "packages", "app-server-daemon", "current", "bin", "codex")
	if isExecutableFile(daemonBin) {
		return daemonBin
	}
	if bundle := codexDesktopBundlePath(); bundle != "" {
		appBin := filepath.Join(bundle, "Contents", "Resources", "codex-cli", "bin", "codex")
		if isExecutableFile(appBin) {
			return appBin
		}
	}
	if p, err := codexLookPathFn("codex"); err == nil && p != "" {
		return p
	}
	if p := filepath.Join(homeDir(), ".local", "bin", "codex"); isExecutableFile(p) {
		return p
	}
	return "codex"
}

func codexDesktopStatus() CodexDesktopStatus {
	bundle := codexDesktopBundlePath()
	pid, running := codexSingletonLockPID(filepath.Join(codexDesktopSupportDir(), "SingletonLock"))
	sock, sockPresent := codexControlSocketAvailable()
	st := CodexDesktopStatus{
		Installed:  bundle != "",
		BundleID:   codexDesktopBundleID,
		BundlePath: bundle,
		Version:    codexDesktopBundleVersion(bundle),
		Running:    running,
		BinaryPath: codexBinaryPath(),
	}
	if running {
		st.PID = pid
	}
	if sockPresent {
		st.ControlSocket = sock
		st.ControlSocketAlive = codexControlSocketAlive(sock)
	}
	return st
}

// codexAppServerCommands returns ordered launch candidates: control-socket proxy first, then direct stdio.
func codexAppServerCommands(extra ...string) []*exec.Cmd {
	if ov := codexBinaryOverride(); ov != "" {
		return []*exec.Cmd{exec.Command(ov, append([]string{"app-server"}, extra...)...)}
	}
	bin := codexBinaryPath()
	var cmds []*exec.Cmd
	if sock, ok := codexControlSocketAvailable(); ok {
		proxyArgs := append([]string{"app-server", "proxy", "--sock", sock}, extra...)
		cmds = append(cmds, exec.Command(bin, proxyArgs...))
	}
	directArgs := append([]string{"app-server"}, extra...)
	cmds = append(cmds, exec.Command(bin, directArgs...))
	return cmds
}

// codexCmdIsDefaultAppServer reports whether cmd came from OrchManager's default codex command builder.
func codexCmdIsDefaultAppServer(cmd *exec.Cmd, extra []string) bool {
	if cmd == nil {
		return false
	}
	if len(cmd.Args) != 2+len(extra) || cmd.Args[1] != "app-server" || len(cmd.Env) != 0 {
		return false
	}
	if cmd.Args[0] != codexBinary() {
		return false
	}
	for i, arg := range extra {
		if cmd.Args[2+i] != arg {
			return false
		}
	}
	return true
}

// ── Read-only SQLite discovery ──

func codexSQLiteROURI(path string) string {
	esc := strings.ReplaceAll(path, "?", "%3F")
	esc = strings.ReplaceAll(esc, "#", "%23")
	return "file:" + esc + "?mode=ro&_pragma=busy_timeout(3000)"
}

func openCodexSQLiteRO(path string) (*sql.DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", codexSQLiteROURI(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func codexSQLiteTableExists(db *sql.DB, table string) bool {
	var one int
	return db.QueryRow(`SELECT 1 FROM sqlite_master WHERE type='table' AND name=? LIMIT 1`, table).Scan(&one) == nil
}

func codexSQLiteTableColumns(db *sql.DB, table string) map[string]bool {
	cols := map[string]bool{}
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return cols
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if rows.Scan(&name) == nil {
			cols[name] = true
		}
	}
	return cols
}

func codexSQLiteColExpr(cols map[string]bool, col, fallback string) string {
	if cols[col] {
		return "COALESCE(" + col + "," + fallback + ")"
	}
	return fallback
}

func codexSQLiteOrderBy(cols map[string]bool, terms ...string) string {
	var kept []string
	for _, term := range terms {
		fields := strings.Fields(term)
		if len(fields) > 0 && cols[fields[0]] {
			kept = append(kept, term)
		}
	}
	if len(kept) == 0 {
		return ""
	}
	return " ORDER BY " + strings.Join(kept, ", ")
}

// CodexStateThread mirrors one row of ~/.codex/state_5.sqlite threads.
type CodexStateThread struct {
	ID              string `json:"id"`
	RolloutPath     string `json:"rolloutPath,omitempty"`
	CreatedAt       int64  `json:"createdAt"`
	UpdatedAt       int64  `json:"updatedAt"`
	Source          string `json:"source,omitempty"`
	ThreadSource    string `json:"threadSource,omitempty"`
	Originator      string `json:"originator,omitempty"`
	CLIVersion      string `json:"cliVersion,omitempty"`
	Cwd             string `json:"cwd,omitempty"`
	Title           string `json:"title,omitempty"`
	Name            string `json:"name,omitempty"`
	SandboxPolicy   string `json:"sandboxPolicy,omitempty"`
	ApprovalMode    string `json:"approvalMode,omitempty"`
	Model           string `json:"model,omitempty"`
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
	Archived        bool   `json:"archived,omitempty"`
	IsPinned        bool   `json:"isPinned,omitempty"`
	ThreadSectionID string `json:"threadSectionId,omitempty"`
	ProjectID       string `json:"projectId,omitempty"`
	GitBranch       string `json:"gitBranch,omitempty"`
	TokensUsed      int64  `json:"tokensUsed,omitempty"`
}

// CodexSpawnEdge mirrors one row of ~/.codex/state_5.sqlite thread_spawn_edges.
type CodexSpawnEdge struct {
	ParentThreadID string `json:"parentThreadId"`
	ChildThreadID  string `json:"childThreadId"`
	Status         string `json:"status"`
}

// CodexProject mirrors one row of ~/.codex/state_5.sqlite projects (with optional roots).
type CodexProject struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Metadata    string   `json:"metadata,omitempty"`
	Position    int      `json:"position"`
	CreatedAtMs int64    `json:"createdAtMs"`
	UpdatedAtMs int64    `json:"updatedAtMs"`
	Roots       []string `json:"roots,omitempty"`
}

// CodexThreadAttachment mirrors one row of ~/.codex/state_5.sqlite thread_attachments.
type CodexThreadAttachment struct {
	ID             string `json:"id"`
	ThreadID       string `json:"threadId"`
	AttachmentType string `json:"attachmentType"`
	IdentityKey    string `json:"identityKey"`
	Payload        string `json:"payload"`
	CreatedAt      int64  `json:"createdAt"`
}

// CodexStateSnapshot holds read-only state_5.sqlite tables.
type CodexStateSnapshot struct {
	Threads     []CodexStateThread      `json:"threads"`
	SpawnEdges  []CodexSpawnEdge        `json:"spawnEdges"`
	Projects    []CodexProject          `json:"projects"`
	Attachments []CodexThreadAttachment `json:"attachments"`
}

// readCodexStateDB reads threads, spawn edges, projects, and attachments from state_5.sqlite.
func readCodexStateDB(codexHome string) (*CodexStateSnapshot, error) {
	if codexHome == "" {
		codexHome = codexHomeDir()
	}
	snap := &CodexStateSnapshot{}
	db, err := openCodexSQLiteRO(filepath.Join(codexHome, "state_5.sqlite"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return snap, nil
		}
		return nil, err
	}
	defer db.Close()

	if codexSQLiteTableExists(db, "threads") {
		cols := codexSQLiteTableColumns(db, "threads")
		q := "SELECT " + strings.Join([]string{
			codexSQLiteColExpr(cols, "id", "''"),
			codexSQLiteColExpr(cols, "rollout_path", "''"),
			codexSQLiteColExpr(cols, "created_at", "0"),
			codexSQLiteColExpr(cols, "updated_at", "0"),
			codexSQLiteColExpr(cols, "source", "''"),
			codexSQLiteColExpr(cols, "thread_source", "''"),
			codexSQLiteColExpr(cols, "originator", "''"),
			codexSQLiteColExpr(cols, "cli_version", "''"),
			codexSQLiteColExpr(cols, "cwd", "''"),
			codexSQLiteColExpr(cols, "title", "''"),
			codexSQLiteColExpr(cols, "name", "''"),
			codexSQLiteColExpr(cols, "sandbox_policy", "''"),
			codexSQLiteColExpr(cols, "approval_mode", "''"),
			codexSQLiteColExpr(cols, "model", "''"),
			codexSQLiteColExpr(cols, "reasoning_effort", "''"),
			codexSQLiteColExpr(cols, "archived", "0"),
			codexSQLiteColExpr(cols, "is_pinned", "0"),
			codexSQLiteColExpr(cols, "thread_section_id", "''"),
			codexSQLiteColExpr(cols, "project_id", "''"),
			codexSQLiteColExpr(cols, "git_branch", "''"),
			codexSQLiteColExpr(cols, "tokens_used", "0"),
		}, ", ") + " FROM threads" + codexSQLiteOrderBy(cols, "updated_at DESC", "id DESC")
		if rows, err := db.Query(q); err == nil {
			for rows.Next() {
				var r CodexStateThread
				var archived, pinned int
				if rows.Scan(
					&r.ID, &r.RolloutPath, &r.CreatedAt, &r.UpdatedAt,
					&r.Source, &r.ThreadSource, &r.Originator, &r.CLIVersion,
					&r.Cwd, &r.Title, &r.Name, &r.SandboxPolicy, &r.ApprovalMode,
					&r.Model, &r.ReasoningEffort, &archived, &pinned,
					&r.ThreadSectionID, &r.ProjectID, &r.GitBranch, &r.TokensUsed,
				) == nil {
					r.Archived = archived != 0
					r.IsPinned = pinned != 0
					snap.Threads = append(snap.Threads, r)
				}
			}
			_ = rows.Close()
		}
	}

	if codexSQLiteTableExists(db, "thread_spawn_edges") {
		if rows, err := db.Query(`SELECT COALESCE(parent_thread_id,''), COALESCE(child_thread_id,''), COALESCE(status,'') FROM thread_spawn_edges ORDER BY parent_thread_id, child_thread_id`); err == nil {
			for rows.Next() {
				var e CodexSpawnEdge
				if rows.Scan(&e.ParentThreadID, &e.ChildThreadID, &e.Status) == nil {
					snap.SpawnEdges = append(snap.SpawnEdges, e)
				}
			}
			_ = rows.Close()
		}
	}

	if codexSQLiteTableExists(db, "projects") {
		cols := codexSQLiteTableColumns(db, "projects")
		rootsByProject := map[string][]string{}
		if codexSQLiteTableExists(db, "project_roots") {
			if rows, err := db.Query(`SELECT COALESCE(project_id,''), COALESCE(path,'') FROM project_roots ORDER BY project_id, position ASC`); err == nil {
				for rows.Next() {
					var pid, root string
					if rows.Scan(&pid, &root) == nil && pid != "" && root != "" {
						rootsByProject[pid] = append(rootsByProject[pid], root)
					}
				}
				_ = rows.Close()
			}
		}
		q := "SELECT " + strings.Join([]string{
			codexSQLiteColExpr(cols, "id", "''"),
			codexSQLiteColExpr(cols, "name", "''"),
			codexSQLiteColExpr(cols, "metadata", "'{}'"),
			codexSQLiteColExpr(cols, "position", "0"),
			codexSQLiteColExpr(cols, "created_at_ms", "0"),
			codexSQLiteColExpr(cols, "updated_at_ms", "0"),
		}, ", ") + " FROM projects" + codexSQLiteOrderBy(cols, "position ASC", "id ASC")
		if rows, err := db.Query(q); err == nil {
			for rows.Next() {
				var p CodexProject
				if rows.Scan(&p.ID, &p.Name, &p.Metadata, &p.Position, &p.CreatedAtMs, &p.UpdatedAtMs) == nil {
					p.Roots = rootsByProject[p.ID]
					snap.Projects = append(snap.Projects, p)
				}
			}
			_ = rows.Close()
		}
	}

	if codexSQLiteTableExists(db, "thread_attachments") {
		cols := codexSQLiteTableColumns(db, "thread_attachments")
		q := "SELECT " + strings.Join([]string{
			codexSQLiteColExpr(cols, "id", "''"),
			codexSQLiteColExpr(cols, "thread_id", "''"),
			codexSQLiteColExpr(cols, "attachment_type", "''"),
			codexSQLiteColExpr(cols, "identity_key", "''"),
			codexSQLiteColExpr(cols, "payload", "''"),
			codexSQLiteColExpr(cols, "created_at", "0"),
		}, ", ") + " FROM thread_attachments" + codexSQLiteOrderBy(cols, "created_at ASC", "id ASC")
		if rows, err := db.Query(q); err == nil {
			for rows.Next() {
				var a CodexThreadAttachment
				if rows.Scan(&a.ID, &a.ThreadID, &a.AttachmentType, &a.IdentityKey, &a.Payload, &a.CreatedAt) == nil {
					snap.Attachments = append(snap.Attachments, a)
				}
			}
			_ = rows.Close()
		}
	}

	return snap, nil
}

// CodexLocalThreadCatalogEntry mirrors one row of ~/.codex/sqlite/codex.db local_thread_catalog.
type CodexLocalThreadCatalogEntry struct {
	HostID           string  `json:"hostId"`
	ThreadID         string  `json:"threadId"`
	DisplayTitle     string  `json:"displayTitle"`
	SourceCreatedAt  float64 `json:"sourceCreatedAt"`
	SourceUpdatedAt  float64 `json:"sourceUpdatedAt"`
	Cwd              string  `json:"cwd,omitempty"`
	SourceKind       string  `json:"sourceKind,omitempty"`
	SourceDetail     string  `json:"sourceDetail,omitempty"`
	ModelProvider    string  `json:"modelProvider,omitempty"`
	GitBranch        string  `json:"gitBranch,omitempty"`
	ThreadSource     string  `json:"threadSource,omitempty"`
	ProjectID        string  `json:"projectId,omitempty"`
	Originator       string  `json:"originator,omitempty"`
	MissingCandidate bool    `json:"missingCandidate,omitempty"`
}

// CodexActiveChatTurn mirrors one row of ~/.codex/sqlite/codex.db active_chat_turns.
type CodexActiveChatTurn struct {
	Profile      string `json:"profile"`
	AccountID    string `json:"accountId"`
	UserID       string `json:"userId"`
	ThreadID     string `json:"threadId"`
	LaunchID     string `json:"launchId"`
	ObservedAtMs int64  `json:"observedAtMs"`
}

// CodexAutomation mirrors one row of ~/.codex/sqlite/codex.db automations.
type CodexAutomation struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Prompt          string `json:"prompt"`
	Status          string `json:"status"`
	NextRunAt       int64  `json:"nextRunAt,omitempty"`
	LastRunAt       int64  `json:"lastRunAt,omitempty"`
	Cwds            string `json:"cwds,omitempty"`
	RRule           string `json:"rrule,omitempty"`
	Model           string `json:"model,omitempty"`
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
	CreatedAt       int64  `json:"createdAt"`
	UpdatedAt       int64  `json:"updatedAt"`
	TargetType      string `json:"targetType,omitempty"`
	ProjectID       string `json:"projectId,omitempty"`
	Kind            string `json:"kind,omitempty"`
	TargetThreadID  string `json:"targetThreadId,omitempty"`
}

// CodexAutomationRun mirrors one row of ~/.codex/sqlite/codex.db automation_runs.
type CodexAutomationRun struct {
	ThreadID     string `json:"threadId"`
	AutomationID string `json:"automationId"`
	Status       string `json:"status"`
	ReadAt       int64  `json:"readAt,omitempty"`
	ThreadTitle  string `json:"threadTitle,omitempty"`
	SourceCwd    string `json:"sourceCwd,omitempty"`
	InboxTitle   string `json:"inboxTitle,omitempty"`
	InboxSummary string `json:"inboxSummary,omitempty"`
	CreatedAt    int64  `json:"createdAt"`
	UpdatedAt    int64  `json:"updatedAt"`
}

// CodexInboxItem mirrors one row of ~/.codex/sqlite/codex.db inbox_items.
type CodexInboxItem struct {
	ID          string `json:"id"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	ThreadID    string `json:"threadId,omitempty"`
	ReadAt      int64  `json:"readAt,omitempty"`
	CreatedAt   int64  `json:"createdAt,omitempty"`
}

// CodexDesktopDBSnapshot holds read-only tables from ~/.codex/sqlite/codex.db.
type CodexDesktopDBSnapshot struct {
	Catalog        []CodexLocalThreadCatalogEntry `json:"catalog"`
	ActiveTurns    []CodexActiveChatTurn          `json:"activeTurns"`
	Automations    []CodexAutomation              `json:"automations"`
	AutomationRuns []CodexAutomationRun           `json:"automationRuns"`
	InboxItems     []CodexInboxItem               `json:"inboxItems"`
}

// readCodexDesktopDB reads Codex Desktop's sqlite/codex.db, skipping missing DB or tables.
func readCodexDesktopDB(codexHome string) (*CodexDesktopDBSnapshot, error) {
	if codexHome == "" {
		codexHome = codexHomeDir()
	}
	snap := &CodexDesktopDBSnapshot{}
	db, err := openCodexSQLiteRO(filepath.Join(codexHome, "sqlite", "codex.db"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return snap, nil
		}
		return nil, err
	}
	defer db.Close()

	if codexSQLiteTableExists(db, "local_thread_catalog") {
		cols := codexSQLiteTableColumns(db, "local_thread_catalog")
		q := "SELECT " + strings.Join([]string{
			codexSQLiteColExpr(cols, "host_id", "''"),
			codexSQLiteColExpr(cols, "thread_id", "''"),
			codexSQLiteColExpr(cols, "display_title", "''"),
			codexSQLiteColExpr(cols, "source_created_at", "0"),
			codexSQLiteColExpr(cols, "source_updated_at", "0"),
			codexSQLiteColExpr(cols, "cwd", "''"),
			codexSQLiteColExpr(cols, "source_kind", "''"),
			codexSQLiteColExpr(cols, "source_detail", "''"),
			codexSQLiteColExpr(cols, "model_provider", "''"),
			codexSQLiteColExpr(cols, "git_branch", "''"),
			codexSQLiteColExpr(cols, "thread_source", "''"),
			codexSQLiteColExpr(cols, "project_id", "''"),
			codexSQLiteColExpr(cols, "originator", "''"),
			codexSQLiteColExpr(cols, "missing_candidate", "0"),
		}, ", ") + " FROM local_thread_catalog" + codexSQLiteOrderBy(cols, "source_updated_at DESC", "thread_id DESC")
		if rows, err := db.Query(q); err == nil {
			for rows.Next() {
				var e CodexLocalThreadCatalogEntry
				var missing int
				if rows.Scan(
					&e.HostID, &e.ThreadID, &e.DisplayTitle, &e.SourceCreatedAt, &e.SourceUpdatedAt,
					&e.Cwd, &e.SourceKind, &e.SourceDetail, &e.ModelProvider, &e.GitBranch,
					&e.ThreadSource, &e.ProjectID, &e.Originator, &missing,
				) == nil {
					e.MissingCandidate = missing != 0
					snap.Catalog = append(snap.Catalog, e)
				}
			}
			_ = rows.Close()
		}
	}

	if codexSQLiteTableExists(db, "active_chat_turns") {
		cols := codexSQLiteTableColumns(db, "active_chat_turns")
		q := "SELECT " + strings.Join([]string{
			codexSQLiteColExpr(cols, "profile", "''"),
			codexSQLiteColExpr(cols, "account_id", "''"),
			codexSQLiteColExpr(cols, "user_id", "''"),
			codexSQLiteColExpr(cols, "thread_id", "''"),
			codexSQLiteColExpr(cols, "launch_id", "''"),
			codexSQLiteColExpr(cols, "observed_at_ms", "0"),
		}, ", ") + " FROM active_chat_turns" + codexSQLiteOrderBy(cols, "observed_at_ms DESC")
		if rows, err := db.Query(q); err == nil {
			for rows.Next() {
				var t CodexActiveChatTurn
				if rows.Scan(&t.Profile, &t.AccountID, &t.UserID, &t.ThreadID, &t.LaunchID, &t.ObservedAtMs) == nil {
					snap.ActiveTurns = append(snap.ActiveTurns, t)
				}
			}
			_ = rows.Close()
		}
	}

	if codexSQLiteTableExists(db, "automations") {
		cols := codexSQLiteTableColumns(db, "automations")
		q := "SELECT " + strings.Join([]string{
			codexSQLiteColExpr(cols, "id", "''"),
			codexSQLiteColExpr(cols, "name", "''"),
			codexSQLiteColExpr(cols, "prompt", "''"),
			codexSQLiteColExpr(cols, "status", "''"),
			codexSQLiteColExpr(cols, "next_run_at", "0"),
			codexSQLiteColExpr(cols, "last_run_at", "0"),
			codexSQLiteColExpr(cols, "cwds", "'[]'"),
			codexSQLiteColExpr(cols, "rrule", "''"),
			codexSQLiteColExpr(cols, "model", "''"),
			codexSQLiteColExpr(cols, "reasoning_effort", "''"),
			codexSQLiteColExpr(cols, "created_at", "0"),
			codexSQLiteColExpr(cols, "updated_at", "0"),
			codexSQLiteColExpr(cols, "target_type", "''"),
			codexSQLiteColExpr(cols, "project_id", "''"),
			codexSQLiteColExpr(cols, "kind", "''"),
			codexSQLiteColExpr(cols, "target_thread_id", "''"),
		}, ", ") + " FROM automations" + codexSQLiteOrderBy(cols, "updated_at DESC", "id ASC")
		if rows, err := db.Query(q); err == nil {
			for rows.Next() {
				var a CodexAutomation
				if rows.Scan(
					&a.ID, &a.Name, &a.Prompt, &a.Status, &a.NextRunAt, &a.LastRunAt,
					&a.Cwds, &a.RRule, &a.Model, &a.ReasoningEffort, &a.CreatedAt, &a.UpdatedAt,
					&a.TargetType, &a.ProjectID, &a.Kind, &a.TargetThreadID,
				) == nil {
					snap.Automations = append(snap.Automations, a)
				}
			}
			_ = rows.Close()
		}
	}

	if codexSQLiteTableExists(db, "automation_runs") {
		cols := codexSQLiteTableColumns(db, "automation_runs")
		q := "SELECT " + strings.Join([]string{
			codexSQLiteColExpr(cols, "thread_id", "''"),
			codexSQLiteColExpr(cols, "automation_id", "''"),
			codexSQLiteColExpr(cols, "status", "''"),
			codexSQLiteColExpr(cols, "read_at", "0"),
			codexSQLiteColExpr(cols, "thread_title", "''"),
			codexSQLiteColExpr(cols, "source_cwd", "''"),
			codexSQLiteColExpr(cols, "inbox_title", "''"),
			codexSQLiteColExpr(cols, "inbox_summary", "''"),
			codexSQLiteColExpr(cols, "created_at", "0"),
			codexSQLiteColExpr(cols, "updated_at", "0"),
		}, ", ") + " FROM automation_runs" + codexSQLiteOrderBy(cols, "updated_at DESC", "thread_id DESC")
		if rows, err := db.Query(q); err == nil {
			for rows.Next() {
				var r CodexAutomationRun
				if rows.Scan(
					&r.ThreadID, &r.AutomationID, &r.Status, &r.ReadAt, &r.ThreadTitle,
					&r.SourceCwd, &r.InboxTitle, &r.InboxSummary, &r.CreatedAt, &r.UpdatedAt,
				) == nil {
					snap.AutomationRuns = append(snap.AutomationRuns, r)
				}
			}
			_ = rows.Close()
		}
	}

	if codexSQLiteTableExists(db, "inbox_items") {
		cols := codexSQLiteTableColumns(db, "inbox_items")
		q := "SELECT " + strings.Join([]string{
			codexSQLiteColExpr(cols, "id", "''"),
			codexSQLiteColExpr(cols, "title", "''"),
			codexSQLiteColExpr(cols, "description", "''"),
			codexSQLiteColExpr(cols, "thread_id", "''"),
			codexSQLiteColExpr(cols, "read_at", "0"),
			codexSQLiteColExpr(cols, "created_at", "0"),
		}, ", ") + " FROM inbox_items" + codexSQLiteOrderBy(cols, "created_at DESC", "id DESC")
		if rows, err := db.Query(q); err == nil {
			for rows.Next() {
				var it CodexInboxItem
				if rows.Scan(&it.ID, &it.Title, &it.Description, &it.ThreadID, &it.ReadAt, &it.CreatedAt) == nil {
					snap.InboxItems = append(snap.InboxItems, it)
				}
			}
			_ = rows.Close()
		}
	}

	return snap, nil
}

// CodexQueuedItem mirrors one row of ~/.codex/queue_1.sqlite queued_items.
type CodexQueuedItem struct {
	ID          string `json:"id"`
	ThreadID    string `json:"threadId"`
	PayloadJSON string `json:"payloadJson"`
	Text        string `json:"text,omitempty"`
	QueueOrder  int64  `json:"queueOrder"`
	CreatedAtMs int64  `json:"createdAtMs"`
	UpdatedAtMs int64  `json:"updatedAtMs"`
}

func codexExtractQueuedText(payloadJSON string) string {
	var p struct {
		Text    string `json:"text"`
		Message string `json:"message"`
		Input   []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"input"`
	}
	if json.Unmarshal([]byte(payloadJSON), &p) != nil {
		return ""
	}
	if len(p.Input) > 0 {
		var parts []string
		for _, in := range p.Input {
			if s := strings.TrimSpace(in.Text); s != "" {
				parts = append(parts, s)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	return firstOf(strings.TrimSpace(p.Text), strings.TrimSpace(p.Message))
}

// readCodexQueuedItems reads queued_items from queue_1.sqlite (filtered by threadID when non-empty).
func readCodexQueuedItems(codexHome, threadID string) ([]CodexQueuedItem, error) {
	if codexHome == "" {
		codexHome = codexHomeDir()
	}
	db, err := openCodexSQLiteRO(filepath.Join(codexHome, "queue_1.sqlite"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer db.Close()
	if !codexSQLiteTableExists(db, "queued_items") {
		return nil, nil
	}
	var rows *sql.Rows
	if tid := strings.TrimSpace(threadID); tid != "" {
		rows, err = db.Query(`SELECT id, thread_id, payload_json, queue_order, created_at_ms, updated_at_ms
			FROM queued_items WHERE thread_id=? ORDER BY queue_order ASC, created_at_ms ASC`, tid)
	} else {
		rows, err = db.Query(`SELECT id, thread_id, payload_json, queue_order, created_at_ms, updated_at_ms
			FROM queued_items ORDER BY thread_id ASC, queue_order ASC, created_at_ms ASC`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CodexQueuedItem
	for rows.Next() {
		var it CodexQueuedItem
		if rows.Scan(&it.ID, &it.ThreadID, &it.PayloadJSON, &it.QueueOrder, &it.CreatedAtMs, &it.UpdatedAtMs) == nil {
			it.Text = codexExtractQueuedText(it.PayloadJSON)
			out = append(out, it)
		}
	}
	return out, rows.Err()
}

// CodexThreadHistorySummary summarizes thread_turns and thread_items from thread_history_1.sqlite.
type CodexThreadHistorySummary struct {
	ThreadID       string         `json:"threadId"`
	TurnCount      int            `json:"turnCount"`
	ItemCount      int            `json:"itemCount"`
	LastTurnID     string         `json:"lastTurnId,omitempty"`
	LastTurnStatus string         `json:"lastTurnStatus,omitempty"`
	LastActivityMs int64          `json:"lastActivityMs,omitempty"`
	ItemTypeCounts map[string]int `json:"itemTypeCounts,omitempty"`
}

// readCodexThreadHistorySummary reads on-demand turn/item counts from thread_history_1.sqlite.
func readCodexThreadHistorySummary(codexHome, threadID string) (*CodexThreadHistorySummary, error) {
	if codexHome == "" {
		codexHome = codexHomeDir()
	}
	tid := strings.TrimSpace(threadID)
	sum := &CodexThreadHistorySummary{ThreadID: tid}
	if tid == "" {
		return sum, nil
	}
	db, err := openCodexSQLiteRO(filepath.Join(codexHome, "thread_history_1.sqlite"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return sum, nil
		}
		return nil, err
	}
	defer db.Close()

	if codexSQLiteTableExists(db, "thread_turns") {
		_ = db.QueryRow(`SELECT COUNT(*) FROM thread_turns WHERE thread_id=?`, tid).Scan(&sum.TurnCount)
		var lastCompleted, lastStarted int64
		_ = db.QueryRow(`SELECT COALESCE(turn_id,''), COALESCE(status,''), COALESCE(completed_at,0), COALESCE(started_at,0)
			FROM thread_turns WHERE thread_id=? ORDER BY rollout_ordinal DESC LIMIT 1`, tid).
			Scan(&sum.LastTurnID, &sum.LastTurnStatus, &lastCompleted, &lastStarted)
		sum.LastActivityMs = max(sum.LastActivityMs, max(lastCompleted, lastStarted))
	}

	if codexSQLiteTableExists(db, "thread_items") {
		var maxItemMs int64
		_ = db.QueryRow(`SELECT COUNT(*), COALESCE(MAX(created_at_ms),0) FROM thread_items WHERE thread_id=?`, tid).
			Scan(&sum.ItemCount, &maxItemMs)
		sum.LastActivityMs = max(sum.LastActivityMs, maxItemMs)
		if rows, err := db.Query(`SELECT COALESCE(item_type,''), COUNT(*) FROM thread_items WHERE thread_id=? GROUP BY item_type`, tid); err == nil {
			counts := map[string]int{}
			for rows.Next() {
				var typ string
				var n int
				if rows.Scan(&typ, &n) == nil && typ != "" {
					counts[typ] = n
				}
			}
			_ = rows.Close()
			if len(counts) > 0 {
				sum.ItemTypeCounts = counts
			}
		}
	}
	return sum, nil
}

// validCodexThreadID rejects empty, option-like, whitespace/control, and URL-delimiter thread IDs.
func validCodexThreadID(id string) bool {
	if id == "" || strings.HasPrefix(id, "-") || strings.ContainsAny(id, "/?#\\") {
		return false
	}
	for _, r := range id {
		if r <= 0x20 || r == 0x7f || unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// codexThreadKnownInState reports whether threadID exists in state_5.sqlite or sqlite/codex.db.
func codexThreadKnownInState(threadID string) bool {
	if !validCodexThreadID(threadID) {
		return false
	}
	home := codexHomeDir()
	if db, err := openCodexSQLiteRO(filepath.Join(home, "state_5.sqlite")); err == nil {
		var one int
		hit := codexSQLiteTableExists(db, "threads") &&
			db.QueryRow(`SELECT 1 FROM threads WHERE id=? LIMIT 1`, threadID).Scan(&one) == nil
		_ = db.Close()
		if hit {
			return true
		}
	}
	if db, err := openCodexSQLiteRO(filepath.Join(home, "sqlite", "codex.db")); err == nil {
		var one int
		hit := codexSQLiteTableExists(db, "local_thread_catalog") &&
			db.QueryRow(`SELECT 1 FROM local_thread_catalog WHERE thread_id=? LIMIT 1`, threadID).Scan(&one) == nil
		_ = db.Close()
		if hit {
			return true
		}
	}
	return false
}

// ── Verified codex:// deep links and zero-focus wake ──

// CodexThreadURLOpts configures explicit UI navigation query parameters for codex://threads/<uuid>.
type CodexThreadURLOpts struct {
	View       string
	DiffFilter string
	Path       string
	HostID     string
}

func codexDesktopURLWake(threadID string) string {
	if !validCodexThreadID(threadID) {
		return ""
	}
	return "codex://threads/wake/" + url.PathEscape(threadID)
}

func codexDesktopURLThread(id string, opts CodexThreadURLOpts) string {
	if !validCodexThreadID(id) {
		return ""
	}
	base := "codex://threads/" + url.PathEscape(id)
	q := url.Values{}
	if v := strings.TrimSpace(opts.View); v != "" {
		q.Set("view", v)
	}
	if df := strings.TrimSpace(opts.DiffFilter); df != "" {
		q.Set("diffFilter", df)
	}
	if p := strings.TrimSpace(opts.Path); p != "" {
		q.Set("path", p)
	}
	if h := strings.TrimSpace(opts.HostID); h != "" {
		q.Set("hostId", h)
	}
	if len(q) == 0 {
		return base
	}
	return base + "?" + q.Encode()
}

func codexDesktopURLNew(path, mode, prompt string) string {
	q := url.Values{}
	if p := strings.TrimSpace(path); p != "" {
		q.Set("path", p)
	}
	if m := strings.TrimSpace(mode); m != "" {
		q.Set("mode", m)
	}
	if pr := strings.TrimSpace(prompt); pr != "" {
		q.Set("prompt", pr)
	}
	if len(q) == 0 {
		return "codex://threads/new"
	}
	return "codex://threads/new?" + q.Encode()
}

func codexDesktopURLAutomation(id, source string, edit bool) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return "codex://automations"
	}
	base := "codex://automations/" + url.PathEscape(id)
	q := url.Values{}
	if s := strings.TrimSpace(source); s != "" {
		q.Set("automationSource", s)
	}
	if edit {
		q.Set("edit", "true")
	}
	if len(q) == 0 {
		return base
	}
	return base + "?" + q.Encode()
}

func defaultCodexDesktopOpen(ctx context.Context, args ...string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "open", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("open codex desktop: %w: %s", err, msg)
		}
		return fmt.Errorf("open codex desktop: %w", err)
	}
	return nil
}

// codexDesktopWakeQueuedThread wakes a queued thread in ChatGPT.app without stealing focus.
func codexDesktopWakeQueuedThread(ctx context.Context, threadID string) error {
	u := codexDesktopURLWake(threadID)
	if u == "" {
		return errors.New("valid codex thread id is required")
	}
	return codexDesktopOpenURL(ctx, u, true)
}

func codexDesktopOpenURL(ctx context.Context, rawURL string, background bool) error {
	rawURL = strings.TrimSpace(rawURL)
	if !strings.HasPrefix(rawURL, "codex://") || len(rawURL) == len("codex://") || strings.ContainsAny(rawURL, "\r\n\x00") {
		return errors.New("codex deep-link url must use codex:// scheme")
	}
	if background {
		return codexDesktopOpenFn(ctx, "-g", "-b", codexDesktopBundleID, "--", rawURL)
	}
	return codexDesktopOpenFn(ctx, "-b", codexDesktopBundleID, "--", rawURL)
}

func codexQueueViaRPC(ctx context.Context, threadID, text string) error {
	if _, ok := codexControlSocketAvailable(); !ok {
		return errCodexControlSocketUnavailable
	}
	cmds := codexAppServerCommands()
	if len(cmds) == 0 {
		return errCodexControlSocketUnavailable
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), codexRPCTimeout)
		defer cancel()
	}
	conn, err := startCodexConn(cmds[0], codexHandlers{request: func(c *codexConn, id json.RawMessage, _ string, _ json.RawMessage) {
		_ = c.respondError(id, -32601, "not supported")
	}})
	if err != nil {
		return err
	}
	defer conn.reap(codexReapCap)
	if _, err := conn.call(ctx, "initialize", map[string]any{
		"clientInfo":   map[string]any{"name": "agent-monitor", "title": "agent-monitor", "version": "0.1.0"},
		"capabilities": map[string]any{"experimentalApi": true},
	}); err != nil {
		return err
	}
	if err := conn.notify("initialized", nil); err != nil {
		return err
	}
	_, err = conn.call(ctx, "thread/queue/add", map[string]any{
		"threadId":            threadID,
		"clientUserMessageId": newUUID(),
		"input":               codexInput(text, nil),
	})
	return err
}

func defaultCodexQueueCLI(ctx context.Context, threadID, text string) error {
	if !validCodexThreadID(threadID) {
		return errors.New("valid codex thread id is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// Equals-joined flags prevent clap from parsing leading-dash values as options.
	cmd := exec.CommandContext(ctx, codexBinaryPath(), "queue", "--thread="+threadID, "--message="+text)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("codex queue: %w: %s", err, msg)
		}
		return fmt.Errorf("codex queue: %w", err)
	}
	return nil
}

// codexQueueMessageAndWakeDesktop queues a message via RPC (or CLI fallback) and wakes Codex Desktop with zero focus steal.
func codexQueueMessageAndWakeDesktop(ctx context.Context, threadID, text string) error {
	if !validCodexThreadID(threadID) {
		return errors.New("valid codex thread id is required")
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("message text is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := codexQueueRPCFn(ctx, threadID, text); err != nil {
		if cliErr := codexQueueCLIFn(ctx, threadID, text); cliErr != nil {
			return fmt.Errorf("queue message: rpc=%v; cli=%w", err, cliErr)
		}
	}
	return codexDesktopWakeQueuedThread(ctx, threadID)
}
