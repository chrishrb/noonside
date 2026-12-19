package cmd

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/chrishrb/noonside/internal/platform/mcptools"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
)

var mcpProfile string

var mcpCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Read-only MCP server (stdio) over an installation's API, for debugging data with an agent",
	Long: `Serves read-only tools over stdio (Model Context Protocol) that call an
installation's API as the user signed in with ` + "`noonside login`" + ` (a superadmin
for the debug tools). Register it with e.g.:

  claude mcp add -s local noonside-prod -- /path/to/noonside mcp --profile prod

The API serves the same tools remotely under /api/v1/mcp (personal access
token, see ` + "`noonside token`" + `). Nothing personal is returned: no member
emails, addresses or credentials.`,
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, _ []string) error {
		client, err := newRemoteClient(mcpProfile)
		if err != nil {
			return err
		}
		return mcptools.New(httpBackend{client}, mcptools.Options{}).Run(cmd.Context(), &mcp.StdioTransport{})
	},
}

func init() {
	rootCmd.AddCommand(mcpCmd)
	mcpCmd.Flags().StringVar(&mcpProfile, "profile", "default", "credentials profile (see noonside login)")
}

// httpBackend answers the tools from a remote API.
type httpBackend struct{ c *remoteClient }

func day(t time.Time) string { return t.Format(time.DateOnly) }

func (b httpBackend) ListSystems(ctx context.Context) ([]byte, error) {
	return b.c.get(ctx, "/admin/systems", nil)
}

func (b httpBackend) DebugSystem(ctx context.Context, id uuid.UUID) ([]byte, error) {
	return b.c.get(ctx, "/admin/debug/systems/"+id.String(), nil)
}

func (b httpBackend) DebugDays(ctx context.Context, id uuid.UUID, from, to time.Time) ([]byte, error) {
	return b.c.get(ctx, "/admin/debug/systems/"+id.String()+"/days", url.Values{"from": {day(from)}, "to": {day(to)}})
}

func (b httpBackend) DebugEvents(ctx context.Context, id uuid.UUID, from, to time.Time) ([]byte, error) {
	return b.c.get(ctx, "/admin/debug/systems/"+id.String()+"/events", url.Values{"from": {day(from)}, "to": {day(to)}})
}

func (b httpBackend) Overview(ctx context.Context, id uuid.UUID, period string, date time.Time, inverters []uuid.UUID) ([]byte, error) {
	q := url.Values{"period": {period}}
	if !date.IsZero() {
		q.Set("date", day(date))
	}
	if len(inverters) > 0 {
		ids := make([]string, len(inverters))
		for i, inv := range inverters {
			ids[i] = inv.String()
		}
		q.Set("inverters", strings.Join(ids, ","))
	}
	return b.c.get(ctx, "/systems/"+id.String()+"/overview", q)
}

func (b httpBackend) DailyEnergy(ctx context.Context, id uuid.UUID, from, to time.Time) ([]byte, error) {
	return b.c.get(ctx, "/systems/"+id.String()+"/daily-energy", url.Values{"from": {day(from)}, "to": {day(to)}})
}
