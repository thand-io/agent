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

Minimal device policy example:

```yaml
devices:
  device-alpha:
    device_id: "11111111-2222-3333-4444-555555555555"
    name: "Example Workstation"
    enabled: true
    local_elevation:
      enabled: true
      accounts:
        - email: "user@example.com"
          local_username: "localuser"
```

Production agents use a generated machine-derived `device_id`. You can print the current machine's value with:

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

## Account Mapping

Per-device account mappings decide which local account receives sudo.

You can match by:

- `identity`
- `email`
- `username`

Example:

```yaml
devices:
  device-alpha:
    device_id: "11111111-2222-3333-4444-555555555555"
    enabled: true
    local_elevation:
      enabled: true
      accounts:
        - identity: "identity-abc123"
          local_username: "localuser"
        - email: "user@example.com"
          local_username: "localuser"
```

## Allowed Modes

You can restrict a device to specific local-sudo modes.

```yaml
devices:
  device-alpha:
    device_id: "11111111-2222-3333-4444-555555555555"
    local_elevation:
      enabled: true
      allowed_modes:
        - timed
        - command
```

If `allowed_modes` is omitted, both timed and command mode are allowed at the device-policy layer, but the embedded `local_sudo` role still exposes only the timed workflow by default.

On macOS v1, command mode is intentionally disabled while the broker only supports timed sudoers grants.

## Guardrails

You can add guardrails for unsafe local targets.

```yaml
devices:
  device-alpha:
    device_id: "11111111-2222-3333-4444-555555555555"
    local_elevation:
      enabled: true
      denied_usernames:
        - root
        - daemon
        - nobody
      allowed_uid_ranges:
        - "1000-60000"
```

`denied_usernames` blocks sensitive local accounts even if they are mapped accidentally.

`allowed_uid_ranges` constrains requests to human-style local accounts instead of system accounts.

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

- When a provider's provisioning runs on the agent, the authorize and revoke child workflows ask the server to sign a grant right before they route the work to the agent's queue. The grant names that child workflow, the action, the grant ID (the broker `grant_id`), provider, the agent's system identifier, identity, a digest of the exact request, and a 10-minute window.
- The agent verifies the grant before it calls the broker: signature, this agent, this action, this request, the window, that it runs in the named workflow, and that no other workflow execution has used it. A failed check is a non-retryable `GrantDenied` error and an audit log line (`event=grant.denied`).
- The agent signs an attestation of what it did with its own key. If the server has a key pinned for that agent in `grants.device_keys`, it only accepts results that carry a valid attestation.

Setup:

1. On the server, create a signing key and point the server at it:

   ```bash
   openssl genpkey -algorithm ed25519 -out grant-signing.pem
   openssl pkey -in grant-signing.pem -pubout   # the public key for devices
   ```

   ```yaml
   services:
     temporal:
       grants:
         signing_key_file: "/etc/thand/grant-signing.pem"
   ```

2. On each device, pin the server's public key:

   ```yaml
   services:
     temporal:
       grants:
         trusted_keys:
           - |
             -----BEGIN PUBLIC KEY-----
             ...
             -----END PUBLIC KEY-----
   ```

3. Enroll the agent's own key: run `thand config device-key` and `thand config device-id` on the agent, and pin the key on the server under that ID (or under `THAND_AGENT_ID`, if the agent sets it):

   ```yaml
   services:
     temporal:
       grants:
         signing_key_file: "/etc/thand/grant-signing.pem"
         device_keys:
           "11111111-2222-3333-4444-555555555555": |
             -----BEGIN PUBLIC KEY-----
             ...
             -----END PUBLIC KEY-----
   ```

4. Once every server and agent is configured, set `grants.required: true` on both. The server then refuses to route agent work when no live agent was found, when the agent has no pinned key, or when it has no signing key. Until then, missing grants and attestations are logged and allowed; a grant or attestation that is present but wrong is always refused. An agent with `trusted_keys` set always requires a grant.

Roll out in that order (server key, then devices, then `required`), so no device starts requiring grants before the server issues them.

## Security Notes

The current generated `device_id` is enough for routing and local development, but it is not yet a cryptographically enrolled device identity. Signed grants and device attestations (above) add a server-to-device and device-to-server check on top of it; the device key is enrolled by an operator, not yet by an automated proof-of-possession flow.

The macOS privilege broker improves local trust boundaries, but it does not replace future enrolled device identity.

Future work is expected to add stronger enrolled device identity and a more formal device control plane.

## Related Docs

- [Local Sudo Usage](/api/agent/local-sudo.html)
- [Workflow Tasks](/configuration/workflows/tasks.html)
- [Configuration](/configuration/)
- repo developer guide: `DEVELOPMENT.md`
