# Fixed project MCP slots

An operator can delegate availability of a curated MCP surface to a local
project supervisor. This pilot uses preallocated project IDs, HTTPS loopback
ports, and pinned upstream server keys. Regate owns admission and the lease.
The supervisor owns the process and the persistent graph.

## Operator configuration

Put the slot in the operator's HCL, for example in Fleet's deployment-owned
`--static-config` fragment. Repeat the blocks for each pilot project with
its own port, key, and credentials.

```hcl
upstream "graph_alpha" {
  url             = "https://127.0.0.1:13018/mcp"
  tls_spki_sha256 = "0000000000000000000000000000000000000000000000000000000000000000"
  auth_env        = "ONTO_ALPHA_UPSTREAM_TOKEN"
}

surface "alpha" {
  path                = "/mcp/onto/alpha"
  registrar_token_env = "ONTO_ALPHA_REGISTRAR_TOKEN"
  auth                = "bearer"
  bearer_token_env    = "ONTO_ALPHA_CLIENT_TOKEN"

  tool "query_graph" {
    source    = "graph_alpha.query_graph"
    read_only = true
  }

  tool "update_graph" {
    source = "graph_alpha.update_graph"
  }
}
```

Replace the illustrative digest with the lowercase SHA-256 hash of the DER
SubjectPublicKeyInfo from the project's TLS certificate. For a PEM certificate,
the digest can be derived with:

```sh
openssl x509 -in upstream.crt -pubkey -noout |
  openssl pkey -pubin -outform DER |
  sha256sum
```

Provision independent secrets outside HCL. Client and registrar bearer values
must each be 64 lowercase hex characters. The upstream uses a separate bearer.
Regate checks proof of possession of the pinned key and the certificate's
validity interval during the TLS handshake. The pin is the trust anchor and
permits self-signed certificates. A listener on the same port with a different
key receives no HTTP request. Keep the upstream key with the same persistent
graph across restarts. Never reassign a slot's upstream URL to a different
graph. Regate continues to bind the journal and reconciliation to
`upstream.URL`.

For OAuth MCP clients, replace both `auth` and `bearer_token_env` with an
operator-configured `oauth` provider and include `onto:alpha` in
`required_scopes`. This uses Regate's existing external-issuer verification
and protected-resource metadata. The registrar still has its own static
per-project credential. The client ingress can forward the entire
`/mcp/onto/` prefix and, for OAuth, `/.well-known/oauth-protected-resource/mcp/onto/`.
Forward the client's Authorization header. Keep the registrar path on the
private listener or private ingress route used by the supervisor.

Project slots expose synchronous, curated direct tools on one upstream.
Full upstream publication, capability auto-discovery, background MCP tasks,
and changing the physical target under the same slot are outside this pilot.

## Supervisor protocol

Use `/registrar/v1/projects/<project-id>` with the project's registrar bearer.
The registrar can manage only the slot configured for its credential.
The request body for PUT, POST and DELETE has exactly two fields:

```json
{"generation": 0, "instance": "89d32b1d6bac4af2a6affcc123aaa987"}
```

Generate a fresh random 16-byte instance ID for each supervised process
invocation. It is a fencing identifier, independent of the credential.

| Method | Semantics |
| --- | --- |
| GET | Read the current generation and availability. A new slot returns generation 0. |
| PUT | Acquire an inactive slot after the process opens the expected graph and becomes ready. Supply the generation from GET. Success advances it by one. An identical acquire replay while the lease is live returns the same lease and deadline. |
| POST | Renew a live lease using the acquired generation and the same instance ID. |
| DELETE | Release the acquired generation using the same instance ID. |

A successful response includes `generation` and `active`. An active response
also includes `expires_at`. Leases last 30 seconds from acquisition or renewal.
Renew before expiry, for example every 10 seconds, while the expected process
is healthy. A supervisor that stops or loses its process stops renewing.
Generation or configuration conflicts return HTTP 409. An older invocation
cannot renew or release a newer generation. Only the supervisor of a verified
live process should acquire again after a conflict.

Lease state survives a routine Regate restart. HCL activation and rollback
invalidate prior leases and require reacquisition. Acknowledging a restored
backup also invalidates live leases. An authorized MCP request made without
a live lease receives HTTP 503. Requests already admitted may finish. Lease
expiry or release does not change the graph or repeat a tool call.

## Fleet integration status

The snapshot-pinned Open Ontologies 2.1.0 `serve-http` CLI exposes a bearer
and persistent storage, but its current HTTP listener has no TLS option.
The Regate integration test uses two TLS MCP fixtures with independent
persisted state and a fixed-port restart. A deployed Fleet pilot needs native
TLS in Open Ontologies or a trusted TLS adapter with an isolated connection to
the graph process. It also needs the Fleet supervisor to implement the
protocol above and the nginx prefix to forward the client request.
