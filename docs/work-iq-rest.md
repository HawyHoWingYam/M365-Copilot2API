# Work IQ REST setup

The Work IQ switch in Microsoft 365 Copilot controls that Copilot experience. It does not provision the Work IQ API, grant this gateway a token, or route gateway `auto` requests. The gateway integration is separate and stays disabled until explicitly configured.

## Tenant prerequisites

A Global Administrator must enable the Work IQ API resource in the tenant by creating its service principal. Microsoft documents the Graph Explorer flow at [Enable your tenant for Work IQ](https://learn.microsoft.com/en-us/microsoft-365/copilot/extensibility/work-iq/enable-work-iq). It uses `POST https://graph.microsoft.com/v1.0/servicePrincipals` with body:

```json
{"appId":"fdcc1f02-fc51-4226-8753-f668596af7f7"}
```

The administrator must consent to `Application.ReadWrite.All` in Graph Explorer for that one-time operation. This Graph Explorer consent is separate from the Work IQ API permission below.

The tenant also needs a Copilot Studio usage-based billing plan and the Work IQ user assigned to it. Work IQ API usage is billed in Copilot Credits; configure a spending limit and alerts before testing.

## Entra app registration

Create a customer-owned app registration and add the Work IQ delegated permission `api://workiq.svc.cloud.microsoft/WorkIQAgent.Ask`. Admin consent is required. Microsoft describes `WorkIQAgent.Ask` as including read and write access to resources that Work IQ agents can access; this gateway uses only the documented conversation and chat REST operations and does not call write/action operations.

For the gateway's PKCE authorization-code flow, configure a public client and register this redirect URI under **Mobile and desktop applications**:

```text
http://localhost:4141/api/auth/callback
```

Set **Allow public client flows** to **Yes**. The gateway listens on `127.0.0.1:4141` by default; if its address or port differs, set `M365_WORKIQ_REDIRECT_URI` to the callback URL the gateway can receive, register that exact URI, and restart the gateway. Do not use the Microsoft `nativeclient` URI for this gateway callback: it does not deliver the authorization response to the gateway route.

A public-client PKCE registration is intended for a local gateway. For a remotely hosted service, use an approved confidential-client/OBO design instead; this implementation does not accept or store a client secret.

## Gateway configuration

Set a unique local encryption secret before linking any Work IQ account. Keep it in the gateway's protected environment, not in source control or chat:

```text
M365_MASTER_KEY=<unique-long-random-secret>
M365_ENABLE_WORK_IQ=true
M365_WORKIQ_CLIENT_ID=<Entra-application-client-id>
M365_WORKIQ_REDIRECT_URI=http://localhost:4141/api/auth/callback
```

After restarting, an authenticated gateway administrator can configure the feature using the existing settings API. The settings UI does not yet expose these two Work IQ fields:

```http
PUT /api/admin/settings
Content-Type: application/json

{"enableWorkIQ":true,"workIQClientId":"<Entra-application-client-id>"}
```

The settings endpoint merges this partial update with current settings. The encryption secret remains an environment setting and must be configured before linking.

## Link an account

Use the existing authenticated gateway session to get the account IDs from `GET /api/accounts`, then start linking one account:

```http
POST /api/accounts/workiq/link
Content-Type: application/json

{"id":"<gateway-account-id>"}
```

The endpoint returns an authorization `url`. Open it in a browser and sign in as the same account owner. Entra returns to the registered gateway callback; the gateway validates the Work IQ token audience, `WorkIQAgent.Ask` scope, and OID/TID against the selected account before saving encrypted credentials. `GET /api/accounts` reports `workIQLinked` after linking succeeds.

## Request behavior

Only `auto` and `copilot-365/auto` use Work IQ, and only when explicitly enabled. Other model IDs continue through the existing ChatHub route. The Work IQ REST API returns text and attributions only; optional tool definitions are ignored, while required tools, tool history, attachments, and structured response formats are rejected explicitly. Citations are returned in `m365.citations` for chat completions and Responses API replies.

A successful lookup can consume Copilot Credits. Test with a read-only question and verify the returned source attributions; Work IQ answers are generated and should still be checked against their sources.
