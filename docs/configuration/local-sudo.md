---
layout: default
title: Local Sudo
parent: Configuration
nav_order: 8
---

# Local Sudo Configuration

> **Note.** This branch now carries the macOS privilege broker, localbroker and the local sudo provider only. The sections below that describe device policy (`devices:`), the Temporal device-route and device-definition registries, execution planning, `local-presence` approvals and `local-notification` routing describe a design that was taken out of this branch. Routing work to the right machine is being rebuilt in thand-io/agent#340, and these docs will be updated there.


Local sudo is configured in two parts:

- the local provider enables the device-local execution backend
- per-device policy decides who can request sudo on a given machine and which local account to use

## Required Configuration

There are no device definitions. An agent registers its own system workflow under its client identifier (its generated `device_id`, unless `THAND_AGENT_ID` overrides it), and the server routes local sudo to it from there. You can print the machine's ID with:

```bash
thand config device-id
```

For deterministic dev/CI setups, non-production builds may override the generated value with `THAND_DEV_DEVICE_ID_OVERRIDE`. That override path is intentionally not available in production binaries.

## Provider Configuration

If you are using the built-in local provider defaults, you usually do not need to restate the provider stanza at all.

The embedded `local_sudo` role ships with the timed sudo workflow only. Command mode remains available to custom roles and workflows, but it is not part of the default local sudo role.

Example:

```yaml
providers:
  local-elevation:
    provider: local
    enabled: true
  local-presence:
    provider: local-presence
    enabled: true
  local-notification:
    provider: local-notification
    enabled: true
```

For full local macOS integration testing, install the Apple Development-signed privilege-services bundle with:

```bash
export APPLE_TEAM_ID=ABCDE12345
sudo -E make install-macos-privilege-services-dev
```

That installs:

- `/Applications/ThandPrivilegeServices.app`
- `/Library/Application Support/Thand/PrivilegeBroker/bin/thand-macos-privilege-brokerctl`

The installed macOS privilege-services payload is normalized to `root:wheel` ownership and non-user-writable modes during install.

If you only need unsigned layout verification and not real `SMAppService` registration, you can instead use:

```bash
THAND_MACOS_SKIP_SIGNING=1 make package-macos-privilege-services-dev
```

That unsigned mode is limited to bundle layout verification and is not a supported broker runtime path. Full local `SMAppService` and broker testing is expected to use the Apple Development-signed install flow above.

On macOS v1, timed sudo is brokered through the native privilege-services app bundle and daemon. The broker owns sudoers fragments, lease persistence, expiry, and revocation.

If a workflow uses an approval notifier with `provider: local-presence`, the same signed helper can trigger a macOS device-owner authentication prompt on the routed device before `authorize` runs. The result is recorded through the normal approvals path, alongside Slack and email approval callbacks. This requires the target agent to be online in an interactive login session; CI and unit tests mock the LocalAuthentication result rather than invoking biometrics.

Workflows can also opt into Thand-managed macOS notifications with `provider: local-notification` in `thand: notify`, approval notifiers, `authorize.with.notifiers`, or `revoke.with.notifiers`. These notifications are routed to the target `device_id` and posted by the signed helper through `UNUserNotificationCenter`. Broker-triggered lease notifications remain enabled separately for now.

## Choosing the Local Account

The local account that receives sudo is decided by the role, from the accounts the agent reports:

1. When an agent starts, it lists the machine's human login accounts (UID 500+ on macOS, 1000+ on Linux, no `_` system accounts, no `nologin` shells, never `root`, `daemon` or `nobody`) and publishes them in its system workflow.
2. The role's `local.accounts` says which of them it allows:
   - `requester`: the requester's own account, matched by their username or the part of their email before `@`. This is the default when a role sets nothing.
   - an account name, such as `build`;
   - `*`: any account the agent reports.
3. If more than one account is allowed, the requester picks one (`thand request sudo --user build`). If exactly one is allowed, it is used.
4. The server settles the account before it signs the request, so the account is part of the signed grant and cannot be changed on the way. If no allowed account matches, or a pick is not allowed, the request is refused (`LocalAccountUnresolved`). There is no fallback account.
5. Before it calls the broker, the agent checks the account again on the machine itself: it must be one of its own login accounts and not denied. The macOS broker then applies its own checks.

The reported list is a convenience, not a trust anchor: anyone with Temporal namespace credentials can write to a system workflow, which is why the agent re-checks the account and the grant pins it.

Example role:

```yaml
roles:
  local_sudo:
    name: Local Sudo
    providers:
      - local-elevation
    workflows:
      - local_sudo_timed_elevation
    local:
      accounts:
        - requester   # your own account on the machine
        - build       # or the shared build account
```

On macOS v1, command mode is intentionally disabled while the broker only supports timed sudoers grants.

## Operational Notes

- local sudo routes only to fresh live agent registration state
- live routes are published by agents to the shared Temporal device-route registry
- local-sudo execution planning reads device policy from the shared Temporal device-definition registry
- the device identity is the canonical `device_id`
- operators can print the local machine device ID with `thand config device-id`
- `thand request sudo` defaults to the current machine when `--device` is omitted
- static `execution_target` routing is no longer used
- local-sudo execution planning runs internally at the start of `authorize`
- authorize waits for the device for a bounded window
- on macOS, revoke and expiry are enforced locally by the broker even if the agent disconnects

## Signed Grants

Routing a request to an agent's system task queue does not prove the request was approved: anyone with Temporal namespace credentials can poll a queue or start workflows. Signed grants let the agent check for itself. The design is in [ADR: Signed Grants for Device Work](/internal/adr-signed-grants.html).

There is nothing to set up. Signed grants turn on for an agent when it registers:

1. The server derives its grant signing key from the server secret. There is no key file to create.
2. The agent creates its own attestation key the first time it starts, in the user config directory (`thand/grants`).
3. When the agent registers with the server (as it does after `thand login`), it sends its public key. The server accepts the key only if the request comes from an authenticated session **and** the logged-in user is authorised to enroll agents: at least one enabled role that runs on an agent (a role whose provider has `provisioning` runtime `agent`, such as local sudo) applies to them. The key is stored against the agent's system identifier and that user.
4. The server answers with its own public key, and the agent pins it.

From then on:

- When a provider's provisioning runs on the agent, the authorize and revoke child workflows sign a grant right before they route the work to the agent's queue. The grant names that child workflow, the action, the grant ID (the broker `grant_id`), provider, the agent's system identifier, identity, a digest of the exact request, and a 10-minute window.
- The agent verifies the grant before it calls the broker: signature, this agent, this action, this request, the window, that it runs in the named workflow, and that no other workflow execution has used it. A failed check is a non-retryable `GrantDenied` error and an audit log line (`event=grant.denied`).
- The agent signs an attestation of what it did. The server only accepts results that carry a valid attestation from the enrolled key.

Enrollment rules:

- Keys are accepted only at registration from an authorised session. Nothing that arrives over Temporal can enroll or change a key.
- The user who enrolled an agent can re-register it with a new key (for example after its state was wiped). Another user cannot: the server refuses and logs `event=grant.agent_key_refused`, and an administrator has to remove the old record first. Every enrollment is logged as `event=grant.agent_key_enrolled`.
- A refused key does not fail registration. The agent still registers, without signed grants, and logs why.
- The agent pins the first server key it receives. If the server later offers a different key (for example because the server secret changed), the agent keeps the old pin and logs `event=grant.server_key_changed`. Delete `server-grant-key.pem` from the agent's grant directory only if the change was deliberate.

Where the server keeps enrolled keys: each record is sealed with the server's encryption service and stored in the configured vault (AWS, GCP, Azure or HashiCorp), so it survives restarts and is shared by every server. With no shared vault configured, records are kept, still sealed, under the server's own config directory (`thand/grants/agent-keys`), which only that server can see.

To make grants mandatory, set this on servers and agents:

```yaml
services:
  temporal:
    grants:
      required: true
```

The server then refuses to route agent work when no live agent was found or the agent has not enrolled a key, and agents refuse work without a grant even before they have pinned the server key. Without it, work for agents that have not enrolled runs without a grant and is logged. A grant or attestation that is present but wrong is always refused, and an enrolled agent always requires a grant.

## Security Notes

The current generated `device_id` is enough for routing and local development, but it is not yet a cryptographically enrolled device identity. Signed grants and agent attestations (above) add a server-to-agent and agent-to-server check on top of it. The agent key is enrolled at an authorised registration; it is not yet bound to hardware.

The macOS privilege broker improves local trust boundaries, but it does not replace future enrolled device identity.

Future work is expected to add stronger enrolled device identity and a more formal device control plane.

## Related Docs

- [Local Sudo Usage](/api/agent/local-sudo.html)
- [Workflow Tasks](/configuration/workflows/tasks.html)
- [Configuration](/configuration/)
- repo developer guide: `DEVELOPMENT.md`
