package kaizen

import (
	"context"
	"encoding/json"
	"regexp"
)

const (
	policyReplaySchema   = "kaizen.policy_replay_report/v1"
	policyReplayMaxCases = 200
	// policyReplaySavedCases stands for a number of checks that only the server knows.
	policyReplaySavedCases = -1
)

var policyReplayDigest = regexp.MustCompile(`\A[0-9a-f]{64}\z`)

// AkumaPolicyReplayRequest asks for checks of one source.
type AkumaPolicyReplayRequest struct {
	Target AkumaPolicyReplayRequestTarget
	Cases  AkumaPolicyReplayCases
	// Baseline "live" also runs every check against the stored policy.
	Baseline string
	// Detail is "redacted" or "full", and "" is "redacted". A redacted report
	// repeats no SQL, tenant, title, id, table or column, so it can go into a build
	// log. A full one also returns what you sent.
	Detail string
}

// AkumaPolicyReplayRequestTarget is what the checks are judged against. Nothing is
// stored. Kind "live" is the stored policy as it is served now, and has no other
// member. "candidate" is the Policy to try. "draft" is what activating the draft of
// DraftID would save. "revision" is an earlier version, by its PolicyRevision, exactly
// as it was saved, and "restore_preview" is what restoring that version would save now.
type AkumaPolicyReplayRequestTarget struct {
	Kind   string
	Policy *AkumaTenantPolicyInput
	// ReportingContract is the contract to try. Nil keeps the stored one, unless
	// WithoutReportingContract is set.
	ReportingContract        *AkumaReportingContract
	WithoutReportingContract bool
	DraftID                  string
	// DraftVersion, when it is set, is the version of the draft that you read. The
	// server answers HTTP 409 when the draft is no longer that one.
	DraftVersion   int64
	PolicyRevision int64
	// ClearTableScopes says, for a "restore_preview" of a version without table scopes,
	// whether the restore would drop the ones that are live. Nil previews that it does.
	ClearTableScopes *bool
}

// AkumaPolicyReplayCases holds the checks: Kind "inline" and up to 200 Items, or Kind
// "saved" for the enabled ones that are saved for the source. Their CaseKey is the ID of
// a full report.
type AkumaPolicyReplayCases struct {
	Kind  string                     `json:"kind"`
	Items []AkumaPolicyTestCaseInput `json:"items,omitempty"`
}

// AkumaPolicyReplayBundle is everything that a run needs, without a source.
type AkumaPolicyReplayBundle struct {
	Dialect SQLDialect // "postgres", "mysql" or "mariadb"
	Schema  AkumaPolicyReplaySchema
	Policy  *AkumaTenantPolicyInput
	// ReportingContract is optional. Nil is none.
	ReportingContract *AkumaReportingContract
	Cases             []AkumaPolicyTestCaseInput // up to 200
	Pin               *AkumaPolicyReplayPin
	Detail            string // as in AkumaPolicyReplayRequest
}

// AkumaPolicyReplaySchema has the tables of a schema upload. Their descriptions
// and examples are not sent.
type AkumaPolicyReplaySchema struct {
	KeyEvidence int          `json:"keyEvidence,omitempty"`
	Tables      []AkumaTable `json:"tables"`
}

// AkumaPolicyReplayPin has the digests that you expect, as an earlier report gave
// them. With a digest that differs no check runs.
type AkumaPolicyReplayPin struct {
	SchemaDigest string `json:"schemaDigest,omitempty"`
	PolicyDigest string `json:"policyDigest,omitempty"`
	ContractHash string `json:"contractHash,omitempty"`
}

// AkumaPolicyTestCaseInput is one check: a statement, the test tenant it is for,
// and what it must get. Use a test tenant and test values, because the SQL is
// sent as it is.
type AkumaPolicyTestCaseInput struct {
	// ID is your name for the check, unique in a request: a lower-case letter or a
	// digit, then up to 62 of those, "_" and "-".
	ID       string                     `json:"id"`
	Title    string                     `json:"title,omitempty"`
	SQL      string                     `json:"sql"`
	Tenant   AkumaPolicyTestTenant      `json:"tenant"`
	MaxRows  int                        `json:"maxRows,omitempty"` // 0 is the default, 1,000
	RowProbe bool                       `json:"rowProbe,omitempty"`
	Expect   AkumaPolicyTestExpectation `json:"expect"`
	// ExportMaxRows is the row ceiling of the tenant token, from 1,001 to 100,000,
	// and Timezone its time zone (PostgreSQL only).
	ExportMaxRows int    `json:"exportMaxRows,omitempty"`
	Timezone      string `json:"timezone,omitempty"`
}

// AkumaPolicyTestTenant sets exactly one member.
type AkumaPolicyTestTenant struct {
	TenantValue  string `json:"tenantValue,omitempty"`
	TenantSchema string `json:"tenantSchema,omitempty"`
}

// AkumaPolicyTestExpectation is what a check must get. Only the members that are
// set are compared, each with the member of the same name in a verification's
// reply. In every block below nil and "" are not compared. A pointer to an empty
// list says that the list must be empty.
type AkumaPolicyTestExpectation struct {
	// Outcome is "verified", "abstained", "rejected" or "not_verified", which is
	// either of the last two. Use it for SQL that must be withheld.
	Outcome string `json:"outcome"`
	// Code is required with "abstained" and allowed with nothing else. Reason, below
	// Code, is optional. The blocks go with "verified" only.
	Code           string                       `json:"code,omitempty"`
	Reason         string                       `json:"reason,omitempty"`
	TenantScope    *AkumaPolicyTestTenantScope  `json:"tenantScope,omitempty"`
	Reporting      *AkumaPolicyTestReporting    `json:"reporting,omitempty"`
	ColumnMetadata []AkumaPolicyTestColumn      `json:"columnMetadata,omitempty"`
	RowBound       *AkumaPolicyTestRowBound     `json:"rowBound,omitempty"`
	ScopeSummary   *AkumaPolicyTestScopeSummary `json:"scopeSummary,omitempty"`
}

// AkumaPolicyTestTenantScope is compared with AkumaTenantScopeReceipt.
type AkumaPolicyTestTenantScope struct {
	Mode                  string `json:"mode,omitempty"`
	ScopedTables          *int   `json:"scopedTables,omitempty"`
	SharedReferenceTables *int   `json:"sharedReferenceTables,omitempty"`
	RLSArmed              *bool  `json:"rlsArmed,omitempty"`
	Checker               string `json:"checker,omitempty"`
}

// AkumaPolicyTestReporting is compared with AkumaReportingReceipt.
type AkumaPolicyTestReporting struct {
	Checker      string                         `json:"checker,omitempty"`
	Timezone     string                         `json:"timezone,omitempty"`
	ContractHash string                         `json:"contractHash,omitempty"`
	Rules        *AkumaPolicyTestReportingRules `json:"rules,omitempty"`
}

// AkumaPolicyTestReportingRules lists all of the Measures, in any order.
type AkumaPolicyTestReportingRules struct {
	RequiredFilters *int      `json:"requiredFilters,omitempty"`
	EnumColumns     *int      `json:"enumColumns,omitempty"`
	UnitColumns     *int      `json:"unitColumns,omitempty"`
	Measures        *[]string `json:"measures,omitempty"`
}

// AkumaPolicyTestColumn is compared with the AkumaColumnMetadata of its Name, or
// of its Index when it has no Name. Columns without an entry are not compared.
type AkumaPolicyTestColumn struct {
	Index     *int                   `json:"index,omitempty"`
	Name      string                 `json:"name,omitempty"`
	Table     string                 `json:"table,omitempty"`
	Column    string                 `json:"column,omitempty"`
	Aggregate string                 `json:"aggregate,omitempty"`
	Measure   string                 `json:"measure,omitempty"`
	Enum      *AkumaPolicyTestEnum   `json:"enum,omitempty"`
	Unit      *AkumaPolicyTestAmount `json:"unit,omitempty"`
}

// AkumaPolicyTestEnum can name some of the Values.
type AkumaPolicyTestEnum struct {
	Type   string            `json:"type,omitempty"`
	Values map[string]string `json:"values,omitempty"`
}

// AkumaPolicyTestAmount is compared with AkumaColumnUnit.
type AkumaPolicyTestAmount struct {
	Unit           string `json:"unit,omitempty"`
	Scale          *int   `json:"scale,omitempty"`
	CurrencyColumn string `json:"currencyColumn,omitempty"`
	Currency       string `json:"currency,omitempty"`
	CurrencyOutput string `json:"currencyOutput,omitempty"`
}

// AkumaPolicyTestRowBound is compared with AkumaRowBound. A replay adds no limit,
// so Source is "saved" for SQL that would verify.
type AkumaPolicyTestRowBound struct {
	Cap            *int64 `json:"cap,omitempty"`
	SQLLimit       *int64 `json:"sqlLimit,omitempty"`
	Source         string `json:"source,omitempty"`
	Probe          *bool  `json:"probe,omitempty"`
	ProbeRequested *bool  `json:"probeRequested,omitempty"`
	Offset         *int64 `json:"offset,omitempty"`
}

// AkumaPolicyTestScopeSummary is compared with AkumaScopeSummary. Reads and
// Grouping list everything, in any order, and Units everything in its order.
// Filters can name some of the filters.
type AkumaPolicyTestScopeSummary struct {
	Detail   string                         `json:"detail,omitempty"`
	Complete *bool                          `json:"complete,omitempty"`
	Timezone string                         `json:"timezone,omitempty"`
	Tenant   *AkumaPolicyTestSummaryTenant  `json:"tenant,omitempty"`
	Reads    *[]AkumaPolicyTestSummaryRead  `json:"reads,omitempty"`
	Filters  []AkumaPolicyTestSummaryFilter `json:"filters,omitempty"`
	Grouping *[]AkumaPolicyTestSummaryGroup `json:"grouping,omitempty"`
	Units    *[]AkumaPolicyTestSummaryUnit  `json:"units,omitempty"`
	Limit    *AkumaPolicyTestSummaryLimit   `json:"limit,omitempty"`
}

// AkumaPolicyTestSummaryTenant is compared with AkumaScopeSummaryTenant.
type AkumaPolicyTestSummaryTenant struct {
	State string `json:"state,omitempty"`
	RLS   *bool  `json:"rls,omitempty"`
}

// AkumaPolicyTestSummaryRead is a table that the SQL reads. Table and Role are
// required.
type AkumaPolicyTestSummaryRead struct {
	Table     string `json:"table"`
	Role      string `json:"role"`
	Instances *int   `json:"instances,omitempty"`
}

// AkumaPolicyTestSummaryFilter is compared with AkumaScopeSummaryFilter.
type AkumaPolicyTestSummaryFilter struct {
	Kind          string                          `json:"kind,omitempty"`
	AppliesTo     string                          `json:"appliesTo,omitempty"`
	Table         string                          `json:"table,omitempty"`
	TenantSchema  *bool                           `json:"tenantSchema,omitempty"`
	Column        string                          `json:"column,omitempty"`
	Operator      string                          `json:"operator,omitempty"`
	Values        []AkumaPolicyTestSummaryLiteral `json:"values,omitempty"`
	Period        *AkumaPolicyTestSummaryPeriod   `json:"period,omitempty"`
	Test          string                          `json:"test,omitempty"`
	Expression    string                          `json:"expression,omitempty"`
	Polarity      string                          `json:"polarity,omitempty"`
	ExcludesEmpty *bool                           `json:"excludesEmpty,omitempty"`
}

// AkumaPolicyTestSummaryLiteral is compared with AkumaScopeSummaryLiteral.
type AkumaPolicyTestSummaryLiteral struct {
	Type       string  `json:"type,omitempty"`
	Literal    *string `json:"literal,omitempty"`
	Suppressed *bool   `json:"suppressed,omitempty"`
	Code       string  `json:"code,omitempty"`
	Label      string  `json:"label,omitempty"`
}

// AkumaPolicyTestSummaryPeriod is compared with AkumaScopeSummaryPeriod.
type AkumaPolicyTestSummaryPeriod struct {
	Name     string `json:"name,omitempty"`
	Count    *int64 `json:"count,omitempty"`
	Unit     string `json:"unit,omitempty"`
	AndLater *bool  `json:"andLater,omitempty"`
}

// AkumaPolicyTestSummaryGroup is compared with AkumaScopeSummaryGroup.
type AkumaPolicyTestSummaryGroup struct {
	Table        string `json:"table,omitempty"`
	TenantSchema *bool  `json:"tenantSchema,omitempty"`
	Column       string `json:"column,omitempty"`
	Bucket       string `json:"bucket,omitempty"`
	Calculated   *bool  `json:"calculated,omitempty"`
}

// AkumaPolicyTestSummaryUnit is compared with AkumaScopeSummaryUnit.
type AkumaPolicyTestSummaryUnit struct {
	Position         *int   `json:"position,omitempty"`
	Unit             string `json:"unit,omitempty"`
	Aggregate        string `json:"aggregate,omitempty"`
	CurrencyPosition *int   `json:"currencyPosition,omitempty"`
	Currency         string `json:"currency,omitempty"`
}

// AkumaPolicyTestSummaryLimit is compared with AkumaScopeSummaryLimit.
type AkumaPolicyTestSummaryLimit struct {
	Rows     *int64 `json:"rows,omitempty"`
	SQLLimit *int64 `json:"sqlLimit,omitempty"`
	Source   string `json:"source,omitempty"`
	Probe    *bool  `json:"probe,omitempty"`
	Offset   *int64 `json:"offset,omitempty"`
}

// AkumaPolicyReplayEngine is the engine of the server. Run your checks again when
// ConformanceDigest changes. Origin is set in a report only.
type AkumaPolicyReplayEngine struct {
	Origin            string `json:"origin,omitempty"`
	Version           string `json:"version"`
	ConformanceDigest string `json:"conformanceDigest"`
}

// AkumaPolicyReplayReport is the result of a run. It is no receipt, and no runner
// of this SDK takes it.
type AkumaPolicyReplayReport struct {
	Schema      string                   `json:"schema"`
	GeneratedAt string                   `json:"generatedAt"`
	Detail      string                   `json:"detail"`
	Engine      AkumaPolicyReplayEngine  `json:"engine"`
	Target      AkumaPolicyReplayTarget  `json:"target"`
	Baseline    *AkumaPolicyReplayTarget `json:"baseline,omitempty"`
	// InputChanges says which inputs of Target differ from those of Baseline.
	InputChanges *AkumaPolicyReplayInputChanges `json:"inputChanges,omitempty"`
	Summary      AkumaPolicyReplaySummary       `json:"summary"`
	// Cases has one entry for each check, in the order of the request.
	Cases           []AkumaPolicyReplayCase `json:"cases"`
	ReportTruncated bool                    `json:"reportTruncated"`
	// Limitations is what the result does not say. Show these sentences with it.
	Limitations []string `json:"limitations"`
}

// AkumaPolicyReplayTarget is a policy with everything its checks were judged
// against. State is "available" when the policy is in force. A "revision" whose
// reporting contract has changed since is "companion_unavailable", and no check of it
// has a verdict.
type AkumaPolicyReplayTarget struct {
	Kind           string                  `json:"kind"`
	State          string                  `json:"state"`
	Dialect        string                  `json:"dialect"`
	PolicyRevision *int64                  `json:"policyRevision"`
	PolicyDigest   *string                 `json:"policyDigest"`
	ContractHash   *string                 `json:"contractHash"`
	ContractSource string                  `json:"contractSource"`
	SchemaDigest   *string                 `json:"schemaDigest"`
	ConfigDigest   *string                 `json:"configDigest"`
	Problems       []AkumaPolicyReplayNote `json:"problems,omitempty"`
	Warnings       []AkumaPolicyReplayNote `json:"warnings,omitempty"`
}

// AkumaPolicyReplayNote is a problem or a warning of a policy, a contract or a
// schema. A redacted report has the Count of each Code. A full one has every note
// with its Path and Detail.
type AkumaPolicyReplayNote struct {
	Code   string `json:"code"`
	Count  int    `json:"count,omitempty"`
	Path   string `json:"path,omitempty"`
	Detail string `json:"detail,omitempty"`
}

type AkumaPolicyReplayInputChanges struct {
	Policy   bool `json:"policy"`
	Contract bool `json:"contract"`
	Schema   bool `json:"schema"`
}

// AkumaPolicyReplaySummary counts the checks. State is "passed", "failed",
// "regressed", "incomplete", "empty", "unavailable" or "invalid". Only "passed"
// says that every check is as you expect: treat every other value as no.
type AkumaPolicyReplaySummary struct {
	State       string                   `json:"state"`
	Total       int                      `json:"total"`
	Passed      int                      `json:"passed"`
	Failed      int                      `json:"failed"`
	Unevaluated int                      `json:"unevaluated"`
	Classes     AkumaPolicyReplayClasses `json:"classes"`
}

type AkumaPolicyReplayClasses struct {
	Exposed  int `json:"exposed"`
	Lost     int `json:"lost"`
	Changed  int `json:"changed"`
	Stale    int `json:"stale"`
	Fixed    int `json:"fixed"`
	Mismatch int `json:"mismatch"`
	None     int `json:"none"`
}

// AkumaPolicyReplayCase is the result of one check. The members after Mismatches
// are set in a full report only.
type AkumaPolicyReplayCase struct {
	Ordinal int    `json:"ordinal"` // the position in the request, from 1
	Verdict string `json:"verdict"` // "pass", "fail" or "unevaluated"
	// Classification "exposed", for example, is SQL that must be withheld and would
	// verify.
	Classification       string                      `json:"classification"`
	Expected             AkumaPolicyReplayOutcome    `json:"expected"`
	Actual               AkumaPolicyReplayOutcome    `json:"actual"`
	BaselineActual       *AkumaPolicyReplayOutcome   `json:"baselineActual,omitempty"`
	BaselineUnavailable  bool                        `json:"baselineUnavailable,omitempty"`
	BaselineAlsoVerified bool                        `json:"baselineAlsoVerified,omitempty"`
	Mismatches           []AkumaPolicyReplayMismatch `json:"mismatches"`
	ID                   string                      `json:"id,omitempty"`
	Title                string                      `json:"title,omitempty"`
	SQL                  string                      `json:"sql,omitempty"`
	SQLSHA256            string                      `json:"sqlSha256,omitempty"`
	Tenant               *AkumaPolicyTestTenant      `json:"tenant,omitempty"`
	Asserted             json.RawMessage             `json:"asserted,omitempty"`
}

// AkumaPolicyReplayOutcome is what a statement must get or got. Outcome
// "unevaluated" is no verdict, and Reason says why.
type AkumaPolicyReplayOutcome struct {
	Outcome     string `json:"outcome"`
	Code        string `json:"code,omitempty"`
	Reason      string `json:"reason,omitempty"`
	BlockReason string `json:"blockReason,omitempty"`
}

// AkumaPolicyReplayMismatch is a member that differs. Path is a JSON pointer into
// the expectation. Only a full report has the values.
type AkumaPolicyReplayMismatch struct {
	Path     string          `json:"path"`
	Expected json.RawMessage `json:"expected,omitempty"`
	Actual   json.RawMessage `json:"actual,omitempty"`
}

// The bodies as they are sent. ReportingContract tells "leave the member out"
// (nil) from "none" (a pointer to nil).
type (
	policyReplayTargetBody struct {
		Kind              string                   `json:"kind"`
		Policy            *AkumaTenantPolicyInput  `json:"policy,omitempty"`
		ReportingContract **AkumaReportingContract `json:"reportingContract,omitempty"`
		DraftID           string                   `json:"draftId,omitempty"`
		DraftVersion      int64                    `json:"draftVersion,omitempty"`
		PolicyRevision    int64                    `json:"policyRevision,omitempty"`
		ClearTableScopes  *bool                    `json:"clearTableScopes,omitempty"`
	}
	policyReplayBody struct {
		Target   policyReplayTargetBody `json:"target"`
		Cases    AkumaPolicyReplayCases `json:"cases"`
		Baseline string                 `json:"baseline,omitempty"`
		Detail   string                 `json:"detail,omitempty"`
	}
	policyReplayBundleBody struct {
		Dialect           SQLDialect                 `json:"dialect"`
		Schema            AkumaPolicyReplaySchema    `json:"schema"`
		Policy            *AkumaTenantPolicyInput    `json:"policy"`
		ReportingContract *AkumaReportingContract    `json:"reportingContract,omitempty"`
		Cases             []AkumaPolicyTestCaseInput `json:"cases"`
		Pin               *AkumaPolicyReplayPin      `json:"pin,omitempty"`
		Detail            string                     `json:"detail,omitempty"`
	}
)

func (req *AkumaPolicyReplayRequest) body() (*policyReplayBody, bool) {
	if req == nil || !req.Cases.valid() || !validReplayDetail(req.Detail) || req.Baseline != "" && req.Baseline != "live" {
		return nil, false
	}
	// A member that the kind does not use is refused, so that nobody takes it for
	// something that was tried.
	t := req.Target
	contract, none := t.ReportingContract, t.WithoutReportingContract
	target := policyReplayTargetBody{Kind: t.Kind}
	switch t.Kind {
	case "live":
	case "candidate":
		if t.Policy == nil || !t.Policy.valid() || contract != nil && none {
			return nil, false
		}
		target.Policy = t.Policy
		if contract != nil || none {
			target.ReportingContract = &contract
		}
		t.Policy, t.ReportingContract, t.WithoutReportingContract = nil, nil, false
	case "draft":
		if akumaAnyBlank(t.DraftID) || t.DraftVersion < 0 {
			return nil, false
		}
		target.DraftID, target.DraftVersion = t.DraftID, t.DraftVersion
		t.DraftID, t.DraftVersion = "", 0
	case "revision", "restore_preview":
		if t.PolicyRevision < 1 {
			return nil, false
		}
		target.PolicyRevision, t.PolicyRevision = t.PolicyRevision, 0
		if t.Kind == "restore_preview" {
			target.ClearTableScopes, t.ClearTableScopes = t.ClearTableScopes, nil
		}
	default:
		return nil, false
	}
	if t != (AkumaPolicyReplayRequestTarget{Kind: t.Kind}) {
		return nil, false
	}
	return &policyReplayBody{Target: target, Cases: req.Cases, Baseline: req.Baseline, Detail: req.Detail}, true
}

func (cases AkumaPolicyReplayCases) valid() bool {
	return cases.Kind == "inline" && validReplayItems(cases.Items) || cases.Kind == "saved" && cases.Items == nil
}

func (bundle *AkumaPolicyReplayBundle) body() (*policyReplayBundleBody, bool) {
	if bundle == nil || akumaAnyBlank(string(bundle.Dialect)) || bundle.Policy == nil || !bundle.Policy.valid() || !validReplayItems(bundle.Cases) || !validReplayDetail(bundle.Detail) {
		return nil, false
	}
	// Only what a check can read. Descriptions and examples stay here.
	tables := make([]AkumaTable, len(bundle.Schema.Tables))
	for i, table := range bundle.Schema.Tables {
		table.Description = ""
		table.Columns = append([]AkumaColumn{}, table.Columns...)
		for j := range table.Columns {
			table.Columns[j].Description, table.Columns[j].Examples = "", nil
		}
		tables[i] = table
	}
	return &policyReplayBundleBody{
		Dialect: bundle.Dialect, Schema: AkumaPolicyReplaySchema{KeyEvidence: bundle.Schema.KeyEvidence, Tables: tables}, Policy: bundle.Policy,
		ReportingContract: bundle.ReportingContract, Cases: bundle.Cases, Pin: bundle.Pin, Detail: bundle.Detail,
	}, true
}

// validReplayItems leaves the checks themselves to the server, which says what is
// wrong with one, and where.
func validReplayItems(cases []AkumaPolicyTestCaseInput) bool {
	return len(cases) > 0 && len(cases) <= policyReplayMaxCases
}

func validReplayDetail(detail string) bool {
	return detail == "" || detail == "redacted" || detail == "full"
}

// ReplayPolicy runs checks against the source's stored tenant policy, or against
// another one that req.Target names, with an owner's key. Nothing is stored, and no SQL runs on any
// database. A report that comes back says nothing by itself: read Summary.State.
// The problems of a refused request are in KaizenError.Data. A large run can take
// up to 40 seconds, which is longer than the default timeout of the client.
func (c *AkumaClient) ReplayPolicy(ctx context.Context, sourceID string, req *AkumaPolicyReplayRequest) (*AkumaPolicyReplayReport, error) {
	path, err := akumaTenantPath(sourceID, "policy-replay")
	if err != nil {
		return nil, err
	}
	body, ok := req.body()
	if !ok {
		return nil, invalidReplayRequest()
	}
	data, err := c.http.post(ctx, path, body)
	if err != nil {
		return nil, err
	}
	cases := len(body.Cases.Items)
	if body.Cases.Kind == "saved" {
		cases = policyReplaySavedCases
	}
	return parsePolicyReplayReport(data, cases, body.Baseline != "", body.Detail)
}

// EvaluatePolicyReplay runs checks against a schema, a policy and a reporting
// contract that the request brings. The bundle is sent to Kaizen for the run and
// is not stored. See ReplayPolicy.
func (c *AkumaClient) EvaluatePolicyReplay(ctx context.Context, bundle *AkumaPolicyReplayBundle) (*AkumaPolicyReplayReport, error) {
	body, ok := bundle.body()
	if !ok {
		return nil, invalidReplayRequest()
	}
	data, err := c.http.post(ctx, "/v1/akuma/policy-replay/evaluate", body)
	if err != nil {
		return nil, err
	}
	return parsePolicyReplayReport(data, len(body.Cases), false, body.Detail)
}

// GetPolicyReplayEngine reads which engine runs the checks on the server.
func (c *AkumaClient) GetPolicyReplayEngine(ctx context.Context) (*AkumaPolicyReplayEngine, error) {
	data, err := c.http.get(ctx, "/v1/akuma/policy-replay/engine")
	if err != nil {
		return nil, err
	}
	var engine AkumaPolicyReplayEngine
	if _, ok := akumaRawMembers(data); !ok || !akumaUnmarshalExact(data, &engine) || akumaAnyBlank(engine.Version) || !policyReplayDigest.MatchString(engine.ConformanceDigest) {
		return nil, &KaizenError{Message: "invalid policy replay engine response", Code: "INVALID_RESPONSE", Data: parseAPIErrorData(data)}
	}
	return &engine, nil
}

func invalidReplayRequest() *KaizenError {
	return &KaizenError{Message: "invalid policy replay request", Code: "INVALID_REQUEST"}
}

// parsePolicyReplayReport reads the report of a run with so many checks. Members
// and values that a later server adds are fine.
func parsePolicyReplayReport(data []byte, cases int, baseline bool, detail string) (*AkumaPolicyReplayReport, error) {
	if detail == "" {
		detail = "redacted"
	}
	var report AkumaPolicyReplayReport
	if !decodePolicyReplayReport(data, baseline, &report) || report.Detail != detail || report.Cases == nil || len(report.Cases) != cases && cases != policyReplaySavedCases || (report.Baseline != nil) != baseline || !report.consistent() {
		return nil, &KaizenError{Message: "invalid policy replay report", Code: "INVALID_RESPONSE"}
	}
	return &report, nil
}

// decodePolicyReplayReport refuses a report without a member that the checks
// below read as zero, and one that has a baseline which nobody asked for, or
// not the one that was. A null baseline is a member too, and decodes to nil.
func decodePolicyReplayReport(data []byte, baseline bool, report *AkumaPolicyReplayReport) bool {
	var summary, classes map[string]json.RawMessage
	var truncated bool
	var counts [10]int
	members, ok := akumaRawMembers(data)
	_, compared := members["baseline"]
	return ok && compared == baseline && akumaUnmarshalExact(data, report) &&
		akumaDecodeExact(members, map[string]interface{}{"summary": &summary, "reportTruncated": &truncated}) &&
		akumaDecodeExact(summary, map[string]interface{}{"passed": &counts[0], "failed": &counts[1], "unevaluated": &counts[2], "classes": &classes}) &&
		akumaDecodeExact(classes, map[string]interface{}{"exposed": &counts[3], "lost": &counts[4], "changed": &counts[5], "stale": &counts[6],
			"fixed": &counts[7], "mismatch": &counts[8], "none": &counts[9]})
}

func (target *AkumaPolicyReplayTarget) valid() bool {
	return !akumaAnyBlank(target.Kind, target.State, target.Dialect, target.ContractSource)
}

func (r *AkumaPolicyReplayReport) consistent() bool {
	s := r.Summary
	if r.Schema != policyReplaySchema || !r.Target.valid() || r.Baseline != nil && !r.Baseline.valid() || r.Limitations == nil || akumaAnyBlank(r.Limitations...) ||
		akumaAnyBlank(r.GeneratedAt, r.Engine.Origin, r.Engine.Version, r.Engine.ConformanceDigest, s.State) || s.Total != len(r.Cases) {
		return false
	}
	for _, count := range []int{s.Passed, s.Failed, s.Unevaluated, s.Classes.Exposed, s.Classes.Lost, s.Classes.Changed, s.Classes.Stale, s.Classes.Fixed, s.Classes.Mismatch, s.Classes.None} {
		if count < 0 {
			return false
		}
	}
	passed := 0
	for i, tc := range r.Cases {
		if tc.Ordinal != i+1 || akumaAnyBlank(tc.Verdict, tc.Classification, tc.Expected.Outcome, tc.Actual.Outcome) || tc.Mismatches == nil {
			return false
		}
		for _, mismatch := range tc.Mismatches {
			if akumaAnyBlank(mismatch.Path) {
				return false
			}
		}
		if tc.Verdict == "pass" {
			passed++
		}
	}
	// A caller that reads only the state must not be told more than the checks say.
	return s.State != "passed" || s.Total != 0 && passed == s.Total && s.Passed == s.Total && s.Failed == 0 && s.Unevaluated == 0 && !r.ReportTruncated
}
