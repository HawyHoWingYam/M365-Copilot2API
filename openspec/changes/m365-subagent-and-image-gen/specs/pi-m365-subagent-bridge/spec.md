# Spec Delta

## Purpose

Defines a clean orchestrator-to-specialist bridge so a primary coding agent running in `pi` (using a high-capability main model such as GPT 6.2 Astra) can delegate Microsoft 365 Work IQ tasks and project-scoped image generation to `M365-Copilot2API` within one continuous terminal session, respecting empirically verified tenant capability boundaries and write-safety guardrails.

## ADDED Requirements

### Requirement: Repository provides a canonical `m365-worker` specialist subagent definition for `pi`
The repository SHALL include a ready-to-install `pi` subagent definition (`integrations/pi/agents/m365-worker.md`) configured to route through `M365-Copilot2API` and explicitly documenting verified M365 capability boundaries.

#### Scenario: Main agent delegates a supported M365 task
- **WHEN** the primary `pi` agent delegates Outlook, Teams, Calendar, Meeting Transcripts, SharePoint/OneDrive read/write, cloud `.xlsx`/`.pptx`/`.docx` generation to OneDrive, Planner/To Do, Microsoft Lists, Power BI (DAX), People, Forms, Viva Engage, or OneNote search/limited read to `m365-worker`
- **THEN** `m365-worker` executes the request cleanly against `M365-Copilot2API` without carrying local coding-tool clutter and returns a concise, grounded summary with resolved links

#### Scenario: User requests an unsupported M365 surface
- **WHEN** a request requires Power Automate flow management/execution, OneNote page creation/editing, Bookings, Viva Insights, Loop, Whiteboard, Visio, Sway, Power Apps, or Copilot Studio
- **THEN** `m365-worker` explicitly declines claiming direct control-plane access (while offering indirect search over emails/Teams/docs or design/expression help where relevant) so the main `pi` agent can handle it locally or externally

### Requirement: Write-safety guardrails govern M365 side-effecting actions
The `m365-worker` subagent instructions SHALL enforce strict human-in-the-loop safety boundaries on side-effecting Microsoft 365 actions.

#### Scenario: Email composition delegation
- **WHEN** asked to prepare an email
- **THEN** `m365-worker` defaults to creating an Outlook **Draft** only and MUST NOT send emails, post to shared Teams channels, or mutate production Planner/Lists/OneDrive items unless explicitly confirmed by the user

### Requirement: Repository provides a `pi` image generation extension writing directly to the project workspace
The repository SHALL include a lightweight `pi` TypeScript extension (`integrations/pi/extensions/m365-image.ts`) registering an `m365_generate_image` tool that calls the local `M365-Copilot2API` `/v1/images/generations` endpoint and writes generated PNG/image bytes directly to a requested workspace file path.

#### Scenario: Main agent generates a project diagram or illustration in the current session
- **WHEN** the `pi` agent invokes `m365_generate_image` with `prompt`, optional `size` (default `1024x1024`), and `output_path` (e.g., `docs/architecture.png`)
- **THEN** the extension resolves the gateway URL and API key from local config/environment without logging secrets, requests the image from `/v1/images/generations`, creates parent directories as needed, writes the image file to `output_path` within the project workspace, and returns compact JSON metadata (`saved_path`, `bytes`, `dimensions`, `elapsed_sec`) with zero inline base64 in the tool result

#### Scenario: Invalid or escaping output path is rejected
- **WHEN** `m365_generate_image` is invoked with a path traversal escaping the intended target or fails upstream
- **THEN** the extension returns a clear actionable error without modifying files outside the target path

### Requirement: Installation guide keeps `~/.pi/agent/` synchronization explicit and non-destructive
The repository SHALL include documentation (`integrations/pi/README.md`) explaining how to install or update `m365-worker.md` and `m365-image.ts` into `~/.pi/agent/` and how to select or switch M365 models (`gpt-6.2-sol`, `think-deeper`, `auto`) when weekly `6.2 Sol` quota is reached.

#### Scenario: Operator installs the `pi` integration assets
- **WHEN** an operator follows `integrations/pi/README.md`
- **THEN** `pi` discovers both the `m365-worker` subagent and the `m365_generate_image` tool without overwriting existing unrelated `pi` extensions or agent files
