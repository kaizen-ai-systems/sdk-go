# Go examples

## 1. Pick a starting point

Use [seeded customers](seeded-customers/main.go) for repeatable test data with just a dashboard API key. Try the [verified report](verified-report-alert/main.go) with a connected database.

## 2. Install

Use Go 1.21 or newer. Run the examples from this repository's root. The local module already includes the SDK. In a separate Go module, install it with `go get github.com/kaizen-ai-systems/sdk-go@latest`.

## 3. Set your key

```sh
export KAIZEN_API_KEY='your-dashboard-key'
```

Keep it on the server. For your own database, also export `KAIZEN_SOURCE_ID` from the dashboard. Hosted Kaizen needs an internet-reachable, read-only PostgreSQL or MySQL connection such as Neon, Supabase or RDS. It rejects `localhost` and `127.0.0.1`.

## 4. Run an example

```sh
go run ./examples/seeded-customers
```

With a connected source, run `go run ./examples/quickstart` for [SQL only](quickstart/main.go). If you have an `orders` table, run `go run ./examples/verified-report-alert` to **save a new query**, verify it and count orders. Each run saves another query.

## 5. Read the output

The fixture program compares two complete CSV exports and prints the header and five rows. Relative datetime fields would shift with request time, even with a seed. The report prints its ID and rows. Running verified SQL uses no model generation and counts toward your daily query limit.

## 6. Take the next step

To try alerts, use an enabled test webhook endpoint. Run `WEBHOOK_ENDPOINT_ID='your-endpoint-id' go run ./examples/verified-report-alert`. This creates a real daily schedule, evaluates it once with delivery disabled, then requests a pause. If interrupted or the pause fails, check the schedule immediately. An active schedule can send future webhooks.

On 409 `sql_changed`, review the changed SQL before verifying again. On 403 or 404, check ownership, endpoint access and feature availability.
