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
process. It exposes only `akuma.query_interactive`. Completed queries can
include a `tenantScope` receipt. Present no answer for `abstained`. The owner
report withholds sample prompts for groups containing tenant events.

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
