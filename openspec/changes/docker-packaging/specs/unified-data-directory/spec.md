# Spec Delta

## Purpose

Ensures all persistent runtime state for `M365-Copilot2API` resolves cleanly under a single configurable data directory (`M365_DATA_DIR`) without cross-store file collisions or ephemeral container escapes, while preserving backward compatibility for local non-Docker setups.

## ADDED Requirements

### Requirement: Single data directory resolution across all runtime stores
All persistent runtime stores (`accounts.json`, `api-keys.json`, `settings.json`, `admin-password.json`, `sessions.json`, `legacy-sessions.json`, `user-sessions.json`, `conversations.json`, `stats.json`, `usage.jsonl`, `deployments.json`, and `images/`) SHALL resolve their storage path in priority order: explicit store-specific environment variable, then `<M365_DATA_DIR>/<filename>` when `M365_DATA_DIR` is non-empty, then the legacy local default path when neither is set.

#### Scenario: All stores persist under `M365_DATA_DIR` with no per-store overrides
- **WHEN** `M365_DATA_DIR` is set to `/data` and no store-specific file path environment variables are set
- **THEN** accounts, API keys, settings, admin password, session resolver bindings, legacy sessions, user sessions, managed conversations, cache stats, usage logs, deployments, and generated images SHALL all read from and write exclusively inside `/data`
- **AND** no state file SHALL be written to the working directory, system temp directory, or user home `.config` directory

#### Scenario: Explicit per-store environment variable overrides `M365_DATA_DIR`
- **WHEN** `M365_DATA_DIR` is set to `/data` and a store-specific variable such as `M365_API_KEYS`, `M365_CONVERSATION_CACHE`, `M365_USER_SESSION_CACHE`, `M365_LEGACY_SESSION_CACHE`, or `M365_STATS_FILE` is also set
- **THEN** that store SHALL use the explicitly configured file path while all other stores remain under `/data`

#### Scenario: Local non-Docker defaults remain backward-compatible
- **WHEN** neither `M365_DATA_DIR` nor a store-specific environment variable is set
- **THEN** existing local host paths (such as `~/.config/m365-copilot2api/accounts.json`, `api-keys.json`, and `stats.json`) SHALL continue to be used without breaking existing non-Docker installations

### Requirement: Collision-free session store separation
The session resolver store (persisting a JSON array of session bindings) and the legacy session store (persisting a JSON object map of conversations) SHALL use distinct default file names and distinct environment variables so they never write to the same file.

#### Scenario: Session resolver and legacy session store coexist under `/data`
- **WHEN** `M365_DATA_DIR=/data` and `M365_SESSION_CACHE=/data/sessions.json` are configured and both stores flush state to disk
- **THEN** the session resolver SHALL read and write `/data/sessions.json` exclusively
- **AND** the legacy session store SHALL read and write `M365_LEGACY_SESSION_CACHE` (defaulting to `/data/legacy-sessions.json`) exclusively
- **AND** restarting the server SHALL reload both files without JSON unmarshal errors or lost Work IQ session bindings

### Requirement: Deferred cache statistics store initialization
The cache statistics store SHALL resolve its file path lazily on first use rather than during Go package initialization so runtime environment variables (`M365_DATA_DIR` or `M365_STATS_FILE`) applied at process startup or in tests are honored.

#### Scenario: Stats path respects runtime `M365_DATA_DIR`
- **WHEN** `M365_DATA_DIR` is set before requests are handled
- **THEN** recording or resetting cache statistics SHALL persist to `<M365_DATA_DIR>/stats.json` rather than `~/.config/m365-copilot2api/stats.json`
