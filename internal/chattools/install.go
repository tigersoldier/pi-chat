package chattools

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// extensionTemplate is installed at one stable absolute path and carries only
// the local broker socket path, never an app credential.
//
//go:embed extension/chat-tools.ts.tmpl
var extensionTemplate string

// ExtensionOptions controls which tools are registered in the installed
// extension. A session's broker binding independently authorizes each tool, but
// generating only the enabled tools keeps opt-in boundaries visible to the model.
type ExtensionOptions struct {
	ReadTools bool
	SendFile  bool
}

// InstallExtension atomically installs the trusted Pi extension at path.
func InstallExtension(path, socketPath string, options ...ExtensionOptions) error {
	if !filepath.IsAbs(path) || !filepath.IsAbs(socketPath) {
		return errors.New("chat tools: extension and socket paths must be absolute")
	}
	opts := ExtensionOptions{ReadTools: true}
	if len(options) > 0 {
		opts = options[0]
	}
	encodedPath, err := json.Marshal(socketPath)
	if err != nil {
		return fmt.Errorf("chat tools: encode socket path: %w", err)
	}
	encodedVersion, err := json.Marshal(ExtensionVersion)
	if err != nil {
		return fmt.Errorf("chat tools: encode extension version: %w", err)
	}
	replacements := []struct {
		marker      string
		replacement string
	}{
		{`"__PI_CHAT_SOCKET_PATH__"`, string(encodedPath)},
		{"__PI_CHAT_PROTOCOL_VERSION__", strconv.Itoa(ProtocolVersion)},
		{`"__PI_CHAT_EXTENSION_VERSION__"`, string(encodedVersion)},
		{"__PI_CHAT_ENABLE_READ__", strconv.FormatBool(opts.ReadTools)},
		{"__PI_CHAT_ENABLE_SEND__", strconv.FormatBool(opts.SendFile)},
	}
	content := extensionTemplate
	for _, item := range replacements {
		if strings.Count(content, item.marker) != 1 {
			return errors.New("chat tools: extension template is missing or duplicates a configuration marker")
		}
		content = strings.Replace(content, item.marker, item.replacement, 1)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("chat tools: create extension directory: %w", err)
	}
	if err := validatePrivateDirectory(dir); err != nil {
		return fmt.Errorf("chat tools: extension directory: %w", err)
	}
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("chat tools: refusing to replace a non-regular extension path")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("chat tools: inspect extension path: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".chat-tools-*.ts")
	if err != nil {
		return fmt.Errorf("chat tools: stage extension: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chat tools: secure staged extension: %w", err)
	}
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chat tools: write extension: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chat tools: sync extension: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("chat tools: close extension: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("chat tools: install extension: %w", err)
	}
	return nil
}

// AppendExtension adds the installed extension exactly once to an accepted
// Pi argument list.
func AppendExtension(args []string, path string) []string {
	clean := filepath.Clean(path)
	for i := 0; i < len(args); i++ {
		switch {
		case (args[i] == "--extension" || args[i] == "-e") && i+1 < len(args):
			if filepath.Clean(args[i+1]) == clean {
				return slices.Clone(args)
			}
			i++
		case strings.HasPrefix(args[i], "--extension="):
			if filepath.Clean(strings.TrimPrefix(args[i], "--extension=")) == clean {
				return slices.Clone(args)
			}
		}
	}
	return append(slices.Clone(args), "--extension", path)
}
