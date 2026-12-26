package kaizen

import "fmt"

// KaizenError is the base SDK error type.
type KaizenError struct {
	Message   string
	Status    int
	Code      string
	RequestID string
	Data      map[string]interface{} // Extra fields from the error response body.
}

func (e *KaizenError) Error() string {
	return e.Message
}

// AuthError represents an authentication failure.
type AuthError struct {
	KaizenError
}

// ResultTruncatedError says that a verified query has more rows than the
// reply's row cap, and that the function which ran it has no way to report it.
// No rows are returned. It also matches errors.As with a *KaizenError.
type ResultTruncatedError struct {
	KaizenError
	RowCap int
}

func (e *ResultTruncatedError) Unwrap() error { return &e.KaizenError }

func newResultTruncatedError(rowCap int) *ResultTruncatedError {
	return &ResultTruncatedError{RowCap: rowCap, KaizenError: KaizenError{Code: "RESULT_TRUNCATED", Message: fmt.Sprintf(
		"The result has more rows than the cap of %d. Use ExecuteVerifiedResult to read the first %d and see that rows were left out.", rowCap, rowCap)}}
}

// RateLimitError represents a rate limit response.
type RateLimitError struct {
	KaizenError
	RetryAfter int
}
