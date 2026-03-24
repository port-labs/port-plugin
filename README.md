# Port Plugin

Public hook/plugin distribution for syncing Port-managed skills into local AI tool skill directories.

## What This Repo Contains

- `.cursor/hooks.json` for Cursor
- `.claude/settings.json` for Claude
- `scripts/port-skills/` Go source for the hook
- `cmd/build-port-skills/` Go builder for local executables
- generated binaries in:
  - `.cursor/bin/`
  - `.claude/bin/`
  - `scripts/port-skills/bin/`

The intended flow is:

1. Clone this repo.
2. Build or use the committed binaries.
3. Copy the relevant `.cursor/` and `.claude/` files into your own repository.

## Authentication

This plugin uses a CLI-style browser login flow modeled after the `port-cli` OAuth implementation, not MCP dynamic client registration.

Authentication precedence:

1. `PORT_ACCESS_TOKEN`
2. `PORT_CLIENT_ID` and `PORT_CLIENT_SECRET`
3. Browser sign-in against Port Auth with a fixed public CLI client

OAuth session state is stored in the user's home directory and reused across runs.

## User-Scoped Paths

The hook writes state and skills at the user level, not inside the current workspace.

macOS/Linux:

- `~/.port`
- `~/.cursor/skills`
- `~/.claude/skills`
- `~/.agents/skills`

Windows:

- `%USERPROFILE%\\.port`
- `%USERPROFILE%\\.cursor\\skills`
- `%USERPROFILE%\\.claude\\skills`
- `%USERPROFILE%\\.agents\\skills`

The build also creates repo-local hook executables in:

- `.cursor/bin/port-skills-hook`
- `.claude/bin/port-skills-hook`

On Windows, the builder additionally emits `.exe` aliases.

## Build

Build the hook binaries from source:

```bash
go run ./cmd/build-port-skills
```

This will:

- run `go test` for the hook package
- build platform binaries into `scripts/port-skills/bin/`
- copy the host binary into `.cursor/bin/` and `.claude/bin/`

Current matrix:

- `darwin-arm64`
- `darwin-amd64`
- `linux-amd64`
- `win32-amd64`

## Configuration

The hook reads configuration from:

1. `~/.port/config`
2. workspace `.env`
3. workspace `.env.local`
4. process environment variables

`~/.port/config` uses dotenv-style entries, for example:

```bash
PORT_BASE_URL=https://api.getport.io
PORT_AUTH_BASE_URL=https://auth.getport.io
PORT_ORGANIZATION=
PORT_SKILLS_DEBUG=true
```

Optional direct credentials:

```bash
PORT_CLIENT_ID=your-client-id
PORT_CLIENT_SECRET=your-client-secret
```

Optional direct token:

```bash
PORT_ACCESS_TOKEN=your-access-token
```

## Skill Filtering

To filter which Port skills get written locally, create `~/.port/skills-filter.json`:

```json
{
  "groups": [],
  "files": []
}
```

Both arrays accept case-insensitive regular expressions.

## Copying Into Another Repo

At minimum, copy:

- `.cursor/hooks.json`
- `.claude/settings.json`
- `.cursor/bin/port-skills-hook`
- `.claude/bin/port-skills-hook`

If the checked-in hook alias does not match your platform, use one of these instead:

- rebuild locally with `go run ./cmd/build-port-skills`
- copy the matching binary from `scripts/port-skills/bin/` into:
  - `.cursor/bin/port-skills-hook`
  - `.claude/bin/port-skills-hook`

For Windows, use the `win32-amd64.exe` binary and name the copied aliases `port-skills-hook.exe`.

If you want to rebuild inside your own clone of this plugin repo, keep:

- `go.mod`
- `cmd/build-port-skills/`
- `scripts/port-skills/`

## Notes

- The hook exits `0` on failure so it does not block Cursor or Claude prompts.
- Skills are refreshed into all three user-level skill roots on every successful run.
- Port-managed state is stored in `~/.port`, not in the active workspace.