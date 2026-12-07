// Package env discovers and renders local instructions, skills, and
// environment information. It has no knowledge of backend requests or delivery.
// The agent owns delivery acknowledgement and conversation invalidation; skill
// metadata is cached here while explicitly invoked bodies are reread on demand.
package env

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"

	"github.com/datadog-labs/bits-cli/internal/workspace"
)

// Capabilities describes turn-time client rendering capabilities.
type Capabilities struct {
	Visualizations bool
}

// localEnvironment is the model-facing description of the local machine. Its
// XML encoding is the exact text sent to the assistant.
type localEnvironment struct {
	XMLName xml.Name `xml:"local_environment"`
	// LocalAccess is on or off: it tells a resumed conversation whether the
	// machine described by earlier blocks is still reachable.
	LocalAccess string    `xml:"local_access"`
	CWD         string    `xml:"cwd,omitempty"`
	Git         *localGit `xml:"git"`
	Shell       string    `xml:"shell,omitempty"`
	// ShellVersion is the major.minor version of a PowerShell shell.
	ShellVersion string `xml:"shell_version,omitempty"`
	Platform     string `xml:"platform,omitempty"`
	// AppURL is the org's Datadog web origin, so links the model writes open
	// on the user's site; it is empty when unknown.
	AppURL string `xml:"datadog_app_url,omitempty"`
	// Visualizations is supported or unsupported: it tells the model whether
	// this session can render visualizations inline.
	Visualizations string `xml:"visualizations"`
	Note           string `xml:"note,omitempty"`
}

// noLocalAccessNote tells the model why it has no local tools and how the
// user gets them back. A resumed conversation may hold instructions and skill
// catalogs from a session with local access; nothing else supersedes them.
const noLocalAccessNote = "No local files or commands. Earlier project instructions and local skills no longer apply. For local work, the user restarts Bits without --disable-local-access."

type localGit struct {
	Root   string `xml:"root"`
	Branch string `xml:"branch,omitempty"`
}

// UserContext returns a renderer for the local environment of ws, or for a
// session without local access when ws is nil. Each call observes current Git
// state and turn capabilities without retaining delivery state.
func UserContext(ws *workspace.Workspace, appURL string) func(context.Context, Capabilities) string {
	return func(ctx context.Context, caps Capabilities) string {
		return renderLocalEnvironment(ctx, ws, appURL, caps)
	}
}

func renderLocalEnvironment(ctx context.Context, ws *workspace.Workspace, appURL string, caps Capabilities) string {
	viz := "unsupported"
	if caps.Visualizations {
		viz = "supported"
	}
	if ws == nil {
		return marshalLocalEnvironment(localEnvironment{
			LocalAccess:    "off",
			AppURL:         appURL,
			Visualizations: viz,
			Note:           noLocalAccessNote,
		})
	}
	env := localEnvironment{
		LocalAccess:    "on",
		CWD:            ws.Path(),
		Platform:       runtime.GOOS + "/" + runtime.GOARCH,
		AppURL:         appURL,
		Visualizations: viz,
	}
	if shell := ws.DefaultShellPath(); shell != "" {
		env.Shell = filepath.Base(shell)
	}
	// NOTE: a failed probe leaves the version out; the context has no place
	// for the error, which only says why the version is unknown.
	if version, err := ws.DefaultShellVersion(); err == nil {
		env.ShellVersion = version
	}
	if repository := ws.Repository(ctx); repository.State == workspace.RepositoryPresent {
		env.Git = &localGit{Root: repository.Root, Branch: repository.Branch}
	}
	return marshalLocalEnvironment(env)
}

func marshalLocalEnvironment(env localEnvironment) string {
	out, err := xml.MarshalIndent(env, "", "  ")
	if err != nil {
		return ""
	}
	return string(out)
}

func withinRoot(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// readBoundedFile reads a regular file through root as UTF-8, including at most
// one byte beyond limit so callers can choose whether to reject or truncate
// large files. A byte order mark is dropped, and one for UTF-16, which Windows
// editors and PowerShell 5.1 write, decodes the file.
func readBoundedFile(root *os.Root, path string, limit int) ([]byte, error) {
	file, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("file is not regular")
	}
	return io.ReadAll(io.LimitReader(transform.NewReader(file, unicode.BOMOverride(transform.Nop)), int64(limit)+1))
}
