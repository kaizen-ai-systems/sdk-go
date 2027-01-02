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
	// Execution declares what the code that runs the reply can do. It is for
	// QueryInteractive with a tenant token. Query does not send it, and the SDK
	// never sets it.
	Execution *AkumaQueryExecution `json:"execution,omitempty"`
	// Receipts asks QueryInteractive for a signed receipt: AkumaReceiptsSigned, or
	// "" for none. It needs a tenant token.
	Receipts string `json:"receipts,omitempty"`
	// Clarifications lets QueryInteractive return two or three choices when the
	// question could mean different things: AkumaClarificationsStateless, or "" to
	// never ask. It needs a tenant token and sql-only mode. A clarified answer is
	// two billed questions.
	Clarifications string `json:"clarifications,omitempty"`
	// ClarificationReply is the choice that answers a stateless clarification.
	// AnswerClarification builds the whole request.
	ClarificationReply *AkumaClarificationReply `json:"clarificationReply,omitempty"`
	// FollowUp is the earlier answer that Prompt refers to. FollowUpFrom builds it.
	FollowUp *AkumaFollowUp `json:"followUp,omitempty"`
}

// AkumaClarificationReply names one option of a stateless clarification.
type AkumaClarificationReply struct {
	Token    string `json:"token"`
	OptionID string `json:"optionId"`
}

// AkumaFollowUp is an earlier question, the SQL that answered it and the receipt
// for both, exactly as they were sent and received. It never carries result rows.
type AkumaFollowUp struct {
	PriorQuestion string `json:"priorQuestion"`
	PriorSQL      string `json:"priorSql"`
	Receipt       string `json:"receipt"`
}

// AkumaReceiptsSigned is the one value of AkumaQueryRequest.Receipts.
const AkumaReceiptsSigned = "signed"

// AkumaVerifyTenantSQLRequest is SQL to prove for the tenant of the client's
// token. Kaizen does not run it.
type AkumaVerifyTenantSQLRequest struct {
	// SQL is one SELECT statement in Dialect.
	SQL     string     `json:"sql"`
	Dialect SQLDialect `json:"dialect"`
	// MaxRows is the row cap, up to the token's ceiling. 0 asks for 1,000.
	MaxRows int `json:"maxRows,omitempty"`
	// Execution is sent only when you set it. A token with a time zone needs its
	// SessionTimezone.
	Execution *AkumaQueryExecution `json:"execution,omitempty"`
	// Rebound asks for a new LIMIT, for the MaxRows of this request, in place of
	// the one that Kai added to SQL.
	Rebound *AkumaRebound `json:"rebound,omitempty"`
}

// AkumaRebound proves that Kai wrote the LIMIT of the submitted SQL.
type AkumaRebound struct {
	// Receipt is the receipt that came with that SQL. Another LIMIT is part of the
	// query, and the server answers 409 with the code row_bound_fixed.
	Receipt string `json:"receipt"`
}

// AkumaQueryExecution declares what the code that runs the reply can do.
type AkumaQueryExecution struct {
	// SessionTimezone says that the SQL will run in the time zone of the tenant
	// token, as every runner of this SDK runs it. A token with a time zone needs
	// this, and any other token ignores it. SDK 0.26.0 and older runners refuse
	// the reply.
	SessionTimezone bool `json:"sessionTimezone,omitempty"`
	// RowProbe says that whatever runs the reply returns at most RowBound.Cap
	// rows and reports whether more exist, as ExecuteVerifiedResult does. SDK
	// 0.26.0 and older runners refuse the reply.
	RowProbe bool `json:"rowProbe,omitempty"`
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

// AkumaCodeJoinFanoutUnproven is the Code of an abstained reply when the source's
// keys do not show that a join leaves each row of a total once. Present no answer.
// Code is an open set: treat a value that you do not know in the same way.
const AkumaCodeJoinFanoutUnproven = "join_fanout_unproven"

// AkumaClarificationOption is one disambiguation choice presented in a
// needs_clarification response. ID is the stable identifier the caller passes
// back as OptionID on the consume request. Label is text to display, and can
// contain names from your schema.
type AkumaClarificationOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	// Ref is set on every option of a tenant_stateless clarification.
	Ref *AkumaClarificationRef `json:"ref,omitempty"`
}

// AkumaClarificationRef is what an option of a stateless clarification stands
// for. A host can map it to its own display name.
type AkumaClarificationRef struct {
	// Kind is table, column, time_column, enum_value or measure.
	Kind string `json:"kind"`
	// Table is "schema.table", or the table alone with TenantSchema. A measure has none.
	Table string `json:"table,omitempty"`
	// TenantSchema says that Table is in the tenant's own schema, which is not named.
	TenantSchema bool `json:"tenantSchema,omitempty"`
	// Column is set on a column, a time_column and an enum_value.
	Column string `json:"column,omitempty"`
	// Code is the value of an enum_value.
	Code string `json:"code,omitempty"`
	// Name is the name of a measure.
	Name string `json:"name,omitempty"`
}

// AkumaClarification is the structured payload returned alongside a
// needs_clarification status. ClarificationToken is opaque; clients must echo
// it verbatim. Answer Kind AkumaClarificationKindTenantStateless with
// AnswerClarification and any other kind with ConsumeClarification.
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
	// TableScopes names the tables whose tenant column is not TenantColumn, by
	// their names in AllowedTables. Nil leaves the member out: the API then
	// refuses to replace a policy that has scopes (HTTP 409). Point to an empty,
	// non-nil map to remove them.
	TableScopes *map[string]AkumaTableScope `json:"tableScopes,omitempty"`
}

// AkumaTableScope says how one table shows which tenant a row belongs to. Set
// exactly one member.
type AkumaTableScope struct {
	// TenantColumn is the table's own tenant column.
	TenantColumn string `json:"tenantColumn,omitempty"`
	// Via takes the tenant from the row's parent. A server that does not accept via
	// refuses the policy with the problem table_scope_via_unavailable. One that
	// accepts no table scopes refuses every table scope with the problem
	// table_scopes_unavailable.
	Via *AkumaViaScope `json:"via,omitempty"`
}

// AkumaViaScope names the parent of a table: Column holds the value of
// ParentKey, a unique key of Parent.
type AkumaViaScope struct {
	Column    string `json:"column"`
	Parent    string `json:"parent"`
	ParentKey string `json:"parentKey"`
}

// AkumaTenantPolicyWarning is something about a policy that its owner should
// know. Ignore a Code that you do not know. Table and Problem can be empty.
type AkumaTenantPolicyWarning struct {
	Table   string `json:"table,omitempty"`
	Code    string `json:"code"`
	Problem string `json:"problem,omitempty"`
}

// AkumaTenantPolicyValidation is the result of a check that stores nothing.
// Policy can be sent to UpsertTenantPolicy as it is.
type AkumaTenantPolicyValidation struct {
	Valid      bool                       `json:"valid"`
	Policy     AkumaTenantPolicyInput     `json:"policy"`
	Resolution []AkumaTableResolution     `json:"resolution"`
	Warnings   []AkumaTenantPolicyWarning `json:"warnings"`
}

// AkumaTableResolution says how queries on one allowed table are held to one
// tenant. Kind is "tenant_column" (by Column), "shared" (not at all) or "via" (by
// Parent and ParentKey). Evidence is what the source's schema establishes.
type AkumaTableResolution struct {
	Table     string   `json:"table"`
	Kind      string   `json:"kind"`
	Column    string   `json:"column,omitempty"`
	Parent    string   `json:"parent,omitempty"`
	ParentKey string   `json:"parentKey,omitempty"`
	Depth     int      `json:"depth"`
	Evidence  []string `json:"evidence"`
}

// AkumaSourceTenantPolicy is a stored policy. Its TableScopes is nil when the
// policy has none, so sending the embedded input back keeps what was read.
type AkumaSourceTenantPolicy struct {
	AkumaTenantPolicyInput
	SourceID       string `json:"sourceId"`
	PolicyRevision int64  `json:"policyRevision"`
	CreatedAt      string `json:"createdAt"`
	UpdatedAt      string `json:"updatedAt"`
	// Warnings says why the policy is not in force, and which tables the present
	// schema no longer supports.
	Warnings []AkumaTenantPolicyWarning `json:"warnings,omitempty"`
}

// akumaStoredPolicy is a stored policy without its MarshalJSON, which every
// struct that embeds AkumaSourceTenantPolicy would inherit.
type akumaStoredPolicy AkumaSourceTenantPolicy

// akumaStoredPolicyJSON writes a stored policy with its required nulls and empty
// arrays.
type akumaStoredPolicyJSON struct {
	akumaStoredPolicy
	TenantColumn           *string  `json:"tenantColumn"`
	TenantValueType        *string  `json:"tenantValueType"`
	RLSSessionSetting      *string  `json:"rlsSessionSetting"`
	TenantSchemaPrefix     *string  `json:"tenantSchemaPrefix"`
	AllowedTables          []string `json:"allowedTables"`
	SharedReferenceTables  []string `json:"sharedReferenceTables"`
	SharedReferenceSchemas []string `json:"sharedReferenceSchemas"`
}

func (p AkumaSourceTenantPolicy) wire() akumaStoredPolicyJSON {
	return akumaStoredPolicyJSON{
		akumaStoredPolicy:      akumaStoredPolicy(p),
		TenantColumn:           p.TenantColumn,
		TenantValueType:        p.TenantValueType,
		RLSSessionSetting:      p.RLSSessionSetting,
		TenantSchemaPrefix:     p.TenantSchemaPrefix,
		AllowedTables:          p.AllowedTables,
		SharedReferenceTables:  p.SharedReferenceTables,
		SharedReferenceSchemas: p.SharedReferenceSchemas,
	}
}

// MarshalJSON preserves required nulls and empty arrays in responses.
// The embedded input still omits unset fields on PUT.
func (p AkumaSourceTenantPolicy) MarshalJSON() ([]byte, error) {
	return json.Marshal(p.wire())
}

// TenantPolicyUpsertOptions makes a write conditional. ExpectedRevision is the
// PolicyRevision that was read, and 0 means that the source has no policy. Nil
// replaces whatever is stored.
type TenantPolicyUpsertOptions struct {
	ExpectedRevision *int64
}

// AkumaListTenantPolicyVersionsOptions selects a page. Limit is 1-100, and 50
// when nil. Before is the NextBefore of the previous page.
type AkumaListTenantPolicyVersionsOptions struct {
	Limit  *int
	Before *int64
}

// AkumaTenantPolicyVersionList is a page of versions, the newest first and
// without their policies. NextBefore is nil on the last page.
type AkumaTenantPolicyVersionList struct {
	Versions   []AkumaTenantPolicyVersion `json:"versions"`
	NextBefore *int64                     `json:"nextBefore,omitempty"`
}

// AkumaTenantPolicyVersion is a policy that was live. Event is "baseline",
// "saved", "restored", "draft_activated" or "deleted". More can follow.
type AkumaTenantPolicyVersion struct {
	PolicyRevision int64  `json:"policyRevision"`
	Event          string `json:"event"`
	// Provenance is "trigger", or "migration" for the version that was live when
	// the history began.
	Provenance           string `json:"provenance"`
	RecordedAt           string `json:"recordedAt"`
	RestoredFromRevision *int64 `json:"restoredFromRevision"`
	// PolicyDigest names the content. It is nil when Event is "deleted".
	PolicyDigest      *string                       `json:"policyDigest"`
	ReportingContract AkumaVersionReportingContract `json:"reportingContract"`
	Live              bool                          `json:"live"`
	// Policy is set only by GetTenantPolicyVersion, for every Event but "deleted".
	Policy *AkumaTenantPolicyInput `json:"policy,omitempty"`
}

// AkumaVersionReportingContract names the reporting contract that was live beside
// a version. State is "recorded", "absent" or "not_applicable".
type AkumaVersionReportingContract struct {
	State    string  `json:"state"`
	Revision *int64  `json:"revision"`
	Hash     *string `json:"hash"`
}

// AkumaPolicyDiff lists what differs between two policies. From and To are as
// they were requested.
type AkumaPolicyDiff struct {
	From    string              `json:"from"`
	To      string              `json:"to"`
	Changes []AkumaPolicyChange `json:"changes"`
}

// AkumaPolicyChange is one difference. Path is a JSON pointer into the policy.
// Op is "add" (without From), "remove" (without To) or "replace". A list is a
// set: a name that joins or leaves it is an add or a remove at the list's path.
type AkumaPolicyChange struct {
	Path string          `json:"path"`
	Op   string          `json:"op"`
	From json.RawMessage `json:"from,omitempty"`
	To   json.RawMessage `json:"to,omitempty"`
}

// AkumaPolicyReview names what somebody reviewed. The write changes nothing and
// returns HTTP 409 when it would save another policy, leave another contract in
// place, or judge the policy against another schema.
type AkumaPolicyReview struct {
	PolicyDigest string `json:"policyDigest"`
	// ContractHash is the contract that is live afterwards. Nil means none.
	ContractHash *string `json:"contractHash"`
	SchemaDigest string  `json:"schemaDigest"`
}

// AkumaRestoreTenantPolicyRequest names the live revisions that were read. 0
// means that there is no policy, or no reporting contract.
type AkumaRestoreTenantPolicyRequest struct {
	ExpectedPolicyRevision   int64 `json:"expectedPolicyRevision"`
	ExpectedContractRevision int64 `json:"expectedContractRevision"`
	// ClearTableScopes lets a version without table scopes remove those of the
	// live policy. A version that has scopes returns HTTP 400 with it.
	ClearTableScopes bool               `json:"clearTableScopes,omitempty"`
	Reviewed         *AkumaPolicyReview `json:"reviewed,omitempty"`
}

// AkumaContractIdentity names a stored reporting contract.
type AkumaContractIdentity struct {
	Revision int64  `json:"revision"`
	Hash     string `json:"hash"`
}

// AkumaRestoredTenantPolicy is the policy that is live after a restore. It has a
// new PolicyRevision, so every earlier tenant token is invalid. ContractKept is
// the reporting contract that stays, or nil.
type AkumaRestoredTenantPolicy struct {
	AkumaSourceTenantPolicy
	RestoredFromRevision int64                  `json:"restoredFromRevision"`
	TokensInvalidated    bool                   `json:"tokensInvalidated"`
	ContractKept         *AkumaContractIdentity `json:"contractKept"`
}

// MarshalJSON writes the policy and the members of the restore as one object.
func (p AkumaRestoredTenantPolicy) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		akumaStoredPolicyJSON
		Warnings             []AkumaTenantPolicyWarning `json:"warnings"`
		RestoredFromRevision int64                      `json:"restoredFromRevision"`
		TokensInvalidated    bool                       `json:"tokensInvalidated"`
		ContractKept         *AkumaContractIdentity     `json:"contractKept"`
	}{p.AkumaSourceTenantPolicy.wire(), p.Warnings, p.RestoredFromRevision, p.TokensInvalidated, p.ContractKept})
}

// AkumaTenantPolicyDraftInput is a proposed policy. The API stores one that breaks
// the rules of a policy, and says so in the draft's Problems.
type AkumaTenantPolicyDraftInput struct {
	// Policy with a nil TableScopes is not the same as one with an empty map. Only
	// the empty map removes the scopes of the live policy.
	Policy AkumaTenantPolicyInput `json:"policy"`
	// ReportingContract is nil to keep the live contract.
	ReportingContract *AkumaDraftReportingContractInput `json:"reportingContract,omitempty"`
	// ExpectedDraftID and ExpectedDraftVersion are those of the draft that was
	// read. Version 0 means that there was none. Nil replaces whatever is stored.
	ExpectedDraftID      *string `json:"expectedDraftId,omitempty"`
	ExpectedDraftVersion *int64  `json:"expectedDraftVersion,omitempty"`
}

// AkumaDraftReportingContractInput says what the activation does with the
// reporting contract. Disposition is "keep", "replace" or "remove". Set Contract
// with "replace" only.
type AkumaDraftReportingContractInput struct {
	Disposition string                  `json:"disposition"`
	Contract    *AkumaReportingContract `json:"contract,omitempty"`
}

// AkumaTenantPolicyDraft is the draft of a source. It is never in force: only
// ActivateTenantPolicyDraft makes it the policy.
type AkumaTenantPolicyDraft struct {
	DraftID      string `json:"draftId"`
	DraftVersion int64  `json:"draftVersion"`
	// DraftDigest names what would be activated.
	DraftDigest string `json:"draftDigest"`
	// BasePolicyRevision and BaseContractRevision were live when the draft was
	// saved. Nil means none.
	BasePolicyRevision   *int64                      `json:"basePolicyRevision"`
	BaseContractRevision *int64                      `json:"baseContractRevision"`
	Policy               AkumaTenantPolicyInput      `json:"policy"`
	ReportingContract    AkumaDraftReportingContract `json:"reportingContract"`
	// Valid says whether the policy and the contract fit the source as it is now,
	// and Problems why not. A server that does not accept table scopes, or changes
	// to a contract, refuses to activate a valid draft that needs them.
	Valid     bool                       `json:"valid"`
	Problems  []AkumaPolicyProblem       `json:"problems"`
	Warnings  []AkumaTenantPolicyWarning `json:"warnings"`
	UpdatedAt string                     `json:"updatedAt"`
}

// AkumaDraftReportingContract is the reporting contract of a draft. Contract, in
// its normal form, and ContractHash are set with "replace" only.
type AkumaDraftReportingContract struct {
	Disposition  string                          `json:"disposition"`
	Contract     *AkumaReportingContract         `json:"contract,omitempty"`
	ContractHash string                          `json:"contractHash,omitempty"`
	Warnings     []AkumaReportingContractProblem `json:"warnings"`
}

// AkumaPolicyProblem is a reason to refuse a policy. Path is a JSON pointer into
// the request that saved it. Handle a Code that you do not know as a refusal
// without a known reason.
type AkumaPolicyProblem struct {
	Path   string `json:"path"`
	Code   string `json:"code"`
	Detail string `json:"detail,omitempty"`
}

// AkumaActivateTenantPolicyDraftRequest names the draft and the live revisions
// that were read. 0 means that there is no policy, or no reporting contract.
type AkumaActivateTenantPolicyDraftRequest struct {
	DraftID                  string             `json:"draftId"`
	DraftDigest              string             `json:"draftDigest"`
	ExpectedPolicyRevision   int64              `json:"expectedPolicyRevision"`
	ExpectedContractRevision int64              `json:"expectedContractRevision"`
	Reviewed                 *AkumaPolicyReview `json:"reviewed,omitempty"`
}

// AkumaActivatedTenantPolicy is the policy that is live after an activation. It
// has a new PolicyRevision, so every earlier tenant token is invalid.
// ReportingContract is the contract that is live now, or nil.
type AkumaActivatedTenantPolicy struct {
	AkumaSourceTenantPolicy
	TokensInvalidated bool                   `json:"tokensInvalidated"`
	ReportingContract *AkumaContractIdentity `json:"reportingContract"`
}

// MarshalJSON writes the policy and the members of the activation as one object.
func (p AkumaActivatedTenantPolicy) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		akumaStoredPolicyJSON
		Warnings          []AkumaTenantPolicyWarning `json:"warnings"`
		TokensInvalidated bool                       `json:"tokensInvalidated"`
		ReportingContract *AkumaContractIdentity     `json:"reportingContract"`
	}{p.AkumaSourceTenantPolicy.wire(), p.Warnings, p.TokensInvalidated, p.ReportingContract})
}

// AkumaTenantTokenRequest binds exactly one of TenantValue or TenantSchema.
type AkumaTenantTokenRequest struct {
	TenantValue  *string `json:"tenantValue,omitempty"`
	TenantSchema *string `json:"tenantSchema,omitempty"`
	TTLSeconds   *int    `json:"ttlSeconds,omitempty"`
	// Timezone is a canonical IANA name, such as America/Chicago or UTC. Days and
	// "today" in the tenant's answers are then those of that zone. PostgreSQL
	// sources only.
	Timezone *string `json:"timezone,omitempty"`
	// AllowSQLVerify lets the token call VerifyTenantSQL.
	AllowSQLVerify bool `json:"allowSqlVerify,omitempty"`
	// ExportMaxRows, from 1,001 to 100,000, lets a request that sets
	// Execution.RowProbe ask for up to that many rows. ExecuteVerifiedStream runs
	// the reply. 0 leaves the token's ceiling at 1,000 rows.
	ExportMaxRows int `json:"exportMaxRows,omitempty"`
}

type AkumaTenantTokenResponse struct {
	Token          string `json:"token"`
	ExpiresAt      string `json:"expiresAt"`
	PolicyRevision int64  `json:"policyRevision"`
	Mode           string `json:"mode"`
	SourceID       string `json:"sourceId"`
	Timezone       string `json:"timezone,omitempty"`
	// ExportMaxRows is the requested ExportMaxRows. The server can lower the
	// ceiling or turn export off later, for this token too.
	ExportMaxRows int `json:"exportMaxRows,omitempty"`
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

// AkumaListSuggestionsRequest leaves a nil Days at the server default.
type AkumaListSuggestionsRequest struct {
	// Days is how many UTC days to count, today included, from 1 to 30.
	Days *int `json:"days,omitempty"`
}

// AkumaSuggestion counts tenant queries that were refused on a table or a column, or
// answers that filtered on a code column without declared meanings. Reason, Action and
// Detail are open strings: handle a value you do not know as one without advice.
type AkumaSuggestion struct {
	Reason string `json:"reason"`
	Schema string `json:"schema"`
	Table  string `json:"table"`
	// Column is empty when the count is about the table.
	Column      string `json:"column"`
	Events      int64  `json:"events"`
	LastSeenDay string `json:"lastSeenDay"`
	Action      string `json:"action"`
	Detail      string `json:"detail"`
}

// AkumaReasonTotal counts the refused and withheld tenant queries of one reason.
type AkumaReasonTotal struct {
	Reason string `json:"reason"`
	Events int64  `json:"events"`
}

type AkumaSuggestionsResponse struct {
	SourceID string `json:"sourceId"`
	Days     int    `json:"days"`
	// Since is the first UTC day that is counted.
	Since string `json:"since"`
	// SubjectsSuppressed is true under a schema_per_tenant policy, where a schema name
	// can name a tenant. Signals is then empty.
	SubjectsSuppressed bool               `json:"subjectsSuppressed"`
	Signals            []AkumaSuggestion  `json:"signals"`
	ReasonTotals       []AkumaReasonTotal `json:"reasonTotals"`
	// Truncated is true when more signals exist than the API returns.
	Truncated bool `json:"truncated"`
}

// AkumaInventoryTable names one stored table.
type AkumaInventoryTable struct {
	Name string `json:"name"`
	// ServedAs is the schema.table under which a tenant query finds the table, and
	// empty when tenant queries skip it.
	ServedAs string   `json:"servedAs,omitempty"`
	Columns  []string `json:"columns"`
}

// AkumaSchemaInventory holds the names in the schema that tenant queries are checked
// against. SchemaRevision is 0 while the source has no schema.
type AkumaSchemaInventory struct {
	SourceID       string                `json:"sourceId"`
	Dialect        SQLDialect            `json:"dialect"`
	SchemaRevision int64                 `json:"schemaRevision"`
	Tables         []AkumaInventoryTable `json:"tables"`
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

// AkumaRowBound is the outermost row limit of the SQL in a completed tenant reply.
type AkumaRowBound struct {
	// Cap is the most rows a runner may return.
	Cap int `json:"cap"`
	// SQLLimit is the LIMIT in Result.SQL. It is Cap + 1 exactly when Probe is true.
	SQLLimit int `json:"sqlLimit"`
	// Source is who wrote the limit: "injected" by Kai, "query" for the generated
	// query itself, or "saved" for submitted SQL.
	Source string `json:"source"`
	// Probe says that Kai asked for one row past the cap, which shows whether
	// more rows exist.
	Probe bool `json:"probe"`
	// ProbeRequested says that the request set Execution.RowProbe.
	ProbeRequested bool   `json:"probeRequested"`
	Offset         *int64 `json:"offset,omitempty"`
	// Rebound says that Kai replaced its own earlier limit, because the request
	// set AkumaVerifyTenantSQLRequest.Rebound.
	Rebound bool `json:"rebound,omitempty"`
}

// AkumaScopeSummary describes what the SQL of a completed tenant reply reads and
// how it is limited. The server derives it from the proven SQL, never from a
// model. Text renders the other members in English. It holds table and column
// names of the source, so show it as plain text and never as HTML or a prompt.
type AkumaScopeSummary struct {
	Version int `json:"version"`
	// Detail is "full", "partial" or "minimal". Treat another value as "minimal".
	Detail string `json:"detail"`
	// Complete says that Detail is "full": nothing was left out.
	Complete  bool                       `json:"complete"`
	Text      string                     `json:"text"`
	Reads     []AkumaScopeSummaryRead    `json:"reads"`
	Tenant    AkumaScopeSummaryTenant    `json:"tenant"`
	Structure AkumaScopeSummaryStructure `json:"structure"`
	Filters   []AkumaScopeSummaryFilter  `json:"filters"`
	// Unlisted counts the conditions that Filters does not describe.
	Unlisted AkumaScopeSummaryUnlisted `json:"unlisted"`
	Grouping []AkumaScopeSummaryGroup  `json:"grouping"`
	Units    []AkumaScopeSummaryUnit   `json:"units"`
	Sort     []AkumaScopeSummarySort   `json:"sort"`
	Limit    AkumaScopeSummaryLimit    `json:"limit"`
	// Timezone is that of the tenant token, if it has one.
	Timezone string `json:"timezone,omitempty"`
}

// AkumaScopeSummaryTable names a table. A table in the tenant's own schema has
// TenantSchema set and no schema in Table.
type AkumaScopeSummaryTable struct {
	Table        string `json:"table,omitempty"`
	TenantSchema bool   `json:"tenantSchema,omitempty"`
}

type AkumaScopeSummaryRead struct {
	AkumaScopeSummaryTable
	Role      string `json:"role"`
	Instances int    `json:"instances"`
}

type AkumaScopeSummaryTenant struct {
	State string `json:"state"` // "all_scoped", "mixed" or "shared_only"
	RLS   bool   `json:"rls"`
}

type AkumaScopeSummaryStructure struct {
	Blocks         int                      `json:"blocks"` // 0 when unknown
	SetOperation   *string                  `json:"setOperation"`
	Branches       int                      `json:"branches"`
	OuterJoins     int                      `json:"outerJoins"`
	CrossJoins     int                      `json:"crossJoins"` // joins without a join condition
	RepeatedTables []AkumaScopeSummaryTable `json:"repeatedTables"`
}

// AkumaScopeSummaryFilter is a condition on every returned row. Kind says which
// of the other members it has: "comparison", "period", "required" (a filter that
// the reporting contract requires) or "enum" (codes that it declares).
type AkumaScopeSummaryFilter struct {
	Kind      string `json:"kind"`
	AppliesTo string `json:"appliesTo"`
	AkumaScopeSummaryTable
	Column   string                     `json:"column"`
	Operator string                     `json:"operator,omitempty"`
	Values   []AkumaScopeSummaryLiteral `json:"values,omitempty"`
	Period   *AkumaScopeSummaryPeriod   `json:"period,omitempty"`
	// A required filter has a Test, which is "is_null", or the Expression of the
	// contract.
	Test       string `json:"test,omitempty"`
	Expression string `json:"expression,omitempty"`
	// Polarity of an enum filter is "include" or "exclude". ExcludesEmpty says that
	// an exclusion can also leave out rows where Column is NULL.
	Polarity      string `json:"polarity,omitempty"`
	ExcludesEmpty bool   `json:"excludesEmpty,omitempty"`
}

// AkumaScopeSummaryLiteral is a value of the SQL, or a code that the reporting
// contract declares. A code has Code and Label only. A value has no Literal when
// it is too long or could repeat the tenant.
type AkumaScopeSummaryLiteral struct {
	Type       string  `json:"type"`
	Literal    *string `json:"literal"`
	Suppressed bool    `json:"suppressed,omitempty"`
	Code       string  `json:"code,omitempty"`
	Label      string  `json:"label,omitempty"`
}

// MarshalJSON writes a code as the server does, without the members of a value.
func (l AkumaScopeSummaryLiteral) MarshalJSON() ([]byte, error) {
	if l.Label != "" {
		return json.Marshal(map[string]string{"code": l.Code, "label": l.Label})
	}
	type plain AkumaScopeSummaryLiteral
	return json.Marshal(plain(l))
}

// AkumaScopeSummaryPeriod is a range relative to the time the SQL runs.
type AkumaScopeSummaryPeriod struct {
	Name     string `json:"name"`
	Count    int64  `json:"count"`
	Unit     string `json:"unit"`
	AndLater bool   `json:"andLater"`
}

type AkumaScopeSummaryUnlisted struct {
	Conditions int      `json:"conditions"`
	Kinds      []string `json:"kinds"`
}

type AkumaScopeSummaryGroup struct {
	AkumaScopeSummaryTable
	Column     string `json:"column,omitempty"`
	Bucket     string `json:"bucket,omitempty"`
	Calculated bool   `json:"calculated,omitempty"`
}

// AkumaScopeSummaryUnit is an output column in minor units, by its 1-based
// position. CurrencyPosition is the output with the currency of each row, and
// Currency the one currency of every row. At most one of the two is set.
type AkumaScopeSummaryUnit struct {
	Position int    `json:"position"`
	Unit     string `json:"unit"`
	// Aggregate is "none", "sum", "avg", "min", "max" or "other".
	Aggregate        string `json:"aggregate"`
	CurrencyPosition int    `json:"currencyPosition,omitempty"`
	Currency         string `json:"currency,omitempty"`
}

type AkumaScopeSummarySort struct {
	Position int `json:"position,omitempty"` // the 1-based output, when the key is one
	AkumaScopeSummaryTable
	Column     string `json:"column,omitempty"`
	Calculated bool   `json:"calculated,omitempty"`
	// Type is "number", "date", "boolean" or "text", or "" when unknown.
	Type      string `json:"type,omitempty"`
	Direction string `json:"direction"`
}

type AkumaScopeSummaryLimit struct {
	Rows     int64  `json:"rows"`
	SQLLimit int64  `json:"sqlLimit"`
	Source   string `json:"source"`
	Probe    bool   `json:"probe"`
	Offset   int64  `json:"offset"`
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
	// Reporting is set on a completed tenant answer whose source has a reporting
	// contract or whose token has a time zone. ColumnMetadata, possibly empty, is
	// set only with a contract.
	Reporting      *AkumaReportingReceipt  `json:"reporting,omitempty"`
	ColumnMetadata AkumaColumnMetadataList `json:"columnMetadata,omitempty"`
	RowBound       *AkumaRowBound          `json:"rowBound,omitempty"` // set with TenantScope, unless the reply predates it
	// ScopeSummary is on completed tenant replies.
	ScopeSummary *AkumaScopeSummary `json:"scopeSummary,omitempty"`
	// Receipt is set when the request asked for it. Keep it on your server with
	// the reply. It is opaque, and only Kaizen can check its signature.
	Receipt string `json:"receipt,omitempty"`
}

// AkumaReportingReceipt reports that every rule of the source's reporting
// contract that applies to the SQL holds, and that the SQL is fit to run in
// Timezone. It is no proof that the SQL answers the question. ContractRevision
// and ContractHash are zero without a contract, and Timezone is empty without a
// time zone. A receipt has at least one of the two.
type AkumaReportingReceipt struct {
	Verified         bool                `json:"verified"`
	Checker          string              `json:"checker"`
	ContractRevision int64               `json:"contractRevision,omitempty"`
	ContractHash     string              `json:"contractHash,omitempty"`
	Rules            AkumaReportingRules `json:"rules"`
	Timezone         string              `json:"timezone,omitempty"`
}

// AkumaReportingRules counts the rules that applied to the SQL. Measures names
// those that a result column calculates.
type AkumaReportingRules struct {
	RequiredFilters int      `json:"requiredFilters"`
	EnumColumns     int      `json:"enumColumns"`
	UnitColumns     int      `json:"unitColumns"`
	Measures        []string `json:"measures"`
}

// AkumaColumnMetadataList is a []AkumaColumnMetadata, and assignable from one.
type AkumaColumnMetadataList []AkumaColumnMetadata

// AkumaColumnMetadata is what the reporting contract says about one result
// column. Match it by Index: Name can be empty. A column without an entry is
// unknown, which does not mean that it has no unit or codes.
type AkumaColumnMetadata struct {
	Index     int              `json:"index"`
	Name      string           `json:"name"`
	Table     string           `json:"table,omitempty"`
	Column    string           `json:"column,omitempty"`
	Enum      *AkumaColumnEnum `json:"enum,omitempty"`
	Aggregate string           `json:"aggregate,omitempty"`
	Measure   string           `json:"measure,omitempty"`
	Unit      *AkumaColumnUnit `json:"unit,omitempty"`
}

// AkumaColumnEnum holds the label of each stored code. An integer code is a
// decimal string.
type AkumaColumnEnum struct {
	Type   string            `json:"type"`
	Values map[string]string `json:"values"`
}

// AkumaColumnUnit describes an amount in minor units. Divide by 10 to the power
// of Scale for the major unit. Currency is the one currency of every row, and
// CurrencyOutput the result column that holds the currency of each row.
type AkumaColumnUnit struct {
	Unit           string `json:"unit"`
	Scale          int    `json:"scale"`
	CurrencyColumn string `json:"currencyColumn,omitempty"`
	Currency       string `json:"currency,omitempty"`
	CurrencyOutput string `json:"currencyOutput,omitempty"`
}

// AkumaReportingContract is an owner's rules for the SQL of tenant answers.
// Tables are keyed by schema (the database on MySQL and MariaDB) and then name.
type AkumaReportingContract struct {
	Version  int                                               `json:"version"`
	Tables   map[string]map[string]AkumaReportingContractTable `json:"tables"`
	Measures map[string]AkumaReportingContractMeasure          `json:"measures,omitempty"`
}

// AkumaReportingContractTable lists conditions that every query on the table
// must apply, and what some of its columns hold.
type AkumaReportingContractTable struct {
	RequiredFilters []string                                `json:"requiredFilters,omitempty"`
	Columns         map[string]AkumaReportingContractColumn `json:"columns,omitempty"`
}

// AkumaReportingContractColumn sets at least one member.
type AkumaReportingContractColumn struct {
	Enum      *AkumaColumnEnum            `json:"enum,omitempty"`
	Unit      *AkumaReportingContractUnit `json:"unit,omitempty"`
	Timestamp string                      `json:"timestamp,omitempty"`
}

// AkumaReportingContractUnit sets CurrencyColumn, Currency or neither.
type AkumaReportingContractUnit struct {
	Unit           string `json:"unit"`
	Scale          int    `json:"scale"`
	CurrencyColumn string `json:"currencyColumn,omitempty"`
	Currency       string `json:"currency,omitempty"`
}

// AkumaReportingContractMeasure is a named aggregate over one table.
type AkumaReportingContractMeasure struct {
	Table       string `json:"table"`
	Expression  string `json:"expression"`
	Unit        string `json:"unit,omitempty"`
	Description string `json:"description,omitempty"`
}

// AkumaReportingContractProblem is a problem or a warning. Path is a JSON
// pointer into the contract.
type AkumaReportingContractProblem struct {
	Path string `json:"path"`
	Code string `json:"code"`
}

// AkumaSourceReportingContract is a stored contract in its normal form, which
// can differ from the upload. Unchanged is set only by SetReportingContract.
type AkumaSourceReportingContract struct {
	SourceID         string                          `json:"sourceId"`
	Dialect          string                          `json:"dialect"`
	FormatVersion    int                             `json:"formatVersion"`
	ContractRevision int64                           `json:"contractRevision"`
	ContractHash     string                          `json:"contractHash"`
	Contract         AkumaReportingContract          `json:"contract"`
	Warnings         []AkumaReportingContractProblem `json:"warnings"`
	CreatedAt        string                          `json:"createdAt"`
	UpdatedAt        string                          `json:"updatedAt"`
	Unchanged        *bool                           `json:"unchanged,omitempty"`
}

// AkumaSetReportingContractOptions makes a write conditional. ExpectedRevision
// is the revision that was read, and 0 means that none is stored.
type AkumaSetReportingContractOptions struct {
	ExpectedRevision *int64
}

// AkumaReportingContractValidation is the result of a check that stores nothing.
type AkumaReportingContractValidation struct {
	Valid        bool                            `json:"valid"`
	ContractHash string                          `json:"contractHash"`
	Contract     AkumaReportingContract          `json:"contract"`
	Warnings     []AkumaReportingContractProblem `json:"warnings"`
}

// MarshalJSON keeps a present-but-empty confirmed-decode or column metadata
// array as [] so a re-encoded enabled response is not mistaken for a flag-off
// one; a nil array stays omitted.
func (r AkumaInteractiveQueryResponse) MarshalJSON() ([]byte, error) {
	type plain AkumaInteractiveQueryResponse
	out := struct {
		plain
		ConfirmedSemantics *[]AkumaConfirmedSemantic    `json:"confirmedSemantics,omitempty"`
		DriftedSemantics   *[]AkumaConfirmedDecodeDrift `json:"driftedSemantics,omitempty"`
		ColumnMetadata     *AkumaColumnMetadataList     `json:"columnMetadata,omitempty"`
	}{plain: plain(r)}
	if r.ConfirmedSemantics != nil {
		out.ConfirmedSemantics = &r.ConfirmedSemantics
	}
	if r.DriftedSemantics != nil {
		out.DriftedSemantics = &r.DriftedSemantics
	}
	if r.ColumnMetadata != nil {
		out.ColumnMetadata = &r.ColumnMetadata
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
	// Execution repeats the declaration of the query: the API needs it here too.
	Execution *AkumaQueryExecution `json:"execution,omitempty"`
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
	// Facts is what the database's catalog says about the column. Nil means
	// unknown. Reporting contracts and table scopes use Facts and never read
	// Nullable.
	Facts *AkumaColumnFacts `json:"facts,omitempty"`
}

// AkumaColumnFacts are facts about a column. TypeKind is "base", "domain" or
// "other". CollationDeterministic applies to PostgreSQL only, and Unsigned to
// integer columns of MySQL and MariaDB. Unsigned needs AkumaSchemaRequest.KeyEvidence.
type AkumaColumnFacts struct {
	NotNull                bool   `json:"notNull"`
	TypeKind               string `json:"typeKind"`
	Collation              string `json:"collation,omitempty"`
	CollationDeterministic *bool  `json:"collationDeterministic,omitempty"`
	Unsigned               *bool  `json:"unsigned,omitempty"`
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
	// UniqueKeys lists the unique keys beside PrimaryKey that the database
	// enforces for every row, each in key order. It needs KeyEvidence.
	UniqueKeys [][]string `json:"uniqueKeys,omitempty"`
	// Facts says whether the table's rows can be read through another table. Nil
	// means unknown, and a policy with TableScopes then refuses the table. It
	// needs KeyEvidence.
	Facts *AkumaTableFacts `json:"facts,omitempty"`
}

// AkumaTableFacts are facts about the rows of a table. State the first four
// members, also when a list is empty: a nil one is sent as null, and the API
// refuses it instead of taking it for "none". On MySQL and MariaDB they are
// always [], false, [] and true.
type AkumaTableFacts struct {
	// Ancestors are the tables that this one inherits from or is a partition of,
	// and PartitionDescendants the partitions below it, at any depth.
	Ancestors            []string `json:"ancestors"`
	OrdinaryChildren     *bool    `json:"ordinaryChildren"`
	PartitionDescendants []string `json:"partitionDescendants"`
	// PartitionDescendantsComplete is false when a partition is missing from
	// PartitionDescendants.
	PartitionDescendantsComplete *bool `json:"partitionDescendantsComplete"`
	// KeyGaps can hold "primary_key_semantics" and "column_grants".
	KeyGaps []string `json:"keyGaps,omitempty"`
}

// AkumaSchemaRequest persists a manual schema source.
type AkumaSchemaRequest struct {
	SourceID string       `json:"sourceId,omitempty"`
	Name     string       `json:"name,omitempty"`
	Dialect  SQLDialect   `json:"dialect"`
	Version  string       `json:"version,omitempty"`
	Tables   []AkumaTable `json:"tables"`
	// KeyEvidence is the version of the rules for AkumaTable.UniqueKeys,
	// AkumaTable.Facts and AkumaColumnFacts.Unsigned. Set it to 1 with any of them.
	KeyEvidence int `json:"keyEvidence,omitempty"`
	// ExpectedTenantPolicyRevision, only with SourceID, is the live PolicyRevision you
	// read, and 0 when the source has no policy. When another one is live, the API
	// returns HTTP 409 with the code tenant_policy_conflict and writes nothing. Nil
	// sends nothing, and the upload is then not guarded.
	ExpectedTenantPolicyRevision *int64 `json:"expectedTenantPolicyRevision,omitempty"`
	// TenantPolicy, only with ExpectedTenantPolicyRevision, is put in force together
	// with this schema, in one commit. It cannot have TableScopes. Earlier tenant
	// tokens stop working.
	TenantPolicy *AkumaTenantPolicyInput `json:"tenantPolicy,omitempty"`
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
	// PolicyWarnings names the tables of the source's tenant policy that an
	// uploaded schema no longer supports. After an upload with a TenantPolicy it has
	// the warnings of that policy save too.
	PolicyWarnings []AkumaTenantPolicyWarning `json:"policyWarnings,omitempty"`
	// TenantPolicyRevision is the live PolicyRevision after an upload that sent
	// ExpectedTenantPolicyRevision, and 0 when the source has no policy. Nil after any
	// other request.
	TenantPolicyRevision *int64 `json:"tenantPolicyRevision,omitempty"`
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
