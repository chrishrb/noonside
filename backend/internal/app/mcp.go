package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/chrishrb/noonside/internal/modules/identity"
	"github.com/chrishrb/noonside/internal/platform/auth"
	"github.com/chrishrb/noonside/internal/platform/db"
	"github.com/chrishrb/noonside/internal/platform/errtrack"
	"github.com/chrishrb/noonside/internal/platform/httpapi"
	"github.com/chrishrb/noonside/internal/platform/httpapi/generated"
	"github.com/chrishrb/noonside/internal/platform/mcptools"
	"github.com/google/uuid"
	mcpauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The remote MCP endpoint (/api/v1/mcp) serves the read-only debugging tools
// to superadmins with a personal access token. Tools call the API handlers
// in-process with the token's user as the caller, so the handlers' own
// authorization applies; the token is not accepted anywhere else.

const principalKey = "principal"

func newMCPHandler(h *apiHandler, ids *identity.Module) http.Handler {
	server := mcptools.New(mcpBackend{h}, mcptools.Options{
		Prepare: func(ctx context.Context, req *mcp.CallToolRequest) (context.Context, error) {
			var p *auth.Principal
			if req.Extra != nil && req.Extra.TokenInfo != nil {
				p, _ = req.Extra.TokenInfo.Extra[principalKey].(*auth.Principal)
			}
			if p == nil {
				return nil, errors.New("unauthorized")
			}
			return auth.WithPrincipal(ctx, p), nil
		},
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true,
		Logger: slog.Default().With("namespace", "mcp"),
	})
	verify := func(ctx context.Context, token string, _ *http.Request) (*mcpauth.TokenInfo, error) {
		p, err := ids.AuthenticateAccessToken(ctx, token)
		if errors.Is(err, db.ErrNotFound) {
			return nil, mcpauth.ErrInvalidToken
		}
		if err != nil {
			return nil, err
		}
		p.Systems = map[uuid.UUID][]auth.Scope{}
		errtrack.SetUser(ctx, p.UserID.String())
		return &mcpauth.TokenInfo{UserID: p.UserID.String(), Extra: map[string]any{principalKey: p}}, nil
	}
	return mcpauth.RequireBearerToken(verify, &mcpauth.RequireBearerTokenOptions{AllowMissingExpiration: true})(handler)
}

// mcpBackend answers the tools from the API handlers.
type mcpBackend struct{ h *apiHandler }

func respond(ctx context.Context, v any, err error) ([]byte, error) {
	if err != nil {
		e := httpapi.NewError(ctx, err)
		return nil, fmt.Errorf("%d %s", e.StatusCode, e.Response.Message)
	}
	return json.Marshal(v)
}

func (b mcpBackend) ListSystems(ctx context.Context) ([]byte, error) {
	res, err := b.h.ListAdminSystems(ctx)
	return respond(ctx, res, err)
}

func (b mcpBackend) DebugSystem(ctx context.Context, id uuid.UUID) ([]byte, error) {
	res, err := b.h.GetDebugSystem(ctx, generated.GetDebugSystemParams{SystemId: id})
	return respond(ctx, res, err)
}

func (b mcpBackend) DebugDays(ctx context.Context, id uuid.UUID, from, to time.Time) ([]byte, error) {
	res, err := b.h.GetDebugDays(ctx, generated.GetDebugDaysParams{SystemId: id, From: from, To: to})
	return respond(ctx, res, err)
}

func (b mcpBackend) DebugEvents(ctx context.Context, id uuid.UUID, from, to time.Time) ([]byte, error) {
	res, err := b.h.GetDebugEvents(ctx, generated.GetDebugEventsParams{SystemId: id, From: from, To: to})
	return respond(ctx, res, err)
}

func (b mcpBackend) Overview(ctx context.Context, id uuid.UUID, period string, date time.Time, inverters []uuid.UUID) ([]byte, error) {
	p := generated.GetOverviewParams{SystemId: id, Period: generated.Period(period), Inverters: inverters}
	if !date.IsZero() {
		p.Date = generated.NewOptDate(date)
	}
	res, err := b.h.GetOverview(ctx, p)
	return respond(ctx, res, err)
}

func (b mcpBackend) DailyEnergy(ctx context.Context, id uuid.UUID, from, to time.Time) ([]byte, error) {
	res, err := b.h.GetDailyEnergy(ctx, generated.GetDailyEnergyParams{SystemId: id, From: from, To: to})
	return respond(ctx, res, err)
}
