# sdk-go

Official Go SDK for [Kaizen AI Systems](https://www.kaizenaisystems.com).

## Installation

```bash
go get github.com/kaizen-ai-systems/sdk-go@latest
```

The Go SDK is distributed as source under the MIT license from the public
[`kaizen-ai-systems/sdk-go`](https://github.com/kaizen-ai-systems/sdk-go)
repository. Go modules fetch the tagged release directly, so no separate
package registry is involved.

To build against a local checkout instead (for example, to use methods that
have not reached a tagged public release yet), point your module at it:

```bash
go mod edit -replace github.com/kaizen-ai-systems/sdk-go=/path/to/sdk-go
```

## Examples

[Setup and run instructions](examples/README.md) cover API keys, expected output and optional writes.
For database examples, use an internet-reachable, read-only PostgreSQL or MySQL connection such as Neon, Supabase or RDS. Hosted Kaizen rejects `localhost` and `127.0.0.1`.

- [Seeded customers](examples/seeded-customers/main.go) checks two CSV exports for an exact match.
- [Verified report](examples/verified-report-alert/main.go) saves and runs SQL, with an optional alert dry run.
- [SQL quickstart](examples/quickstart/main.go) generates SQL without executing it.

## Quick Start

```go
package main

import (
    "context"
    "fmt"

    kaizen "github.com/kaizen-ai-systems/sdk-go/kaizen"
)

func main() {
    client := kaizen.NewClient(&kaizen.ClientConfig{APIKey: "your-api-key"})

    query, err := client.Akuma.Query(context.Background(), &kaizen.AkumaQueryRequest{
        Dialect:  kaizen.DialectPostgres,
        Prompt:   "Top 10 customers by MRR last month",
        Mode:     kaizen.ModeSQLAndResults,
        SourceID: "src_123", // sql-and-results executes on a connected source
    })
    if err != nil {
        panic(err)
    }

    fmt.Println(query.SQL)
}
```

## Akuma (NL->SQL)

Persisted source APIs (`SetSchema`, `ListSources`, `CreateSource`, `SyncSource`, `DeleteSource`) require a dashboard-created DB-backed API key. Demo keys remain schema-less.

```go
resp, err := client.Akuma.Query(ctx, &kaizen.AkumaQueryRequest{
    Dialect:  kaizen.DialectPostgres,
    Prompt:   "Show revenue by month for 2025",
    Mode:     kaizen.ModeSQLAndResults,
    SourceID: "src_123", // sql-and-results executes on a connected source
    Guardrails: &kaizen.Guardrails{
        ReadOnly:    true,
        AllowTables: []string{"orders", "customers"},
        MaxRows:     1000,
    },
})
if err != nil {
    panic(err)
}
fmt.Println(resp.SQL, resp.Rows)

_, err = client.Akuma.SetSchema(ctx, &kaizen.AkumaSchemaRequest{
    Name:    "Warehouse Manual Schema",
    Dialect: kaizen.DialectPostgres,
    Version: "2026-02-17",
    Tables: []kaizen.AkumaTable{
        {
            Name:        "orders",
            Description: "Customer orders",
            Columns: []kaizen.AkumaColumn{
                {Name: "id", Type: "uuid"},
                {Name: "customer_id", Type: "uuid"},
                {Name: "total_amount", Type: "numeric"},
            },
            PrimaryKey: []string{"id"},
        },
    },
})
if err != nil {
    panic(err)
}

_, err = client.Akuma.Query(ctx, &kaizen.AkumaQueryRequest{
    Dialect:  kaizen.DialectPostgres,
    Prompt:   "Show revenue by month for 2025",
    SourceID: "src_123",
})
if err != nil {
    panic(err)
}

created, err := client.Akuma.CreateSource(ctx, &kaizen.AkumaCreateSourceRequest{
    Name:             "Warehouse",
    Dialect:          kaizen.DialectPostgres,
    ConnectionString: "postgres://user:password@db.example.com:5432/app",
    TargetSchemas:    []string{"public"},
})
if err != nil {
    panic(err)
}
createdSourceID := created.SourceID // create always returns the new source's id
if createdSourceID == "" {
    panic("CreateSource returned no SourceID")
}

sources, err := client.Akuma.ListSources(ctx)
if err != nil {
    panic(err)
}
for _, source := range sources.Sources {
    fmt.Println(source.ID, source.Name, source.Status)
}
if _, err := client.Akuma.SyncSource(ctx, createdSourceID); err != nil {
    panic(err)
}

// Delete only the source you created, by its returned ID. Deleting a source
// also removes its confirmed meanings, so never delete by list position.
if _, err := client.Akuma.DeleteSource(ctx, createdSourceID); err != nil {
    panic(err)
}
```

`Query` calls the legacy `POST /v1/akuma/query` endpoint. Use
`QueryInteractive` (`POST /v1/akuma/queries/interactive`) for clarifications,
provenance and Kai confirmed meanings, and branch on `Status`: `completed`,
`needs_clarification` (answer with `ConsumeClarification`), `rejected`, or
`abstained`. Treat any other status as not completed.
A tenant token answers a clarification in another way, described below under
"Clarifications".

### Tenant scoping and unanswered questions

Use a database-backed owner key on your backend with tenant scoping enabled.
This example assumes a PostgreSQL source with a text `org_id` column. Connected
and manual PostgreSQL sources support policies, and so do manual MySQL sources,
which also cover MariaDB. A connected MySQL source does not. Set the policy
once. Replacing or deleting it invalidates outstanding tokens. Mint a token for
the authenticated organization when starting its session.

```go
sourceID := "your-source-uuid"
column, kind, tenant := "org_id", "text", "org_a"
_, err := client.Akuma.UpsertTenantPolicy(ctx, sourceID, &kaizen.AkumaTenantPolicyInput{
    Mode: "column_scope", TenantColumn: &column, TenantValueType: &kind,
})
if err != nil { panic(err) }

issued, err := client.Akuma.MintTenantToken(ctx, sourceID, &kaizen.AkumaTenantTokenRequest{
    TenantValue: &tenant,
})
if err != nil { panic(err) }
scope := "scoped"
report, err := client.Akuma.ListUnansweredQuestions(ctx, sourceID,
    &kaizen.AkumaListUnansweredQuestionsRequest{Scope: &scope})
if err != nil { panic(err) }
fmt.Println(issued.ExpiresAt, report.TotalUnanswered)
```

Use `GetTenantPolicy` to read the policy and `DeleteTenantPolicy` to remove it.
Pass `issued.Token` (a `kzt_v1.` token) as `KAIZEN_API_KEY` to the tenant's MCP
process. It exposes `akuma.query_interactive` and `akuma.verify_tenant_sql`.
Completed queries can include a `tenantScope` receipt. Present no answer for
`abstained`. The owner report withholds sample prompts for groups containing
tenant events.

### Tables with another tenant column

Set `TableScopes` when some tables name the tenant differently from the policy's
`TenantColumn`. Every table it names must also be in `AllowedTables`. The server must
have table scopes turned on, and the source needs schema evidence for each allowed
table: sync a connected PostgreSQL source again, or upload a schema with
`KeyEvidence: 1` and `Facts` on its tables and columns.

```go
scopes := map[string]kaizen.AkumaTableScope{"public.ledger": {TenantColumn: "owner_id"}}
policy := &kaizen.AkumaTenantPolicyInput{
    Mode: "column_scope", TenantColumn: &column, TenantValueType: &kind,
    AllowedTables: []string{"public.orders", "public.ledger"}, TableScopes: &scopes,
}
if _, err := client.Akuma.ValidateTenantPolicy(ctx, sourceID, policy); err != nil { panic(err) }
if _, err := client.Akuma.UpsertTenantPolicy(ctx, sourceID, policy); err != nil { panic(err) }
```

- `ValidateTenantPolicy` makes every check of `UpsertTenantPolicy`
  and stores nothing, so tokens stay valid. Validation errors in a policy with
  `TableScopes` return HTTP 400 with `code: tenant_policy_invalid` and a `problems`
  list, which the error keeps in `Data`. Other rejected requests, such as an
  invalid policy without `TableScopes`, unavailable table scopes or a policy that
  omits stored `TableScopes`, can return a different error or HTTP 409.
- A nil `TableScopes` leaves the member out. When the stored policy has scopes, the
  API then returns HTTP 409 with `code: tenant_policy_table_scopes_required` and
  changes nothing. Send back the input that `GetTenantPolicy` returned to keep them,
  or point to an empty map to remove them.
- `Warnings` on a policy names the tables that the present schema no longer
  supports. Queries on them are refused, and the other tables keep working.
- `Via` takes the tenant from a parent table:
  `{Via: &kaizen.AkumaViaScope{Column: "order_id", Parent: "public.orders", ParentKey: "id"}}`.
  A server that does not accept `via` refuses the policy with the problem
  `table_scope_via_unavailable`. One that accepts no table scopes refuses every
  table scope with the problem `table_scopes_unavailable`.
  While a policy has a `Via`, a query whose totals the source's keys do not prove
  returns the status `abstained` with the code `AkumaCodeJoinFanoutUnproven`.

### Safe updates, earlier versions and drafts

Pass the revision that you read, and a change that somebody else made in the meantime is
not overwritten. The API then returns HTTP 409 with `code: tenant_policy_conflict`:

```go
current, err := client.Akuma.GetTenantPolicy(ctx, sourceID)
if err != nil { panic(err) }
policy := current.AkumaTenantPolicyInput
policy.AllowedTables = append(policy.AllowedTables, "public.invoices")
_, err = client.Akuma.UpsertTenantPolicyWithOptions(ctx, sourceID, &policy,
    &kaizen.TenantPolicyUpsertOptions{ExpectedRevision: &current.PolicyRevision})
```

Point `ExpectedRevision` to 0 for a source that has no policy yet. A server without this
check returns HTTP 400. Do not send the policy again without the revision.

The next methods need a server with policy history turned on, and return HTTP 404 without it.

```go
page, err := client.Akuma.ListTenantPolicyVersions(ctx, sourceID, nil)
if err != nil { panic(err) }
live, earlier := page.Versions[0].PolicyRevision, page.Versions[1].PolicyRevision
diff, err := client.Akuma.DiffTenantPolicyVersions(ctx, sourceID, "live", fmt.Sprint(earlier))
if err != nil { panic(err) }
fmt.Println(diff.Changes)

// 0 means that the source has no reporting contract.
restored, err := client.Akuma.RestoreTenantPolicyVersion(ctx, sourceID, earlier,
    &kaizen.AkumaRestoreTenantPolicyRequest{ExpectedPolicyRevision: live})
if err != nil { panic(err) }
fmt.Println(restored.PolicyRevision, restored.Warnings)
```

- `SetTenantPolicyDraft` stores a proposed policy without changing the live one. Read its
  `Problems`, and make it live with `ActivateTenantPolicyDraft`.
- A restore and an activation save a policy with a new revision, so mint new tenant tokens.

### Try a tenant policy on your own checks

`ReplayPolicy` runs a list of SQL statements against a policy and says which ones would
verify. No SQL runs on any database, and nothing is stored. The server must have policy
replay turned on, and the client needs the source owner's key.

```go
tenant := kaizen.AkumaPolicyTestTenant{TenantValue: "org_test"}
report, err := client.Akuma.ReplayPolicy(ctx, sourceID, &kaizen.AkumaPolicyReplayRequest{
    Target:   kaizen.AkumaPolicyReplayRequestTarget{Kind: "candidate", Policy: policy},
    Baseline: "live",
    Cases: kaizen.AkumaPolicyReplayCases{Kind: "inline", Items: []kaizen.AkumaPolicyTestCaseInput{
        {
            ID: "own-orders", Tenant: tenant,
            SQL:    "SELECT o.id FROM public.orders o WHERE o.org_id = 'org_test' LIMIT 5",
            Expect: kaizen.AkumaPolicyTestExpectation{Outcome: "verified"},
        },
        {
            ID: "no-tenant-filter", Tenant: tenant,
            SQL:    "SELECT o.id FROM public.orders o LIMIT 5",
            Expect: kaizen.AkumaPolicyTestExpectation{Outcome: "not_verified"},
        },
    }},
})
if err != nil { panic(err) }
if report.Summary.State != "passed" {
    log.Fatalf("%d of %d checks failed", report.Summary.Failed, report.Summary.Total)
}
```

- A returned report does not mean that the checks passed. Only the state `passed` does.
- The target kind `live` checks the stored policy. `Baseline: "live"` compares every check
  with the stored policy. A candidate keeps the source's reporting contract unless you set
  `ReportingContract` or `WithoutReportingContract`.
- The SQL is sent to Kaizen as it is, so use a test tenant and test values.
- By default the report repeats none of your SQL, names or ids, and `Ordinal` is the
  position of a check. `Detail: "full"` returns them too.
- `EvaluatePolicyReplay` takes the dialect, the tables and the policy in the request
  instead of a source. `GetPolicyReplayEngine` says which engine runs the checks.
- The target kinds `draft` (with `DraftID`), `revision` and `restore_preview` (both with
  `PolicyRevision`) check a stored policy, when the server has policy history turned on.
- A report is not a receipt, and no runner accepts it. A check that passed does not
  authorize its SQL to run. That takes a proof from `VerifyTenantSQL`, and the hosted API
  does not support SQL verification yet.

A server with saved checks turned on can keep up to 200 of them with a source. The kind
`saved` then runs those that are enabled.

```go
_, err = client.Akuma.SavePolicyTestCase(ctx, sourceID, &kaizen.AkumaSavedPolicyTestCaseInput{
    CaseKey: "no-tenant-filter", Origin: "manual", Tenant: tenant,
    SQL:              "SELECT o.id FROM public.orders o LIMIT 5",
    Expect:           kaizen.AkumaPolicyTestExpectation{Outcome: "not_verified"},
    TestDataAttested: true,
})
if err != nil { panic(err) }
report, err = client.Akuma.ReplayPolicy(ctx, sourceID, &kaizen.AkumaPolicyReplayRequest{
    Target: kaizen.AkumaPolicyReplayRequestTarget{Kind: "live"},
    Cases:  kaizen.AkumaPolicyReplayCases{Kind: "saved"},
})
```

- Kaizen stores the SQL, the title, the tenant and the expectation as readable text. With
  `TestDataAttested: true` you say that all of it is test data. Nothing is sent without it.
- A `CaseKey` that is saved already is replaced. `ListPolicyTestCases`, `GetPolicyTestCase`,
  `UpdatePolicyTestCase`, `DeletePolicyTestCase` and `DeleteAllPolicyTestCases` do the rest.
- Without an enabled check the state is `empty`, not `passed`.

### Ask for one tenant

`Ask` of a tenant handle runs on your server. One call mints a token for the tenant, asks the
question, checks the proof in the reply and runs the SQL on your own database in a read-only
transaction. It needs SDK v0.30.0, and a manual source with a `column_scope` tenant policy.
`kai ticket` of the Kai CLI creates both from a schema dump.

```go
kai, err := kaizen.NewKai(client, kaizen.KaiConfig{
    SourceID:   os.Getenv("KAIZEN_SOURCE_ID"),
    Dialect:    kaizen.DialectPostgres,
    DB:         db, // a *sql.DB
    Timeout:    5 * time.Second,
    RLSSetting: "app.current_tenant", // optional, when using PostgreSQL RLS
})
if err != nil { return nil, err }

// Read sessionTenantID from the signed-in session, never from the request.
tenant, err := kai.Tenant(sessionTenantID)
if err != nil { return nil, err }
answer, err := tenant.Ask(ctx, "Which of our open invoices are more than 30 days overdue? Show id, due date, and amount ordered by due date.")
if err != nil { return nil, err }
switch answer.Status {
case kaizen.KaiStatusCompleted:
    return answer.Completed.Rows, nil
case kaizen.KaiStatusAbstained, kaizen.KaiStatusRejected, kaizen.KaiStatusNeedsClarification:
    return nil, fmt.Errorf("kai: %s", answer.Status)
default:
    return nil, fmt.Errorf("kai: unknown status %q", answer.Status)
}
```

| Status | What happened |
| --- | --- |
| `KaiStatusCompleted` | The SQL ran. `Completed` has `Rows`, `RowCount`, `RowCap`, `Truncation`, `Truncated`, `SQL` and `ScopeSummary`, as described in the next section. |
| `KaiStatusAbstained` | Kaizen could not prove the SQL for this tenant. Nothing ran. `Abstained.Hint` is a sentence for a developer, not for your user. |
| `KaiStatusRejected` | The API refused the question as it was sent. Nothing ran. `HTTPStatus`, `Code` and `Message` of `Rejected` say why. |
| `KaiStatusNeedsClarification` | Kai asks which meaning you want. Nothing ran. `NeedsClarification.Answer(ctx, optionID)` sends the choice, as a second billed question. |

The pointer that `Status` names is set, and every other one is nil. `KaiStatusNeedsClarification`
needs two things: your call passes `kaizen.KaiAskOptions{Clarifications: kaizen.AkumaClarificationsStateless}`
as the last argument of `Ask`, and the API you call has tenant clarifications turned on. When they
are not turned on, a call that asks for them is rejected.

- **What is sent.** Kaizen gets the question and the tenant ID. Its model provider gets both,
  with the name of the tenant column and the names and column types of the tables that the
  policy covers. The rows and your database credentials stay with you.
- **Two timeouts.** `KaiConfig.Timeout` limits the statement on your database, five seconds by
  default. `ClientConfig.Timeout` limits each request to Kaizen, 30 seconds by default. The context of a
  call ends both. When it ends, a mint that other calls wait for goes on for them.
- **Tokens** stay in the memory of the `Client`, and every `Kai` of that client shares them.
  `TokenTTLSeconds` is their lifetime, from 60 to 3,600 and 300 by default. `TokenCacheSize` is how
  many are kept, from 1 to 10,000 and 1,000 by default. A token that the API refuses is replaced once.
- **Everything else is an error.** That is a failed request, a reply without a complete proof or a
  redirect, which is not followed (both `INVALID_RESPONSE`), and an error of your own database,
  which is passed on unchanged.
  `TOKEN_MINT_BUSY` means that 256 mint requests of this client are still open, and
  `TOKEN_LIFETIME` that a token was too close to its end to be sent.
- `SetAPIKey` and `SetBaseURL` drop every token. A call that began before them returns
  `CLIENT_RECONFIGURED`, unless its SQL is already running. That SQL finishes.

A tenant handle does not support tokens with a time zone, so "today" is the day of your database
session. The other rules of a source's reporting contract still apply, but its declaration
that a column holds UTC has no effect without such a token. A `schema_per_tenant` policy,
more than 1,000 rows, signed receipts and follow-ups are not supported either. Use the
separate calls below for all of these.

### Run Kai behind your VPC

Register a manual source with `kai schema export`, using `--dialect postgres`,
`--dialect mysql` or `--dialect mariadb`, and apply the tenant policy above. Use
the authenticated session's tenant ID to mint a token and create a tenant-scoped
Akuma client (`kai`). Pass its original reply directly to the runner. Never
accept SQL or a receipt from the browser.

```go
reply, err := kai.QueryInteractive(ctx, &kaizen.AkumaInteractiveQueryRequest{
    Dialect: "postgres", Prompt: prompt, Mode: "sql-only",
})
if err != nil { return nil, err }
return kai.ExecuteVerified(ctx, db, reply, kaizen.ExecuteVerifiedOptions{
    TenantID: sessionTenantID, Timeout: 5 * time.Second, RLSSetting: "app.current_tenant",
})
```

Pass your existing `*sql.DB` or an idle `*sql.Conn`. The SDK uses
`database/sql` and leaves the choice of PostgreSQL driver to you.

The runner requires completed SQL with a verified tenant receipt. It runs
locally in a read-only transaction with a five-second default statement
timeout. Omit the optional RLS setting unless your policies use it. The
tenant ID must match the session that obtained the reply. The receipt
contains no tenant value for the SDK to compare.

The runner refuses SQL with any semicolon except one at the end, even inside
a quoted string, and results with duplicate column names. If the receipt
reports `RLSArmed`, the RLS setting is required. `bytea` values
stay `[]byte`. Other values the driver returns as text bytes, such as
`numeric`, become strings.

**Row caps and truncation.** A reply returns at most `MaxRows` rows, up to 1,000 unless you export. Use
`ExecuteVerifiedResult` to learn whether the rows are complete.

```go
reply, err := kai.QueryInteractive(ctx, &kaizen.AkumaInteractiveQueryRequest{
    Dialect: "postgres", Prompt: prompt, Mode: "sql-only",
    Execution: &kaizen.AkumaQueryExecution{RowProbe: true},
})
if err != nil { return nil, err }
result, err := kai.ExecuteVerifiedResult(ctx, db, reply, kaizen.VerifiedRunOptions{TenantID: sessionTenantID})
if err != nil { return nil, err }
log.Printf("%d rows, cap %d, truncation %s", result.RowCount, result.RowCap, result.Truncation)
```

| Truncation | Meaning |
| --- | --- |
| `none` | Every row was returned. |
| `exact` | More rows exist and were left out. Needs the row probe. |
| `possible` | The cap was reached. More rows may exist. |
| `limit_reached` | The query's own limit, below the cap, was reached. |
| `unknown` | The reply does not state its row cap, because it comes from an older server. |

The row probe is optional. It fetches one row past the cap, so the runner knows
when rows were left out. SDK 0.26.0 and older refuse a reply that uses it, so
upgrade every runner first. `ExecuteVerified` returns only rows, so it returns a
`*ResultTruncatedError` (`RESULT_TRUNCATED`) when more rows are known to exist.

**Scope summary.** A completed reply has a `ScopeSummary`: which tables the SQL reads, which
of them are limited to the tenant, and the row limit. For simple queries it also lists
the filters, grouping and sorting. Its `Detail` is `full`, `partial` or `minimal`, and
it says when something was left out. The API derives it from the SQL, not from a model.
Show it as plain text. Never treat it as markup or pass it to a model as instructions.

**Not on the hosted API yet.** The six sections below, from "Verify SQL you already have"
through "Tenant time zones (PostgreSQL)", describe capabilities unavailable at
`api.kaizenaisystems.com`. Ordinary verified replies of up to 1,000 rows can still use the
streaming runner. Check the [release notes](https://www.kaizenaisystems.com/releases) for
availability.

**Verify SQL you already have.** Mint the token with `AllowSQLVerify: true`, then call
`VerifyTenantSQL` before every run. Kaizen proves the exact SQL again under the
current policy and the schema it has stored. It uses no model and does not run the SQL.

```go
issued, err := client.Akuma.MintTenantToken(ctx, sourceID, &kaizen.AkumaTenantTokenRequest{
    TenantValue: &sessionTenantID, AllowSQLVerify: true,
})
if err != nil { return nil, err }
verifier := kaizen.NewClient(&kaizen.ClientConfig{APIKey: issued.Token}).Akuma
proven, err := verifier.VerifyTenantSQL(ctx, &kaizen.AkumaVerifyTenantSQLRequest{
    SQL: savedReport.SQL, Dialect: "postgres",
})
if err != nil { return nil, err }
if proven.Status != "completed" { return nil, errors.New("this report cannot run") }
return verifier.ExecuteVerifiedResult(ctx, db, proven, kaizen.VerifiedRunOptions{TenantID: sessionTenantID})
```

The SQL must have its own plain row limit, no surrounding space and no final
semicolon. Do not run an `abstained` reply. Verification proves which rows a
statement can read. It is not permission to run SQL that an end user typed. Keep
a token with this capability on your server.

`Guard` of a tenant handle makes these calls in one, with the `kai` from "Ask for one
tenant". **Verification is not permission to run SQL that an end user typed.** The proof is
about which rows a statement can read, not about its cost, its timing or its errors. It is
also no defense when your application puts a statement together wrongly inside the tenant.

```go
// accountID is an int64 from your own session code.
tenant, err := kai.Tenant(strconv.FormatInt(accountID, 10))
if err != nil { return nil, err }
report, err := tenant.Guard(ctx, fmt.Sprintf(
    "SELECT o.id, o.total_cents FROM public.orders AS o WHERE o.account_id = %d ORDER BY o.id LIMIT 100", accountID))
```

- Pass one complete `SELECT` that your application wrote, with a `LIMIT` of at most 1,000 as
  its last clause. The result has the statuses of `Ask` without `KaiStatusNeedsClarification`.
- Write the tenant's value into the SQL as a literal. There are no bind parameters. PostgreSQL
  accepts `'v'`, a bare integer or `'v'::uuid`. MySQL and MariaDB accept a bare integer, or
  `CAST('v' AS BINARY)` for a text or UUID column.
- Use fixed text and values that your code controls, such as names from an allowlist, numbers
  and dates. Keep free text out. A `;` inside the statement is refused, also in a quoted
  string, and so is a backslash on MySQL and MariaDB.
- `Guard` sends the SQL to Kaizen and to no model. It needs the verification route, which the
  hosted API does not have yet. A server with verification turned off gives
  `VERIFY_NOT_ENABLED`.

Each refusal below is a `*kaizen.RateLimitError` with the seconds to wait in `RetryAfter`:

| HTTP | `Data["code"]` | Meaning |
| --- | --- | --- |
| 429 | `verify_daily_limit` | The daily verification allowance of the account is used up. It resets at 00:00 UTC |
| 429 | none | A limit per minute was reached |

**Export above 1,000 rows.** Mint the token with `ExportMaxRows`, set `MaxRows` and the
row probe, and run the reply with `ExecuteVerifiedStream`. It gives the rows to your sink in batches.

```go
exportMax := 50000
issued, err := client.Akuma.MintTenantToken(ctx, sourceID, &kaizen.AkumaTenantTokenRequest{
    TenantValue: &sessionTenantID, ExportMaxRows: exportMax,
})
if err != nil { return err }
exporter := kaizen.NewClient(&kaizen.ClientConfig{APIKey: issued.Token}).Akuma
reply, err := exporter.QueryInteractive(ctx, &kaizen.AkumaInteractiveQueryRequest{
    Dialect: "postgres", Prompt: prompt, Mode: "sql-only", MaxRows: exportMax,
    Execution: &kaizen.AkumaQueryExecution{RowProbe: true},
})
if err != nil { return err }
result, err := exporter.ExecuteVerifiedStream(ctx, db, reply, kaizen.VerifiedStreamOptions{TenantID: sessionTenantID},
    func(ctx context.Context, rows []map[string]any) error { return writeRows(ctx, tempFile, rows) })
if err != nil { return err }
log.Printf("%d rows, truncation %s", result.RowCount, result.Truncation)
```

- **When the runner fails, throw away the rows that your sink got.** Publish the file only after
  the runner has returned without an error.
- Export is off by default on the API. Upgrade every service that runs replies before you mint
  such a token, because older SDKs refuse the reply or read all of it into memory.
- To export the rest of a preview without a new question, send its SQL and receipt to
  `VerifyTenantSQL` with `Rebound: &kaizen.AkumaRebound{Receipt: ...}` and the new `MaxRows`. That token also needs
  `AllowSQLVerify`.
  A `LIMIT` that is part of the question, such as a "top 10", stays as it is (`row_bound_fixed`).
- PostgreSQL needs pgx v5.5.5 or a later v5 through `database/sql`. `lib/pq` is refused, because it keeps reading
  from a stalled network after its context has ended. MySQL and MariaDB need `go-sql-driver/mysql`. Pass a
  `*sql.DB` or an idle `*sql.Conn`.
- A batch has 1,000 rows, or `BatchRows` from 100 to 5,000. Memory follows the batch, so lower it for
  large rows. The whole run, with the time in your sink, may take 30 seconds, or `Timeout` up to
  five minutes.
- Without an `ORDER BY`, a capped export has arbitrary rows. The export is one read-only
  transaction, which stays open for as long as your sink takes.

**Receipts.** Send `Receipts: kaizen.AkumaReceiptsSigned` with a query to get a signed `Receipt`, valid for 24
hours. Kaizen does not store it, and only Kaizen can check it. The runner refuses a
reply that does not match its own receipt.

**Follow-ups.** To let a user refer to an earlier answer, keep its question and its
reply with a receipt, and send them back. The server must have follow-ups enabled.

```go
question := "Show revenue last quarter"
first, err := kai.QueryInteractive(ctx, &kaizen.AkumaInteractiveQueryRequest{
    Dialect: "postgres", Prompt: question, Mode: "sql-only", Receipts: kaizen.AkumaReceiptsSigned,
})
if err != nil { return nil, err }
followUp, err := kaizen.FollowUpFrom(first, question)
if err != nil { return nil, err }
second, err := kai.QueryInteractive(ctx, &kaizen.AkumaInteractiveQueryRequest{
    Dialect: "postgres", Prompt: "Now by month", Mode: "sql-only", Receipts: kaizen.AkumaReceiptsSigned,
    FollowUp: followUp,
})
```

Kai checks the receipt, then writes and proves a complete new query. It never edits the
earlier one, and result rows are never sent. After a policy change the request fails with
HTTP 409 and `followup_receipt_stale`. Ask the whole question again. Each use of a receipt is
a new billed question.

**Clarifications.** A question can mean two or three things in your schema. Send
`Clarifications: kaizen.AkumaClarificationsStateless` in `sql-only` mode to let Kai ask instead of guessing. The
server must have clarifications enabled.

```go
req := &kaizen.AkumaInteractiveQueryRequest{
    Dialect: "postgres", Prompt: "Show revenue last quarter", Mode: "sql-only",
    Clarifications: kaizen.AkumaClarificationsStateless,
}
reply, err := kai.QueryInteractive(ctx, req)
if err != nil { return nil, err }
if reply.Status == kaizen.AkumaInteractiveQueryStatusNeedsClarification {
    optionID := askUser(reply.Clarification) // your own UI
    answer, err := kaizen.AnswerClarification(req, reply, optionID)
    if err != nil { return nil, err }
    if reply, err = kai.QueryInteractive(ctx, answer); err != nil { return nil, err }
}
```

Each option has a `Ref` that names its table, column, value or measure, so you can show
your own name for it. Labels can contain names from your schema. Show them as plain text.
Kaizen keeps nothing between the two requests, so the answer repeats the whole original
request. A clarified answer is two billed questions, and a choice expires after 30 minutes.

**Tenant time zones (PostgreSQL).** A token minted with
`Timezone` set to `America/Chicago` makes "today" mean that zone's day, while the
server has the feature on. The query must declare that you will run the SQL in
that zone, and so must `VerifyTenantSQL`. Every runner then sets it for its
transaction, `ExecuteVerifiedStream` too.

```go
reply, err := kai.QueryInteractive(ctx, &kaizen.AkumaInteractiveQueryRequest{
    Dialect: "postgres", Prompt: prompt, Mode: "sql-only",
    Execution: &kaizen.AkumaQueryExecution{SessionTimezone: true},
})
if err != nil { return nil, err }
return kai.ExecuteVerified(ctx, db, reply, kaizen.ExecuteVerifiedOptions{
    TenantID: sessionTenantID, ExpectedTimezone: "America/Chicago",
})
```

Such a reply needs `lib/pq` or `pgx` v5 (`stdlib`), and a `*sql.DB`, a
`*sql.Conn` or a type with both `BeginTx` and `Conn`. Anything else is refused.
`TIMEZONE_MISMATCH` means that the reply is not for `ExpectedTimezone`, and
`TIMEZONE_UNSUPPORTED` that your database does not know the zone. In both cases
the SQL was not sent.

**MySQL and MariaDB.** Send `Dialect: "mysql"` for both. Pass a `*sql.DB` or an
idle `*sql.Conn`, opened with a driver such as `github.com/go-sql-driver/mysql`.
The reply's checker (`sql_parser_mysql`) selects the runner, so there is no
dialect option. Requires MySQL 8.0+ or MariaDB 10.6+.

`ExecuteVerified` accepts any `SQLTxBeginner`. A wrapper type of your own needs
only `BeginTx` for PostgreSQL. For MySQL and MariaDB it must also implement
`SQLConnProvider` (`Conn`), because every step runs on one connection.

- Neither server has row-level security, so an RLS setting is refused. The
  isolation comes from Kaizen's proof of the SQL. Export the schema again after
  you change a tenant column or replace a table with a view.
- Text tenant values match byte for byte (`CAST('org_a' AS BINARY)`), so
  `ORG_A` is another tenant. Text holds 1–128 ASCII letters, digits or `_.:@+-`,
  UUIDs must be lowercase and integers positive.
- The connection must be idle. An open transaction is refused and left as it
  was. The runner restores the session's own query timeout afterwards. If it
  cannot, it closes the connection.
- The runner refuses the SQL modes `ORACLE`, `PIPES_AS_CONCAT` and
  `HIGH_NOT_PRECEDENCE`, which change what the checked SQL means.
- The statement timeout is `max_execution_time` or `max_statement_time`, and a
  stricter one already on the session wins. MariaDB can exceed it while
  planning a query, so give `ctx` a deadline too.
- Use a login that can only read, and no temporary table that hides an exported
  one.

```go
db, err := sql.Open("mysql", os.Getenv("MYSQL_READONLY_DSN"))
if err != nil { return nil, err }
reply, err := kai.QueryInteractive(ctx, &kaizen.AkumaInteractiveQueryRequest{
    Dialect: "mysql", Prompt: prompt, Mode: "sql-only",
})
if err != nil { return nil, err }
return kai.ExecuteVerified(ctx, db, reply, kaizen.ExecuteVerifiedOptions{TenantID: sessionTenantID})
```

`BINARY`, `VARBINARY`, `BLOB`, `BIT` and `GEOMETRY` values stay `[]byte`.

### Kai v1: confirmed meanings (PostgreSQL and MySQL 8.0.17+)

Kai lets a source owner confirm what a coded column means using a lookup table
or an inline dictionary. The routes are off unless the Kaizen API has confirmed
meanings enabled (otherwise they return 404) and require a dashboard-created
DB-backed API key. Use a live PostgreSQL or MySQL 8.0.17+ source with full admission
and at most 100 tables. For MySQL, use InnoDB base tables and supply database
names in the schema fields in place of the example's `public`. A lookup can have up to 250 rows in the checked scope, including
rows with a null code or label. Without a scope, the whole table counts.

For an inline Check, set `Kind` to `"inline_dictionary"` and supply `CodeToMeaning`
with 1–100 string pairs. Omit the lookup and scope fields. Every non-null
source code must be covered. Review unused codes in the preview before confirming.

```go
sourceID := "your-source-uuid"

// 1. Check the decode against live data (read-only; nothing is confirmed yet).
check, err := client.Akuma.CheckConfirmedDecode(ctx, sourceID, &kaizen.AkumaCheckConfirmedDecodeRequest{
    SourceSchema: "public", SourceTable: "orders", SourceColumn: "status_code",
    LookupSchema: "public", LookupTable: "order_statuses",
    CodeColumn: "code", LabelColumn: "label",
})
if err != nil {
    panic(err)
}
if check.Verdict != kaizen.AkumaConfirmedDecodeVerdictDataCompatible {
    fmt.Println(check.Verdict, check.Reason, check.FailedCheck) // nothing was staged
    return
}

// 2. Show the source owner the preview AND every warning. DataCompatible is
//    not approval: warnings can report competing meanings for this column.
fmt.Println(check.Preview.CodeToMeaning)
for _, warning := range check.Warnings {
    fmt.Println(warning.Code, warning.AlternateLabelColumns, warning.CompetingScopeCount)
}

// 3. Confirm only on the owner's explicit sign-off after that review, within
//    15 minutes of the Check.
ownerApproved := false // set from the owner's decision, never from the verdict
if ownerApproved {
    // Generate ONE key for this approved confirmation, before the first
    // attempt (crypto/rand and encoding/hex here; any UUID generator works).
    // Every retry resends this same key with the identical request; a new
    // confirmation gets a fresh key.
    keyBytes := make([]byte, 16)
    if _, err := rand.Read(keyBytes); err != nil {
        panic(err)
    }
    idempotencyKey := hex.EncodeToString(keyBytes)
    confirmed, err := client.Akuma.ConfirmConfirmedDecode(ctx, sourceID, &kaizen.AkumaConfirmConfirmedDecodeRequest{
        VerificationID:        check.VerificationID,
        ExpectedActiveVersion: *check.ExpectedActiveVersion,
        IdempotencyKey:        idempotencyKey,
    })
    if err != nil {
        panic(err)
    }
    fmt.Println(confirmed.ConfirmedDecode.ID, confirmed.ConfirmedDecode.Version)
}

// 4. Interactive sql-and-results answers can now use confirmed meanings.
answer, err := client.Akuma.QueryInteractive(ctx, &kaizen.AkumaInteractiveQueryRequest{
    Dialect:  kaizen.DialectPostgres,
    Prompt:   "Orders by status last month",
    Mode:     kaizen.ModeSQLAndResults,
    SourceID: sourceID,
})
if err != nil {
    panic(err)
}
switch answer.Status {
case "completed":
    fmt.Println(answer.Result.Rows, answer.ConfirmedSemantics)
case "abstained":
    fmt.Println("No answer", answer.DriftedSemantics)
case "needs_clarification":
    fmt.Println(answer.Clarification.Question)
case "rejected":
    fmt.Println("Question rejected.")
default:
    fmt.Println("Unknown status. No answer shown.")
}

// List the source's active and drifted confirmed meanings.
listing, err := client.Akuma.ListConfirmedDecodes(ctx, sourceID)
if err != nil {
    panic(err)
}
for _, decode := range listing.Active {
    fmt.Println(decode.ID, decode.Version, decode.Target.SourceColumn)
}
for _, drift := range listing.Drifted {
    fmt.Println(drift.ID, drift.Reason)
}
```

`DataCompatible` means the mapping fits the live data; it does not mean
the meaning is the right one. Its `Warnings` can name other label columns that
also decode the column and count competing scopes (`rival_scan_passing`), or
report that the competing-meaning scan did not finish (`rival_scan_incomplete`,
`rival_scan_policy_skipped`). Show the owner the preview and every warning, and
call `ConfirmConfirmedDecode` only on their explicit approval.

Generate one `IdempotencyKey` per approved confirmation, before the first
attempt. Reuse the same key and an identical request body on every retry of
that confirmation (a same-key, same-body replay returns the original
confirmation with `Replayed` set); generate a fresh key for each new
confirmation.

To revoke, target one decode the owner selected. Revocation ends that version
and scrubs its stored values; to use the meaning again, run Check and Confirm
again.

```go
decodeIDToRevoke := "decode-id-the-owner-selected"

current, err := client.Akuma.ListConfirmedDecodes(ctx, sourceID)
if err != nil {
    panic(err)
}
for _, decode := range current.Active {
    if decode.ID != decodeIDToRevoke {
        continue
    }
    _, err := client.Akuma.RevokeConfirmedDecode(ctx, sourceID, decode.ID,
        &kaizen.AkumaRevokeConfirmedDecodeRequest{ExpectedActiveVersion: decode.Version})
    if err != nil {
        panic(err)
    }
    break
}
```

Route errors are returned as `*kaizen.KaizenError`, except HTTP 401
(`*kaizen.AuthError`) and HTTP 429 (`*kaizen.RateLimitError`), which have their
own concrete types that embed `KaizenError`. Read the server's `code` from the
error's `Data` (for example `verification_expired` or `version_conflict`), not
from its `Code` field.

## Enzan (GPU Cost)

```go
summary, err := client.Enzan.Summary(ctx, &kaizen.EnzanSummaryRequest{
    Window:  kaizen.Window24Hour,
    GroupBy: []kaizen.GroupByDimension{kaizen.GroupByProject, kaizen.GroupByModel},
})
if err != nil {
    panic(err)
}

fmt.Printf("Total: $%.2f\n", summary.Total.CostUSD)

byModel, err := client.Enzan.CostsByModel(ctx, &kaizen.EnzanModelCostRequest{
    Window: kaizen.Window30Day,
})
if err != nil {
    panic(err)
}
for _, row := range byModel.Rows {
    fmt.Printf("%s: $%.2f (%d queries)\n", row.Model, row.CostUSD, row.Queries)
}

pricing, err := client.Enzan.ListModelPricing(ctx)
if err != nil {
    panic(err)
}
for _, row := range pricing {
    fmt.Printf("%s %s: $%.5f / $%.5f per 1K tokens\n", row.Provider, row.Model, row.InputCostPer1KTokensUSD, row.OutputCostPer1KTokensUSD)
}
```

### Live GPU offer search

`SearchPricing` calls `POST /v1/enzan/pricing/search` and returns active live
GPU offers ranked deterministically by the server. Rates and cluster sizes are
per buyable instance; a `GPUType` ending in `-<count>x` is GPUs per instance.

```go
maxRate, limit := 40.0, 10
search, err := client.Enzan.SearchPricing(ctx, &kaizen.EnzanPricingSearchRequest{
    EnzanLiveOfferFilter: kaizen.EnzanLiveOfferFilter{
        GPUTypes:       []string{"h100"}, // a family matches every h100 shape
        MinClusterSize: 2,                // buyable instances, not GPUs
        MaxHourlyRate:  &maxRate,         // USD per instance-hour
    },
    RankingMode: kaizen.EnzanPricingRankCheapest,
    Limit:       &limit, // 1-100; nil means 20
})
if err != nil {
    panic(err)
}
fmt.Println(search.Freshness, search.SourceMix)
for _, offer := range search.Results {
    fmt.Println(offer.Provider, offer.GPUType, offer.HourlyRateUSD, offer.Freshness, offer.Reasons)
}
```

`EnzanPricingRankCheapestUnderAnchor` requires `AnchorRateUSD`, and
`EnzanPricingRankBestTrainingFit` returns only training-ready offers.

## Sozo (Synthetic Data)

```go
data, err := client.Sozo.Generate(ctx, &kaizen.SozoGenerateRequest{
    SchemaName: "saas_customers_v1",
    Records:    10000,
})
if err != nil {
    panic(err)
}

csvOutput, _ := data.ToCSV()
fmt.Println(csvOutput)

// Custom schema with a reproducible seed.
seed := 0 // an explicit 0 is a seed too
custom, err := client.Sozo.Generate(ctx, &kaizen.SozoGenerateRequest{
    Records: 500,
    Schema: map[string]string{
        "id":      "uuid4",
        "company": "company",
        "plan":    "choice:free,pro,enterprise:0.6,0.3,0.1",
        "mrr":     "float:0-500",
    },
    Correlations: map[string]kaizen.CorrelationType{"plan:mrr": kaizen.CorrelationPositive},
    Seed:         &seed,
})
if err != nil {
    panic(err)
}
fmt.Println(len(custom.Rows))
```

`Seed` is a pointer: a non-nil `Seed`, including a pointer to `0`, makes the
generation reproducible (the same seed, schema, records and correlations return
the same columns and rows). A nil `Seed` is omitted from the request and the
server draws a fresh `crypto/rand` seed on each request, so unseeded output is
not reproducible. Datetime values are relative to the request time.

Schema DSL tokens: `uuid4`, `email`, `name`, `company`,
`choice:a,b,c` (optionally weighted, `choice:a,b,c:0.5,0.3,0.2`),
`float:0-500`, `int:1-100` (signed bounds such as `int:-10--1`),
`boolean:0.18`, `datetime:past-2y` (`d`, `m` = 30 days, `y` = 365 days) and
`string:10` (length 0–4,096). The server enforces request limits (1–100,000
records, at most 256 columns and 64 correlations); invalid specs return HTTP 400.

## Error Handling

```go
_, err := client.Akuma.Query(ctx, req)
if err != nil {
    switch e := err.(type) {
    case *kaizen.AuthError:
        fmt.Println("invalid API key", e.Status)
    case *kaizen.RateLimitError:
        fmt.Println("rate limited", e.RetryAfter)
    case *kaizen.KaizenError:
        fmt.Println("api error", e.Message)
    default:
        fmt.Println("unknown error", err)
    }
}
```

From v0.30.0 on, a redirect is an error too: a `*KaizenError` with the status, and nothing of the
reply. The SDK follows none, in any of its calls, so `BaseURL` must be the final address. The requests
still go through `http.DefaultTransport`.
