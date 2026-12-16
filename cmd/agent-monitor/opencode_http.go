package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

var errOpencodeHTTPNotActive = errors.New("opencode session has no active HTTP server")

const (
	opencodeDefaultUsername = "opencode"
	opencodeHTTPBodyLimit   = 4 << 20
)

type opencodeHTTPProc struct {
	Pid      int
	Cmd      string
	PortHint int
}

type opencodeSessionTime struct {
	Created    int64 `json:"created,omitempty"`
	Updated    int64 `json:"updated,omitempty"`
	Compacting int64 `json:"compacting,omitempty"`
	Archived   int64 `json:"archived,omitempty"`
}

type opencodeFileDiff struct {
	File      string `json:"file"`
	Before    string `json:"before"`
	After     string `json:"after"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

type opencodeSessionSummary struct {
	Additions int                `json:"additions"`
	Deletions int                `json:"deletions"`
	Files     int                `json:"files"`
	Diffs     []opencodeFileDiff `json:"diffs,omitempty"`
}

type opencodeSessionRevert struct {
	MessageID string `json:"messageID"`
	PartID    string `json:"partID,omitempty"`
	Snapshot  string `json:"snapshot,omitempty"`
	Diff      string `json:"diff,omitempty"`
}

type opencodeSessionStatus struct {
	Type string `json:"type"`
}

type opencodeHTTPSessionInfo struct {
	ID        string                  `json:"id"`
	Slug      string                  `json:"slug,omitempty"`
	ProjectID string                  `json:"projectID,omitempty"`
	Directory string                  `json:"directory"`
	ParentID  string                  `json:"parentID,omitempty"`
	Title     string                  `json:"title"`
	Version   string                  `json:"version,omitempty"`
	Status    json.RawMessage         `json:"status,omitempty"`
	Time      opencodeSessionTime     `json:"time,omitempty"`
	Summary   *opencodeSessionSummary `json:"summary,omitempty"`
	Revert    *opencodeSessionRevert  `json:"revert,omitempty"`
}

func (s *opencodeHTTPSessionInfo) statusType() string {
	if s == nil || len(bytes.TrimSpace(s.Status)) == 0 {
		return ""
	}
	var str string
	if json.Unmarshal(s.Status, &str) == nil && str != "" {
		return strings.ToLower(strings.TrimSpace(str))
	}
	var obj opencodeSessionStatus
	if json.Unmarshal(s.Status, &obj) == nil && obj.Type != "" {
		return strings.ToLower(strings.TrimSpace(obj.Type))
	}
	return ""
}

type opencodeModelRef struct {
	ProviderID string `json:"providerID"`
	ModelID    string `json:"modelID"`
}

type opencodePromptPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Mime     string `json:"mime,omitempty"`
	Filename string `json:"filename,omitempty"`
	URL      string `json:"url,omitempty"`
}

type opencodePromptRequest struct {
	Parts     []opencodePromptPart `json:"parts"`
	Model     *opencodeModelRef    `json:"model,omitempty"`
	Agent     string               `json:"agent,omitempty"`
	Variant   string               `json:"variant,omitempty"`
	System    string               `json:"system,omitempty"`
	NoReply   bool                 `json:"noReply,omitempty"`
	MessageID string               `json:"messageID,omitempty"`
}

type opencodeCommandRequest struct {
	Command   string               `json:"command"`
	Arguments string               `json:"arguments"`
	Agent     string               `json:"agent,omitempty"`
	Model     string               `json:"model,omitempty"`
	Variant   string               `json:"variant,omitempty"`
	MessageID string               `json:"messageID,omitempty"`
	Parts     []opencodePromptPart `json:"parts,omitempty"`
}

type opencodeRevertRequest struct {
	MessageID string `json:"messageID"`
	PartID    string `json:"partID,omitempty"`
}

type opencodeSummarizeRequest struct {
	ProviderID string `json:"providerID"`
	ModelID    string `json:"modelID"`
	Auto       bool   `json:"auto,omitempty"`
}

type opencodeShellRequest struct {
	Agent   string            `json:"agent"`
	Command string            `json:"command"`
	Model   *opencodeModelRef `json:"model,omitempty"`
}

type opencodeTodoItem struct {
	ID       string `json:"id"`
	Content  string `json:"content"`
	Status   string `json:"status"`
	Priority string `json:"priority"`
}

type opencodeTokenCache struct {
	Read  float64 `json:"read,omitempty"`
	Write float64 `json:"write,omitempty"`
}

type opencodeMessageTokens struct {
	Input     float64            `json:"input,omitempty"`
	Output    float64            `json:"output,omitempty"`
	Reasoning float64            `json:"reasoning,omitempty"`
	Cache     opencodeTokenCache `json:"cache,omitempty"`
}

type opencodeMessageTime struct {
	Created   int64 `json:"created,omitempty"`
	Completed int64 `json:"completed,omitempty"`
}

type opencodeMessageInfo struct {
	ID         string                 `json:"id"`
	SessionID  string                 `json:"sessionID,omitempty"`
	Role       string                 `json:"role"`
	ParentID   string                 `json:"parentID,omitempty"`
	ProviderID string                 `json:"providerID,omitempty"`
	ModelID    string                 `json:"modelID,omitempty"`
	Model      *opencodeModelRef      `json:"model,omitempty"`
	Error      any                    `json:"error,omitempty"`
	Tokens     *opencodeMessageTokens `json:"tokens,omitempty"`
	Cost       float64                `json:"cost,omitempty"`
	Time       opencodeMessageTime    `json:"time,omitempty"`
}

type opencodePartTime struct {
	Start int64 `json:"start,omitempty"`
	End   int64 `json:"end,omitempty"`
}

type opencodeToolState struct {
	Status   string         `json:"status,omitempty"`
	Title    string         `json:"title,omitempty"`
	Input    map[string]any `json:"input,omitempty"`
	Output   string         `json:"output,omitempty"`
	Error    string         `json:"error,omitempty"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

type opencodeMessagePart struct {
	ID        string             `json:"id"`
	SessionID string             `json:"sessionID,omitempty"`
	MessageID string             `json:"messageID,omitempty"`
	Type      string             `json:"type"`
	Text      string             `json:"text,omitempty"`
	Tool      string             `json:"tool,omitempty"`
	CallID    string             `json:"callID,omitempty"`
	State     *opencodeToolState `json:"state,omitempty"`
	Files     []string           `json:"files,omitempty"`
	Time      opencodePartTime   `json:"time,omitempty"`
}

type opencodeHTTPMessage struct {
	Info  opencodeMessageInfo   `json:"info"`
	Parts []opencodeMessagePart `json:"parts"`
}

type opencodeQuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type opencodeQuestionInfo struct {
	Question string                   `json:"question"`
	Header   string                   `json:"header,omitempty"`
	Options  []opencodeQuestionOption `json:"options,omitempty"`
	Multiple bool                     `json:"multiple,omitempty"`
	Custom   *bool                    `json:"custom,omitempty"`
}

type opencodeToolRef struct {
	MessageID string `json:"messageID,omitempty"`
	CallID    string `json:"callID,omitempty"`
}

type opencodeHTTPQuestion struct {
	ID            string                 `json:"id"`
	SessionID     string                 `json:"sessionID"`
	Questions     []opencodeQuestionInfo `json:"questions"`
	Tool          *opencodeToolRef       `json:"tool,omitempty"`
	ToolMessageID string                 `json:"toolMessageID,omitempty"`
	ToolCallID    string                 `json:"toolCallID,omitempty"`
}

type opencodeModelLimit struct {
	Context int `json:"context,omitempty"`
	Input   int `json:"input,omitempty"`
	Output  int `json:"output,omitempty"`
}

type opencodeModelCapabilities struct {
	Temperature bool `json:"temperature,omitempty"`
	Reasoning   bool `json:"reasoning,omitempty"`
	Attachment  bool `json:"attachment,omitempty"`
	ToolCall    bool `json:"toolcall,omitempty"`
}

type opencodeProviderModel struct {
	ID           string                     `json:"id"`
	Name         string                     `json:"name"`
	Temperature  bool                       `json:"temperature,omitempty"`
	Reasoning    bool                       `json:"reasoning,omitempty"`
	Attachment   bool                       `json:"attachment,omitempty"`
	ToolCall     bool                       `json:"tool_call,omitempty"`
	Variants     map[string]any             `json:"variants,omitempty"`
	ContextSize  int                        `json:"context,omitempty"`
	InputLimit   int                        `json:"input,omitempty"`
	OutputLimit  int                        `json:"output,omitempty"`
	Limit        *opencodeModelLimit        `json:"limit,omitempty"`
	Capabilities *opencodeModelCapabilities `json:"capabilities,omitempty"`
}

// UnmarshalJSON decodes both OpenCode 1.x nested limit/capabilities and flat legacy fields.
func (m *opencodeProviderModel) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID           string                     `json:"id"`
		Name         string                     `json:"name"`
		Temperature  *bool                      `json:"temperature,omitempty"`
		Reasoning    *bool                      `json:"reasoning,omitempty"`
		Attachment   *bool                      `json:"attachment,omitempty"`
		ToolCall     *bool                      `json:"tool_call,omitempty"`
		ToolCallAlt  *bool                      `json:"toolcall,omitempty"`
		Variants     map[string]any             `json:"variants,omitempty"`
		ContextSize  int                        `json:"context,omitempty"`
		InputLimit   int                        `json:"input,omitempty"`
		OutputLimit  int                        `json:"output,omitempty"`
		Limit        *opencodeModelLimit        `json:"limit,omitempty"`
		Capabilities *opencodeModelCapabilities `json:"capabilities,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	m.ID = raw.ID
	m.Name = raw.Name
	m.Variants = raw.Variants
	m.Limit = raw.Limit
	m.Capabilities = raw.Capabilities
	m.ContextSize = raw.ContextSize
	m.InputLimit = raw.InputLimit
	m.OutputLimit = raw.OutputLimit
	if raw.Limit != nil {
		if raw.Limit.Context > 0 {
			m.ContextSize = raw.Limit.Context
		}
		if raw.Limit.Input > 0 {
			m.InputLimit = raw.Limit.Input
		}
		if raw.Limit.Output > 0 {
			m.OutputLimit = raw.Limit.Output
		}
	}
	if raw.Temperature != nil {
		m.Temperature = *raw.Temperature
	}
	if raw.Reasoning != nil {
		m.Reasoning = *raw.Reasoning
	}
	if raw.Attachment != nil {
		m.Attachment = *raw.Attachment
	}
	if raw.ToolCall != nil {
		m.ToolCall = *raw.ToolCall
	} else if raw.ToolCallAlt != nil {
		m.ToolCall = *raw.ToolCallAlt
	}
	if raw.Capabilities != nil {
		m.Temperature = raw.Capabilities.Temperature || m.Temperature
		m.Reasoning = raw.Capabilities.Reasoning || m.Reasoning
		m.Attachment = raw.Capabilities.Attachment || m.Attachment
		m.ToolCall = raw.Capabilities.ToolCall || m.ToolCall
	}
	return nil
}

type opencodeConfigProviders struct {
	Providers []opencodeProviderInfo `json:"providers"`
	Default   map[string]string      `json:"default"`
}

type opencodeProviderInfo struct {
	ID     string                           `json:"id"`
	Name   string                           `json:"name"`
	Models map[string]opencodeProviderModel `json:"models,omitempty"`
}

type opencodeProviderList struct {
	All       []opencodeProviderInfo `json:"all"`
	Default   map[string]string      `json:"default"`
	Connected []string               `json:"connected"`
}

type opencodeAgentInfo struct {
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Mode        string            `json:"mode,omitempty"`
	Native      bool              `json:"native,omitempty"`
	Hidden      bool              `json:"hidden,omitempty"`
	Variant     string            `json:"variant,omitempty"`
	Model       *opencodeModelRef `json:"model,omitempty"`
}

type opencodeCommandInfo struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Agent       string `json:"agent,omitempty"`
	Model       string `json:"model,omitempty"`
	Source      string `json:"source,omitempty"`
	Subtask     bool   `json:"subtask,omitempty"`
}

type opencodeToastRequest struct {
	Title    string `json:"title,omitempty"`
	Message  string `json:"message"`
	Variant  string `json:"variant"`
	Duration int    `json:"duration,omitempty"`
}

type opencodeSSEEvent struct {
	Type       string         `json:"type"`
	Directory  string         `json:"directory,omitempty"`
	Properties map[string]any `json:"properties,omitempty"`
}

type opencodeHTTPPermission struct {
	ID         string         `json:"id"`
	SessionID  string         `json:"sessionID"`
	Permission string         `json:"permission,omitempty"`
	Title      string         `json:"title,omitempty"`
	Pattern    string         `json:"pattern,omitempty"`
	Patterns   []string       `json:"patterns,omitempty"`
	Always     []string       `json:"always,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
	Tool       map[string]any `json:"tool,omitempty"`
}

type opencodeHTTPClient struct {
	BaseURL          string
	HTTP             *http.Client
	Username         string
	Password         string
	Directory        string
	preferReplyRoute bool
}

func newOpencodeHTTPClient(baseURL string, httpClient *http.Client) *opencodeHTTPClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	return &opencodeHTTPClient{BaseURL: strings.TrimRight(baseURL, "/"), HTTP: httpClient}
}

func newOpencodeHTTPClientFromEnv(baseURL, directory string, httpClient *http.Client) *opencodeHTTPClient {
	cl := newOpencodeHTTPClient(baseURL, httpClient)
	cl.Directory = strings.TrimSpace(directory)
	cl.preferReplyRoute = true
	if pass := os.Getenv("OPENCODE_SERVER_PASSWORD"); pass != "" {
		user := os.Getenv("OPENCODE_SERVER_USERNAME")
		if user == "" {
			user = opencodeDefaultUsername
		}
		cl.Username, cl.Password = user, pass
	}
	return cl
}

func (c *opencodeHTTPClient) WithBasicAuth(username, password string) *opencodeHTTPClient {
	cp := *c
	cp.Password = password
	if password != "" && username == "" {
		username = opencodeDefaultUsername
	}
	cp.Username = username
	cp.preferReplyRoute = true
	return &cp
}

func (c *opencodeHTTPClient) WithDirectory(dir string) *opencodeHTTPClient {
	cp := *c
	cp.Directory = strings.TrimSpace(dir)
	cp.preferReplyRoute = true
	return &cp
}

func (c *opencodeHTTPClient) withPreferReply() *opencodeHTTPClient {
	cp := *c
	cp.preferReplyRoute = true
	return &cp
}

func (c *opencodeHTTPClient) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 10 * time.Second}
}

func (c *opencodeHTTPClient) buildURL(path string, query url.Values) string {
	vals := url.Values{}
	for k, list := range query {
		for _, v := range list {
			vals.Add(k, v)
		}
	}
	if c.Directory != "" && vals.Get("directory") == "" {
		vals.Set("directory", c.Directory)
	}
	u := c.BaseURL + path
	if enc := vals.Encode(); enc != "" {
		u += "?" + enc
	}
	return u
}

func (c *opencodeHTTPClient) applyHeaders(req *http.Request) {
	if c.Password != "" {
		user := c.Username
		if user == "" {
			user = opencodeDefaultUsername
		}
		req.SetBasicAuth(user, c.Password)
	}
	if c.Directory != "" {
		req.Header.Set("x-opencode-directory", c.Directory)
	}
}

type opencodeHTTPStatusError struct {
	Method string
	Path   string
	Status int
	Body   string
}

func (e *opencodeHTTPStatusError) Error() string {
	return fmt.Sprintf("opencode %s %s %d: %s", e.Method, e.Path, e.Status, e.Body)
}

func opencodeStatusOK(code int) bool {
	return code == http.StatusOK || code == http.StatusCreated || code == http.StatusAccepted || code == http.StatusNoContent
}

func (c *opencodeHTTPClient) doJSON(ctx context.Context, method, path string, query url.Values, body any, out any) (int, []byte, error) {
	var bodyReader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.buildURL(path, query), bodyReader)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	c.applyHeaders(req)
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, opencodeHTTPBodyLimit))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if !opencodeStatusOK(resp.StatusCode) {
		return resp.StatusCode, raw, &opencodeHTTPStatusError{
			Method: method,
			Path:   path,
			Status: resp.StatusCode,
			Body:   strings.TrimSpace(string(raw)),
		}
	}
	if out != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, raw, fmt.Errorf("opencode decode %s %s: %w", method, path, err)
		}
	}
	return resp.StatusCode, raw, nil
}

func (c *opencodeHTTPClient) Probe(ctx context.Context) ([]opencodeHTTPSessionInfo, bool) {
	list, err := c.ListSessions(ctx)
	if err != nil {
		return nil, false
	}
	return list, true
}

func (c *opencodeHTTPClient) CreateSession(ctx context.Context, parentID, title string) (*opencodeHTTPSessionInfo, error) {
	payload := map[string]any{}
	if strings.TrimSpace(parentID) != "" {
		payload["parentID"] = strings.TrimSpace(parentID)
	}
	if strings.TrimSpace(title) != "" {
		payload["title"] = strings.TrimSpace(title)
	}
	var out opencodeHTTPSessionInfo
	if _, _, err := c.doJSON(ctx, http.MethodPost, "/session", nil, payload, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *opencodeHTTPClient) GetSession(ctx context.Context, sessionID string) (*opencodeHTTPSessionInfo, error) {
	var out opencodeHTTPSessionInfo
	if _, _, err := c.doJSON(ctx, http.MethodGet, "/session/"+url.PathEscape(sessionID), nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *opencodeHTTPClient) SessionStatuses(ctx context.Context) (map[string]opencodeSessionStatus, error) {
	var out map[string]opencodeSessionStatus
	if _, _, err := c.doJSON(ctx, http.MethodGet, "/session/status", nil, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *opencodeHTTPClient) ListSessions(ctx context.Context) ([]opencodeHTTPSessionInfo, error) {
	var out []opencodeHTTPSessionInfo
	if _, _, err := c.doJSON(ctx, http.MethodGet, "/session", nil, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *opencodeHTTPClient) SessionChildren(ctx context.Context, sessionID string) ([]opencodeHTTPSessionInfo, error) {
	var out []opencodeHTTPSessionInfo
	if _, _, err := c.doJSON(ctx, http.MethodGet, "/session/"+url.PathEscape(sessionID)+"/children", nil, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *opencodeHTTPClient) ListMessages(ctx context.Context, sessionID string) ([]opencodeHTTPMessage, error) {
	var out []opencodeHTTPMessage
	if _, _, err := c.doJSON(ctx, http.MethodGet, "/session/"+url.PathEscape(sessionID)+"/message", nil, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *opencodeHTTPClient) PromptAsync(ctx context.Context, sessionID string, req opencodePromptRequest) error {
	_, _, err := c.doJSON(ctx, http.MethodPost, "/session/"+url.PathEscape(sessionID)+"/prompt_async", nil, req, nil)
	return err
}

func (c *opencodeHTTPClient) SendPrompt(ctx context.Context, sessionID, text string) error {
	return c.PromptAsync(ctx, sessionID, opencodePromptRequest{
		Parts: []opencodePromptPart{{Type: "text", Text: text}},
	})
}

func (c *opencodeHTTPClient) SendCommand(ctx context.Context, sessionID string, req opencodeCommandRequest) (json.RawMessage, error) {
	_, raw, err := c.doJSON(ctx, http.MethodPost, "/session/"+url.PathEscape(sessionID)+"/command", nil, req, nil)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}

func (c *opencodeHTTPClient) Abort(ctx context.Context, sessionID string) error {
	_, _, err := c.doJSON(ctx, http.MethodPost, "/session/"+url.PathEscape(sessionID)+"/abort", nil, nil, nil)
	return err
}

func (c *opencodeHTTPClient) Fork(ctx context.Context, sessionID, messageID string) (*opencodeHTTPSessionInfo, error) {
	payload := map[string]any{}
	if strings.TrimSpace(messageID) != "" {
		payload["messageID"] = strings.TrimSpace(messageID)
	}
	var out opencodeHTTPSessionInfo
	if _, _, err := c.doJSON(ctx, http.MethodPost, "/session/"+url.PathEscape(sessionID)+"/fork", nil, payload, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *opencodeHTTPClient) Diff(ctx context.Context, sessionID, messageID string) ([]opencodeFileDiff, error) {
	var q url.Values
	if strings.TrimSpace(messageID) != "" {
		q = url.Values{"messageID": []string{strings.TrimSpace(messageID)}}
	}
	var out []opencodeFileDiff
	if _, _, err := c.doJSON(ctx, http.MethodGet, "/session/"+url.PathEscape(sessionID)+"/diff", q, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *opencodeHTTPClient) Revert(ctx context.Context, sessionID string, req opencodeRevertRequest) (*opencodeHTTPSessionInfo, error) {
	var out opencodeHTTPSessionInfo
	if _, _, err := c.doJSON(ctx, http.MethodPost, "/session/"+url.PathEscape(sessionID)+"/revert", nil, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *opencodeHTTPClient) Unrevert(ctx context.Context, sessionID string) (*opencodeHTTPSessionInfo, error) {
	var out opencodeHTTPSessionInfo
	if _, _, err := c.doJSON(ctx, http.MethodPost, "/session/"+url.PathEscape(sessionID)+"/unrevert", nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *opencodeHTTPClient) Summarize(ctx context.Context, sessionID string, req opencodeSummarizeRequest) error {
	_, _, err := c.doJSON(ctx, http.MethodPost, "/session/"+url.PathEscape(sessionID)+"/summarize", nil, req, nil)
	return err
}

func (c *opencodeHTTPClient) Shell(ctx context.Context, sessionID string, req opencodeShellRequest) (json.RawMessage, error) {
	_, raw, err := c.doJSON(ctx, http.MethodPost, "/session/"+url.PathEscape(sessionID)+"/shell", nil, req, nil)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}

func (c *opencodeHTTPClient) Todo(ctx context.Context, sessionID string) ([]opencodeTodoItem, error) {
	var out []opencodeTodoItem
	if _, _, err := c.doJSON(ctx, http.MethodGet, "/session/"+url.PathEscape(sessionID)+"/todo", nil, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func normalizeOpencodePermReply(decision string) string {
	switch strings.ToLower(strings.TrimSpace(decision)) {
	case "always":
		return "always"
	case "deny", "reject", "no":
		return "reject"
	default:
		return "once"
	}
}

func (c *opencodeHTTPClient) postModernPermissionReply(ctx context.Context, requestID, reply, message string) (int, error) {
	payload := map[string]any{"reply": reply}
	if strings.TrimSpace(message) != "" {
		payload["message"] = strings.TrimSpace(message)
	}
	code, _, err := c.doJSON(ctx, http.MethodPost, "/permission/"+url.PathEscape(requestID)+"/reply", nil, payload, nil)
	return code, err
}

func (c *opencodeHTTPClient) postLegacyPermissionReply(ctx context.Context, sessionID, permissionID, reply string) (int, error) {
	payload := map[string]any{"response": reply}
	path := "/session/" + url.PathEscape(sessionID) + "/permissions/" + url.PathEscape(permissionID)
	code, _, err := c.doJSON(ctx, http.MethodPost, path, nil, payload, nil)
	return code, err
}

// ReplyPermission answers a permission via POST /permission/{id}/reply with legacy /session/{id}/permissions/{id} fallback.
func (c *opencodeHTTPClient) ReplyPermission(ctx context.Context, sessionID, permissionID, decision, message string) error {
	reply := normalizeOpencodePermReply(decision)
	modernFirst := c.preferReplyRoute || c.Directory != "" || c.Password != "" || sessionID == "" || strings.TrimSpace(message) != ""
	if modernFirst {
		code, err := c.postModernPermissionReply(ctx, permissionID, reply, message)
		if err == nil {
			return nil
		}
		if (code != http.StatusNotFound && code != http.StatusMethodNotAllowed) || sessionID == "" {
			return err
		}
		_, fbErr := c.postLegacyPermissionReply(ctx, sessionID, permissionID, reply)
		return fbErr
	}
	code, err := c.postLegacyPermissionReply(ctx, sessionID, permissionID, reply)
	if err == nil {
		return nil
	}
	if code != http.StatusNotFound && code != http.StatusMethodNotAllowed {
		return err
	}
	_, fbErr := c.postModernPermissionReply(ctx, permissionID, reply, message)
	return fbErr
}

func (c *opencodeHTTPClient) ListPermissions(ctx context.Context) ([]opencodeHTTPPermission, error) {
	var out []opencodeHTTPPermission
	if _, _, err := c.doJSON(ctx, http.MethodGet, "/permission", nil, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *opencodeHTTPClient) ReplyQuestion(ctx context.Context, requestID string, answers [][]string) error {
	if answers == nil {
		answers = [][]string{}
	}
	_, _, err := c.doJSON(ctx, http.MethodPost, "/question/"+url.PathEscape(requestID)+"/reply", nil, map[string]any{"answers": answers}, nil)
	return err
}

func (c *opencodeHTTPClient) RejectQuestion(ctx context.Context, requestID string) error {
	_, _, err := c.doJSON(ctx, http.MethodPost, "/question/"+url.PathEscape(requestID)+"/reject", nil, nil, nil)
	return err
}

func (c *opencodeHTTPClient) ListQuestions(ctx context.Context) ([]opencodeHTTPQuestion, error) {
	var out []opencodeHTTPQuestion
	if _, _, err := c.doJSON(ctx, http.MethodGet, "/question", nil, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *opencodeHTTPClient) TUIAppendPrompt(ctx context.Context, text string) error {
	_, _, err := c.doJSON(ctx, http.MethodPost, "/tui/append-prompt", nil, map[string]any{"text": text}, nil)
	return err
}

func (c *opencodeHTTPClient) TUIClearPrompt(ctx context.Context) error {
	_, _, err := c.doJSON(ctx, http.MethodPost, "/tui/clear-prompt", nil, nil, nil)
	return err
}

func (c *opencodeHTTPClient) TUISubmitPrompt(ctx context.Context) error {
	_, _, err := c.doJSON(ctx, http.MethodPost, "/tui/submit-prompt", nil, nil, nil)
	return err
}

func (c *opencodeHTTPClient) TUISelectSession(ctx context.Context, sessionID string) error {
	_, _, err := c.doJSON(ctx, http.MethodPost, "/tui/select-session", nil, map[string]any{"sessionID": sessionID}, nil)
	return err
}

func (c *opencodeHTTPClient) TUIExecuteCommand(ctx context.Context, command string) error {
	_, _, err := c.doJSON(ctx, http.MethodPost, "/tui/execute-command", nil, map[string]any{"command": command}, nil)
	return err
}

func (c *opencodeHTTPClient) TUIShowToast(ctx context.Context, req opencodeToastRequest) error {
	if req.Variant == "" {
		req.Variant = "info"
	}
	_, _, err := c.doJSON(ctx, http.MethodPost, "/tui/show-toast", nil, req, nil)
	return err
}

func (c *opencodeHTTPClient) ListProviders(ctx context.Context) (*opencodeProviderList, error) {
	var out opencodeProviderList
	if _, _, err := c.doJSON(ctx, http.MethodGet, "/provider", nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *opencodeHTTPClient) ConfigProviders(ctx context.Context) (*opencodeConfigProviders, error) {
	var out opencodeConfigProviders
	if _, _, err := c.doJSON(ctx, http.MethodGet, "/config/providers", nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *opencodeHTTPClient) DeleteSession(ctx context.Context, sessionID string) error {
	_, _, err := c.doJSON(ctx, http.MethodDelete, "/session/"+url.PathEscape(sessionID), nil, nil, nil)
	return err
}

func (c *opencodeHTTPClient) UpdateSession(ctx context.Context, sessionID, title string) (*opencodeHTTPSessionInfo, error) {
	var out opencodeHTTPSessionInfo
	if _, _, err := c.doJSON(ctx, http.MethodPatch, "/session/"+url.PathEscape(sessionID), nil, map[string]any{"title": title}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *opencodeHTTPClient) GlobalHealth(ctx context.Context) (json.RawMessage, error) {
	_, body, err := c.doJSON(ctx, http.MethodGet, "/global/health", nil, nil, nil)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(body), nil
}

func (c *opencodeHTTPClient) TUIPublish(ctx context.Context, eventType string, properties map[string]any) error {
	payload := map[string]any{"type": eventType}
	if properties != nil {
		payload["properties"] = properties
	}
	_, _, err := c.doJSON(ctx, http.MethodPost, "/tui/publish", nil, payload, nil)
	return err
}

func (c *opencodeHTTPClient) VCS(ctx context.Context) (json.RawMessage, error) {
	_, body, err := c.doJSON(ctx, http.MethodGet, "/vcs", nil, nil, nil)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(body), nil
}

func (c *opencodeHTTPClient) FileStatus(ctx context.Context) (json.RawMessage, error) {
	_, body, err := c.doJSON(ctx, http.MethodGet, "/file/status", nil, nil, nil)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(body), nil
}

func (c *opencodeHTTPClient) ListAgents(ctx context.Context) ([]opencodeAgentInfo, error) {
	var out []opencodeAgentInfo
	if _, _, err := c.doJSON(ctx, http.MethodGet, "/agent", nil, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *opencodeHTTPClient) ListCommands(ctx context.Context) ([]opencodeCommandInfo, error) {
	var out []opencodeCommandInfo
	if _, _, err := c.doJSON(ctx, http.MethodGet, "/command", nil, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

type opencodeSSEStatusError struct {
	Path   string
	Status int
}

func (e *opencodeSSEStatusError) Error() string {
	return fmt.Sprintf("opencode SSE %s: status %d", e.Path, e.Status)
}

func (c *opencodeHTTPClient) streamEventsOnce(ctx context.Context, paths []string, onReady func(), onEvent func(opencodeSSEEvent)) error {
	var tr http.RoundTripper
	if c.HTTP != nil {
		tr = c.HTTP.Transport
	}
	streamClient := &http.Client{Transport: tr}
	for i, path := range paths {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.buildURL(path, nil), nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "text/event-stream")
		c.applyHeaders(req)
		resp, err := streamClient.Do(req)
		if err != nil {
			return err
		}
		if (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed) && i < len(paths)-1 {
			resp.Body.Close()
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return &opencodeSSEStatusError{Path: path, Status: resp.StatusCode}
		}
		if onReady != nil {
			onReady()
		}
		return parseOpencodeSSE(ctx, resp.Body, onEvent)
	}
	return errors.New("opencode SSE endpoint not available")
}

// StreamEvents reads one OpenCode SSE connection from /global/event, falling back to /event on 404/405.
func (c *opencodeHTTPClient) StreamEvents(ctx context.Context, onEvent func(opencodeSSEEvent)) error {
	return c.streamEventsOnce(ctx, []string{"/global/event", "/event"}, nil, onEvent)
}

// StreamGlobalEvents subscribes to /global/event (fallback /event) and reconnects with backoff on transient EOF.
func (c *opencodeHTTPClient) StreamGlobalEvents(ctx context.Context, handler func(opencodeSSEEvent)) error {
	return c.streamGlobalEventsReady(ctx, nil, nil, handler)
}

func (c *opencodeHTTPClient) streamGlobalEventsReady(ctx context.Context, onReady, onReconnect func(), handler func(opencodeSSEEvent)) error {
	backoff := opencodeSSEMinBackoff
	ready := false
	var lastErr error
	signalReady := func() {
		if !ready {
			ready = true
			if onReady != nil {
				onReady()
			}
			return
		}
		if onReconnect != nil {
			onReconnect()
		}
	}
	for ctx.Err() == nil {
		gotEvent := false
		err := c.streamEventsOnce(ctx, []string{"/global/event", "/event"}, signalReady, func(ev opencodeSSEEvent) {
			gotEvent = true
			backoff = opencodeSSEMinBackoff
			if handler != nil {
				handler(ev)
			}
		})
		if err != nil && !errors.Is(err, context.Canceled) {
			lastErr = err
		}
		if ctx.Err() != nil {
			if !ready && lastErr != nil {
				return lastErr
			}
			return ctx.Err()
		}
		var statusErr *opencodeSSEStatusError
		if errors.As(err, &statusErr) && (statusErr.Status == http.StatusUnauthorized || statusErr.Status == http.StatusForbidden) {
			return err
		}
		wait := backoff
		if !gotEvent {
			backoff = min(backoff*2, opencodeSSEMaxBackoff)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			if !ready && lastErr != nil {
				return lastErr
			}
			return ctx.Err()
		case <-timer.C:
		}
	}
	if !ready && lastErr != nil {
		return lastErr
	}
	return ctx.Err()
}

// parseOpencodeSSE decodes both direct /event frames and wrapped /global/event frames.
func parseOpencodeSSE(ctx context.Context, r io.Reader, onEvent func(opencodeSSEEvent)) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 2<<20)
	var dataLines []string
	flush := func() {
		if len(dataLines) == 0 {
			return
		}
		raw := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = nil
		if raw == "" {
			return
		}
		var env struct {
			Type       string         `json:"type"`
			Directory  string         `json:"directory"`
			Properties map[string]any `json:"properties"`
			Payload    *struct {
				Type       string         `json:"type"`
				Properties map[string]any `json:"properties"`
			} `json:"payload"`
		}
		if json.Unmarshal([]byte(raw), &env) != nil {
			return
		}
		ev := opencodeSSEEvent{Type: env.Type, Directory: env.Directory, Properties: env.Properties}
		if ev.Type == "" && env.Payload != nil {
			ev.Type = env.Payload.Type
			ev.Properties = env.Payload.Properties
		}
		if ev.Type != "" && onEvent != nil {
			onEvent(ev)
		}
	}
	for sc.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := strings.TrimRight(sc.Text(), "\r")
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if v, ok := strings.CutPrefix(line, "data:"); ok {
			dataLines = append(dataLines, strings.TrimPrefix(v, " "))
		}
	}
	flush()
	return sc.Err()
}

type opencodeHTTPServer struct {
	BaseURL     string
	Pid         int
	Client      *opencodeHTTPClient
	Cancel      context.CancelFunc
	Sessions    map[string]bool
	SessionDirs map[string]string
}

type opencodeHTTPManager struct {
	mu        sync.Mutex
	servers   map[string]*opencodeHTTPServer
	bySession map[string]*opencodeHTTPServer
	perms     map[string]opencodeHTTPPermission
	questions map[string]opencodeHTTPQuestion
	store     *Store
	http      *http.Client
}

func newOpencodeHTTPManager() *opencodeHTTPManager {
	return &opencodeHTTPManager{
		servers:   map[string]*opencodeHTTPServer{},
		bySession: map[string]*opencodeHTTPServer{},
		perms:     map[string]opencodeHTTPPermission{},
		questions: map[string]opencodeHTTPQuestion{},
		http:      &http.Client{Timeout: 5 * time.Second},
	}
}

var (
	opencodeHTTP          = newOpencodeHTTPManager()
	opencodeListProcsFn   = listOpencodeHTTPProcs
	opencodeListenPortsFn = findLocalListenPorts
)

func opencodeRawID(id string) string {
	tool, raw := splitAgentID(id)
	if tool == ToolOpencode || tool == "" {
		return raw
	}
	return ""
}

func (m *opencodeHTTPManager) SetStore(s *Store) {
	m.mu.Lock()
	m.store = s
	m.mu.Unlock()
}

func (m *opencodeHTTPManager) Active(id string) bool {
	raw := opencodeRawID(id)
	if raw == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bySession[raw] != nil
}

func (m *opencodeHTTPManager) ClientFor(id string) (*opencodeHTTPClient, string, error) {
	raw := opencodeRawID(id)
	if raw == "" {
		return nil, "", errOpencodeHTTPNotActive
	}
	m.mu.Lock()
	srv := m.bySession[raw]
	var dir string
	if srv != nil && srv.SessionDirs != nil {
		dir = srv.SessionDirs[raw]
	}
	m.mu.Unlock()
	if srv == nil || srv.Client == nil {
		return nil, "", errOpencodeHTTPNotActive
	}
	cl := srv.Client.withPreferReply()
	if dir != "" {
		cl = cl.WithDirectory(dir)
	}
	return cl, raw, nil
}

func (m *opencodeHTTPManager) Send(id, text string) error {
	cl, raw, err := m.ClientFor(id)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return cl.SendPrompt(ctx, raw, text)
}

func (m *opencodeHTTPManager) ReplyPermission(id, permissionID, decision, message string) error {
	cl, raw, err := m.ClientFor(id)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := cl.ReplyPermission(ctx, raw, permissionID, decision, message); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.perms, permissionID)
	m.mu.Unlock()
	return nil
}

func (m *opencodeHTTPManager) ReplyQuestion(id, requestID string, answers [][]string) error {
	cl, _, err := m.ClientFor(id)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := cl.ReplyQuestion(ctx, requestID, answers); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.questions, requestID)
	m.mu.Unlock()
	return nil
}

func (m *opencodeHTTPManager) RejectQuestion(id, requestID string) error {
	cl, _, err := m.ClientFor(id)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := cl.RejectQuestion(ctx, requestID); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.questions, requestID)
	m.mu.Unlock()
	return nil
}

func (m *opencodeHTTPManager) Abort(id string) error {
	cl, raw, err := m.ClientFor(id)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return cl.Abort(ctx, raw)
}

func (m *opencodeHTTPManager) PendingPermissions(id string) []opencodeHTTPPermission {
	raw := opencodeRawID(id)
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []opencodeHTTPPermission
	for _, p := range m.perms {
		if raw == "" || p.SessionID == raw {
			out = append(out, p)
		}
	}
	return out
}

func (m *opencodeHTTPManager) PendingQuestions(id string) []opencodeHTTPQuestion {
	raw := opencodeRawID(id)
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []opencodeHTTPQuestion
	for _, q := range m.questions {
		if raw == "" || q.SessionID == raw {
			out = append(out, q)
		}
	}
	return out
}

func (m *opencodeHTTPManager) AttachServer(baseURL string, pid int, sessions []opencodeHTTPSessionInfo) *opencodeHTTPServer {
	baseURL = strings.TrimRight(baseURL, "/")
	m.mu.Lock()
	srv := m.servers[baseURL]
	started := false
	if srv == nil {
		ctx, cancel := context.WithCancel(context.Background())
		srv = &opencodeHTTPServer{
			BaseURL:     baseURL,
			Pid:         pid,
			Client:      newOpencodeHTTPClientFromEnv(baseURL, "", m.http),
			Cancel:      cancel,
			Sessions:    map[string]bool{},
			SessionDirs: map[string]string{},
		}
		m.servers[baseURL] = srv
		started = true
		go m.followServer(ctx, srv)
	}
	for _, s := range sessions {
		if s.ID == "" {
			continue
		}
		srv.Sessions[s.ID] = true
		if s.Directory != "" {
			srv.SessionDirs[s.ID] = s.Directory
		}
		m.bySession[s.ID] = srv
	}
	st := m.store
	m.mu.Unlock()
	for _, s := range sessions {
		if s.ID == "" {
			continue
		}
		if s.ParentID != "" {
			opencodeNoteParent(st, s.ID, s.ParentID, s.Title, s.Directory, s.Time.Created, s.Time.Updated)
		}
		if st != nil {
			in := UpsertInput{
				Tool: ToolOpencode, SessionID: s.ID,
				Cwd: s.Directory, HasCwd: s.Directory != "",
				Pid: pid, HasPid: pid > 0,
				EventKind: "http-discover",
			}
			if s.Title != "" && !opencodeDefaultTitle(s.Title) {
				in.Title, in.HasTitle = s.Title, true
			}
			st.Upsert(in)
		}
	}
	_ = started
	return srv
}

func (m *opencodeHTTPManager) DetachServer(baseURL string) {
	baseURL = strings.TrimRight(baseURL, "/")
	m.mu.Lock()
	srv, ok := m.servers[baseURL]
	if ok {
		delete(m.servers, baseURL)
		for sid := range srv.Sessions {
			if m.bySession[sid] == srv {
				delete(m.bySession, sid)
			}
		}
		if srv.Cancel != nil {
			srv.Cancel()
		}
	}
	m.mu.Unlock()
}

const (
	opencodeSSEMinBackoff  = 250 * time.Millisecond
	opencodeSSEMaxBackoff  = 5 * time.Second
	opencodeSSEMaxFailures = 3
)

func (m *opencodeHTTPManager) removeServerIfMatch(srv *opencodeHTTPServer) {
	m.mu.Lock()
	if m.servers[srv.BaseURL] == srv {
		delete(m.servers, srv.BaseURL)
		for sid := range srv.Sessions {
			if m.bySession[sid] == srv {
				delete(m.bySession, sid)
			}
		}
	}
	m.mu.Unlock()
}

func (m *opencodeHTTPManager) followServer(ctx context.Context, srv *opencodeHTTPServer) {
	defer m.removeServerIfMatch(srv)
	backoff := opencodeSSEMinBackoff
	consecErrs := 0
	for ctx.Err() == nil {
		gotEvent := false
		err := srv.Client.StreamEvents(ctx, func(ev opencodeSSEEvent) {
			gotEvent = true
			backoff = opencodeSSEMinBackoff
			consecErrs = 0
			m.HandleEvent(srv, ev)
		})
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			consecErrs = 0
		} else {
			consecErrs++
			if consecErrs >= opencodeSSEMaxFailures {
				probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				_, ok := srv.Client.Probe(probeCtx)
				cancel()
				if !ok {
					return
				}
			}
		}
		wait := backoff
		if !gotEvent {
			backoff = min(backoff*2, opencodeSSEMaxBackoff)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func ocPropStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func ocPropStrSlice(m map[string]any, key string) []string {
	switch raw := m[key].(type) {
	case []string:
		out := make([]string, 0, len(raw))
		for _, s := range raw {
			if s != "" {
				out = append(out, s)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func ocEventSessionID(ev opencodeSSEEvent) string {
	if s := ocPropStr(ev.Properties, "sessionID", "sessionId"); s != "" {
		return s
	}
	if info, ok := ev.Properties["info"].(map[string]any); ok {
		if s := ocPropStr(info, "sessionID", "sessionId"); s != "" {
			return s
		}
		if strings.HasPrefix(ev.Type, "session.") {
			if s := ocPropStr(info, "id"); s != "" {
				return s
			}
		}
	}
	if part, ok := ev.Properties["part"].(map[string]any); ok {
		if s := ocPropStr(part, "sessionID", "sessionId"); s != "" {
			return s
		}
	}
	return ""
}

func decodeOpencodeQuestionEvent(props map[string]any, sessionID string) opencodeHTTPQuestion {
	q := opencodeHTTPQuestion{
		ID:        ocPropStr(props, "id", "requestID"),
		SessionID: sessionID,
	}
	if tool, ok := props["tool"].(map[string]any); ok {
		q.ToolMessageID = ocPropStr(tool, "messageID")
		q.ToolCallID = ocPropStr(tool, "callID")
	}
	if rawQ, ok := props["questions"]; ok {
		if b, err := json.Marshal(rawQ); err == nil {
			_ = json.Unmarshal(b, &q.Questions)
		}
	}
	return q
}

func (m *opencodeHTTPManager) HandleEvent(srv *opencodeHTTPServer, ev opencodeSSEEvent) {
	sessionID := ocEventSessionID(ev)
	m.mu.Lock()
	if sessionID != "" && srv != nil {
		srv.Sessions[sessionID] = true
		if ev.Directory != "" && srv.SessionDirs != nil {
			srv.SessionDirs[sessionID] = ev.Directory
		}
		m.bySession[sessionID] = srv
	}
	st := m.store
	m.mu.Unlock()

	if sessionID == "" {
		return
	}
	switch ev.Type {
	case "session.created", "session.updated":
		info, _ := ev.Properties["info"].(map[string]any)
		dir := firstOf(ocPropStr(info, "directory"), ev.Directory)
		title := ocPropStr(info, "title")
		parentID := ocPropStr(info, "parentID", "parentId")
		if dir != "" && srv != nil {
			m.mu.Lock()
			if srv.SessionDirs != nil {
				srv.SessionDirs[sessionID] = dir
			}
			m.mu.Unlock()
		}
		if parentID != "" {
			var created, updated int64
			if tm, ok := info["time"].(map[string]any); ok {
				if v, ok := tm["created"].(float64); ok {
					created = int64(v)
				}
				if v, ok := tm["updated"].(float64); ok {
					updated = int64(v)
				}
			}
			opencodeNoteParent(st, sessionID, parentID, title, dir, created, updated)
		}
		if st != nil {
			in := UpsertInput{
				Tool: ToolOpencode, SessionID: sessionID,
				Cwd: dir, HasCwd: dir != "",
				EventKind: ev.Type,
			}
			if title != "" && !opencodeDefaultTitle(title) {
				in.Title, in.HasTitle = title, true
			}
			st.Upsert(in)
		}
	case "session.status":
		status, _ := ev.Properties["status"].(map[string]any)
		kind := ocPropStr(status, "type")
		if st != nil {
			switch kind {
			case "busy", "running", "retry":
				st.SetState(ToolOpencode, sessionID, StateRunning, "")
			case "idle":
				st.SetState(ToolOpencode, sessionID, StateAwaitingInput, "")
			}
		}
	case "session.idle":
		if st != nil {
			st.SetState(ToolOpencode, sessionID, StateAwaitingInput, "")
		}
	case "session.error":
		if st != nil {
			st.SetState(ToolOpencode, sessionID, StateAwaitingInput, ocExtractError(ev.Properties["error"]))
		}
	case "message.updated", "message.part.updated", "message.part.delta":
		if st != nil {
			st.Upsert(UpsertInput{
				Tool: ToolOpencode, SessionID: sessionID,
				State: StateRunning, HasState: true,
				EventKind: "sse",
			})
		}
	case "permission.updated", "permission.asked":
		permID := ocPropStr(ev.Properties, "id", "permissionID", "requestID")
		permName := ocPropStr(ev.Properties, "permission", "type")
		title := firstOf(ocPropStr(ev.Properties, "title", "permission", "type"), "OpenCode permission required")
		patterns := ocPropStrSlice(ev.Properties, "patterns")
		always := ocPropStrSlice(ev.Properties, "always")
		meta, _ := ev.Properties["metadata"].(map[string]any)
		pat := ocPropStr(ev.Properties, "pattern")
		if pat == "" && len(patterns) > 0 {
			pat = patterns[0]
		}
		if permID != "" {
			m.mu.Lock()
			m.perms[permID] = opencodeHTTPPermission{
				ID: permID, SessionID: sessionID, Permission: permName,
				Title: title, Pattern: pat, Patterns: patterns, Always: always, Metadata: meta,
			}
			m.mu.Unlock()
		}
		if st != nil {
			st.SetState(ToolOpencode, sessionID, StateAwaitingPermission, title)
		}
	case "permission.replied":
		permID := ocPropStr(ev.Properties, "permissionID", "requestID", "id")
		if permID != "" {
			m.mu.Lock()
			delete(m.perms, permID)
			m.mu.Unlock()
		}
		if st != nil {
			st.SetState(ToolOpencode, sessionID, StateRunning, "")
		}
	case "question.asked":
		q := decodeOpencodeQuestionEvent(ev.Properties, sessionID)
		summary := "OpenCode question"
		if len(q.Questions) > 0 && q.Questions[0].Question != "" {
			summary = q.Questions[0].Question
		}
		if q.ID != "" {
			m.mu.Lock()
			m.questions[q.ID] = q
			m.mu.Unlock()
		}
		if st != nil {
			st.SetState(ToolOpencode, sessionID, StateAwaitingInput, summary)
		}
	case "question.replied", "question.rejected":
		reqID := ocPropStr(ev.Properties, "requestID", "id")
		if reqID != "" {
			m.mu.Lock()
			delete(m.questions, reqID)
			m.mu.Unlock()
		}
		if st != nil {
			st.SetState(ToolOpencode, sessionID, StateRunning, "")
		}
	case "todo.updated", "session.compacted", "vcs.branch.updated":
		publishV3("opencode", sid(ToolOpencode, sessionID), map[string]any{
			"event":      ev.Type,
			"sessionId":  sessionID,
			"properties": ev.Properties,
		})
	}
}

func ocExtractError(raw any) string {
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]any:
		if data, ok := v["data"].(map[string]any); ok {
			if msg := ocPropStr(data, "message", "error"); msg != "" {
				return msg
			}
		}
		if msg := ocPropStr(v, "message", "error", "name"); msg != "" {
			return msg
		}
	}
	return ""
}

func (m *opencodeHTTPManager) Scan() {
	procs := opencodeListProcsFn()
	live := map[string]bool{}
	for _, p := range procs {
		ports := opencodeListenPortsFn(p.Pid)
		if p.PortHint > 0 {
			has := false
			for _, pt := range ports {
				if pt == p.PortHint {
					has = true
					break
				}
			}
			if !has {
				ports = append(ports, p.PortHint)
			}
		}
		for _, port := range ports {
			baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
			if live[baseURL] {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			sessions, ok := newOpencodeHTTPClientFromEnv(baseURL, "", m.http).Probe(ctx)
			cancel()
			if !ok {
				continue
			}
			live[baseURL] = true
			m.AttachServer(baseURL, p.Pid, sessions)
		}
	}
	m.mu.Lock()
	var stale []string
	for u := range m.servers {
		if !live[u] {
			stale = append(stale, u)
		}
	}
	m.mu.Unlock()
	for _, u := range stale {
		m.DetachServer(u)
	}
}

func parseOpencodeProcLine(line string) (opencodeHTTPProc, bool) {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return opencodeHTTPProc{}, false
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 {
		return opencodeHTTPProc{}, false
	}
	args := fields[1:]
	isOpencode := false
	for i := 0; i < min(len(args), 3); i++ {
		if filepath.Base(args[i]) == "opencode" {
			isOpencode = true
			break
		}
	}
	if !isOpencode {
		return opencodeHTTPProc{}, false
	}
	hasHTTPFlag := false
	portHint := 0
	for i, a := range args {
		switch {
		case a == "serve" || a == "web":
			hasHTTPFlag = true
		case a == "--hostname" || strings.HasPrefix(a, "--hostname="):
			hasHTTPFlag = true
		case a == "--mdns" || strings.HasPrefix(a, "--mdns="):
			hasHTTPFlag = true
		case a == "--port" && i+1 < len(args):
			hasHTTPFlag = true
			if n, err := strconv.Atoi(args[i+1]); err == nil && n > 0 && n <= 65535 {
				portHint = n
			}
		case strings.HasPrefix(a, "--port="):
			hasHTTPFlag = true
			if n, err := strconv.Atoi(strings.TrimPrefix(a, "--port=")); err == nil && n > 0 && n <= 65535 {
				portHint = n
			}
		}
	}
	if !hasHTTPFlag {
		return opencodeHTTPProc{}, false
	}
	return opencodeHTTPProc{Pid: pid, Cmd: strings.Join(args, " "), PortHint: portHint}, true
}

func listOpencodeHTTPProcs() []opencodeHTTPProc {
	out, err := exec.Command("ps", "-axo", "pid=,command=").Output()
	if err != nil {
		return nil
	}
	var res []opencodeHTTPProc
	for _, line := range strings.Split(string(out), "\n") {
		if p, ok := parseOpencodeProcLine(line); ok {
			res = append(res, p)
		}
	}
	return res
}

func parseListenPorts(lsofOut string) []int {
	seen := map[int]bool{}
	var ports []int
	for _, line := range strings.Split(lsofOut, "\n") {
		if !strings.HasPrefix(line, "n") {
			continue
		}
		addr := strings.TrimPrefix(line, "n")
		idx := strings.LastIndexByte(addr, ':')
		if idx < 0 {
			continue
		}
		host := strings.TrimSpace(addr[:idx])
		if host != "127.0.0.1" && host != "[::1]" && host != "localhost" && host != "*" {
			continue
		}
		p, err := strconv.Atoi(strings.TrimSpace(addr[idx+1:]))
		if err != nil || p <= 0 || p > 65535 || seen[p] {
			continue
		}
		seen[p] = true
		ports = append(ports, p)
	}
	return ports
}

func findLocalListenPorts(pid int) []int {
	out, err := exec.Command("lsof", "-nP", "-a", "-p", strconv.Itoa(pid), "-iTCP", "-sTCP:LISTEN", "-Fn").Output()
	if err != nil {
		return nil
	}
	return parseListenPorts(string(out))
}

func startOpencodeHTTPAdapter(s *Store) {
	opencodeHTTP.SetStore(s)
	go func() {
		opencodeHTTP.Scan()
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for range t.C {
			opencodeHTTP.Scan()
		}
	}()
}
