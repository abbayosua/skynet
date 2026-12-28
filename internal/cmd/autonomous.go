package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"

	"github.com/abbayosua/skynet/internal/agent/notify"
	"github.com/abbayosua/skynet/internal/event"
	"github.com/abbayosua/skynet/internal/persona"
	"github.com/abbayosua/skynet/internal/scheduler"
	"github.com/abbayosua/skynet/internal/session"
	"github.com/abbayosua/skynet/internal/workspace"
	"github.com/spf13/cobra"
)

var autonomousCmd = &cobra.Command{
	Use:   "autonomous [direction]",
	Short: "Run Skynet in Autonomous Mode",
	Long: `Run Skynet in Autonomous Mode.

Autonomous Mode keeps running until you stop the process (Ctrl+C). It:
- loads the per-folder persona from .agents/persona.md and rules from
  .agents/rules.md (created with defaults if missing),
- auto-approves permissions for the session,
- auto-continues after each turn until the model emits
  <autonomous>DONE</autonomous> (goal complete) or
  <autonomous>BLOCKED</autonomous> (needs the user),
- runs the routines from .agents/routines.yaml (cron expression or
  interval) while the process is alive and Autonomous Mode is on.

When a goal finishes the mode stays ON and the agent goes IDLE, waking up
again on the next scheduled routine or chat message.`,
	Example: `
# Start autonomous work with a direction
skynet autonomous "perbaiki bug login dan pastikan semua test lulus"

# Start in idle and only wake up on routines
skynet autonomous

# Add extra rules for this run only
skynet autonomous "tingkatkan coverage test" --rules "jangan ubah folder migrations"`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		var direction string
		if len(args) > 0 {
			direction = strings.TrimSpace(args[0])
		}

		var (
			sessionID, _   = cmd.Flags().GetString("session")
			useLast, _     = cmd.Flags().GetBool("continue")
			extraRules, _  = cmd.Flags().GetString("rules")
			autoCompact, _ = cmd.Flags().GetInt64("auto-compact")
			largeModel, _  = cmd.Flags().GetString("model")
			smallModel, _  = cmd.Flags().GetString("small-model")
		)

		ws, cleanup, err := setupLocalWorkspace(cmd)
		if err != nil {
			return err
		}
		defer cleanup()

		event.AppInitialized()

		if !ws.Config().IsConfigured() {
			return fmt.Errorf("no providers configured - please run 'skynet' to set up a provider interactively")
		}

		appWs := ws.(*workspace.AppWorkspace)
		a := appWs.App()

		ctx := context.Background()

		var sess session.Session
		switch {
		case sessionID != "":
			sess, err = a.Sessions.Get(ctx, sessionID)
			if err != nil {
				sessions, listErr := a.Sessions.List(ctx)
				if listErr != nil {
					return fmt.Errorf("session %q not found and cannot list sessions: %w", sessionID, err)
				}
				var found bool
				for _, s := range sessions {
					hash := session.HashID(s.ID)
					if hash == sessionID || strings.HasPrefix(hash, sessionID) {
						sess = s
						found = true
						break
					}
				}
				if !found {
					return fmt.Errorf("session %q not found", sessionID)
				}
			}

		case useLast:
			sess, err = a.Sessions.GetLast(ctx)
			if err != nil {
				slog.Info("No previous sessions found, creating a fresh session")
				sess, err = a.Sessions.Create(ctx, "Autonomous")
				if err != nil {
					return fmt.Errorf("failed to create session: %w", err)
				}
			}

		default:
			sess, err = a.Sessions.Create(ctx, "Autonomous")
			if err != nil {
				return fmt.Errorf("failed to create session: %w", err)
			}
		}

		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, os.Kill)
		defer cancel()

		if largeModel != "" || smallModel != "" {
			if err := overrideAutoLoopModels(ctx, a, largeModel, smallModel); err != nil {
				return err
			}
		}
		if autoCompact > 0 {
			a.AgentCoordinator.SetAutoCompactTokens(sess.ID, autoCompact)
		}

		workingDir := ws.WorkingDir()
		created, err := persona.EnsureAutonomousFiles(workingDir)
		if err != nil {
			return fmt.Errorf("autonomous: %w", err)
		}

		fmt.Printf("── Autonomous Mode ─────────────────────────\n")
		fmt.Printf("  Session: %s\n", sess.ID)
		fmt.Printf("  Workdir: %s\n", workingDir)
		fmt.Printf("  Persona: %s\n", persona.PersonaPath(workingDir))
		fmt.Printf("  Rules:   %s\n", persona.RulesPath(workingDir))
		fmt.Printf("  Routines: %s\n", scheduler.RoutinesPath(workingDir))
		for _, p := range created {
			fmt.Printf("  created: %s\n", p)
		}

		if extraRules != "" {
			a.AgentCoordinator.SetAutonomousExtraRules(extraRules)
		}
		if err := a.AgentCoordinator.SetAutonomous(sess.ID, true); err != nil {
			return err
		}
		fmt.Printf("  Mode: ON (auto-approve permissions, no iteration limit)\n\n")

		// Stream agent activity to stdout so the run is visible.
		events := a.AgentNotifications().Subscribe(ctx)
		go func() {
			for ev := range events {
				n := ev.Payload
				if n.SessionID != sess.ID {
					continue
				}
				switch n.Type {
				case notify.TypeActivityUpdate, notify.TypeToolError, notify.TypeAgentError:
					fmt.Printf("  · %s\n", n.Activity)
				case notify.TypeToolOutput:
					if n.Activity != "" {
						fmt.Printf("  · tool: %s\n", truncate(n.Activity, 200))
					}
				}
			}
		}()

		if direction != "" {
			fmt.Printf("> %s\n\n", direction)
			if _, err := a.AgentCoordinator.Run(ctx, sess.ID, direction); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("autonomous: %w", err)
			}
		}

		fmt.Printf("\n◆ Autonomous mode stays ON — IDLE, waiting for routines or chat. Press Ctrl+C to stop.\n")
		<-ctx.Done()
		return nil
	},
}

func init() {
	autonomousCmd.Flags().StringP("session", "s", "", "Existing session ID to continue in")
	autonomousCmd.Flags().BoolP("continue", "C", false, "Continue in the most recent session")
	autonomousCmd.Flags().String("rules", "", "Extra rules appended to Autonomous Mode for this run only")
	autonomousCmd.Flags().String("model", "", "Model to use. Accepts 'model' or 'provider/model'")
	autonomousCmd.Flags().String("small-model", "", "Small/worker model override ('model' or 'provider/model')")
	autonomousCmd.Flags().Int64("auto-compact", 0, "Auto-compact threshold in tokens (0 = default)")
	autonomousCmd.MarkFlagsMutuallyExclusive("session", "continue")
}
