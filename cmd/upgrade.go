package cmd

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/spf13/cobra"

	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/upgrade"
	"github.com/nextlevelbuilder/goclaw/pkg/protocol"
)

func upgradeCmd() *cobra.Command {
	var dryRun bool
	var status bool

	cmd := &cobra.Command{
		Use:   "upgrade",
		Short: "Upgrade database schema and run data migrations",
		Long:  "Applies pending SQL migrations and Go-based data hooks. Safe to run multiple times (idempotent).",
		RunE: func(cmd *cobra.Command, args []string) error {
			if status {
				return runUpgradeStatus()
			}
			return runUpgrade(dryRun)
		},
	}

	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "show what would be done without applying changes")
	cmd.Flags().BoolVar(&status, "status", false, "show current upgrade status")

	return cmd
}

func runUpgradeStatus() error {
	cfg, err := config.Load(resolveConfigPath())
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	fmt.Printf("  App version:     %s%s (protocol %d)\n", Version, commitSuffix(), protocol.ProtocolVersion)

	if cfg.Database.PostgresDSN == "" {
		fmt.Println("  Database:        NOT CONFIGURED (set GOCLAW_POSTGRES_DSN)")
		return nil
	}

	db, err := sql.Open("pgx", cfg.Database.PostgresDSN)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer db.Close()

	d := upgrade.NewPGDeps(db, cfg.Database.PostgresDSN, resolveMigrationsDir(), resolveCustomMigrationsDir())
	in, v, err := d.Check()
	if err != nil {
		return fmt.Errorf("check schema: %w", err)
	}

	printLineVersionsSummary(in)

	if v.Refuse {
		switch v.Reason {
		case upgrade.ReasonDirty:
			fmt.Println("  Status:          DIRTY (failed migration)")
		case upgrade.ReasonIncompleteCutover:
			fmt.Println("  Status:          INCOMPLETE CUTOVER")
		default:
			fmt.Println("  Status:          BINARY TOO OLD")
		}
		fmt.Println()
		fmt.Print(v.Message)
		return nil
	}

	if v.Compatible() {
		fmt.Println("  Status:          UP TO DATE")
	} else {
		fmt.Printf("  Status:          UPGRADE NEEDED (%s)\n", pendingLinesText(v))
	}

	// Check pending data hooks.
	pending, err := upgrade.PendingHooks(context.Background(), db)
	if err != nil {
		slog.Debug("could not check pending data hooks", "error", err)
	} else if len(pending) > 0 {
		fmt.Printf("\n  Pending data hooks: %d\n", len(pending))
		for _, name := range pending {
			fmt.Printf("    - %s\n", name)
		}
	}

	if v.MigrateMain || v.MigrateCustom {
		fmt.Println()
		fmt.Println("  Run 'goclaw upgrade' to apply all pending changes.")
	}

	return nil
}

func runUpgrade(dryRun bool) error {
	cfg, err := config.Load(resolveConfigPath())
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	if cfg.Database.PostgresDSN == "" {
		fmt.Println("Database not configured. Set GOCLAW_POSTGRES_DSN to enable migrations.")
		return nil
	}

	dsn := cfg.Database.PostgresDSN

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer db.Close()

	d := upgrade.NewPGDeps(db, dsn, resolveMigrationsDir(), resolveCustomMigrationsDir())
	in, v, err := d.Check()
	if err != nil {
		return fmt.Errorf("check schema: %w", err)
	}

	fmt.Printf("  App version:     %s%s (protocol %d)\n", Version, commitSuffix(), protocol.ProtocolVersion)
	printLineVersionsSummary(in)
	fmt.Println()

	// Dirty, ahead, or an incomplete two-line cutover: run nothing.
	if v.Refuse {
		fmt.Print(v.Message)
		return ErrUpgradeFailed
	}

	if dryRun {
		if v.MigrateMain || v.MigrateCustom {
			fmt.Printf("  Would apply SQL migrations: %s\n", pendingLinesText(v))
		} else {
			fmt.Println("  SQL schema is up to date.")
		}

		pending, err := upgrade.PendingHooks(context.Background(), db)
		if err != nil {
			slog.Debug("could not check pending data hooks", "error", err)
		} else if len(pending) > 0 {
			fmt.Printf("  Would run %d data hook(s):\n", len(pending))
			for _, name := range pending {
				fmt.Printf("    - %s\n", name)
			}
		} else {
			fmt.Println("  No pending data hooks.")
		}
		return nil
	}

	// Apply SQL migrations: upstream line first, then the custom line.
	if v.MigrateMain || v.MigrateCustom {
		fmt.Print("  Applying SQL migrations... ")
		if err := upgrade.UpLines(d); err != nil {
			fmt.Println("FAILED")
			return err
		}
		after, err := d.Input()
		if err != nil {
			return fmt.Errorf("re-read versions: %w", err)
		}
		fmt.Printf("OK (upstream v%d -> v%d, custom v%d -> v%d)\n",
			in.Main.Version, after.Main.Version, in.Custom.Version, after.Custom.Version)
	} else {
		fmt.Println("  SQL schema is up to date.")
	}

	// Run data hooks.
	fmt.Print("  Running data hooks... ")
	count, err := upgrade.RunPendingHooks(context.Background(), db)
	if err != nil {
		fmt.Println("FAILED")
		return fmt.Errorf("data hooks: %w", err)
	}
	if count > 0 {
		fmt.Printf("%d applied\n", count)
	} else {
		fmt.Println("none pending")
	}

	fmt.Println()
	fmt.Println("  Upgrade complete.")
	return nil
}

// ErrUpgradeFailed is returned when upgrade cannot proceed.
var ErrUpgradeFailed = fmt.Errorf("upgrade cannot proceed")

// checkSchemaOrAutoUpgrade is called from gateway startup to gate on schema compatibility.
// If GOCLAW_AUTO_UPGRADE=true and schema is outdated, it runs the upgrade inline.
func checkSchemaOrAutoUpgrade(dsn string) error {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return fmt.Errorf("schema check: connect: %w", err)
	}
	defer db.Close()

	if err := db.Ping(); err != nil {
		return fmt.Errorf("schema check: ping: %w", err)
	}

	// Both lines (upstream, then custom) are checked and, with
	// GOCLAW_AUTO_UPGRADE=true, applied in that order; see upgrade.StartupCheck.
	d := upgrade.NewPGDeps(db, dsn, resolveMigrationsDir(), resolveCustomMigrationsDir())
	migrated, err := upgrade.StartupCheck(d, os.Getenv("GOCLAW_AUTO_UPGRADE") == "true")
	if err != nil {
		return err
	}
	if !migrated {
		slog.Info("schema check passed",
			"upstream_required", upgrade.RequiredSchemaVersion, "custom_required", upgrade.CustomRequiredSchemaVersion)
		return nil
	}
	slog.Info("auto-upgrade: SQL migrations applied (upstream, then custom)")

	// Run data hooks.
	count, hErr := upgrade.RunPendingHooks(context.Background(), db)
	if hErr != nil {
		return fmt.Errorf("auto-upgrade: data hooks: %w", hErr)
	}
	if count > 0 {
		slog.Info("auto-upgrade: data hooks applied", "count", count)
	}

	slog.Info("auto-upgrade complete")
	return nil
}

// printLineVersionsSummary prints both lines' current/required versions.
func printLineVersionsSummary(in upgrade.LinesInput) {
	cur := func(s upgrade.LineState) string {
		if !s.Recorded {
			return "none"
		}
		return fmt.Sprintf("%d", s.Version)
	}
	fmt.Printf("  Schema current:  upstream %s, custom %s\n", cur(in.Main), cur(in.Custom))
	fmt.Printf("  Schema required: upstream %d, custom %d\n", in.MainRequired, in.CustomRequired)
}

// pendingLinesText names the lines a verdict would migrate, in order.
func pendingLinesText(v upgrade.Verdict) string {
	switch {
	case v.MigrateMain && v.MigrateCustom:
		return "upstream line, then custom line"
	case v.MigrateMain:
		return "upstream line"
	case v.MigrateCustom:
		return "custom line"
	}
	return "none"
}
