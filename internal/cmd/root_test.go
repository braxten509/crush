package cmd

import (
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

// rootFlags is a fresh copy of the flags `crush` without a command takes.
func rootFlags(t *testing.T, args ...string) *pflag.FlagSet {
	t.Helper()
	flags := pflag.NewFlagSet("crush", pflag.ContinueOnError)
	flags.StringP("cwd", "c", "", "")
	flags.StringP("data-dir", "D", "", "")
	flags.BoolP("debug", "d", false, "")
	flags.StringP("host", "H", "", "")
	flags.StringSlice("channels", nil, "")
	flags.StringP("session", "s", "", "")
	flags.BoolP("continue", "C", false, "")
	flags.BoolP("yolo", "y", true, "")
	flags.Bool("single", false, "")
	require.NoError(t, flags.Parse(args))
	return flags
}

func TestDesktopArgsPassesTheFlagsGiven(t *testing.T) {
	t.Parallel()

	require.Empty(t, desktopArgs(rootFlags(t)), "no flags, nothing to pass")
	require.Empty(t, desktopArgs(rootFlags(t, "--single", "-y=false")), "the terminal's legacy flags are dropped")

	// pflag visits flags in name order, so each value stays beside its flag.
	got := desktopArgs(rootFlags(t, "-c", "proj", "-s", "abc123", "--debug", "-D", "/data", "--channels", "a:b,c:d"))
	require.Equal(t, []string{
		"--channels", "a:b",
		"--channels", "c:d",
		"--cwd", "proj",
		"--data-dir", "/data",
		"--debug=true",
		"--session", "abc123",
	}, got)
	require.Equal(t, []string{"--continue=true"}, desktopArgs(rootFlags(t, "-C")))
	require.Equal(t, []string{"--host", "unix:///tmp/crush.sock"}, desktopArgs(rootFlags(t, "-H", "unix:///tmp/crush.sock")))
}
