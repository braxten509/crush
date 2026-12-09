package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/remote"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// remotePasswordFile holds the launcher password's bcrypt hash.
func remotePasswordFile() string {
	return filepath.Join(filepath.Dir(config.GlobalConfigData()), "remote-password")
}

var remoteCmd = &cobra.Command{
	Use:   "remote",
	Short: "Pocket Agents: set up Tailscale and let the phone open Crush Desktop",
}

var remoteSetupCmd = &cobra.Command{
	Use:   "setup [install|start|connect]",
	Short: "Set up Tailscale for Pocket Agents (also offered by Remote control)",
	Long: `Install Tailscale from its official source, start it, or sign in using a
link and QR code. The install action adds software to this computer and may
ask for administrator approval. Existing Tailscale settings are preserved.
Remote control in Crush Desktop offers this setup and shares the shown chat.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		return remote.RunSetupAction(ctx, args[0], cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
	},
}

var remotePasswordCmd = &cobra.Command{
	Use:   "password",
	Short: "Set the password the phone needs to open Crush Desktop",
	Long: `Set the password the Pocket Agents app asks for before it opens Crush Desktop
on this computer (a new chat in your home folder, shared with the phone). Only a
bcrypt hash is stored. Type it here; it is never passed as an argument. With
--stdin it is read twice, one line each, from standard input instead.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		var read func(prompt string) (string, error)
		if fromStdin, _ := cmd.Flags().GetBool("stdin"); fromStdin {
			// The desktop app sends the two entries as two lines (G-20).
			lines := bufio.NewReader(cmd.InOrStdin())
			read = func(string) (string, error) {
				line, err := lines.ReadString('\n')
				if err != nil && (err != io.EOF || line == "") {
					return "", errors.New("expected the password twice, one line each, on standard input")
				}
				return strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r"), nil
			}
		} else {
			fd := int(os.Stdin.Fd())
			if !term.IsTerminal(fd) {
				return errors.New("run this in a terminal, so the password can be typed without showing")
			}
			read = func(prompt string) (string, error) {
				fmt.Fprint(cmd.OutOrStdout(), prompt)
				b, err := term.ReadPassword(fd)
				fmt.Fprintln(cmd.OutOrStdout())
				return string(b), err
			}
		}
		first, err := read("New password: ")
		if err != nil {
			return err
		}
		second, err := read("Type it again: ")
		if err != nil {
			return err
		}
		if first != second {
			return errors.New("the two passwords don't match; nothing changed")
		}
		if err := remote.SetPassword(remotePasswordFile(), first); err != nil {
			return err
		}
		cmd.Println("Password set. The phone asks for it before it opens Crush Desktop here.")
		return nil
	},
}

var remoteLauncherCmd = &cobra.Command{
	Use:   "launcher",
	Short: "Serve the phone's requests to open Crush Desktop (run as a service)",
	Long: `Listen on this computer's Tailscale address for the Pocket Agents app. With the
password from "crush remote password", the phone opens Crush Desktop on a new
chat in your home folder, shared with the phone. Only your own Tailscale
devices are answered.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return remote.RunLauncher(ctx, remotePasswordFile(), remote.DefaultLaunchCommand(home))
	},
}

func init() {
	remotePasswordCmd.Flags().Bool("stdin", false, "Read the password twice, one line each, from standard input (for the desktop app)")
	remoteCmd.AddCommand(remotePasswordCmd, remoteLauncherCmd, remoteSetupCmd)
	rootCmd.AddCommand(remoteCmd)
}
