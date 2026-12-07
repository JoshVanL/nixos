# Security checklist

Walk every item against the change. For each, either name where the change
is exposed, or move on. A candidate needs an attacker, what they control,
and what they gain. "This could be unsafe" is not a candidate.

Start by drawing the trust boundary: which inputs in this change come from
outside (a request, a header, a file, an environment variable, a message
from another service or tenant, a config a less-trusted party writes), and
which code runs with more privilege than the party that supplied them.

## Access

- A new endpoint, RPC, handler, subscription or admin path: is it
  authenticated, and is the caller authorized for the specific resource,
  not just logged in?
- An existing check moved, weakened, or skipped on a new code path (a fast
  path, a retry path, an internal variant of a public call).
- Identity taken from something the caller controls (a header, a field in
  the body) when a verified identity is available.
- Tenant, namespace and app isolation: can one tenant name, list, read or
  affect another's resources through the new path? Is the namespace or app
  ID checked, or only used as a key?
- Access control lists and policies: default allow where it should be
  default deny; a pattern that matches more than intended.

## Input

- Validated where it enters: length, range, charset, format. A limit that
  is checked after the allocation it should prevent.
- Injection: shell (`exec` with a string, an argument that begins with
  `-`), SQL and query languages, path traversal (`..`, absolute paths,
  symlinks), URL and host (SSRF, a redirect followed to an internal
  address), template and format strings, header and log injection (CR/LF),
  regular expressions built from input.
- Deserialization of untrusted data into types with side effects; unknown
  fields silently accepted where they should be rejected.
- Archive and file handling: zip-slip, unbounded decompression, following
  links.

## Secrets and data

- Secrets, tokens, keys or personal data written to logs, errors, metrics
  labels, traces, events, or returned to the caller.
- Secrets in the diff itself, in tests, examples or defaults.
- Error messages that reveal internals an outside caller should not see.
- Data kept longer or shared wider than before; a cache keyed without the
  tenant.

## Cryptography and transport

- A weak or home-made algorithm; a hard-coded key, IV or salt; nonce reuse;
  a random value not from a cryptographic source.
- Secrets or MACs compared with a non-constant-time comparison.
- Certificate or hostname verification turned off (`InsecureSkipVerify`),
  including "only in tests" code that can run in production.
- TLS or mTLS made optional, downgraded, or bypassed on a new connection;
  a minimum version or cipher list loosened.
- Signature or token checked after it is used; expiry, audience or issuer
  not checked; an algorithm taken from the token itself.

## Availability

- Unbounded reads (`io.ReadAll` on a request), allocations sized by the
  caller, unbounded queues, maps or caches that only grow.
- A goroutine, connection, file or lock per request with no limit.
- Missing or zero timeouts on outbound calls; retries with no bound or
  backoff; a retry storm.
- Work an unauthenticated caller can trigger that is much more expensive
  than the request (regex backtracking, large fan-out, a full scan).
- A panic reachable from input, in a place with no recovery.

## Races with a security consequence

- Check-then-use: a permission, path or state checked and then acted on
  after it could have changed.
- A security decision cached past the change that should revoke it.

## Supply chain and CI

- New or upgraded dependencies: who publishes them, is the version pinned,
  does `go.mod` gain a `replace` to a fork, is a checksum file updated to
  match?
- CI workflow changes: `pull_request_target` with a checkout of the PR
  head, secrets exposed to untrusted code, actions pinned by tag instead of
  commit, widened `permissions`, a script that interpolates PR-controlled
  text into a shell.
- Build scripts, Dockerfiles and generators that fetch and run remote code.
- Container and deployment changes: runs as root, added capabilities, host
  mounts, a widened network policy.

## Defaults and configuration

- A new option whose default is the insecure setting.
- A debug or test switch reachable in production.
- A feature that fails open when its dependency (a policy engine, an
  identity service) is unavailable.
