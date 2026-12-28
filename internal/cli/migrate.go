package cli

import (
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/szymonrychu/any-skills/internal/config"
	"github.com/szymonrychu/any-skills/internal/store"
)

func newMigrateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Apply pending database migrations to the local database and exit",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			d, err := migrateDatabase(cmd)
			if err != nil {
				return err
			}
			s, err := store.Open(cmd.Context(), d)
			if err != nil {
				return err
			}
			res := migrateResult{d.Driver, s.Version()}
			if err := s.Close(); err != nil {
				return err
			}
			return printResult(cmd, res, func(w io.Writer) error {
				_, err := fmt.Fprintf(w, "migrated %s to version %d\n", res.Driver, res.Version)
				return err
			})
		},
	}
	cmd.AddCommand(newMigrateDownCmd())
	return cmd
}

func newMigrateDownCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "down <version>",
		Short: "Take the local database down to a schema version and exit",
		Long: "Revert the migrations after <version> and exit. Run it with the release that migrated the database, " +
			"with the servers stopped, before installing the older one. Data held only by the reverted schema is lost.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			version, err := strconv.ParseInt(args[0], 10, 64)
			if err != nil {
				return &UsageError{Err: fmt.Errorf("version %q is not a number", args[0])}
			}
			d, err := migrateDatabase(cmd)
			if err != nil {
				return err
			}
			got, err := store.Down(cmd.Context(), d, version)
			if err != nil {
				return err
			}
			res := migrateResult{d.Driver, got}
			return printResult(cmd, res, func(w io.Writer) error {
				_, err := fmt.Fprintf(w, "%s is at version %d\n", res.Driver, res.Version)
				return err
			})
		},
	}
}

type migrateResult struct {
	Driver  string `json:"driver"`
	Version int64  `json:"version"`
}

// migrateDatabase is the local database the migrate commands act on.
func migrateDatabase(cmd *cobra.Command) (config.Database, error) {
	cfg, err := loadConfig(cmd)
	if err != nil {
		return config.Database{}, err
	}
	if cfg.Remote.URL != "" {
		return config.Database{}, &ConfigError{Err: errors.New("migrate runs against the local database; unset remote.url")}
	}
	tenant, err := localTenant(cmd)
	if err != nil {
		return config.Database{}, err
	}
	return cfg.DatabaseFor(tenant), nil
}
