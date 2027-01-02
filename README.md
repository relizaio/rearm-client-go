# rearm-client-go

Go client for the [ReARM](https://rearmhq.com) GraphQL API, shared by the
[ReARM CLI](https://github.com/relizaio/rearm-cli) and the
[Terraform provider](https://github.com/relizaio/terraform-provider-rearm).

- Typed operations are generated from the ReARM schema with
  [genqlient](https://github.com/Khan/genqlient) (`generated.go`); a schema change is a
  compile error in every consumer rather than a runtime surprise.
- Authentication is API-key only (`Authorization: Basic base64(id:secret)`), the same
  credentials the CLI uses. Browser sessions are out of scope.
- Talks to the programmatic endpoint `/api/programmatic/graphql` (stateless, no CSRF). On
  an older server without it the client falls back to `/graphql` and performs the CSRF
  session handshake that endpoint requires; `WithLegacyEndpoint()` forces that mode.
- `catalog/` works with declarative spec files (`kind: CATALOG`, `BRANCHES`, `BOARD`,
  `ROLE_PRESETS`): load, apply (with dry run), export, render YAML, print change sets.

```go
c, err := rearm.New("https://app.rearmhq.com", os.Getenv("REARM_APIKEYID"), os.Getenv("REARM_APIKEY"))
spec, err := catalog.Load("branches/platform.yaml")
res, err := catalog.Apply(ctx, c, spec, true /* dry run */, &catalog.Source{Repo: "acme/config", Path: "branches/platform.yaml", Commit: sha})
fmt.Print(catalog.Format(res))
```

## Spec files

```yaml
kind: CATALOG
version: 1
authoritative: false        # true = this file owns every component of the org (prune per org setting)
components:
  - name: payments-api
    type: COMPONENT
    versionSchema: semver
    featureBranchVersioning: Branch.Micro
    vcsUri: https://github.com/acme/payments-api
```

```yaml
kind: BRANCHES
version: 1
component: acme-platform     # a product: its branches are feature sets
branches:
  - name: stable
    type: FEATURE
    autoIntegrate: ENABLED
    dependencies:
      - { component: payments-api, branch: main }
    dependencyPatterns:
      - { pattern: "^acme-.*", targetBranchName: main, fallbackToBase: ENABLED }
```

A field left out of a spec is not managed by that file and keeps its value in ReARM.
Rows absent from an authoritative spec follow the organization's declarative prune
setting (`LEAVE` reports them, `ARCHIVE` archives them); the setting lives on the
organization on purpose, a file cannot widen its own blast radius.

A task board and an organization's role presets are files too:

```yaml
kind: BOARD
version: 1
name: platform
target: platform-api
coordinatorPromptFile: prompts/coordinator.md   # inlined by Load
settings:
  budgetMicros: null          # null clears; a field left out is untouched
  cycleCap: 6
roles:
  - name: designer
    promptFile: prompts/designer.md             # inlined by Load
  - file: roles/coder.yaml                      # the whole role, inlined by Load
```

```yaml
kind: ROLE_PRESETS
version: 1
authoritative: true           # presets the file does not list are deactivated
presets:
  - name: coordinator-board-truth
    promptFile: presets/coordinator.md
```

These two stay the maps they were read into (`BoardFile.Spec`, `RolePresetsFile.Spec`) and go
to the server as such, because a field set to `null` clears it and a field left out does not --
a typed struct would lose the difference. `Load` inlines `file:`, `promptFile:` and
`coordinatorPromptFile:` relative to the spec's directory and refuses a path that leaves it;
`References` lists what is left to inline, for callers that cannot read files. A role the file
does not list is deactivated, never deleted; a change that strands tasks carries `Warnings`.
`ExportBoard(name)` and `ExportRolePresets()` return files that apply back unchanged.

## Regenerating

```
curl -fsS "$REARM_URI/api/programmatic/schema" -o schema/programmatic.graphqls
go run github.com/Khan/genqlient
```

`schema/programmatic.graphqls` is the programmatic API contract as served by a ReARM
server at `GET /api/programmatic/schema` (only the API-key operations and the types they
reach). Refresh it whole from a server running the version you target, then regenerate;
do not hand-edit it. A copy spliced by hand drifts: fields the server added go missing, and
typed callers cannot reach them. Operations live in `operations/*.graphql`.

As checked in, the copy is a whole bundle. A refresh can bring input fields that older servers
do not declare (`ArtifactInput.fileCompression`, `CreateComponentInput.kind` and
`ReleaseInputProg.displayedVersion` so far): a typed caller would send such a field as null and a
server without it refuses the request, so give each `omitempty` with a `for` directive in every
operation that reaches its input type, and change the tests that pin the copy. Put an operation's
first variable on its own line when it carries such a directive: genqlient reads a directive on the
line before a variable as one for that variable, and refuses `for` there.

Without a running server, the same bundle can be dumped offline from a rearm-saas checkout (the
`buildBundle` that `/api/programmatic/schema` serves), then regenerated as above:

```
cd backend && mvn -o test -Dtest=DumpProgrammaticSchemaTest -DdumpTo=/path/to/rearm-client-go/schema/programmatic.graphqls
```

Name the rearm-saas commit in the commit message, and check the diff removes no type, field,
argument or enum value.

## The full programmatic surface

`operations/cli.graphql` carries every operation the ReARM CLI sends (releases, artifacts, agent
sessions, instances, feature sets, pull requests, SBOM probing, versioning, signing keys); the
generator turns them into typed functions and `*_Operation` constants. Two ways to call:

```go
// typed: normalised result structs
resp, err := rearm.GetLatestReleaseProgrammatic(ctx, client, rearm.GetLatestReleaseInput{...})

// raw: the server's `data` member exactly as produced (what the CLI prints)
data, err := rearm.Raw(ctx, client, "GetLatestReleaseProgrammatic", rearm.GetLatestReleaseProgrammatic_Operation, vars)
```

Errors from the server come back as `rearm.GraphQLErrors`; a missing entity is `catalog.IsNotFound`.
An HTTP error status without GraphQL errors (an ingress page, a JSON body such as the backend's 413)
is a `*rearm.StatusError` (match it with `errors.As`): its `StatusCode`, the start of a non-JSON
`Body`, `RequestBytes`, the size of the request body that was sent, and `RetryAfter`, the delay of a
`Retry-After` header given in seconds (0 when absent or an HTTP-date).

`DeliverableDownloadSecrets` selects `registryHost`, the registry host the server names for the
credentials it answers. A server that does not have the field refuses the whole operation;
`DeliverableDownloadSecretsWithoutHost` is the same operation without it, for such servers.

### One second try

A brief server fault (status 500, 502, 503 or 504) gets one second try, 1 to 2 seconds later,
when the request can safely be sent twice: the token requests, GraphQL queries, and artifact
downloads that have not started. The refresh of a browser-login session gets it only after a 500
or 503, because after a 502 or 504 the server may still be working on the first refresh. A
mutation or an upload is not sent again after such a status, because the status does not show
that it did not run; the token request that follows a `401` to one of them has no second try
either. When the client made a second try for any of its calls while a mutation or an upload was
under way, and the server refuses that one with a `401`, the client renews its token for the
next call but does not send this one again; the error says `(not sent again after a server
fault)`. The client waits as long as `Retry-After` says, plus up to 1 second; when it says more
than 5 seconds, there is no second try. One call makes at most one such second try, and the
context and the client timeout cover both. The error then ends its status with `(tried twice)`,
and comes that much later, plus the time of the second answer. A call that waited a second or
longer for its turn to get a token asks for it once, so the waits of parallel calls do not add
up. A 429 and a failed connection are not retried. `WithoutRetry()` switches the second try off,
for a caller that repeats failed calls itself. `PollDeviceLogin` takes no options and always has
it; there each try has the timeout of the HTTP client it was given.

Some servers answer a fault of their own with `401`, although a mutation may have run. After a
`401` the client renews its token and sends the request once more, so on such a server a
mutation can take effect twice. That has always been so. A second try of the same client that
ends while the mutation is under way does not add to it (see above). One that was over before
the mutation began can, and so can one of another process that shares the token or session
store: it gets the mutation to a point where the client would have stopped at a fault before.

### Redirects

A redirect is followed within one origin: the scheme, the host and the port of the address the
client was built with. It is also followed from `http` to `https` on the same host when both use
their default ports. Redirects to another origin are refused, for calls and for downloads. The call
fails with a `*rearm.RedirectError` (match it with `errors.As`) that names both origins, for example
`rearm: https://rearm.example.com redirects to https://rearm.example.net, and this redirect is not
followed; check the configured ReARM address`. Build the client with the address the server itself
uses, written the same way: an international host name in Unicode and its `xn--` form are two hosts
here. When that address is an `https` one, configure `https`: a client built with an `http` address
starts its requests there, also when only some of its paths redirect to `https`.

A client's token requests, its CSRF request and `Revoke` follow no redirect, also not the one to
`https`. So when the whole address redirects to `https` or to another origin, these requests fail, and
the error names the new address. Most clients make a token or CSRF request before their first call and
fail there. A client built with `WithoutTokenExchange`, and one that already holds an access token, make
none until a call is refused or the token has to be renewed. Until then their calls follow the redirect
to `https` by the rule above, and each call starts at the `http` address again. The device login
(`StartDeviceLogin`, `PollDeviceLogin`) follows the rule above.

A `301`, `302` or `303` turns a `POST` into a `GET` without a body, as `net/http` always does, so only a
`307` or `308` works for a GraphQL request and for the device login.

`WithHTTPClient` takes the `Timeout` and the `Transport` of your client, not its `CheckRedirect`. A
`Transport` that follows redirects itself is not under this rule.

### Import summaries

The summary of an uploaded VEX or SAFETY_CONTEXT artifact has different fields on different server
generations, and selecting a field a server lacks fails the whole upload. So the import operation is
built in Go per server (`import_summary.go`) instead of living in `operations/*.graphql`:
`ProbeImportSummary` sends `ImportSummaryProbe_Operation`, an introspection of one type per request
(no file): `ImportSummary` first, then `VexImportSummary` only when the first is absent or lacks a
required field. One `__type` per request is needed because servers keep graphql-java's good-faith
introspection limit, which refuses a request that selects `__type` or `__Type.fields` more than once.
`ParseImportSummaryType` turns one answer into an `ImportSupport` (the artifact field to read and the
subset of `ImportSummaryFields` it serves; a type without all of `ImportSummaryRequired` is not used,
and a type the server does not have reads as not supported). Every error is returned, except an
answer whose errors are all classified `IntrospectionDisabled`, which reads as not supported; a probe
answer of the wrong shape is an error matching `ErrImportProbeMalformed`.
`GraphQLError.Classification()` returns an error's `extensions.classification` as an
`ErrorClassification`, to compare with `ClassificationBadFaithIntrospection`,
`ClassificationIntrospectionDisabled` or `ClassificationValidationError`.
`AddArtifactWithImportsOperation(ImportSelection{Support: s, Deliverables: d})` builds the
`addArtifactProgrammatic` mutation that also reads each stored artifact's type, display identifier,
tags and summary on the release and, with `Deliverables`, on its inbound and outbound deliverables.
It takes the same variables as `AddArtifactProgrammatic_Operation` and never selects source code
entries, whose import result the server does not return.

### Files

Mutations whose variables carry files (artifacts on releases, deliverables, source code entries or
agent sessions) go through the GraphQL multipart form:

```go
data, err := rearm.UploadMultipart(ctx, client, "AddArtifactProgrammatic", rearm.AddArtifactProgrammatic_Operation,
    vars, []rearm.FilePart{{Filename: "bom.json", Content: f, VariablePath: "variables.artifactInput.file"}})
```

`rearm.DownloadArtifact` streams an artifact's bytes (processed or raw, by version).

#### Compressed uploads

`UploadMultipart` sends a large text file as one gzip stream inside its part, and the server
unpacks it before anything reads it, so the stored file and its digests are those of the original.
A file goes compressed when all of these hold:

- it is bound to the `file` of an object of the variables (a path ending in `.file`), and no other
  file of the request is bound to that object;
- the last extension of its name, in any case, is one of `csv htm html json jsonl log md ndjson
  rdf sarif spdx svg tsv txt xml yaml yml` (`bom.cdx.json` is `json`; `sbom.json.gz` and a name
  without an extension go as they are);
- its `Content` is an `io.ReadSeeker` and holds at least `rearm.UploadCompressionThreshold`
  (102,400) bytes;
- the server supports it: the client reads the public schema (`GET /api/programmatic/schema`,
  no credential) once per `Client`, when the first such file comes, and looks for
  `ArtifactInput.fileCompression`; any other answer means the files go as they are;
- the gzip stream is smaller than the file.

Such a file's object gets `"fileCompression":"GZIP"` in the variables; a request without a
compressed file is built exactly as before. If a server answers the marker with a validation error
naming the field (an older server behind a newer schema), the request is sent once more with every
file as it is, and that client stops compressing. The server applies its upload limit to the
unpacked size too; its refusals are `*rearm.StatusError` values whose `Code` and `Message` carry
the JSON body (`UNPACKED_SIZE_LIMIT`, `INVALID_GZIP`, `MISPLACED_MARKER`, `CALLER_NOT_VERIFIED`).

```go
client, err := rearm.New(url, keyID, key,
    rearm.WithoutUploadCompression(), // send every file as it is, and never read the schema
    rearm.WithUploadObserver(func(r rearm.UploadReport) {
        for _, f := range r.Files { // called before each request is sent
            log.Printf("%s: %d -> %d bytes (%s)", f.Filename, f.OriginalBytes, f.SentBytes, f.Outcome)
        }
    }))
```

## Browser-login sessions

`rearm login` (the CLI) approves a device-authorization request in the browser and keeps a
refresh token, never a key secret. Any Go program can act as that session:

```go
c, err := rearm.NewWithSession(url, refreshToken, cached, func(t rearm.SessionTokens) { save(t) })
```

The client trades the refresh token for one-hour access tokens on demand and hands every new
token set to the callback; the server slides the session 30 days per refresh, capped at 90 days
after approval. The server rotates the refresh token on every refresh: when `SessionTokens.RefreshToken`
is set, persist it before anything else, because the token you logged in with is retired (a short
grace window covers a crash between receiving and persisting; reuse after it revokes the session).
A refused refresh surfaces as `*rearm.SessionError` (unwrap with `errors.As`): log in again.
`c.Revoke(ctx)` ends the session.

The server binds every access token to the session's *current* refresh token, so when several
processes share one login, a refresh by one of them kills the access tokens the others hold. Give
such clients a shared store with `rearm.WithSessionStore(store)`: a `rearm.SessionStore` has `Lock`
(a cross-process lock), `Load` (the stored set, `RefreshToken` included, or `rearm.ErrNoSession`)
and `Save` (the whole set). The client renews only while holding the lock: it re-reads the store,
adopts a newer set another process saved instead of refreshing, and saves a rotated token before it
releases the lock, so a process presents a retired refresh token only when it repeats a refresh whose
answer was lost or could not be stored, which the server accepts inside its grace window. A 401 on a
session request is renewed the same way and retried once, except a mutation or an upload when the
client made a second try in the meantime (see above). `rearm.LockWait` (30 s) bounds the wait for
the lock; the `persist` callback is still called after each renewal. Package `sessiontest` is a fake
server with the real rotation, grace and reuse semantics, plus an in-memory store, for testing such
callers.

A key client (`rearm.New`) can likewise keep its one-hour access token across processes with
`rearm.WithTokenStore(store)`: a `rearm.TokenStore` has the same `Lock`, `Load` and `Save` over the
key's token (`AccessToken`, `AccessTokenExpiry`; `rearm.ErrNoToken` when there is none), the client
adopts a stored token until a minute before its expiry instead of exchanging the key, saves the token
it exchanged, and a store that fails never fails a request; `sessiontest.MemoryTokenStore` is the
in-memory one for tests.

The interactive flow itself is two calls, `rearm.StartDeviceLogin` and `rearm.PollDeviceLogin`;
printing the code, opening the browser and the polling loop belong to the caller.

### Identity tokens (GitHub Actions, no secret)

A CI job can authenticate with the identity token its platform issues to it, when a ReARM
organization holds a trust rule for that repository (Programmatic Access, Federated Identities).
Nothing is stored anywhere:

```go
c, err := rearm.NewWithAssertion(url, orgUUID, rearm.GitHubActionsAssertion(url, nil))
```

The job needs `permissions: id-token: write`. The client fetches a fresh identity token for every
exchange (they live for minutes) and trades it at the token endpoint for the usual one-hour access
token; `c.Identity()` tells which key and repository it acts as. `orgUUID` is only needed when
several organizations trust the same identity, pass `""` otherwise. A refused exchange surfaces as
`*rearm.AssertionError`. Any other issuer plugs in as an `AssertionSource` returning its token.

