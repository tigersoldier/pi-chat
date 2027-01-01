package bot

import (
	"context"
	"io"
	"strings"
	"time"

	"github.com/tigersoldier/pi-gateway/protocol"
)

// platformName is the platform this build speaks. It names the sessions
// pi-chat creates and tags its connections with; it is the core's only
// Slack-specific value, and a second adapter moves it into configuration
// (DESIGN.md §12).
const platformName = "slack"

const (
	SurfaceApp    = "app"
	SurfaceSelfDM = "self_dm"
)

const (
	ActionUIConfirmYes = "ui_confirm_yes"
	ActionUIConfirmNo  = "ui_confirm_no"
	ActionUISelect     = "ui_select"
	ActionUIOpenModal  = "ui_open_modal"
	ActionUISubmit     = "ui_submit"
	ActionUICancel     = "ui_cancel"
)

// Thread identifies one conversation. A session is always thread-scoped, so a
// thread is also a session's identity (DESIGN.md §4, §7). Surface records which
// installation and credential namespace owns its chat-tool binding and keeps
// two adapters from sharing a key when both can address the same Slack DM.
type Thread struct {
	Workspace string // workspace (team) ID, e.g. T6K8Y3FRR
	Channel   string // channel, private group, or DM ID
	ThreadTS  string // timestamp of the thread's root message
	Surface   string // app | self_dm; empty means the original app surface
}

// SurfaceName returns the explicit surface, preserving the original app
// surface for old callers and persisted rows that omit it.
func (t Thread) SurfaceName() string {
	if t.Surface == "" {
		return SurfaceApp
	}
	return t.Surface
}

// Key is the thread's stable identity, and the key pi-chat persists state
// under.
func (t Thread) Key() string {
	base := t.Workspace + ":" + t.Channel + ":" + t.ThreadTS
	// App and channel keys keep their established format. A configured self-DM
	// is a separate credential surface and may name the same D-channel as the
	// app surface, so prefix only the newly introduced namespace.
	if t.SurfaceName() == SurfaceSelfDM {
		return SurfaceSelfDM + ":" + base
	}
	return base
}

// SessionName is the deterministic pi session name for the thread
// (DESIGN.md §4): the same thread always maps to the same session, so a lost
// database can be rebuilt by scanning the catalog.
func (t Thread) SessionName() string {
	prefix := platformName
	if t.SurfaceName() == SurfaceSelfDM {
		prefix += "-selfdm"
	}
	return prefix + "-" + slugName(t.Workspace) + "-" + slugName(t.Channel) + "-" + slugName(t.ThreadTS)
}

// slugName reduces a platform identifier to the alphabet session names are
// happiest with: a Slack timestamp's dot becomes a dash.
func slugName(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	dash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case !dash:
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

// Message is one inbound message delivered to the core. Room messages that do
// not address the bot are carried here only to be ignored; the observer fetches
// them later as context.
type Message struct {
	EventID string // platform event ID, used to drop redeliveries
	Thread  Thread
	UserID  string // the human who sent it
	// TS is the platform's identifier for this particular message, which is what
	// the observation watermark is compared against. It differs from
	// Thread.ThreadTS for a reply, and equals it for the message that started the
	// thread.
	TS string
	// Workspace is the workspace (Slack team) ID. It is the same identifier
	// Thread.Workspace carries, and streaming to a channel needs it.
	Workspace string
	Text      string // the prompt, with the bot's own mention removed
	Files     []Attachment

	// Mentioned records that the sender addressed the bot by name. It is what
	// separates `@pi status` (which earns a "did you mean @pi /status?") from
	// the same word typed inside a conversation, where it is just a word.
	Mentioned bool

	// Direct records a one-to-one DM. A group DM is a room, not an address, so
	// it remains false and requires a mention just like a channel (DESIGN.md §5).
	Direct bool
}

// Attachment identifies a platform file. The adapter resolves its ID when asked
// to read it; private URLs and credentials never enter the core or prompt.
type Attachment struct {
	ID   string
	Name string
}

// AttachmentContent is one fetched platform attachment. Exactly one of Image
// and Body is set: supported images become native pi image content, while other
// files stream to the core-owned attachment store. The caller closes Body.
type AttachmentContent struct {
	MIMEType string
	Size     int64
	Image    *protocol.ImageContent
	Body     io.ReadCloser
}

// AttachmentReader is implemented by platforms that can download attachments.
// The channel identifies the owning surface when a platform multiplexes several
// surfaces, and lets the core reject attachment-only requests before starting a
// turn on a surface that cannot read them.
type AttachmentReader interface {
	CanReadAttachment(channel string) bool
	OpenAttachment(ctx context.Context, channel string, file Attachment) (AttachmentContent, error)
}

// OutboundFile is a file snapshotted by the agent's chat_send_file tool for
// upload when the active turn finishes. Path is pi-chat's private staging file;
// Name is the display filename for Slack. Bytes leave the machine only through
// the surface that owns the bound thread.
type OutboundFile struct {
	Path     string
	Name     string
	MIMEType string
	Size     int64
	SHA256   string
	Caption  string
}

// OutboundUploader is implemented by platforms that can upload files to a
// thread. The destination comes from the thread binding, never tool arguments.
type OutboundUploader interface {
	UploadOutboundFiles(ctx context.Context, t Thread, files []OutboundFile) error
}

// Command is one inbound command: a slash command at a channel or DM root, or
// `@pi /<command>` inside a thread (DESIGN.md §5). A root command has no
// Thread, and is therefore session-less.
type Command struct {
	EventID   string
	Channel   string
	Thread    *Thread // nil at a channel or DM root
	UserID    string
	Workspace string
	// Direct records that the command was typed in a one-to-one DM rather than in a
	// channel. The two answer differently — a DM thread takes anything typed in it,
	// a channel thread only mentions — so a notice that explains how to continue
	// has to say the right one (DESIGN.md §5).
	Direct bool
	// TS is the message the command arrived in. It is empty for a slash command,
	// whose payload carries no timestamp at all, and set when the command was
	// typed inside a thread — where it is also the message a turn started by the
	// command has to treat as its trigger.
	TS string

	// Text is the command as written, slash included: "/status", "/skill:x".
	// Adapters normalize their platform's shape into this one form — Slack's
	// slash-command payload omits the slash, and its message payloads carry
	// it — so the core has one grammar to parse.
	Text string

	// ReplyTo is an adapter-owned handle for answering this particular
	// interaction without posting a new message (Slack's slash-command
	// response_url). It is opaque to the core and may be empty.
	ReplyTo string
}

// Action is one press of a button the bot posted.
type Action struct {
	EventID   string
	Channel   string
	Thread    *Thread
	UserID    string
	Workspace string
	// Direct records that the button was pressed in a one-to-one DM (see
	// Command.Direct).
	Direct   bool
	ActionID string // which button, as the core named it
	Value    string // the button's payload, which comes back through the platform
	// MessageTS is the message the button was attached to, so the bot can
	// replace it instead of leaving a stale picker behind.
	MessageTS string
	ReplyTo   string
	// ApprovalHandle is an adapter-owned, short-lived handle for opening a
	// response form. ApprovalHandleExpiresAt is its conservative local deadline.
	ApprovalHandle          string
	ApprovalHandleExpiresAt time.Time
	RouteID                 string // opaque pending-dialog route carried by buttons and modal state
}

// ApprovalRequest is one blocking UI request from a pi extension. Its content
// is rendered for the user but is never persisted in SQLite.
type ApprovalRequest struct {
	ID          string // original pi gateway request id (session-local)
	Method      string
	Title       string
	Message     string
	Options     []string
	Placeholder string
	Prefill     string
}

// ApprovalReporter is implemented by surfaces that can present button-based
// approvals and open the corresponding input modal.
type ApprovalReporter interface {
	PresentApproval(ctx context.Context, thread Thread, request ApprovalRequest, buttons []Button) (string, error)
	OpenApprovalModal(ctx context.Context, thread Thread, handle, routeID string, request ApprovalRequest) error
	MaxApprovalChoices() int
}

// Said is one message of a thread's conversation: something said by somebody
// other than the agent. What was said between two of the agent's turns rides in
// front of the next prompt, so a session can follow a conversation it is only
// occasionally addressed in (DESIGN.md §4).
type Said struct {
	TS     string // the platform's message id, which orders the transcript
	UserID string // who said it, empty for a platform that has no identity to give
	Name   string // display name, empty when the platform cannot resolve one
	Text   string
	Files  []Attachment
	// Mentioned marks a message that addressed the bot itself. Only the adapter
	// can tell, and the core uses it to keep a handled command out of the
	// transcript without dropping a command addressed to somebody else.
	Mentioned bool
	// FromBot marks pi-chat's own message. The core leaves them out of a
	// transcript — the agent has them in its own history — and only the adapter
	// can tell which messages are its own.
	FromBot bool
}

// Observer is implemented by a platform that can read a thread's conversation
// back. The core asks for everything said after the watermark it remembers and
// folds the answer into the next prompt; a platform that cannot answer is simply
// not asked (DESIGN.md §4).
//
// Pagination and sanity caps are the platform's business; what reaches a prompt
// is bounded by the core.
type Observer interface {
	Conversation(ctx context.Context, t Thread, oldest string) ([]Said, error)
}

// Renderer renders one turn into its thread. A renderer is used by a single
// goroutine, but its methods may be called from different ones over a turn's
// life, so implementations must be safe for that.
type Renderer interface {
	// Start attempts to create the reply: a streaming message, or a placeholder
	// to patch. The core calls it on the first visible text, not when the turn
	// begins; it may continue rendering if this best-effort attempt fails.
	Start(ctx context.Context) error
	// Delta appends visible text in order. It may be called without a successful
	// Start so the renderer can retain partial text for Finish or Fail.
	Delta(ctx context.Context, text string) error
	// EndSegment finalizes the current visible assistant message. The core calls
	// it after a message that ended in a tool call, so the next Delta starts a
	// new message instead of appending to the narration before the tool. It is a
	// no-op when the segment rendered no visible message.
	EndSegment(ctx context.Context) error
	// Finish presents the authoritative final answer, which supersedes
	// whatever was streamed. It may be called without a successful Start, if
	// the agent only provided final text or creating the reply failed.
	Finish(ctx context.Context, final string) error
	// Fail presents a failure in place of an answer, including before Start.
	Fail(ctx context.Context, cause error) error
}

// ProgressReporter is implemented by a renderer that can name the message it
// is writing into. The core persists that handle so a restart can recognize
// the reply it left half-written (DESIGN.md §7); a renderer that cannot name
// one is simply not asked.
type ProgressReporter interface {
	Progress() string
}

// ProgressRecoveryReporter can turn a persisted in-flight reply handle into a
// visible interrupted marker after a process restart.
type ProgressRecoveryReporter interface {
	RecoverInterruptedProgress(ctx context.Context, t Thread, ts string) error
}

// TaskProgress is a user-facing update to a turn summary or observed task row.
// Successful completion may replace the summary title with bounded metrics;
// Details contains only bounded, safe action titles, never tool arguments or output.
type TaskProgress struct {
	ID      string
	Title   string
	Status  TaskProgressStatus
	Details string
}

type TaskProgressStatus string

const (
	TaskInProgress TaskProgressStatus = "in_progress"
	TaskComplete   TaskProgressStatus = "complete"
	TaskError      TaskProgressStatus = "error"
)

// TaskProgressReporter is an optional renderer capability. A platform that
// can show structured progress implements it; other renderers keep streaming
// the answer as before.
type TaskProgressReporter interface {
	UpdateTasks(ctx context.Context, updates []TaskProgress) error
}

// TurnTicker is an optional renderer capability for work that must happen
// while a turn runs, whether or not new text arrives. The core calls Tick on
// its render cadence; the renderer decides when something is due, so an idle
// call is cheap. It is how a native stream stays alive across a platform's
// stream lifetime without the core knowing the platform's limits.
type TurnTicker interface {
	Tick(ctx context.Context) error
}

// Status is a thread session's lifecycle state, in the vocabulary the core
// reasons about. Mapping it onto a platform's own states is the adapter's job:
// a platform that cannot show one simply does not implement StatusReporter.
type Status string

const (
	// StatusBusy: a turn is running. This is what a platform shows as a loading
	// indicator.
	StatusBusy Status = "busy"
	// StatusWaiting: the turn is blocked until a human answers pi.
	StatusWaiting Status = "waiting"
	// StatusIdle: the session is attached or resumable, with nothing running.
	StatusIdle Status = "idle"
	// StatusClosed: the session is gone.
	StatusClosed Status = "closed"
)

// StatusReporter is implemented by a platform that can display a session's
// state outside the conversation (DESIGN.md §6).
//
// It is best-effort by construction: a status is a nicety, never a
// precondition, so the core logs a failure and carries on. A platform that has
// nowhere to show one — or an install that is not permitted to — is asked once
// and not again (the adapter remembers its own refusal).
type StatusReporter interface {
	SetStatus(ctx context.Context, t Thread, s Status) error
}

// StatusRefreshReporter advertises a status lease duration. The core renews the
// thread's current busy/waiting state before that duration elapses.
type StatusRefreshReporter interface {
	StatusRefreshInterval() time.Duration
}

// RequestAcknowledger acknowledges an addressed message before the core starts
// work or refuses it. Platforms choose how to present the acknowledgement.
type RequestAcknowledger interface {
	AcknowledgeRequest(ctx context.Context, m Message, allowed bool) error
}

// RequestQueueReporter marks an addressed message while its turn waits behind
// another turn. It is optional because some surfaces cannot react to the
// original message.
type RequestQueueReporter interface {
	QueueRequest(ctx context.Context, m Message) error
}

// RequestStartReporter updates an addressed message when its turn actually
// starts, after any queue wait. It is optional because some surfaces cannot
// react to the original message.
type RequestStartReporter interface {
	StartRequest(ctx context.Context, m Message, queued bool) error
}

// RequestCompleter marks an addressed message after its turn succeeds. It is
// optional because some surfaces cannot react to the original message.
type RequestCompleter interface {
	CompleteRequest(ctx context.Context, m Message) error
}

// RequestFailureReporter marks an addressed message after its turn fails.
// It is optional because some surfaces cannot react to the original message.
type RequestFailureReporter interface {
	FailRequest(ctx context.Context, m Message) error
}

// RequestSteerReporter marks a message whose text was accepted as a steer, and
// returns it to the queued state when an abort discarded it before pi consumed
// it. It is optional because some surfaces cannot react to the original message.
type RequestSteerReporter interface {
	MarkSteered(ctx context.Context, m Message) error
	MarkSteerQueued(ctx context.Context, m Message) error
}

// Suggestion is one prompt a platform offers before the user types: a title for
// the choice, and the message choosing it sends.
type Suggestion struct {
	Title   string
	Message string
}

// PromptReporter is implemented by a platform that can show suggestions in its
// own UI. Slack's agent surface shows up to four at the top of the Messages tab.
//
// They are per conversation, not per thread: the agent experience moved
// suggestions out of threads and into the Messages tab, so a channel is the
// whole address (DESIGN.md §6).
type PromptReporter interface {
	SetSuggestedPrompts(ctx context.Context, channel, title string, suggestions []Suggestion) error
}

// Opened reports that a user opened the bot's own conversation. It is the moment
// to offer suggestions built from this deployment rather than from a list
// hard-coded in a manifest (DESIGN.md §6), and the reason `app_home_opened` is
// subscribed at all.
type Opened struct {
	EventID   string
	Channel   string
	UserID    string
	Workspace string
}

// Notice is a message the core posts outside a turn: a command answer, a
// refusal, a hint, or a picker.
//
// It is deliberately plain — text and buttons — because every chat platform
// has both, and because the alternative (letting the core build blocks) would
// put one platform's presentation language in the platform-independent half.
type Notice struct {
	// Thread is where the notice belongs. A nil Thread means the channel root,
	// which Channel then names.
	Thread  *Thread
	Channel string
	// Ephemeral notices are visible only to UserID, which is what refusals and
	// hints should be: a stranger typing the wrong thing should not make noise
	// in someone else's channel.
	Ephemeral bool
	UserID    string
	// ReplyTo answers one specific inbound interaction (see Command.ReplyTo).
	ReplyTo string
	// Update replaces the message with this timestamp instead of posting a new
	// one. It is an adapter-owned handle, like ReplyTo.
	Update string
	// ReplaceOriginal asks an interaction response URL to replace its source
	// message even when the platform omitted that message's timestamp.
	ReplaceOriginal bool
	Text            string
	// Buttons, when present, are the choices attached to the text.
	Buttons []Button
}

// Button is one interactive choice on a Notice.
type Button struct {
	ActionID string // returned as Action.ActionID
	Text     string
	Value    string
	Style    string // "", "primary" or "danger"
}

// Platform is the adapter half of the core/adapter split: it turns core
// intents into one chat platform's API calls (DESIGN.md §12).
type SurfaceIdentifier interface {
	// ChatSurface names the adapter surface used for new sessions and bindings.
	ChatSurface() string
}

type Platform interface {
	// StartTurn builds a renderer for a reply to m. It must not have a side
	// effect on the platform: the core calls Renderer.Start after visible text
	// arrives; if Start fails, it may still call Delta to retain partial text,
	// then Finish or Fail.
	StartTurn(ctx context.Context, m Message) (Renderer, error)
	// Post posts a notice.
	Post(ctx context.Context, n Notice) error
	// OpenThread posts a top-level message in a channel and returns the thread
	// it starts, whose root is the new message. The core needs this when a
	// root command has no message of its own to answer under: adopting a
	// session with /pi resume continues in a thread, and that thread has to
	// begin somewhere.
	OpenThread(ctx context.Context, channel, text string) (Thread, error)
}

// mentionHelp answers a bare mention: the user introduced the bot without
// asking it anything.
const mentionHelp = "Mention me with a prompt, for example “@pi fix the failing test”. " +
	"`@pi /help` lists the commands."

// trimPrompt reduces a prompt to what a chat platform can hold, so a
// pathological message cannot be rejected at the gateway.
func trimPrompt(s string) string {
	const max = 32000
	if len(s) <= max {
		return s
	}
	return strings.TrimSpace(s[:max]) + "…"
}
