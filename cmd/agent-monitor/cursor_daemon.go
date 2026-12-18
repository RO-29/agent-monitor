package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	cursorDaemonAgentHostService    = "agent.v1.AgentHostService"
	cursorDaemonMemoryService       = "agent.v1.AgentHostMemoryService"
	cursorDaemonConnectProtocolVer  = "1"
	cursorDaemonMaxFrameBytes       = 16 << 20
	cursorDaemonMaxUnaryRespBytes   = 16 << 20
	cursorDaemonDefaultDialTimeout  = 2 * time.Second
	cursorDaemonDefaultUnaryTimeout = 15 * time.Second
	cursorDaemonDefaultStartTimeout = 15 * time.Second
	cursorDaemonDefaultStopTimeout  = 5 * time.Second
	cursorDaemonMaxUnixSockPathLen  = 103

	cursorDaemonEnvAllowAPIKeyFallback = "AGENT_HOST_DAEMON_ALLOW_ENV_API_KEY_FALLBACK"
	cursorDaemonEnvGrokBuildAPIKey     = "GROK_BUILD_API_KEY"
	cursorDaemonEnvCursorAPIKey        = "CURSOR_API_KEY"
)

// Connect-RPC canonical error codes used by agent-host-daemon.
const (
	CursorDaemonCodeCanceled           = "canceled"
	CursorDaemonCodeUnknown            = "unknown"
	CursorDaemonCodeInvalidArgument    = "invalid_argument"
	CursorDaemonCodeDeadlineExceeded   = "deadline_exceeded"
	CursorDaemonCodeNotFound           = "not_found"
	CursorDaemonCodeAlreadyExists      = "already_exists"
	CursorDaemonCodePermissionDenied   = "permission_denied"
	CursorDaemonCodeResourceExhausted  = "resource_exhausted"
	CursorDaemonCodeFailedPrecondition = "failed_precondition"
	CursorDaemonCodeAborted            = "aborted"
	CursorDaemonCodeOutOfRange         = "out_of_range"
	CursorDaemonCodeUnimplemented      = "unimplemented"
	CursorDaemonCodeInternal           = "internal"
	CursorDaemonCodeUnavailable        = "unavailable"
	CursorDaemonCodeDataLoss           = "data_loss"
	CursorDaemonCodeUnauthenticated    = "unauthenticated"
)

// Proto3 enum string constants verified verbatim from daemon.cjs.
const (
	CursorDaemonInteractionStatusUnspecified     = "AGENT_HOST_INTERACTION_RESPONSE_STATUS_UNSPECIFIED"
	CursorDaemonInteractionStatusAccepted        = "AGENT_HOST_INTERACTION_RESPONSE_STATUS_ACCEPTED"
	CursorDaemonInteractionStatusAlreadyResolved = "AGENT_HOST_INTERACTION_RESPONSE_STATUS_ALREADY_RESOLVED"
	CursorDaemonInteractionStatusNotFound        = "AGENT_HOST_INTERACTION_RESPONSE_STATUS_NOT_FOUND"

	CursorDaemonSendDeliveryUnspecified = "AGENT_HOST_SEND_DELIVERY_UNSPECIFIED"
	CursorDaemonSendDeliveryQueue       = "AGENT_HOST_SEND_DELIVERY_QUEUE"
	CursorDaemonSendDeliveryNow         = "AGENT_HOST_SEND_DELIVERY_NOW"
	CursorDaemonSendDeliverySteered     = "AGENT_HOST_SEND_DELIVERY_STEERED"
	CursorDaemonSendDeliveryInterrupted = "AGENT_HOST_SEND_DELIVERY_INTERRUPTED"

	CursorDaemonSessionStatusUnspecified   = "AGENT_HOST_SESSION_STATUS_UNSPECIFIED"
	CursorDaemonSessionStatusIdle          = "AGENT_HOST_SESSION_STATUS_IDLE"
	CursorDaemonSessionStatusRunning       = "AGENT_HOST_SESSION_STATUS_RUNNING"
	CursorDaemonSessionStatusAwaitingInput = "AGENT_HOST_SESSION_STATUS_AWAITING_INPUT"

	CursorDaemonTurnOutcomeUnspecified = "AGENT_HOST_TURN_OUTCOME_UNSPECIFIED"
	CursorDaemonTurnOutcomeCompleted   = "AGENT_HOST_TURN_OUTCOME_COMPLETED"
	CursorDaemonTurnOutcomeInterrupted = "AGENT_HOST_TURN_OUTCOME_INTERRUPTED"
	CursorDaemonTurnOutcomeFailed      = "AGENT_HOST_TURN_OUTCOME_FAILED"

	CursorDaemonInterruptUserStop    = "AGENT_HOST_TURN_INTERRUPT_INITIATOR_USER_STOP"
	CursorDaemonInterruptFollowUp    = "AGENT_HOST_TURN_INTERRUPT_INITIATOR_FOLLOW_UP"
	CursorDaemonInterruptClientError = "AGENT_HOST_TURN_INTERRUPT_INITIATOR_CLIENT_ERROR"
	CursorDaemonInterruptHost        = "AGENT_HOST_TURN_INTERRUPT_INITIATOR_HOST"

	CursorDaemonMcpElicitationAccept  = "ACTION_ACCEPT"
	CursorDaemonMcpElicitationDecline = "ACTION_DECLINE"
	CursorDaemonMcpElicitationCancel  = "ACTION_CANCEL"

	CursorDaemonApprovalOpUnspecified = "AGENT_HOST_APPROVAL_OPERATION_TYPE_UNSPECIFIED"
	CursorDaemonApprovalOpWrite       = "AGENT_HOST_APPROVAL_OPERATION_TYPE_WRITE"
	CursorDaemonApprovalOpRead        = "AGENT_HOST_APPROVAL_OPERATION_TYPE_READ"
	CursorDaemonApprovalOpShell       = "AGENT_HOST_APPROVAL_OPERATION_TYPE_SHELL"
	CursorDaemonApprovalOpDelete      = "AGENT_HOST_APPROVAL_OPERATION_TYPE_DELETE"
	CursorDaemonApprovalOpMcp         = "AGENT_HOST_APPROVAL_OPERATION_TYPE_MCP"
)

// CursorDaemonProtocolMode selects HTTP wire protocol over the Unix socket.
type CursorDaemonProtocolMode string

const (
	CursorDaemonProtocolH2C   CursorDaemonProtocolMode = "h2c"
	CursorDaemonProtocolHTTP1 CursorDaemonProtocolMode = "http1"
	CursorDaemonProtocolAuto  CursorDaemonProtocolMode = "auto"
)

// CursorDaemonAuthMode configures how the supervisor authenticates daemon.cjs.
type CursorDaemonAuthMode string

const (
	CursorDaemonAuthPushed    CursorDaemonAuthMode = "pushed"
	CursorDaemonAuthAPIKeyEnv CursorDaemonAuthMode = "api_key_env"
)

var (
	// ErrCursorDaemonFrameTooLarge reports a Connect stream frame over the size cap.
	ErrCursorDaemonFrameTooLarge = errors.New("connect stream frame exceeds maximum size")
	// ErrCursorDaemonStopStream lets a stream callback end reading cleanly without error.
	ErrCursorDaemonStopStream = errors.New("stop stream")
	// ErrCursorDaemonNoRuntime reports no bundled Grok Build or Cursor daemon runtime.
	ErrCursorDaemonNoRuntime = errors.New("no bundled agent-host-daemon runtime found")
)

// CursorDaemonInt64 encodes as a proto3 JSON string and decodes string or number.
type CursorDaemonInt64 int64

func (n CursorDaemonInt64) MarshalJSON() ([]byte, error) {
	return json.Marshal(strconv.FormatInt(int64(n), 10))
}

func (n *CursorDaemonInt64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*n = 0
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		if s == "" {
			*n = 0
			return nil
		}
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return err
		}
		*n = CursorDaemonInt64(v)
		return nil
	}
	v, err := strconv.ParseInt(string(trimmed), 10, 64)
	if err != nil {
		return err
	}
	*n = CursorDaemonInt64(v)
	return nil
}

// CursorDaemonRPCError captures a Connect-RPC error envelope without secrets.
type CursorDaemonRPCError struct {
	Procedure  string          `json:"procedure,omitempty"`
	HTTPStatus int             `json:"httpStatus,omitempty"`
	Code       string          `json:"code,omitempty"`
	Message    string          `json:"message,omitempty"`
	Details    json.RawMessage `json:"details,omitempty"`
}

func (e *CursorDaemonRPCError) Error() string {
	if e == nil {
		return "<nil>"
	}
	code := e.Code
	if code == "" && e.HTTPStatus > 0 {
		code = fmt.Sprintf("http_%d", e.HTTPStatus)
	}
	if code == "" {
		code = CursorDaemonCodeUnknown
	}
	if e.Message != "" {
		return fmt.Sprintf("cursor-daemon %s (%s): %s", e.Procedure, code, e.Message)
	}
	return fmt.Sprintf("cursor-daemon %s (%s)", e.Procedure, code)
}

// IsCursorDaemonUnimplemented reports whether err indicates an unimplemented RPC.
func IsCursorDaemonUnimplemented(err error) bool {
	var rpcErr *CursorDaemonRPCError
	if !errors.As(err, &rpcErr) {
		return false
	}
	return rpcErr.Code == CursorDaemonCodeUnimplemented ||
		rpcErr.HTTPStatus == http.StatusNotFound ||
		rpcErr.HTTPStatus == http.StatusNotImplemented
}

// CursorDaemonEmpty represents an empty protobuf message.
type CursorDaemonEmpty struct{}

// CursorDaemonGetInfoRequest maps agent.v1.GetAgentHostDaemonInfoRequest.
type CursorDaemonGetInfoRequest struct {
	ExpectedAPISchemaRevision string `json:"expectedApiSchemaRevision,omitempty"`
	DesiredLocalLoopEnabled   bool   `json:"desiredLocalLoopEnabled,omitempty"`
	AllowNewerSchema          *bool  `json:"allowNewerSchema,omitempty"`
}

// CursorDaemonExitInfo maps agent.v1.AgentHostDaemonExit.
type CursorDaemonExitInfo struct {
	Reason                string            `json:"reason,omitempty"`
	PID                   uint32            `json:"pid,omitempty"`
	ExitedAtMs            CursorDaemonInt64 `json:"exitedAtMs,omitempty"`
	InterruptedSessionIDs []string          `json:"interruptedSessionIds,omitempty"`
	PausedGoalSessionIDs  []string          `json:"pausedGoalSessionIds,omitempty"`
	StoppedShellCount     uint32            `json:"stoppedShellCount,omitempty"`
	StopFinished          bool              `json:"stopFinished,omitempty"`
	SurvivingShellCount   uint32            `json:"survivingShellCount,omitempty"`
}

// CursorDaemonStartupReport maps agent.v1.AgentHostDaemonStartupReport.
type CursorDaemonStartupReport struct {
	EnteredMs              uint32          `json:"enteredMs,omitempty"`
	ListeningMs            uint32          `json:"listeningMs,omitempty"`
	ReconcileMs            uint32          `json:"reconcileMs,omitempty"`
	ReconcileDirs          uint32          `json:"reconcileDirs,omitempty"`
	ReconcileLongestSliceM uint32          `json:"reconcileLongestSliceMs,omitempty"`
	Predecessor            json.RawMessage `json:"predecessor,omitempty"`
}

// CursorDaemonInfo maps agent.v1.GetAgentHostDaemonInfoResponse.
type CursorDaemonInfo struct {
	DaemonVersion             string                     `json:"daemonVersion,omitempty"`
	APISchemaRevision         string                     `json:"apiSchemaRevision,omitempty"`
	LocalLoopEnabled          bool                       `json:"localLoopEnabled,omitempty"`
	ListenAddress             string                     `json:"listenAddress,omitempty"`
	ProcessPID                uint32                     `json:"processPid,omitempty"`
	RunningSessionCount       uint32                     `json:"runningSessionCount,omitempty"`
	BuildIdentity             string                     `json:"buildIdentity,omitempty"`
	Capabilities              []string                   `json:"capabilities,omitempty"`
	APIEndpoint               string                     `json:"apiEndpoint,omitempty"`
	PreviousExit              *CursorDaemonExitInfo      `json:"previousExit,omitempty"`
	StartupReport             *CursorDaemonStartupReport `json:"startupReport,omitempty"`
	OrbitBuild                *bool                      `json:"orbitBuild,omitempty"`
	ClientType                string                     `json:"clientType,omitempty"`
	ClientVersion             string                     `json:"clientVersion,omitempty"`
	ForwardedFeatureGateNames []string                   `json:"forwardedFeatureGateNames,omitempty"`
}

// CursorDaemonProxySettings maps agent.v1.AgentHostClientProxySettings.
type CursorDaemonProxySettings struct {
	ProxyURL           string `json:"proxyUrl,omitempty"`
	Direct             bool   `json:"direct,omitempty"`
	ProxyAuthorization string `json:"proxyAuthorization,omitempty"`
}

// CursorDaemonUpdateAuthRequest maps agent.v1.UpdateAgentHostDaemonAuthRequest.
type CursorDaemonUpdateAuthRequest struct {
	AccessToken        string                     `json:"accessToken,omitempty"`
	IssuedAtMs         CursorDaemonInt64          `json:"issuedAtMs,omitempty"`
	ExpiresAtMs        *CursorDaemonInt64         `json:"expiresAtMs,omitempty"`
	ClientInstanceID   string                     `json:"clientInstanceId,omitempty"`
	SignedOut          bool                       `json:"signedOut,omitempty"`
	SelectedTeamID     *int32                     `json:"selectedTeamId,omitempty"`
	ProxySettings      *CursorDaemonProxySettings `json:"proxySettings,omitempty"`
	PushesTeamSettings bool                       `json:"pushesTeamSettings,omitempty"`
}

// CursorDaemonUpdateAuthResponse maps agent.v1.UpdateAgentHostDaemonAuthResponse.
type CursorDaemonUpdateAuthResponse struct {
	Accepted        bool   `json:"accepted,omitempty"`
	RejectionReason string `json:"rejectionReason,omitempty"`
	PrivacyMode     string `json:"privacyMode,omitempty"`
}

// CursorDaemonShutdownRequest maps agent.v1.ShutdownAgentHostDaemonRequest.
type CursorDaemonShutdownRequest struct {
	Reason              string `json:"reason,omitempty"`
	OnlyIfIdle          bool   `json:"onlyIfIdle,omitempty"`
	OnlyIfNoRunningWork bool   `json:"onlyIfNoRunningWork,omitempty"`
	EndShells           bool   `json:"endShells,omitempty"`
	StopLimitMs         uint32 `json:"stopLimitMs,omitempty"`
}

// CursorDaemonShutdownResponse maps agent.v1.ShutdownAgentHostDaemonResponse.
type CursorDaemonShutdownResponse struct {
	ShutdownScheduled bool `json:"shutdownScheduled,omitempty"`
}

// CursorDaemonWorkspace maps agent.v1.AgentHostWorkspace.
type CursorDaemonWorkspace struct {
	WorkspacePaths   []string `json:"workspacePaths,omitempty"`
	WorktreeMainPath string   `json:"worktreeMainPath,omitempty"`
	DisplayPath      string   `json:"displayPath,omitempty"`
}

// CursorDaemonModelParamValue maps agent.v1.RequestedModel.ModelParameterValue.
type CursorDaemonModelParamValue struct {
	ID    string `json:"id,omitempty"`
	Value string `json:"value,omitempty"`
}

// CursorDaemonRequestedModel maps agent.v1.AgentHostRequestedModel and RequestedModel.
type CursorDaemonRequestedModel struct {
	ModelID      string                        `json:"modelId,omitempty"`
	MaxMode      bool                          `json:"maxMode,omitempty"`
	Parameters   []CursorDaemonModelParamValue `json:"parameters,omitempty"`
	BuiltInModel bool                          `json:"builtInModel,omitempty"`
}

// CursorDaemonSessionOptions maps agent.v1.AgentHostSessionOptions.
type CursorDaemonSessionOptions struct {
	WorkspacePaths             []string `json:"workspacePaths,omitempty"`
	WorktreeMainPath           string   `json:"worktreeMainPath,omitempty"`
	IsGlassRoot                *bool    `json:"isGlassRoot,omitempty"`
	HostedMCPRoutingEnabled    *bool    `json:"hostedMcpRoutingEnabled,omitempty"`
	ProjectDir                 string   `json:"projectDir,omitempty"`
	RequestContextCache        *bool    `json:"requestContextCache,omitempty"`
	SessionWarmupQueueDisabled *bool    `json:"sessionWarmupQueueDisabled,omitempty"`
}

// CursorDaemonLocalSession maps agent.v1.AgentHostLocalSession.
type CursorDaemonLocalSession struct {
	Project       json.RawMessage `json:"project,omitempty"`
	ProjectWorker json.RawMessage `json:"projectWorker,omitempty"`
}

// CursorDaemonCreateSessionRequest maps agent.v1.CreateAgentHostSessionRequest.
type CursorDaemonCreateSessionRequest struct {
	SessionID        string                      `json:"sessionId,omitempty"`
	InitialHistory   json.RawMessage             `json:"initialHistory,omitempty"`
	SessionOptions   *CursorDaemonSessionOptions `json:"sessionOptions,omitempty"`
	ClientInstanceID string                      `json:"clientInstanceId,omitempty"`
	SideChat         json.RawMessage             `json:"sideChat,omitempty"`
	Local            *CursorDaemonLocalSession   `json:"local,omitempty"`
	Cloud            json.RawMessage             `json:"cloud,omitempty"`
}

// CursorDaemonCreateSessionResponse maps agent.v1.CreateAgentHostSessionResponse.
type CursorDaemonCreateSessionResponse struct{}

// CursorDaemonForkSessionRequest maps agent.v1.ForkAgentHostSessionRequest.
type CursorDaemonForkSessionRequest struct {
	SessionID         string                      `json:"sessionId,omitempty"`
	ThroughTurnID     string                      `json:"throughTurnId,omitempty"`
	Workspace         *CursorDaemonWorkspace      `json:"workspace,omitempty"`
	ParentSessionID   string                      `json:"parentSessionId,omitempty"`
	ClearWorkingState bool                        `json:"clearWorkingState,omitempty"`
	ForkSessionID     string                      `json:"forkSessionId,omitempty"`
	RequestedModel    *CursorDaemonRequestedModel `json:"requestedModel,omitempty"`
	Mode              string                      `json:"mode,omitempty"`
	Title             string                      `json:"title,omitempty"`
}

// CursorDaemonForkCopyCounts maps agent.v1.AgentHostForkCopyCounts.
type CursorDaemonForkCopyCounts struct {
	Messages          uint32 `json:"messages,omitempty"`
	ReplayableUpdates uint32 `json:"replayableUpdates,omitempty"`
}

// CursorDaemonForkSessionResponse maps agent.v1.ForkAgentHostSessionResponse.
type CursorDaemonForkSessionResponse struct {
	SessionID     string                      `json:"sessionId,omitempty"`
	SeedTurnCount *uint32                     `json:"seedTurnCount,omitempty"`
	Copied        *CursorDaemonForkCopyCounts `json:"copied,omitempty"`
}

// CursorDaemonListSessionsRequest maps agent.v1.ListAgentHostSessionsRequest.
type CursorDaemonListSessionsRequest struct {
	IncludeChildren              *bool              `json:"includeChildren,omitempty"`
	ParentSessionID              string             `json:"parentSessionId,omitempty"`
	Limit                        *uint32            `json:"limit,omitempty"`
	WorkspacePathsFilter         []string           `json:"workspacePathsFilter,omitempty"`
	MatchAnyWorkspaceRoot        bool               `json:"matchAnyWorkspaceRoot,omitempty"`
	OwnerClientInstanceID        string             `json:"ownerClientInstanceId,omitempty"`
	IncludeOwnerUnrootedSessions *bool              `json:"includeOwnerUnrootedSessions,omitempty"`
	AllWorkspaces                *bool              `json:"allWorkspaces,omitempty"`
	UpdatedBeforeMs              *CursorDaemonInt64 `json:"updatedBeforeMs,omitempty"`
	UpdatedBeforeSessionID       string             `json:"updatedBeforeSessionId,omitempty"`
	ActiveOnly                   *bool              `json:"activeOnly,omitempty"`
	IncludeArchived              *bool              `json:"includeArchived,omitempty"`
	SessionID                    string             `json:"sessionId,omitempty"`
	Kinds                        []string           `json:"kinds,omitempty"`
}

// CursorDaemonSessionMarks maps agent.v1.AgentHostSessionMarks.
type CursorDaemonSessionMarks struct {
	IsArchived   bool               `json:"isArchived,omitempty"`
	PinnedAtMs   *CursorDaemonInt64 `json:"pinnedAtMs,omitempty"`
	IsUnread     bool               `json:"isUnread,omitempty"`
	ArchivedAtMs *CursorDaemonInt64 `json:"archivedAtMs,omitempty"`
}

// CursorDaemonSession maps agent.v1.AgentHostSession.
type CursorDaemonSession struct {
	SessionID           string                      `json:"sessionId,omitempty"`
	Status              string                      `json:"status,omitempty"`
	LastEventID         CursorDaemonInt64           `json:"lastEventId,omitempty"`
	ForkedFromSessionID string                      `json:"forkedFromSessionId,omitempty"`
	Parent              json.RawMessage             `json:"parent,omitempty"`
	Title               string                      `json:"title,omitempty"`
	UpdatedAt           string                      `json:"updatedAt,omitempty"`
	CreatedAt           string                      `json:"createdAt,omitempty"`
	ModelID             string                      `json:"modelId,omitempty"`
	RunningTurnID       string                      `json:"runningTurnId,omitempty"`
	QueuedTurnIDs       []string                    `json:"queuedTurnIds,omitempty"`
	QueueRevision       uint32                      `json:"queueRevision,omitempty"`
	Workspace           *CursorDaemonWorkspace      `json:"workspace,omitempty"`
	LastTurnOutcome     string                      `json:"lastTurnOutcome,omitempty"`
	RequestedModel      *CursorDaemonRequestedModel `json:"requestedModel,omitempty"`
	Marks               *CursorDaemonSessionMarks   `json:"marks,omitempty"`
	LastTurnStopReason  string                      `json:"lastTurnStopReason,omitempty"`
	MemoryEnabled       *bool                       `json:"memoryEnabled,omitempty"`
	Kind                string                      `json:"kind,omitempty"`
	ManagerSessionID    string                      `json:"managerSessionId,omitempty"`
}

// CursorDaemonListSessionsResponse maps agent.v1.ListAgentHostSessionsResponse.
type CursorDaemonListSessionsResponse struct {
	Sessions []CursorDaemonSession `json:"sessions,omitempty"`
}

// CursorDaemonWatchSessionsRequest maps agent.v1.WatchAgentHostSessionsRequest.
type CursorDaemonWatchSessionsRequest struct {
	WorkspacePathsFilter         []string `json:"workspacePathsFilter,omitempty"`
	MatchAnyWorkspaceRoot        bool     `json:"matchAnyWorkspaceRoot,omitempty"`
	OwnerClientInstanceID        string   `json:"ownerClientInstanceId,omitempty"`
	IncludeOwnerUnrootedSessions *bool    `json:"includeOwnerUnrootedSessions,omitempty"`
	AllWorkspaces                *bool    `json:"allWorkspaces,omitempty"`
	IncludeArchived              *bool    `json:"includeArchived,omitempty"`
	IncludeSideChats             *bool    `json:"includeSideChats,omitempty"`
	Kinds                        []string `json:"kinds,omitempty"`
}

// CursorDaemonSessionsSnapshot maps agent.v1.AgentHostSessionsSnapshot.
type CursorDaemonSessionsSnapshot struct {
	Sessions []CursorDaemonSession `json:"sessions,omitempty"`
}

// CursorDaemonSessionAdded maps agent.v1.AgentHostSessionAdded.
type CursorDaemonSessionAdded struct {
	Session *CursorDaemonSession `json:"session,omitempty"`
}

// CursorDaemonSessionUpdated maps agent.v1.AgentHostSessionUpdated.
type CursorDaemonSessionUpdated struct {
	Session *CursorDaemonSession `json:"session,omitempty"`
}

// CursorDaemonSessionDeleted maps agent.v1.AgentHostSessionDeleted.
type CursorDaemonSessionDeleted struct {
	SessionID string `json:"sessionId,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// CursorDaemonWatchSessionsEvent maps agent.v1.WatchAgentHostSessionsEvent.
type CursorDaemonWatchSessionsEvent struct {
	Snapshot  *CursorDaemonSessionsSnapshot `json:"snapshot,omitempty"`
	Added     *CursorDaemonSessionAdded     `json:"added,omitempty"`
	Updated   *CursorDaemonSessionUpdated   `json:"updated,omitempty"`
	Deleted   *CursorDaemonSessionDeleted   `json:"deleted,omitempty"`
	Keepalive *bool                         `json:"keepalive,omitempty"`
}

// CursorDaemonHasSessionRequest maps agent.v1.HasAgentHostSessionRequest.
type CursorDaemonHasSessionRequest struct {
	SessionID string `json:"sessionId,omitempty"`
}

// CursorDaemonHasSessionResponse maps agent.v1.HasAgentHostSessionResponse.
type CursorDaemonHasSessionResponse struct {
	Exists bool `json:"exists,omitempty"`
}

// CursorDaemonDeleteSessionRequest maps agent.v1.DeleteAgentHostSessionRequest.
type CursorDaemonDeleteSessionRequest struct {
	SessionID string `json:"sessionId,omitempty"`
}

// CursorDaemonDeleteSessionResponse maps agent.v1.DeleteAgentHostSessionResponse.
type CursorDaemonDeleteSessionResponse struct{}

// CursorDaemonSetSessionTitleRequest maps agent.v1.SetAgentHostSessionTitleRequest.
type CursorDaemonSetSessionTitleRequest struct {
	SessionID string  `json:"sessionId,omitempty"`
	Title     *string `json:"title,omitempty"`
}

// CursorDaemonSetSessionTitleResponse maps agent.v1.SetAgentHostSessionTitleResponse.
type CursorDaemonSetSessionTitleResponse struct{}

// CursorDaemonListModelsRequest maps agent.v1.ListAgentHostModelsRequest.
type CursorDaemonListModelsRequest struct {
	Refresh bool `json:"refresh,omitempty"`
}

// CursorDaemonModelParamOption maps agent.v1.AgentHostModelParameterOption.
type CursorDaemonModelParamOption struct {
	Value              string `json:"value,omitempty"`
	DisplayName        string `json:"displayName,omitempty"`
	IncreasesModelCost bool   `json:"increasesModelCost,omitempty"`
}

// CursorDaemonModelParameter maps agent.v1.AgentHostModelParameter.
type CursorDaemonModelParameter struct {
	ID          string                         `json:"id,omitempty"`
	DisplayName string                         `json:"displayName,omitempty"`
	IsCycleable bool                           `json:"isCycleable,omitempty"`
	IsBoolean   bool                           `json:"isBoolean,omitempty"`
	Options     []CursorDaemonModelParamOption `json:"options,omitempty"`
}

// CursorDaemonModelVariant maps agent.v1.AgentHostModelVariant.
type CursorDaemonModelVariant struct {
	Parameters      []CursorDaemonModelParamValue `json:"parameters,omitempty"`
	IsMaxMode       bool                          `json:"isMaxMode,omitempty"`
	IsDefaultNonMax bool                          `json:"isDefaultNonMax,omitempty"`
	IsDefaultMax    bool                          `json:"isDefaultMax,omitempty"`
	TooltipMarkdown string                        `json:"tooltipMarkdown,omitempty"`
}

// CursorDaemonModel maps agent.v1.AgentHostModel.
type CursorDaemonModel struct {
	ModelID           string                       `json:"modelId,omitempty"`
	DisplayName       string                       `json:"displayName,omitempty"`
	ContextTokenLimit *uint32                      `json:"contextTokenLimit,omitempty"`
	Parameters        []CursorDaemonModelParameter `json:"parameters,omitempty"`
	Variants          []CursorDaemonModelVariant   `json:"variants,omitempty"`
	MaxModeOnly       bool                         `json:"maxModeOnly,omitempty"`
	Tagline           string                       `json:"tagline,omitempty"`
	TooltipMarkdown   string                       `json:"tooltipMarkdown,omitempty"`
}

// CursorDaemonListModelsResponse maps agent.v1.ListAgentHostModelsResponse.
type CursorDaemonListModelsResponse struct {
	Models         []CursorDaemonModel `json:"models,omitempty"`
	DefaultModelID string              `json:"defaultModelId,omitempty"`
}

// CursorDaemonSendMessageRequest maps agent.v1.SendAgentHostMessageRequest.
type CursorDaemonSendMessageRequest struct {
	SessionID        string                      `json:"sessionId,omitempty"`
	Text             string                      `json:"text,omitempty"`
	ModelID          string                      `json:"modelId,omitempty"`
	ModelDetails     json.RawMessage             `json:"modelDetails,omitempty"`
	TurnOptions      json.RawMessage             `json:"turnOptions,omitempty"`
	RequestedModel   *CursorDaemonRequestedModel `json:"requestedModel,omitempty"`
	MessageID        string                      `json:"messageId,omitempty"`
	ClientInstanceID string                      `json:"clientInstanceId,omitempty"`
}

// CursorDaemonSendMessageResponse maps agent.v1.SendAgentHostMessageResponse.
type CursorDaemonSendMessageResponse struct {
	TurnID      string `json:"turnId,omitempty"`
	DeliveredAs string `json:"deliveredAs,omitempty"`
}

// CursorDaemonInterruptTurnRequest maps agent.v1.InterruptAgentHostTurnRequest.
type CursorDaemonInterruptTurnRequest struct {
	SessionID   string `json:"sessionId,omitempty"`
	TurnID      string `json:"turnId,omitempty"`
	Reason      string `json:"reason,omitempty"`
	SessionTree *bool  `json:"sessionTree,omitempty"`
	InitiatedBy string `json:"initiatedBy,omitempty"`
	StopReason  string `json:"stopReason,omitempty"`
}

// CursorDaemonInterruptTurnResponse maps agent.v1.InterruptAgentHostTurnResponse.
type CursorDaemonInterruptTurnResponse struct {
	Interrupted bool `json:"interrupted,omitempty"`
}

// CursorDaemonListQueuedTurnsRequest maps agent.v1.ListQueuedAgentHostTurnsRequest.
type CursorDaemonListQueuedTurnsRequest struct {
	SessionID string `json:"sessionId,omitempty"`
}

// CursorDaemonQueuedTurn maps agent.v1.QueuedAgentHostTurn.
type CursorDaemonQueuedTurn struct {
	TurnID string          `json:"turnId,omitempty"`
	Action json.RawMessage `json:"action,omitempty"`
}

// CursorDaemonListQueuedTurnsResponse maps agent.v1.ListQueuedAgentHostTurnsResponse.
type CursorDaemonListQueuedTurnsResponse struct {
	Turns         []CursorDaemonQueuedTurn `json:"turns,omitempty"`
	QueueRevision uint32                   `json:"queueRevision,omitempty"`
}

// CursorDaemonHoldQueuedTurnRequest maps agent.v1.HoldQueuedAgentHostTurnRequest.
type CursorDaemonHoldQueuedTurnRequest struct {
	SessionID string `json:"sessionId,omitempty"`
	TurnID    string `json:"turnId,omitempty"`
	Held      bool   `json:"held,omitempty"`
}

// CursorDaemonHoldQueuedTurnResponse maps agent.v1.HoldQueuedAgentHostTurnResponse.
type CursorDaemonHoldQueuedTurnResponse struct {
	Applied bool `json:"applied,omitempty"`
}

// CursorDaemonCancelQueuedTurnRequest maps agent.v1.CancelQueuedAgentHostTurnRequest.
type CursorDaemonCancelQueuedTurnRequest struct {
	SessionID   string `json:"sessionId,omitempty"`
	TurnID      string `json:"turnId,omitempty"`
	Reason      string `json:"reason,omitempty"`
	InitiatedBy string `json:"initiatedBy,omitempty"`
}

// CursorDaemonCancelQueuedTurnResponse maps agent.v1.CancelQueuedAgentHostTurnResponse.
type CursorDaemonCancelQueuedTurnResponse struct {
	Cancelled bool `json:"cancelled,omitempty"`
}

// CursorDaemonReorderQueuedTurnsRequest maps agent.v1.ReorderQueuedAgentHostTurnsRequest.
type CursorDaemonReorderQueuedTurnsRequest struct {
	SessionID string   `json:"sessionId,omitempty"`
	TurnIDs   []string `json:"turnIds,omitempty"`
}

// CursorDaemonReorderQueuedTurnsResponse maps agent.v1.ReorderQueuedAgentHostTurnsResponse.
type CursorDaemonReorderQueuedTurnsResponse struct{}

// CursorDaemonQueuedUserMessageEdit maps agent.v1.QueuedAgentHostUserMessageEdit.
type CursorDaemonQueuedUserMessageEdit struct {
	Text   string          `json:"text,omitempty"`
	Images json.RawMessage `json:"images,omitempty"`
}

// CursorDaemonQueuedShellCommandEdit maps agent.v1.QueuedAgentHostShellCommandEdit.
type CursorDaemonQueuedShellCommandEdit struct {
	Command string `json:"command,omitempty"`
}

// CursorDaemonEditQueuedTurnRequest maps agent.v1.EditQueuedAgentHostTurnRequest.
type CursorDaemonEditQueuedTurnRequest struct {
	SessionID    string                              `json:"sessionId,omitempty"`
	TurnID       string                              `json:"turnId,omitempty"`
	UserMessage  *CursorDaemonQueuedUserMessageEdit  `json:"userMessage,omitempty"`
	ShellCommand *CursorDaemonQueuedShellCommandEdit `json:"shellCommand,omitempty"`
}

// CursorDaemonEditQueuedTurnResponse maps agent.v1.EditQueuedAgentHostTurnResponse.
type CursorDaemonEditQueuedTurnResponse struct {
	Edited bool `json:"edited,omitempty"`
}

// CursorDaemonWatchInteractionsRequest maps WatchAgentHostSessionInteractionsRequest.
type CursorDaemonWatchInteractionsRequest struct {
	SessionID string `json:"sessionId,omitempty"`
}

// CursorDaemonAskQuestionOption maps agent.v1.AskQuestionArgs.Option.
type CursorDaemonAskQuestionOption struct {
	ID    string `json:"id,omitempty"`
	Label string `json:"label,omitempty"`
}

// CursorDaemonAskQuestionItem maps agent.v1.AskQuestionArgs.Question.
type CursorDaemonAskQuestionItem struct {
	ID             string                          `json:"id,omitempty"`
	Prompt         string                          `json:"prompt,omitempty"`
	Options        []CursorDaemonAskQuestionOption `json:"options,omitempty"`
	AllowMultiple  bool                            `json:"allowMultiple,omitempty"`
	PromptMarkdown string                          `json:"promptMarkdown,omitempty"`
}

// CursorDaemonAskQuestionArgs maps agent.v1.AskQuestionArgs.
type CursorDaemonAskQuestionArgs struct {
	Title                   string                        `json:"title,omitempty"`
	Questions               []CursorDaemonAskQuestionItem `json:"questions,omitempty"`
	RunAsync                bool                          `json:"runAsync,omitempty"`
	AsyncOriginalToolCallID string                        `json:"asyncOriginalToolCallId,omitempty"`
}

// CursorDaemonAskQuestionQuery maps agent.v1.AskQuestionInteractionQuery.
type CursorDaemonAskQuestionQuery struct {
	Args                 *CursorDaemonAskQuestionArgs `json:"args,omitempty"`
	ToolCallID           string                       `json:"toolCallId,omitempty"`
	AdminSettingApproval json.RawMessage              `json:"adminSettingApproval,omitempty"`
}

// CursorDaemonCreatePlanArgs maps agent.v1.CreatePlanArgs.
type CursorDaemonCreatePlanArgs struct {
	Plan      string            `json:"plan,omitempty"`
	Todos     []json.RawMessage `json:"todos,omitempty"`
	Overview  string            `json:"overview,omitempty"`
	Name      string            `json:"name,omitempty"`
	IsProject bool              `json:"isProject,omitempty"`
	Phases    []json.RawMessage `json:"phases,omitempty"`
}

// CursorDaemonCreatePlanQuery maps agent.v1.CreatePlanRequestQuery.
type CursorDaemonCreatePlanQuery struct {
	Args       *CursorDaemonCreatePlanArgs `json:"args,omitempty"`
	ToolCallID string                      `json:"toolCallId,omitempty"`
}

// CursorDaemonSwitchModeArgs maps agent.v1.SwitchModeArgs.
type CursorDaemonSwitchModeArgs struct {
	TargetModeID string `json:"targetModeId,omitempty"`
	Explanation  string `json:"explanation,omitempty"`
	ToolCallID   string `json:"toolCallId,omitempty"`
}

// CursorDaemonSwitchModeQuery maps agent.v1.SwitchModeRequestQuery.
type CursorDaemonSwitchModeQuery struct {
	Args *CursorDaemonSwitchModeArgs `json:"args,omitempty"`
}

// CursorDaemonMcpAuthArgs maps agent.v1.McpAuthArgs.
type CursorDaemonMcpAuthArgs struct {
	ServerIdentifier string `json:"serverIdentifier,omitempty"`
	ToolCallID       string `json:"toolCallId,omitempty"`
	PluginID         string `json:"pluginId,omitempty"`
}

// CursorDaemonMcpAuthQuery maps agent.v1.McpAuthRequestQuery.
type CursorDaemonMcpAuthQuery struct {
	Args *CursorDaemonMcpAuthArgs `json:"args,omitempty"`
}

// CursorDaemonInteractionQuery maps agent.v1.InteractionQuery oneof query variants.
type CursorDaemonInteractionQuery struct {
	ID                          uint32                        `json:"id,omitempty"`
	AskQuestionInteractionQuery *CursorDaemonAskQuestionQuery `json:"askQuestionInteractionQuery,omitempty"`
	CreatePlanRequestQuery      *CursorDaemonCreatePlanQuery  `json:"createPlanRequestQuery,omitempty"`
	SwitchModeRequestQuery      *CursorDaemonSwitchModeQuery  `json:"switchModeRequestQuery,omitempty"`
	McpAuthRequestQuery         *CursorDaemonMcpAuthQuery     `json:"mcpAuthRequestQuery,omitempty"`
	WebSearchRequestQuery       json.RawMessage               `json:"webSearchRequestQuery,omitempty"`
	WebFetchRequestQuery        json.RawMessage               `json:"webFetchRequestQuery,omitempty"`
	SetupVMEnvironmentArgs      json.RawMessage               `json:"setupVmEnvironmentArgs,omitempty"`
	PRManagementRequestQuery    json.RawMessage               `json:"prManagementRequestQuery,omitempty"`
	GenerateImageRequestQuery   json.RawMessage               `json:"generateImageRequestQuery,omitempty"`
	ReplaceEnvArgs              json.RawMessage               `json:"replaceEnvArgs,omitempty"`
	ConnectSCMRequestQuery      json.RawMessage               `json:"connectScmRequestQuery,omitempty"`
}

// CursorDaemonApprovalReason maps agent.v1.AgentHostApprovalReason.
type CursorDaemonApprovalReason struct {
	Kind     string   `json:"kind,omitempty"`
	Commands []string `json:"commands,omitempty"`
	Text     *string  `json:"text,omitempty"`
	ToolName *string  `json:"toolName,omitempty"`
}

// CursorDaemonApprovalComputerUseApp maps agent.v1.AgentHostApprovalComputerUseApp.
type CursorDaemonApprovalComputerUseApp struct {
	BundleID  string `json:"bundleId,omitempty"`
	Name      string `json:"name,omitempty"`
	AllowOnce bool   `json:"allowOnce,omitempty"`
}

// CursorDaemonApprovalWriteDetails maps agent.v1.AgentHostApprovalWriteDetails.
type CursorDaemonApprovalWriteDetails struct {
	Path        string  `json:"path,omitempty"`
	Reason      string  `json:"reason,omitempty"`
	IsNewFile   bool    `json:"isNewFile,omitempty"`
	DiffString  string  `json:"diffString,omitempty"`
	Before      *string `json:"before,omitempty"`
	After       *string `json:"after,omitempty"`
	BlockReason string  `json:"blockReason,omitempty"`
}

// CursorDaemonApprovalReadDetails maps agent.v1.AgentHostApprovalReadDetails.
type CursorDaemonApprovalReadDetails struct {
	Path        string                       `json:"path,omitempty"`
	Reason      *string                      `json:"reason,omitempty"`
	Reasons     []CursorDaemonApprovalReason `json:"reasons,omitempty"`
	TeamControl string                       `json:"teamControl,omitempty"`
}

// CursorDaemonApprovalShellDetails maps agent.v1.AgentHostApprovalShellDetails.
type CursorDaemonApprovalShellDetails struct {
	Command                    string                       `json:"command,omitempty"`
	WorkingDirectory           string                       `json:"workingDirectory,omitempty"`
	Timeout                    uint32                       `json:"timeout,omitempty"`
	Reason                     *string                      `json:"reason,omitempty"`
	Reasons                    []CursorDaemonApprovalReason `json:"reasons,omitempty"`
	HookSource                 string                       `json:"hookSource,omitempty"`
	IsSandboxAvailable         *bool                        `json:"isSandboxAvailable,omitempty"`
	IsSandboxEnabled           *bool                        `json:"isSandboxEnabled,omitempty"`
	CanAllowlist               *bool                        `json:"canAllowlist,omitempty"`
	NotAllowedCommands         []string                     `json:"notAllowedCommands,omitempty"`
	SuggestedAllowlistEntries  []string                     `json:"suggestedAllowlistEntries,omitempty"`
	SmartModeApprovalReason    *string                      `json:"smartModeApprovalReason,omitempty"`
	SmartModeApprovalRequestID *string                      `json:"smartModeApprovalRequestId,omitempty"`
	TeamControl                string                       `json:"teamControl,omitempty"`
}

// CursorDaemonApprovalDeleteDetails maps agent.v1.AgentHostApprovalDeleteDetails.
type CursorDaemonApprovalDeleteDetails struct {
	Path string `json:"path,omitempty"`
}

// CursorDaemonApprovalMcpDetails maps agent.v1.AgentHostApprovalMcpDetails.
type CursorDaemonApprovalMcpDetails struct {
	Name                       string                              `json:"name,omitempty"`
	ToolName                   string                              `json:"toolName,omitempty"`
	ProviderIdentifier         string                              `json:"providerIdentifier,omitempty"`
	Args                       map[string]any                      `json:"args,omitempty"`
	Source                     *string                             `json:"source,omitempty"`
	Reason                     *string                             `json:"reason,omitempty"`
	Reasons                    []CursorDaemonApprovalReason        `json:"reasons,omitempty"`
	HookSource                 string                              `json:"hookSource,omitempty"`
	CanAllowlist               *bool                               `json:"canAllowlist,omitempty"`
	SmartModeApprovalReason    *string                             `json:"smartModeApprovalReason,omitempty"`
	SmartModeApprovalRequestID *string                             `json:"smartModeApprovalRequestId,omitempty"`
	ComputerUseApp             *CursorDaemonApprovalComputerUseApp `json:"computerUseApp,omitempty"`
	AllowlistEntry             *string                             `json:"allowlistEntry,omitempty"`
	ToolTitle                  *string                             `json:"toolTitle,omitempty"`
	DestructiveHint            *bool                               `json:"destructiveHint,omitempty"`
	TeamControl                string                              `json:"teamControl,omitempty"`
}

// CursorDaemonApprovalOperation maps agent.v1.AgentHostApprovalOperation.
type CursorDaemonApprovalOperation struct {
	Type   string                             `json:"type,omitempty"`
	Write  *CursorDaemonApprovalWriteDetails  `json:"write,omitempty"`
	Read   *CursorDaemonApprovalReadDetails   `json:"read,omitempty"`
	Shell  *CursorDaemonApprovalShellDetails  `json:"shell,omitempty"`
	Delete *CursorDaemonApprovalDeleteDetails `json:"delete,omitempty"`
	Mcp    *CursorDaemonApprovalMcpDetails    `json:"mcp,omitempty"`
	Raw    json.RawMessage                    `json:"-"`
}

func (op *CursorDaemonApprovalOperation) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*op = CursorDaemonApprovalOperation{}
		return nil
	}
	type alias CursorDaemonApprovalOperation
	var a alias
	if err := json.Unmarshal(trimmed, &a); err != nil {
		*op = CursorDaemonApprovalOperation{Raw: append(json.RawMessage(nil), trimmed...)}
		return nil
	}
	*op = CursorDaemonApprovalOperation(a)
	op.Raw = append(json.RawMessage(nil), trimmed...)
	return nil
}

func (op CursorDaemonApprovalOperation) MarshalJSON() ([]byte, error) {
	if len(bytes.TrimSpace(op.Raw)) > 0 {
		return op.Raw, nil
	}
	type alias CursorDaemonApprovalOperation
	return json.Marshal(alias(op))
}

// CursorDaemonApprovalRequest maps agent.v1.AgentHostApprovalRequest.
type CursorDaemonApprovalRequest struct {
	ToolCallID              string                         `json:"toolCallId,omitempty"`
	Operation               *CursorDaemonApprovalOperation `json:"operation,omitempty"`
	OfferedAllowlistEntries []string                       `json:"offeredAllowlistEntries,omitempty"`
}

// CursorDaemonMcpElicitationPayload maps agent.v1.McpElicitationRequest.
type CursorDaemonMcpElicitationPayload struct {
	RequestID           string          `json:"requestId,omitempty"`
	Message             string          `json:"message,omitempty"`
	RequestedSchemaJSON string          `json:"requestedSchemaJson,omitempty"`
	Raw                 json.RawMessage `json:"-"`
}

func (p *CursorDaemonMcpElicitationPayload) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*p = CursorDaemonMcpElicitationPayload{}
		return nil
	}
	type alias CursorDaemonMcpElicitationPayload
	var a alias
	if err := json.Unmarshal(trimmed, &a); err != nil {
		*p = CursorDaemonMcpElicitationPayload{Raw: append(json.RawMessage(nil), trimmed...)}
		return nil
	}
	*p = CursorDaemonMcpElicitationPayload(a)
	p.Raw = append(json.RawMessage(nil), trimmed...)
	return nil
}

func (p CursorDaemonMcpElicitationPayload) MarshalJSON() ([]byte, error) {
	if len(bytes.TrimSpace(p.Raw)) > 0 {
		return p.Raw, nil
	}
	type alias CursorDaemonMcpElicitationPayload
	return json.Marshal(alias(p))
}

// CursorDaemonMcpElicitationRequest maps agent.v1.AgentHostMcpElicitationRequest.
type CursorDaemonMcpElicitationRequest struct {
	ServerName  string                             `json:"serverName,omitempty"`
	ToolName    string                             `json:"toolName,omitempty"`
	ToolCallID  string                             `json:"toolCallId,omitempty"`
	Elicitation *CursorDaemonMcpElicitationPayload `json:"elicitation,omitempty"`
}

// CursorDaemonPendingInteraction maps agent.v1.AgentHostPendingInteraction.
type CursorDaemonPendingInteraction struct {
	InteractionID    string                             `json:"interactionId,omitempty"`
	TurnID           string                             `json:"turnId,omitempty"`
	InteractionQuery *CursorDaemonInteractionQuery      `json:"interactionQuery,omitempty"`
	ExecApproval     *CursorDaemonApprovalRequest       `json:"execApproval,omitempty"`
	McpElicitation   *CursorDaemonMcpElicitationRequest `json:"mcpElicitation,omitempty"`
}

// Kind identifies which human-blocking interaction variant is populated.
func (p CursorDaemonPendingInteraction) Kind() string {
	if p.ExecApproval != nil {
		return "execApproval"
	}
	if p.McpElicitation != nil {
		return "mcpElicitation"
	}
	if p.InteractionQuery != nil {
		q := p.InteractionQuery
		switch {
		case q.AskQuestionInteractionQuery != nil:
			return "askQuestionInteractionQuery"
		case q.CreatePlanRequestQuery != nil:
			return "createPlanRequestQuery"
		case q.SwitchModeRequestQuery != nil:
			return "switchModeRequestQuery"
		case q.McpAuthRequestQuery != nil:
			return "mcpAuthRequestQuery"
		case len(q.WebSearchRequestQuery) > 0:
			return "webSearchRequestQuery"
		case len(q.WebFetchRequestQuery) > 0:
			return "webFetchRequestQuery"
		}
	}
	return ""
}

// CursorDaemonInteractionsList maps InteractionsSnapshot and InteractionsState.
type CursorDaemonInteractionsList struct {
	Interactions []CursorDaemonPendingInteraction `json:"interactions,omitempty"`
}

// CursorDaemonInteractionsEvent maps WatchAgentHostSessionInteractionsEvent.
type CursorDaemonInteractionsEvent struct {
	Snapshot *CursorDaemonInteractionsList `json:"snapshot,omitempty"`
	State    *CursorDaemonInteractionsList `json:"state,omitempty"`
}

// CursorDaemonAskQuestionAnswer maps agent.v1.AskQuestionSuccess.Answer.
type CursorDaemonAskQuestionAnswer struct {
	QuestionID        string   `json:"questionId,omitempty"`
	SelectedOptionIDs []string `json:"selectedOptionIds,omitempty"`
	FreeformText      string   `json:"freeformText,omitempty"`
}

// CursorDaemonAskQuestionSuccess maps agent.v1.AskQuestionSuccess.
type CursorDaemonAskQuestionSuccess struct {
	Answers []CursorDaemonAskQuestionAnswer `json:"answers,omitempty"`
}

// CursorDaemonAskQuestionError maps agent.v1.AskQuestionError.
type CursorDaemonAskQuestionError struct {
	ErrorMessage string `json:"errorMessage,omitempty"`
}

// CursorDaemonAskQuestionRejected maps agent.v1.AskQuestionRejected.
type CursorDaemonAskQuestionRejected struct {
	Reason string `json:"reason,omitempty"`
}

// CursorDaemonAskQuestionAsync maps agent.v1.AskQuestionAsync.
type CursorDaemonAskQuestionAsync struct {
	InteractionID string `json:"interactionId,omitempty"`
}

// CursorDaemonAskQuestionResult maps agent.v1.AskQuestionResult.
type CursorDaemonAskQuestionResult struct {
	Success  *CursorDaemonAskQuestionSuccess  `json:"success,omitempty"`
	Error    *CursorDaemonAskQuestionError    `json:"error,omitempty"`
	Rejected *CursorDaemonAskQuestionRejected `json:"rejected,omitempty"`
	Async    *CursorDaemonAskQuestionAsync    `json:"async,omitempty"`
}

// CursorDaemonAskQuestionResponse maps agent.v1.AskQuestionInteractionResponse.
type CursorDaemonAskQuestionResponse struct {
	Result *CursorDaemonAskQuestionResult `json:"result,omitempty"`
}

// CursorDaemonCreatePlanError maps agent.v1.CreatePlanError.
type CursorDaemonCreatePlanError struct {
	Error string `json:"error,omitempty"`
}

// CursorDaemonCreatePlanResult maps agent.v1.CreatePlanResult.
type CursorDaemonCreatePlanResult struct {
	Success *CursorDaemonEmpty           `json:"success,omitempty"`
	Error   *CursorDaemonCreatePlanError `json:"error,omitempty"`
	PlanURI string                       `json:"planUri,omitempty"`
}

// CursorDaemonCreatePlanResponse maps agent.v1.CreatePlanRequestResponse.
type CursorDaemonCreatePlanResponse struct {
	Result *CursorDaemonCreatePlanResult `json:"result,omitempty"`
}

// CursorDaemonRejectedReason maps SwitchModeRequestResponse.Rejected and McpAuthRequestResponse.Rejected.
type CursorDaemonRejectedReason struct {
	Reason string `json:"reason,omitempty"`
}

// CursorDaemonSwitchModeResponse maps agent.v1.SwitchModeRequestResponse.
type CursorDaemonSwitchModeResponse struct {
	Approved *CursorDaemonEmpty          `json:"approved,omitempty"`
	Rejected *CursorDaemonRejectedReason `json:"rejected,omitempty"`
}

// CursorDaemonMcpAuthResponse maps agent.v1.McpAuthRequestResponse.
type CursorDaemonMcpAuthResponse struct {
	Approved *CursorDaemonEmpty          `json:"approved,omitempty"`
	Rejected *CursorDaemonRejectedReason `json:"rejected,omitempty"`
}

// CursorDaemonWebSearchResponse maps agent.v1.WebSearchRequestResponse.
type CursorDaemonWebSearchResponse struct {
	Approved *CursorDaemonEmpty          `json:"approved,omitempty"`
	Rejected *CursorDaemonRejectedReason `json:"rejected,omitempty"`
}

// CursorDaemonWebFetchResponse maps agent.v1.WebFetchRequestResponse.
type CursorDaemonWebFetchResponse struct {
	Approved *CursorDaemonEmpty          `json:"approved,omitempty"`
	Rejected *CursorDaemonRejectedReason `json:"rejected,omitempty"`
}

// CursorDaemonInteractionResponse maps agent.v1.InteractionResponse oneof result variants.
type CursorDaemonInteractionResponse struct {
	ID                             uint32                           `json:"id,omitempty"`
	AskQuestionInteractionResponse *CursorDaemonAskQuestionResponse `json:"askQuestionInteractionResponse,omitempty"`
	SwitchModeRequestResponse      *CursorDaemonSwitchModeResponse  `json:"switchModeRequestResponse,omitempty"`
	CreatePlanRequestResponse      *CursorDaemonCreatePlanResponse  `json:"createPlanRequestResponse,omitempty"`
	McpAuthRequestResponse         *CursorDaemonMcpAuthResponse     `json:"mcpAuthRequestResponse,omitempty"`
	WebSearchRequestResponse       *CursorDaemonWebSearchResponse   `json:"webSearchRequestResponse,omitempty"`
	WebFetchRequestResponse        *CursorDaemonWebFetchResponse    `json:"webFetchRequestResponse,omitempty"`
}

// CursorDaemonApprovalResult maps agent.v1.AgentHostApprovalResult.
type CursorDaemonApprovalResult struct {
	Approved            bool     `json:"approved,omitempty"`
	Reason              string   `json:"reason,omitempty"`
	AllowlistEntries    []string `json:"allowlistEntries,omitempty"`
	AnsweredByThePerson *bool    `json:"answeredByThePerson,omitempty"`
}

// CursorDaemonMcpElicitationResponse maps agent.v1.McpElicitationResponse.
type CursorDaemonMcpElicitationResponse struct {
	Action  string          `json:"action,omitempty"`
	Content json.RawMessage `json:"content,omitempty"`
}

// CursorDaemonRespondToInteractionRequest maps RespondToAgentHostInteractionRequest.
type CursorDaemonRespondToInteractionRequest struct {
	SessionID           string                              `json:"sessionId,omitempty"`
	InteractionID       string                              `json:"interactionId,omitempty"`
	InteractionResponse *CursorDaemonInteractionResponse    `json:"interactionResponse,omitempty"`
	ExecApproval        *CursorDaemonApprovalResult         `json:"execApproval,omitempty"`
	McpElicitation      *CursorDaemonMcpElicitationResponse `json:"mcpElicitation,omitempty"`
}

// CursorDaemonRespondToInteractionResponse maps RespondToAgentHostInteractionResponse.
type CursorDaemonRespondToInteractionResponse struct {
	Status string `json:"status,omitempty"`
}

// CursorDaemonWatchTurnLifecycleRequest maps WatchAgentHostSessionTurnLifecycleRequest.
type CursorDaemonWatchTurnLifecycleRequest struct {
	SessionID string `json:"sessionId,omitempty"`
}

// CursorDaemonTurnLifecycle maps agent.v1.AgentHostTurnLifecycle.
type CursorDaemonTurnLifecycle struct {
	TurnID                    string          `json:"turnId,omitempty"`
	NetworkPhaseStarted       json.RawMessage `json:"networkPhaseStarted,omitempty"`
	ResponseMetadata          json.RawMessage `json:"responseMetadata,omitempty"`
	ConnectionStateChanged    json.RawMessage `json:"connectionStateChanged,omitempty"`
	FirstMessage              json.RawMessage `json:"firstMessage,omitempty"`
	FirstMessageNetwork       json.RawMessage `json:"firstMessageNetwork,omitempty"`
	FirstNonHeartbeatResponse json.RawMessage `json:"firstNonHeartbeatResponse,omitempty"`
	TtftBreakdown             json.RawMessage `json:"ttftBreakdown,omitempty"`
	Finished                  json.RawMessage `json:"finished,omitempty"`
	TurnRuntimeSelected       json.RawMessage `json:"turnRuntimeSelected,omitempty"`
	GatewayRequest            json.RawMessage `json:"gatewayRequest,omitempty"`
	FirstOutboundRequest      json.RawMessage `json:"firstOutboundRequest,omitempty"`
}

// CursorDaemonTurnLifecycleEvent maps WatchAgentHostSessionTurnLifecycleEvent.
type CursorDaemonTurnLifecycleEvent struct {
	Ready     *CursorDaemonEmpty         `json:"ready,omitempty"`
	Lifecycle *CursorDaemonTurnLifecycle `json:"lifecycle,omitempty"`
}

// CursorDaemonWatchTurnsRequest maps agent.v1.WatchAgentHostTurnsRequest.
type CursorDaemonWatchTurnsRequest struct {
	ClientInstanceID string `json:"clientInstanceId,omitempty"`
}

// CursorDaemonTurnStarted maps agent.v1.AgentHostTurnStarted.
type CursorDaemonTurnStarted struct {
	TurnID string `json:"turnId,omitempty"`
}

// CursorDaemonTurnError maps agent.v1.AgentHostTurnError.
type CursorDaemonTurnError struct {
	Kind                      string          `json:"kind,omitempty"`
	Title                     string          `json:"title,omitempty"`
	Detail                    string          `json:"detail,omitempty"`
	IsRetryable               *bool           `json:"isRetryable,omitempty"`
	ConnectCode               *uint32         `json:"connectCode,omitempty"`
	InferenceRequestErrorType string          `json:"inferenceRequestErrorType,omitempty"`
	RequestID                 string          `json:"requestId,omitempty"`
	ErrorDetails              json.RawMessage `json:"errorDetails,omitempty"`
	Action                    string          `json:"action,omitempty"`
}

// CursorDaemonTurnSettled maps agent.v1.AgentHostTurnSettled.
type CursorDaemonTurnSettled struct {
	TurnID        string                 `json:"turnId,omitempty"`
	Outcome       string                 `json:"outcome,omitempty"`
	Detail        string                 `json:"detail,omitempty"`
	Error         *CursorDaemonTurnError `json:"error,omitempty"`
	InterruptedBy string                 `json:"interruptedBy,omitempty"`
	StopReason    string                 `json:"stopReason,omitempty"`
	SettledAtMs   *CursorDaemonInt64     `json:"settledAtMs,omitempty"`
}

// CursorDaemonTurnEvent maps agent.v1.AgentHostTurnEvent.
type CursorDaemonTurnEvent struct {
	SessionID string                   `json:"sessionId,omitempty"`
	Started   *CursorDaemonTurnStarted `json:"started,omitempty"`
	Settled   *CursorDaemonTurnSettled `json:"settled,omitempty"`
}

// CursorDaemonWatchTurnsEvent maps agent.v1.WatchAgentHostTurnsEvent.
type CursorDaemonWatchTurnsEvent struct {
	Ready *CursorDaemonEmpty     `json:"ready,omitempty"`
	Turn  *CursorDaemonTurnEvent `json:"turn,omitempty"`
}

// CursorDaemonAttachSessionRequest maps agent.v1.AttachAgentHostSessionRequest.
type CursorDaemonAttachSessionRequest struct {
	SessionID                     string             `json:"sessionId,omitempty"`
	LastEventID                   *CursorDaemonInt64 `json:"lastEventId,omitempty"`
	BackgroundTaskCompletionsOnly *bool              `json:"backgroundTaskCompletionsOnly,omitempty"`
	ClientInstanceID              string             `json:"clientInstanceId,omitempty"`
	TurnID                        string             `json:"turnId,omitempty"`
	IncludeMessageReactions       *bool              `json:"includeMessageReactions,omitempty"`
}

// CursorDaemonTurnAwaitingInput maps agent.v1.AgentHostTurnAwaitingInput.
type CursorDaemonTurnAwaitingInput struct {
	TurnID           string                             `json:"turnId,omitempty"`
	RequestID        string                             `json:"requestId,omitempty"`
	InteractionID    string                             `json:"interactionId,omitempty"`
	InteractionQuery *CursorDaemonInteractionQuery      `json:"interactionQuery,omitempty"`
	ExecApproval     *CursorDaemonApprovalRequest       `json:"execApproval,omitempty"`
	McpElicitation   *CursorDaemonMcpElicitationRequest `json:"mcpElicitation,omitempty"`
}

// CursorDaemonSessionEvent maps agent.v1.AgentHostSessionEvent.
type CursorDaemonSessionEvent struct {
	EventID                    CursorDaemonInt64              `json:"eventId,omitempty"`
	Keepalive                  *bool                          `json:"keepalive,omitempty"`
	HistoryRevision            json.RawMessage                `json:"historyRevision,omitempty"`
	InteractionUpdate          json.RawMessage                `json:"interactionUpdate,omitempty"`
	ConversationState          json.RawMessage                `json:"conversationState,omitempty"`
	TurnStarted                *CursorDaemonTurnStarted       `json:"turnStarted,omitempty"`
	TurnAwaitingInput          *CursorDaemonTurnAwaitingInput `json:"turnAwaitingInput,omitempty"`
	TurnSettled                *CursorDaemonTurnSettled       `json:"turnSettled,omitempty"`
	InteractionResolved        json.RawMessage                `json:"interactionResolved,omitempty"`
	SubagentStarted            json.RawMessage                `json:"subagentStarted,omitempty"`
	BackgroundTaskCompleted    json.RawMessage                `json:"backgroundTaskCompleted,omitempty"`
	TurnInteractionsSuperseded json.RawMessage                `json:"turnInteractionsSuperseded,omitempty"`
	MessageReactions           json.RawMessage                `json:"messageReactions,omitempty"`
}

// CursorDaemonRestoreCheckpointsRequest maps RestoreAgentHostFileCheckpointsRequest.
type CursorDaemonRestoreCheckpointsRequest struct {
	SessionID     string `json:"sessionId,omitempty"`
	BaseTurnCount uint32 `json:"baseTurnCount"`
	DryRun        bool   `json:"dryRun,omitempty"`
}

// CursorDaemonRestoreCheckpointsResponse maps RestoreAgentHostFileCheckpointsResponse.
type CursorDaemonRestoreCheckpointsResponse struct {
	Paths                 []string `json:"paths,omitempty"`
	TurnInProgress        bool     `json:"turnInProgress,omitempty"`
	ImportedTurnCount     *uint32  `json:"importedTurnCount,omitempty"`
	PreDaemonCoveredPaths []string `json:"preDaemonCoveredPaths,omitempty"`
	ImportedHeadIntact    *bool    `json:"importedHeadIntact,omitempty"`
}

// CursorDaemonCapabilities summarizes optional RPCs and flags on a daemon build.
type CursorDaemonCapabilities struct {
	MethodCount             int  `json:"methodCount,omitempty"`
	HasQueueControls        bool `json:"hasQueueControls"`
	HasBasicQueueControls   bool `json:"hasBasicQueueControls"`
	HasWatchTurns           bool `json:"hasWatchTurns"`
	HasWatchTurnLifecycle   bool `json:"hasWatchTurnLifecycle"`
	HasMemoryService        bool `json:"hasMemoryService"`
	HasStopOnStdinClose     bool `json:"hasStopOnStdinClose"`
	HasEnableProposal       bool `json:"hasEnableProposal"`
	SupportsGrokBuildAPIKey bool `json:"supportsGrokBuildApiKey"`
	SupportsCursorAPIKey    bool `json:"supportsCursorApiKey"`
}

// CursorDaemonRuntime describes a bundled Node + daemon.cjs runtime on disk.
type CursorDaemonRuntime struct {
	AppName          string                   `json:"appName"`
	AppBundlePath    string                   `json:"appBundlePath"`
	Version          string                   `json:"version,omitempty"`
	NodePath         string                   `json:"nodePath"`
	DaemonScriptPath string                   `json:"daemonScriptPath"`
	Capabilities     CursorDaemonCapabilities `json:"capabilities"`
}

// CursorDaemonDiscoveredSocket represents a discovered local daemon Unix socket.
type CursorDaemonDiscoveredSocket struct {
	SocketPath   string                   `json:"socketPath"`
	MetaPath     string                   `json:"metaPath,omitempty"`
	PID          int                      `json:"pid,omitempty"`
	Source       string                   `json:"source,omitempty"`
	Reachable    bool                     `json:"reachable"`
	Info         *CursorDaemonInfo        `json:"info,omitempty"`
	Capabilities CursorDaemonCapabilities `json:"capabilities"`
}

// CursorDaemonClientOption configures CursorDaemonClient.
type CursorDaemonClientOption func(*CursorDaemonClient)

// CursorDaemonClient is a Connect-RPC JSON client over a Unix domain socket.
type CursorDaemonClient struct {
	socketPath    string
	protocolMode  CursorDaemonProtocolMode
	dialTimeout   time.Duration
	unaryTimeout  time.Duration
	maxFrameBytes int
	httpClient    *http.Client
	transport     *http.Transport
	http1Client   *http.Client
	http1Trans    *http.Transport
}

// WithCursorDaemonProtocolMode selects h2c (default), http1, or auto transport.
func WithCursorDaemonProtocolMode(mode CursorDaemonProtocolMode) CursorDaemonClientOption {
	return func(c *CursorDaemonClient) {
		if mode != "" {
			c.protocolMode = mode
		}
	}
}

// WithCursorDaemonDialTimeout sets the Unix socket dial timeout.
func WithCursorDaemonDialTimeout(d time.Duration) CursorDaemonClientOption {
	return func(c *CursorDaemonClient) {
		if d > 0 {
			c.dialTimeout = d
		}
	}
}

// WithCursorDaemonUnaryTimeout sets the default unary RPC timeout when ctx has none.
func WithCursorDaemonUnaryTimeout(d time.Duration) CursorDaemonClientOption {
	return func(c *CursorDaemonClient) {
		if d > 0 {
			c.unaryTimeout = d
		}
	}
}

// WithCursorDaemonMaxFrameBytes bounds Connect streaming frame allocation size.
func WithCursorDaemonMaxFrameBytes(n int) CursorDaemonClientOption {
	return func(c *CursorDaemonClient) {
		if n > 0 && n <= cursorDaemonMaxFrameBytes {
			c.maxFrameBytes = n
		}
	}
}

// NewCursorDaemonClient creates a Connect-RPC client targeting a Unix socket.
func NewCursorDaemonClient(socketPath string, opts ...CursorDaemonClientOption) *CursorDaemonClient {
	c := &CursorDaemonClient{
		socketPath:    filepath.Clean(strings.TrimSpace(socketPath)),
		protocolMode:  CursorDaemonProtocolH2C,
		dialTimeout:   cursorDaemonDefaultDialTimeout,
		unaryTimeout:  cursorDaemonDefaultUnaryTimeout,
		maxFrameBytes: cursorDaemonMaxFrameBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	c.initTransports()
	return c
}

func (c *CursorDaemonClient) initTransports() {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: c.dialTimeout}).DialContext(ctx, "unix", c.socketPath)
	}
	// daemon.cjs runs Node http2.createServer({ maxSessionMemory: 128 }), which serves h2c.
	var h2cProtos http.Protocols
	h2cProtos.SetUnencryptedHTTP2(true)
	h2cTr := &http.Transport{
		DialContext:        dial,
		Protocols:          &h2cProtos,
		DisableCompression: true,
		IdleConnTimeout:    30 * time.Second,
	}
	var h1Protos http.Protocols
	h1Protos.SetHTTP1(true)
	h1Tr := &http.Transport{
		DialContext:        dial,
		Protocols:          &h1Protos,
		DisableCompression: true,
		IdleConnTimeout:    30 * time.Second,
	}
	switch c.protocolMode {
	case CursorDaemonProtocolHTTP1:
		c.transport = h1Tr
		c.httpClient = &http.Client{Transport: h1Tr}
	case CursorDaemonProtocolAuto:
		c.transport = h2cTr
		c.httpClient = &http.Client{Transport: h2cTr}
		c.http1Trans = h1Tr
		c.http1Client = &http.Client{Transport: h1Tr}
	default:
		c.transport = h2cTr
		c.httpClient = &http.Client{Transport: h2cTr}
	}
}

// SocketPath returns the cleaned Unix socket path used by this client.
func (c *CursorDaemonClient) SocketPath() string {
	return c.socketPath
}

// Close closes idle connections held by the client transports.
func (c *CursorDaemonClient) Close() {
	if c == nil {
		return
	}
	if c.transport != nil {
		c.transport.CloseIdleConnections()
	}
	if c.http1Trans != nil {
		c.http1Trans.CloseIdleConnections()
	}
}

// CallUnary invokes a unary method on agent.v1.AgentHostService with Connect JSON.
func (c *CursorDaemonClient) CallUnary(ctx context.Context, method string, req any, resp any) error {
	return c.callUnaryInternal(ctx, cursorDaemonAgentHostService, method, req, resp, nil)
}

// CallUnaryService invokes a unary method on an explicit Connect service name.
func (c *CursorDaemonClient) CallUnaryService(ctx context.Context, service, method string, req any, resp any) error {
	return c.callUnaryInternal(ctx, service, method, req, resp, nil)
}

func (c *CursorDaemonClient) callUnaryInternal(ctx context.Context, service, method string, req any, resp any, redactSecrets []string) error {
	if c == nil || c.socketPath == "" {
		return errors.New("cursor-daemon client has empty socket path")
	}
	method = strings.TrimPrefix(strings.TrimSpace(method), "/")
	service = strings.Trim(strings.TrimSpace(service), "/")
	if service == "" || method == "" {
		return errors.New("cursor-daemon service and method must be non-empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.unaryTimeout)
		defer cancel()
	}

	var payload []byte
	var err error
	if req == nil {
		payload = []byte("{}")
	} else {
		payload, err = json.Marshal(req)
		if err != nil {
			return fmt.Errorf("cursor-daemon %s marshal request: %s", method, cursorDaemonSanitizeError(err.Error(), redactSecrets...))
		}
		if bytes.Equal(bytes.TrimSpace(payload), []byte("null")) {
			payload = []byte("{}")
		}
	}

	proc := service + "/" + method
	httpResp, err := c.doWithOptionalFallback(ctx, "http://localhost/"+proc, "application/json", payload)
	if err != nil {
		return fmt.Errorf("cursor-daemon %s transport: %s", proc, cursorDaemonSanitizeError(err.Error(), redactSecrets...))
	}
	defer httpResp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(httpResp.Body, cursorDaemonMaxUnaryRespBytes+1))
	if err != nil {
		return fmt.Errorf("cursor-daemon %s read body: %s", proc, cursorDaemonSanitizeError(err.Error(), redactSecrets...))
	}
	if len(body) > cursorDaemonMaxUnaryRespBytes {
		return fmt.Errorf("cursor-daemon %s response exceeds %d bytes", proc, cursorDaemonMaxUnaryRespBytes)
	}
	if httpResp.StatusCode != http.StatusOK {
		return cursorDaemonParseConnectError(proc, httpResp.StatusCode, body, redactSecrets...)
	}
	if resp != nil && len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, resp); err != nil {
			return fmt.Errorf("cursor-daemon %s decode response: %s", proc, cursorDaemonSanitizeError(err.Error(), redactSecrets...))
		}
	}
	return nil
}

// CallServerStream invokes a server-streaming RPC using Connect 5-byte JSON framing.
func (c *CursorDaemonClient) CallServerStream(ctx context.Context, method string, req any, onMsg func(json.RawMessage) error) error {
	return c.CallServerStreamService(ctx, cursorDaemonAgentHostService, method, req, onMsg)
}

// CallServerStreamService invokes a server-streaming RPC on an explicit service name.
func (c *CursorDaemonClient) CallServerStreamService(ctx context.Context, service, method string, req any, onMsg func(json.RawMessage) error) error {
	if c == nil || c.socketPath == "" {
		return errors.New("cursor-daemon client has empty socket path")
	}
	method = strings.TrimPrefix(strings.TrimSpace(method), "/")
	service = strings.Trim(strings.TrimSpace(service), "/")
	if service == "" || method == "" {
		return errors.New("cursor-daemon service and method must be non-empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var rawJSON []byte
	var err error
	if req == nil {
		rawJSON = []byte("{}")
	} else {
		rawJSON, err = json.Marshal(req)
		if err != nil {
			return fmt.Errorf("cursor-daemon %s marshal request: %w", method, err)
		}
		if bytes.Equal(bytes.TrimSpace(rawJSON), []byte("null")) {
			rawJSON = []byte("{}")
		}
	}
	if len(rawJSON) > c.maxFrameBytes {
		return fmt.Errorf("cursor-daemon %s request exceeds max frame size: %w", method, ErrCursorDaemonFrameTooLarge)
	}

	framed := make([]byte, 5+len(rawJSON))
	framed[0] = 0x00
	binary.BigEndian.PutUint32(framed[1:5], uint32(len(rawJSON)))
	copy(framed[5:], rawJSON)

	proc := service + "/" + method
	httpResp, err := c.doWithOptionalFallback(ctx, "http://localhost/"+proc, "application/connect+json", framed)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("cursor-daemon %s stream transport: %w", proc, err)
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(httpResp.Body, 1<<20))
		return cursorDaemonParseConnectError(proc, httpResp.StatusCode, errBody)
	}

	// Ensure context cancellation immediately unblocks reads on both h2c and http1 bodies.
	stopClose := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = httpResp.Body.Close()
		case <-stopClose:
		}
	}()
	defer close(stopClose)

	reader := bufio.NewReaderSize(httpResp.Body, 32<<10)
	var hdr [5]byte
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := io.ReadFull(reader, hdr[:])
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, io.EOF) && n == 0 {
				return fmt.Errorf("cursor-daemon %s stream ended without end-stream frame: %w", proc, io.ErrUnexpectedEOF)
			}
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return fmt.Errorf("cursor-daemon %s truncated frame header: %w", proc, err)
			}
			return fmt.Errorf("cursor-daemon %s read frame header: %w", proc, err)
		}
		flags := hdr[0]
		frameLen := binary.BigEndian.Uint32(hdr[1:5])
		if uint64(frameLen) > uint64(c.maxFrameBytes) {
			return fmt.Errorf("cursor-daemon %s frame length %d > %d: %w", proc, frameLen, c.maxFrameBytes, ErrCursorDaemonFrameTooLarge)
		}
		if flags&0x01 != 0 {
			return fmt.Errorf("cursor-daemon %s compressed frame (flags=0x%02x) unsupported", proc, flags)
		}

		payload := make([]byte, frameLen)
		if frameLen > 0 {
			if _, err := io.ReadFull(reader, payload); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return fmt.Errorf("cursor-daemon %s read frame body: %w", proc, err)
			}
		}

		switch flags {
		case 0x00:
			if onMsg != nil {
				if err := onMsg(json.RawMessage(payload)); err != nil {
					if errors.Is(err, ErrCursorDaemonStopStream) {
						return nil
					}
					return err
				}
			}
		case 0x02:
			return cursorDaemonParseEndStream(proc, payload)
		default:
			return fmt.Errorf("cursor-daemon %s unknown connect frame flags 0x%02x", proc, flags)
		}
	}
}

func (c *CursorDaemonClient) doWithOptionalFallback(ctx context.Context, url, contentType string, body []byte) (*http.Response, error) {
	req, err := cursorDaemonBuildHTTPRequest(ctx, url, contentType, body)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err == nil || c.protocolMode != CursorDaemonProtocolAuto || c.http1Client == nil || ctx.Err() != nil {
		return resp, err
	}
	if !cursorDaemonLooksLikeH2PrefaceErr(err) {
		return nil, err
	}
	req1, err1 := cursorDaemonBuildHTTPRequest(ctx, url, contentType, body)
	if err1 != nil {
		return nil, err1
	}
	return c.http1Client.Do(req1)
}

func cursorDaemonBuildHTTPRequest(ctx context.Context, url, contentType string, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Connect-Protocol-Version", cursorDaemonConnectProtocolVer)
	req.Header.Set("Accept-Encoding", "identity")
	return req, nil
}

func cursorDaemonLooksLikeH2PrefaceErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "frame header") ||
		strings.Contains(s, "http2") ||
		strings.Contains(s, "preface") ||
		strings.Contains(s, "malformed") ||
		strings.Contains(s, "broken pipe") ||
		strings.Contains(s, "connection reset")
}

func cursorDaemonParseConnectError(proc string, status int, body []byte, redactSecrets ...string) *CursorDaemonRPCError {
	rpcErr := &CursorDaemonRPCError{
		Procedure:  proc,
		HTTPStatus: status,
	}
	var env struct {
		Code    string          `json:"code"`
		Message string          `json:"message"`
		Details json.RawMessage `json:"details"`
	}
	if len(bytes.TrimSpace(body)) > 0 && json.Unmarshal(body, &env) == nil && (env.Code != "" || env.Message != "") {
		rpcErr.Code = env.Code
		rpcErr.Message = cursorDaemonSanitizeError(env.Message, redactSecrets...)
		if len(env.Details) > 0 && len(redactSecrets) == 0 {
			rpcErr.Details = env.Details
		}
		return rpcErr
	}
	rpcErr.Code = cursorDaemonHTTPStatusToConnectCode(status)
	rpcErr.Message = cursorDaemonSanitizeError(strings.TrimSpace(string(body)), redactSecrets...)
	return rpcErr
}

func cursorDaemonParseEndStream(proc string, payload []byte) error {
	if len(bytes.TrimSpace(payload)) == 0 {
		return nil
	}
	var end struct {
		Error *struct {
			Code    string          `json:"code"`
			Message string          `json:"message"`
			Details json.RawMessage `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(payload, &end); err != nil {
		return fmt.Errorf("cursor-daemon %s invalid end-stream JSON: %w", proc, err)
	}
	if end.Error != nil && (end.Error.Code != "" || end.Error.Message != "") {
		return &CursorDaemonRPCError{
			Procedure: proc,
			Code:      end.Error.Code,
			Message:   cursorDaemonSanitizeError(end.Error.Message),
			Details:   end.Error.Details,
		}
	}
	return nil
}

func cursorDaemonHTTPStatusToConnectCode(status int) string {
	switch status {
	case http.StatusBadRequest:
		return CursorDaemonCodeInvalidArgument
	case http.StatusUnauthorized:
		return CursorDaemonCodeUnauthenticated
	case http.StatusForbidden:
		return CursorDaemonCodePermissionDenied
	case http.StatusNotFound, http.StatusNotImplemented:
		return CursorDaemonCodeUnimplemented
	case http.StatusTooManyRequests:
		return CursorDaemonCodeResourceExhausted
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return CursorDaemonCodeDeadlineExceeded
	case http.StatusConflict:
		return CursorDaemonCodeAlreadyExists
	case http.StatusPreconditionFailed:
		return CursorDaemonCodeFailedPrecondition
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		return CursorDaemonCodeUnavailable
	default:
		return CursorDaemonCodeUnknown
	}
}

func cursorDaemonSanitizeError(msg string, secrets ...string) string {
	out := strings.TrimSpace(msg)
	for _, s := range secrets {
		if s == "" {
			continue
		}
		out = strings.ReplaceAll(out, s, "[REDACTED]")
	}
	if len(out) > 256 {
		out = out[:256] + "..."
	}
	return out
}

// GetDaemonInfo calls agent.v1.AgentHostService/GetDaemonInfo.
func (c *CursorDaemonClient) GetDaemonInfo(ctx context.Context, req *CursorDaemonGetInfoRequest) (*CursorDaemonInfo, error) {
	if req == nil {
		req = &CursorDaemonGetInfoRequest{}
	}
	var resp CursorDaemonInfo
	if err := c.CallUnary(ctx, "GetDaemonInfo", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func cursorDaemonProbeInfo(ctx context.Context, client *CursorDaemonClient) (*CursorDaemonInfo, error) {
	if client == nil {
		return nil, errors.New("cursor daemon client is nil")
	}
	allowNewer := true
	info, err := client.GetDaemonInfo(ctx, &CursorDaemonGetInfoRequest{
		ExpectedAPISchemaRevision: "1",
		DesiredLocalLoopEnabled:   true,
		AllowNewerSchema:          &allowNewer,
	})
	if err == nil {
		return info, nil
	}
	var rpcErr *CursorDaemonRPCError
	if errors.As(err, &rpcErr) && rpcErr.Code == CursorDaemonCodeFailedPrecondition {
		return client.GetDaemonInfo(ctx, &CursorDaemonGetInfoRequest{
			ExpectedAPISchemaRevision: "1",
			DesiredLocalLoopEnabled:   false,
			AllowNewerSchema:          &allowNewer,
		})
	}
	return nil, err
}

// UpdateDaemonAuth pushes an in-memory access token without ever leaking secrets in errors.
func (c *CursorDaemonClient) UpdateDaemonAuth(ctx context.Context, req *CursorDaemonUpdateAuthRequest) (*CursorDaemonUpdateAuthResponse, error) {
	if req == nil {
		return nil, errors.New("cursor-daemon UpdateDaemonAuth request is nil")
	}
	var secrets []string
	if req.AccessToken != "" {
		secrets = append(secrets, req.AccessToken)
	}
	if req.ProxySettings != nil && req.ProxySettings.ProxyAuthorization != "" {
		secrets = append(secrets, req.ProxySettings.ProxyAuthorization)
	}
	var resp CursorDaemonUpdateAuthResponse
	if err := c.callUnaryInternal(ctx, cursorDaemonAgentHostService, "UpdateDaemonAuth", req, &resp, secrets); err != nil {
		return nil, err
	}
	if resp.RejectionReason != "" {
		resp.RejectionReason = cursorDaemonSanitizeError(resp.RejectionReason, secrets...)
	}
	return &resp, nil
}

// ShutdownDaemon calls agent.v1.AgentHostService/ShutdownDaemon.
func (c *CursorDaemonClient) ShutdownDaemon(ctx context.Context, req *CursorDaemonShutdownRequest) (*CursorDaemonShutdownResponse, error) {
	if req == nil {
		req = &CursorDaemonShutdownRequest{}
	}
	var resp CursorDaemonShutdownResponse
	if err := c.CallUnary(ctx, "ShutdownDaemon", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ListSessions calls agent.v1.AgentHostService/ListSessions.
func (c *CursorDaemonClient) ListSessions(ctx context.Context, req *CursorDaemonListSessionsRequest) (*CursorDaemonListSessionsResponse, error) {
	if req == nil {
		req = &CursorDaemonListSessionsRequest{}
	}
	var resp CursorDaemonListSessionsResponse
	if err := c.CallUnary(ctx, "ListSessions", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// WatchSessions streams session snapshot and status updates from agent-host-daemon.
func (c *CursorDaemonClient) WatchSessions(ctx context.Context, req *CursorDaemonWatchSessionsRequest, onEvent func(CursorDaemonWatchSessionsEvent) error) error {
	if req == nil {
		allWs := true
		req = &CursorDaemonWatchSessionsRequest{AllWorkspaces: &allWs}
	}
	return c.CallServerStream(ctx, "WatchSessions", req, func(raw json.RawMessage) error {
		var ev CursorDaemonWatchSessionsEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return fmt.Errorf("cursor-daemon WatchSessions decode: %w", err)
		}
		if onEvent != nil {
			return onEvent(ev)
		}
		return nil
	})
}

// HasSession calls agent.v1.AgentHostService/HasSession.
func (c *CursorDaemonClient) HasSession(ctx context.Context, sessionID string) (*CursorDaemonHasSessionResponse, error) {
	var resp CursorDaemonHasSessionResponse
	if err := c.CallUnary(ctx, "HasSession", &CursorDaemonHasSessionRequest{SessionID: sessionID}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CreateSession calls agent.v1.AgentHostService/CreateSession.
func (c *CursorDaemonClient) CreateSession(ctx context.Context, req *CursorDaemonCreateSessionRequest) (*CursorDaemonCreateSessionResponse, error) {
	if req == nil {
		req = &CursorDaemonCreateSessionRequest{}
	}
	var resp CursorDaemonCreateSessionResponse
	if err := c.CallUnary(ctx, "CreateSession", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ForkSession calls agent.v1.AgentHostService/ForkSession.
func (c *CursorDaemonClient) ForkSession(ctx context.Context, req *CursorDaemonForkSessionRequest) (*CursorDaemonForkSessionResponse, error) {
	if req == nil {
		req = &CursorDaemonForkSessionRequest{}
	}
	var resp CursorDaemonForkSessionResponse
	if err := c.CallUnary(ctx, "ForkSession", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// DeleteSession calls agent.v1.AgentHostService/DeleteSession.
func (c *CursorDaemonClient) DeleteSession(ctx context.Context, sessionID string) (*CursorDaemonDeleteSessionResponse, error) {
	var resp CursorDaemonDeleteSessionResponse
	if err := c.CallUnary(ctx, "DeleteSession", &CursorDaemonDeleteSessionRequest{SessionID: sessionID}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// SetSessionTitle calls agent.v1.AgentHostService/SetSessionTitle.
func (c *CursorDaemonClient) SetSessionTitle(ctx context.Context, sessionID string, title *string) (*CursorDaemonSetSessionTitleResponse, error) {
	var resp CursorDaemonSetSessionTitleResponse
	if err := c.CallUnary(ctx, "SetSessionTitle", &CursorDaemonSetSessionTitleRequest{SessionID: sessionID, Title: title}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ListModels calls agent.v1.AgentHostService/ListModels.
func (c *CursorDaemonClient) ListModels(ctx context.Context, refresh bool) (*CursorDaemonListModelsResponse, error) {
	var resp CursorDaemonListModelsResponse
	if err := c.CallUnary(ctx, "ListModels", &CursorDaemonListModelsRequest{Refresh: refresh}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// SendMessage calls agent.v1.AgentHostService/SendMessage.
func (c *CursorDaemonClient) SendMessage(ctx context.Context, req *CursorDaemonSendMessageRequest) (*CursorDaemonSendMessageResponse, error) {
	if req == nil {
		req = &CursorDaemonSendMessageRequest{}
	}
	var resp CursorDaemonSendMessageResponse
	if err := c.CallUnary(ctx, "SendMessage", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// InterruptTurn calls agent.v1.AgentHostService/InterruptTurn.
func (c *CursorDaemonClient) InterruptTurn(ctx context.Context, req *CursorDaemonInterruptTurnRequest) (*CursorDaemonInterruptTurnResponse, error) {
	if req == nil {
		req = &CursorDaemonInterruptTurnRequest{}
	}
	var resp CursorDaemonInterruptTurnResponse
	if err := c.CallUnary(ctx, "InterruptTurn", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ListQueuedTurns calls agent.v1.AgentHostService/ListQueuedTurns (Grok 3.34+).
func (c *CursorDaemonClient) ListQueuedTurns(ctx context.Context, sessionID string) (*CursorDaemonListQueuedTurnsResponse, error) {
	var resp CursorDaemonListQueuedTurnsResponse
	if err := c.CallUnary(ctx, "ListQueuedTurns", &CursorDaemonListQueuedTurnsRequest{SessionID: sessionID}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// HoldQueuedTurn calls agent.v1.AgentHostService/HoldQueuedTurn (Grok 3.34+).
func (c *CursorDaemonClient) HoldQueuedTurn(ctx context.Context, req *CursorDaemonHoldQueuedTurnRequest) (*CursorDaemonHoldQueuedTurnResponse, error) {
	if req == nil {
		req = &CursorDaemonHoldQueuedTurnRequest{}
	}
	var resp CursorDaemonHoldQueuedTurnResponse
	if err := c.CallUnary(ctx, "HoldQueuedTurn", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CancelQueuedTurn calls agent.v1.AgentHostService/CancelQueuedTurn.
func (c *CursorDaemonClient) CancelQueuedTurn(ctx context.Context, req *CursorDaemonCancelQueuedTurnRequest) (*CursorDaemonCancelQueuedTurnResponse, error) {
	if req == nil {
		req = &CursorDaemonCancelQueuedTurnRequest{}
	}
	var resp CursorDaemonCancelQueuedTurnResponse
	if err := c.CallUnary(ctx, "CancelQueuedTurn", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ReorderQueuedTurns calls agent.v1.AgentHostService/ReorderQueuedTurns.
func (c *CursorDaemonClient) ReorderQueuedTurns(ctx context.Context, sessionID string, turnIDs []string) (*CursorDaemonReorderQueuedTurnsResponse, error) {
	var resp CursorDaemonReorderQueuedTurnsResponse
	if err := c.CallUnary(ctx, "ReorderQueuedTurns", &CursorDaemonReorderQueuedTurnsRequest{SessionID: sessionID, TurnIDs: turnIDs}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// EditQueuedTurn calls agent.v1.AgentHostService/EditQueuedTurn.
func (c *CursorDaemonClient) EditQueuedTurn(ctx context.Context, req *CursorDaemonEditQueuedTurnRequest) (*CursorDaemonEditQueuedTurnResponse, error) {
	if req == nil {
		req = &CursorDaemonEditQueuedTurnRequest{}
	}
	var resp CursorDaemonEditQueuedTurnResponse
	if err := c.CallUnary(ctx, "EditQueuedTurn", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// WatchSessionInteractions streams pending interactions for a session.
func (c *CursorDaemonClient) WatchSessionInteractions(ctx context.Context, sessionID string, onEvent func(CursorDaemonInteractionsEvent) error) error {
	return c.CallServerStream(ctx, "WatchSessionInteractions", &CursorDaemonWatchInteractionsRequest{SessionID: sessionID}, func(raw json.RawMessage) error {
		var ev CursorDaemonInteractionsEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return fmt.Errorf("cursor-daemon WatchSessionInteractions decode: %w", err)
		}
		if onEvent != nil {
			return onEvent(ev)
		}
		return nil
	})
}

// RespondToInteraction calls agent.v1.AgentHostService/RespondToInteraction.
func (c *CursorDaemonClient) RespondToInteraction(ctx context.Context, req *CursorDaemonRespondToInteractionRequest) (*CursorDaemonRespondToInteractionResponse, error) {
	if req == nil {
		req = &CursorDaemonRespondToInteractionRequest{}
	}
	var resp CursorDaemonRespondToInteractionResponse
	if err := c.CallUnary(ctx, "RespondToInteraction", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// WatchSessionTurnLifecycle streams turn lifecycle events for one session.
func (c *CursorDaemonClient) WatchSessionTurnLifecycle(ctx context.Context, sessionID string, onEvent func(CursorDaemonTurnLifecycleEvent) error) error {
	return c.CallServerStream(ctx, "WatchSessionTurnLifecycle", &CursorDaemonWatchTurnLifecycleRequest{SessionID: sessionID}, func(raw json.RawMessage) error {
		var ev CursorDaemonTurnLifecycleEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return fmt.Errorf("cursor-daemon WatchSessionTurnLifecycle decode: %w", err)
		}
		if onEvent != nil {
			return onEvent(ev)
		}
		return nil
	})
}

// WatchTurns streams turn start/settled events across sessions (Grok 3.34+).
func (c *CursorDaemonClient) WatchTurns(ctx context.Context, clientInstanceID string, onEvent func(CursorDaemonWatchTurnsEvent) error) error {
	return c.CallServerStream(ctx, "WatchTurns", &CursorDaemonWatchTurnsRequest{ClientInstanceID: clientInstanceID}, func(raw json.RawMessage) error {
		var ev CursorDaemonWatchTurnsEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return fmt.Errorf("cursor-daemon WatchTurns decode: %w", err)
		}
		if onEvent != nil {
			return onEvent(ev)
		}
		return nil
	})
}

// AttachSession streams live AgentHostSessionEvent frames for a session.
func (c *CursorDaemonClient) AttachSession(ctx context.Context, req *CursorDaemonAttachSessionRequest, onEvent func(CursorDaemonSessionEvent) error) error {
	if req == nil {
		req = &CursorDaemonAttachSessionRequest{}
	}
	return c.CallServerStream(ctx, "AttachSession", req, func(raw json.RawMessage) error {
		var ev CursorDaemonSessionEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return fmt.Errorf("cursor-daemon AttachSession decode: %w", err)
		}
		if onEvent != nil {
			return onEvent(ev)
		}
		return nil
	})
}

// RestoreFileCheckpoints calls agent.v1.AgentHostService/RestoreFileCheckpoints.
func (c *CursorDaemonClient) RestoreFileCheckpoints(ctx context.Context, req *CursorDaemonRestoreCheckpointsRequest) (*CursorDaemonRestoreCheckpointsResponse, error) {
	if req == nil {
		req = &CursorDaemonRestoreCheckpointsRequest{}
	}
	var resp CursorDaemonRestoreCheckpointsResponse
	if err := c.CallUnary(ctx, "RestoreFileCheckpoints", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// NewCursorDaemonAskQuestionReply builds a RespondToInteraction request for AskQuestion.
func NewCursorDaemonAskQuestionReply(sessionID, interactionID string, queryID uint32, answers []CursorDaemonAskQuestionAnswer) *CursorDaemonRespondToInteractionRequest {
	return &CursorDaemonRespondToInteractionRequest{
		SessionID:     sessionID,
		InteractionID: interactionID,
		InteractionResponse: &CursorDaemonInteractionResponse{
			ID: queryID,
			AskQuestionInteractionResponse: &CursorDaemonAskQuestionResponse{
				Result: &CursorDaemonAskQuestionResult{
					Success: &CursorDaemonAskQuestionSuccess{Answers: answers},
				},
			},
		},
	}
}

// NewCursorDaemonCreatePlanReply builds a RespondToInteraction request for CreatePlan.
func NewCursorDaemonCreatePlanReply(sessionID, interactionID string, queryID uint32, planURI, rejectErr string) *CursorDaemonRespondToInteractionRequest {
	res := &CursorDaemonCreatePlanResult{PlanURI: planURI}
	if rejectErr != "" {
		res.Error = &CursorDaemonCreatePlanError{Error: rejectErr}
	} else {
		res.Success = &CursorDaemonEmpty{}
	}
	return &CursorDaemonRespondToInteractionRequest{
		SessionID:     sessionID,
		InteractionID: interactionID,
		InteractionResponse: &CursorDaemonInteractionResponse{
			ID:                        queryID,
			CreatePlanRequestResponse: &CursorDaemonCreatePlanResponse{Result: res},
		},
	}
}

// NewCursorDaemonSwitchModeReply builds a RespondToInteraction request for SwitchMode.
func NewCursorDaemonSwitchModeReply(sessionID, interactionID string, queryID uint32, approved bool, rejectReason string) *CursorDaemonRespondToInteractionRequest {
	sw := &CursorDaemonSwitchModeResponse{}
	if approved {
		sw.Approved = &CursorDaemonEmpty{}
	} else {
		sw.Rejected = &CursorDaemonRejectedReason{Reason: rejectReason}
	}
	return &CursorDaemonRespondToInteractionRequest{
		SessionID:     sessionID,
		InteractionID: interactionID,
		InteractionResponse: &CursorDaemonInteractionResponse{
			ID:                        queryID,
			SwitchModeRequestResponse: sw,
		},
	}
}

// NewCursorDaemonMcpAuthReply builds a RespondToInteraction request for McpAuth.
func NewCursorDaemonMcpAuthReply(sessionID, interactionID string, queryID uint32, approved bool, rejectReason string) *CursorDaemonRespondToInteractionRequest {
	ma := &CursorDaemonMcpAuthResponse{}
	if approved {
		ma.Approved = &CursorDaemonEmpty{}
	} else {
		ma.Rejected = &CursorDaemonRejectedReason{Reason: rejectReason}
	}
	return &CursorDaemonRespondToInteractionRequest{
		SessionID:     sessionID,
		InteractionID: interactionID,
		InteractionResponse: &CursorDaemonInteractionResponse{
			ID:                     queryID,
			McpAuthRequestResponse: ma,
		},
	}
}

// NewCursorDaemonAskQuestionRejectReply builds a rejection RespondToInteraction request for AskQuestion.
func NewCursorDaemonAskQuestionRejectReply(sessionID, interactionID string, queryID uint32, reason string) *CursorDaemonRespondToInteractionRequest {
	return &CursorDaemonRespondToInteractionRequest{
		SessionID:     sessionID,
		InteractionID: interactionID,
		InteractionResponse: &CursorDaemonInteractionResponse{
			ID: queryID,
			AskQuestionInteractionResponse: &CursorDaemonAskQuestionResponse{
				Result: &CursorDaemonAskQuestionResult{
					Rejected: &CursorDaemonAskQuestionRejected{Reason: reason},
				},
			},
		},
	}
}

// NewCursorDaemonWebSearchReply builds a RespondToInteraction request for WebSearch.
func NewCursorDaemonWebSearchReply(sessionID, interactionID string, queryID uint32, approved bool, rejectReason string) *CursorDaemonRespondToInteractionRequest {
	ws := &CursorDaemonWebSearchResponse{}
	if approved {
		ws.Approved = &CursorDaemonEmpty{}
	} else {
		ws.Rejected = &CursorDaemonRejectedReason{Reason: rejectReason}
	}
	return &CursorDaemonRespondToInteractionRequest{
		SessionID:     sessionID,
		InteractionID: interactionID,
		InteractionResponse: &CursorDaemonInteractionResponse{
			ID:                       queryID,
			WebSearchRequestResponse: ws,
		},
	}
}

// NewCursorDaemonWebFetchReply builds a RespondToInteraction request for WebFetch.
func NewCursorDaemonWebFetchReply(sessionID, interactionID string, queryID uint32, approved bool, rejectReason string) *CursorDaemonRespondToInteractionRequest {
	wf := &CursorDaemonWebFetchResponse{}
	if approved {
		wf.Approved = &CursorDaemonEmpty{}
	} else {
		wf.Rejected = &CursorDaemonRejectedReason{Reason: rejectReason}
	}
	return &CursorDaemonRespondToInteractionRequest{
		SessionID:     sessionID,
		InteractionID: interactionID,
		InteractionResponse: &CursorDaemonInteractionResponse{
			ID:                      queryID,
			WebFetchRequestResponse: wf,
		},
	}
}

// NormalizeCursorDaemonMcpElicitationAction maps shorthand and legacy action names to proto3 JSON enums.
func NormalizeCursorDaemonMcpElicitationAction(action string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(action)) {
	case "ACCEPT", CursorDaemonMcpElicitationAccept, "MCP_ELICITATION_RESPONSE_ACTION_ACCEPT":
		return CursorDaemonMcpElicitationAccept, true
	case "DECLINE", "DENY", CursorDaemonMcpElicitationDecline, "MCP_ELICITATION_RESPONSE_ACTION_DECLINE":
		return CursorDaemonMcpElicitationDecline, true
	case "CANCEL", CursorDaemonMcpElicitationCancel, "MCP_ELICITATION_RESPONSE_ACTION_CANCEL":
		return CursorDaemonMcpElicitationCancel, true
	default:
		return "", false
	}
}

// NewCursorDaemonMcpElicitationReply builds a RespondToInteraction request for McpElicitation.
func NewCursorDaemonMcpElicitationReply(sessionID, interactionID, action string, content json.RawMessage) *CursorDaemonRespondToInteractionRequest {
	norm, ok := NormalizeCursorDaemonMcpElicitationAction(action)
	if !ok {
		norm = CursorDaemonMcpElicitationDecline
	}
	return &CursorDaemonRespondToInteractionRequest{
		SessionID:     sessionID,
		InteractionID: interactionID,
		McpElicitation: &CursorDaemonMcpElicitationResponse{
			Action:  norm,
			Content: content,
		},
	}
}

// NewCursorDaemonExecApprovalReply builds a RespondToInteraction request for ExecApproval.
func NewCursorDaemonExecApprovalReply(sessionID, interactionID string, approved bool, reason string, allowlist []string) *CursorDaemonRespondToInteractionRequest {
	answeredByPerson := true
	return &CursorDaemonRespondToInteractionRequest{
		SessionID:     sessionID,
		InteractionID: interactionID,
		ExecApproval: &CursorDaemonApprovalResult{
			Approved:            approved,
			Reason:              reason,
			AllowlistEntries:    allowlist,
			AnsweredByThePerson: &answeredByPerson,
		},
	}
}

// CursorDaemonDiscoverOptions configures local socket discovery.
type CursorDaemonDiscoverOptions struct {
	HomeDir      string
	ExtraRoots   []string
	ProbeInfo    bool
	ProbeTimeout time.Duration
	ProtocolMode CursorDaemonProtocolMode
}

// DiscoverCursorDaemonSockets locates live agent-host-daemon Unix sockets in standard roots.
func DiscoverCursorDaemonSockets(ctx context.Context, opts CursorDaemonDiscoverOptions) []CursorDaemonDiscoveredSocket {
	home := strings.TrimSpace(opts.HomeDir)
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	probeTimeout := opts.ProbeTimeout
	if probeTimeout <= 0 {
		probeTimeout = 1500 * time.Millisecond
	}

	type candidate struct {
		root   string
		source string
	}
	var roots []candidate
	if home != "" {
		roots = append(roots,
			candidate{root: filepath.Join(home, ".grok", "agent-host-daemon"), source: "grok-daemon"},
			candidate{root: filepath.Join(home, ".molten-glass"), source: "molten-glass"},
			candidate{root: filepath.Join(home, ".cursor-agents"), source: "cursor-agents"},
			candidate{root: filepath.Join(home, ".agent-monitor", "cursor-agents"), source: "agent-monitor"},
		)
	}
	for _, r := range opts.ExtraRoots {
		if strings.TrimSpace(r) != "" {
			roots = append(roots, candidate{root: filepath.Clean(r), source: "extra"})
		}
	}

	seen := map[string]struct{}{}
	var out []CursorDaemonDiscoveredSocket
	addSocket := func(sockPath, source string) {
		clean := filepath.Clean(sockPath)
		if _, dup := seen[clean]; dup {
			return
		}
		seen[clean] = struct{}{}
		entry, ok := cursorDaemonInspectSocket(ctx, clean, source, opts.ProbeInfo, probeTimeout, opts.ProtocolMode)
		if ok {
			out = append(out, entry)
		}
	}

	for _, c := range roots {
		addSocket(filepath.Join(c.root, "daemon.sock"), c.source)
		backendMatches, _ := filepath.Glob(filepath.Join(c.root, "backends", "*", "daemon.sock"))
		sort.Strings(backendMatches)
		for _, m := range backendMatches {
			addSocket(m, c.source+":backend")
		}
	}
	return out
}

func cursorDaemonInspectSocket(ctx context.Context, sockPath, source string, probeInfo bool, probeTimeout time.Duration, protoMode CursorDaemonProtocolMode) (CursorDaemonDiscoveredSocket, bool) {
	dir := filepath.Dir(sockPath)
	if !cursorDaemonDirSafe(dir) {
		return CursorDaemonDiscoveredSocket{}, false
	}
	fi, err := os.Lstat(sockPath)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || fi.Mode()&os.ModeSocket == 0 || !cursorDaemonOwnedBySelf(fi) {
		return CursorDaemonDiscoveredSocket{}, false
	}

	res := CursorDaemonDiscoveredSocket{
		SocketPath: sockPath,
		Source:     source,
	}

	metaPath := filepath.Join(dir, "daemon.json")
	if mfi, err := os.Lstat(metaPath); err == nil {
		if mfi.Mode()&os.ModeSymlink != 0 || !mfi.Mode().IsRegular() || !cursorDaemonOwnedBySelf(mfi) || mfi.Mode().Perm()&0o022 != 0 {
			return CursorDaemonDiscoveredSocket{}, false
		}
		f, err := os.OpenFile(metaPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return CursorDaemonDiscoveredSocket{}, false
		}
		raw, rerr := io.ReadAll(io.LimitReader(f, 1<<20))
		_ = f.Close()
		if rerr == nil && len(raw) > 0 {
			var meta map[string]any
			if json.Unmarshal(raw, &meta) == nil {
				res.MetaPath = metaPath
				if pf, ok := meta["pid"].(float64); ok && int(pf) > 0 {
					res.PID = int(pf)
					if !cursorDaemonPIDAlive(res.PID) {
						return CursorDaemonDiscoveredSocket{}, false
					}
				}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return CursorDaemonDiscoveredSocket{}, false
	}

	if probeInfo {
		probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
		defer cancel()
		mode := protoMode
		if mode == "" {
			mode = CursorDaemonProtocolH2C
		}
		client := NewCursorDaemonClient(sockPath,
			WithCursorDaemonProtocolMode(mode),
			WithCursorDaemonDialTimeout(min(probeTimeout, 500*time.Millisecond)),
			WithCursorDaemonUnaryTimeout(probeTimeout),
		)
		defer client.Close()
		info, err := cursorDaemonProbeInfo(probeCtx, client)
		if err != nil {
			return CursorDaemonDiscoveredSocket{}, false
		}
		res.Reachable = true
		res.Info = info
		if res.PID == 0 && info.ProcessPID > 0 {
			res.PID = int(info.ProcessPID)
		}
		res.Capabilities = CursorDaemonCapabilitiesFromInfo(info)
		return res, true
	}

	conn, err := net.DialTimeout("unix", sockPath, min(probeTimeout, 250*time.Millisecond))
	if err != nil {
		return CursorDaemonDiscoveredSocket{}, false
	}
	_ = conn.Close()
	res.Reachable = true
	return res, true
}

// CursorDaemonRuntimeSearchOptions configures bundled runtime discovery.
type CursorDaemonRuntimeSearchOptions struct {
	AppBundles []string
}

var cursorDaemonDefaultAppBundles = []string{
	"/Applications/Grok Build.app",
	"/Applications/Cursor.app",
}

var (
	cursorDaemonReVersion     = regexp.MustCompile(`cursorVersion:"([^"]+)"`)
	cursorDaemonRePlistVer    = regexp.MustCompile(`<key>CFBundleShortVersionString</key>\s*<string>([^<]+)</string>`)
	cursorDaemonReServiceMeth = regexp.MustCompile(`name:"([A-Za-z0-9_]+)",I:[A-Za-z0-9_$]+,O:[A-Za-z0-9_$]+,kind:MethodKind\.(Unary|ServerStreaming|ClientStreaming|BiDiStreaming)`)
)

// FindCursorDaemonRuntime finds the preferred bundled Node + daemon.cjs runtime.
func FindCursorDaemonRuntime(opts CursorDaemonRuntimeSearchOptions) (*CursorDaemonRuntime, error) {
	bundles := opts.AppBundles
	if len(bundles) == 0 {
		bundles = cursorDaemonDefaultAppBundles
	}
	for _, appPath := range bundles {
		rt, ok := cursorDaemonInspectRuntimeBundle(appPath)
		if ok {
			return rt, nil
		}
	}
	return nil, ErrCursorDaemonNoRuntime
}

func cursorDaemonInspectRuntimeBundle(appPath string) (*CursorDaemonRuntime, bool) {
	cleanApp := filepath.Clean(strings.TrimSpace(appPath))
	if cleanApp == "" {
		return nil, false
	}
	nodePath := filepath.Join(cleanApp, "Contents", "Resources", "app", "resources", "helpers", "node")
	scriptPath := filepath.Join(cleanApp, "Contents", "Resources", "app", "extensions", "cursor-agent-host", "dist", "agent-host-daemon", "dist", "bin", "daemon.cjs")

	nfi, err := os.Stat(nodePath)
	if err != nil || !nfi.Mode().IsRegular() || nfi.Mode().Perm()&0o111 == 0 {
		return nil, false
	}
	sfi, err := os.Stat(scriptPath)
	if err != nil || !sfi.Mode().IsRegular() {
		return nil, false
	}

	appName := strings.TrimSuffix(filepath.Base(cleanApp), ".app")
	ver, caps := cursorDaemonInspectBundleMetadata(cleanApp, scriptPath)
	return &CursorDaemonRuntime{
		AppName:          appName,
		AppBundlePath:    cleanApp,
		Version:          ver,
		NodePath:         nodePath,
		DaemonScriptPath: scriptPath,
		Capabilities:     caps,
	}, true
}

type cursorDaemonMetaCacheKey struct {
	appPath    string
	scriptPath string
	size       int64
	modNano    int64
	plistNano  int64
}

type cursorDaemonMetaCacheVal struct {
	version string
	caps    CursorDaemonCapabilities
}

var cursorDaemonMetaCache = struct {
	mu sync.Mutex
	m  map[cursorDaemonMetaCacheKey]cursorDaemonMetaCacheVal
}{m: map[cursorDaemonMetaCacheKey]cursorDaemonMetaCacheVal{}}

func cursorDaemonInspectBundleMetadata(appPath, scriptPath string) (string, CursorDaemonCapabilities) {
	var cacheKey cursorDaemonMetaCacheKey
	cacheable := false
	if fi, err := os.Stat(scriptPath); err == nil {
		var plistNano int64
		if pfi, perr := os.Stat(filepath.Join(appPath, "Contents", "Info.plist")); perr == nil {
			plistNano = pfi.ModTime().UnixNano()
		}
		cacheKey = cursorDaemonMetaCacheKey{
			appPath:    appPath,
			scriptPath: scriptPath,
			size:       fi.Size(),
			modNano:    fi.ModTime().UnixNano(),
			plistNano:  plistNano,
		}
		cacheable = true
		cursorDaemonMetaCache.mu.Lock()
		if v, ok := cursorDaemonMetaCache.m[cacheKey]; ok {
			cursorDaemonMetaCache.mu.Unlock()
			return v.version, v.caps
		}
		cursorDaemonMetaCache.mu.Unlock()
	}

	var caps CursorDaemonCapabilities
	var version string

	// Read daemon.cjs statically without executing it to extract exact capabilities.
	if raw, err := os.ReadFile(scriptPath); err == nil {
		if m := cursorDaemonReVersion.FindSubmatch(raw); len(m) == 2 {
			version = string(m[1])
		}
		methods := cursorDaemonExtractAgentHostMethods(raw)
		hasMethod := func(name string) bool {
			if _, ok := methods[name]; ok {
				return true
			}
			return bytes.Contains(raw, []byte(`name:"`+name+`"`))
		}
		hasHold := hasMethod("HoldQueuedTurn")
		hasListQ := hasMethod("ListQueuedTurns")
		hasCancelQ := hasMethod("CancelQueuedTurn")
		hasReorderQ := hasMethod("ReorderQueuedTurns")
		hasEditQ := hasMethod("EditQueuedTurn")

		caps.HasBasicQueueControls = hasCancelQ && hasReorderQ && hasEditQ
		caps.HasQueueControls = hasHold && hasListQ && caps.HasBasicQueueControls
		caps.HasWatchTurns = hasMethod("WatchTurns")
		caps.HasWatchTurnLifecycle = hasMethod("WatchSessionTurnLifecycle")
		caps.HasMemoryService = bytes.Contains(raw, []byte(`typeName:"agent.v1.AgentHostMemoryService"`))
		caps.HasStopOnStdinClose = bytes.Contains(raw, []byte(`--stop-on-stdin-close`))
		caps.HasEnableProposal = bytes.Contains(raw, []byte(`--enable-proposal`))
		caps.SupportsGrokBuildAPIKey = bytes.Contains(raw, []byte(cursorDaemonEnvGrokBuildAPIKey))
		caps.SupportsCursorAPIKey = bytes.Contains(raw, []byte(cursorDaemonEnvCursorAPIKey))
		caps.MethodCount = len(methods)
	}

	if version == "" {
		plistPath := filepath.Join(appPath, "Contents", "Info.plist")
		if pb, err := os.ReadFile(plistPath); err == nil {
			if m := cursorDaemonRePlistVer.FindSubmatch(pb); len(m) == 2 {
				version = strings.TrimSpace(string(m[1]))
			}
		}
	}
	if cacheable {
		cursorDaemonMetaCache.mu.Lock()
		if len(cursorDaemonMetaCache.m) >= 32 {
			clear(cursorDaemonMetaCache.m)
		}
		cursorDaemonMetaCache.m[cacheKey] = cursorDaemonMetaCacheVal{version: version, caps: caps}
		cursorDaemonMetaCache.mu.Unlock()
	}
	return version, caps
}

func cursorDaemonExtractAgentHostMethods(raw []byte) map[string]struct{} {
	out := map[string]struct{}{}
	marker := []byte(`typeName:"agent.v1.AgentHostService"`)
	idx := bytes.Index(raw, marker)
	if idx < 0 {
		return out
	}
	sub := raw[idx:]
	mIdx := bytes.Index(sub, []byte(`methods:{`))
	if mIdx < 0 {
		return out
	}
	bodyStart := mIdx + len(`methods:`)
	depth := 0
	bodyEnd := -1
	for i := bodyStart; i < len(sub); i++ {
		switch sub[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				bodyEnd = i + 1
			}
		}
		if bodyEnd >= 0 {
			break
		}
	}
	if bodyEnd < 0 {
		return out
	}
	// Strip esbuild line continuations and whitespace before matching method descriptors.
	flat := make([]byte, 0, bodyEnd-bodyStart)
	body := sub[bodyStart:bodyEnd]
	for i := 0; i < len(body); i++ {
		b := body[i]
		if b == '\\' && i+1 < len(body) && body[i+1] == '\n' {
			i++
			continue
		}
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' {
			continue
		}
		flat = append(flat, b)
	}
	for _, m := range cursorDaemonReServiceMeth.FindAllSubmatch(flat, -1) {
		if len(m) >= 2 {
			out[string(m[1])] = struct{}{}
		}
	}
	return out
}

// CursorDaemonCapabilitiesFromInfo infers feature flags from a live GetDaemonInfo reply.
func CursorDaemonCapabilitiesFromInfo(info *CursorDaemonInfo) CursorDaemonCapabilities {
	var caps CursorDaemonCapabilities
	if info == nil {
		return caps
	}
	caps.HasBasicQueueControls = true
	caps.HasWatchTurnLifecycle = true
	caps.SupportsCursorAPIKey = true
	for _, tok := range info.Capabilities {
		switch tok {
		case "agent_host_proposed_memory.v1":
			caps.HasMemoryService = true
		case "history_tree.v1", "agent_host_message_reactions.v1", "agent_host_cloud_session_queue.v1":
			caps.HasQueueControls = true
			caps.HasWatchTurns = true
			caps.SupportsGrokBuildAPIKey = true
		}
	}
	if cursorDaemonVersionAtLeast(info.DaemonVersion, 3, 34) {
		caps.HasQueueControls = true
		caps.HasWatchTurns = true
		caps.HasStopOnStdinClose = true
		caps.HasEnableProposal = true
		caps.SupportsGrokBuildAPIKey = true
	}
	return caps
}

func cursorDaemonVersionAtLeast(ver string, major, minor int) bool {
	parts := strings.Split(strings.TrimSpace(ver), ".")
	if len(parts) < 2 {
		return false
	}
	maj, err1 := strconv.Atoi(parts[0])
	minV, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return false
	}
	return maj > major || (maj == major && minV >= minor)
}

// CursorDaemonAuthInput holds in-memory auth credentials pushed via UpdateDaemonAuth.
type CursorDaemonAuthInput struct {
	ClientInstanceID   string
	AccessToken        string
	IssuedAtMs         int64
	ExpiresAtMs        int64
	SignedOut          bool
	SelectedTeamID     *int32
	ProxySettings      *CursorDaemonProxySettings
	PushesTeamSettings bool
}

// CursorDaemonSupervisorConfig configures a managed agent-host-daemon child process.
type CursorDaemonSupervisorConfig struct {
	Runtime                  *CursorDaemonRuntime
	BaseDir                  string
	SocketPath               string
	AgentsDir                string
	BlobsDir                 string
	MCPStateDir              string
	DisableLocalLoop         bool
	TrustedWorkspaces        string
	DisableTrustedWorkspaces bool
	EnableProposals          []string
	StopOnStdinClose         *bool
	AuthMode                 CursorDaemonAuthMode
	APIKey                   string
	APIKeyEnvVar             string
	StartupTimeout           time.Duration
	ShutdownTimeout          time.Duration
	ClientInstanceID         string
	ProtocolMode             CursorDaemonProtocolMode
	CommandFactory           func(ctx context.Context, name string, args ...string) *exec.Cmd
	OnInteractionChange      func(sessionID string, pending []CursorDaemonPendingInteraction)
}

// CursorDaemonSupervisor manages the lifecycle and interaction watches of daemon.cjs.
type CursorDaemonSupervisor struct {
	cfg CursorDaemonSupervisorConfig

	mu           sync.Mutex
	gen          uint64
	starting     bool
	startWait    chan struct{}
	runtime      *CursorDaemonRuntime
	cmd          *exec.Cmd
	stdin        io.WriteCloser
	exitCh       chan error
	client       *CursorDaemonClient
	info         *CursorDaemonInfo
	started      bool
	watchers     map[string]*cursorDaemonSessionWatch
	interactions map[string][]CursorDaemonPendingInteraction
}

type cursorDaemonSessionWatch struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// NewCursorDaemonSupervisor creates a supervisor without starting any process.
func NewCursorDaemonSupervisor(cfg CursorDaemonSupervisorConfig) *CursorDaemonSupervisor {
	return &CursorDaemonSupervisor{
		cfg:          cfg,
		watchers:     map[string]*cursorDaemonSessionWatch{},
		interactions: map[string][]CursorDaemonPendingInteraction{},
	}
}

func (s *CursorDaemonSupervisor) resolvePathsLocked() (baseDir, sockPath, agentsDir, blobsDir, mcpDir string, err error) {
	baseDir = strings.TrimSpace(s.cfg.BaseDir)
	if baseDir == "" {
		home, herr := os.UserHomeDir()
		if herr != nil || home == "" {
			return "", "", "", "", "", errors.New("cursor-daemon supervisor cannot determine home dir")
		}
		baseDir = filepath.Join(home, ".agent-monitor", "cursor-agents")
	}
	baseDir = filepath.Clean(baseDir)

	sockPath = strings.TrimSpace(s.cfg.SocketPath)
	if sockPath == "" {
		sockPath = filepath.Join(baseDir, "daemon.sock")
	}
	sockPath = filepath.Clean(sockPath)
	if len(sockPath) > cursorDaemonMaxUnixSockPathLen {
		return "", "", "", "", "", fmt.Errorf("cursor-daemon socket path exceeds %d bytes: %d", cursorDaemonMaxUnixSockPathLen, len(sockPath))
	}

	agentsDir = strings.TrimSpace(s.cfg.AgentsDir)
	if agentsDir == "" {
		agentsDir = baseDir
	}
	blobsDir = strings.TrimSpace(s.cfg.BlobsDir)
	if blobsDir == "" {
		blobsDir = baseDir
	}
	mcpDir = strings.TrimSpace(s.cfg.MCPStateDir)
	if mcpDir == "" {
		mcpDir = filepath.Join(agentsDir, "mcp")
	}
	return baseDir, sockPath, filepath.Clean(agentsDir), filepath.Clean(blobsDir), filepath.Clean(mcpDir), nil
}

func (s *CursorDaemonSupervisor) resolveRuntimeLocked() (*CursorDaemonRuntime, error) {
	if s.runtime != nil {
		return s.runtime, nil
	}
	if s.cfg.Runtime != nil {
		s.runtime = s.cfg.Runtime
		return s.runtime, nil
	}
	rt, err := FindCursorDaemonRuntime(CursorDaemonRuntimeSearchOptions{})
	if err != nil {
		return nil, err
	}
	s.runtime = rt
	return rt, nil
}

// BuildArgs returns the exact CLI arguments used to launch daemon.cjs.
func (s *CursorDaemonSupervisor) BuildArgs() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rt, err := s.resolveRuntimeLocked()
	if err != nil {
		return nil, err
	}
	_, sockPath, agentsDir, blobsDir, mcpDir, err := s.resolvePathsLocked()
	if err != nil {
		return nil, err
	}
	return s.buildArgsLocked(rt, sockPath, agentsDir, blobsDir, mcpDir), nil
}

func (s *CursorDaemonSupervisor) buildArgsLocked(rt *CursorDaemonRuntime, sockPath, agentsDir, blobsDir, mcpDir string) []string {
	args := []string{
		rt.DaemonScriptPath,
		"--listen", "unix://" + sockPath,
		"--agents-dir", agentsDir,
		"--blobs-dir", blobsDir,
		"--mcp-state-dir", mcpDir,
	}
	if !s.cfg.DisableLocalLoop {
		args = append(args, "--local-loop")
	}
	if !s.cfg.DisableTrustedWorkspaces {
		tw := strings.TrimSpace(s.cfg.TrustedWorkspaces)
		if tw == "" {
			tw = "on"
		}
		args = append(args, "--trusted-workspaces", tw)
	}
	useStdinClose := rt.Capabilities.HasStopOnStdinClose
	if s.cfg.StopOnStdinClose != nil {
		useStdinClose = *s.cfg.StopOnStdinClose
	}
	if useStdinClose {
		args = append(args, "--stop-on-stdin-close")
	}
	if rt.Capabilities.HasEnableProposal {
		for _, prop := range s.cfg.EnableProposals {
			p := strings.TrimSpace(prop)
			if p != "" {
				args = append(args, "--enable-proposal", p)
			}
		}
	}
	return args
}

// BuildEnv constructs the child process environment with strict API key isolation.
func (s *CursorDaemonSupervisor) BuildEnv(baseEnv []string) []string {
	s.mu.Lock()
	rt := s.runtime
	if rt == nil {
		rt = s.cfg.Runtime
	}
	s.mu.Unlock()
	return s.buildEnvWithRuntime(baseEnv, rt)
}

func (s *CursorDaemonSupervisor) buildEnvWithRuntime(baseEnv []string, rt *CursorDaemonRuntime) []string {
	out := make([]string, 0, len(baseEnv)+3)
	for _, kv := range baseEnv {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case cursorDaemonEnvAllowAPIKeyFallback,
			cursorDaemonEnvGrokBuildAPIKey,
			cursorDaemonEnvCursorAPIKey:
			continue
		}
		out = append(out, kv)
	}
	if s.cfg.AuthMode == CursorDaemonAuthAPIKeyEnv && s.cfg.APIKey != "" {
		out = append(out, cursorDaemonEnvAllowAPIKeyFallback+"=1")
		if customVar := strings.TrimSpace(s.cfg.APIKeyEnvVar); customVar != "" {
			out = append(out, customVar+"="+s.cfg.APIKey)
			return out
		}
		setGrok := rt == nil || rt.Capabilities.SupportsGrokBuildAPIKey
		setCursor := rt == nil || rt.Capabilities.SupportsCursorAPIKey
		if setGrok {
			out = append(out, cursorDaemonEnvGrokBuildAPIKey+"="+s.cfg.APIKey)
		}
		if setCursor {
			out = append(out, cursorDaemonEnvCursorAPIKey+"="+s.cfg.APIKey)
		}
		if !setGrok && !setCursor {
			out = append(out, cursorDaemonEnvCursorAPIKey+"="+s.cfg.APIKey)
		}
	}
	return out
}

// Start launches daemon.cjs and waits until GetDaemonInfo succeeds over the Unix socket.
func (s *CursorDaemonSupervisor) Start(ctx context.Context) (*CursorDaemonInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		gen       uint64
		startWait chan struct{}
	)
	for {
		s.mu.Lock()
		if s.started && !s.starting {
			info := s.info
			s.mu.Unlock()
			return info, nil
		}
		if s.starting {
			wait := s.startWait
			s.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		s.starting = true
		startWait = make(chan struct{})
		s.startWait = startWait
		s.gen++
		gen = s.gen
		break
	}
	finishStartLocked := func() {
		if s.startWait == startWait {
			s.starting = false
			s.startWait = nil
			close(startWait)
		}
	}

	rt, err := s.resolveRuntimeLocked()
	if err != nil {
		finishStartLocked()
		s.mu.Unlock()
		return nil, err
	}
	baseDir, sockPath, agentsDir, blobsDir, mcpDir, err := s.resolvePathsLocked()
	if err != nil {
		finishStartLocked()
		s.mu.Unlock()
		return nil, err
	}
	for _, dir := range []string{baseDir, filepath.Dir(sockPath), agentsDir, blobsDir, mcpDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			finishStartLocked()
			s.mu.Unlock()
			return nil, fmt.Errorf("cursor-daemon mkdir %s: %w", dir, err)
		}
	}
	if err := cursorDaemonRemoveStaleSocket(sockPath); err != nil {
		finishStartLocked()
		s.mu.Unlock()
		return nil, err
	}

	args := s.buildArgsLocked(rt, sockPath, agentsDir, blobsDir, mcpDir)
	factory := s.cfg.CommandFactory
	if factory == nil {
		factory = exec.CommandContext
	}
	// Detach child lifecycle from caller's Start ctx so the daemon stays alive after Start returns.
	cmd := factory(context.Background(), rt.NodePath, args...)
	cmd.Env = s.buildEnvWithRuntime(os.Environ(), rt)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard

	stdin, err := cmd.StdinPipe()
	if err != nil {
		finishStartLocked()
		s.mu.Unlock()
		return nil, fmt.Errorf("cursor-daemon stdin pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		finishStartLocked()
		s.mu.Unlock()
		return nil, fmt.Errorf("cursor-daemon start: %w", err)
	}

	exitCh := make(chan error, 1)
	go func(g uint64) {
		exitCh <- cmd.Wait()
		close(exitCh)
		s.onProcessExit(g)
	}(gen)

	protoMode := s.cfg.ProtocolMode
	if protoMode == "" {
		protoMode = CursorDaemonProtocolH2C
	}
	client := NewCursorDaemonClient(sockPath,
		WithCursorDaemonProtocolMode(protoMode),
		WithCursorDaemonDialTimeout(500*time.Millisecond),
		WithCursorDaemonUnaryTimeout(2*time.Second),
	)

	s.cmd = cmd
	s.stdin = stdin
	s.exitCh = exitCh
	s.client = client
	s.started = true
	startTimeout := s.cfg.StartupTimeout
	if startTimeout <= 0 {
		startTimeout = cursorDaemonDefaultStartTimeout
	}
	s.mu.Unlock()

	waitCtx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()

	info, err := s.waitForReady(waitCtx, client, exitCh)
	if err != nil {
		s.mu.Lock()
		finishStartLocked()
		s.mu.Unlock()
		_ = s.Stop(context.Background())
		return nil, err
	}

	exitedEarly := false
	select {
	case <-exitCh:
		exitedEarly = true
	default:
	}

	s.mu.Lock()
	if exitedEarly || s.gen != gen || !s.started {
		finishStartLocked()
		s.mu.Unlock()
		_ = s.Stop(context.Background())
		return nil, errors.New("cursor-daemon exited during startup")
	}
	s.info = info
	finishStartLocked()
	s.mu.Unlock()
	return info, nil
}

func (s *CursorDaemonSupervisor) onProcessExit(gen uint64) {
	s.mu.Lock()
	if s.gen != gen || !s.started || s.starting {
		s.mu.Unlock()
		return
	}
	s.started = false
	client := s.client
	watchers := s.watchers
	onChange := s.cfg.OnInteractionChange
	cleared := make([]string, 0, len(s.interactions))
	for sid, list := range s.interactions {
		if len(list) > 0 {
			cleared = append(cleared, sid)
		}
	}
	s.cmd = nil
	s.stdin = nil
	s.exitCh = nil
	s.client = nil
	s.info = nil
	s.watchers = map[string]*cursorDaemonSessionWatch{}
	s.interactions = map[string][]CursorDaemonPendingInteraction{}
	s.mu.Unlock()

	for _, w := range watchers {
		w.cancel()
	}
	for _, w := range watchers {
		<-w.done
	}
	if client != nil {
		client.Close()
	}
	if onChange != nil {
		for _, sid := range cleared {
			onChange(sid, nil)
		}
	}
}

func (s *CursorDaemonSupervisor) waitForReady(ctx context.Context, client *CursorDaemonClient, exitCh <-chan error) (*CursorDaemonInfo, error) {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()

	var lastErr error
	for {
		probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		info, err := client.GetDaemonInfo(probeCtx, nil)
		cancel()
		if err == nil {
			return info, nil
		}
		lastErr = err

		select {
		case exitErr, ok := <-exitCh:
			if !ok {
				return nil, fmt.Errorf("cursor-daemon exited before ready (last probe error: %v)", lastErr)
			}
			return nil, fmt.Errorf("cursor-daemon exited before ready: %v (last probe error: %v)", exitErr, lastErr)
		case <-ctx.Done():
			return nil, fmt.Errorf("cursor-daemon readiness timed out: %w (last probe error: %v)", ctx.Err(), lastErr)
		case <-ticker.C:
		}
	}
}

// Client returns the Connect-RPC client for the supervised daemon, or nil if stopped.
func (s *CursorDaemonSupervisor) Client() *CursorDaemonClient {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.client
}

// DaemonInfo returns the last GetDaemonInfo response captured at startup.
func (s *CursorDaemonSupervisor) DaemonInfo() *CursorDaemonInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info
}

// PushAuth sends an in-memory access token to the supervised daemon via UpdateDaemonAuth.
func (s *CursorDaemonSupervisor) PushAuth(ctx context.Context, in CursorDaemonAuthInput) (*CursorDaemonUpdateAuthResponse, error) {
	s.mu.Lock()
	client := s.client
	defaultClientID := s.cfg.ClientInstanceID
	s.mu.Unlock()
	if client == nil {
		return nil, errors.New("cursor-daemon supervisor is not running")
	}
	if !in.SignedOut && strings.TrimSpace(in.AccessToken) == "" {
		return nil, errors.New("cursor-daemon PushAuth requires non-empty access token unless signedOut is true")
	}
	clientID := strings.TrimSpace(in.ClientInstanceID)
	if clientID == "" {
		clientID = strings.TrimSpace(defaultClientID)
	}
	if clientID == "" {
		clientID = fmt.Sprintf("agent-monitor-%d", os.Getpid())
	}
	issuedAt := in.IssuedAtMs
	if issuedAt <= 0 {
		issuedAt = time.Now().UnixMilli()
	}
	req := &CursorDaemonUpdateAuthRequest{
		AccessToken:        in.AccessToken,
		IssuedAtMs:         CursorDaemonInt64(issuedAt),
		ClientInstanceID:   clientID,
		SignedOut:          in.SignedOut,
		SelectedTeamID:     in.SelectedTeamID,
		ProxySettings:      in.ProxySettings,
		PushesTeamSettings: in.PushesTeamSettings,
	}
	if in.ExpiresAtMs > 0 {
		exp := CursorDaemonInt64(in.ExpiresAtMs)
		req.ExpiresAtMs = &exp
	}
	return client.UpdateDaemonAuth(ctx, req)
}

// WatchSessionInteractions starts a background WatchSessionInteractions stream for sessionID.
func (s *CursorDaemonSupervisor) WatchSessionInteractions(ctx context.Context, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return errors.New("cursor-daemon WatchSessionInteractions requires sessionId")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	if !s.started || s.client == nil {
		s.mu.Unlock()
		return errors.New("cursor-daemon supervisor is not running")
	}
	if _, exists := s.watchers[sessionID]; exists {
		s.mu.Unlock()
		return nil
	}
	client := s.client
	onChange := s.cfg.OnInteractionChange
	wCtx, cancel := context.WithCancel(ctx)
	w := &cursorDaemonSessionWatch{
		cancel: cancel,
		done:   make(chan struct{}),
	}
	s.watchers[sessionID] = w
	s.mu.Unlock()

	go func() {
		defer close(w.done)
		defer func() {
			s.clearWatchedInteractions(sessionID, w, onChange)
			s.mu.Lock()
			if s.watchers[sessionID] == w {
				delete(s.watchers, sessionID)
			}
			s.mu.Unlock()
		}()
		backoff := 250 * time.Millisecond
		const maxBackoff = 5 * time.Second
		for {
			gotEvent := false
			err := client.WatchSessionInteractions(wCtx, sessionID, func(ev CursorDaemonInteractionsEvent) error {
				var list []CursorDaemonPendingInteraction
				switch {
				case ev.Snapshot != nil:
					list = append([]CursorDaemonPendingInteraction(nil), ev.Snapshot.Interactions...)
				case ev.State != nil:
					list = append([]CursorDaemonPendingInteraction(nil), ev.State.Interactions...)
				default:
					return nil
				}
				gotEvent = true
				notifyCopy := append([]CursorDaemonPendingInteraction(nil), list...)
				s.mu.Lock()
				stillCurrent := s.started && s.client == client && s.watchers[sessionID] == w
				if stillCurrent {
					if len(list) == 0 {
						delete(s.interactions, sessionID)
					} else {
						s.interactions[sessionID] = list
					}
				}
				s.mu.Unlock()
				if stillCurrent && onChange != nil {
					onChange(sessionID, notifyCopy)
				}
				return nil
			})
			if gotEvent {
				backoff = 250 * time.Millisecond
			}
			s.clearWatchedInteractions(sessionID, w, onChange)
			if wCtx.Err() != nil || IsCursorDaemonUnimplemented(err) {
				return
			}
			s.mu.Lock()
			keepGoing := s.started && s.client == client && s.watchers[sessionID] == w
			s.mu.Unlock()
			if !keepGoing {
				return
			}
			timer := time.NewTimer(backoff)
			select {
			case <-wCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			backoff = min(backoff*2, maxBackoff)
		}
	}()
	return nil
}

func (s *CursorDaemonSupervisor) clearWatchedInteractions(sessionID string, w *cursorDaemonSessionWatch, onChange func(string, []CursorDaemonPendingInteraction)) {
	s.mu.Lock()
	cleared := false
	if s.watchers[sessionID] == w && len(s.interactions[sessionID]) > 0 {
		delete(s.interactions, sessionID)
		cleared = true
	}
	s.mu.Unlock()
	if cleared && onChange != nil {
		onChange(sessionID, nil)
	}
}

// StopWatchingSessionInteractions cancels and waits for a session's interaction watcher.
func (s *CursorDaemonSupervisor) StopWatchingSessionInteractions(sessionID string) {
	s.mu.Lock()
	w := s.watchers[sessionID]
	delete(s.watchers, sessionID)
	delete(s.interactions, sessionID)
	s.mu.Unlock()
	if w != nil {
		w.cancel()
		<-w.done
	}
}

// PendingInteractions returns a copy of currently pending interactions for sessionID.
func (s *CursorDaemonSupervisor) PendingInteractions(sessionID string) []CursorDaemonPendingInteraction {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.interactions[sessionID]
	if len(list) == 0 {
		return nil
	}
	return append([]CursorDaemonPendingInteraction(nil), list...)
}

// AllPendingInteractions returns a deep copy of all watched pending interactions by session.
func (s *CursorDaemonSupervisor) AllPendingInteractions() map[string][]CursorDaemonPendingInteraction {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string][]CursorDaemonPendingInteraction, len(s.interactions))
	for sid, list := range s.interactions {
		if len(list) > 0 {
			out[sid] = append([]CursorDaemonPendingInteraction(nil), list...)
		}
	}
	return out
}

// RespondToInteraction resolves a pending interaction and prunes it locally if resolved.
func (s *CursorDaemonSupervisor) RespondToInteraction(ctx context.Context, req *CursorDaemonRespondToInteractionRequest) (*CursorDaemonRespondToInteractionResponse, error) {
	s.mu.Lock()
	client := s.client
	s.mu.Unlock()
	if client == nil {
		return nil, errors.New("cursor-daemon supervisor is not running")
	}
	resp, err := client.RespondToInteraction(ctx, req)
	if err != nil {
		return nil, err
	}
	if req != nil && req.SessionID != "" && req.InteractionID != "" {
		switch resp.Status {
		case CursorDaemonInteractionStatusAccepted,
			CursorDaemonInteractionStatusAlreadyResolved,
			CursorDaemonInteractionStatusNotFound:
			s.mu.Lock()
			if cur := s.interactions[req.SessionID]; len(cur) > 0 {
				kept := make([]CursorDaemonPendingInteraction, 0, len(cur))
				for _, item := range cur {
					if item.InteractionID != req.InteractionID {
						kept = append(kept, item)
					}
				}
				if len(kept) == 0 {
					delete(s.interactions, req.SessionID)
				} else {
					s.interactions[req.SessionID] = kept
				}
			}
			s.mu.Unlock()
		}
	}
	return resp, nil
}

// Stop gracefully shuts down watchers and daemon.cjs via ShutdownDaemon, stdin close, and signals.
func (s *CursorDaemonSupervisor) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return nil
	}
	s.started = false
	cmd := s.cmd
	stdin := s.stdin
	exitCh := s.exitCh
	client := s.client
	watchers := s.watchers
	s.cmd = nil
	s.stdin = nil
	s.exitCh = nil
	s.client = nil
	s.info = nil
	s.watchers = map[string]*cursorDaemonSessionWatch{}
	s.interactions = map[string][]CursorDaemonPendingInteraction{}
	stopTimeout := s.cfg.ShutdownTimeout
	if stopTimeout <= 0 {
		stopTimeout = cursorDaemonDefaultStopTimeout
	}
	s.mu.Unlock()

	for _, w := range watchers {
		w.cancel()
	}
	for _, w := range watchers {
		<-w.done
	}

	if client != nil {
		rpcCtx, cancel := context.WithTimeout(ctx, min(stopTimeout/2, 1500*time.Millisecond))
		_, _ = client.ShutdownDaemon(rpcCtx, &CursorDaemonShutdownRequest{
			Reason:      "supervisor_stop",
			StopLimitMs: uint32(min(stopTimeout.Milliseconds(), 2000)),
		})
		cancel()
	}

	if stdin != nil {
		_ = stdin.Close()
	}

	if cmd != nil && cmd.Process != nil && exitCh != nil {
		grace := min(stopTimeout/2, 1500*time.Millisecond)
		if grace < 100*time.Millisecond {
			grace = 100 * time.Millisecond
		}
		select {
		case <-exitCh:
		case <-time.After(grace):
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-exitCh:
			case <-time.After(stopTimeout):
				_ = cmd.Process.Kill()
				<-exitCh
			}
		}
	}

	if client != nil {
		client.Close()
	}
	return nil
}

func cursorDaemonRemoveStaleSocket(sockPath string) error {
	fi, err := os.Lstat(sockPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("cursor-daemon socket path %s exists and is not a Unix socket", sockPath)
	}
	conn, dialErr := net.DialTimeout("unix", sockPath, 100*time.Millisecond)
	if dialErr == nil {
		_ = conn.Close()
		return fmt.Errorf("cursor-daemon socket %s is already active", sockPath)
	}
	return os.Remove(sockPath)
}

func cursorDaemonOwnedBySelf(fi os.FileInfo) bool {
	if fi == nil {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st != nil && st.Uid == uint32(os.Getuid())
}

func cursorDaemonDirSafe(dir string) bool {
	if dir == "" {
		return false
	}
	fi, err := os.Lstat(dir)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() || !cursorDaemonOwnedBySelf(fi) {
		return false
	}
	return fi.Mode().Perm()&0o022 == 0
}

func cursorDaemonPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}
