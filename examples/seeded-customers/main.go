// Generate reproducible customer fixtures and print a five-row CSV preview.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/kaizen-ai-systems/sdk-go/kaizen"
)

func main() {
	if err := generate(); err != nil {
		var api *kaizen.KaizenError
		if errors.As(err, &api) && (api.Status == 403 || api.Status == 404) {
			fmt.Fprintln(os.Stderr, "Check your key and access to Sōzō.", api.Status)
		} else {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(1)
	}
}

func generate() error {
	if os.Getenv("KAIZEN_API_KEY") == "" {
		return errors.New("set KAIZEN_API_KEY first")
	}
	client := kaizen.NewClient(&kaizen.ClientConfig{BaseURL: os.Getenv("KAIZEN_API_BASE_URL")})

	// A fixed seed repeats the choices. Relative dates would move with the clock.
	seed := 42
	request := &kaizen.SozoGenerateRequest{
		Records: 10, Seed: &seed,
		Schema: map[string]string{
			"first_name": "choice:Ada,Sam,Lee,Maya",
			"last_name":  "choice:Patel,Garcia,Kim,Smith",
			"email":      "email",
			"company":    "company",
			"country":    "choice:Canada,India,Japan,Spain",
		},
	}

	// Send the same request twice. A fixed seed should return identical records.
	ctx := context.Background()
	first, err := client.Sozo.Generate(ctx, request)
	if err != nil {
		return err
	}
	second, err := client.Sozo.Generate(ctx, request)
	if err != nil {
		return err
	}
	if len(first.Rows) != request.Records || len(second.Rows) != request.Records {
		return errors.New("unexpected number of customer rows")
	}

	// Compare all records, including column order and CSV escaping.
	firstCSV, err := first.ToCSV()
	if err != nil {
		return err
	}
	secondCSV, err := second.ToCSV()
	if err != nil {
		return err
	}
	if firstCSV != secondCSV {
		return errors.New("seeded CSV files differ")
	}

	second.Rows = second.Rows[:5]
	preview, err := second.ToCSV()
	if err != nil {
		return err
	}
	fmt.Print(preview)
	return nil
}
