package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	kaizen "github.com/kaizen-ai-systems/sdk-go/kaizen"
)

func main() {
	client := kaizen.NewClient(&kaizen.ClientConfig{BaseURL: os.Getenv("KAIZEN_API_BASE_URL")})

	// Set KAIZEN_DIALECT to mysql, snowflake or bigquery for another database.
	dialect := kaizen.DialectPostgres
	if name := os.Getenv("KAIZEN_DIALECT"); name != "" {
		dialect = kaizen.SQLDialect(name)
	}

	result, err := client.Akuma.Query(context.Background(), &kaizen.AkumaQueryRequest{
		Dialect:  dialect,
		Prompt:   "Top 10 customers by MRR last month",
		Mode:     kaizen.ModeSQLOnly,
		SourceID: os.Getenv("KAIZEN_SOURCE_ID"),
	})
	if err != nil {
		var api *kaizen.KaizenError
		if errors.As(err, &api) {
			fmt.Fprintln(os.Stderr, "Query failed", api.Status)
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if result.Error != "" {
		fmt.Fprintln(os.Stderr, result.Error)
		os.Exit(1)
	}

	fmt.Println(result.SQL)
}
