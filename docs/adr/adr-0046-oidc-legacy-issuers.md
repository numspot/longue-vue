---
title: "ADR-0046: OIDC legacy issuers — re-key identities at startup"
status: "Accepted"
date: "2026-12-29"
authors: "Steve ALBERT"
tags: ["architecture", "decision", "auth", "oidc"]
supersedes: ""
superseded_by: ""
---

# ADR-0046: OIDC legacy issuers — re-key identities at startup

## Status

Proposed | **Accepted** | Rejected | Superseded | Deprecated

- **Date:** 2026-12-29
- **Supersedes:** none
- **Superseded by:** none

## Context

OIDC users are resolved by the `(issuer, subject)` pair stored in
`user_identities` (ADR-0007). When `LONGUE_VUE_OIDC_ISSUER` changes -- new
hostname, new realm, a port dropped from the URL -- every stored identity
still carries the previous issuer. At the next login the lookup misses, a
new shadow user is created with the `viewer` role, and its username gets a
random suffix because the original one is taken. Users lose their role and
the link to the API tokens they created, one by one as they log in, and
nothing in the logs or the UI says why. The only fix was manual SQL (issue
#30).

Most issuer changes keep the same directory behind a new URL, so the `sub`
claim is unchanged and the existing account is the right one.

## Decision

The operator declares the previous issuers in
`LONGUE_VUE_OIDC_LEGACY_ISSUERS` (comma-separated, empty by default; Helm
`oidc.legacyIssuers`). The declaration is a statement that the configured
issuer serves the same `sub` for the same person.

At startup, after migrations and after the OIDC provider has been resolved,
longue-vue:

1. moves every identity stored under a declared legacy issuer to the
   configured issuer, in one transaction, matching on `subject` only and
   comparing issuer strings exactly;
2. writes one `auth.oidc_identity_rekeyed` audit event per moved identity
   (`source=system`), best effort like `auth.admin_rescue`;
3. logs a warning for every other issuer that still holds identities, with
   the exact issuer string and the number of identities.

An identity whose subject already exists under the configured issuer is
left alone and reported: it marks a duplicate account that an operator has
to clean up. Legacy issuers are processed in declared order, so when two of
them hold the same subject the first one wins. A database error during the
re-key aborts startup, like a failed migration. With nothing declared, only
the warning is new.

The login path is unchanged.

Rejected:

- **Re-key at login**, on a `(issuer, sub)` miss. It changes the login
  path, needs explicit handling of disabled accounts and of concurrent
  first logins, and leaves a legacy row forever for users who never return.
- **An admin command or endpoint** that rewrites the issuer in bulk. It
  needs an explicit action at migration time, which is easy to forget.
- **Automatic detection**, treating any stored issuer other than the
  configured one as legacy. Only the operator knows whether the new issuer
  preserved subject identifiers; when it did not, re-keying attaches
  accounts to the wrong people.
- **Matching on email or username.** Those claims can be reassigned or
  unverified, which opens an account takeover path.

## Consequences

- An issuer change that is declared in the same deployment is invisible to
  users: same account, role, sessions and API tokens.
- Disabled accounts are re-keyed like any other and stay disabled.
- A wrong declaration rewrites every matching identity at once. It is
  undone by swapping the two values and restarting.
- Resolving the provider before the re-key means a mistyped or unreachable
  new issuer fails startup before any identity is rewritten.
- The warning makes a forgotten declaration visible, but only after the
  restart: users who log in before the legacy issuer is declared still get
  a duplicate account, which is reported and left for manual cleanup.
- Replicas must move to the new configuration together. A replica still on
  the previous issuer creates duplicates for the users it serves.
- No schema change, no API or UI surface.
