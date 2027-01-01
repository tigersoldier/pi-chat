package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeConfig writes content to a file in a temporary config directory and
// returns its path.
func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// home points HOME at a temporary directory so "~" expansion is deterministic.
func home(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	return dir
}

func TestDefaultsAreValid(t *testing.T) {
	home(t)
	cfg := Defaults()
	if err := cfg.expandPaths(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("defaults must validate: %v", err)
	}
}

func TestLoadAppliesDefaultsForMissingKeys(t *testing.T) {
	home(t)
	path := writeConfig(t, "[slack.access]\nallowed_users = [\"U123\"]\n")

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Concurrency.MaxWarmSessions != DefaultMaxWarmSessions {
		t.Errorf("max_warm_sessions = %d, want the default %d",
			cfg.Concurrency.MaxWarmSessions, DefaultMaxWarmSessions)
	}
	if cfg.Concurrency.ThreadIdleCloseMinutes != 60 {
		t.Errorf("thread_idle_close_minutes = %d, want 60", cfg.Concurrency.ThreadIdleCloseMinutes)
	}
	if cfg.Render.Mode != "stream" {
		t.Errorf("render.mode = %q, want \"stream\"", cfg.Render.Mode)
	}
	if cfg.Behavior.Approvals != "interactive" {
		t.Errorf("approvals = %q, want interactive by default", cfg.Behavior.Approvals)
	}
	if len(cfg.Gateway.PiArgs) != 0 {
		// --approve comes from the approvals policy, not from this list.
		t.Errorf("pi_args = %v, want empty by default", cfg.Gateway.PiArgs)
	}
	if len(cfg.Slack.Access.AllowedUsers) != 1 {
		t.Errorf("allowed_users = %v, want one entry", cfg.Slack.Access.AllowedUsers)
	}
	if cfg.ChatTools.Enabled || cfg.ChatTools.MaxMessages != DefaultChatToolsMessages || cfg.ChatTools.MaxResultBytes != DefaultChatToolsBytes {
		t.Errorf("chat_tools defaults = %+v, want disabled with bounded defaults", cfg.ChatTools)
	}
	if cfg.Path() != path {
		t.Errorf("Path() = %q, want %q", cfg.Path(), path)
	}
}

func TestLoadOverridesDefaultsAndExpandsHome(t *testing.T) {
	dir := home(t)
	path := writeConfig(t, strings.Join([]string{
		"[concurrency]",
		"max_warm_sessions = 3",
		"[paths]",
		"projects_root = \"~/projects\"",
		"repos_root = \"/srv/code\"",
		"[render]",
		"mode = \"patch\"",
		"flush_ms = 250",
		"",
	}, "\n"))

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Concurrency.MaxWarmSessions != 3 {
		t.Errorf("max_warm_sessions = %d, want 3", cfg.Concurrency.MaxWarmSessions)
	}
	if want := filepath.Join(dir, "projects"); cfg.Paths.ProjectsRoot != want {
		t.Errorf("projects_root = %q, want %q", cfg.Paths.ProjectsRoot, want)
	}
	if cfg.Paths.ReposRoot != "/srv/code" {
		t.Errorf("repos_root = %q, want /srv/code", cfg.Paths.ReposRoot)
	}
	if cfg.Render.Mode != "patch" || cfg.Render.FlushMS != 250 {
		t.Errorf("render = %+v, want patch/250", cfg.Render)
	}
	// Untouched keys keep their defaults, including the ones that carry "~".
	if cfg.Gateway.AdminTokenFile == "" || strings.HasPrefix(cfg.Gateway.AdminTokenFile, "~") {
		t.Errorf("admin_token_file = %q, want an expanded absolute path", cfg.Gateway.AdminTokenFile)
	}
}

func TestAttachmentsConfigDefaultsAndOverrides(t *testing.T) {
	home(t)
	cfg := Defaults()
	if cfg.Attachments.MaxFiles != DefaultAttachmentFiles ||
		cfg.Attachments.MaxFileMiB != DefaultAttachmentFileMiB ||
		cfg.Attachments.MaxTurnMiB != DefaultAttachmentTurnMiB ||
		cfg.Attachments.MaxSessionMiB != DefaultAttachmentStoreMiB {
		t.Fatalf("attachment defaults = %+v", cfg.Attachments)
	}
	path := writeConfig(t, "[attachments]\nmax_files = 7\nmax_file_mib = 10\nmax_turn_mib = 20\nmax_session_mib = 40\n")
	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Attachments != (Attachments{MaxFiles: 7, MaxFileMiB: 10, MaxTurnMiB: 20, MaxSessionMiB: 40}) {
		t.Fatalf("loaded attachments = %+v", loaded.Attachments)
	}
}

func TestOutboundFilesConfigDefaultsAndValidation(t *testing.T) {
	home(t)
	cfg := Defaults()
	if cfg.OutboundFiles != (OutboundFiles{MaxFiles: DefaultOutboundFiles, MaxFileMiB: DefaultOutboundFileMiB, MaxTurnMiB: DefaultOutboundTurnMiB}) {
		t.Fatalf("outbound defaults = %+v", cfg.OutboundFiles)
	}
	path := writeConfig(t, "[outbound_files]\nenabled = true\nmax_files = 3\nmax_file_mib = 10\nmax_turn_mib = 20\n")
	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.OutboundFiles != (OutboundFiles{Enabled: true, MaxFiles: 3, MaxFileMiB: 10, MaxTurnMiB: 20}) {
		t.Fatalf("loaded outbound files = %+v", loaded.OutboundFiles)
	}
	if !loaded.SessionToolsEnabled() {
		t.Fatal("outbound_files.enabled did not enable the session tools")
	}
	loaded.OutboundFiles.MaxTurnMiB = loaded.OutboundFiles.MaxFileMiB - 1
	if err := loaded.Validate(); err == nil {
		t.Fatal("outbound_files.max_turn_mib below max_file_mib was accepted")
	}
}

func TestChatToolsConfigIsExpandedAndBounded(t *testing.T) {
	dir := home(t)
	path := writeConfig(t, strings.Join([]string{
		"[chat_tools]",
		"enabled = true",
		"extension_path = \"~/share/pi-chat/chat-tools.ts\"",
		"socket_path = \"~/state/pi-chat/tools.sock\"",
		"timeout_seconds = 20",
		"max_messages = 12",
		"max_result_bytes = 8192",
		"",
	}, "\n"))
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.ChatTools.Enabled || cfg.ChatTools.ExtensionPath != filepath.Join(dir, "share/pi-chat/chat-tools.ts") ||
		cfg.ChatTools.SocketPath != filepath.Join(dir, "state/pi-chat/tools.sock") || cfg.ChatTools.TimeoutSeconds != 20 ||
		cfg.ChatTools.MaxMessages != 12 || cfg.ChatTools.MaxResultBytes != 8192 {
		t.Errorf("chat_tools = %+v", cfg.ChatTools)
	}
}

func TestChatToolsExtensionCannotOverwriteSecretsOrState(t *testing.T) {
	home(t)
	path := writeConfig(t, "[chat_tools]\nenabled = true\nextension_path = \"~/.config/pi-chat/slack-bot-token\"\n")
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "slack.bot_token_file") {
		t.Fatalf("Load() error = %v, want extension/token-path collision", err)
	}
}

func TestLoadRejectsUnknownKeys(t *testing.T) {
	home(t)
	path := writeConfig(t, "[concurrency]\nmax_warm_session = 4\n")

	_, err := Load(path)
	if err == nil {
		t.Fatal("a misspelled key must fail loudly, not fall back to a default")
	}
	if !strings.Contains(err.Error(), "max_warm_session") {
		t.Errorf("error should name the key, got: %v", err)
	}
}

// The allowlist belongs to the platform: a top-level [access] section is the
// shape this file used before Slack became one integration among several, and
// silently ignoring it would deny (or allow) the wrong people.
func TestLoadRejectsTopLevelAccessSection(t *testing.T) {
	home(t)
	path := writeConfig(t, "[access]\nallowed_users = [\"U123\"]\n")

	_, err := Load(path)
	if err == nil {
		t.Fatal("a top-level [access] section must be rejected, not ignored")
	}
	if !strings.Contains(err.Error(), "access") {
		t.Errorf("error should name the key, got: %v", err)
	}
}

func TestValidateRejectsBadValues(t *testing.T) {
	home(t)
	cases := []struct {
		name string
		body string
		want string
	}{
		{"zero cap", "[concurrency]\nmax_warm_sessions = 0\n", "max_warm_sessions"},
		{"unknown eviction", "[concurrency]\neviction = \"kill\"\n", "eviction"},
		{"unknown render mode", "[render]\nmode = \"blocks\"\n", "render.mode"},
		{"unknown approvals", "[behavior]\napprovals = \"never\"\n", "approvals"},
		{"unknown log level", "[log]\nlevel = \"trace\"\n", "log.level"},
		{"unknown log format", "[log]\nformat = \"yaml\"\n", "log.format"},
		{"relative path", "[paths]\nrepos_root = \"code\"\n", "absolute"},
		{"empty gateway dir", "[gateway]\nstate_dir = \"\"\n", "state_dir"},
		{"relative chat tools socket", "[chat_tools]\nenabled = true\nsocket_path = \"run/tools.sock\"\n", "absolute"},
		{"too many chat messages", "[chat_tools]\nmax_messages = 51\n", "max_messages"},
		{"too large chat result", "[chat_tools]\nmax_result_bytes = 16385\n", "max_result_bytes"},
		{"chat tools timeout too short", "[chat_tools]\ntimeout_seconds = 0\n", "timeout_seconds"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tc.body))
			if err == nil {
				t.Fatalf("expected an error mentioning %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error should mention %q, got: %v", tc.want, err)
			}
		})
	}
}

func TestLoadMissingFileNamesThePath(t *testing.T) {
	home(t)
	missing := filepath.Join(t.TempDir(), "nope.toml")
	_, err := Load(missing)
	if err == nil {
		t.Fatal("want an error")
	}
	if !strings.Contains(err.Error(), missing) {
		t.Errorf("error should name the file, got: %v", err)
	}
}

func TestEmptyAllowlistIsValidButDeniesEveryone(t *testing.T) {
	home(t)
	cfg, err := Load(writeConfig(t, ""))
	if err != nil {
		t.Fatalf("an empty allowlist is a valid, if useless, configuration: %v", err)
	}
	if len(cfg.Slack.Access.AllowedUsers) != 0 {
		t.Fatalf("allowed_users = %v, want empty", cfg.Slack.Access.AllowedUsers)
	}
	joined := strings.Join(cfg.Summary(), "\n")
	if !strings.Contains(joined, "every request is denied") {
		t.Errorf("the summary must say nobody is allowed, got:\n%s", joined)
	}
}

func TestSummaryNeverPrintsTokenContents(t *testing.T) {
	dir := home(t)
	secret := "xoxb-supersecret-value"
	tokenFile := filepath.Join(dir, "slack-bot-token")
	if err := os.WriteFile(tokenFile, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(writeConfig(t, "[slack]\nbot_token_file = \""+tokenFile+"\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(cfg.Summary(), "\n")
	if !strings.Contains(joined, "cold poll "+ColdPollFastInterval.String()+" for first "+ColdPollFastWindow.String()+
		", then "+ColdPollSlowInterval.String()+" until "+ColdPollWindow.String()) {
		t.Errorf("the summary should report cold-session polling, got:\n%s", joined)
	}
	if strings.Contains(joined, "supersecret") {
		t.Fatalf("the summary leaked a token value:\n%s", joined)
	}
	if !strings.Contains(joined, "present") {
		t.Errorf("the summary should report that the file exists, got:\n%s", joined)
	}
}

func TestDefaultPathHonoursXDGConfigHome(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	if got, want := DefaultPath(), filepath.Join(dir, "pi-chat", "config.toml"); got != want {
		t.Errorf("DefaultPath() = %q, want %q", got, want)
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", dir)
	if got, want := DefaultPath(), filepath.Join(dir, ".config", "pi-chat", "config.toml"); got != want {
		t.Errorf("DefaultPath() = %q, want %q", got, want)
	}
}
