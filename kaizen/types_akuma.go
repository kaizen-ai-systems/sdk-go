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
	// AllowTables restricts canonical physical names in all modes. An empty list
	// disables this check except on sample sources, which retain their two-table limit.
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
	// AkumaInteractiveQueryStatusAbstained withholds an answer when the server
	// cannot prove a confirmed meaning or tenant scope. Its only Result is an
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

// AkumaTenantPolicyInput configures a PostgreSQL source (connected or manual)
// or a manual MySQL source, which requires a nil RLSSessionSetting. Omit fields
// for the other mode. Table names are schema-qualified (database.table on MySQL).
type AkumaTenantPolicyInput struct {
	Mode                   string   `json:"mode"`
	TenantColumn           *string  `json:"tenantColumn,omitempty"`
	TenantValueType        *string  `json:"tenantValueType,omitempty"`
	RLSSessionSetting      *string  `json:"rlsSessionSetting,omitempty"`
	AllowedTables          []string `json:"allowedTables,omitempty"`
	SharedReferenceTables  []string `json:"sharedReferenceTables,omitempty"`
	TenantSchemaPrefix     *string  `json:"tenantSchemaPrefix,omitempty"`
	SharedReferenceSchemas []string `json:"sharedReferenceSchemas,omitempty"`
}

type AkumaSourceTenantPolicy struct {
	AkumaTenantPolicyInput
	SourceID       string `json:"sourceId"`
	PolicyRevision int64  `json:"policyRevision"`
	CreatedAt      string `json:"createdAt"`
	UpdatedAt      string `json:"updatedAt"`
}

// MarshalJSON preserves required nulls and empty arrays in responses.
// The embedded input still omits unset fields on PUT.
func (p AkumaSourceTenantPolicy) MarshalJSON() ([]byte, error) {
	type plain AkumaSourceTenantPolicy
	return json.Marshal(struct {
		plain
		TenantColumn           *string  `json:"tenantColumn"`
		TenantValueType        *string  `json:"tenantValueType"`
		RLSSessionSetting      *string  `json:"rlsSessionSetting"`
		TenantSchemaPrefix     *string  `json:"tenantSchemaPrefix"`
		AllowedTables          []string `json:"allowedTables"`
		SharedReferenceTables  []string `json:"sharedReferenceTables"`
		SharedReferenceSchemas []string `json:"sharedReferenceSchemas"`
	}{
		plain:                  plain(p),
		TenantColumn:           p.TenantColumn,
		TenantValueType:        p.TenantValueType,
		RLSSessionSetting:      p.RLSSessionSetting,
		TenantSchemaPrefix:     p.TenantSchemaPrefix,
		AllowedTables:          p.AllowedTables,
		SharedReferenceTables:  p.SharedReferenceTables,
		SharedReferenceSchemas: p.SharedReferenceSchemas,
	})
}

// AkumaTenantTokenRequest binds exactly one of TenantValue or TenantSchema.
type AkumaTenantTokenRequest struct {
	TenantValue  *string `json:"tenantValue,omitempty"`
	TenantSchema *string `json:"tenantSchema,omitempty"`
	TTLSeconds   *int    `json:"ttlSeconds,omitempty"`
}

type AkumaTenantTokenResponse struct {
	Token          string `json:"token"`
	ExpiresAt      string `json:"expiresAt"`
	PolicyRevision int64  `json:"policyRevision"`
	Mode           string `json:"mode"`
	SourceID       string `json:"sourceId"`
}

// AkumaListUnansweredQuestionsRequest leaves nil filters at their server defaults.
type AkumaListUnansweredQuestionsRequest struct {
	Window *string `json:"window,omitempty"`
	Scope  *string `json:"scope,omitempty"`
	Limit  *int    `json:"limit,omitempty"`
}

type AkumaUnansweredQuestion struct {
	PromptSHA256        string  `json:"promptSha256"`
	Count               int64   `json:"count"`
	DistinctTenantCount int64   `json:"distinctTenantCount"`
	Reason              string  `json:"reason"`
	Scoped              bool    `json:"scoped"`
	LastSeenAt          string  `json:"lastSeenAt"`
	SamplePrompt        *string `json:"samplePrompt"`
}

type AkumaUnansweredQuestionsResponse struct {
	SourceID        string                    `json:"sourceId"`
	Window          string                    `json:"window"`
	TotalUnanswered int64                     `json:"totalUnanswered"`
	Questions       []AkumaUnansweredQuestion `json:"questions"`
}

// AkumaTenantScopeReceipt reports a completed query's value-free isolation proof.
type AkumaTenantScopeReceipt struct {
	Mode                  string `json:"mode"`
	Verified              bool   `json:"verified"`
	ScopedTables          int    `json:"scopedTables"`
	SharedReferenceTables int    `json:"sharedReferenceTables"`
	RLSArmed              bool   `json:"rlsArmed"`
	Checker               string `json:"checker"`
}

// AkumaInteractiveQueryResponse is the response from the interactive Akuma
// query protocol. Either Result (completed/rejected) or Clarification
// (needs_clarification) is set; future statuses pass through RawResponse only.
// Provenance is present only on completed results that carry executed SQL.
type AkumaInteractiveQueryResponse struct {
	Code          string                      `json:"code,omitempty"`
	TenantScope   *AkumaTenantScopeReceipt    `json:"tenantScope,omitempty"`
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
	IsSample          bool                     `json:"isSample"`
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
	SampleAvailable bool          `json:"sampleAvailable"`
	Sources         []AkumaSource `json:"sources"`
}

// AkumaSourceMutationResponse is the response from source mutations.
type AkumaSourceMutationResponse struct {
	AlreadyExisted *bool        `json:"alreadyExisted,omitempty"`
	Status         string       `json:"status"`
	SourceID       string       `json:"sourceId,omitempty"`
	Source         *AkumaSource `json:"source,omitempty"`
	Tables         int          `json:"tables,omitempty"`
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
	Kind         string `json:"kind,omitempty"`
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
// to a lookup table or an inline dictionary. ScopeColumn is empty for a scopeless lookup.
type AkumaConfirmedDecodeTarget struct {
	Kind         string `json:"kind,omitempty"`
	SourceSchema string `json:"sourceSchema"`
	SourceTable  string `json:"sourceTable"`
	SourceColumn string `json:"sourceColumn"`
	LookupSchema string `json:"lookupSchema,omitempty"`
	LookupTable  string `json:"lookupTable,omitempty"`
	CodeColumn   string `json:"codeColumn,omitempty"`
	LabelColumn  string `json:"labelColumn,omitempty"`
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
	Code                    string   `json:"code"`
	AlternateLabelColumns   []string `json:"alternateLabelColumns,omitempty"`
	UnusedDeclaredCodeCount int      `json:"unusedDeclaredCodeCount,omitempty"`
	CompetingScopeCount     int      `json:"competingScopeCount,omitempty"`
}

// AkumaSuggestConfirmedDecodesRequest selects catalog discovery when all
// identifiers are empty. Supply all three to request observed codes.
type AkumaSuggestConfirmedDecodesRequest struct {
	SourceSchema string      `json:"sourceSchema,omitempty"`
	SourceTable  string      `json:"sourceTable,omitempty"`
	SourceColumn string      `json:"sourceColumn,omitempty"`
	Guardrails   *Guardrails `json:"guardrails,omitempty"`
}

type AkumaSuggestedLookupCandidate struct {
	SourceSchema     string `json:"sourceSchema"`
	SourceTable      string `json:"sourceTable"`
	SourceColumn     string `json:"sourceColumn"`
	LookupSchema     string `json:"lookupSchema"`
	LookupTable      string `json:"lookupTable"`
	CodeColumn       string `json:"codeColumn"`
	LabelColumn      string `json:"labelColumn"`
	ScopeColumn      string `json:"scopeColumn,omitempty"`
	Reason           string `json:"reason"`
	AlreadyConfirmed bool   `json:"alreadyConfirmed"`
}

type AkumaSuggestedInlineCandidate struct {
	SourceSchema      string `json:"sourceSchema"`
	SourceTable       string `json:"sourceTable"`
	SourceColumn      string `json:"sourceColumn"`
	SourceType        string `json:"sourceType"`
	EstimatedDistinct int    `json:"estimatedDistinct"`
	AlreadyConfirmed  bool   `json:"alreadyConfirmed"`
}

// AkumaSuggestConfirmedDecodesResponse carries candidates in discover mode.
// In codes mode a refusal has an empty Codes slice and a RefusalReason.
type AkumaSuggestConfirmedDecodesResponse struct {
	Mode             string                          `json:"mode"`
	LookupCandidates []AkumaSuggestedLookupCandidate `json:"lookupCandidates,omitempty"`
	InlineCandidates []AkumaSuggestedInlineCandidate `json:"inlineCandidates,omitempty"`
	SourceSchema     string                          `json:"sourceSchema,omitempty"`
	SourceTable      string                          `json:"sourceTable,omitempty"`
	SourceColumn     string                          `json:"sourceColumn,omitempty"`
	SourceType       string                          `json:"sourceType,omitempty"`
	AlreadyConfirmed *bool                           `json:"alreadyConfirmed,omitempty"`
	Status           string                          `json:"status,omitempty"`
	RefusalReason    string                          `json:"refusalReason,omitempty"`
	Codes            []string                        `json:"codes,omitempty"`
}

// Preserve required empty arrays in the selected mode.
func (r AkumaSuggestConfirmedDecodesResponse) MarshalJSON() ([]byte, error) {
	type plain AkumaSuggestConfirmedDecodesResponse
	if r.Mode == "discover" {
		return json.Marshal(struct {
			plain
			Lookup []AkumaSuggestedLookupCandidate `json:"lookupCandidates"`
			Inline []AkumaSuggestedInlineCandidate `json:"inlineCandidates"`
		}{plain(r), r.LookupCandidates, r.InlineCandidates})
	}
	return json.Marshal(struct {
		plain
		Codes []string `json:"codes"`
	}{plain(r), r.Codes})
}

// AkumaCheckConfirmedDecodeRequest names a source column and the lookup table or inline dictionary
// that decodes it. Every identifier is one unqualified catalog name.
type AkumaCheckConfirmedDecodeRequest struct {
	Kind            string            `json:"kind,omitempty"`
	SourceSchema    string            `json:"sourceSchema"`
	SourceTable     string            `json:"sourceTable"`
	SourceColumn    string            `json:"sourceColumn"`
	LookupSchema    string            `json:"lookupSchema,omitempty"`
	LookupTable     string            `json:"lookupTable,omitempty"`
	CodeColumn      string            `json:"codeColumn,omitempty"`
	LabelColumn     string            `json:"labelColumn,omitempty"`
	ScopeColumn     string            `json:"scopeColumn,omitempty"`
	CategoryOrScope *string           `json:"categoryOrScope,omitempty"`
	CodeToMeaning   map[string]string `json:"codeToMeaning,omitempty"`
	Guardrails      *Guardrails       `json:"guardrails,omitempty"`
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

type AkumaCurationInput struct {
	EntityKind             string `json:"entityKind"`
	EntityName             string `json:"entityName"`
	DisplayName            string `json:"displayName,omitempty"`
	ExcludedFromOnboarding *bool  `json:"excludedFromOnboarding,omitempty"`
	ExcludedFromQueries    *bool  `json:"excludedFromQueries,omitempty"`
}

type AkumaCurationRule struct {
	ID                     string `json:"id"`
	EntityKind             string `json:"entityKind"`
	EntityName             string `json:"entityName"`
	DisplayName            string `json:"displayName"`
	ExcludedFromOnboarding bool   `json:"excludedFromOnboarding"`
	ExcludedFromQueries    bool   `json:"excludedFromQueries"`
}

type AkumaCurationResponse struct {
	SourceID string              `json:"sourceId"`
	Rules    []AkumaCurationRule `json:"rules"`
}

type AkumaCreateSavedQueryRequest struct {
	Name        string `json:"name"`
	SQL         string `json:"sql"`
	Description string `json:"description,omitempty"`
	Prompt      string `json:"prompt,omitempty"`
	Favorite    *bool  `json:"favorite,omitempty"`
}

type AkumaUpdateSavedQueryRequest struct {
	Name        *string `json:"name,omitempty"`
	SQL         *string `json:"sql,omitempty"`
	Description *string `json:"description,omitempty"`
	Favorite    *bool   `json:"favorite,omitempty"`
}

type AkumaVerifySavedQueryRequest struct {
	ExpectedSQLDigest string `json:"expectedSqlDigest,omitempty"`
}

type AkumaRunSavedQueryRequest struct {
	ExpectedSQLDigest string `json:"expectedSqlDigest,omitempty"`
	RequireVerified   *bool  `json:"requireVerified,omitempty"`
	MaxRows           *int   `json:"maxRows,omitempty"`
}

type AkumaSavedQuery struct {
	ID                           string  `json:"id"`
	SourceID                     string  `json:"sourceId"`
	Name                         string  `json:"name"`
	Description                  string  `json:"description"`
	Prompt                       string  `json:"prompt"`
	SQL                          string  `json:"sql"`
	SQLDigest                    string  `json:"sqlDigest"`
	Dialect                      string  `json:"dialect"`
	Favorite                     bool    `json:"favorite"`
	VerificationStatus           string  `json:"verificationStatus"`
	VerifiedBy                   string  `json:"verifiedBy"`
	VerifiedAt                   *string `json:"verifiedAt"`
	VerifiedSchemaRevision       *int    `json:"verifiedSchemaRevision"`
	VerifiedConnectionGeneration *int    `json:"verifiedConnectionGeneration"`
	InvalidatedReason            string  `json:"invalidatedReason"`
	InvalidatedAt                *string `json:"invalidatedAt"`
	LastRunAt                    *string `json:"lastRunAt"`
	CreatedAt                    string  `json:"createdAt"`
	UpdatedAt                    string  `json:"updatedAt"`
}

type AkumaSavedQueriesResponse struct {
	SourceID string            `json:"sourceId"`
	Queries  []AkumaSavedQuery `json:"queries"`
}

type AkumaSavedQueryRun struct {
	AkumaSavedQuery
	Rows      []map[string]any `json:"rows"`
	Truncated bool             `json:"truncated"`
}

type AkumaCreateAlertRequest struct {
	Name               string   `json:"name"`
	TargetType         string   `json:"targetType"`
	EndpointID         string   `json:"endpointId"`
	Schedule           string   `json:"schedule"`
	ConditionType      string   `json:"conditionType"`
	SavedQueryID       string   `json:"savedQueryId,omitempty"`
	MetricDefinitionID string   `json:"metricDefinitionId,omitempty"`
	ThresholdValue     *float64 `json:"thresholdValue,omitempty"`
	ValueColumn        string   `json:"valueColumn,omitempty"`
	CooldownMinutes    *int     `json:"cooldownMinutes,omitempty"`
}

type AkumaUpdateAlertRequest struct {
	Status string `json:"status"`
}

type AkumaEvaluateAlertRequest struct {
	DryRun *bool `json:"dryRun,omitempty"`
}

type AkumaAlertRule struct {
	ID                 string   `json:"id"`
	SourceID           string   `json:"sourceId"`
	Name               string   `json:"name"`
	TargetType         string   `json:"targetType"`
	EndpointID         string   `json:"endpointId"`
	Schedule           string   `json:"schedule"`
	ConditionType      string   `json:"conditionType"`
	CooldownMinutes    int      `json:"cooldownMinutes"`
	Status             string   `json:"status"`
	PauseReason        *string  `json:"pauseReason"`
	NextRunAt          string   `json:"nextRunAt"`
	LastEvaluatedAt    *string  `json:"lastEvaluatedAt"`
	LastTriggeredAt    *string  `json:"lastTriggeredAt"`
	LastValue          *float64 `json:"lastValue"`
	LastError          *string  `json:"lastError"`
	CreatedAt          string   `json:"createdAt"`
	UpdatedAt          string   `json:"updatedAt"`
	SavedQueryID       string   `json:"savedQueryId,omitempty"`
	MetricDefinitionID string   `json:"metricDefinitionId,omitempty"`
	ThresholdValue     *float64 `json:"thresholdValue,omitempty"`
	ValueColumn        string   `json:"valueColumn,omitempty"`
}

type AkumaAlertsResponse struct {
	SourceID string           `json:"sourceId"`
	Alerts   []AkumaAlertRule `json:"alerts"`
}

type AkumaAlertEvent struct {
	ID               string   `json:"id"`
	RuleID           string   `json:"ruleId"`
	Status           string   `json:"status"`
	Value            *float64 `json:"value"`
	Matched          bool     `json:"matched"`
	Reason           *string  `json:"reason"`
	CreatedAt        string   `json:"createdAt"`
	DeliveryStatus   *string  `json:"deliveryStatus"`
	Attempts         int      `json:"attempts"`
	LastResponseCode *int     `json:"lastResponseCode"`
}

type AkumaAlertEventsResponse struct {
	Events []AkumaAlertEvent `json:"events"`
}
