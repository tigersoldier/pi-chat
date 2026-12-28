package bot

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/tigersoldier/pi-gateway/gwclient"

	"github.com/tigersoldier/pi-chat/internal/config"
	"github.com/tigersoldier/pi-chat/internal/store"
)

// gatewayTimeout bounds a read-only gateway call. Every one of them is on the
// path between a command and its answer.
const gatewayTimeout = 10 * time.Second

// deleteTimeout bounds a delete, which is longer than a read on purpose: the
// daemon stops pi and reaps it before it removes the session file, and a caller
// that gave up early would report a failure for work still being done.
const deleteTimeout = 60 * time.Second

// stopTimeout bounds a graceful stop, including the gateway's stop grace.
const stopTimeout = 30 * time.Second

// reloadTimeout bounds a session restart. The gateway gives pi's replacement
// process up to 30 seconds and reports reload_timeout itself; this leaves room
// for the round trip instead of abandoning the command first.
const reloadTimeout = 45 * time.Second

// gateway is the read-only view of pi-gatewayd the core needs.
//
// It is an interface for two reasons: the core can be tested without a running
// daemon, and the read path is kept apart from the lifecycle operations, which
// dial with the admin token and bind sessions (DESIGN.md §10). A session is
// created only through thread.create, which is deliberately not part of this.
type gateway interface {
	// Sessions lists the session catalog, newest first.
	Sessions(ctx context.Context) ([]gwclient.SessionRow, error)
	// LastAssistantText reads the last assistant answer from a session without
	// changing its history.
	LastAssistantText(ctx context.Context, path string) (string, error)
	// Status describes the daemon for /pi status.
	Status(ctx context.Context) string
}

// lifecycle is the half of the gateway that changes sessions rather than reading
// them. It dials with the admin token, one throwaway connection per operation:
// gw_new_session binds the connection that issues it and there is no unbind
// command, so a pooled admin connection would stay attached to every session it
// ever touched and keep them all from being evicted (DESIGN.md §8, §10).
type lifecycle interface {
	// StopSession gracefully stops pi without forcing it, and preserves the
	// session file. Attached clients or a running turn make it fail safely.
	StopSession(ctx context.Context, path string) error
	// ReloadSession restarts pi with its recorded spawn configuration and
	// preserves the session file and conversation. Attached clients or a running
	// turn make it fail safely with reload_busy.
	ReloadSession(ctx context.Context, path string) error
	// DeleteSession stops the session's pi process and removes its file. A
	// session the gateway no longer knows answers `unknown_session`, which the
	// caller reads as "already gone" rather than as a failure.
	DeleteSession(ctx context.Context, path string) error
}

// connector is the real gateway: one throwaway connection per read.
//
// It dials with the thread token, not the admin one — reading the catalog
// needs only `observe`, and it deliberately issues nothing that would bind a
// session, because an extra attached client is what makes a session
// unevictable (DESIGN.md §8, §10). Failures are returned for the caller to log;
// a status message that cannot say "unreachable" is not much of a status
// message, so Status reports them in its string instead.
type connector struct {
	cfg *config.Config
}

// dial opens one connection with the given token; the caller closes it.
func (c *connector) dial(ctx context.Context, tokenFile, what string, timeout time.Duration) (*gwclient.Client, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return gwclient.Dial(ctx, gwclient.Config{
		StateDir:       c.cfg.Gateway.StateDir,
		TokenFile:      tokenFile,
		Name:           "pi-chat " + what,
		Kind:           kind,
		RequestTimeout: timeout,
	})
}

// connect opens one session-less connection with the thread token; the caller
// closes it.
func (c *connector) connect(ctx context.Context, what string) (*gwclient.Client, error) {
	return c.dial(ctx, c.cfg.Gateway.ThreadTokenFile, what, gatewayTimeout)
}

// DeleteSession removes a session through the gateway: pi is stopped, reaped,
// and its session file deleted (DESIGN.md §3).
//
// force is false, and deliberately: a caller refuses to delete a thread whose
// turn is running, so there is never work in progress to kill — a confirmation
// button must not quietly turn into an abort.
func (c *connector) DeleteSession(ctx context.Context, path string) error {
	client, err := c.dial(ctx, c.cfg.Gateway.AdminTokenFile, "delete", deleteTimeout)
	if err != nil {
		return err
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(ctx, deleteTimeout)
	defer cancel()
	_, err = client.DeleteSession(ctx, path, false)
	return err
}

// StopSession stops pi through the admin connection without forcing an
// attached client or active turn to detach. The thread connection is released
// by the caller before this operation so it does not block its own stop.
func (c *connector) StopSession(ctx context.Context, path string) error {
	client, err := c.dial(ctx, c.cfg.Gateway.AdminTokenFile, "stop", stopTimeout)
	if err != nil {
		return err
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(ctx, stopTimeout)
	defer cancel()
	_, err = client.StopSession(ctx, path, false)
	return err
}

// ReloadSession restarts pi through the admin connection with the session's
// recorded spawn configuration. The thread connection is released by the
// caller first so a non-forced reload can succeed.
func (c *connector) ReloadSession(ctx context.Context, path string) error {
	client, err := c.dial(ctx, c.cfg.Gateway.AdminTokenFile, "reload", reloadTimeout)
	if err != nil {
		return err
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(ctx, reloadTimeout)
	defer cancel()
	_, err = client.ReloadSession(ctx, path, false)
	return err
}

// Sessions reads the catalog.
func (c *connector) Sessions(ctx context.Context) ([]gwclient.SessionRow, error) {
	client, err := c.connect(ctx, "catalog")
	if err != nil {
		return nil, err
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	rows, err := client.ListSessions(ctx, gwclient.SessionFilter{})
	if err != nil {
		return nil, fmt.Errorf("read the session catalog: %w", err)
	}
	return rows, nil
}

// LastAssistantText reads a session's current last answer through a temporary
// observe connection. It does not prompt or otherwise change the session.
func (c *connector) LastAssistantText(ctx context.Context, path string) (string, error) {
	client, err := c.connect(ctx, "resume preview")
	if err != nil {
		return "", err
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	if _, err := client.SwitchSession(ctx, path); err != nil {
		return "", fmt.Errorf("attach to the session for its last answer: %w", err)
	}
	text, err := client.GetLastAssistantText(ctx)
	if err != nil {
		return "", fmt.Errorf("read the last assistant answer: %w", err)
	}
	return text, nil
}

// Status is the gateway half of /pi status: whether it answers, which pi it
// runs, and what its catalog holds. It reports failures in the string rather
// than as an error: a status message that cannot say "unreachable" is not much
// of a status message.
func (c *connector) Status(ctx context.Context) string {
	client, err := c.connect(ctx, "status")
	if err != nil {
		return "gateway: *unreachable* — " + err.Error()
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	rows, err := client.ListSessions(ctx, gwclient.SessionFilter{})
	if err != nil {
		return "gateway: reachable, but the catalog did not answer — " + err.Error()
	}
	var live, mine int
	for _, row := range rows {
		if row.Live {
			live++
		}
		if row.CreatedBy != nil && row.CreatedBy.Kind == kind {
			mine++
		}
	}
	return fmt.Sprintf("gateway: reachable, pi %s, %d sessions (%d live, %d created by pi-chat)",
		client.PiVersion(), len(rows), live, mine)
}

// adoptable lists the sessions `/pi resume` could take over: sessions the
// gateway knows, that no thread of pi-chat owns, and that pi-chat did not
// create itself.
func (b *Bot) adoptable(ctx context.Context) ([]gwclient.SessionRow, error) {
	rows, err := b.gw.Sessions(ctx)
	if err != nil {
		return nil, err
	}
	owned, err := b.ownedSessions(ctx)
	if err != nil {
		return nil, err
	}

	var out []gwclient.SessionRow
	for _, row := range rows {
		if owned[row.Path] {
			continue
		}
		if b.ownProject(row.Cwd) {
			// A session of ours whose thread is not in this database: either
			// the database was lost or the row was deleted. Adopting it would
			// put a second thread on one session (DESIGN.md §9).
			continue
		}
		out = append(out, row)
	}
	if len(out) > resumeLimit {
		out = out[:resumeLimit]
	}
	return out, nil
}

// ownedSessions is the set of session paths the threads table accounts for.
// A row in the deleted state keeps its key but no longer owns its session, so
// it does not hold one here.
func (b *Bot) ownedSessions(ctx context.Context) (map[string]bool, error) {
	rows, err := b.store.Threads(ctx)
	if err != nil {
		return nil, err
	}
	retired, err := b.store.RetiredSessions(ctx, "")
	if err != nil {
		return nil, err
	}
	owned := make(map[string]bool, len(rows)+len(retired))
	for _, row := range rows {
		if row.SessionPath != "" && row.State != store.StateDeleted {
			owned[row.SessionPath] = true
		}
	}
	for _, row := range retired {
		owned[row.SessionPath] = true
	}
	return owned, nil
}

// ownProject reports whether a directory is one pi-chat provisions. It is the
// structural test for "this session is already reachable in Slack", and the
// reason pi-chat's own sessions are never offered for adoption (DESIGN.md §9).
func (b *Bot) ownProject(dir string) bool {
	root := b.cfg.Paths.ProjectsRoot
	if dir == "" || root == "" {
		return false
	}
	return dir == root || strings.HasPrefix(dir, root+string(filepath.Separator))
}
