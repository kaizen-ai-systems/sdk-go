package kaizen

import (
	"context"
	"encoding/json"
	"net/url"
)

// AkumaSavedPolicyTestCaseInput is a check to keep with a source. Kaizen stores all of
// it as readable text: use a test tenant and test values. It has no member for a
// question or a result.
type AkumaSavedPolicyTestCaseInput struct {
	// CaseKey is your name for the check, unique for the source: a lower-case letter or a
	// digit, then up to 62 of those, "_" and "-".
	CaseKey string `json:"caseKey,omitempty"`
	Title   string `json:"title,omitempty"`
	// Origin is "simulator", "manual" or "import".
	Origin string                `json:"origin"`
	SQL    string                `json:"sql"`
	Tenant AkumaPolicyTestTenant `json:"tenant"`
	// TestDataAttested must be true. It says that the SQL, the title, the tenant and the
	// expectation are test data, and no customer's.
	TestDataAttested bool                       `json:"testDataAttested"`
	MaxRows          int                        `json:"maxRows,omitempty"` // 0 is the default, 1,000
	RowProbe         bool                       `json:"rowProbe,omitempty"`
	ExportMaxRows    int                        `json:"exportMaxRows,omitempty"`
	Timezone         string                     `json:"timezone,omitempty"`
	Expect           AkumaPolicyTestExpectation `json:"expect"`
	// Enabled is true when it is nil. A replay of the saved checks leaves out one that is
	// not enabled.
	Enabled *bool `json:"enabled,omitempty"`
}

// AkumaSavedPolicyTestCase is a check as the server stored it. CapturedPolicyRevision and
// CapturedEngine say what was live when a check of origin "simulator" was saved, and are
// nil for any other.
type AkumaSavedPolicyTestCase struct {
	ID                     string                     `json:"id"`
	CaseKey                string                     `json:"caseKey"`
	Title                  string                     `json:"title"`
	Origin                 string                     `json:"origin"`
	SQL                    string                     `json:"sql"`
	Tenant                 AkumaPolicyTestTenant      `json:"tenant"`
	TestDataAttested       bool                       `json:"testDataAttested"`
	MaxRows                int                        `json:"maxRows,omitempty"`
	RowProbe               bool                       `json:"rowProbe"`
	ExportMaxRows          int                        `json:"exportMaxRows,omitempty"`
	Timezone               string                     `json:"timezone,omitempty"`
	Expect                 AkumaPolicyTestExpectation `json:"expect"`
	Enabled                bool                       `json:"enabled"`
	CapturedPolicyRevision *int64                     `json:"capturedPolicyRevision"`
	CapturedEngine         *string                    `json:"capturedEngine"`
	CreatedAt              string                     `json:"createdAt"`
	UpdatedAt              string                     `json:"updatedAt"`
}

func (tenant AkumaPolicyTestTenant) valid() bool {
	return (tenant.TenantValue == "") != (tenant.TenantSchema == "")
}

func akumaPolicyTestCasePath(sourceID, caseID string) (string, error) {
	path, err := akumaTenantPath(sourceID, "policy-test-cases/"+url.PathEscape(caseID))
	if err == nil && !akumaPathID(caseID) {
		return "", &KaizenError{Message: "invalid caseID", Code: "INVALID_REQUEST"}
	}
	return path, err
}

// akumaDecodeSavedPolicyTestCase refuses a check without a member that would otherwise
// read as false, zero or none.
func akumaDecodeSavedPolicyTestCase(raw json.RawMessage) (saved AkumaSavedPolicyTestCase, ok bool) {
	var probe, enabled, attested bool
	var expect json.RawMessage
	members, ok := akumaRawMembers(raw)
	return saved, ok && akumaUnmarshalExact(raw, &saved) &&
		akumaDecodeExact(members, map[string]interface{}{"rowProbe": &probe, "enabled": &enabled, "testDataAttested": &attested, "expect": &expect, "title": &saved.Title}) &&
		akumaDecodeNullable(members, map[string]interface{}{"capturedPolicyRevision": &saved.CapturedPolicyRevision, "capturedEngine": &saved.CapturedEngine}) &&
		attested && saved.Tenant.valid() && !akumaAnyBlank(saved.ID, saved.CaseKey, saved.Origin, saved.SQL, saved.Expect.Outcome, saved.CreatedAt, saved.UpdatedAt)
}

func parseAkumaSavedPolicyTestCase(data []byte) (*AkumaSavedPolicyTestCase, error) {
	saved, ok := akumaDecodeSavedPolicyTestCase(data)
	if !ok {
		return nil, &KaizenError{Message: "invalid policy test case response", Code: "INVALID_RESPONSE"}
	}
	return &saved, nil
}

// ListPolicyTestCases reads every check that is saved for the source, in the order of
// their keys, with an owner's key.
func (c *AkumaClient) ListPolicyTestCases(ctx context.Context, sourceID string) ([]AkumaSavedPolicyTestCase, error) {
	path, err := akumaTenantPath(sourceID, "policy-test-cases")
	if err != nil {
		return nil, err
	}
	data, err := c.http.get(ctx, path)
	if err != nil {
		return nil, err
	}
	members, _ := akumaRawMembers(data)
	cases, ok := akumaDecodeArray(members["cases"], akumaDecodeSavedPolicyTestCase)
	if !ok || cases == nil {
		return nil, &KaizenError{Message: "invalid policy test case list", Code: "INVALID_RESPONSE"}
	}
	return cases, nil
}

// SavePolicyTestCase keeps a check with the source. A CaseKey that is saved already is
// replaced. A check without TestDataAttested is not sent. Whether its SQL can be verified
// is not asked, so you can save one that must be refused.
func (c *AkumaClient) SavePolicyTestCase(ctx context.Context, sourceID string, input *AkumaSavedPolicyTestCaseInput) (*AkumaSavedPolicyTestCase, error) {
	path, err := akumaTenantPath(sourceID, "policy-test-cases")
	if err != nil {
		return nil, err
	}
	return c.writePolicyTestCase(ctx, "POST", path, input, input != nil && !akumaAnyBlank(input.CaseKey))
}

// GetPolicyTestCase reads one saved check by its ID.
func (c *AkumaClient) GetPolicyTestCase(ctx context.Context, sourceID, caseID string) (*AkumaSavedPolicyTestCase, error) {
	path, err := akumaPolicyTestCasePath(sourceID, caseID)
	if err != nil {
		return nil, err
	}
	data, err := c.http.get(ctx, path)
	if err != nil {
		return nil, err
	}
	return parseAkumaSavedPolicyTestCase(data)
}

// UpdatePolicyTestCase replaces all of a saved check but its CaseKey, which can be left
// out and cannot change.
func (c *AkumaClient) UpdatePolicyTestCase(ctx context.Context, sourceID, caseID string, input *AkumaSavedPolicyTestCaseInput) (*AkumaSavedPolicyTestCase, error) {
	path, err := akumaPolicyTestCasePath(sourceID, caseID)
	if err != nil {
		return nil, err
	}
	return c.writePolicyTestCase(ctx, "PUT", path, input, input != nil)
}

func (c *AkumaClient) writePolicyTestCase(ctx context.Context, method, path string, input *AkumaSavedPolicyTestCaseInput, named bool) (*AkumaSavedPolicyTestCase, error) {
	if !named || akumaAnyBlank(input.Origin, input.SQL, input.Expect.Outcome) || !input.Tenant.valid() || !input.TestDataAttested {
		return nil, &KaizenError{Message: "invalid policy test case", Code: "INVALID_REQUEST"}
	}
	data, err := c.http.request(ctx, method, path, input)
	if err != nil {
		return nil, err
	}
	return parseAkumaSavedPolicyTestCase(data)
}

// DeletePolicyTestCase deletes one saved check and returns nil on HTTP 204.
func (c *AkumaClient) DeletePolicyTestCase(ctx context.Context, sourceID, caseID string) error {
	path, err := akumaPolicyTestCasePath(sourceID, caseID)
	if err != nil {
		return err
	}
	return c.http.deleteNoContent(ctx, path)
}

// DeleteAllPolicyTestCases deletes every saved check of the source.
func (c *AkumaClient) DeleteAllPolicyTestCases(ctx context.Context, sourceID string) error {
	path, err := akumaTenantPath(sourceID, "policy-test-cases?confirm=all")
	if err != nil {
		return err
	}
	return c.http.deleteNoContent(ctx, path)
}
