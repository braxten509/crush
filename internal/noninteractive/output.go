package noninteractive

import (
	"fmt"
	"io"
	"os"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"
)

// Status lines written to stderr when the agent starts and stops waiting
// on its sub-agents.
const (
	WaitingLine = "Waiting for sub-agents to finish..."
	ResumedLine = "Sub-agents finished; continuing."
)

// Terminal describes where and how a run presents itself.
type Terminal struct {
	// Stdout receives the agent's reply.
	Stdout io.Writer
	// Progress enables the terminal's indeterminate progress bar.
	Progress bool
}

// Output is the presentation state of a running turn that a [Backend]'s
// Stream writes through: the reply on stdout, and the progress bar and
// status lines on stderr.
type Output struct {
	// Stdout receives the agent's reply.
	Stdout io.Writer

	stderrTTY bool
	progress  bool
}

func newOutput(t Terminal) *Output {
	return &Output{
		Stdout:    t.Stdout,
		stderrTTY: term.IsTerminal(os.Stderr.Fd()),
		progress:  t.Progress,
	}
}

// Heartbeat re-arms the terminal's indeterminate progress bar. Call it on
// every iteration of the stream loop so the terminal does not hide the bar
// for inactivity.
func (o *Output) Heartbeat() {
	if o.progress && o.stderrTTY {
		_, _ = fmt.Fprint(os.Stderr, ansi.SetIndeterminateProgressBar)
	}
}

// Finish clears the progress bar and ends stdout with a newline, so that
// when stdout is a terminal the shell prompt does not overwrite the last
// line of the reply.
func (o *Output) Finish() {
	if o.progress && o.stderrTTY {
		_, _ = fmt.Fprint(os.Stderr, ansi.ResetProgressBar)
	}
	_, _ = fmt.Fprintln(o.Stdout)
}

// SubAgentStatus reports on stderr that the agent started (waiting) or
// stopped waiting on its sub-agents. printed says whether any reply text
// has been written yet, in which case the status starts on a new line.
func (o *Output) SubAgentStatus(waiting, printed bool) {
	if printed && o.stderrTTY {
		fmt.Fprintln(os.Stderr)
	}
	if waiting {
		fmt.Fprintln(os.Stderr, WaitingLine)
	} else {
		fmt.Fprintln(os.Stderr, ResumedLine)
	}
}
