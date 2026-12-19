---
layout: default
title: "ADR: Signed Grants for Device Work"
parent: Internal
nav_order: 3
---

# ADR: Signed Grants for Device Work

## Status

Proposed. Prototype implemented for local sudo authorize and revoke.

This builds on [ADR: Device Routing Phase 1](/internal/adr-device-routing-phase-1.html) and the [Device Model](/internal/device-model.html). Phase 1 deliberately deferred cryptographic device identity ("leaves room for a later secure identity redesign"). This ADR is the first step of that redesign. It keeps phase 1's routing exactly as it is and adds checks on top.

## Context

Temporal is the right backbone for device work. A per-device task queue gives durable dispatch, retries, timers and bounded waits for devices that are offline. Phase 1 builds on that: the server records device definitions, agents publish their live route to the `thand_device_registry` workflows, and `authorize` and `revoke` dispatch provider child workflows to the device's fresh route. [Execution planning](/internal/execution-planning.html) turns the approved request into an immutable plan before any access is granted.

What routing does not do is prove anything to the worker that picks up the work. Temporal Cloud authorizes per namespace, not per task queue. Any process holding namespace credentials (every agent has them) can poll any task queue, start workflows and send signals. Today a device acts on whatever arrives on its queue.

[#336](https://github.com/thand-io/agent/pull/336) stopped `/register` from handing out Temporal service config, and commit `160709b` signs every Temporal payload with an HMAC key derived from the server secret. Both help, but neither stops the problems below.

### Problems

1. **The payload signing key is shared, so anyone who can check a signature can also create one.** HMAC is symmetric (`internal/config/services/temporal/payload_signing.go:67`). An agent's results must be signed too, or the server rejects them, so in practice every agent holds the server secret. One compromised laptop can then forge workflow inputs and signals for every device and for the server. An agent without the secret only logs a warning (`internal/config/services/client.go:436-440`) and runs without verification.
2. **A queue name is not an identity.** The device route registry accepts `upsert-device-route` signals from anyone (`internal/config/device_route_registry.go:40-56`). Any namespace credential can point a `device_id` at a queue it polls, or poll the device's own queue. It then receives that device's requests and can return any result it likes, such as "revoked" when nothing was revoked. The server never checks who ran the step.
3. **The device does not check the request.** The local provider passed any request it received to the broker or sudoers (`internal/providers/local/activities.go`, `internal/providers/local/main.go:432` before this change). It did not check that the request named this device, came from an approved plan, or was still current. The broker supports `request_expires_at`, but the agent never set it.
4. **Payload signatures are not bound to anything.** The HMAC covers only the payload bytes. It does not cover the workflow, activity, target queue or a time, so a signed payload copied out of history can be replayed into another workflow or onto another device.
5. **Identity resolution fails open.** When no identity provider resolved a request identity, execution planning made one up with that string as its email (`internal/config/local_sudo_execution_plan.go`). Device account mappings match on email, so naming another person's email matched their local account. The generic `CreateAuthorizeRoleRequest` does the same for identities and tenants (`internal/models/provider_workflows.go:394`, `:407`).
6. **Rejected payloads stall instead of failing.** A `Decode` error from the codec (`payload_signing.go:100-118`) fails the workflow task, and Temporal retries workflow tasks indefinitely. A bad payload therefore probably leaves a stuck workflow rather than a clean denial. (Not yet reproduced.)

## Decision

Treat Temporal as an untrusted transport for privileged device work. Keep it for routing and durability, and make every hop prove itself with asymmetric signatures.

### Server-signed grants

- The server holds an Ed25519 grant signing key. Devices never receive it.
- The execution-planning activity is where the server commits to the final, approved request. It signs a **grant** for every device-targeted plan entry. A grant names:
  - the plan entry ID (also the broker `grant_id`);
  - the parent workflow ID;
  - the provider, device ID and identity;
  - a digest of the exact request: role, duration, local username, mode, command, denied users and UID ranges;
  - a nonce;
  - `nbf`, `authorize_by` and `exp`. Authorize is allowed only shortly after planning. Revoke is allowed until well after the access ends, so revocation can converge after an outage.
- The grant travels inside the plan entry's authorize request. Revoke reuses the recorded plan, so it reuses the same grant.

### Devices verify before they act

The local provider's activity checks the request before it touches the broker:

- It always refuses work that names another device.
- With trusted server keys configured, it requires a grant and checks:
  - the signature, against keys pinned at enrollment;
  - that the grant names this device and this provider;
  - that the request digest matches what arrived;
  - that the action is inside its time window;
  - that the activity runs in the child workflow the server would have started for this entry. The Temporal service supplies that workflow ID, so the payload cannot set it.
- An authorize grant can be used by one workflow execution only. A small file-backed store on the device records which one. On macOS the broker's `LeaseStore` also keys leases by `grant_id`.
- The grant's `authorize_by` is passed to the broker as `request_expires_at`.
- A failure is a non-retryable `GrantDenied` application error and an audit log line (`event=grant.denied`).

### Devices sign their results

- Each device has its own Ed25519 key. An operator enrolls it by adding the output of `thand config device-key` as `public_key` on the device definition.
- The device signs an **attestation** of what it did: grant ID, action, outcome, and a digest of the result the server will rely on (username, broker handle, sudoers path).
- Planning records the device's public key in the plan. `authorize` and `revoke` verify the attestation in workflow code, using only values from history, and refuse a result that does not verify.

### Fail closed

- Unresolved identities keep their email only when they are the authenticated requester. Anyone else can only match an explicit `identity:` mapping.
- `grants.required: true` makes the server refuse to plan device work it cannot sign, or for devices with no enrolled key, and makes devices refuse work without a grant.

### Keep the HMAC codec

The HMAC codec stays as a second layer against unauthenticated writers. The grant, not the codec, is what a device relies on.

## Alternatives considered

- **Per-queue authorization in Temporal.** Self-hosted Temporal can enforce per-queue access with a custom `Authorizer` and claim mapper. Temporal Cloud cannot. This is worth adding later where available, but it cannot be the only control.
- **Asymmetric payload codec for all payloads.** Signing every payload with a per-process key would fix problems 1 and 4 for all workflows. It is a larger change, because every reader must know every writer's key. Grants cover the privileged path first.
- **Devices pull from the server instead of Temporal.** That would give up Temporal's durability and routing, which is the part that works.

## Consequences

Positive:

- A compromised agent, or anything else holding namespace credentials, can no longer make another device grant sudo. It cannot redirect an approved grant to another machine, widen it, or replay it.
- A worker that hijacks a device route cannot fake a grant or a revocation result for an enrolled device.
- Device-side refusals are explicit, audited and not retried.

Negative and open:

- **Device key enrollment is manual.** An operator copies the public key. Proof-of-possession enrollment, Secure Enclave (P-256 only) or TPM-backed keys, and rotation are still to do.
- **Approvers are not yet in the grant.** The approval state lives in workflow history, which anyone holding the HMAC secret can write to. A holder of the server secret can still start an elevation workflow on the server queue and have the server sign a grant for it. Closing that needs problem 1 fixed for server workflows: an asymmetric codec, or server-side approval records.
- **Rollout without `required` is permissive.** Until `required` is on everywhere, a missing grant or attestation is allowed with a warning, unless the device has trusted keys, in which case grants are required.
- **An attestation that fails after the device has acted** leaves a lease the server does not record. On macOS the broker still expires the lease itself.
- **Only the local sudo provider verifies grants.** Other device providers (local presence, local notifications) need the same check.
- **Problem 6 is unchanged.**
- **The generic fail-open in `CreateAuthorizeRoleRequest` is unchanged.** It affects every provider and needs its own change and tests.

## Rollout

1. Configure the server signing key (`services.temporal.grants.signing_key_file`). Device entries now carry grants; devices without trusted keys ignore them.
2. Configure `trusted_keys` on each device and enroll each device's `public_key`. That device now requires and verifies grants, and the server verifies its attestations.
3. Set `grants.required: true` on servers and devices.

In-flight workflows keep working: plan entries recorded before step 1 carry no grant or device key. They are still refused by devices that require grants, and they still run on devices that do not.

## Open questions

- Should the server add approvers (who approved, and how: Slack, email, local presence) to the grant? That would let devices enforce approval policy locally.
- Should the device route registry accept only route updates signed by the enrolled device key? That would turn route hijacking from undetected into refused.
- What clock skew should devices allow? The prototype uses 2 minutes.
- Where should device state live for a system-level agent: the user config directory, or a system path such as `/var/lib/thand`?
