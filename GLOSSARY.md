# Model Routing

This context describes how a client requests a model through M365-Copilot2API and how that request can be verified against the Microsoft response.

## Language

**Requested model**:
The public model identifier the client asks the Gateway to use. By itself, it does not establish which model produced a response.
_Avoid_: actual model, served model (unless verified)

**Upstream route selector**:
A value sent to Microsoft to request a route, such as a model tone. It expresses the requested route, not proof that Microsoft honored it.
_Avoid_: confirmed model, model identity

**Verified model identity**:
A model identity established by authoritative, response-side Microsoft metadata and matched to the request.
_Avoid_: model self-report, request echo, tone-only verification

**Unverified response**:
A response for which authoritative upstream metadata does not establish the model that served it.
_Avoid_: successful model test (when only connectivity was tested)
