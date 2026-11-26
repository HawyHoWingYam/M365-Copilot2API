# Spec Delta

## Purpose

Defines honest, observable routing for selected public models. The Gateway must not silently substitute a requested model; when Microsoft does not identify the model it served, the Gateway may return the answer but must mark the result unverified.

## ADDED Requirements

### Requirement: Strict model requests SHALL NOT silently fall back
When strict model routing is enabled, the system SHALL reject unsupported identifiers and SHALL use only the exact configured route for a supported identifier; it SHALL NOT substitute `Magic`, another model tone, or an automatic route.

#### Scenario: Unsupported model identifier
- **WHEN** a strict-mode client requests an unrecognized identifier such as `asd`
- **THEN** the Gateway returns an invalid-model error without sending the request upstream

#### Scenario: Supported model has no exact route
- **WHEN** a strict-mode client requests a recognized model with no exact upstream route
- **THEN** the Gateway returns a routing error and does not substitute another tone

#### Scenario: Exact GPT-6.1 Sol route
- **WHEN** a strict-mode client requests `gpt-6.1-sol`
- **THEN** the Gateway sends only its configured `Gpt_61_Sol_Reasoning` route and does not fall back to `Magic` or a different tone

### Requirement: Successful responses SHALL expose model verification status
Every completion SHALL distinguish the requested public model and selected route from any authoritative upstream model identity. The Gateway SHALL mark identity as verified only when trustworthy response-side metadata matches the request; missing or ambiguous identity SHALL be reported as unverified, not treated as proof or as a reason to discard an otherwise successful answer.

#### Scenario: Upstream confirms the requested model
- **WHEN** authoritative upstream metadata identifies the requested model
- **THEN** the Gateway returns the answer with verification status `verified` and the confirmed identity

#### Scenario: Upstream identity is absent or ambiguous
- **WHEN** the upstream response contains no authoritative model identity
- **THEN** the Gateway may return the answer with status `unverified` and SHALL NOT infer verification from the request ID, selected tone, response echo, or generated text

### Requirement: An authoritative model mismatch SHALL fail without fallback
When authoritative upstream metadata identifies a model different from the requested model, the Gateway SHALL fail the request and SHALL NOT return that completion as if it came from the requested model.

#### Scenario: Upstream reports a different model
- **WHEN** authoritative response-side metadata identifies a different model
- **THEN** the Gateway returns a model-mismatch error and does not retry with another model tone

### Requirement: Streaming SHALL withhold content until route status is known
The Gateway SHALL buffer strict-mode streamed content until the upstream completion establishes either a verified identity, an unverified identity, or a mismatch.

#### Scenario: Stream completes without model identity
- **WHEN** the upstream stream ends without an authoritative model identity
- **THEN** the Gateway returns the buffered answer with status `unverified`

#### Scenario: Stream reports a model mismatch
- **WHEN** the upstream stream authoritatively identifies a different model
- **THEN** the Gateway emits an error without releasing buffered assistant content

### Requirement: Model probes SHALL distinguish connectivity from identity
A model probe SHALL report transport/response connectivity separately from model verification and SHALL NOT call a successful response proof that the requested model served it.

#### Scenario: Probe connects but cannot verify identity
- **WHEN** the upstream returns a completion without authoritative model identity
- **THEN** the probe reports connectivity success and identity status `unverified`

### Requirement: Model identity answers SHALL not be inferred from the request
The Gateway SHALL NOT synthesize a claim that the requested model served a response from the client-supplied model name or sanitize assistant prose into such a claim.

#### Scenario: User asks which model served an unverified response
- **WHEN** no authoritative upstream identity is available
- **THEN** the Gateway says the requested route is known but the actual model cannot be verified

### Requirement: Unverified configured models SHALL remain selectable
The Gateway SHALL keep configured model IDs available in its model catalog when runtime upstream identity is unavailable, while making clear that catalog presence describes a configured route and does not verify the model that will serve a request.

#### Scenario: GPT-6.1 Sol has no upstream identity signal
- **WHEN** the Gateway advertises configured models and cannot verify GPT-6.1 Sol at runtime
- **THEN** `gpt-6.1-sol` remains listed as selectable and is not represented as runtime-verified
