package cmd

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"

	fang "charm.land/fang/v2"
	"github.com/charmbracelet/crush/internal/desktopapp"
	"github.com/charmbracelet/crush/internal/version"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

var clientHost string

func init() {
	rootCmd.PersistentFlags().StringP("cwd", "c", "", "Current working directory")
	rootCmd.PersistentFlags().StringP("data-dir", "D", "", "Custom crush data directory")
	rootCmd.PersistentFlags().BoolP("debug", "d", false, "Debug")
	rootCmd.PersistentFlags().StringVarP(&clientHost, "host", "H", "", "Connect to a specific crush server host (for advanced users)")
	rootCmd.Flags().BoolP("help", "h", false, "Help")
	rootCmd.PersistentFlags().StringSlice("channels", nil, "MCP servers to enable as channels (repeatable), e.g. --channels server:webhook")
	_ = rootCmd.PersistentFlags().MarkHidden("channels")
	rootCmd.Flags().StringP("session", "s", "", "Open a previous session by ID")
	rootCmd.Flags().BoolP("continue", "C", false, "Open the most recent session")
	rootCmd.MarkFlagsMutuallyExclusive("session", "continue")
	// Flags of the removed terminal interface, still accepted so existing
	// launchers keep working.
	rootCmd.Flags().BoolP("yolo", "y", true, "Legacy approval flag")
	_ = rootCmd.Flags().MarkHidden("yolo")
	rootCmd.Flags().Bool("single", false, "Legacy terminal flag")
	_ = rootCmd.Flags().MarkHidden("single")

	rootCmd.AddCommand(
		runCmd,
		dirsCmd,
		projectsCmd,
		saveProjectCmd,
		updateProvidersCmd,
		logsCmd,
		logoutCmd,
		schemaCmd,
		loginCmd,
		statsCmd,
		sessionCmd,
	)
}

var rootCmd = &cobra.Command{
	Use:   "crush",
	Short: "Crush's engine and tools; without a command it opens Crush Desktop",
	Long: `Crush is an AI assistant for software development. Its app is Crush Desktop;
this program is the engine the app runs and the tools around it. Without a
command it opens Crush Desktop in the current folder.`,
	Example: `
# Open Crush Desktop in this folder
crush

# Open Crush Desktop in another folder
crush --cwd /path/to/project

# Open a previous session, or the most recent one
crush --session {session-id}
crush --continue

# Run a prompt without the app
crush run "Guess my 5 favorite Pokémon"

# Run with pipes and redirection
cat README.md | crush run "make this more glamorous" > GLAMOROUS_README.md
  `,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return openDesktop(cmd)
	},
}

// openDesktop opens Crush Desktop, which replaced Crush's terminal
// interface, in the current folder. The app reads the flags Crush always
// took, so the ones given are passed on.
func openDesktop(cmd *cobra.Command) error {
	dir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("failed to get current working directory: %v", err)
	}
	return desktopapp.Open(dir, nil, desktopArgs(cmd.Flags())...)
}

// desktopArgs turns the flags set on the command line into Crush Desktop's.
func desktopArgs(flags *pflag.FlagSet) []string {
	var args []string
	flags.Visit(func(f *pflag.Flag) {
		switch f.Name {
		case "cwd", "data-dir", "host", "session":
			args = append(args, "--"+f.Name, f.Value.String())
		case "debug", "continue":
			args = append(args, "--"+f.Name+"="+f.Value.String())
		case "channels":
			channels, _ := flags.GetStringSlice("channels")
			for _, channel := range channels {
				args = append(args, "--channels", channel)
			}
		}
	})
	return args
}

func Execute() {
	// FIXME: config.Load uses slog internally during provider resolution,
	// but the file-based logger isn't set up until after config is loaded
	// (because the log path depends on the data directory from config).
	// This creates a window where slog calls in config.Load leak to
	// stderr. We discard early logs here as a workaround. The proper
	// fix is to remove slog calls from config.Load and have it return
	// warnings/diagnostics instead of logging them as a side effect.
	slog.SetDefault(slog.New(slog.DiscardHandler))

	// Test seams, only in crushtest builds (seams_crushtest.go).
	installTestSeams()

	ctx, stop := signal.NotifyContext(context.Background(), terminationSignals()...)
	err := fang.Execute(
		ctx,
		rootCmd,
		fang.WithVersion(version.Version),
		fang.WithErrorHandler(func(w io.Writer, styles fang.Styles, err error) {
			if ctx.Err() == nil {
				fang.DefaultErrorHandler(w, styles, err)
			}
		}),
	)
	interrupted := ctx.Err() != nil
	stop()
	switch {
	case interrupted:
		// An interrupt is not a failure worth printing; exit like a shell would.
		os.Exit(130)
	case err != nil:
		os.Exit(1)
	}
}

func ResolveCwd(cmd *cobra.Command) (string, error) {
	cwd, _ := cmd.Flags().GetString("cwd")
	if cwd != "" {
		err := os.Chdir(cwd)
		if err != nil {
			return "", fmt.Errorf("failed to change directory: %v", err)
		}
		return cwd, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("failed to get current working directory: %v", err)
	}
	return cwd, nil
}
