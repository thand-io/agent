---
layout: default
title: Fleet Management (OpAMP)
parent: Configuration
nav_order: 3
description: "Manage local agents from the Thand server over OpAMP"
---

# Fleet Management (OpAMP)
{: .no_toc }

Let the Thand server see and manage every local agent over [OpAMP](https://opentelemetry.io/docs/specs/opamp/), the OpenTelemetry Open Agent Management Protocol.
{: .fs-6 .fw-300 }

**Status: prototype.** The fleet registry is in memory, so it is per server replica and is lost on restart.
{: .warning }

## Table of Contents
{: .no_toc .text-delta }

1. TOC
{:toc}

---

## What it does

| | |
|---|---|
| **Enrolment** | An agent connects with its login session. The server ties the agent instance to that user. |
| **Health and version** | Agents report their version, host and OS, login-session state, and whether they meet the fleet's minimum version. |
| **Remote policy** | The server pushes a small, typed policy (log level, minimum version) to every agent. |
| **Fleet view** | `GET /api/v1/fleet/agents` lists your own agents. Users listed in `opamp.admins` see the whole fleet. |

OpAMP doesn't carry elevation requests, approvals or provider definitions. Those stay on the Thand API and Temporal.

The agent connects out to the server over WebSocket (or HTTP polling), so it works behind NAT without opening ports.

## Security model

- **Pinned server.** The agent connects only to `opamp.endpoint`, or to the login server in its local config file. Nothing in a session or from the server can change it: redirects and OpAMP connection-settings offers are refused. Plain `ws://` is refused except to a loopback host with `allow_insecure_localhost`.
- **Signed messages.** Every message the server sends is signed (OpAMP Message Attestation). The agent checks the signature against a root it holds locally. The signing root can't be a TLS CA, so a mis-issued TLS certificate or a hijacked DNS name isn't enough to push config to agents.
- **Typed policy, no interpolation.** The agent accepts only `thand-agent-policy.json`, decoded strictly into the fields below. Unknown fields and `${...}` values are rejected. The policy is never interpolated, so it can't read the laptop's environment variables.
- **Per-user scoping.** The OpAMP endpoint needs a valid session. An agent instance belongs to the first user who enrols it; another user's session can't report for it.

## Server configuration

```yaml
opamp:
  enabled: true
  signing_key_file: "/etc/thand/opamp/signing.key"
  signing_chain_file: "/etc/thand/opamp/signing-chain.pem"
  admins:
    - "security@example.com"
  policy:
    log_level: "info"         # trace, debug, info, warn, error
    minimum_version: "1.4.0"  # older agents report "update required"
```

The server refuses to start when OpAMP is enabled without a signing key.

### Creating the signing keys

Keep the root key offline. The signing leaf is short-lived; issue a new one before it expires.

```bash
# Signing root (not a TLS CA: no serverAuth usage)
openssl req -x509 -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 3650 \
  -subj "/CN=Thand fleet signing root" -keyout root.key -out root.pem \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,keyCertSign,cRLSign"

# Signing leaf: codeSigning usage, and the server's hostname as a SAN
openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
  -subj "/CN=Thand fleet signer" -keyout signing.key -out signing.csr
printf "basicConstraints=CA:FALSE\nkeyUsage=critical,digitalSignature\nextendedKeyUsage=codeSigning\nsubjectAltName=DNS:thand.example.com\n" > leaf.ext
openssl x509 -req -in signing.csr -CA root.pem -CAkey root.key -CAcreateserial \
  -days 30 -extfile leaf.ext -out signing-chain.pem
```

Give `signing.key` and `signing-chain.pem` to the server, and `root.pem` to every agent.

## Agent configuration

```yaml
opamp:
  enabled: true
  trust_anchor_file: "/etc/thand/opamp-root.pem"
  # endpoint: "wss://thand.example.com/api/v1/opamp"  # default: derived from login.endpoint
```

`trust_on_first_use: true` stores the root the server offers on the first connection instead. It's weaker, because that first connection is trusted blindly; prefer distributing `root.pem` with your device management.

If the agent's OpAMP setup is wrong (no trust anchor, insecure endpoint), the agent logs the error and keeps running without fleet management.

## Fleet API

```bash
curl -H "Authorization: Bearer $THAND_TOKEN" https://thand.example.com/api/v1/fleet/agents
```

```json
{
  "scope": "own",
  "agents": [{
    "instance_uid": "0193f4a0-…",
    "owner": "alice@example.com",
    "connected": true,
    "transport": "websocket",
    "identifying": {"service.name": "thand-agent", "service.version": "v1.3.0"},
    "attributes": {"host.name": "alice-mbp", "os.type": "darwin"},
    "healthy": false,
    "health_status": "update required",
    "components": {"login_session": "active (google)"},
    "policy_status": "APPLIED",
    "attested": true
  }]
}
```

## Limitations

- The registry is in memory. Run one replica, or back it with a shared store before scaling out.
- No package updates over OpAMP yet. Signed agent updates would fit here, but need their own signing and rollback design.
- An agent's instance ID is derived from the machine ID, so two users on one machine share it; the second user is refused.
