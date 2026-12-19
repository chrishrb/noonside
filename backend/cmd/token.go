package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"text/tabwriter"
	"time"

	"github.com/chrishrb/noonside/internal/app"
	"github.com/chrishrb/noonside/internal/modules/identity"
	"github.com/chrishrb/noonside/internal/platform/config"
	"github.com/chrishrb/noonside/internal/platform/db"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

var (
	tokenName string
	tokenDays int
)

var tokenCmd = &cobra.Command{
	Use:   "token",
	Short: "Manage personal access tokens for the remote MCP endpoint (/api/v1/mcp)",
	Long: `Personal access tokens let a superadmin's MCP client (e.g. Claude Code) call
the read-only debugging tools under /api/v1/mcp. They work nowhere else in
the API, only for superadmins (checked on every use) and only until they
expire or are revoked. Only a hash is stored; the token is printed once.`,
}

// withIdentity runs fn with the identity module on the configured database.
func withIdentity(fn func(ctx context.Context, ids *identity.Module) error) error {
	config.ReadConfig()
	ctx := context.Background()
	d, err := app.OpenDB(ctx)
	if err != nil {
		return err
	}
	defer d.Close()
	return fn(ctx, identity.New(d, nil))
}

var tokenCreateCmd = &cobra.Command{
	Use:          "create EMAIL",
	Short:        "Create a token for a superadmin and print it once",
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(_ *cobra.Command, args []string) error {
		if tokenName == "" {
			return errors.New("--name is required (e.g. the client: \"claude code laptop\")")
		}
		return withIdentity(func(ctx context.Context, ids *identity.Module) error {
			prof, err := ids.GetProfileByEmail(ctx, identity.NormalizeEmail(args[0]))
			if errors.Is(err, db.ErrNotFound) {
				return errors.New("no user with this email")
			}
			if err != nil {
				return err
			}
			token, t, err := ids.CreateAccessToken(ctx, prof.ID, tokenName, time.Duration(tokenDays)*24*time.Hour)
			if err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "created token %s (%q), valid until %s. It is shown only now:\n",
				t.ID, t.Name, t.ExpiresAt.Format(time.DateOnly))
			fmt.Println(token)
			return nil
		})
	},
}

var tokenListCmd = &cobra.Command{
	Use:          "list",
	Short:        "List tokens (never the tokens themselves)",
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	RunE: func(_ *cobra.Command, _ []string) error {
		return withIdentity(func(ctx context.Context, ids *identity.Module) error {
			list, err := ids.ListAccessTokens(ctx)
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(w, "ID\tUSER\tNAME\tCREATED\tEXPIRES\tLAST USED\tSTATUS")
			now := time.Now()
			for _, t := range list {
				status := "active"
				switch {
				case t.RevokedAt != nil:
					status = "revoked"
				case !t.ExpiresAt.After(now):
					status = "expired"
				}
				used := "-"
				if t.LastUsedAt != nil {
					used = t.LastUsedAt.Format(time.DateTime)
				}
				_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", t.ID, t.Email, t.Name,
					t.CreatedAt.Format(time.DateOnly), t.ExpiresAt.Format(time.DateOnly), used, status)
			}
			return w.Flush()
		})
	},
}

var tokenRevokeCmd = &cobra.Command{
	Use:          "revoke ID",
	Short:        "Revoke a token",
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(_ *cobra.Command, args []string) error {
		id, err := uuid.Parse(args[0])
		if err != nil {
			return fmt.Errorf("not a token id: %q", args[0])
		}
		return withIdentity(func(ctx context.Context, ids *identity.Module) error {
			if err := ids.RevokeAccessToken(ctx, id); errors.Is(err, db.ErrNotFound) {
				return errors.New("no active token with this id")
			} else if err != nil {
				return err
			}
			fmt.Fprintln(os.Stderr, "revoked", id)
			return nil
		})
	},
}

func init() {
	rootCmd.AddCommand(tokenCmd)
	tokenCmd.AddCommand(tokenCreateCmd, tokenListCmd, tokenRevokeCmd)
	tokenCreateCmd.Flags().StringVar(&tokenName, "name", "", "what the token is for (required)")
	tokenCreateCmd.Flags().IntVar(&tokenDays, "days", 90, "lifetime in days (at most 366)")
}
