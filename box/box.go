// Package box runs shell commands for a board session's agents away from
// everything of value: in a container of its own (./run app up starts it
// beside the app) that holds no key and no database, and is on no network. The
// one way out it can be given is a socket to the proxy of package web, for
// commands that come with a key to it.
//
// The server that keeps a session's record decides which commands are run
// (store/box.go) and asks the box through the interface Box; agents and their
// jobs never reach the box themselves. What limits the damage a command can
// do is the box's container: what it holds and what it is allowed to use.
package box

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/andycop/agent-framework/web"
)

// Box is somewhere commands can run. The first one is the container beside
// the app (Remote, with the agent in this package answering inside it); a
// virtual machine would be another.
type Box interface {
	// Prepare makes the place's copy of its folder, unless it has one.
	Prepare(ctx context.Context, p Place) error
	// Exec runs a command in a prepared place, after the worker's last one
	// has ended. When it returns nothing the command started is running any
	// more. The error is for a command that did not run, or of which nothing
	// is known.
	Exec(ctx context.Context, c Command) (Result, error)
	// End kills a worker's command that is still running, if it belongs to
	// job. Its files stay.
	End(ctx context.Context, session, worker, job string) error
	// Flush kills a session's commands and removes all its files.
	Flush(ctx context.Context, session string) error
	// Status says what the box holds.
	Status(ctx context.Context) (Status, error)
}

// Place is where a worker's commands run: its own copy of a folder.
type Place struct {
	Session string `json:"session"`
	Worker  string `json:"worker"`
	// Folder is what is copied, relative to the corpus the box can read,
	// with slashes; "." for all of it. A file stands for the folder it is in,
	// as a task's scope does for the file tools.
	Folder string `json:"folder"`
}

// Command is one command to run.
type Command struct {
	Place
	// Job is what the worker is working on (its task). A command of another
	// job that is still running is killed first.
	Job string `json:"job"`
	// Shell is run with sh -c.
	Shell   string        `json:"shell"`
	Timeout time.Duration `json:"timeout"`
	// Keep is how many bytes of output come back at most (0: MaxOutput).
	Keep int `json:"keep"`
	// Proxy is the key to the proxy (web.Grant) for a command that may reach
	// the session's websites; "" for any other, which reaches nothing.
	Proxy string `json:"proxy,omitempty"`
}

// Result is how a command ended.
type Result struct {
	ExitCode int           `json:"exit_code"`
	Took     time.Duration `json:"took"`
	// TimedOut: it was killed at its time limit, with what it had started.
	TimedOut bool `json:"timed_out,omitempty"`
	// Output is stdout and stderr as they came; Bytes is all there was of
	// it, Cut how many bytes were left out in the middle of Output.
	Output string `json:"output"`
	Bytes  int64  `json:"bytes"`
	Cut    int64  `json:"cut,omitempty"`
}

// Status is what a box holds and has left.
type Status struct {
	Sessions []string `json:"sessions"`
	// Users: every worker's commands run as a user of its own.
	Users     bool  `json:"users"`
	FreeBytes int64 `json:"free_bytes"`
	SizeBytes int64 `json:"size_bytes"`
}

// Error is a request the box refused or could not do, in words an agent may
// read. Any other error means the box could not be asked.
type Error string

func (e Error) Error() string { return string(e) }

// ErrUnreachable is what a box that does not answer is reported as.
var ErrUnreachable = errors.New("the box could not be reached")

const (
	// MaxCommand is the longest command, in bytes.
	MaxCommand = 16 << 10
	// MaxOutput is how much of a command's output is kept: half of it from
	// the start and half from the end.
	MaxOutput = 256 << 10

	// Limits of a session's settings.
	DefaultMaxCommands = 200
	MaxCommandsCeiling = 2000
	DefaultTimeout     = 60 * time.Second
	MaxTimeout         = 600 * time.Second

	// PrepareTime is how long making a copy may take.
	PrepareTime = 5 * time.Minute
)

// EnvOff, when set, tells a job of af serve that there is no box, so that
// agents are not offered what is not there.
const EnvOff = "AF_NO_BOX"

// EnvAddress and EnvToken name, for af serve, the socket of the box and the
// token it takes; EnvToken gives the box the same token. Neither is passed on
// to a job.
const (
	EnvAddress = "AF_BOX"
	EnvToken   = "AF_BOX_TOKEN"
)

// Settings are a session's (board.Config.Box).
type Settings struct {
	// Enabled gives the team run_command.
	Enabled bool `json:"enabled,omitempty"`
	// MaxCommands is how many commands the session may run over all its
	// goals; 0: DefaultMaxCommands.
	MaxCommands int `json:"max_commands,omitempty"`
	// TimeoutSeconds is the longest one command may take, and what it gets
	// when it asks for nothing else; 0: DefaultTimeout.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// Keep leaves the files in the box when the session ends, until the app
	// goes down.
	Keep bool `json:"keep,omitempty"`
	// Network lets the commands reach the websites the session may read
	// (web.Settings.Sites, and those the person allows), through the proxy.
	Network bool `json:"network,omitempty"`
	// MaxDownloadMB and MaxConnections are what the session's commands may
	// fetch through it over all its goals; 0: web.DefaultMaxDownloadMB and
	// web.DefaultMaxConnections.
	MaxDownloadMB  int `json:"max_download_mb,omitempty"`
	MaxConnections int `json:"max_connections,omitempty"`
}

// Download is how many MB the session's commands may fetch.
func (s Settings) Download() int {
	if s.MaxDownloadMB <= 0 {
		return web.DefaultMaxDownloadMB
	}
	return min(s.MaxDownloadMB, web.MaxDownloadMBCeiling)
}

// Connections is how many connections the session's commands may make.
func (s Settings) Connections() int {
	if s.MaxConnections <= 0 {
		return web.DefaultMaxConnections
	}
	return min(s.MaxConnections, web.MaxConnectionsCeiling)
}

// Most is how many commands the session may run.
func (s Settings) Most() int {
	if s.MaxCommands <= 0 {
		return DefaultMaxCommands
	}
	return min(s.MaxCommands, MaxCommandsCeiling)
}

// Longest is the most time one command may take.
func (s Settings) Longest() time.Duration {
	if s.TimeoutSeconds <= 0 {
		return DefaultTimeout
	}
	return min(time.Duration(s.TimeoutSeconds)*time.Second, MaxTimeout)
}

// Check reports settings outside their bounds.
func (s Settings) Check() error {
	if s.MaxCommands < 0 || s.MaxCommands > MaxCommandsCeiling {
		return fmt.Errorf("max_commands %d; it must be 0 (the default, %d) to %d", s.MaxCommands, DefaultMaxCommands, MaxCommandsCeiling)
	}
	if most := int(MaxTimeout / time.Second); s.TimeoutSeconds < 0 || s.TimeoutSeconds > most {
		return fmt.Errorf("timeout_seconds %d; it must be 0 (the default, %d) to %d", s.TimeoutSeconds, int(DefaultTimeout/time.Second), most)
	}
	if s.MaxDownloadMB < 0 || s.MaxDownloadMB > web.MaxDownloadMBCeiling {
		return fmt.Errorf("max_download_mb %d; it must be 0 (the default, %d) to %d", s.MaxDownloadMB, web.DefaultMaxDownloadMB, web.MaxDownloadMBCeiling)
	}
	if s.MaxConnections < 0 || s.MaxConnections > web.MaxConnectionsCeiling {
		return fmt.Errorf("max_connections %d; it must be 0 (the default, %d) to %d", s.MaxConnections, web.DefaultMaxConnections, web.MaxConnectionsCeiling)
	}
	if s.Network && !s.Enabled {
		return errors.New("network needs enabled: it is for the commands the team runs")
	}
	return nil
}

// plainName is what a session or worker may be called in the box, where each
// is a folder: no separator, and nothing that starts with a dot.
var plainName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,150}$`)

// CheckName reports whether a session or worker name can be a folder's.
func CheckName(what, name string) error {
	if !plainName.MatchString(name) {
		return Error(fmt.Sprintf("the box cannot use %q as the name of a %s", clip(name, 60), what))
	}
	return nil
}

// CheckCommand reports a command that cannot be run.
func CheckCommand(shell string) error {
	switch {
	case strings.TrimSpace(shell) == "":
		return Error("the command is empty")
	case len(shell) > MaxCommand:
		return Error(fmt.Sprintf("the command is %d bytes long; at most %d. Write a longer script to a file in several commands and run that", len(shell), MaxCommand))
	case strings.IndexByte(shell, 0) >= 0 || !utf8.ValidString(shell):
		return Error("the command is not plain text")
	}
	return nil
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}
