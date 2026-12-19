-- Personal access tokens: long-lived credentials of superadmins for the
-- read-only MCP endpoint (/api/v1/mcp). Only the SHA-256 hash is stored; the
-- token is shown once at creation. They are checked against auth.users on
-- every use (superadmin, not banned), so revoking superadmin disables them.
CREATE TABLE personal_access_tokens (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  user_id uuid NOT NULL REFERENCES profiles(id) ON DELETE CASCADE,
  name text NOT NULL,
  token_hash bytea NOT NULL UNIQUE,
  created_at timestamptz NOT NULL DEFAULT now(),
  expires_at timestamptz NOT NULL,
  last_used_at timestamptz,
  revoked_at timestamptz
);

CREATE INDEX personal_access_tokens_user_id_idx ON personal_access_tokens (user_id);
