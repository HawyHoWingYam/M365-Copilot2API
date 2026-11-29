# Spec Delta

## Purpose

Enables reliable Microsoft 365 Copilot image generation over FluxV4 StreamHub for enterprise Premium accounts across both dedicated image generation APIs and normal chat conversations (streaming and non-streaming), downloading authenticated Designer assets and delivering durable local URLs or base64 payloads without bloating chat context.

## ADDED Requirements

### Requirement: Image-only StreamHub completions succeed
The gateway SHALL treat a FluxV4 StreamHub turn as a valid completion when upstream produces one or more generated image resources even if the assistant emits zero text tokens.

#### Scenario: Upstream generates an image with empty text
- **WHEN** upstream finishes a StreamHub turn with generated image URLs present in the received events and an empty assistant text body
- **THEN** the gateway returns a successful result containing the extracted image resources instead of failing with an empty-completion error

#### Scenario: Upstream completes with neither text nor images
- **WHEN** upstream finishes a StreamHub turn with empty assistant text and zero extracted image resources
- **THEN** the gateway still fails with an empty-completion error

### Requirement: Dedicated image generation routes over StreamHub in Work IQ mode
The `/v1/images/generations` endpoint SHALL route image generation requests over FluxV4 StreamHub when Work IQ is enabled for the runtime (or when the account uses enterprise Premium `officeweb` routing), instead of relying solely on legacy Chathub.

#### Scenario: Enterprise Premium user calls `/v1/images/generations` with Work IQ enabled
- **WHEN** a client sends `POST /v1/images/generations` with a valid prompt, size, and `response_format` (`url` or `b64_json`) while Work IQ is enabled
- **THEN** the gateway invokes FluxV4 StreamHub with image-generation options enabled, downloads the resulting image asset using a valid Designer access token, and returns HTTP 200 with either a local gateway file URL or `b64_json` data

#### Scenario: Image generation quota refusal
- **WHEN** upstream indicates image generation quota exhaustion
- **THEN** the gateway returns HTTP 429 with `Retry-After` and does not report a generic 502 error

### Requirement: Designer image assets are downloaded with Designer-scoped OAuth tokens and served locally
The gateway SHALL download `designerapp.officeapps.live.com` generated image URLs using a Designer-scoped access token (never the substrate chat token) and store fetched images in a local persistent image cache served under `/v1/images/files/<id>` with bounded retention.

#### Scenario: Non-streaming chat completion produces a Designer image
- **WHEN** a non-streaming `/v1/chat/completions` turn returns a `designerapp.officeapps.live.com` image resource
- **THEN** the gateway downloads the image with a Designer-scoped token, stores it locally under `/v1/images/files/<id>`, and returns a usable local URL (and/or metadata) rather than leaking an unauthenticated Designer URL that returns HTTP 401

#### Scenario: Streaming chat completion produces a Designer image
- **WHEN** a streaming (`stream: true`) `/v1/chat/completions` turn produces one or more generated images
- **THEN** the gateway downloads and stores each image locally and emits a Markdown image link (and structured `m365.images` metadata in the final chunk) before `[DONE]`, rather than silently discarding generated images

#### Scenario: Generated image remains accessible after gateway restart within retention policy
- **WHEN** a generated image is persisted to the gateway's local image storage directory and requested via `/v1/images/files/<id>`
- **THEN** the gateway serves the PNG/JPEG/WebP bytes with the correct `Content-Type` header and enforces bounded disk cleanup so storage does not grow without limit

### Requirement: Chat responses avoid multi-megabyte inline base64 context bloat
The gateway SHALL prefer serving local `/v1/images/files/<id>` URLs in chat completion responses (streaming and non-streaming) so downstream terminal coding agents do not ingest multi-megabyte base64 strings into subsequent conversation history.

#### Scenario: Terminal client receives an inline chat image
- **WHEN** a chat completion returns a generated image
- **THEN** the assistant text or `image_url` field carries the local gateway URL (or local file reference) instead of embedding multi-megabyte base64 data into the text stream
