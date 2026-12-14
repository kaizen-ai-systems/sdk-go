package kaizen

import "encoding/json"

// SQLDialect represents a database dialect.
type SQLDialect string

const (
	DialectPostgres  SQLDialect = "postgres"
	DialectMySQL     SQLDialect = "mysql"
	DialectSnowflake SQLDialect = "snowflake"
	DialectBigQuery  SQLDialect = "bigquery"
)

// QueryMode represents the query mode for Akuma.
type QueryMode string

const (
	ModeSQLOnly       QueryMode = "sql-only"
	ModeSQLAndResults QueryMode = "sql-and-results"
	ModeExplain       QueryMode = "explain"
)

// AkumaSourceStatus is the persisted source sync state.
type AkumaSourceStatus string

const (
	AkumaSourceStatusSyncing        AkumaSourceStatus = "syncing"
	AkumaSourceStatusActive         AkumaSourceStatus = "active"
	AkumaSourceStatusError          AkumaSourceStatus = "error"
	AkumaSourceStatusSchemaTooLarge AkumaSourceStatus = "schema_too_large"
)

// Guardrails contains security constraints for queries.
type Guardrails struct {
	ReadOnly bool `json:"readOnly,omitempty"`
	// AllowTables restricts canonical physical names in all modes (empty disables).
	// Nonempty requires postgres/mysql extraction; unsupported SQL fails closed.
	// Qualification is exact; unquoted Postgres entries fold, quoted entries are
	// byte-exact, and MySQL is case-sensitive. See https://www.kaizenaisystems.com/docs for limits.
	AllowTables []string `json:"allowTables,omitempty"`
	DenyTables  []string `json:"denyTables,omitempty"`
	DenyColumns []string `json:"denyColumns,omitempty"`
	MaxRows     int      `json:"maxRows,omitempty"`
	TimeoutSecs int      `json:"timeoutSecs,omitempty"`
}

// AkumaQueryRequest is the request for Akuma query.
type AkumaQueryRequest struct {
	MetricAction string      `json:"metricAction,omitempty"`
	Dialect      SQLDialect  `json:"dialect"`
	Prompt       string      `json:"prompt"`
	Mode         QueryMode   `json:"mode,omitempty"`
	MaxRows      int         `json:"maxRows,omitempty"`
	SourceID     string      `json:"sourceId,omitempty"`
	Guardrails   *Guardrails `json:"guardrails,omitempty"`
}

// AkumaQueryResponse is the response from Akuma query.
type AkumaQueryResponse struct {
	SQL         string                   `json:"sql"`
	Rows        []map[string]interface{} `json:"rows,omitempty"`
	Explanation string                   `json:"explanation,omitempty"`
	Tables      []string                 `json:"tables,omitempty"`
	Warnings    []string                 `json:"warnings,omitempty"`
	Error       string                   `json:"error,omitempty"`
}

// AkumaInteractiveQueryStatus is the state returned by the interactive query protocol.
// The status field is x-extensible-enum on the server; clients should treat
// unknown values as forward-compat passthrough using RawResponse.
type AkumaInteractiveQueryStatus string

const (
	AkumaInteractiveQueryStatusCompleted          AkumaInteractiveQueryStatus = "completed"
	AkumaInteractiveQueryStatusRejected           AkumaInteractiveQueryStatus = "rejected"
	AkumaInteractiveQueryStatusNeedsClarification AkumaInteractiveQueryStatus = "needs_clarification"
	// AkumaInteractiveQueryStatusAbstained (Kai v1, only when confirmed lookup
	// decodes were enabled when the query executed; a clarification replay can
	// return it later) withholds an answer that depended on a confirmed meaning
	// the server could not prove: no Result, Clarification or Provenance, with
	// ConfirmedSemantics empty and DriftedSemantics set. Its only Result is an
	// oversized clarification replay's placeholder: exactly an empty SQL and
	// non-empty Warnings.
	AkumaInteractiveQueryStatusAbstained AkumaInteractiveQueryStatus = "abstained"
)

// AkumaClarificationOption is one disambiguation choice presented in a
// needs_clarification response. ID is the stable identifier the caller passes
// back as OptionID on the consume request.
type AkumaClarificationOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// AkumaClarification is the structured payload returned alongside a
// needs_clarification status. ClarificationToken is opaque; clients must echo
// it verbatim on the consume call.
type AkumaClarification struct {
	Kind               string                     `json:"kind,omitempty"`
	MetricCandidates   []AkumaMetricCandidate     `json:"metricCandidates,omitempty"`
	ClarificationToken string                     `json:"clarificationToken"`
	Question           string                     `json:"question"`
	Options            []AkumaClarificationOption `json:"options"`
	ExpiresAt          string                     `json:"expiresAt"`
}

// AkumaInteractiveQueryResponse is the response from the interactive Akuma
// query protocol. Either Result (completed/rejected) or Clarification
// (needs_clarification) is set; future statuses pass through RawResponse only.
// Provenance is present only on completed results that carry executed SQL.
type AkumaInteractiveQueryResponse struct {
	Metric        *AkumaMetric                `json:"metric,omitempty"`
	Status        AkumaInteractiveQueryStatus `json:"status"`
	Result        *AkumaQueryResponse         `json:"result,omitempty"`
	Clarification *AkumaClarification         `json:"clarification,omitempty"`
	Provenance    *AkumaProvenance            `json:"provenance,omitempty"`
	// ConfirmedSemantics and DriftedSemantics are set, possibly empty, on
	// completed, rejected and abstained envelopes executed while confirmed
	// lookup decodes were enabled, and nil when the server omits them.
	ConfirmedSemantics []AkumaConfirmedSemantic    `json:"confirmedSemantics,omitempty"`
	DriftedSemantics   []AkumaConfirmedDecodeDrift `json:"driftedSemantics,omitempty"`
	RawResponse        map[string]json.RawMessage  `json:"-"`
}

// MarshalJSON keeps a present-but-empty confirmed-decode array as [] so a
// re-encoded enabled response is not mistaken for a flag-off one; a nil
// array stays omitted.
func (r AkumaInteractiveQueryResponse) MarshalJSON() ([]byte, error) {
	type plain AkumaInteractiveQueryResponse
	out := struct {
		plain
		ConfirmedSemantics *[]AkumaConfirmedSemantic    `json:"confirmedSemantics,omitempty"`
		DriftedSemantics   *[]AkumaConfirmedDecodeDrift `json:"driftedSemantics,omitempty"`
	}{plain: plain(r)}
	if r.ConfirmedSemantics != nil {
		out.ConfirmedSemantics = &r.ConfirmedSemantics
	}
	if r.DriftedSemantics != nil {
		out.DriftedSemantics = &r.DriftedSemantics
	}
	return json.Marshal(out)
}

// AkumaProvenanceFidelity reports how the provenance facts were derived. The
// field is x-extensible-enum on the server; treat unknown values as limited.
type AkumaProvenanceFidelity string

const (
	// AkumaProvenanceFidelityFull: parser-backed extraction succeeded
	// (postgres/mysql) — joins, filters, projections, and aggregations are
	// deterministic facts of the executed SQL.
	AkumaProvenanceFidelityFull AkumaProvenanceFidelity = "full"
	// AkumaProvenanceFidelityLimited: generation-metadata fallback (other
	// dialects, or parser failure). Parsed-fact arrays are empty; tables come
	// from generation metadata. Do not present as equivalent to full.
	AkumaProvenanceFidelityLimited AkumaProvenanceFidelity = "limited"
)

// AkumaProvenance is the structured, server-derived explanation of how a
// completed result was produced. Arrays are always present (possibly empty).
type AkumaProvenance struct {
	ProvenanceFidelity AkumaProvenanceFidelity     `json:"provenanceFidelity"`
	Dialect            string                      `json:"dialect"`
	Tables             []string                    `json:"tables"`
	Joins              []AkumaProvenanceJoin       `json:"joins"`
	Filters            []AkumaProvenanceFilter     `json:"filters"`
	Projections        []AkumaProvenanceProjection `json:"projections"`
	Aggregations       AkumaProvenanceAggregations `json:"aggregations"`
	Warnings           []AkumaProvenanceWarning    `json:"warnings"`
}

// AkumaProvenanceJoin is one join recovered from the executed SQL.
type AkumaProvenanceJoin struct {
	Type      string `json:"type"`
	Left      string `json:"left,omitempty"`
	Right     string `json:"right,omitempty"`
	Condition string `json:"condition,omitempty"`
}

// AkumaProvenanceFilter is one WHERE/HAVING predicate recovered from the
// executed SQL.
type AkumaProvenanceFilter struct {
	Clause     string `json:"clause"`
	Expression string `json:"expression"`
}

// AkumaProvenanceProjection is one select-list entry recovered from the
// executed SQL.
type AkumaProvenanceProjection struct {
	Expression string `json:"expression"`
	Alias      string `json:"alias,omitempty"`
}

// AkumaProvenanceAggregations carries the grouping shape of the executed SQL.
type AkumaProvenanceAggregations struct {
	GroupBy   []string `json:"groupBy"`
	Functions []string `json:"functions"`
}

// AkumaProvenanceWarning is an enumerated server-side provenance warning.
// Known categories: parser_extraction_failed, dialect_provenance_limited,
// statement_shape_unsupported; the set is additive over time.
type AkumaProvenanceWarning struct {
	Category string `json:"category"`
	Detail   string `json:"detail,omitempty"`
}

// normalizeAkumaProvenance enforces the contract's "arrays are always present
// (possibly empty)" shape on a decoded payload, so callers can range/index
// without nil checks.
func normalizeAkumaProvenance(p *AkumaProvenance) {
	if p.Tables == nil {
		p.Tables = []string{}
	}
	if p.Joins == nil {
		p.Joins = []AkumaProvenanceJoin{}
	}
	if p.Filters == nil {
		p.Filters = []AkumaProvenanceFilter{}
	}
	if p.Projections == nil {
		p.Projections = []AkumaProvenanceProjection{}
	}
	if p.Warnings == nil {
		p.Warnings = []AkumaProvenanceWarning{}
	}
	if p.Aggregations.GroupBy == nil {
		p.Aggregations.GroupBy = []string{}
	}
	if p.Aggregations.Functions == nil {
		p.Aggregations.Functions = []string{}
	}
}

// AkumaInteractiveConsumeRequest carries the consume-side fields. IdempotencyKey
// MUST be a non-empty string and is sent as the Idempotency-Key header. The
// field name mirrors the camelCase / snake_case naming in the TypeScript and
// Python SDKs (idempotencyKey / idempotency_key) for cross-SDK symmetry.
type AkumaInteractiveConsumeRequest struct {
	ClarificationToken string `json:"clarificationToken"`
	OptionID           string `json:"optionId"`
	IdempotencyKey     string `json:"-"`
}

// AkumaExplainResponse is the response from Akuma explain.
type AkumaExplainResponse struct {
	SQL         string `json:"sql"`
	Explanation string `json:"explanation"`
}

// AkumaColumn is a schema column definition for Akuma context.
type AkumaColumn struct {
	Name        string   `json:"name"`
	Type        string   `json:"type"`
	Nullable    bool     `json:"nullable,omitempty"`
	Description string   `json:"description,omitempty"`
	Examples    []string `json:"examples,omitempty"`
}

// AkumaForeignKey is a schema foreign key definition for Akuma context.
type AkumaForeignKey struct {
	Columns    []string `json:"columns"`
	RefTable   string   `json:"refTable"`
	RefColumns []string `json:"refColumns"`
}

// AkumaTable is a schema table definition for Akuma context.
type AkumaTable struct {
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Columns     []AkumaColumn     `json:"columns"`
	PrimaryKey  []string          `json:"primaryKey,omitempty"`
	ForeignKeys []AkumaForeignKey `json:"foreignKeys,omitempty"`
}

// AkumaSchemaRequest persists a manual schema source.
type AkumaSchemaRequest struct {
	SourceID string       `json:"sourceId,omitempty"`
	Name     string       `json:"name,omitempty"`
	Dialect  SQLDialect   `json:"dialect"`
	Version  string       `json:"version,omitempty"`
	Tables   []AkumaTable `json:"tables"`
}

// AkumaCreateSourceRequest creates a live source.
type AkumaCreateSourceRequest struct {
	Name             string     `json:"name"`
	Dialect          SQLDialect `json:"dialect"`
	TargetSchemas    []string   `json:"targetSchemas,omitempty"`
	ConnectionString string     `json:"connectionString"`
}

// AkumaSourceAdmissionMode is the reported source admission posture.
type AkumaSourceAdmissionMode string

const (
	AkumaSourceAdmissionModeFull          AkumaSourceAdmissionMode = "full"
	AkumaSourceAdmissionModeProbeAssisted AkumaSourceAdmissionMode = "probe_assisted"
	AkumaSourceAdmissionModeUnknown       AkumaSourceAdmissionMode = "unknown"
)

// AkumaSource is a persisted Akuma source.
type AkumaSource struct {
	ID                string                   `json:"id"`
	Name              string                   `json:"name"`
	Dialect           SQLDialect               `json:"dialect"`
	IsManual          bool                     `json:"isManual"`
	TargetSchemas     []string                 `json:"targetSchemas"`
	Status            AkumaSourceStatus        `json:"status"`
	LastError         string                   `json:"lastError,omitempty"`
	LastSyncedAt      string                   `json:"lastSyncedAt,omitempty"`
	CreatedAt         string                   `json:"createdAt"`
	UpdatedAt         string                   `json:"updatedAt"`
	AdmissionMode     AkumaSourceAdmissionMode `json:"admissionMode,omitempty"`
	AboveCap          *bool                    `json:"aboveCap,omitempty"`
	TableCountVisible *int                     `json:"tableCountVisible,omitempty"`
}

// AkumaSourcesResponse is the response from list sources.
type AkumaSourcesResponse struct {
	Sources []AkumaSource `json:"sources"`
}

// AkumaSourceMutationResponse is the response from source mutations.
type AkumaSourceMutationResponse struct {
	Status   string       `json:"status"`
	SourceID string       `json:"sourceId,omitempty"`
	Source   *AkumaSource `json:"source,omitempty"`
	Tables   int          `json:"tables,omitempty"`
}

// AkumaSchemaResponse aliases the manual schema mutation response.
type AkumaSchemaResponse = AkumaSourceMutationResponse

// AkumaInteractiveQueryRequest aliases the original shared request type, so
// existing QueryInteractive callers remain source-compatible. Query omits the
// interactive-only MetricAction even when a shared request contains it.
type AkumaInteractiveQueryRequest = AkumaQueryRequest

type AkumaMetricRecipe struct {
	Table      string             `json:"table"`
	Measure    string             `json:"measure"`
	DateColumn string             `json:"dateColumn"`
	Filter     *AkumaMetricFilter `json:"filter"`
}
type AkumaMetricFilter struct {
	Column string `json:"column"`
	Keep   bool   `json:"keep"`
}
type AkumaMetricFieldStatus struct {
	Table   string `json:"table"`
	Measure string `json:"measure"`
	Date    string `json:"date"`
	Filter  string `json:"filter"`
}
type AkumaMetricCandidate struct {
	OptionID     string                 `json:"optionId"`
	Recipe       AkumaMetricRecipe      `json:"recipe"`
	FieldStatus  AkumaMetricFieldStatus `json:"fieldStatus"`
	SavedVersion *int                   `json:"savedVersion,omitempty"`
}
type AkumaMetricDefinition struct {
	ID          string                 `json:"id"`
	Term        string                 `json:"term"`
	Version     int                    `json:"version"`
	CreatedAt   string                 `json:"createdAt"`
	Recipe      AkumaMetricRecipe      `json:"recipe"`
	FieldStatus AkumaMetricFieldStatus `json:"fieldStatus"`
}
type AkumaMetricActive struct {
	ID           string `json:"id"`
	Version      int    `json:"version"`
	RecipeDigest string `json:"recipeDigest"`
}
type AkumaMetricMonth struct {
	Label        string `json:"label"`
	Start        string `json:"start"`
	EndExclusive string `json:"endExclusive"`
}
type AkumaMetricReadBackField struct {
	Field  string `json:"field"`
	Value  string `json:"value"`
	Status string `json:"status"`
}
type AkumaMetricReadBack struct {
	Fields      []AkumaMetricReadBackField `json:"fields"`
	Checked     []string                   `json:"checked"`
	NotVerified []string                   `json:"notVerified"`
}

// AkumaMetric is an additive annotation. Applied, then Reason, identify its
// executed/note/refusal member sets; callers handle unknown reasons generically.
type AkumaMetric struct {
	Applied            bool                 `json:"applied"`
	Reason             string               `json:"reason,omitempty"`
	Detail             string               `json:"detail,omitempty"`
	Term               string               `json:"term,omitempty"`
	DefinitionID       string               `json:"definitionId,omitempty"`
	Version            int                  `json:"version,omitempty"`
	Origin             string               `json:"origin,omitempty"`
	Recipe             *AkumaMetricRecipe   `json:"recipe,omitempty"`
	RecipeDigest       string               `json:"recipeDigest,omitempty"`
	SQLDigest          string               `json:"sqlDigest,omitempty"`
	Month              *AkumaMetricMonth    `json:"month,omitempty"`
	ReadBack           *AkumaMetricReadBack `json:"readBack,omitempty"`
	ComputedAt         string               `json:"computedAt,omitempty"`
	Status             string               `json:"status,omitempty"`
	ActiveAtCompletion *AkumaMetricActive   `json:"activeAtCompletion,omitempty"`
	CheckedAt          string               `json:"checkedAt,omitempty"`
	CanonicalPrompt    string               `json:"canonicalPrompt,omitempty"`
}

// AkumaCreateMetricDefinitionRequest has two forms: SourceID+ClarificationToken,
// or SourceID+Term+RestoreVersion+ExpectedActiveVersion. Restore always sends
// ExpectedActiveVersion, including nil as JSON null. The key is a header only.
type AkumaCreateMetricDefinitionRequest struct {
	SourceID              string
	ClarificationToken    string
	Term                  string
	RestoreVersion        int
	ExpectedActiveVersion *int
	IdempotencyKey        string
}
type AkumaCreateMetricDefinitionResponse struct {
	Definition        AkumaMetricDefinition `json:"definition"`
	SupersededVersion *int                  `json:"supersededVersion"`
}
type AkumaListMetricDefinitionsResponse struct {
	Definitions []AkumaMetricDefinition `json:"definitions"`
}
type AkumaForgetMetricDefinitionResponse struct {
	Definition AkumaMetricDefinition `json:"definition"`
}

// AkumaMetricCodeError describes only documented metric non-2xx payloads.
// Transport errors retain this code in KaizenError.Data, never KaizenError.Code.
type AkumaMetricCodeError struct {
	Error     string `json:"error"`
	Code      string `json:"code"`
	RequestID string `json:"request_id"`
}

// AkumaConfirmedSemantic is one confirmed decode whose every meaning-dependent
// use the final executed SQL was proven to apply. It is value-free.
type AkumaConfirmedSemantic struct {
	ID                    string `json:"id"`
	Version               int    `json:"version"`
	SourceSchema          string `json:"sourceSchema"`
	SourceTable           string `json:"sourceTable"`
	SourceColumn          string `json:"sourceColumn"`
	ProofKind             string `json:"proofKind"`
	ConfirmedBy           string `json:"confirmedBy"`
	ConfirmedAt           string `json:"confirmedAt"`
	PromotionRecordDigest string `json:"promotionRecordDigest"`
}

// AkumaConfirmedDecodeColumn is a confirmed physical source column.
type AkumaConfirmedDecodeColumn struct {
	SourceSchema string `json:"sourceSchema"`
	SourceTable  string `json:"sourceTable"`
	SourceColumn string `json:"sourceColumn"`
}

// AkumaConfirmedDecodeDrift is a confirmed decode that was not used, with a
// fixed, value-free Reason. ID is empty when the stored row was unreadable;
// Version and Target are set only once the row authenticated them. Handle
// unknown reasons generically.
type AkumaConfirmedDecodeDrift struct {
	ID      string                      `json:"id,omitempty"`
	Version *int                        `json:"version,omitempty"`
	Target  *AkumaConfirmedDecodeColumn `json:"target,omitempty"`
	Reason  string                      `json:"reason"`
}

// AkumaConfirmedDecodeTarget is a catalog-verified binding of a source column
// to its lookup table. ScopeColumn is empty for a scopeless lookup.
type AkumaConfirmedDecodeTarget struct {
	SourceSchema string `json:"sourceSchema"`
	SourceTable  string `json:"sourceTable"`
	SourceColumn string `json:"sourceColumn"`
	LookupSchema string `json:"lookupSchema"`
	LookupTable  string `json:"lookupTable"`
	CodeColumn   string `json:"codeColumn"`
	LabelColumn  string `json:"labelColumn"`
	ScopeColumn  string `json:"scopeColumn,omitempty"`
}

// AkumaConfirmedDecodeSelection carries the owner's confirmed meanings.
// CategoryOrScope is nil for a scopeless lookup.
type AkumaConfirmedDecodeSelection struct {
	CategoryOrScope *string           `json:"categoryOrScope"`
	CodeToMeaning   map[string]string `json:"codeToMeaning"`
}

// AkumaConfirmedDecodeDigests are the value-free digests of a decode.
// PromotionRecordDigest is set once confirmed; LookupDataSHA256 on a
// DataCompatible Check and on active decodes.
type AkumaConfirmedDecodeDigests struct {
	EvidenceDigest          string `json:"evidenceDigest"`
	ProposalDigest          string `json:"proposalDigest"`
	VerificationDigest      string `json:"verificationDigest"`
	PromotionRecordDigest   string `json:"promotionRecordDigest,omitempty"`
	ObjectSchemaFingerprint string `json:"objectSchemaFingerprint"`
	TargetBindingDigest     string `json:"targetBindingDigest"`
	LookupDataSHA256        string `json:"lookupDataSha256,omitempty"`
}

// AkumaConfirmedDecodeCheck is one value-free verifier check.
type AkumaConfirmedDecodeCheck struct {
	Name      string `json:"name"`
	Outcome   string `json:"outcome"`
	Reason    string `json:"reason"`
	Truncated bool   `json:"truncated"`
}

// AkumaConfirmedDecodeWarning is an advisory, value-free Check warning.
type AkumaConfirmedDecodeWarning struct {
	Code                  string   `json:"code"`
	AlternateLabelColumns []string `json:"alternateLabelColumns,omitempty"`
	CompetingScopeCount   int      `json:"competingScopeCount,omitempty"`
}

// AkumaCheckConfirmedDecodeRequest names a source column and the lookup table
// that decodes it. Every identifier is one unqualified catalog name.
type AkumaCheckConfirmedDecodeRequest struct {
	SourceSchema    string      `json:"sourceSchema"`
	SourceTable     string      `json:"sourceTable"`
	SourceColumn    string      `json:"sourceColumn"`
	LookupSchema    string      `json:"lookupSchema"`
	LookupTable     string      `json:"lookupTable"`
	CodeColumn      string      `json:"codeColumn"`
	LabelColumn     string      `json:"labelColumn"`
	ScopeColumn     string      `json:"scopeColumn,omitempty"`
	CategoryOrScope *string     `json:"categoryOrScope,omitempty"`
	Guardrails      *Guardrails `json:"guardrails,omitempty"`
}

// Check verdicts. Only DataCompatible stages a confirmable verification.
const (
	AkumaConfirmedDecodeVerdictDataCompatible = "DataCompatible"
	AkumaConfirmedDecodeVerdictContradicted   = "Contradicted"
	AkumaConfirmedDecodeVerdictInconclusive   = "Inconclusive"
)

// AkumaCheckConfirmedDecodeResponse is a Check verdict. A DataCompatible
// verdict sets VerificationID, ExpiresAt, ExpectedActiveVersion (0 when the
// column has no active decode), Target, Preview, Warnings (non-nil), Checks
// and Digests; Contradicted and Inconclusive set Reason, FailedCheck
// (possibly empty), Checks and, when the named columns resolved, Target.
type AkumaCheckConfirmedDecodeResponse struct {
	Verdict               string                         `json:"verdict"`
	VerificationID        string                         `json:"verificationId,omitempty"`
	ExpiresAt             string                         `json:"expiresAt,omitempty"`
	ExpectedActiveVersion *int                           `json:"expectedActiveVersion,omitempty"`
	Target                *AkumaConfirmedDecodeTarget    `json:"target,omitempty"`
	Preview               *AkumaConfirmedDecodeSelection `json:"preview,omitempty"`
	Warnings              []AkumaConfirmedDecodeWarning  `json:"warnings,omitempty"`
	Checks                []AkumaConfirmedDecodeCheck    `json:"checks"`
	Digests               *AkumaConfirmedDecodeDigests   `json:"digests,omitempty"`
	Reason                string                         `json:"reason,omitempty"`
	FailedCheck           string                         `json:"failedCheck,omitempty"`
}

// MarshalJSON re-encodes the verdict's wire shape: a non-nil Warnings (even
// empty) is emitted, and a refusal always carries failedCheck, even empty.
func (r AkumaCheckConfirmedDecodeResponse) MarshalJSON() ([]byte, error) {
	type plain AkumaCheckConfirmedDecodeResponse
	out := struct {
		plain
		Warnings    *[]AkumaConfirmedDecodeWarning `json:"warnings,omitempty"`
		FailedCheck *string                        `json:"failedCheck,omitempty"`
	}{plain: plain(r)}
	if r.Warnings != nil {
		out.Warnings = &r.Warnings
	}
	if r.FailedCheck != "" || r.Verdict == AkumaConfirmedDecodeVerdictContradicted || r.Verdict == AkumaConfirmedDecodeVerdictInconclusive {
		out.FailedCheck = &r.FailedCheck
	}
	return json.Marshal(out)
}

// AkumaConfirmConfirmedDecodeRequest confirms a DataCompatible Check.
// ExpectedActiveVersion is the Check's (0 when the column had none) and is
// always sent. IdempotencyKey is required and sent only as the
// Idempotency-Key header.
type AkumaConfirmConfirmedDecodeRequest struct {
	VerificationID        string `json:"verificationId"`
	ExpectedActiveVersion int    `json:"expectedActiveVersion"`
	IdempotencyKey        string `json:"-"`
}

// AkumaRevokeConfirmedDecodeRequest revokes the active version
// ExpectedActiveVersion (at least 1).
type AkumaRevokeConfirmedDecodeRequest struct {
	ExpectedActiveVersion int `json:"expectedActiveVersion"`
}

// AkumaConfirmedDecodeSummary is the value-free record of one confirmed
// decode version. Replayed is true on a same-key Confirm replay (HTTP 200).
type AkumaConfirmedDecodeSummary struct {
	ID                string                      `json:"id"`
	SourceID          string                      `json:"sourceId"`
	Version           int                         `json:"version"`
	SupersededVersion *int                        `json:"supersededVersion"`
	State             string                      `json:"state"`
	Replayed          bool                        `json:"replayed"`
	Target            AkumaConfirmedDecodeColumn  `json:"target"`
	ConfirmedAt       string                      `json:"confirmedAt"`
	EndedAt           string                      `json:"endedAt,omitempty"`
	EndReason         string                      `json:"endReason,omitempty"`
	Digests           AkumaConfirmedDecodeDigests `json:"digests"`
}

// AkumaConfirmedDecodeMutationResponse is the Confirm and Revoke body.
type AkumaConfirmedDecodeMutationResponse struct {
	ConfirmedDecode AkumaConfirmedDecodeSummary `json:"confirmedDecode"`
}

// AkumaActiveConfirmedDecode is one verified active decode, with the owner's
// confirmed meanings.
type AkumaActiveConfirmedDecode struct {
	ID          string                        `json:"id"`
	Version     int                           `json:"version"`
	ConfirmedAt string                        `json:"confirmedAt"`
	Target      AkumaConfirmedDecodeTarget    `json:"target"`
	Selection   AkumaConfirmedDecodeSelection `json:"selection"`
	Digests     AkumaConfirmedDecodeDigests   `json:"digests"`
}

// AkumaListConfirmedDecodesResponse lists a source's active and drifted
// decodes; both slices are non-nil.
type AkumaListConfirmedDecodesResponse struct {
	Active  []AkumaActiveConfirmedDecode `json:"active"`
	Drifted []AkumaConfirmedDecodeDrift  `json:"drifted"`
}

// AkumaConfirmedDecodeCodeError describes confirmed-decode non-2xx payloads.
// Transport errors retain the code in KaizenError.Data, never KaizenError.Code.
type AkumaConfirmedDecodeCodeError struct {
	Error     string `json:"error"`
	Code      string `json:"code"`
	RequestID string `json:"request_id"`
}
