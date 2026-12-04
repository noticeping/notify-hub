package runner

import "context"

type Mode string

const (
	ModeNew        Mode = "new"
	ModeResume     Mode = "resume"
	ModeResumeLast Mode = "resume_last"
)

type Sandbox string

const (
	SandboxWorkspaceWrite Sandbox = "workspace-write"
	SandboxReadOnly       Sandbox = "read-only"
)

type RunRequest struct {
	Mode        Mode
	SessionID   string
	WorkDir     string
	Prompt      string
	Sandbox     Sandbox
	Profile     string
	Model       string
	Effort      string
	FastMode    string
	ServiceTier string
}

type EventKind string

const (
	EventSessionBound EventKind = "session_bound"
	EventProgress     EventKind = "progress"
	EventMessage      EventKind = "message"
	EventError        EventKind = "error"
	EventCompleted    EventKind = "completed"
)

type Event struct {
	Kind      EventKind
	SessionID string
	Text      string
}
type RunResult struct {
	SessionID string
	FinalText string
	ExitCode  int
}
type PermissionRequest struct {
	Title   string
	Detail  string
	Options []string
}
type PermissionHandler func(ctx context.Context, req PermissionRequest) (string, error)

type Runner interface {
	Name() string
	Run(ctx context.Context, req RunRequest, onEvent func(Event), onPerm PermissionHandler) (RunResult, error)
}
