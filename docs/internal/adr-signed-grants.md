---
layout: default
title: "ADR: Signed Grants for Device Work"
parent: Internal
nav_order: 3
---

# ADR: Signed Grants for Device Work

## Status

Proposed. Prototype implemented for local sudo authorize and revoke, on the per-system worker routing.

This ADR originally sat on top of the device-routing phase 1 design (device definitions, a route registry and execution plans). That design has been replaced by per-system workers: every agent runs one worker on a task queue named by its system identifier, and the `authorize` and `revoke` provider child workflows route agent work there with `workflow.WithTaskQueue`. Grants now hook into that routing. The phase 1 documents are kept for history and marked as superseded.

## Context

Temporal is the right backbone for agent work. A per-system task queue gives durable dispatch, retries and timers. Each agent runs a long-lived system workflow whose ID is its client identifier (`common.GetClientIdentifier()`: the device ID, unless `THAND_AGENT_ID` overrides it). It records which identities it serves in the `identities` search attribute. When a provider's provisioning runtime is `agent`, `CreateProviderAuthorizeRoleWorkflow` and `CreateProviderRevokeRoleWorkflow` look up the live system for the identity (`LookupSystemIdentifier`) and run the provider on that system's task queue.

What routing does not do is prove anything to the worker that picks up the work. Temporal Cloud authorizes per namespace, not per task queue. Any process holding namespace credentials (every agent has them) can poll any task queue, start workflows and send signals. Without grants, an agent acts on whatever arrives on its queue.

[#336](https://github.com/thand-io/agent/pull/336) stopped `/register` from handing out Temporal service config, and commit `160709b` signs every Temporal payload with an HMAC key derived from the server secret. Both help, but neither stops the problems below.

### Problems

1. **The payload signing key is shared, so anyone who can check a signature can also create one.** HMAC is symmetric (`internal/config/services/temporal/payload_signing.go`). An agent's results must be signed too, or the server rejects them, so in practice every agent holds the server secret. One compromised laptop can then forge workflow inputs and signals for every agent and for the server.
2. **A queue name is not an identity.** Any namespace credential can run a system workflow that claims an identity, or poll another agent's queue. It then receives that agent's requests and can return any result it likes, such as "revoked" when nothing was revoked. The server never checks who ran the step.
3. **The agent does not check the request.** The local provider passed any request it received to the broker or sudoers. It did not check that the request was meant for this agent, came from an approved workflow, or was still current. The broker supports `request_expires_at`, but the agent never set it.
4. **Payload signatures are not bound to anything.** The HMAC covers only the payload bytes. It does not cover the workflow, activity, target queue or a time, so a signed payload copied out of history can be replayed into another workflow or onto another agent.
5. **Routing fails open.** If the system lookup fails, `evaluateRuntime` logs it and runs the agent work on the server's own queue.
6. **Rejected payloads stall instead of failing.** A `Decode` error from the codec fails the workflow task, and Temporal retries workflow tasks indefinitely. A bad payload therefore probably leaves a stuck workflow rather than a clean denial. (Not yet reproduced.)

## Decision

Treat Temporal as an untrusted transport for privileged agent work. Keep it for routing and durability, and make every hop prove itself with asymmetric signatures.

### Server-signed grants

- The server signs with an Ed25519 key derived from the server secret (HMAC-SHA256 with its own context string, as the payload HMAC key is). There is nothing to generate or distribute, and every server sharing the secret signs with the same key. Agents never receive it.
- When provisioning runs on an agent, the authorize and revoke child workflows resolve the target system first, then run the `issue-device-grant` activity on the server's own task queue, before they switch to the agent's queue. The activity signs a **grant** that names:
  - the grant ID (also the broker `grant_id`; a revoke reuses the ID of the lease it removes);
  - the action, authorize or revoke;
  - the child workflow's own ID;
  - the provider, the target's system identifier and the identity;
  - a digest of the exact request: role, duration, local username, mode, command, denied users and UID ranges;
  - a nonce;
  - `nbf`, `authorize_by` and `exp`, 10 minutes after issue.
- The workflow sends the signed request, not the original, to the agent.
- Each revoke gets its own fresh grant when the revoke starts, so a grant never has to stay valid for the length of the access.
- The step sits behind a `workflow.GetVersion` marker (`device-grants`), so executions started before it replay unchanged.

### Agents verify before they act

The local provider's activity checks the request before it touches the broker:

- It always refuses work that names another device.
- With trusted server keys configured, it requires a grant and checks:
  - the signature, against the server key it pinned at registration;
  - that the grant names this agent's system identifier, this provider and this action;
  - that the request digest matches what arrived;
  - that the action is inside its time window;
  - that the activity runs in the workflow the grant names. The Temporal service supplies that workflow ID, so the payload cannot set it.
- A grant can be used by one workflow execution only. A small file-backed store on the agent records which one. On macOS the broker's `LeaseStore` also keys leases by `grant_id`.
- The grant's `authorize_by` is passed to the broker as `request_expires_at`.
- A failure is a non-retryable `GrantDenied` application error and an audit log line (`event=grant.denied`).

### Agents sign their results

- Each agent creates its own Ed25519 key the first time it starts and keeps it in its user config directory.
- The agent signs an **attestation** of what it did: grant ID, action, outcome, and a digest of the result the server will rely on (username, broker handle, sudoers path).
- The grant activity returns the agent's enrolled key, so it is in history. The authorize and revoke workflows verify the attestation in workflow code, using only values from history, and refuse a result that does not verify (`DeviceAttestationInvalid`, non-retryable).

### Keys are exchanged only at an authorised registration

Users configure no keys. Keys are swapped when the agent registers with the server (`POST /register`, which agents already call after login):

- The agent sends its public key with its system identifier.
- The server accepts the key only when the request has an authenticated session **and** the session user is authorised to enroll agents. Authorisation reuses the role configuration: at least one enabled role that applies to the user (by its scopes) must assign access through a provider whose provisioning runtime is `agent`. In other words, only people who could request access that an agent carries out can enroll an agent. Anyone else is refused, and the default with no such role is to refuse everyone.
- The key is bound to the system identifier and the enrolling user. The same user may replace their own agent's key. Another user is refused until an administrator removes the record. Every enrollment and refusal is an audit log line (`grant.agent_key_enrolled`, `grant.agent_key_refused`).
- The server answers with its grant public key. The agent pins the first key it receives and refuses to replace it later (`grant.server_key_changed`).
- Nothing else can enroll or change a key: not a Temporal signal, workflow or search attribute, and no unauthenticated path. A refused key does not fail registration; the agent just runs without signed grants.
- The server keeps each record sealed with its encryption service (an AEAD, so a record edited at rest no longer decrypts and is refused), in the configured vault so it is shared across servers and survives restarts. With no shared vault, the sealed records live in the server's own config directory. A store that cannot be read fails closed: it is never treated as "not enrolled".

### The target local account is settled on the server and signed

- Agents publish their human login accounts in their system workflow (`updateLocalAccounts`, read with the `localAccounts` query).
- The role's `local.accounts` policy (`requester`, a name, or `*`) picks from that list, together with the requester's own pick if the role allows more than one. The grant activity resolves `local_username` before it signs, and refuses when nothing allowed matches. Only the mode, command and pick come from the requester's metadata; `device_id`, `grant_id`, denied names and UID ranges never do.
- `local_username` is in the signed request digest, so it cannot be swapped on the way.
- The agent checks the account again on the machine before it calls the broker.

The account list lives in workflow state because it is advisory. Keys do not: workflow state is writable by anyone with namespace credentials, so it is fine for data the agent re-checks, but not for trust anchors. Keys are exchanged only at an authorised registration.

### Fail closed

- `grants.required: true` makes the server refuse agent work when no live agent was found (closing problem 5 for agent work) or the agent has not enrolled a key, and makes agents refuse work without a grant even before they have pinned the server key.

### Keep the HMAC codec

The HMAC codec stays as a second layer against unauthenticated writers. The grant, not the codec, is what an agent relies on.

## Alternatives considered

- **Per-queue authorization in Temporal.** Self-hosted Temporal can enforce per-queue access with a custom `Authorizer` and claim mapper. Temporal Cloud cannot. This is worth adding later where available, but it cannot be the only control.
- **Asymmetric payload codec for all payloads.** Signing every payload with a per-process key would fix problems 1 and 4 for all workflows. It is a larger change, because every reader must know every writer's key. Grants cover the privileged path first.
- **One long-lived grant covering authorize and revoke.** The first prototype did this, with a revoke window of a week past the access. Issuing a grant per child workflow is simpler and shortens the window a stolen grant is good for.
- **Agents pull from the server instead of Temporal.** That would give up Temporal's durability and routing, which is the part that works.

## Consequences

Positive:

- A compromised agent, or anything else holding namespace credentials, can no longer make another agent grant sudo. It cannot redirect an approved grant to another machine, widen it, use it for another action, or replay it.
- A worker that claims another agent's identity or polls its queue cannot fake a grant or a revocation result for an enrolled agent.
- Agent-side refusals are explicit, audited and not retried.

Negative and open:

- **Enrollment trusts the authorised user's session.** A user who may enroll agents can enroll any system identifier nobody has enrolled yet, including one that belongs to another machine, before its real agent registers. They cannot take over one already enrolled. Binding the system identifier to the machine (hardware-backed keys: Secure Enclave, P-256 only, or TPM) is still to do.
- **Key rotation.** An agent that loses its key re-registers with a new one as the same user. A changed server secret changes the server key, and each agent then needs its pin cleared by hand.
- **Without a shared vault, enrolled keys are per server.** Each server keeps its own sealed records; behind a load balancer, an agent is only enrolled on the servers it registered with.
- **Approvers are not yet in the grant.** The approval state lives in workflow history, which anyone holding the HMAC secret can write to. A holder of the server secret can still start an elevation workflow on the server queue and have the server sign a grant for it. Closing that needs problem 1 fixed for server workflows: an asymmetric codec, or server-side approval records.
- **The system lookup trusts the `identities` search attribute,** which any system workflow can set. With an enrolled key for every agent, a workflow that claims someone else's identity gets a grant for its own system ID only, and the attestation check still binds the result to that agent's key. Whether an agent may serve an identity is not yet checked against server config.
- **Rollout without `required` is permissive.** Until `required` is on everywhere, a missing grant or attestation is allowed with a warning, unless the agent has trusted keys, in which case grants are required. Without `required`, a failed lookup still runs agent work on the server.
- **An attestation that fails after the agent has acted** leaves a lease the server does not record. On macOS the broker still expires the lease itself.
- **Only the local sudo provider verifies grants.** Other agent providers (local presence, local notifications) need the same check.
- **Problem 6 is unchanged.**
- **The identity fail-open fix from the first prototype is gone.** It lived in local-sudo execution planning, which no longer exists. The generic `CreateAuthorizeRoleRequest` still builds an identity from an unresolved string; that needs its own change and tests.

## Rollout

1. Deploy the server. It signs grants with the derived key straight away; work for agents that have not enrolled still runs, with a warning.
2. Deploy agents. Each enrolls its key and pins the server key at its next registration, if its user is authorised. From then on that agent requires and verifies grants, and the server verifies its attestations.
3. Set `grants.required: true` on servers and agents.

In-flight workflows keep working: executions started before this change skip the grant step on replay.

## Open questions

- Should the server add approvers (who approved, and how: Slack, email, local presence) to the grant? That would let agents enforce approval policy locally.
- Should system workflows have to prove possession of the enrolled agent key before the lookup will route to them? That would turn identity hijacking from undetected into refused.
- Should there be an admin endpoint or CLI to list and remove enrolled agent keys? Today an administrator removes the record from the vault (or the server's state directory).
- What clock skew should agents allow? The prototype uses 2 minutes.
- Where should agent state live for a system-level agent: the user config directory, or a system path such as `/var/lib/thand`?
